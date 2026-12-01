package controller

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/setting/billing_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

const (
	studioStorageMinBillBytes = int64(1 << 20)         // 1 MiB minimum billing granularity
	studioStorageMaxBytes     = int64(100) << 30       // 100 GiB max object size
	studioStorageMaxBodyBytes = int64(2 * 1024 * 1024) // 2 MiB metadata JSON limit
)

var (
	studioStorageSha256Re = regexp.MustCompile(`^[a-f0-9]{64}$`)
	studioStorageMd5Re    = regexp.MustCompile(`^[A-Za-z0-9+/]{22}==$`)
)

type studioStorageCreateRequest struct {
	Model         string `json:"model,omitempty"`
	Region        string `json:"region,omitempty"`
	Purpose       string `json:"purpose"`
	RetentionDays int    `json:"retentionDays"`
	SHA256        string `json:"sha256"`
	Size          int64  `json:"size"`
	ContentMD5    string `json:"contentMd5,omitempty"`
	Mime          string `json:"mime,omitempty"`
	Filename      string `json:"filename,omitempty"`
	Multipart     *bool  `json:"multipart,omitempty"`
	PartSize      int64  `json:"partSize,omitempty"`
}

type studioStorageRenewRequest struct {
	Model         string `json:"model,omitempty"`
	Region        string `json:"region,omitempty"`
	ObjectKey     string `json:"objectKey"`
	RetentionDays int    `json:"retentionDays,omitempty"`
}

type studioStorageUpstreamError struct {
	Code             string `json:"code"`
	Message          string `json:"message"`
	ProviderTerminal bool   `json:"providerTerminal,omitempty"`
}

type studioStorageUploadEnvelope struct {
	ID               string                      `json:"id"`
	Status           string                      `json:"status"`
	Reused           bool                        `json:"reused,omitempty"`
	Region           string                      `json:"region,omitempty"`
	Mode             string                      `json:"mode,omitempty"`
	Purpose          string                      `json:"purpose,omitempty"`
	RetentionDays    int                         `json:"retentionDays,omitempty"`
	ObjectKey        string                      `json:"objectKey,omitempty"`
	URL              string                      `json:"url,omitempty"`
	SHA256           string                      `json:"sha256,omitempty"`
	Size             int64                       `json:"size,omitempty"`
	Mime             string                      `json:"mime,omitempty"`
	ExpireAt         string                      `json:"expireAt,omitempty"`
	PartSize         int64                       `json:"partSize,omitempty"`
	TotalParts       int                         `json:"totalParts,omitempty"`
	UploadTarget     json.RawMessage             `json:"uploadTarget,omitempty"`
	UploadedParts    json.RawMessage             `json:"uploadedParts,omitempty"`
	ProviderTerminal bool                        `json:"providerTerminal,omitempty"`
	BilledQuota      int                         `json:"billedQuota,omitempty"`
	Refunded         bool                        `json:"refunded,omitempty"`
	Error            *studioStorageUpstreamError `json:"error,omitempty"`
}

func studioStorageOwnerKey(userId int) string {
	return fmt.Sprintf("u:%d", userId)
}

func validateStudioStorageRetention(days int) (int, error) {
	if days == 0 {
		return 7, nil
	}
	switch days {
	case 7, 15, 30:
		return days, nil
	default:
		return 0, fmt.Errorf("retentionDays must be 7, 15, or 30")
	}
}

func normalizeStudioStorageRegion(raw string, allowEmpty bool) (string, error) {
	v := strings.ToLower(strings.TrimSpace(raw))
	if v == "" {
		if allowEmpty {
			return "", nil
		}
		return "cn", nil
	}
	if v == "cn" || v == "china" || strings.HasPrefix(v, "cn-") {
		return "cn", nil
	}
	if v == "ap" || v == "overseas" || v == "asia-pacific" || strings.HasPrefix(v, "ap-") {
		return "ap", nil
	}
	return "", fmt.Errorf("region must be cn or ap")
}

func studioStorageHTTPClient(proxyRaw string) (*http.Client, error) {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if strings.TrimSpace(proxyRaw) != "" {
		proxyURL, err := url.Parse(strings.TrimSpace(proxyRaw))
		if err != nil {
			return nil, err
		}
		transport.Proxy = http.ProxyURL(proxyURL)
	}
	return &http.Client{Timeout: 30 * time.Second, Transport: transport}, nil
}

func studioStorageUpstreamCall(ctx context.Context, baseURL, apiKey, proxy, method, path string, payload any) (int, []byte, error) {
	client, err := studioStorageHTTPClient(proxy)
	if err != nil {
		return 0, nil, err
	}
	var bodyReader io.Reader
	if payload != nil {
		encoded, err := common.Marshal(payload)
		if err != nil {
			return 0, nil, err
		}
		bodyReader = bytes.NewReader(encoded)
	}
	endpoint := strings.TrimRight(baseURL, "/") + path
	req, err := http.NewRequestWithContext(ctx, method, endpoint, bodyReader)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("x-api-key", apiKey)
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, studioStorageMaxBodyBytes+1))
	if err != nil || int64(len(body)) > studioStorageMaxBodyBytes {
		return resp.StatusCode, nil, fmt.Errorf("upstream storage response exceeded metadata limit")
	}
	return resp.StatusCode, body, nil
}

func parseStudioStorageUpstreamError(body []byte) (code, message string, terminal bool) {
	var envelope struct {
		Code  string                      `json:"code"`
		Error *studioStorageUpstreamError `json:"error"`
	}
	if common.Unmarshal(body, &envelope) == nil {
		if envelope.Error != nil {
			return envelope.Error.Code, envelope.Error.Message, envelope.Error.ProviderTerminal
		}
		return envelope.Code, envelope.Code, false
	}
	return "", "", false
}

func computeStudioStorageQuota(purpose string, retentionDays int, region string, size int64) (int, float64, float64, error) {
	expression, configured := billing_setting.GetBillingExpr(constant.StudioStorageModel)
	if !configured {
		return 0, 0, 0, fmt.Errorf("studio storage billing configuration is missing")
	}
	billBytes := size
	if billBytes < studioStorageMinBillBytes {
		billBytes = studioStorageMinBillBytes
	}
	if region == "" {
		region = "cn"
	}
	gb := float64(billBytes) / float64(int64(1)<<30)
	cost, _, err := billingexpr.RunExprWithRequest(expression, billingexpr.TokenParams{}, billingexpr.RequestInput{
		Usage: map[string]any{
			"gb":             gb,
			"purpose":        purpose,
			"retention_days": strconv.Itoa(retentionDays),
			"region":         region,
		},
	})
	if err != nil {
		return 0, 0, 0, err
	}
	quota, clamp := common.QuotaRoundChecked(cost * common.QuotaPerUnit)
	if clamp != nil || quota < 0 {
		return 0, 0, 0, fmt.Errorf("invalid studio storage billing amount")
	}
	if quota == 0 {
		quota = 1
	}
	return quota, cost, gb, nil
}

func parseRFC3339Unix(value string) int64 {
	if value == "" {
		return 0
	}
	parsed, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return 0
	}
	return parsed.Unix()
}

func authorizeStudioStorageTokenModel(c *gin.Context) bool {
	if common.GetContextKeyBool(c, constant.ContextKeyTokenModelLimitEnabled) {
		limits, ok := common.GetContextKey(c, constant.ContextKeyTokenModelLimit)
		allowed, valid := limits.(map[string]bool)
		if !ok || !valid || !allowed[ratio_setting.FormatMatchingModelName(constant.StudioStorageModel)] {
			videoProxyError(c, http.StatusForbidden, "permission_error", "This token has no access to studio-storage")
			return false
		}
	}
	return true
}

func writeStudioStorageJSON(c *gin.Context, status int, value any) {
	body, err := common.Marshal(value)
	if err != nil {
		videoProxyError(c, http.StatusInternalServerError, "server_error", "Failed to encode storage response")
		return
	}
	c.Header("Cache-Control", "no-store")
	c.Data(status, "application/json", body)
}

func RelayStudioStorageCreate(c *gin.Context) {
	if c.GetInt("channel_type") != constant.ChannelTypeH3Studio {
		videoProxyError(c, http.StatusBadRequest, "invalid_request_error", "This endpoint requires a Studio channel configured with studio-storage")
		return
	}
	info, err := relaycommon.GenRelayInfo(c, types.RelayFormatTask, nil, nil)
	if err != nil {
		videoProxyError(c, http.StatusInternalServerError, "server_error", "Failed to prepare storage request")
		return
	}
	info.InitChannelMeta(c)
	upstreamURL, configErr := url.Parse(info.ChannelBaseUrl)
	if configErr != nil || upstreamURL == nil || upstreamURL.Host == "" ||
		(upstreamURL.Scheme != "http" && upstreamURL.Scheme != "https") ||
		upstreamURL.User != nil || upstreamURL.RawQuery != "" || upstreamURL.Fragment != "" || strings.TrimSpace(info.ApiKey) == "" {
		videoProxyError(c, http.StatusServiceUnavailable, "configuration_error", "Studio channel requires a valid HTTP(S) base URL and operator credential")
		return
	}
	if common.NormalizeBillingPreference(info.UserSetting.BillingPreference) == "subscription_only" {
		videoProxyError(c, http.StatusBadRequest, "invalid_request_error", "Studio storage uses wallet credit; select a billing preference that permits wallet charges")
		return
	}

	var input studioStorageCreateRequest
	if common.UnmarshalBodyReusable(c, &input) != nil {
		videoProxyError(c, http.StatusBadRequest, "invalid_request_error", "Storage upload requires a valid JSON body")
		return
	}
	if input.Purpose == "" {
		input.Purpose = "reference"
	}
	if input.Purpose != "reference" && input.Purpose != "share" {
		videoProxyError(c, http.StatusBadRequest, "invalid_request_error", "purpose must be reference or share")
		return
	}
	retentionDays, err := validateStudioStorageRetention(input.RetentionDays)
	if err != nil {
		videoProxyError(c, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	region, err := normalizeStudioStorageRegion(input.Region, false)
	if err != nil {
		videoProxyError(c, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	input.SHA256 = strings.ToLower(strings.TrimSpace(input.SHA256))
	if !studioStorageSha256Re.MatchString(input.SHA256) || input.Size < 1 || input.Size > studioStorageMaxBytes {
		videoProxyError(c, http.StatusBadRequest, "invalid_request_error", "Valid sha256 and positive size are required")
		return
	}
	if input.ContentMD5 != "" && !studioStorageMd5Re.MatchString(input.ContentMD5) {
		videoProxyError(c, http.StatusBadRequest, "invalid_request_error", "Invalid contentMd5 format")
		return
	}
	if strings.TrimSpace(input.Mime) == "" {
		input.Mime = "application/octet-stream"
	}
	if strings.TrimSpace(input.Filename) == "" {
		input.Filename = "object.bin"
	}

	ownerKey := studioStorageOwnerKey(info.UserId)

	// 1. Check same-owner active object reuse before charging wallet.
	lookupStatus, lookupBody, lookupErr := studioStorageUpstreamCall(
		c.Request.Context(),
		info.ChannelBaseUrl,
		info.ApiKey,
		info.ChannelSetting.Proxy,
		http.MethodPost,
		constant.StudioStorageUpstreamPrefix+"/objects/lookup",
		map[string]any{
			"ownerKey":      ownerKey,
			"region":        region,
			"purpose":       input.Purpose,
			"retentionDays": retentionDays,
			"sha256":        input.SHA256,
			"size":          input.Size,
		},
	)
	if lookupErr == nil && lookupStatus == http.StatusOK {
		var lookupResp struct {
			Found  bool                         `json:"found"`
			Upload *studioStorageUploadEnvelope `json:"upload"`
		}
		if common.Unmarshal(lookupBody, &lookupResp) == nil && lookupResp.Found && lookupResp.Upload != nil {
			lookupResp.Upload.Reused = true
			lookupResp.Upload.BilledQuota = 0
			writeStudioStorageJSON(c, http.StatusOK, lookupResp.Upload)
			return
		}
	}

	// 2. Compute quota & reserve atomically in wallet.
	quota, costUSD, gb, err := computeStudioStorageQuota(input.Purpose, retentionDays, region, input.Size)
	if err != nil {
		videoProxyError(c, http.StatusInternalServerError, "server_error", "Invalid Studio storage billing configuration")
		return
	}

	requestKey := "streq_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if idempotencyKey := c.GetHeader("Idempotency-Key"); idempotencyKey != "" {
		if len(idempotencyKey) > 128 || strings.TrimSpace(idempotencyKey) != idempotencyKey {
			videoProxyError(c, http.StatusBadRequest, "invalid_request_error", "Idempotency-Key must contain 1 to 128 characters without surrounding whitespace")
			return
		}
		sum := sha256.Sum256([]byte(fmt.Sprintf("upload:%d:%d:%s:%s", info.UserId, info.TokenId, region, idempotencyKey)))
		requestKey = fmt.Sprintf("streq_%x", sum[:24])
	}

	upstreamPayload := map[string]any{
		"requestKey":    requestKey,
		"ownerKey":      ownerKey,
		"region":        region,
		"purpose":       input.Purpose,
		"retentionDays": retentionDays,
		"sha256":        input.SHA256,
		"size":          input.Size,
		"mime":          input.Mime,
		"filename":      input.Filename,
	}
	if input.ContentMD5 != "" {
		upstreamPayload["contentMd5"] = input.ContentMD5
	}
	if input.Multipart != nil {
		upstreamPayload["multipart"] = *input.Multipart
	}
	if input.PartSize > 0 {
		upstreamPayload["partSize"] = input.PartSize
	}
	payloadBytes, _ := common.Marshal(upstreamPayload)
	requestHash := fmt.Sprintf("%x", sha256.Sum256(payloadBytes))

	rec := &model.StudioStorageRecord{
		RequestKey:    requestKey,
		PublicID:      "stu_" + strings.ReplaceAll(uuid.NewString(), "-", ""),
		UserId:        info.UserId,
		TokenId:       info.TokenId,
		ChannelId:     info.ChannelId,
		Group:         info.UsingGroup,
		Operation:     "upload",
		StorageRegion: region,
		Purpose:       input.Purpose,
		RetentionDays: retentionDays,
		SHA256:        input.SHA256,
		Size:          input.Size,
		RequestHash:   requestHash,
		Quota:         quota,
		BaseURL:       info.ChannelBaseUrl,
		ChannelKey:    info.ApiKey,
		Proxy:         info.ChannelSetting.Proxy,
	}

	rec, created, err := model.ReserveStudioStorage(rec)
	if err != nil {
		status := http.StatusInternalServerError
		message := "Failed to reserve storage credit"
		switch {
		case errors.Is(err, model.ErrStorageIdempotencyConflict):
			status, message = http.StatusConflict, "Idempotency-Key was already used with a different request"
		case errors.Is(err, model.ErrStorageUnsafeBillingMode):
			status, message = http.StatusServiceUnavailable, "Studio billing requires Redis and batch quota updates to be disabled"
		case errors.Is(err, model.ErrStorageInsufficientQuota):
			status, message = http.StatusPaymentRequired, "Insufficient wallet or token credit"
		}
		videoProxyError(c, status, "billing_error", message)
		return
	}

	if created {
		other := model.NewLogOther()
		other.MergePublic(map[string]any{
			"storage_id":     rec.PublicID,
			"region":         region,
			"purpose":        input.Purpose,
			"retention_days": retentionDays,
			"size_bytes":     input.Size,
			"billable_gb":    gb,
			"cost_usd":       costUSD,
			"billing_unit":   "gb",
			"currency":       "USD",
		})
		model.RecordConsumeLog(c, rec.UserId, model.RecordConsumeLogParams{
			ChannelId: rec.ChannelId,
			ModelName: constant.StudioStorageModel,
			TokenName: c.GetString("token_name"),
			Quota:     rec.Quota,
			TokenId:   rec.TokenId,
			Group:     rec.Group,
			Content: []*common.Message{common.NewMessage(
				"Studio storage {{region}} {{purpose}} {{days}}d ({{bytes}} bytes)",
				map[string]any{"region": region, "purpose": input.Purpose, "days": retentionDays, "bytes": input.Size},
			)},
			Other: other,
		})
	}

	// 3. Forward upload initialization to Studio (hailuo).
	status, respBody, callErr := studioStorageUpstreamCall(
		c.Request.Context(),
		rec.BaseURL,
		rec.ChannelKey,
		rec.Proxy,
		http.MethodPost,
		constant.StudioStorageUpstreamPrefix+"/uploads",
		upstreamPayload,
	)
	if callErr != nil {
		videoProxyError(c, http.StatusBadGateway, "upstream_error", "Studio storage backend is temporarily unreachable; retry with the same Idempotency-Key")
		return
	}
	if status != http.StatusOK && status != http.StatusCreated {
		code, message, terminal := parseStudioStorageUpstreamError(respBody)
		if status == http.StatusBadRequest || status == http.StatusNotFound || status == http.StatusUnprocessableEntity || terminal {
			if _, refunded, refundErr := model.RefundStudioStorage(rec.RequestKey, "Studio rejected storage upload: "+code, false); refundErr == nil && refunded {
				recordStudioStorageRefundLog(c, rec, "Studio storage upload rejected; refunded")
			}
		}
		if message == "" {
			message = fmt.Sprintf("Studio storage backend returned HTTP %d", status)
		}
		videoProxyError(c, status, "storage_error", message)
		return
	}

	var envelope studioStorageUploadEnvelope
	if err := common.Unmarshal(respBody, &envelope); err != nil || envelope.ID == "" {
		videoProxyError(c, http.StatusBadGateway, "upstream_error", "Invalid Studio storage response")
		return
	}

	// If a racing upload resolved into active reuse on Studio, refund the new reservation.
	if envelope.Reused {
		if _, refunded, refundErr := model.RefundStudioStorage(rec.RequestKey, "Reused active object on Studio", true); refundErr == nil && refunded {
			recordStudioStorageRefundLog(c, rec, "Studio storage reused active object; refunded")
		}
		envelope.BilledQuota = 0
		envelope.Refunded = true
		writeStudioStorageJSON(c, http.StatusOK, envelope)
		return
	}

	_ = model.UpdateStudioStorageRemote(
		rec.RequestKey,
		envelope.ID,
		envelope.ObjectKey,
		envelope.URL,
		parseRFC3339Unix(envelope.ExpireAt),
		envelope.Status,
	)
	envelope.ID = rec.PublicID
	envelope.BilledQuota = rec.Quota
	writeStudioStorageJSON(c, status, envelope)
}

func resolveStudioStorageRecord(c *gin.Context) (*model.StudioStorageRecord, bool) {
	if !authorizeStudioStorageTokenModel(c) {
		return nil, false
	}
	uploadID := strings.TrimSpace(c.Param("upload_id"))
	if uploadID == "" {
		videoProxyError(c, http.StatusBadRequest, "invalid_request_error", "upload_id is required")
		return nil, false
	}
	rec, exists, err := model.GetStudioStorageByPublicID(c.GetInt("id"), uploadID)
	if err != nil {
		videoProxyError(c, http.StatusInternalServerError, "server_error", "Failed to load storage upload")
		return nil, false
	}
	if !exists {
		videoProxyError(c, http.StatusNotFound, "not_found", "Storage upload not found")
		return nil, false
	}
	if rec.RemoteUploadID == "" {
		status, body, err := studioStorageUpstreamCall(
			c.Request.Context(),
			rec.BaseURL,
			rec.ChannelKey,
			rec.Proxy,
			http.MethodGet,
			constant.StudioStorageUpstreamPrefix+"/uploads/by-request-key/"+url.PathEscape(rec.RequestKey),
			nil,
		)
		if err == nil && status == http.StatusOK {
			var env studioStorageUploadEnvelope
			if common.Unmarshal(body, &env) == nil && env.ID != "" {
				rec.RemoteUploadID = env.ID
				_ = model.UpdateStudioStorageRemote(rec.RequestKey, env.ID, env.ObjectKey, env.URL, parseRFC3339Unix(env.ExpireAt), env.Status)
			}
		}
	}
	if rec.RemoteUploadID == "" {
		videoProxyError(c, http.StatusConflict, "storage_error", "Storage upload has not been initialized on Studio yet; retry POST /v1/storage/uploads with the same Idempotency-Key")
		return nil, false
	}
	return rec, true
}

func RelayStudioStorageGet(c *gin.Context) {
	rec, ok := resolveStudioStorageRecord(c)
	if !ok {
		return
	}
	ownerKey := studioStorageOwnerKey(rec.UserId)
	status, body, err := studioStorageUpstreamCall(
		c.Request.Context(),
		rec.BaseURL,
		rec.ChannelKey,
		rec.Proxy,
		http.MethodGet,
		constant.StudioStorageUpstreamPrefix+"/uploads/"+url.PathEscape(rec.RemoteUploadID)+"?ownerKey="+url.QueryEscape(ownerKey),
		nil,
	)
	if err != nil {
		videoProxyError(c, http.StatusBadGateway, "upstream_error", "Failed to reach Studio storage backend")
		return
	}
	if status != http.StatusOK {
		_, msg, _ := parseStudioStorageUpstreamError(body)
		if msg == "" {
			msg = fmt.Sprintf("Studio storage backend returned HTTP %d", status)
		}
		videoProxyError(c, status, "storage_error", msg)
		return
	}
	var env studioStorageUploadEnvelope
	if err := common.Unmarshal(body, &env); err != nil {
		videoProxyError(c, http.StatusBadGateway, "upstream_error", "Invalid Studio storage response")
		return
	}
	env.ID = rec.PublicID
	env.BilledQuota = rec.Quota
	env.Refunded = rec.Refunded
	writeStudioStorageJSON(c, http.StatusOK, env)
}

func RelayStudioStorageParts(c *gin.Context) {
	rec, ok := resolveStudioStorageRecord(c)
	if !ok {
		return
	}
	var req struct {
		Parts []struct {
			PartNumber int    `json:"partNumber"`
			ContentMD5 string `json:"contentMd5,omitempty"`
		} `json:"parts"`
	}
	if common.UnmarshalBodyReusable(c, &req) != nil || len(req.Parts) == 0 || len(req.Parts) > 50 {
		videoProxyError(c, http.StatusBadRequest, "invalid_request_error", "parts must contain 1 to 50 part descriptors")
		return
	}
	status, body, err := studioStorageUpstreamCall(
		c.Request.Context(),
		rec.BaseURL,
		rec.ChannelKey,
		rec.Proxy,
		http.MethodPost,
		constant.StudioStorageUpstreamPrefix+"/uploads/"+url.PathEscape(rec.RemoteUploadID)+"/parts",
		map[string]any{
			"ownerKey": studioStorageOwnerKey(rec.UserId),
			"parts":    req.Parts,
		},
	)
	if err != nil {
		videoProxyError(c, http.StatusBadGateway, "upstream_error", "Failed to reach Studio storage backend")
		return
	}
	if status != http.StatusOK {
		_, msg, _ := parseStudioStorageUpstreamError(body)
		if msg == "" {
			msg = fmt.Sprintf("Studio storage backend returned HTTP %d", status)
		}
		videoProxyError(c, status, "storage_error", msg)
		return
	}
	var payload map[string]any
	if err := common.Unmarshal(body, &payload); err != nil {
		videoProxyError(c, http.StatusBadGateway, "upstream_error", "Invalid Studio storage parts response")
		return
	}
	payload["id"] = rec.PublicID
	writeStudioStorageJSON(c, http.StatusOK, payload)
}

func RelayStudioStorageComplete(c *gin.Context) {
	rec, ok := resolveStudioStorageRecord(c)
	if !ok {
		return
	}
	var req struct {
		Parts []struct {
			PartNumber int    `json:"partNumber"`
			ETag       string `json:"etag"`
		} `json:"parts,omitempty"`
	}
	// Empty body is valid for single-PUT completion.
	if c.Request.ContentLength > 0 {
		if common.UnmarshalBodyReusable(c, &req) != nil {
			videoProxyError(c, http.StatusBadRequest, "invalid_request_error", "Invalid completion payload")
			return
		}
	}
	payload := map[string]any{
		"ownerKey": studioStorageOwnerKey(rec.UserId),
	}
	if len(req.Parts) > 0 {
		payload["parts"] = req.Parts
	}
	status, body, err := studioStorageUpstreamCall(
		c.Request.Context(),
		rec.BaseURL,
		rec.ChannelKey,
		rec.Proxy,
		http.MethodPost,
		constant.StudioStorageUpstreamPrefix+"/uploads/"+url.PathEscape(rec.RemoteUploadID)+"/complete",
		payload,
	)
	if err != nil {
		videoProxyError(c, http.StatusBadGateway, "upstream_error", "Failed to reach Studio storage backend")
		return
	}
	if status != http.StatusOK {
		_, msg, _ := parseStudioStorageUpstreamError(body)
		if msg == "" {
			msg = fmt.Sprintf("Studio storage backend returned HTTP %d", status)
		}
		videoProxyError(c, status, "storage_error", msg)
		return
	}
	var env studioStorageUploadEnvelope
	if err := common.Unmarshal(body, &env); err != nil {
		videoProxyError(c, http.StatusBadGateway, "upstream_error", "Invalid Studio storage completion response")
		return
	}
	if env.Status == model.StudioStorageStatusFailed && env.ProviderTerminal {
		reason := "Studio storage completion failed"
		if env.Error != nil && env.Error.Code != "" {
			reason = env.Error.Code
		}
		if _, refunded, refundErr := model.RefundStudioStorage(rec.RequestKey, reason, false); refundErr == nil && refunded {
			recordStudioStorageRefundLog(c, rec, "Studio storage verification failed; refunded")
		}
		env.ID = rec.PublicID
		env.Refunded = true
		writeStudioStorageJSON(c, http.StatusBadRequest, env)
		return
	}
	if env.Status == model.StudioStorageStatusActive {
		_ = model.UpdateStudioStorageRemote(rec.RequestKey, rec.RemoteUploadID, env.ObjectKey, env.URL, parseRFC3339Unix(env.ExpireAt), model.StudioStorageStatusActive)
	}
	env.ID = rec.PublicID
	env.BilledQuota = rec.Quota
	writeStudioStorageJSON(c, http.StatusOK, env)
}

func RelayStudioStorageAbort(c *gin.Context) {
	rec, ok := resolveStudioStorageRecord(c)
	if !ok {
		return
	}
	status, body, err := studioStorageUpstreamCall(
		c.Request.Context(),
		rec.BaseURL,
		rec.ChannelKey,
		rec.Proxy,
		http.MethodPost,
		constant.StudioStorageUpstreamPrefix+"/uploads/"+url.PathEscape(rec.RemoteUploadID)+"/abort",
		map[string]any{"ownerKey": studioStorageOwnerKey(rec.UserId)},
	)
	if err != nil {
		videoProxyError(c, http.StatusBadGateway, "upstream_error", "Failed to reach Studio storage backend")
		return
	}
	if status != http.StatusOK {
		_, msg, _ := parseStudioStorageUpstreamError(body)
		if msg == "" {
			msg = fmt.Sprintf("Studio storage backend returned HTTP %d", status)
		}
		videoProxyError(c, status, "storage_error", msg)
		return
	}
	var env studioStorageUploadEnvelope
	if err := common.Unmarshal(body, &env); err != nil {
		videoProxyError(c, http.StatusBadGateway, "upstream_error", "Invalid Studio storage abort response")
		return
	}
	if env.Status == model.StudioStorageStatusActive {
		_ = model.UpdateStudioStorageRemote(rec.RequestKey, rec.RemoteUploadID, env.ObjectKey, env.URL, parseRFC3339Unix(env.ExpireAt), model.StudioStorageStatusActive)
		env.ID = rec.PublicID
		env.Refunded = false
		writeStudioStorageJSON(c, http.StatusOK, env)
		return
	}
	if env.Status == model.StudioStorageStatusFailed && env.ProviderTerminal {
		if _, refunded, refundErr := model.RefundStudioStorage(rec.RequestKey, "Upload aborted by caller", false); refundErr == nil && refunded {
			recordStudioStorageRefundLog(c, rec, "Studio storage upload aborted; refunded")
		}
		env.Refunded = true
	}
	env.ID = rec.PublicID
	writeStudioStorageJSON(c, http.StatusOK, env)
}

func RelayStudioStorageRenew(c *gin.Context) {
	if c.GetInt("channel_type") != constant.ChannelTypeH3Studio {
		videoProxyError(c, http.StatusBadRequest, "invalid_request_error", "This endpoint requires a Studio channel configured with studio-storage")
		return
	}
	info, err := relaycommon.GenRelayInfo(c, types.RelayFormatTask, nil, nil)
	if err != nil {
		videoProxyError(c, http.StatusInternalServerError, "server_error", "Failed to prepare storage renew request")
		return
	}
	info.InitChannelMeta(c)
	if strings.TrimSpace(info.ChannelBaseUrl) == "" || strings.TrimSpace(info.ApiKey) == "" {
		videoProxyError(c, http.StatusServiceUnavailable, "configuration_error", "Studio channel requires a valid base URL and operator credential")
		return
	}
	if common.NormalizeBillingPreference(info.UserSetting.BillingPreference) == "subscription_only" {
		videoProxyError(c, http.StatusBadRequest, "invalid_request_error", "Studio storage uses wallet credit; select a billing preference that permits wallet charges")
		return
	}

	var input studioStorageRenewRequest
	if common.UnmarshalBodyReusable(c, &input) != nil || strings.TrimSpace(input.ObjectKey) == "" {
		videoProxyError(c, http.StatusBadRequest, "invalid_request_error", "objectKey is required")
		return
	}
	if input.RetentionDays != 0 {
		if _, err := validateStudioStorageRetention(input.RetentionDays); err != nil {
			videoProxyError(c, http.StatusBadRequest, "invalid_request_error", err.Error())
			return
		}
	}
	requestedRegion, err := normalizeStudioStorageRegion(input.Region, true)
	if err != nil {
		videoProxyError(c, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}

	ownerKey := studioStorageOwnerKey(info.UserId)
	inspectBodyReq := map[string]any{"ownerKey": ownerKey, "objectKey": input.ObjectKey}
	if requestedRegion != "" {
		inspectBodyReq["region"] = requestedRegion
	}
	// Inspect on Studio before debiting so missing/unowned objects fail free.
	inspectStatus, inspectBody, err := studioStorageUpstreamCall(
		c.Request.Context(),
		info.ChannelBaseUrl,
		info.ApiKey,
		info.ChannelSetting.Proxy,
		http.MethodPost,
		constant.StudioStorageUpstreamPrefix+"/objects/inspect",
		inspectBodyReq,
	)
	if err != nil {
		videoProxyError(c, http.StatusBadGateway, "upstream_error", "Failed to inspect storage object on Studio")
		return
	}
	if inspectStatus != http.StatusOK {
		_, msg, _ := parseStudioStorageUpstreamError(inspectBody)
		if msg == "" {
			msg = fmt.Sprintf("Studio storage inspect returned HTTP %d", inspectStatus)
		}
		videoProxyError(c, inspectStatus, "storage_error", msg)
		return
	}
	var inspected struct {
		Region        string `json:"region"`
		ObjectKey     string `json:"objectKey"`
		URL           string `json:"url"`
		Size          int64  `json:"size"`
		RetentionDays int    `json:"retentionDays"`
	}
	if err := common.Unmarshal(inspectBody, &inspected); err != nil || inspected.Size <= 0 {
		videoProxyError(c, http.StatusBadGateway, "upstream_error", "Invalid Studio storage inspect response")
		return
	}
	effectiveRegion := inspected.Region
	if effectiveRegion == "" {
		effectiveRegion = requestedRegion
	}
	if effectiveRegion == "" {
		effectiveRegion = "cn"
	}
	effectiveDays := inspected.RetentionDays
	if effectiveDays != 7 && effectiveDays != 15 && effectiveDays != 30 {
		effectiveDays = 7
	}

	quota, costUSD, gb, err := computeStudioStorageQuota("renew", effectiveDays, effectiveRegion, inspected.Size)
	if err != nil {
		videoProxyError(c, http.StatusInternalServerError, "server_error", "Invalid Studio storage billing configuration")
		return
	}

	requestKey := "strenew_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if idempotencyKey := c.GetHeader("Idempotency-Key"); idempotencyKey != "" {
		if len(idempotencyKey) > 128 || strings.TrimSpace(idempotencyKey) != idempotencyKey {
			videoProxyError(c, http.StatusBadRequest, "invalid_request_error", "Idempotency-Key must contain 1 to 128 characters without surrounding whitespace")
			return
		}
		sum := sha256.Sum256([]byte(fmt.Sprintf("renew:%d:%d:%s:%s", info.UserId, info.TokenId, effectiveRegion, idempotencyKey)))
		requestKey = fmt.Sprintf("strenew_%x", sum[:24])
	}

	renewPayload := map[string]any{
		"requestKey":    requestKey,
		"ownerKey":      ownerKey,
		"region":        effectiveRegion,
		"objectKey":     inspected.ObjectKey,
		"retentionDays": effectiveDays,
	}
	payloadBytes, _ := common.Marshal(renewPayload)
	requestHash := fmt.Sprintf("%x", sha256.Sum256(payloadBytes))

	rec := &model.StudioStorageRecord{
		RequestKey:    requestKey,
		PublicID:      "str_" + strings.ReplaceAll(uuid.NewString(), "-", ""),
		UserId:        info.UserId,
		TokenId:       info.TokenId,
		ChannelId:     info.ChannelId,
		Group:         info.UsingGroup,
		Operation:     "renew",
		StorageRegion: effectiveRegion,
		Purpose:       "renew",
		RetentionDays: effectiveDays,
		Size:          inspected.Size,
		ObjectKey:     inspected.ObjectKey,
		URL:           inspected.URL,
		RequestHash:   requestHash,
		Quota:         quota,
		BaseURL:       info.ChannelBaseUrl,
		ChannelKey:    info.ApiKey,
		Proxy:         info.ChannelSetting.Proxy,
	}
	rec, created, err := model.ReserveStudioStorage(rec)
	if err != nil {
		status := http.StatusInternalServerError
		message := "Failed to reserve storage renewal credit"
		switch {
		case errors.Is(err, model.ErrStorageIdempotencyConflict):
			status, message = http.StatusConflict, "Idempotency-Key was already used with a different request"
		case errors.Is(err, model.ErrStorageUnsafeBillingMode):
			status, message = http.StatusServiceUnavailable, "Studio billing requires Redis and batch quota updates to be disabled"
		case errors.Is(err, model.ErrStorageInsufficientQuota):
			status, message = http.StatusPaymentRequired, "Insufficient wallet or token credit"
		}
		videoProxyError(c, status, "billing_error", message)
		return
	}

	if created {
		other := model.NewLogOther()
		other.MergePublic(map[string]any{
			"storage_id":     rec.PublicID,
			"purpose":        "renew",
			"retention_days": effectiveDays,
			"size_bytes":     inspected.Size,
			"billable_gb":    gb,
			"cost_usd":       costUSD,
			"billing_unit":   "gb",
			"currency":       "USD",
		})
		model.RecordConsumeLog(c, rec.UserId, model.RecordConsumeLogParams{
			ChannelId: rec.ChannelId,
			ModelName: constant.StudioStorageModel,
			TokenName: c.GetString("token_name"),
			Quota:     rec.Quota,
			TokenId:   rec.TokenId,
			Group:     rec.Group,
			Content: []*common.Message{common.NewMessage(
				"Studio storage renew {{days}}d ({{bytes}} bytes)",
				map[string]any{"days": effectiveDays, "bytes": inspected.Size},
			)},
			Other: other,
		})
	}

	status, body, err := studioStorageUpstreamCall(
		c.Request.Context(),
		rec.BaseURL,
		rec.ChannelKey,
		rec.Proxy,
		http.MethodPost,
		constant.StudioStorageUpstreamPrefix+"/objects/renew",
		renewPayload,
	)
	if err != nil {
		videoProxyError(c, http.StatusBadGateway, "upstream_error", "Studio storage backend is temporarily unreachable; retry with the same Idempotency-Key")
		return
	}
	if status != http.StatusOK {
		code, msg, terminal := parseStudioStorageUpstreamError(body)
		if status == http.StatusNotFound || status == http.StatusBadRequest || terminal {
			if _, refunded, refundErr := model.RefundStudioStorage(rec.RequestKey, "Studio rejected renewal: "+code, false); refundErr == nil && refunded {
				recordStudioStorageRefundLog(c, rec, "Studio storage renewal failed; refunded")
			}
		}
		if msg == "" {
			msg = fmt.Sprintf("Studio storage renewal returned HTTP %d", status)
		}
		videoProxyError(c, status, "storage_error", msg)
		return
	}
	var renewed struct {
		Region        string `json:"region"`
		ObjectKey     string `json:"objectKey"`
		URL           string `json:"url"`
		Size          int64  `json:"size"`
		RetentionDays int    `json:"retentionDays"`
		ExpireAt      string `json:"expireAt"`
	}
	if err := common.Unmarshal(body, &renewed); err != nil {
		videoProxyError(c, http.StatusBadGateway, "upstream_error", "Invalid Studio storage renewal response")
		return
	}
	if renewed.Region == "" {
		renewed.Region = effectiveRegion
	}
	_ = model.UpdateStudioStorageRemote(rec.RequestKey, "", renewed.ObjectKey, renewed.URL, parseRFC3339Unix(renewed.ExpireAt), model.StudioStorageStatusActive)
	writeStudioStorageJSON(c, http.StatusOK, map[string]any{
		"id":            rec.PublicID,
		"region":        renewed.Region,
		"objectKey":     renewed.ObjectKey,
		"url":           renewed.URL,
		"size":          renewed.Size,
		"retentionDays": renewed.RetentionDays,
		"expireAt":      renewed.ExpireAt,
		"billedQuota":   rec.Quota,
	})
}

func recordStudioStorageRefundLog(c *gin.Context, rec *model.StudioStorageRecord, message string) {
	other := model.NewLogOther()
	other.MergePublic(map[string]any{
		"storage_id": rec.PublicID,
		"refund":     true,
		"quota":      rec.Quota,
	})
	model.RecordConsumeLog(c, rec.UserId, model.RecordConsumeLogParams{
		ChannelId: rec.ChannelId,
		ModelName: constant.StudioStorageModel,
		TokenName: c.GetString("token_name"),
		Quota:     -rec.Quota,
		TokenId:   rec.TokenId,
		Group:     rec.Group,
		Content:   []*common.Message{common.NewMessage(message, nil)},
		Other:     other,
	})
}
