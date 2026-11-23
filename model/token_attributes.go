package model

import (
	"context"
	"crypto/sha256"
	"fmt"
	"gorm.io/gorm"
)

// 元数据补丁不能携带余额，避免续期、改名或模型配置覆盖正在发生的消费。
type TokenAttributesInput struct {
	ExpectedTokenFingerprint string  `json:"expected_token_fingerprint"`
	Name                     *string `json:"name,omitempty"`
	ExpiredTime              *int64  `json:"expired_time,omitempty"`
	ModelLimitsEnabled       *bool   `json:"model_limits_enabled,omitempty"`
	ModelLimits              *string `json:"model_limits,omitempty"`
}

func PatchTokenAttributes(ctx context.Context, owner, id int, input TokenAttributesInput) error {
	if owner <= 0 || id <= 0 || len(input.ExpectedTokenFingerprint) != 64 || (input.Name != nil && len(*input.Name) > 50) || (input.ExpiredTime != nil && *input.ExpiredTime < -1) {
		return ErrTokenCreditInvalid
	}
	updates := map[string]any{}
	if input.Name != nil {
		updates["name"] = *input.Name
	}
	if input.ExpiredTime != nil {
		updates["expired_time"] = *input.ExpiredTime
	}
	if input.ModelLimitsEnabled != nil {
		updates["model_limits_enabled"] = *input.ModelLimitsEnabled
	}
	if input.ModelLimits != nil {
		updates["model_limits"] = *input.ModelLimits
	}
	if len(updates) == 0 {
		return ErrTokenCreditInvalid
	}
	barrier := tokenQuotaBarrier(id)
	barrier.Lock()
	defer barrier.Unlock()
	if err := flushTokenQuotaBatch(id); err != nil {
		return err
	}
	return DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var token Token
		if err := lockForUpdate(tx).Where("id = ? AND user_id = ?", id, owner).First(&token).Error; err != nil {
			return err
		}
		if fmt.Sprintf("%x", sha256.Sum256([]byte(token.Key))) != input.ExpectedTokenFingerprint {
			return ErrTokenCreditConflict
		}
		if err := invalidateTokenCacheForMutation(token.Key); err != nil {
			return err
		}
		return tx.Model(&Token{}).Where("id = ? AND user_id = ?", id, owner).Updates(updates).Error
	})
}
