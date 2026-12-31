package model

import (
	"context"
	"slices"
	"strconv"
	"time"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
)

const statsEventMetadataLimit = 10000

type StatsEventRequest struct {
	Scope          string       `json:"scope"`
	Dataset        string       `json:"dataset"`
	Range          StatsRange   `json:"range"`
	Filters        StatsFilters `json:"filters"`
	PageSize       int          `json:"page_size"`
	IncludeTotal   bool         `json:"include_total"`
	IncludeOutcome bool         `json:"include_outcome"`
	Cursor         string       `json:"cursor"`
	Order          string       `json:"order"`
	Mode           string       `json:"mode"`
}

type statsEventPosition struct {
	CreatedAt int64
	ID        int
}

func (f StatsFilters) matchesErrorMetadata(fact StatsFact) bool {
	return (len(f.StatusCodes) == 0 || slices.Contains(f.StatusCodes, fact.StatusCode)) &&
		(len(f.ErrorTypes) == 0 || slices.Contains(f.ErrorTypes, fact.ErrorType)) &&
		(len(f.ErrorCodes) == 0 || slices.Contains(f.ErrorCodes, fact.ErrorCode))
}

// StatsEvents uses a fresh read transaction per page. Keyset pagination
// excludes the last item even on timestamp ties. Late arrivals may be visible
// on later pages, so the response explicitly reports live consistency.
func StatsEvents(ctx context.Context, access StatsAccess, req StatsEventRequest) (any, error) {
	if req.Scope == "" {
		req.Scope = "self"
	}
	if (req.Scope == "all") != (access.Owner == 0) || (req.Scope != "self" && req.Scope != "all") {
		return nil, ErrStatsForbidden
	}
	if common.UsingLogDatabase(common.DatabaseTypeClickHouse) || (req.Mode != "" && req.Mode != "live") {
		return nil, ErrStatsUnsupported
	}
	req.Mode = "live"
	if req.Range.Start <= 0 || req.Range.End <= req.Range.Start || req.Range.End > time.Now().Unix() ||
		req.Range.End-req.Range.Start > access.MaxRange || req.PageSize < 0 || req.PageSize > 100 {
		return nil, ErrStatsInvalid
	}
	if req.PageSize == 0 {
		req.PageSize = 50
	}
	switch req.Order {
	case "", "newest", "desc":
		req.Order = "desc"
	case "oldest", "asc":
		req.Order = "asc"
	default:
		return nil, ErrStatsInvalid
	}
	var eventType int
	switch req.Dataset {
	case "consumption":
		if !common.LogConsumeEnabled {
			return nil, ErrStatsNotReady
		}
		eventType = LogTypeConsume
	case "errors":
		eventType = LogTypeError
	case "refund":
		eventType = LogTypeRefund
	default:
		return nil, ErrStatsUnsupported
	}
	if err := validateStatsFilters(access, req.Filters, req.Dataset); err != nil {
		return nil, err
	}
	var after statsEventPosition
	if req.Cursor != "" {
		cursor := req.Cursor
		req.Cursor = ""
		if err := readStatsCursor(cursor, access, req, &after); err != nil {
			return nil, err
		}
	}
	var logs []*Log
	var total int64
	var outcomes map[int]StatsQualityOutcome
	err := statsReadTx(ctx, func(tx *gorm.DB) error {
		since, err := StatsRetainedSince(tx)
		if err != nil {
			return err
		}
		if req.Range.Start < since {
			return ErrStatsCoverage
		}
		logs, total, err = statsEventPage(tx, access, req, eventType, after)
		if err != nil {
			return err
		}
		if req.IncludeOutcome {
			outcomes, err = StatsQualityOutcomes(tx, logs[:min(req.PageSize, len(logs))])
		}
		return err
	})
	if err != nil {
		return nil, err
	}

	page := map[string]any{"has_more": len(logs) > req.PageSize}
	if req.IncludeTotal {
		page["total"] = strconv.FormatInt(total, 10)
	}
	if len(logs) > req.PageSize {
		logs = logs[:req.PageSize]
		last := logs[len(logs)-1]
		cursor, err := signStatsCursor(access, req, statsEventPosition{last.CreatedAt, last.Id})
		if err != nil {
			return nil, err
		}
		page["next_cursor"] = cursor
	}
	items := make([]map[string]any, 0, len(logs))
	for _, log := range logs {
		item := statsEventItem(access, log)
		if req.IncludeOutcome {
			item["final_outcome"], item["recovered_by_retry"] = nil, nil
			if result, ok := outcomes[log.Id]; ok {
				item["final_outcome"], item["recovered_by_retry"] = result.FinalOutcome, result.RecoveredByRetry
			}
		}
		items = append(items, item)
	}
	coverage := statsLogCoverage(eventType, req.Range.Start, req.Range.End)
	coverage.RawTailIncluded = true
	return map[string]any{
		"scope": req.Scope, "dataset": req.Dataset, "mode": req.Mode, "observed_at": time.Now().Unix(),
		"items": items, "page": page, "coverage": coverage,
	}, ctx.Err()
}

// Share the public projection with activity queries. Never return raw log IDs,
// IPs, upstream messages, or the unstructured "other" document.
func statsEventItem(access StatsAccess, log *Log) map[string]any {
	f := statsFactFromLog(log)
	item := map[string]any{"created_at": log.CreatedAt, "request_id": log.RequestId}
	for _, field := range []string{"user_id", "token_id", "model", "usage_group", "is_stream"} {
		item[field] = statsDimension(&f, field)
	}
	if access.Channel {
		item["channel_id"] = statsDimension(&f, "channel_id")
	}
	switch log.Type {
	case LogTypeConsume:
		item["quota"] = strconv.Itoa(log.Quota)
		item["prompt_tokens"] = strconv.Itoa(log.PromptTokens)
		item["completion_tokens"] = strconv.Itoa(log.CompletionTokens)
	case LogTypeRefund:
		item["refund_quota"] = strconv.Itoa(log.Quota)
	case LogTypeError:
		for _, field := range []string{"status_code", "error_type", "error_code"} {
			item[field] = statsDimension(&f, field)
		}
	}
	return item
}

// Error metadata is stored in text JSON with no portable indexed predicate.
// Stream a bounded number of candidates and fail closed if we cannot prove
// the requested page or count. Only an explicit total requires a full count.
func statsEventPage(tx *gorm.DB, access StatsAccess, req StatsEventRequest, eventType int, after statsEventPosition) ([]*Log, int64, error) {
	f := req.Filters
	metadata := len(f.StatusCodes)+len(f.ErrorTypes)+len(f.ErrorCodes) > 0
	countInStream := metadata && req.IncludeTotal
	base := tx.Model(&Log{}).Where("type = ? AND created_at >= ? AND created_at < ?", eventType, req.Range.Start, req.Range.End)
	base = applyStatsFilters(base, access, f, false).Session(&gorm.Session{})
	var total int64
	if req.IncludeTotal && !metadata {
		usedRollup := false
		if eventType == LogTypeConsume && f.UserIDs == nil && f.TokenIDs == nil && f.ChannelIDs == nil &&
			f.Models == nil && f.UsageGroups == nil && f.IsStream == nil && f.RequestID == "" {
			var err error
			total, usedRollup, err = statsLogCount(tx, access.Owner, LogFilter{
				Type: eventType, StartTimestamp: req.Range.Start, EndTimestamp: req.Range.End - 1,
			})
			if err != nil {
				return nil, 0, err
			}
		}
		if !usedRollup {
			if err := base.Count(&total).Error; err != nil {
				return nil, 0, err
			}
		}
	}
	ascending := req.Order == "asc"
	order := "created_at DESC, id DESC"
	if ascending {
		order = "created_at ASC, id ASC"
	}
	if after.ID != 0 && !countInStream {
		if ascending {
			base = base.Where("created_at >= ? AND (created_at > ? OR id > ?)", after.CreatedAt, after.CreatedAt, after.ID)
		} else {
			base = base.Where("created_at <= ? AND (created_at < ? OR id < ?)", after.CreatedAt, after.CreatedAt, after.ID)
		}
	}
	fields := []string{"id", "type", "created_at", "request_id", "user_id", "token_id", "channel_id", "model_name", "group", "is_stream"}
	if eventType == LogTypeError {
		fields = append(fields, "other")
		if !metadata && common.UsingLogDatabase(common.DatabaseTypeSQLite) {
			// A model index can require sorting. Fetch the JSON only for the
			// matching page rather than carrying it through that sort.
			ids := base.Select("id").Order(order).Limit(req.PageSize + 1)
			base = tx.Model(&Log{}).Where("id IN (?)", ids)
		}
	} else {
		fields = append(fields, "quota", "prompt_tokens", "completion_tokens")
	}
	query := base.Select(fields).Order(order)
	logs := make([]*Log, 0, req.PageSize+1)
	if !metadata {
		err := query.Limit(req.PageSize + 1).Find(&logs).Error
		return logs, total, err
	}
	rows, err := query.Limit(statsEventMetadataLimit + 1).Rows()
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	for seen := 0; rows.Next(); seen++ {
		if seen >= statsEventMetadataLimit {
			return nil, 0, ErrStatsComplex
		}
		var log Log
		if err := tx.ScanRows(rows, &log); err != nil {
			return nil, 0, err
		}
		if !f.matchesErrorMetadata(statsFactFromLog(&log)) {
			continue
		}
		total++
		if countInStream && after.ID != 0 {
			later := log.CreatedAt > after.CreatedAt || log.CreatedAt == after.CreatedAt && log.Id > after.ID
			if log.Id == after.ID || ascending != later {
				continue
			}
		}
		if len(logs) <= req.PageSize {
			logs = append(logs, &log)
		}
		if len(logs) > req.PageSize && !countInStream {
			break
		}
	}
	if err := rows.Err(); err != nil {
		return nil, 0, reportDirectDatabaseError(tx, err)
	}
	return logs, total, nil
}
