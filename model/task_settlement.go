package model

import (
	"errors"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
)

var errTaskAlreadySettled = errors.New("task no longer matches the reservation")

// Deleted tokens still own their in-flight usage. Read the key only for cache
// publication, never persist it in the task snapshot.
func (t *Task) settlementToken() (*SettlementToken, error) {
	id := t.PrivateData.TokenId
	if id == 0 {
		return nil, nil
	}
	var token Token
	query := DB.Unscoped().Select("id")
	if common.RedisEnabled {
		query = query.Select("id", "key")
	}
	if err := query.Where("id = ? AND user_id = ?", id, t.UserId).Take(&token).Error; err != nil {
		return nil, err
	}
	return &SettlementToken{ID: id, Key: token.Key}, nil
}

// SettleTerminal commits the terminal snapshot, funding and token together.
// A failed write leaves the previous status available to the next poll. Only
// the winner of the status transition may publish usage and billing logs.
func (t *Task) SettleTerminal(fromStatus TaskStatus, actualQuota int) (bool, error) {
	if fromStatus == TaskStatusFailure || fromStatus == TaskStatusSuccess {
		return false, nil
	}
	if t.ID <= 0 || (t.Status != TaskStatusFailure && t.Status != TaskStatusSuccess) || t.RefundPending {
		return false, errors.New("invalid terminal task transition")
	}
	if actualQuota < 0 || actualQuota > common.MaxQuota || t.Quota < 0 || t.Quota > common.MaxQuota {
		return false, errors.New("invalid task settlement quota")
	}
	if actualQuota == t.Quota {
		return t.UpdateWithStatus(fromStatus)
	}

	final := *t
	final.Quota = actualQuota
	claim := func(tx *gorm.DB) error {
		result := tx.Model(&final).
			Where("user_id = ? AND status = ? AND quota = ?", t.UserId, fromStatus, t.Quota).
			Where("refund_pending IS NULL OR refund_pending = ?", false).
			Select("*").Updates(&final)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return errTaskAlreadySettled
		}
		return nil
	}
	_, err := t.settleTaskQuota(actualQuota, claim)
	if errors.Is(err, errTaskAlreadySettled) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	*t = final
	return true, nil
}

// SubmissionSettlement identifies the only caller that should record usage.
type SubmissionSettlement struct {
	Won               bool
	SubscriptionDelta int64
}

// SettleSubmission commits the target once, even if both the submitter and
// the recovery worker have the original row after a lost acknowledgement.
func (t *Task) SettleSubmission() (SubmissionSettlement, error) {
	if !t.RefundPending {
		return SubmissionSettlement{}, nil
	}
	target := 0
	if billing := t.PrivateData.BillingContext; billing != nil && billing.SubmissionQuota != nil {
		target = *billing.SubmissionQuota
	} else if t.Status != TaskStatusFailure {
		return SubmissionSettlement{}, errors.New("missing pending task cost")
	}
	if t.ID <= 0 || t.UserId <= 0 || t.PrivateData.BillingSource == "" ||
		t.Quota < 0 || t.Quota > common.MaxQuota || target < 0 || target > common.MaxQuota || target == t.Quota {
		return SubmissionSettlement{}, errors.New("invalid pending task settlement")
	}
	claim := func(tx *gorm.DB) error {
		result := tx.Model(&Task{}).
			Where("id = ? AND user_id = ? AND status = ? AND refund_pending = ? AND quota = ?",
				t.ID, t.UserId, t.Status, true, t.Quota).
			Updates(map[string]any{"refund_pending": false, "quota": target})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return errTaskAlreadySettled
		}
		return nil
	}
	applied, err := t.settleTaskQuota(target, claim)
	won := err == nil
	if errors.Is(err, errTaskAlreadySettled) {
		// A missing or edited record is not proof of successful settlement.
		err = DB.Select("id").Where("id = ? AND user_id = ? AND status = ? AND refund_pending = ? AND quota = ?",
			t.ID, t.UserId, t.Status, false, target).Take(&Task{}).Error
	}
	if err != nil {
		return SubmissionSettlement{}, err
	}
	t.RefundPending = false
	t.Quota = target
	return SubmissionSettlement{Won: won, SubscriptionDelta: applied}, nil
}

func (t *Task) settleTaskQuota(target int, claim func(*gorm.DB) error) (int64, error) {
	token, err := t.settlementToken()
	if err != nil {
		return 0, err
	}
	delta := int64(target - t.Quota)
	walletID := t.UserId
	var subscription func(*gorm.DB) error
	var applied int64
	switch t.PrivateData.BillingSource {
	case "", "wallet": // Legacy tasks predate explicit funding sources.
	case "subscription":
		walletID = 0
		if t.PrivateData.SubscriptionId <= 0 {
			return 0, errors.New("invalid task subscription")
		}
		subscription = func(tx *gorm.DB) error {
			// A full submission refund also closes its idempotent reservation.
			billing := t.PrivateData.BillingContext
			var version int64
			if billing != nil {
				version = billing.SubscriptionResetVersion
			}
			if t.RefundPending && target == 0 {
				if billing == nil || billing.SubscriptionRequestID == "" {
					return errors.New("missing subscription reservation")
				}
				var record SubscriptionPreConsumeRecord
				err := lockForUpdate(tx).Where("request_id = ? AND user_id = ? AND user_subscription_id = ?",
					billing.SubscriptionRequestID, t.UserId, t.PrivateData.SubscriptionId).Take(&record).Error
				// Old records are pruned. The task still owns the refund.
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
			}
			var sub UserSubscription
			err := lockForUpdate(tx).Where("id = ? AND user_id = ?", t.PrivateData.SubscriptionId, t.UserId).Take(&sub).Error
			if errors.Is(err, gorm.ErrRecordNotFound) {
				// Removal deleted the reservation. Token usage still settles.
				return nil
			}
			if err != nil {
				return err
			}
			applied, err = settleSubscriptionDeltaTx(tx, &sub, delta, &version)
			return err
		}
	default:
		return 0, errors.New("unknown task funding source")
	}
	if err := settleQuota(delta, token, walletID, claim, subscription); err != nil {
		return 0, err
	}
	if walletID > 0 && delta < 0 {
		rearmWalletQuotaReminderIfRecovered(walletID)
	}
	if subscription != nil && delta > 0 && applied < delta {
		common.SysLog(common.LogText("subscription %d exhausted at settlement, %d quota of the final delta uncovered", t.PrivateData.SubscriptionId, delta-applied))
	}
	return applied, nil
}
