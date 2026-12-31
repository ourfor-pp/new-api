package model

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"time"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
)

var ErrTokenProvisionLimit = errors.New("令牌数量已达上限")

// 创建回执只保存目标及请求摘要，不保存可用密钥。删除令牌也不删除回执。
type TokenProvision struct {
	ID               int64     `json:"-"`
	UserID           int       `json:"-" gorm:"uniqueIndex:idx_provision_owner_operation"`
	OperationID      string    `json:"operation_id" gorm:"size:96;uniqueIndex:idx_provision_owner_operation"`
	Fingerprint      string    `json:"-" gorm:"size:64"`
	TokenID          int       `json:"token_id" gorm:"index"`
	TokenFingerprint string    `json:"token_fingerprint" gorm:"size:64"`
	CreatedAt        time.Time `json:"created_at"`
}

func CreateTokenProvision(ctx context.Context, owner int, operation string, candidate Token, maxTokens int) (TokenProvision, bool, error) {
	if owner <= 0 || !tokenCreditID.MatchString(operation) {
		return TokenProvision{}, false, ErrTokenCreditInvalid
	}
	// 随机密钥、创建时间、实际消费等不是创建请求的组成部分。
	spec := candidate
	spec.Id = 0
	spec.UserId = owner
	spec.Key = ""
	spec.CreatedTime = 0
	spec.AccessedTime = 0
	spec.UsedQuota = 0
	spec.CreditRevision = 0
	data, err := common.Marshal(struct {
		Token      Token  `json:"token"`
		AutoGroups string `json:"auto_groups"`
	}{spec, spec.AutoGroups})
	if err != nil {
		return TokenProvision{}, false, err
	}
	fingerprint := fmt.Sprintf("%x", sha256.Sum256(data))
	var receipt TokenProvision
	created := false
	for attempt := range 4 {
		created = false
		err = DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			// 同一管理账号的新创建操作串行检查数量；重试先找回原回执，不受当前数量上限影响。
			var user User
			if e := lockForUpdate(tx).Select("id").Where("id = ?", owner).Take(&user).Error; e != nil {
				return e
			}
			e := tx.Where("user_id = ? AND operation_id = ?", owner, operation).First(&receipt).Error
			if e == nil {
				if receipt.Fingerprint != fingerprint {
					return ErrTokenCreditConflict
				}
				return nil
			}
			if !errors.Is(e, gorm.ErrRecordNotFound) {
				return e
			}
			var count int64
			if e = tx.Model(&Token{}).Where("user_id = ?", owner).Count(&count).Error; e != nil {
				return e
			}
			if maxTokens <= 0 || count >= int64(maxTokens) {
				return ErrTokenProvisionLimit
			}
			token := candidate
			token.Id = 0
			token.UserId = owner
			if e = tx.Create(&token).Error; e != nil {
				return e
			}
			receipt = TokenProvision{UserID: owner, OperationID: operation, Fingerprint: fingerprint, TokenID: token.Id, TokenFingerprint: fmt.Sprintf("%x", sha256.Sum256([]byte(token.Key))), CreatedAt: time.Now().UTC()}
			if e = tx.Create(&receipt).Error; e != nil {
				return e
			}
			created = true
			return nil
		})
		if err == nil || errors.Is(err, ErrTokenCreditConflict) || errors.Is(err, ErrTokenProvisionLimit) || errors.Is(err, gorm.ErrRecordNotFound) || ctx.Err() != nil {
			break
		}
		time.Sleep(time.Duration(attempt+1) * 10 * time.Millisecond)
	}
	return receipt, created, err
}

func GetTokenProvision(ctx context.Context, owner int, operation string) (TokenProvision, error) {
	var receipt TokenProvision
	if !tokenCreditID.MatchString(operation) || owner <= 0 {
		return receipt, ErrTokenCreditInvalid
	}
	err := DB.WithContext(ctx).Where("user_id = ? AND operation_id = ?", owner, operation).First(&receipt).Error
	return receipt, err
}
