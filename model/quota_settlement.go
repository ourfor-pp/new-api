package model

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/go-redis/redis/v8"
	"gorm.io/gorm"
)

// A failed COMMIT may have reached the server. Replaying the delta could
// charge twice even though both writes were part of the same transaction.
var ErrSettlementCommitUnknown = errors.New("quota settlement commit outcome unknown")

// SettlementToken identifies the token charged alongside the funding source.
// Playground requests have no token.
type SettlementToken struct {
	ID  int
	Key string
}

// QuotaGeneration belongs to the live counters, not to a request. Concurrent
// settlements share it. Expiry and rehydration from SQL start a new generation.
// HSETNX never runs on a missing hash, and metadata refreshes leave it intact.
const quotaGenerationScript = `
if redis.call('HEXISTS', KEYS[1], ARGV[1]) == 0 then
  return ''
end
redis.call('HSETNX', KEYS[1], 'QuotaGeneration', ARGV[2])
return redis.call('HGET', KEYS[1], 'QuotaGeneration')`

const matchQuotaGeneration = `
if redis.call('HGET', KEYS[1], 'QuotaGeneration') ~= ARGV[4] then
  return -1
end
`

// A cache fill racing COMMIT may have read either side of the transaction.
// Discard only an untouched snapshot. Reservations and live deltas,
// including queued batch charges, claim a generation atomically.
const settleWalletCacheScript = `
if redis.call('HEXISTS', KEYS[1], 'QuotaGeneration') == 0 then
  if redis.call('HEXISTS', KEYS[1], 'Quota') == 1 then
    redis.call('DEL', KEYS[1])
  end
  return -1
end
` + matchQuotaGeneration + userQuotaDeltaScript

// A nil wallet generation skips Redis (disabled or unavailable). An empty
// generation is a confirmed miss that can race a refill before COMMIT.
func settlementCacheGenerations(walletID int, token *SettlementToken) (*string, string) {
	if !common.RedisEnabled || (walletID == 0 && token == nil) {
		return nil, ""
	}
	// Both rows may be locked until COMMIT. Bound this single Redis round trip.
	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()
	var wallet, tokenHash *redis.Cmd
	_, err := common.RDB.Pipelined(ctx, func(pipe redis.Pipeliner) error {
		if walletID > 0 {
			wallet = pipe.Eval(ctx, quotaGenerationScript, []string{getUserCacheKey(walletID)}, "Quota", common.GetUUID())
		}
		if token != nil {
			tokenHash = pipe.Eval(ctx, quotaGenerationScript, []string{getTokenCacheKey(token.Key)}, "RemainQuota", common.GetUUID())
		}
		return nil
	})
	if err != nil {
		common.SysError(common.LogText("failed to identify quota cache generations: %s", err))
	}
	var userGeneration *string
	var tokenGeneration string
	if wallet != nil {
		if generation, err := wallet.Text(); err == nil {
			userGeneration = &generation
		}
	}
	if tokenHash != nil {
		tokenGeneration, _ = tokenHash.Text()
	}
	return userGeneration, tokenGeneration
}

// A failed callback never attempted COMMIT. Once it has succeeded, the
// transaction error alone cannot tell us whether COMMIT took effect.
func settlementTransaction(apply func(*gorm.DB) error) error {
	readyToCommit := false
	err := DB.Transaction(func(tx *gorm.DB) error {
		err := apply(tx)
		readyToCommit = err == nil
		return err
	})
	if err != nil && readyToCommit {
		return fmt.Errorf("%w: %w", ErrSettlementCommitUnknown, err)
	}
	return err
}

// SettleWalletQuota charges the full difference, including wallet arrears.
func SettleWalletQuota(userID, delta int, token *SettlementToken) error {
	if delta == 0 {
		return nil
	}
	if delta < -common.MaxWalletQuota {
		return ErrWalletQuotaLimitExceeded
	}
	if err := settleQuota(int64(delta), token, userID, nil, nil); err != nil {
		return err
	}
	if delta < 0 {
		rearmWalletQuotaReminderIfRecovered(userID)
	}
	return nil
}

// settleQuota applies the funding adjustment (a wallet or a subscription)
// and the token adjustment together. A positive delta is a charge.
func settleQuota(delta int64, token *SettlementToken, walletID int, refund *Task, subscription func(*gorm.DB) error) error {
	if token != nil && (token.ID <= 0 || delta < -common.MaxQuota || delta > common.MaxQuota) {
		return errors.New("invalid token settlement")
	}
	if subscription == nil && walletID <= 0 {
		return errors.New("invalid wallet settlement")
	}
	if token != nil {
		// Serialize the SQL change and the cache delta with Manager credits,
		// batch flushes and cold reads of this token.
		barrier := tokenQuotaBarrier(token.ID)
		barrier.Lock()
		defer barrier.Unlock()
	}
	// Keep batch mode on the existing queues. An instance owns only its
	// own queue and must never reconstruct a Redis balance from that queue.
	if common.BatchUpdateEnabled && refund == nil {
		if subscription == nil {
			addNewRecord(BatchUpdateTypeUserQuota, walletID, -int(delta))
			if err := cacheDecrUserQuota(walletID, delta); err != nil {
				common.SysError(common.LogText("failed to sync settlement for user %d: %s", walletID, err))
			}
		} else if err := settlementTransaction(subscription); err != nil {
			return err
		}
		if token != nil {
			addNewRecord(BatchUpdateTypeTokenQuota, token.ID, -int(delta))
			if common.RedisEnabled {
				if _, err := cacheApplyTokenQuotaDelta(token.ID, token.Key, -delta); err != nil {
					common.SysError(common.LogText("failed to sync settlement for token %d: %s", token.ID, err))
				}
			}
		}
		return nil
	}

	var userGeneration *string
	var tokenGeneration string
	// Never send a paired adjustment to two independent batch queues.
	for attempt := range 2 {
		tokenWriteFailed := false
		err := settlementTransaction(func(tx *gorm.DB) error {
			if refund != nil {
				// Claim the reservation in the very same transaction as both credits.
				// A stale retry, including after a lost COMMIT response, changes nothing.
				claim := tx.Model(&Task{}).
					Where("id = ? AND user_id = ? AND status = ? AND refund_pending = ? AND quota = ?",
						refund.ID, refund.UserId, TaskStatusFailure, true, refund.Quota).
					Updates(map[string]any{"refund_pending": false, "quota": 0})
				if claim.Error != nil {
					return claim.Error
				}
				if claim.RowsAffected == 0 {
					return errRefundNotPending
				}
			}
			var err error
			switch {
			case subscription != nil:
				err = subscription(tx)
			case delta > 0:
				err = applyUserQuotaDelta(tx, walletID, -int(delta))
			default:
				err = increaseUserQuota(tx, walletID, -int(delta))
			}
			if err != nil {
				return err
			}
			if token != nil {
				// Soft deletion during an in-flight request must not cancel
				// its charge. This update leaves the deletion marker intact.
				if err := applyTokenQuotaDelta(tx.Unscoped(), token.ID, -int(delta)); err != nil {
					tokenWriteFailed = true
					return err
				}
			}
			userGeneration, tokenGeneration = settlementCacheGenerations(walletID, token)
			return nil
		})
		if err == nil {
			break
		}
		// The relay normally calls Settle just once. Retry a failed token
		// write once, only when COMMIT was never attempted.
		if tokenWriteFailed && attempt == 0 && !errors.Is(err, gorm.ErrRecordNotFound) {
			time.Sleep(50 * time.Millisecond)
			continue
		}
		return err
	}

	// Apply a delta only to the same live counters. Never replace a balance
	// that may include reservations from other requests or other instances.
	ctx := context.Background()
	if userGeneration != nil {
		if err := common.RDB.Eval(ctx, settleWalletCacheScript,
			[]string{getUserCacheKey(walletID)}, -delta, walletID, userCacheSchemaVersion, *userGeneration).Err(); err != nil {
			common.SysError(common.LogText("failed to sync settlement for user %d: %s", walletID, err))
		}
	}
	if tokenGeneration != "" {
		if err := common.RDB.Eval(ctx, matchQuotaGeneration+tokenQuotaDeltaScript,
			[]string{getTokenCacheKey(token.Key)}, -delta, token.ID, common.GetTimestamp(), tokenGeneration).Err(); err != nil {
			common.SysError(common.LogText("failed to sync settlement for token %d: %s", token.ID, err))
		}
	}
	return nil
}

var errRefundNotPending = errors.New("task refund is no longer pending")

// RefundPendingTask returns a durable, direct-write reservation. The pending
// bit and quota are cleared only when both funding and token writes commit.
func RefundPendingTask(task *Task) error {
	if !task.RefundPending {
		return nil
	}
	if task.ID <= 0 || task.Status != TaskStatusFailure || task.Quota <= 0 || task.Quota > common.MaxQuota {
		return errors.New("invalid pending task refund")
	}
	var token *SettlementToken
	if id := task.PrivateData.TokenId; id > 0 {
		token = &SettlementToken{ID: id}
		if common.RedisEnabled {
			var row Token
			if err := DB.Unscoped().Select("id", "key").Where("id = ? AND user_id = ?", id, task.UserId).Take(&row).Error; err != nil {
				return err
			}
			token.Key = row.Key
		}
	}
	delta := -int64(task.Quota)
	walletID := task.UserId
	var subscription func(*gorm.DB) error
	switch task.PrivateData.BillingSource {
	case "wallet":
	case "subscription":
		walletID = 0
		subscription = func(tx *gorm.DB) error {
			billing := task.PrivateData.BillingContext
			if billing == nil || billing.SubscriptionRequestID == "" {
				return errors.New("missing subscription reservation")
			}
			var record SubscriptionPreConsumeRecord
			err := lockForUpdate(tx).Where("request_id = ? AND user_id = ? AND user_subscription_id = ?",
				billing.SubscriptionRequestID, task.UserId, task.PrivateData.SubscriptionId).Take(&record).Error
			// Old request records are pruned. The task still owns the refund.
			if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
				return err
			}
			if record.Status == "refunded" {
				return nil
			}
			if record.Id != 0 {
				if err := tx.Model(&record).Update("status", "refunded").Error; err != nil {
					return err
				}
			}
			// A reset has already removed the old reservation. Do not credit
			// it against usage in a later period, but still restore the token.
			var sub UserSubscription
			err = lockForUpdate(tx).Where("id = ? AND user_id = ?", task.PrivateData.SubscriptionId, task.UserId).Take(&sub).Error
			if errors.Is(err, gorm.ErrRecordNotFound) {
				// The administrator removed the subscription. Its reservation
				// is gone too, but the token still needs its credit.
				return nil
			}
			if err != nil {
				return err
			}
			if sub.QuotaResetVersion != billing.SubscriptionResetVersion {
				return nil
			}
			return tx.Model(&sub).Update("amount_used", max(0, sub.AmountUsed+delta)).Error
		}
	default:
		return errors.New("unknown pending task funding source")
	}
	err := settleQuota(delta, token, walletID, task, subscription)
	if errors.Is(err, errRefundNotPending) {
		// A missing or edited row is not proof of a successful refund.
		var saved Task
		if err := DB.Select("id").Where("id = ? AND user_id = ? AND status = ? AND refund_pending = ? AND quota = 0",
			task.ID, task.UserId, TaskStatusFailure, false).Take(&saved).Error; err != nil {
			return err
		}
	} else if err != nil {
		return err
	} else if walletID > 0 {
		rearmWalletQuotaReminderIfRecovered(walletID)
	}
	task.RefundPending = false
	task.Quota = 0
	return nil
}

// RetryPendingTaskRefunds also recovers a worker exit between insertion and
// settlement. Paging by id prevents a damaged record from starving later ones.
func RetryPendingTaskRefunds(ctx context.Context) error {
	var tasks []Task
	return DB.WithContext(ctx).Select("id", "status", "quota", "user_id", "private_data", "refund_pending").
		Where("refund_pending = ? AND status = ?", true, TaskStatusFailure).
		FindInBatches(&tasks, 100, func(_ *gorm.DB, _ int) error {
			for i := range tasks {
				if err := ctx.Err(); err != nil {
					return err
				}
				task := &tasks[i]
				if err := RefundPendingTask(task); err != nil {
					common.SysError(common.LogText("failed to refund pending task %d: %s", task.ID, err))
				}
			}
			return nil
		}).Error
}
