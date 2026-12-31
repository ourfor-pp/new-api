package model

import (
	"context"
	"database/sql"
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
	var maxID int64
	through := now.Unix()
	if snapshot != "" {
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
	err := statsReadTx(ctx, func(tx *gorm.DB) error {
		base := legacyConsumptionScope(tx.Model(&Log{}), owner, id).Where("type = ?", LogTypeConsume).Session(&gorm.Session{})
		project := StatsRollupEnabled()
		if snapshot == "" {
			if err := base.Select("COALESCE(MAX(id),0)").Scan(&maxID).Error; err != nil {
				return err
			}
		} else if project {
			// A late insert can predate through. Only count published hours
			// after proving no newer consumption exists for this token.
			var newer int64
			if err := base.Where("id > ?", maxID).Select("id").Order("id DESC").Limit(1).Scan(&newer).Error; err != nil {
				return err
			}
			project = newer == 0
		}
		result.Snapshot = base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf("%d:%d", through, maxID)))
		query := base.Where("created_at < ? AND id <= ?", through, maxID)
		if project {
			var err error
			result.Total, project, err = statsConsumptionCount(tx, owner, id, 0, through)
			if err != nil {
				return err
			}
		}
		if !project {
			if err := query.Count(&result.Total).Error; err != nil {
				return err
			}
		}
		return query.Select("id,created_at,token_name,model_name,quota,prompt_tokens,completion_tokens,use_time,is_stream,request_id," + tx.Statement.Quote("group") + " AS usage_group").
			Order("created_at DESC, id DESC").Limit(pageSize).Offset((page - 1) * pageSize).Scan(&result.Items).Error
	})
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

// A zero start includes the entire retained log. Counts require the original
// query again when the planner cannot cover the exact window.
func statsConsumptionCount(tx *gorm.DB, owner, tokenID int, start, end int64) (int64, bool, error) {
	source, err := statsConsumptionRows(tx, owner, tokenID, start, end, consumptionNumbers)
	if errors.Is(err, ErrStatsNotReady) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	var count int64
	err = source.Select("COALESCE(SUM(event_count),0)").Scan(&count).Error
	return count, true, err
}

// GROUP BY model_name and MAX(token_name) must retain the old columns' sort
// rules. Check once on initialization. SQLite exposes no column collation in
// table_info, so conservatively use raw logs for tables with explicit COLLATE.
func managerLabelsCompatible(db *gorm.DB) bool {
	logs := db.NamingStrategy.TableName("Log")
	hours := db.NamingStrategy.TableName("statsUsageHour")
	var query string
	switch {
	case common.UsingLogDatabase(common.DatabaseTypeSQLite):
		query = `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name IN (?, ?)
			AND instr(upper(sql), 'COLLATE') = 0`
	case common.UsingLogDatabase(common.DatabaseTypeMySQL):
		query = `SELECT COUNT(*) FROM information_schema.columns l
			JOIN information_schema.columns h ON h.table_schema = l.table_schema
				AND h.column_name = l.column_name AND h.collation_name = l.collation_name
			WHERE l.table_schema = DATABASE() AND l.table_name = ? AND h.table_name = ?
				AND l.column_name IN ('model_name', 'token_name')`
	case common.UsingLogDatabase(common.DatabaseTypePostgreSQL):
		query = `SELECT COUNT(*) FROM pg_attribute l JOIN pg_attribute h
			ON h.attname = l.attname AND h.attcollation = l.attcollation
			WHERE l.attrelid = to_regclass(?) AND h.attrelid = to_regclass(?)
				AND l.attname IN ('model_name', 'token_name')`
	default:
		return false
	}
	var matched int64
	if err := db.Raw(query, logs, hours).Scan(&matched).Error; err != nil {
		common.SysError(common.LogText("failed to check statistics label collations, using raw logs: %v", err))
		return false
	}
	return matched == 2
}

func legacyConsumptionScope(rows *gorm.DB, owner, tokenID int) *gorm.DB {
	if tokenID != 0 {
		rows = rows.Where("token_id = ?", tokenID)
		if owner != 0 && common.UsingLogDatabase(common.DatabaseTypeSQLite) {
			// Without ANALYZE, SQLite may choose the owner index and walk
			// every sibling token. Leave the ownership test as a residual
			// predicate so the token/time index drives this lookup.
			return rows.Where("(user_id = ?) IS TRUE", owner)
		}
	}
	if owner != 0 {
		rows = rows.Where("user_id = ?", owner)
	}
	return rows
}

type consumptionProjection int

const (
	consumptionNumbers consumptionProjection = iota
	consumptionTrend
	consumptionFlow
	consumptionCost
)

// Only the publication lookup is optional. Isolate it with the same
// PostgreSQL savepoint as independent report sections so the original
// query can still run in this snapshot when a statistics table is lost.
func legacyConsumptionRanges(tx *gorm.DB, start, end int64) ([]statsFactRange, error) {
	if start <= 0 {
		return nil, ErrStatsNotReady
	}
	var ranges []statsFactRange
	var planErr error
	err := readManagerSection(tx, func(db *gorm.DB) error {
		ranges, planErr = statsFactRanges(db, start, end)
		if errors.Is(planErr, ErrStatsNotReady) {
			return nil
		}
		return planErr
	})
	if err != nil {
		if ctxErr := tx.Statement.Context.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		common.SysError(common.LogText("failed to read statistics publication, using raw logs: %v", err))
		return nil, nil
	}
	return ranges, planErr
}

// A published hour replaces only complete hours in [start, end). Select only
// the fields each section needs, including in both branches of a mixed UNION.
func statsConsumptionRows(tx *gorm.DB, owner, tokenID int, start, end int64, projection consumptionProjection) (*gorm.DB, error) {
	if projection != consumptionNumbers {
		if config := activeStatsRollup.Load(); config == nil || !config.labelsCompatible {
			return nil, ErrStatsNotReady
		}
	}
	ranges, err := legacyConsumptionRanges(tx, start, end)
	if errors.Is(err, ErrStatsNotReady) {
		// Probe the matching consumption index, not the oldest event on
		// the entire site. A missing start includes zero and negative times.
		first := legacyConsumptionScope(tx.Model(&Log{}), owner, tokenID).
			Where("type = ? AND created_at < ?", LogTypeConsume, end)
		if start != 0 {
			first = first.Where("created_at >= ?", start)
		}
		var oldest []int64
		if err := first.Order("created_at").Limit(1).Pluck("created_at", &oldest).Error; err != nil {
			return nil, err
		}
		if len(oldest) == 0 || oldest[0] <= 0 {
			return nil, ErrStatsNotReady
		}
		if firstHour := oldest[0] - oldest[0]%3600; firstHour > start && firstHour < end {
			ranges, err = legacyConsumptionRanges(tx, firstHour, end)
		}
	}
	if err != nil {
		return nil, err
	}
	if len(ranges) == 0 || (len(ranges) == 1 && !ranges[0].Ready) {
		return nil, ErrStatsNotReady
	}
	if projection != consumptionNumbers {
		// A nullable historical key is distinct from an empty label or zero
		// ID in SQL. Re-read the original rows if any projected hour lost
		// that distinction, even when only part of the report is projected.
		var projected *gorm.DB
		for _, span := range ranges {
			if !span.Ready {
				continue
			}
			if projected == nil {
				projected = tx.Where("bucket_start >= ? AND bucket_start < ?", span.Start, span.End)
			} else {
				projected = projected.Or("bucket_start >= ? AND bucket_start < ?", span.Start, span.End)
			}
		}
		var nullable int
		if err := tx.Model(&statsBucketState{}).Where(projected).
			Where("legacy_nulls IS NULL OR legacy_nulls = ?", true).
			Select("1").Limit(1).Scan(&nullable).Error; err != nil {
			return nil, err
		}
		if nullable != 0 {
			return nil, ErrStatsNotReady
		}
	}
	parts := make([]any, 0, len(ranges))
	hourly := "bucket_start AS created_at, quota_sum AS quota, event_count"
	raw := "created_at, quota, 1 AS event_count"
	switch projection {
	case consumptionTrend:
		hourly += ", model_name"
		raw += ", model_name"
	case consumptionFlow:
		hourly += ", token_id, token_name"
		raw += ", token_id, token_name"
	case consumptionCost:
		hourly += ", channel_id, model_name, prompt_tokens_sum AS prompt_tokens, completion_tokens_sum AS completion_tokens"
		raw += ", channel_id, model_name, prompt_tokens, completion_tokens"
	}
	for _, span := range ranges {
		var part *gorm.DB
		if span.Ready {
			// The plan checked publication in this transaction. Do not
			// re-read a process-wide flag after it chose the hour.
			part = tx.Model(&statsUsageHour{}).Select(hourly).
				Where("event_type = ? AND bucket_start >= ? AND bucket_start < ?", LogTypeConsume, span.Start, span.End)
		} else {
			part = tx.Model(&Log{}).Select(raw).
				Where("type = ? AND created_at >= ? AND created_at < ?", LogTypeConsume, span.Start, span.End)
		}
		parts = append(parts, legacyConsumptionScope(part, owner, tokenID))
	}
	return tx.Table("(?"+strings.Repeat(" UNION ALL ?", len(parts)-1)+") AS consumption", parts...), nil
}

// Existing endpoints must also work before backfill and with rollups disabled.
// Keep the original direct query then, without masking database errors.
func legacyConsumptionRows(tx *gorm.DB, owner, tokenID int, start, end int64, projection consumptionProjection) (*gorm.DB, string, error) {
	if StatsRollupEnabled() && start < end {
		rows, err := statsConsumptionRows(tx, owner, tokenID, start, end, projection)
		if !errors.Is(err, ErrStatsNotReady) {
			return rows, "SUM(event_count)", err
		}
	}
	rows := tx.Model(&Log{}).Where("type = ? AND created_at >= ? AND created_at < ?", LogTypeConsume, start, end)
	return legacyConsumptionScope(rows, owner, tokenID), "COUNT(*)", nil
}

// PostgreSQL aborts the transaction on any statement error. Give each section
// a savepoint so a failed query cannot invalidate its siblings' read snapshot.
func readManagerSection(tx *gorm.DB, read func(*gorm.DB) error) error {
	if err := tx.Statement.Context.Err(); err != nil {
		return err
	}
	if common.UsingLogDatabase(common.DatabaseTypePostgreSQL) {
		return tx.Transaction(read)
	}
	return read(tx)
}

func ReadManagerUsageSummary(ctx context.Context, owner int, start, end, sevenStart int64, bucket int, now time.Time) (ManagerUsageSummary, error) {
	result := ManagerUsageSummary{
		UserID: owner, Trend: []ManagerUsageBucket{}, Flow: []ManagerUsageFlow{}, SevenDayFlow: []ManagerUsageFlow{}, Recent: []ManagerRecentUsage{},
		Sources: map[string]string{
			"trend": "消费趋势暂不可用", "flow": "消费汇总暂不可用",
			"seven_day_flow": "七日消费暂不可用", "recent": "最近消费暂不可用",
		},
	}
	if owner <= 0 || start <= 0 || end < start || end > now.Unix() || end-start > 31*86400 || sevenStart <= 0 || sevenStart >= end || end-sevenStart > 8*86400 || (bucket != 3600 && bucket != 86400) {
		return result, ErrTokenUsageInvalid
	}
	if !common.LogConsumeEnabled {
		return result, ErrTokenUsageLogsDisabled
	}
	if common.UsingLogDatabase(common.DatabaseTypeClickHouse) {
		return result, ErrTokenUsageUnsupported
	}
	bucketExpression := fmt.Sprintf("created_at - ((created_at + 28800) %% %d)", bucket)

	// All four sections share one read snapshot, including publication state
	// and any late logs. Recent intentionally has no lower time bound.
	err := statsReadTx(ctx, func(tx *gorm.DB) error {
		result.Through = time.Unix(end, 0).UTC().Format(time.RFC3339)
		err := readManagerSection(tx, func(db *gorm.DB) error {
			base, count, err := legacyConsumptionRows(db, owner, 0, start, end, consumptionTrend)
			if err != nil {
				return err
			}
			return base.
				Select(bucketExpression + " AS created_at, model_name, COALESCE(SUM(quota),0) AS quota, " + count + " AS requests").
				Group(bucketExpression + ", model_name").Order("created_at,model_name").Limit(10001).Scan(&result.Trend).Error
		})
		if err != nil || len(result.Trend) > 10000 {
			result.Trend = []ManagerUsageBucket{}
		} else {
			result.Sources["trend"] = ""
		}
		for _, flow := range []struct {
			key  string
			from int64
			dst  *[]ManagerUsageFlow
		}{
			{"flow", start, &result.Flow},
			{"seven_day_flow", sevenStart, &result.SevenDayFlow},
		} {
			if flow.key == "seven_day_flow" && sevenStart == start && result.Sources["flow"] == "" {
				result.SevenDayFlow = result.Flow
				result.Sources["seven_day_flow"] = ""
				continue
			}
			err := readManagerSection(tx, func(db *gorm.DB) error {
				rows, count, err := legacyConsumptionRows(db, owner, 0, flow.from, end, consumptionFlow)
				if err != nil {
					return err
				}
				return rows.
					Select("token_id, MAX(token_name) AS token_name, COALESCE(SUM(quota),0) AS quota, " + count + " AS requests").
					Group("token_id").Order("token_id").Limit(10001).Scan(flow.dst).Error
			})
			if err != nil || len(*flow.dst) > 10000 {
				*flow.dst = []ManagerUsageFlow{}
			} else {
				result.Sources[flow.key] = ""
			}
		}
		err = readManagerSection(tx, func(db *gorm.DB) error {
			return db.Model(&Log{}).Where("user_id = ? AND type = ? AND created_at < ?", owner, LogTypeConsume, end).
				Select("id,token_id,token_name,created_at,model_name,quota,prompt_tokens,completion_tokens,use_time,is_stream,request_id").
				Order("created_at DESC, id DESC").Limit(10).Scan(&result.Recent).Error
		})
		if err != nil {
			result.Recent = []ManagerRecentUsage{}
			for _, message := range result.Sources {
				if message == "" {
					return nil
				}
			}
			// No section succeeded. Preserve the legacy service error.
			return err
		}
		result.Sources["recent"] = ""
		return nil
	})
	// database/sql rolls back a read-only transaction on deadline. Fully
	// consumed sections remain valid even when Commit can no longer run.
	if err != nil && ctx.Err() != nil && (errors.Is(err, ctx.Err()) || errors.Is(err, sql.ErrTxDone)) {
		for _, message := range result.Sources {
			if message == "" {
				return result, nil
			}
		}
	}
	return result, err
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
	filterOwner := owner
	if scope == "all" {
		filterOwner = 0
	}
	err := statsReadTx(ctx, func(tx *gorm.DB) error {
		base, count, err := legacyConsumptionRows(tx, filterOwner, 0, start, end, consumptionCost)
		if err != nil {
			return err
		}
		return base.Select(bucketExpression + " AS created_at, channel_id, model_name, COALESCE(SUM(quota),0) AS quota, " + count + " AS requests, COALESCE(SUM(prompt_tokens),0) AS prompt_tokens, COALESCE(SUM(completion_tokens),0) AS completion_tokens").
			Group(bucketExpression + ", channel_id, model_name").
			Order("created_at, channel_id, model_name").
			Limit(50001).
			Scan(&result.Items).Error
	})
	if err != nil {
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
