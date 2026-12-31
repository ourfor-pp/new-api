package model

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
)

// 同一令牌的充值、消费落库和冷缓存初始化共用同步边界。
// 不持有跨令牌全局锁，缓存故障不会阻塞其他客户的正常消费。
var tokenQuotaBarriers sync.Map

type tokenQuotaLock struct {
	sync.Mutex
	// A failed Redis write must not leave the previous balance usable.
	version atomic.Uint64
}

func tokenQuotaBarrier(id int) *tokenQuotaLock {
	if barrier, ok := tokenQuotaBarriers.Load(id); ok {
		return barrier.(*tokenQuotaLock)
	}
	barrier, _ := tokenQuotaBarriers.LoadOrStore(id, &tokenQuotaLock{})
	return barrier.(*tokenQuotaLock)
}

var tokenCreditID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,96}$`)
var ErrTokenCreditConflict = errors.New("充值编号或目标冲突")
var ErrTokenCreditInvalid = errors.New("充值参数或令牌状态无效")

type TokenCredit struct {
	ID             int64      `json:"-"`
	UserID         int        `json:"-" gorm:"uniqueIndex:idx_credit_owner_operation"`
	OperationID    string     `json:"operation_id" gorm:"size:96;uniqueIndex:idx_credit_owner_operation"`
	TokenID        int        `json:"token_id" gorm:"uniqueIndex:idx_credit_token_revision"`
	Fingerprint    string     `json:"-" gorm:"size:64"`
	QuotaDelta     int64      `json:"quota_delta,string"`
	Administrative bool       `json:"-" gorm:"not null;default:false"`
	CreditRevision int64      `json:"credit_revision,string" gorm:"uniqueIndex:idx_credit_token_revision"`
	DBBeforeQuota  int64      `json:"db_before_quota,string"`
	DBAfterQuota   int64      `json:"db_after_quota,string"`
	Status         string     `json:"status" gorm:"size:24;index"`
	DBApplied      bool       `json:"db_applied"`
	CreatedAt      time.Time  `json:"created_at"`
	CompletedAt    *time.Time `json:"completed_at"`
}

type TokenCreditInput struct {
	OperationID              string `json:"operation_id"`
	QuotaDelta               string `json:"quota_delta"`
	ExpectedTokenFingerprint string `json:"expected_token_fingerprint"`
}

func CreateTokenCredit(ctx context.Context, owner, tokenID int, input TokenCreditInput) (TokenCredit, bool, error) {
	return createTokenQuotaChange(ctx, owner, tokenID, input, false, 0)
}

// 管理调整与客户支付共用同一本增量账本，但管理调整允许负数，不擅自启用令牌。
func AdjustTokenQuota(ctx context.Context, owner, tokenID int, input TokenCreditInput, minimum int64) (TokenCredit, bool, error) {
	if minimum < 0 || minimum > 1 {
		return TokenCredit{}, false, ErrTokenCreditInvalid
	}
	return createTokenQuotaChange(ctx, owner, tokenID, input, true, minimum)
}

func createTokenQuotaChange(ctx context.Context, owner, tokenID int, input TokenCreditInput, administrative bool, minimum int64) (TokenCredit, bool, error) {
	delta, err := strconv.ParseInt(input.QuotaDelta, 10, 64)
	if err != nil || (delta == 0 || (!administrative && delta < 0)) || delta < -int64(common.MaxWalletQuota) || delta > int64(common.MaxWalletQuota) || strconv.FormatInt(delta, 10) != input.QuotaDelta || !tokenCreditID.MatchString(input.OperationID) || len(input.ExpectedTokenFingerprint) != 64 || owner <= 0 || tokenID <= 0 {
		return TokenCredit{}, false, ErrTokenCreditInvalid
	}
	if _, err = hex.DecodeString(input.ExpectedTokenFingerprint); err != nil {
		return TokenCredit{}, false, ErrTokenCreditInvalid
	}
	fingerprint := fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprintf("%d\n%d\n%s", tokenID, delta, input.ExpectedTokenFingerprint))))
	if administrative {
		fingerprint = fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprintf("adjustment\n%s\n%d", fingerprint, minimum))))
	}
	barrier := tokenQuotaBarrier(tokenID)
	barrier.Lock()
	defer barrier.Unlock()
	var op TokenCredit
	created := false
	// SQLite 忙锁及并发唯一约束冲突均重跑完整事务，绝不在事务外补加额度。
	for attempt := 0; attempt < 4; attempt++ {
		created = false
		err = DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			e := tx.Where("user_id = ? AND operation_id = ?", owner, input.OperationID).First(&op).Error
			if e == nil {
				if op.Fingerprint != fingerprint || op.TokenID != tokenID {
					return ErrTokenCreditConflict
				}
				return nil
			}
			if !errors.Is(e, gorm.ErrRecordNotFound) {
				return e
			}
			var token Token
			if e = lockForUpdate(tx).Where("id = ? AND user_id = ?", tokenID, owner).First(&token).Error; e != nil {
				return e
			}
			if fmt.Sprintf("%x", sha256.Sum256([]byte(token.Key))) != input.ExpectedTokenFingerprint {
				return ErrTokenCreditConflict
			}
			if token.UnlimitedQuota || (administrative && (token.Status < common.TokenStatusEnabled || token.Status > common.TokenStatusExhausted)) || (!administrative && ((token.Status != common.TokenStatusEnabled && token.Status != common.TokenStatusExhausted) || (token.ExpiredTime != -1 && token.ExpiredTime <= common.GetTimestamp()))) {
				return ErrTokenCreditInvalid
			}
			if int64(token.RemainQuota) > int64(common.MaxWalletQuota)-delta || (administrative && int64(token.RemainQuota) < minimum-delta) {
				return ErrTokenCreditInvalid
			}
			op = TokenCredit{UserID: owner, OperationID: input.OperationID, TokenID: tokenID, Fingerprint: fingerprint, QuotaDelta: delta, Administrative: administrative, CreditRevision: token.CreditRevision + 1, DBBeforeQuota: int64(token.RemainQuota), DBAfterQuota: int64(token.RemainQuota) + delta, Status: "cache_pending", DBApplied: true, CreatedAt: time.Now().UTC()}
			if e = tx.Create(&op).Error; e != nil {
				return e
			}
			updates := map[string]any{"remain_quota": gorm.Expr("remain_quota + ?", delta), "credit_revision": op.CreditRevision}
			if !administrative && token.Status == common.TokenStatusExhausted && op.DBAfterQuota > 0 {
				updates["status"] = common.TokenStatusEnabled
			}
			query := tx.Model(&Token{}).Where("id = ? AND remain_quota <= ?", tokenID, int64(common.MaxWalletQuota)-delta)
			if administrative {
				query = query.Where("remain_quota >= ?", minimum-delta)
			}
			result := query.Updates(updates)
			if result.Error != nil {
				return result.Error
			}
			if result.RowsAffected != 1 {
				return ErrTokenCreditConflict
			}
			created = true
			return nil
		})
		if err == nil || errors.Is(err, ErrTokenCreditConflict) || errors.Is(err, ErrTokenCreditInvalid) || errors.Is(err, gorm.ErrRecordNotFound) {
			break
		}
		if ctx.Err() != nil {
			return TokenCredit{}, false, ctx.Err()
		}
		time.Sleep(time.Duration(attempt+1) * 10 * time.Millisecond)
	}
	if err != nil {
		return TokenCredit{}, false, err
	}
	if op.Status != "completed" {
		err = syncTokenCredit(ctx, &op)
	}
	// 数据库已经入账，缓存失败通过持久状态恢复，不把它伪装成拒绝充值。
	if err != nil && op.DBApplied {
		return op, created, nil
	}
	return op, created, err
}

func GetTokenCredit(ctx context.Context, owner, tokenID int, operationID string) (TokenCredit, error) {
	var op TokenCredit
	if !tokenCreditID.MatchString(operationID) {
		return op, ErrTokenCreditInvalid
	}
	err := DB.WithContext(ctx).Where("user_id = ? AND token_id = ? AND operation_id = ?", owner, tokenID, operationID).First(&op).Error
	return op, err
}

func syncTokenCredit(ctx context.Context, op *TokenCredit) error {
	tokenQuotaBarrier(op.TokenID).version.Add(1)
	if common.RedisEnabled {
		if err := syncTokenCreditCache(ctx, op); err != nil {
			return err
		}
	}
	now := time.Now().UTC()
	result := DB.WithContext(ctx).Model(&TokenCredit{}).Where("id = ? AND status = ?", op.ID, "cache_pending").Updates(map[string]any{"status": "completed", "completed_at": now})
	if result.Error != nil {
		return result.Error
	}
	op.Status = "completed"
	op.CompletedAt = &now
	return nil
}

// syncTokenCreditCache reconciles a persisted credit with its active token cache.
func syncTokenCreditCache(ctx context.Context, op *TokenCredit) error {
	var token Token
	// 软删除也保留历史入账回执；不复活其缓存或权限。
	if err := DB.WithContext(ctx).Unscoped().Where("id = ? AND user_id = ?", op.TokenID, op.UserID).First(&token).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			// A purged target has no active token cache to reconcile.
			return nil
		}
		return err
	}
	if token.DeletedAt.Valid {
		// Deletion may have happened during a Redis outage. Restore its fence
		// before clearing the hash so delayed readers cannot republish it.
		return invalidateTokenCacheForMutation(token.Key)
	}
	// Replaying a receipt publishes the latest committed balance, including
	// any subsequent debits. Never apply a historical delta to a cached value.
	result, err := cacheInitToken(token)
	if err != nil {
		return err
	}
	if result == 0 {
		return errors.New("充值缓存等待同步")
	}
	return nil
}

func getTokenCreditRevisionKey(key string) string {
	return "token:credit-revision:{" + getTokenCacheKey(key) + "}"
}

func InitTokenCreditRecovery() {
	go func() {
		for {
			time.Sleep(5 * time.Second)
			recoverPendingTokenCredits()
		}
	}()
}

func recoverPendingTokenCredits() {
	var pending []TokenCredit
	if DB.Where("status = ?", "cache_pending").Order("id").Limit(100).Find(&pending).Error != nil {
		return
	}
	for i := range pending {
		barrier := tokenQuotaBarrier(pending[i].TokenID)
		barrier.Lock()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = syncTokenCredit(ctx, &pending[i])
		cancel()
		barrier.Unlock()
	}
}
