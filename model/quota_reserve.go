package model

import (
	"errors"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
)

func applyUserQuotaDelta(tx *gorm.DB, id, delta int) error {
	result := tx.Model(&User{}).Where("id = ?", id).Update("quota", gorm.Expr("quota + ?", delta))
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return gorm.ErrRecordNotFound
	}
	return nil
}

func applyTokenQuotaDelta(tx *gorm.DB, id, delta int) error {
	result := tx.Model(&Token{}).Where("id = ?", id).Updates(
		map[string]any{
			"remain_quota":  gorm.Expr("remain_quota + ?", delta),
			"used_quota":    gorm.Expr("used_quota - ?", delta),
			"accessed_time": common.GetTimestamp(),
		},
	)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return gorm.ErrRecordNotFound
	}
	return nil
}

func reserveUserQuotaDB(id int, quota int) (bool, error) {
	result := DB.Model(&User{}).
		Where("id = ? AND quota >= ?", id, quota).
		Update("quota", gorm.Expr("quota - ?", quota))
	return result.RowsAffected == 1, result.Error
}

func reserveTokenQuotaDB(id int, quota int) (bool, error) {
	result := DB.Model(&Token{}).
		Where("id = ? AND remain_quota >= ?", id, quota).
		Updates(map[string]any{
			"remain_quota":  gorm.Expr("remain_quota - ?", quota),
			"used_quota":    gorm.Expr("used_quota + ?", quota),
			"accessed_time": common.GetTimestamp(),
		})
	return result.RowsAffected == 1, result.Error
}

// A reservation and its refund must both survive a restart before the next
// channel is attempted. A refund is an increment and must not be replayed.
func RefundUserQuotaReservation(id, quota int) error {
	return IncreaseUserQuota(id, quota, true)
}

func RefundTokenQuotaReservation(id int, key string, quota int) error {
	if quota < 0 {
		return errors.New("quota cannot be negative")
	}
	if quota == 0 {
		return nil
	}
	barrier := tokenQuotaBarrier(id)
	barrier.Lock()
	defer barrier.Unlock()
	// A token can be soft-deleted while a request is in flight.
	if err := applyTokenQuotaDelta(DB.Unscoped(), id, quota); err != nil {
		return err
	}
	syncTokenQuotaCache(id, key)
	return nil
}

// TryReserveUserQuota always checks and deducts in one conditional UPDATE.
// Redis eviction or a crash before the next statistics flush cannot restore
// spendable credit. Only the SQL result determines whether to relay.
func TryReserveUserQuota(id, quota int) (bool, error) {
	if quota < 0 {
		return false, errors.New("quota cannot be negative")
	}
	if quota == 0 {
		return true, nil
	}
	reserved, err := reserveUserQuotaDB(id, quota)
	if err != nil {
		return false, err
	}
	if !reserved {
		if err := DB.Select("id").Take(&User{}, "id = ?", id).Error; err != nil {
			return false, err
		}
	}
	syncWalletQuotaCache(id)
	return reserved, nil
}

// Unlimited tokens skip the balance check but still record usage immediately.
func TryReserveTokenQuota(id int, key string, quota int, unlimited bool) (bool, error) {
	if quota < 0 {
		return false, errors.New("quota cannot be negative")
	}
	if quota == 0 {
		return true, nil
	}
	barrier := tokenQuotaBarrier(id)
	barrier.Lock()
	defer barrier.Unlock()
	reserved := true
	if unlimited {
		if err := applyTokenQuotaDelta(DB, id, -quota); err != nil {
			return false, err
		}
	} else {
		var err error
		reserved, err = reserveTokenQuotaDB(id, quota)
		if err != nil {
			return false, err
		}
		if !reserved {
			if err := DB.Select("id").Take(&Token{}, "id = ?", id).Error; err != nil {
				return false, err
			}
		}
	}
	syncTokenQuotaCache(id, key)
	return reserved, nil
}
