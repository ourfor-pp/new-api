package model

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
)

var ErrTokenUsageInvalid = errors.New("积分统计参数无效")
var ErrTokenUsageLogsDisabled = errors.New("消费日志未开启，统计暂不可用")
var ErrTokenUsageUnsupported = errors.New("当前日志存储不支持稳定的令牌消费明细")

type TokenUsageIdentity struct {
	TokenID          int    `json:"token_id"`
	UserID           int    `json:"user_id"`
	TokenFingerprint string `json:"token_fingerprint"`
}
type TokenUsageOverview struct {
	TokenUsageIdentity
	TotalAvailable int64 `json:"total_available,string"`
	TotalUsed      int64 `json:"total_used,string"`
	TotalGranted   int64 `json:"total_granted,string"`
}
type TokenUsageDay struct {
	Date     string `json:"date"`
	Quota    int64  `json:"quota,string"`
	Requests int64  `json:"requests,string"`
}
type TokenUsageDaily struct {
	TokenUsageIdentity
	Timezone   string          `json:"timezone"`
	Days       []TokenUsageDay `json:"days"`
	TotalQuota int64           `json:"total_quota,string"`
	Through    string          `json:"through"`
}
type TokenUsageLog struct {
	ID               int64  `json:"id,string" gorm:"column:id"`
	CreatedAt        int64  `json:"created_at"`
	ModelName        string `json:"model_name"`
	Quota            int64  `json:"quota,string"`
	PromptTokens     int64  `json:"prompt_tokens,string"`
	CompletionTokens int64  `json:"completion_tokens,string"`
	UseTime          int    `json:"use_time"`
}
type TokenUsageLogs struct {
	TokenUsageIdentity
	Items   []TokenUsageLog `json:"items"`
	Through string          `json:"through"`
}

func tokenUsageIdentity(token *Token) TokenUsageIdentity {
	return TokenUsageIdentity{TokenID: token.Id, UserID: token.UserId, TokenFingerprint: fmt.Sprintf("%x", sha256.Sum256([]byte(token.Key)))}
}

func ReadTokenUsageOverview(ctx context.Context, owner, id int) (TokenUsageOverview, error) {
	token, err := readCurrentTokenSnapshot(ctx, owner, id)
	if err != nil {
		return TokenUsageOverview{}, err
	}
	current := token
	available, used := int64(current.RemainQuota), int64(current.UsedQuota)
	if (used > 0 && available > math.MaxInt64-used) || (used < 0 && available < math.MinInt64-used) {
		return TokenUsageOverview{}, ErrTokenUsageInvalid
	}
	return TokenUsageOverview{TokenUsageIdentity: tokenUsageIdentity(&token), TotalAvailable: available, TotalUsed: used, TotalGranted: available + used}, nil
}

// 查询令牌的当前快照，结转待落库消费并优先读取缓存的实时额度。
func readCurrentTokenSnapshot(ctx context.Context, owner, id int) (Token, error) {
	barrier := tokenQuotaBarrier(id)
	barrier.Lock()
	defer barrier.Unlock()
	var token Token
	if err := DB.WithContext(ctx).Where("id = ? AND user_id = ?", id, owner).First(&token).Error; err != nil {
		return Token{}, err
	}
	// 读取只结转该令牌已发生的消费，不产生新的额度变动。
	if err := flushTokenQuotaBatch(id); err != nil {
		return Token{}, err
	}
	current := token
	cached := false
	if common.RedisEnabled {
		if snapshot, err := cacheGetTokenByKey(token.Key); err == nil && snapshot.Id == id && snapshot.UserId == owner {
			current = *snapshot
			cached = true
		}
	}
	if !cached {
		if err := DB.WithContext(ctx).Where("id = ? AND user_id = ?", id, owner).First(&current).Error; err != nil {
			return Token{}, err
		}
	}
	return current, nil
}

func ReadTokenUsageDaily(ctx context.Context, owner, id, days int, now time.Time) (TokenUsageDaily, error) {
	if owner <= 0 || id <= 0 || (days != 7 && days != 30) {
		return TokenUsageDaily{}, ErrTokenUsageInvalid
	}
	var token Token
	if err := DB.WithContext(ctx).Where("id = ? AND user_id = ?", id, owner).First(&token).Error; err != nil {
		return TokenUsageDaily{}, err
	}
	if !common.LogConsumeEnabled {
		return TokenUsageDaily{}, ErrTokenUsageLogsDisabled
	}
	location := time.FixedZone("Asia/Shanghai", 8*60*60)
	local := now.In(location)
	today := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, location)
	start := today.AddDate(0, 0, -days+1)
	through := now.UTC().Truncate(time.Second)
	// 不拉取逐条日志；三种关系数据库直接按上海自然日聚合。
	var rows []struct {
		DayStart int64
		Quota    int64
		Requests int64
	}
	readDays := func(tx *gorm.DB) error {
		base, count, err := legacyConsumptionRows(tx, owner, id, start.Unix(), through.Unix(), consumptionNumbers)
		if err != nil {
			return err
		}
		return base.Select("created_at - ((created_at + 28800) % 86400) AS day_start, COALESCE(SUM(quota),0) AS quota, " + count + " AS requests").
			Group("day_start").Order("day_start").Scan(&rows).Error
	}
	var err error
	if common.UsingLogDatabase(common.DatabaseTypeClickHouse) {
		err = readDays(LOG_DB.WithContext(ctx))
	} else {
		err = statsReadTx(ctx, readDays)
	}
	if err != nil {
		return TokenUsageDaily{}, err
	}
	result := TokenUsageDaily{TokenUsageIdentity: tokenUsageIdentity(&token), Timezone: "Asia/Shanghai", Days: make([]TokenUsageDay, days), Through: through.Format(time.RFC3339)}
	for i := range days {
		result.Days[i].Date = start.AddDate(0, 0, i).Format("2006-01-02")
	}
	for _, row := range rows {
		index := int((row.DayStart - start.Unix()) / 86400)
		if index < 0 || index >= days || row.Requests < 0 {
			return TokenUsageDaily{}, ErrTokenUsageInvalid
		}
		if (row.Quota > 0 && result.TotalQuota > math.MaxInt64-row.Quota) || (row.Quota < 0 && result.TotalQuota < math.MinInt64-row.Quota) {
			return TokenUsageDaily{}, ErrTokenUsageInvalid
		}
		result.Days[index].Quota = row.Quota
		result.Days[index].Requests = row.Requests
		result.TotalQuota += row.Quota
	}
	return result, nil
}

func ReadTokenUsageLogs(ctx context.Context, owner, id, limit int, now time.Time) (TokenUsageLogs, error) {
	if limit < 1 || limit > 200 {
		return TokenUsageLogs{}, ErrTokenUsageInvalid
	}
	var token Token
	if err := DB.WithContext(ctx).Where("id = ? AND user_id = ?", id, owner).First(&token).Error; err != nil {
		return TokenUsageLogs{}, err
	}
	if !common.LogConsumeEnabled {
		return TokenUsageLogs{}, ErrTokenUsageLogsDisabled
	}
	// ClickHouse 历史 id 恒为零，不能伪造稳定编号交给客户端。
	if common.UsingLogDatabase(common.DatabaseTypeClickHouse) {
		return TokenUsageLogs{}, ErrTokenUsageUnsupported
	}
	result := TokenUsageLogs{TokenUsageIdentity: tokenUsageIdentity(&token), Items: []TokenUsageLog{}, Through: now.UTC().Truncate(time.Second).Format(time.RFC3339)}
	err := LOG_DB.WithContext(ctx).Model(&Log{}).Select("id,created_at,model_name,quota,prompt_tokens,completion_tokens,use_time").
		Where("token_id = ? AND user_id = ? AND type = ? AND created_at < ?", id, owner, LogTypeConsume, now.Unix()).Order("created_at DESC, id DESC").Limit(limit).Scan(&result.Items).Error
	return result, err
}
