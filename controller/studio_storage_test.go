package controller

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting/billing_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStudioStorageBillingSchemaAndFlow(t *testing.T) {
	// 1. Built-in storage billing expression must pass schema smoke tests.
	schema := billing_setting.StudioTaskUsageSchema(constant.StudioStorageModel)
	require.NotNil(t, schema)
	expr, ok := billing_setting.GetBillingExpr(constant.StudioStorageModel)
	require.True(t, ok)
	require.NoError(t, billing_setting.SmokeTestTaskExpr(expr, schema))

	db := setupH3ControllerDB(t)
	require.NoError(t, db.AutoMigrate(&model.StudioStorageRecord{}))

	var createCalls atomic.Int32
	var activeObject atomic.Bool
	var aborted atomic.Bool
	objectURL := "https://bucket.tos-cn-beijing.volces.com/studio-storage/ttl-7d/reference/u801/a.png"
	objectKey := "studio-storage/ttl-7d/reference/u801/a.png"

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "operator-key", r.Header.Get("x-api-key"))
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/storage/objects/lookup":
			if activeObject.Load() {
				_, _ = fmt.Fprintf(w, `{"found":true,"upload":{"id":"st_existing","status":"active","reused":true,"purpose":"reference","retentionDays":7,"objectKey":%q,"url":%q,"size":1048576,"expireAt":"2026-12-08T00:00:00.000Z"}}`, objectKey, objectURL)
				return
			}
			_, _ = fmt.Fprint(w, `{"found":false,"upload":null}`)
		case r.Method == http.MethodPost && r.URL.Path == "/v1/storage/uploads":
			createCalls.Add(1)
			w.WriteHeader(http.StatusCreated)
			_, _ = fmt.Fprintf(w, `{"id":"st_11111111111111111111111111111111","status":"pending","mode":"single","purpose":"reference","retentionDays":7,"objectKey":%q,"url":%q,"size":1048576,"expireAt":"2026-12-08T00:00:00.000Z","uploadTarget":{"url":"https://bucket.tos-cn-beijing.volces.com/put?sig=1","headers":{"Content-Length":"1048576"},"expiresAt":"2026-12-01T00:15:00.000Z"}}`, objectKey, objectURL)
		case r.Method == http.MethodPost && r.URL.Path == "/v1/storage/uploads/st_11111111111111111111111111111111/complete":
			activeObject.Store(true)
			_, _ = fmt.Fprintf(w, `{"id":"st_11111111111111111111111111111111","status":"active","mode":"single","purpose":"reference","retentionDays":7,"objectKey":%q,"url":%q,"size":1048576,"expireAt":"2026-12-08T00:00:00.000Z"}`, objectKey, objectURL)
		case r.Method == http.MethodPost && r.URL.Path == "/v1/storage/uploads/st_11111111111111111111111111111111/abort":
			aborted.Store(true)
			_, _ = fmt.Fprintf(w, `{"id":"st_11111111111111111111111111111111","status":"failed","providerTerminal":true,"error":{"code":"STORAGE_UPLOAD_ABORTED","message":"aborted","providerTerminal":true}}`)
		case r.Method == http.MethodPost && r.URL.Path == "/v1/storage/objects/inspect":
			_, _ = fmt.Fprintf(w, `{"objectKey":%q,"url":%q,"size":1048576,"retentionDays":7}`, objectKey, objectURL)
		case r.Method == http.MethodPost && r.URL.Path == "/v1/storage/objects/renew":
			_, _ = fmt.Fprintf(w, `{"objectKey":%q,"url":%q,"size":1048576,"retentionDays":7,"expireAt":"2026-12-15T00:00:00.000Z"}`, objectKey, objectURL)
		default:
			t.Errorf("unexpected studio storage call %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	// 2. Create upload -> charges wallet (1 MiB * $0.35/GB = 171 quota) & idempotent replay charges once.
	createBody := fmt.Sprintf(`{"purpose":"reference","retentionDays":7,"sha256":%q,"size":1048576,"mime":"image/png","filename":"a.png"}`, strings.Repeat("a", 64))
	c, resp := h3ControllerContext(createBody, server.URL, "upload-idem-1")
	RelayStudioStorageCreate(c)
	require.Equal(t, http.StatusCreated, resp.Code, resp.Body.String())
	var created studioStorageUploadEnvelope
	require.NoError(t, common.Unmarshal(resp.Body.Bytes(), &created))
	require.True(t, strings.HasPrefix(created.ID, "stu_"))
	require.Greater(t, created.BilledQuota, 0)
	billedFirst := created.BilledQuota

	// Replay with same Idempotency-Key returns same public ID without charging again.
	c, resp = h3ControllerContext(createBody, server.URL, "upload-idem-1")
	RelayStudioStorageCreate(c)
	require.Equal(t, http.StatusCreated, resp.Code, resp.Body.String())
	var wallet model.User
	require.NoError(t, db.First(&wallet, 801).Error)
	assert.Equal(t, 2_000_000-billedFirst, wallet.Quota)

	// Complete marks active.
	c, resp = h3ControllerContext("{}", server.URL, "")
	c.Params = gin.Params{{Key: "upload_id", Value: created.ID}}
	RelayStudioStorageComplete(c)
	require.Equal(t, http.StatusOK, resp.Code, resp.Body.String())
	assert.Contains(t, resp.Body.String(), `"status":"active"`)

	// 3. Reuse same object -> 0 quota billed!
	c, resp = h3ControllerContext(createBody, server.URL, "upload-idem-2")
	RelayStudioStorageCreate(c)
	require.Equal(t, http.StatusOK, resp.Code, resp.Body.String())
	assert.Contains(t, resp.Body.String(), `"reused":true`)
	require.NoError(t, db.First(&wallet, 801).Error)
	assert.Equal(t, 2_000_000-billedFirst, wallet.Quota)

	// 4. Renew object charges renewal tier (50% of 7d ref = ~85 quota) and returns new expireAt.
	renewBody := fmt.Sprintf(`{"objectKey":%q,"retentionDays":7}`, objectKey)
	c, resp = h3ControllerContext(renewBody, server.URL, "renew-idem-1")
	RelayStudioStorageRenew(c)
	require.Equal(t, http.StatusOK, resp.Code, resp.Body.String())
	assert.Contains(t, resp.Body.String(), `"2026-12-15T00:00:00.000Z"`)
	require.NoError(t, db.First(&wallet, 801).Error)
	assert.Less(t, wallet.Quota, 2_000_000-billedFirst)
	quotaAfterRenew := wallet.Quota

	// 5. Abort pending upload in ap region refunds wallet exactly once!
	activeObject.Store(false)
	abortCreateBody := fmt.Sprintf(`{"region":"ap","purpose":"share","retentionDays":30,"sha256":%q,"size":1048576,"mime":"video/mp4","filename":"b.mp4"}`, strings.Repeat("b", 64))
	c, resp = h3ControllerContext(abortCreateBody, server.URL, "upload-abort-1")
	RelayStudioStorageCreate(c)
	require.Equal(t, http.StatusCreated, resp.Code, resp.Body.String())
	var abortedUpload studioStorageUploadEnvelope
	require.NoError(t, common.Unmarshal(resp.Body.Bytes(), &abortedUpload))
	require.NoError(t, db.First(&wallet, 801).Error)
	assert.Equal(t, quotaAfterRenew-abortedUpload.BilledQuota, wallet.Quota)

	c, resp = h3ControllerContext("{}", server.URL, "")
	c.Params = gin.Params{{Key: "upload_id", Value: abortedUpload.ID}}
	RelayStudioStorageAbort(c)
	require.Equal(t, http.StatusOK, resp.Code, resp.Body.String())
	assert.True(t, aborted.Load())
	assert.Contains(t, resp.Body.String(), `"refunded":true`)
	require.NoError(t, db.First(&wallet, 801).Error)
	assert.Equal(t, quotaAfterRenew, wallet.Quota)
}
