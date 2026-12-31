package model

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/QuantumNous/new-api/common"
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
func settleQuota(delta int64, token *SettlementToken, walletID int, claim, subscription func(*gorm.DB) error) error {
	if token != nil && (token.ID <= 0 || delta < -common.MaxQuota || delta > common.MaxQuota) {
		return errors.New("invalid token settlement")
	}
	if subscription == nil && walletID <= 0 {
		return errors.New("invalid wallet settlement")
	}
	if token != nil {
		// Serialize token settlement and post-commit publication with Manager credits.
		barrier := tokenQuotaBarrier(token.ID)
		barrier.Lock()
		defer barrier.Unlock()
	}
	var err error
	for attempt := range 2 {
		tokenWriteFailed := false
		err = settlementTransaction(func(tx *gorm.DB) error {
			if claim != nil {
				if err := claim(tx); err != nil {
					return err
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
			return nil
		})
		if err == nil || errors.Is(err, ErrSettlementCommitUnknown) {
			// Reload SQL snapshots without ever replaying an ambiguous write.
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

	if walletID > 0 {
		syncWalletQuotaCache(walletID)
	}
	if token != nil {
		syncTokenQuotaCache(token.ID, token.Key)
	}
	return err
}

// RetryPendingTaskRefunds also recovers a worker exit between insertion and
// settlement. Paging by id prevents a damaged record from starving later ones.
func RetryPendingTaskRefunds(ctx context.Context) error {
	var tasks []Task
	var firstErr error
	err := DB.WithContext(ctx).
		Select("id", "task_id", "action", "status", "quota", "user_id", "channel_id", "group", "properties", "private_data", "refund_pending").
		Where("refund_pending = ?", true).
		FindInBatches(&tasks, 100, func(_ *gorm.DB, _ int) error {
			for i := range tasks {
				if err := ctx.Err(); err != nil {
					return err
				}
				task := &tasks[i]
				settlement, err := task.SettleSubmission()
				if err != nil {
					if firstErr == nil {
						firstErr = fmt.Errorf("settle pending task %d: %w", task.ID, err)
					}
					common.SysError(common.LogText("failed to settle pending task %d: %s", task.ID, err))
					continue
				}
				if !settlement.Won || task.Quota == 0 {
					continue
				}
				// The original handler did not log the failed settlement. Rebuild
				// the usage entry from durable fields, once per winning claim.
				UpdateUserUsedQuotaAndRequestCount(task.UserId, task.Quota)
				UpdateChannelUsedQuota(task.ChannelId, task.Quota)
				modelName := task.Properties.OriginModelName
				if billing := task.PrivateData.BillingContext; billing != nil && billing.OriginModelName != "" {
					modelName = billing.OriginModelName
				}
				other := NewLogOther()
				other.SetPublic("is_task", true)
				other.SetPublic("task_id", task.TaskID)
				RecordTaskBillingLog(RecordTaskBillingLogParams{
					UserId: task.UserId, TokenId: task.PrivateData.TokenId, LogType: LogTypeConsume,
					ChannelId: task.ChannelId, ModelName: modelName, Quota: task.Quota,
					Group: task.Group, Other: other, NodeName: task.PrivateData.NodeName,
					Content: []*common.Message{common.NewMessage("Action {{action}}", map[string]any{"action": task.Action})},
				})
			}
			return nil
		}).Error
	return errors.Join(firstErr, err)
}
