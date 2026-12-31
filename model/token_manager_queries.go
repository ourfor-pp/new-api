package model

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
)

type TokenSnapshot struct {
	AccessedTime int64 `json:"accessed_time"`
	TokenUsageIdentity
	Name           string `json:"name"`
	Status         int    `json:"status"`
	ExpiredTime    int64  `json:"expired_time"`
	RemainQuota    int64  `json:"remain_quota,string"`
	UsedQuota      int64  `json:"used_quota,string"`
	UnlimitedQuota bool   `json:"unlimited_quota"`
	ObservedAt     string `json:"observed_at"`
}
type TokenSnapshots struct {
	Items      []TokenSnapshot `json:"items"`
	MissingIDs []int           `json:"missing_ids"`
}

func ReadTokenSnapshots(ctx context.Context, owner int, ids []int) (TokenSnapshots, error) {
	result := TokenSnapshots{Items: []TokenSnapshot{}, MissingIDs: []int{}}
	if owner <= 0 || len(ids) < 1 || len(ids) > 100 {
		return result, ErrTokenUsageInvalid
	}
	seen := map[int]bool{}
	for _, id := range ids {
		if id <= 0 || seen[id] {
			return result, ErrTokenUsageInvalid
		}
		seen[id] = true
	}
	var owned []Token
	if err := DB.WithContext(ctx).Where("id IN ? AND user_id = ?", ids, owner).Find(&owned).Error; err != nil {
		return result, err
	}
	byID := make(map[int]Token, len(owned))
	for _, token := range owned {
		byID[token.Id] = token
	}
	for _, id := range ids {
		token, exists := byID[id]
		if !exists {
			result.MissingIDs = append(result.MissingIDs, id)
			continue
		}
		if common.RedisEnabled || common.BatchUpdateEnabled {
			// 热缓存直接给出当前余额，避免每个目标都重新读库或强制结转消费。
			hit := false
			if common.RedisEnabled {
				barrier := tokenQuotaBarrier(id)
				barrier.Lock()
				cached, err := cacheGetTokenByKey(token.Key)
				if err == nil && cached.Id == id && cached.UserId == owner {
					token = *cached
					hit = true
				}
				barrier.Unlock()
			}
			if !hit {
				current, err := readCurrentTokenSnapshot(ctx, owner, id)
				if errors.Is(err, gorm.ErrRecordNotFound) {
					result.MissingIDs = append(result.MissingIDs, id)
					continue
				}
				if err != nil {
					return result, err
				}
				token = current
			}
		}
		result.Items = append(result.Items, TokenSnapshot{TokenUsageIdentity: tokenUsageIdentity(&token), Name: token.Name, Status: token.Status, ExpiredTime: token.ExpiredTime, AccessedTime: token.AccessedTime, RemainQuota: int64(token.RemainQuota), UsedQuota: int64(token.UsedQuota), UnlimitedQuota: token.UnlimitedQuota, ObservedAt: time.Now().UTC().Format(time.RFC3339Nano)})
	}

	return result, nil
}

type TokenHistoryItem struct {
	Group     string `json:"group" gorm:"column:usage_group"`
	TokenName string `json:"token_name"`
	TokenUsageLog
	IsStream  bool   `json:"is_stream"`
	RequestID string `json:"request_id" gorm:"column:request_id"`
}
type TokenUsageHistory struct {
	TokenUsageIdentity
	Items    []TokenHistoryItem `json:"items"`
	Total    int64              `json:"total,string"`
	Page     int                `json:"page"`
	PageSize int                `json:"page_size"`
	Snapshot string             `json:"snapshot"`
}

func ReadTokenUsageHistory(ctx context.Context, owner, id, page, pageSize int, snapshot string, now time.Time) (TokenUsageHistory, error) {
	result := TokenUsageHistory{Items: []TokenHistoryItem{}, Page: page, PageSize: pageSize}
	if len(snapshot) > 128 || id <= 0 || owner <= 0 || page < 1 || page > 100000 || pageSize < 1 || pageSize > 100 {
		return result, ErrTokenUsageInvalid
	}
	var token Token
	if err := DB.WithContext(ctx).Where("id = ? AND user_id = ?", id, owner).First(&token).Error; err != nil {
		return result, err
	}
	result.TokenUsageIdentity = tokenUsageIdentity(&token)
	if !common.LogConsumeEnabled {
		return result, ErrTokenUsageLogsDisabled
	}
	if common.UsingLogDatabase(common.DatabaseTypeClickHouse) {
		return result, ErrTokenUsageUnsupported
	}
	query := LOG_DB.WithContext(ctx).Model(&Log{}).Where("token_id = ? AND user_id = ? AND type = ?", id, owner, LogTypeConsume)
	var maxID int64
	through := now.Unix()
	if snapshot == "" {
		if err := query.Select("COALESCE(MAX(id),0)").Scan(&maxID).Error; err != nil {
			return result, err
		}
	} else {
		data, err := base64.RawURLEncoding.DecodeString(snapshot)
		if err != nil {
			return result, ErrTokenUsageInvalid
		}
		timePart, idPart, ok := strings.Cut(string(data), ":")
		if !ok {
			return result, ErrTokenUsageInvalid
		}
		through, err = strconv.ParseInt(timePart, 10, 64)
		if err != nil || through <= 0 || through > now.Unix() {
			return result, ErrTokenUsageInvalid
		}
		maxID, err = strconv.ParseInt(idPart, 10, 64)
		if err != nil || maxID < 0 {
			return result, ErrTokenUsageInvalid
		}
	}
	result.Snapshot = base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf("%d:%d", through, maxID)))
	query = LOG_DB.WithContext(ctx).Model(&Log{}).Where("token_id = ? AND user_id = ? AND type = ? AND created_at < ? AND id <= ?", id, owner, LogTypeConsume, through, maxID)
	if err := query.Count(&result.Total).Error; err != nil {
		return result, err
	}
	groupColumn := "`group`"
	if common.UsingLogDatabase(common.DatabaseTypePostgreSQL) {
		groupColumn = "\"group\""
	}
	err := query.Select("id,created_at,token_name,model_name,quota,prompt_tokens,completion_tokens,use_time,is_stream,request_id," + groupColumn + " AS usage_group").Order("created_at DESC, id DESC").Limit(pageSize).Offset((page - 1) * pageSize).Scan(&result.Items).Error
	return result, err
}

type ManagerUsageBucket struct {
	CreatedAt int64  `json:"created_at"`
	ModelName string `json:"model_name"`
	Quota     int64  `json:"quota,string"`
	Requests  int64  `json:"requests,string"`
}
type ManagerUsageFlow struct {
	TokenName string `json:"token_name"`
	TokenID   int    `json:"token_id"`
	Quota     int64  `json:"quota,string"`
	Requests  int64  `json:"requests,string"`
}
type ManagerRecentUsage struct {
	TokenHistoryItem
	TokenID int `json:"token_id"`
}
type ManagerUsageSummary struct {
	Sources      map[string]string    `json:"sources"`
	UserID       int                  `json:"user_id"`
	Through      string               `json:"through"`
	Trend        []ManagerUsageBucket `json:"trend"`
	Flow         []ManagerUsageFlow   `json:"flow"`
	SevenDayFlow []ManagerUsageFlow   `json:"seven_day_flow"`
	Recent       []ManagerRecentUsage `json:"recent"`
}

func ReadManagerUsageSummary(ctx context.Context, owner int, start, end, sevenStart int64, bucket int, now time.Time) (ManagerUsageSummary, error) {
	result := ManagerUsageSummary{Sources: map[string]string{"trend": "", "flow": "", "seven_day_flow": "", "recent": ""}, UserID: owner, Trend: []ManagerUsageBucket{}, Flow: []ManagerUsageFlow{}, SevenDayFlow: []ManagerUsageFlow{}, Recent: []ManagerRecentUsage{}}
	if owner <= 0 || start <= 0 || end < start || end > now.Unix() || end-start > 31*86400 || sevenStart <= 0 || sevenStart >= end || end-sevenStart > 8*86400 || (bucket != 3600 && bucket != 86400) {
		return result, ErrTokenUsageInvalid
	}
	if !common.LogConsumeEnabled {
		return result, ErrTokenUsageLogsDisabled
	}
	if common.UsingLogDatabase(common.DatabaseTypeClickHouse) {
		return result, ErrTokenUsageUnsupported
	}
	var maxID int64
	if err := LOG_DB.WithContext(ctx).Model(&Log{}).Where("user_id = ? AND type = ?", owner, LogTypeConsume).Select("COALESCE(MAX(id),0)").Scan(&maxID).Error; err != nil {
		return result, err
	}
	// 统一截止秒和日志上界；后续写入的迟到日志也不会混进这次查询的另一块统计。
	result.Through = time.Unix(end, 0).UTC().Format(time.RFC3339)
	base := LOG_DB.WithContext(ctx).Model(&Log{}).Where("user_id = ? AND type = ? AND created_at < ? AND id <= ?", owner, LogTypeConsume, end, maxID)
	bucketExpression := fmt.Sprintf("created_at - ((created_at + 28800) %% %d)", bucket)

	err := base.Session(&gorm.Session{}).Where("created_at >= ?", start).Select(bucketExpression + " AS created_at, model_name, COALESCE(SUM(quota),0) AS quota, COUNT(*) AS requests").Group(bucketExpression + ", model_name").Order("created_at,model_name").Limit(10001).Scan(&result.Trend).Error
	if err != nil || len(result.Trend) > 10000 {
		result.Trend = []ManagerUsageBucket{}
		result.Sources["trend"] = "消费趋势暂不可用"
	}
	err = base.Session(&gorm.Session{}).Where("created_at >= ?", start).Select("token_id, MAX(token_name) AS token_name, COALESCE(SUM(quota),0) AS quota, COUNT(*) AS requests").Group("token_id").Order("token_id").Limit(10001).Scan(&result.Flow).Error
	if err != nil || len(result.Flow) > 10000 {
		result.Flow = []ManagerUsageFlow{}
		result.Sources["flow"] = "消费汇总暂不可用"
	}
	err = base.Session(&gorm.Session{}).Where("created_at >= ?", sevenStart).Select("token_id, MAX(token_name) AS token_name, COALESCE(SUM(quota),0) AS quota, COUNT(*) AS requests").Group("token_id").Order("token_id").Limit(10001).Scan(&result.SevenDayFlow).Error
	if err != nil || len(result.SevenDayFlow) > 10000 {
		result.SevenDayFlow = []ManagerUsageFlow{}
		result.Sources["seven_day_flow"] = "七日消费暂不可用"
	}
	err = base.Session(&gorm.Session{}).Select("id,token_id,token_name,created_at,model_name,quota,prompt_tokens,completion_tokens,use_time,is_stream,request_id").Order("created_at DESC, id DESC").Limit(10).Scan(&result.Recent).Error
	if err != nil {
		result.Recent = []ManagerRecentUsage{}
		result.Sources["recent"] = "最近消费暂不可用"
	}
	return result, nil
}

var ErrCostRangeTooLarge = errors.New("cost breakdown exceeds row limit")

type ManagerChannelInfo struct {
	ID     int    `json:"id"`
	Name   string `json:"name"`
	Type   int    `json:"type"`
	Status int    `json:"status"`
}

type ManagerCostBucket struct {
	CreatedAt        int64  `json:"created_at"`
	ChannelID        int    `json:"channel_id"`
	ModelName        string `json:"model_name"`
	Quota            int64  `json:"quota,string"`
	Requests         int64  `json:"requests,string"`
	PromptTokens     int64  `json:"prompt_tokens,string"`
	CompletionTokens int64  `json:"completion_tokens,string"`
}

type ManagerCostBreakdown struct {
	UserID   int                  `json:"user_id"`
	Scope    string               `json:"scope"`
	Through  string               `json:"through"`
	Channels []ManagerChannelInfo `json:"channels"`
	Items    []ManagerCostBucket  `json:"items"`
}

func ReadManagerCostBreakdown(ctx context.Context, owner int, role int, start, end int64, bucket int, now time.Time) (ManagerCostBreakdown, error) {
	scope := "owner"
	if role >= common.RoleAdminUser {
		scope = "all"
	}
	result := ManagerCostBreakdown{
		UserID:   owner,
		Scope:    scope,
		Channels: []ManagerChannelInfo{},
		Items:    []ManagerCostBucket{},
	}
	maxSpan := int64(31 * 86400)
	if bucket == 86400 {
		maxSpan = int64(366 * 86400)
	}
	if owner <= 0 || start <= 0 || end < start || end > now.Unix()+60 || (bucket != 3600 && bucket != 86400) || end-start > maxSpan {
		return result, ErrTokenUsageInvalid
	}
	if !common.LogConsumeEnabled {
		return result, ErrTokenUsageLogsDisabled
	}
	if common.UsingLogDatabase(common.DatabaseTypeClickHouse) {
		return result, ErrTokenUsageUnsupported
	}
	result.Through = time.Unix(end, 0).UTC().Format(time.RFC3339)
	bucketExpression := fmt.Sprintf("created_at - ((created_at + 28800) %% %d)", bucket)
	// 与消费日志列表保持一致：只汇总消费行，补扣独立计数，退款和 Key 调额不参与。
	base := LOG_DB.WithContext(ctx).Model(&Log{}).Where("type = ? AND created_at >= ? AND created_at < ?", LogTypeConsume, start, end)
	if scope != "all" {
		base = base.Where("user_id = ?", owner)
	}
	if err := base.Select(bucketExpression + " AS created_at, channel_id, model_name, COALESCE(SUM(quota),0) AS quota, COUNT(*) AS requests, COALESCE(SUM(prompt_tokens),0) AS prompt_tokens, COALESCE(SUM(completion_tokens),0) AS completion_tokens").
		Group(bucketExpression + ", channel_id, model_name").
		Order("created_at, channel_id, model_name").
		Limit(50001).
		Scan(&result.Items).Error; err != nil {
		return result, err
	}
	if len(result.Items) > 50000 {
		return result, ErrCostRangeTooLarge
	}
	if scope == "all" {
		if err := DB.WithContext(ctx).Model(&Channel{}).Select("id, name, type, status").Order("id ASC").Scan(&result.Channels).Error; err != nil {
			return result, err
		}
	}
	if result.Channels == nil {
		result.Channels = []ManagerChannelInfo{}
	}
	if result.Items == nil {
		result.Items = []ManagerCostBucket{}
	}
	return result, nil
}
