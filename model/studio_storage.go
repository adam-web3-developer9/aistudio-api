package model

import (
	"errors"
	"math"
	"time"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
)

var (
	ErrStorageIdempotencyConflict = errors.New("storage idempotency key was already used for another request")
	ErrStorageInsufficientQuota   = errors.New("insufficient wallet or token quota for studio storage")
	ErrStorageInvalidReservation  = errors.New("invalid studio storage wallet reservation")
	ErrStorageAlreadyActive       = errors.New("active studio storage upload cannot be refunded")
	ErrStorageUnsafeBillingMode   = errors.New("studio storage durable billing requires REDIS_CONN_STRING unset and BATCH_UPDATE_ENABLED=false")
)

const (
	StudioStorageStatusPending = "pending"
	StudioStorageStatusActive  = "active"
	StudioStorageStatusFailed  = "failed"
)

// StudioStorageRecord tracks durable billing and upstream mapping for Studio
// managed TOS uploads and in-place renewals.
type StudioStorageRecord struct {
	RequestKey     string `gorm:"primaryKey;type:varchar(191)" json:"-"`
	PublicID       string `gorm:"uniqueIndex;type:varchar(191)" json:"id"`
	RemoteUploadID string `gorm:"index;type:varchar(191)" json:"-"`
	UserId         int    `gorm:"index" json:"-"`
	TokenId        int    `json:"-"`
	ChannelId      int    `json:"-"`
	Group          string `gorm:"type:varchar(64)" json:"-"`
	Operation      string `gorm:"type:varchar(32)" json:"operation"`
	StorageRegion  string `gorm:"type:varchar(16);default:'cn'" json:"region,omitempty"`
	Purpose        string `gorm:"type:varchar(32)" json:"purpose"`
	RetentionDays  int    `json:"retentionDays"`
	SHA256         string `gorm:"type:varchar(64)" json:"sha256,omitempty"`
	Size           int64  `json:"size"`
	ObjectKey      string `gorm:"type:varchar(1024)" json:"objectKey,omitempty"`
	URL            string `gorm:"type:varchar(2048)" json:"url,omitempty"`
	RequestHash    string `gorm:"type:varchar(128)" json:"-"`
	Quota          int    `json:"billedQuota"`
	Status         string `gorm:"type:varchar(32);index" json:"status"`
	Refunded       bool   `json:"refunded,omitempty"`
	FailReason     string `gorm:"type:varchar(512)" json:"-"`
	BaseURL        string `gorm:"type:varchar(512)" json:"-"`
	ChannelKey     string `gorm:"type:varchar(512)" json:"-"`
	Proxy          string `gorm:"type:varchar(512)" json:"-"`
	ExpireAt       int64  `json:"-"`
	CreatedAt      int64  `json:"-"`
	UpdatedAt      int64  `json:"-"`
}

// ReserveStudioStorage atomically persists the storage record and debits wallet
// and token quota before contacting Studio. Identical request replays return
// the stored record with created=false.
func ReserveStudioStorage(rec *StudioStorageRecord) (*StudioStorageRecord, bool, error) {
	if rec == nil || rec.RequestKey == "" || len(rec.RequestKey) > 191 ||
		rec.PublicID == "" || len(rec.PublicID) > 191 ||
		rec.UserId <= 0 || rec.TokenId <= 0 || rec.ChannelId <= 0 ||
		rec.Quota <= 0 || int64(rec.Quota) > math.MaxInt32 ||
		rec.RequestHash == "" || len(rec.RequestHash) > 128 {
		return nil, false, ErrStorageInvalidReservation
	}

	var result *StudioStorageRecord
	var created bool
	now := time.Now().Unix()
	err := DB.Transaction(func(tx *gorm.DB) error {
		var user User
		if err := lockForUpdate(tx).Where("id = ?", rec.UserId).First(&user).Error; err != nil {
			return err
		}
		var existing StudioStorageRecord
		err := lockForUpdate(tx).Where("request_key = ?", rec.RequestKey).First(&existing).Error
		if err == nil {
			if existing.UserId != rec.UserId || existing.TokenId != rec.TokenId || existing.RequestHash != rec.RequestHash {
				return ErrStorageIdempotencyConflict
			}
			result = &existing
			return nil
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		if common.RedisEnabled || common.BatchUpdateEnabled {
			return ErrStorageUnsafeBillingMode
		}
		if user.Status != common.UserStatusEnabled {
			return ErrStorageInvalidReservation
		}
		if user.Quota < rec.Quota {
			return ErrStorageInsufficientQuota
		}

		var token Token
		if err := lockForUpdate(tx).Where("id = ? AND user_id = ?", rec.TokenId, rec.UserId).First(&token).Error; err != nil {
			return err
		}
		if token.Status != common.TokenStatusEnabled || (token.ExpiredTime != -1 && token.ExpiredTime <= now) {
			return ErrStorageInvalidReservation
		}
		if !token.UnlimitedQuota && token.RemainQuota < rec.Quota {
			return ErrStorageInsufficientQuota
		}

		debit := tx.Model(&User{}).Where("id = ? AND quota >= ?", user.Id, rec.Quota).Updates(map[string]any{
			"quota":         gorm.Expr("quota - ?", rec.Quota),
			"used_quota":    gorm.Expr("used_quota + ?", rec.Quota),
			"request_count": gorm.Expr("request_count + 1"),
		})
		if debit.Error != nil {
			return debit.Error
		}
		if debit.RowsAffected != 1 {
			return ErrStorageInsufficientQuota
		}
		tokenDebit := tx.Model(&Token{}).Where("id = ? AND user_id = ?", token.Id, user.Id)
		if !token.UnlimitedQuota {
			tokenDebit = tokenDebit.Where("remain_quota >= ?", rec.Quota)
		}
		debit = tokenDebit.Updates(map[string]any{
			"remain_quota":  gorm.Expr("remain_quota - ?", rec.Quota),
			"used_quota":    gorm.Expr("used_quota + ?", rec.Quota),
			"accessed_time": now,
		})
		if debit.Error != nil {
			return debit.Error
		}
		if debit.RowsAffected != 1 {
			return ErrStorageInsufficientQuota
		}
		channelDebit := tx.Model(&Channel{}).Where("id = ?", rec.ChannelId).Update("used_quota", gorm.Expr("used_quota + ?", rec.Quota))
		if channelDebit.Error != nil {
			return channelDebit.Error
		}
		if channelDebit.RowsAffected != 1 {
			return ErrStorageInvalidReservation
		}
		rec.Status = StudioStorageStatusPending
		rec.CreatedAt = now
		rec.UpdatedAt = now
		if err := tx.Create(rec).Error; err != nil {
			return err
		}
		copyRec := *rec
		result = &copyRec
		created = true
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	return result, created, nil
}

// RefundStudioStorage refunds a pending studio storage reservation exactly once
// when upstream definitively rejected, aborted, or resolved via zero-cost reuse.
func RefundStudioStorage(requestKey, reason string, allowActiveReuse bool) (*StudioStorageRecord, bool, error) {
	var rec StudioStorageRecord
	var refunded bool
	now := time.Now().Unix()
	err := DB.Transaction(func(tx *gorm.DB) error {
		if err := lockForUpdate(tx).Where("request_key = ?", requestKey).First(&rec).Error; err != nil {
			return err
		}
		if rec.Refunded {
			return nil
		}
		if rec.Status == StudioStorageStatusActive && !allowActiveReuse {
			return ErrStorageAlreadyActive
		}
		if common.RedisEnabled || common.BatchUpdateEnabled {
			return ErrStorageUnsafeBillingMode
		}
		var user User
		if err := lockForUpdate(tx).Unscoped().Where("id = ?", rec.UserId).First(&user).Error; err != nil {
			return err
		}
		quota := rec.Quota
		if quota <= 0 {
			return ErrStorageInvalidReservation
		}
		if err := tx.Unscoped().Model(&User{}).Where("id = ?", user.Id).Updates(map[string]any{
			"quota":      gorm.Expr("quota + ?", quota),
			"used_quota": gorm.Expr("used_quota - ?", quota),
		}).Error; err != nil {
			return err
		}
		var token Token
		err := lockForUpdate(tx).Unscoped().Where("id = ? AND user_id = ?", rec.TokenId, user.Id).First(&token).Error
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		if err == nil {
			if err := tx.Unscoped().Model(&Token{}).Where("id = ?", token.Id).Updates(map[string]any{
				"remain_quota": gorm.Expr("remain_quota + ?", quota),
				"used_quota":   gorm.Expr("used_quota - ?", quota),
			}).Error; err != nil {
				return err
			}
		}
		if err := tx.Model(&Channel{}).Where("id = ?", rec.ChannelId).Update("used_quota", gorm.Expr("used_quota - ?", quota)).Error; err != nil {
			return err
		}
		nextStatus := StudioStorageStatusFailed
		if allowActiveReuse {
			nextStatus = StudioStorageStatusActive
		}
		rec.Status = nextStatus
		rec.Refunded = true
		rec.FailReason = reason
		rec.UpdatedAt = now
		if err := tx.Model(&rec).Select("status", "refunded", "fail_reason", "updated_at").Updates(&rec).Error; err != nil {
			return err
		}
		refunded = true
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	return &rec, refunded, nil
}

func GetStudioStorageByPublicID(userId int, publicID string) (*StudioStorageRecord, bool, error) {
	var rec StudioStorageRecord
	err := DB.Where("public_id = ? AND user_id = ?", publicID, userId).First(&rec).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return &rec, true, nil
}

func UpdateStudioStorageRemote(requestKey, remoteID, objectKey, targetURL string, expireAt int64, status string) error {
	updates := map[string]any{
		"updated_at": time.Now().Unix(),
	}
	if remoteID != "" {
		updates["remote_upload_id"] = remoteID
	}
	if objectKey != "" {
		updates["object_key"] = objectKey
	}
	if targetURL != "" {
		updates["url"] = targetURL
	}
	if expireAt > 0 {
		updates["expire_at"] = expireAt
	}
	if status != "" {
		updates["status"] = status
	}
	return DB.Model(&StudioStorageRecord{}).Where("request_key = ?", requestKey).Updates(updates).Error
}
