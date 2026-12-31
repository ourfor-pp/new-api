package model

import (
	"context"
	"maps"
	"regexp"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"gorm.io/gorm"
)

const (
	statsMaxBatch        = 8
	statsMaxHourlySpan   = 31 * 86400
	statsBatchLimit      = 96000
	statsBatchGroups     = 16000
	statsBatchOperations = 256000
)

type StatsRequest struct {
	Scope       string       `json:"scope"`
	Timezone    string       `json:"timezone"`
	Consistency string       `json:"consistency"`
	Range       StatsRange   `json:"range"`
	Queries     []StatsQuery `json:"queries"`
}

func StatsCapabilities(ctx context.Context, access StatsAccess, scope string) (any, error) {
	fields := statsCapabilities(access)
	if !access.Credit || scope != "self" {
		delete(fields, "adjustment")
	}
	available := !common.UsingLogDatabase(common.DatabaseTypeClickHouse)
	if scope == "token" {
		for k := range fields {
			if k != "consumption" {
				delete(fields, k)
			}
		}
	} else {
		maps.Copy(fields, StatsQualityCapabilities(access))
	}
	if !available {
		for k := range fields {
			if k != "adjustment" {
				delete(fields, k)
			}
		}
	}
	var retained, first int64
	var publication map[string]any
	if available {
		err := statsReadTx(ctx, func(db *gorm.DB) error {
			var err error
			retained, err = StatsRetainedSince(db)
			if err != nil || access.Owner != 0 {
				return err
			}
			first, err = statsFirstLogAt(db)
			if err != nil || !StatsRollupEnabled() {
				return err
			}
			// A count cannot prove continuity. Expose the contiguous suffix
			// explicitly and never interpret the latest built hour as a watermark.
			end := time.Now().Unix() / 3600 * 3600
			start := end - access.MaxRange
			hours, err := statsReadyHours(db, start, end)
			if err != nil {
				return err
			}
			from := end
			for i := len(hours) - 1; i >= 0 && hours[i] == from-3600; i-- {
				from = hours[i]
			}
			publication = map[string]any{"start": start, "end": end, "ready_hours": len(hours), "contiguous_from": from}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	var earliest *int64
	if first > 0 {
		earliest = &first
	}
	return map[string]any{
		"publication": publication, "observed_at": time.Now().Unix(), "earliest_persisted_at": earliest, "history_before_initialization": "unknown",
		"version": 1, "scope": scope, "datasets": fields, "rollup_enabled": StatsRollupEnabled(),
		"log_query_enabled": available, "consumption_logged": common.LogConsumeEnabled, "error_logs_enabled": constant.ErrorLogEnabled,
		"events_enabled": available && scope != "token", "inactive_enabled": access.Inventory && available && scope == "self",
		"retained_since": retained, "timezones": []string{"Asia/Shanghai", "UTC"},
		"limits": map[string]any{"range_seconds": access.MaxRange, "hourly_range_seconds": min(access.MaxRange, statsMaxHourlySpan),
			"queries": statsMaxBatch, "groups": statsGroupLimit, "dimensions": 3, "page_size": statsPageLimit, "event_page_size": 100,
			"event_metadata_rows": statsEventMetadataLimit, "shared_scan_groups": statsBatchGroups, "batch_operations": statsBatchOperations,
			"token_ids": 100, "user_ids": 100, "channel_ids": 50, "models": 50, "raw_seconds": 8 * 3600, "raw_rows": statsRawLimit, "fact_rows": statsFactLimit, "batch_rows": statsBatchLimit},
	}, nil
}

var statsQueryID = regexp.MustCompile("^[A-Za-z0-9_-]{1,48}$")

// QueryStats plans before executing any subquery. Log-backed groups share one
// repeatable read and queries with the same source/filters share one scan.
// Quality and a separate credit database have independent observation points.
func QueryStats(ctx context.Context, access StatsAccess, req StatsRequest) (map[string]any, error) {
	if len(req.Queries) == 0 || len(req.Queries) > statsMaxBatch || (req.Consistency != "" && req.Consistency != "strict" && req.Consistency != "allow_partial") {
		return nil, ErrStatsInvalid
	}
	if (req.Scope == "all") != (access.Owner == 0) || (req.Scope != "self" && req.Scope != "all" && req.Scope != "token") {
		return nil, ErrStatsForbidden
	}
	access.Scope = req.Scope
	var loc *time.Location
	switch req.Timezone {
	case "UTC":
		loc = time.UTC
	case "", "Asia/Shanghai":
		req.Timezone = "Asia/Shanghai"
		loc = time.FixedZone(req.Timezone, 8*3600)
	default:
		return nil, ErrStatsInvalid
	}
	now := time.Now().Unix()
	validRange := func(r StatsRange) bool {
		return r.Start > 0 && r.Start < r.End && r.End <= now && r.End-r.Start <= access.MaxRange
	}
	if req.Range != (StatsRange{}) && !validRange(req.Range) {
		return nil, ErrStatsInvalid
	}
	groups := make(map[string][]StatsQuery)
	var keys []string
	var quality []StatsQuery
	ids := make(map[string]bool)
	hasLogs := false
	for _, q := range req.Queries {
		if !statsQueryID.MatchString(q.ID) || ids[q.ID] {
			return nil, ErrStatsInvalid
		}
		ids[q.ID] = true
		if q.Range == (StatsRange{}) {
			q.Range = req.Range
		}
		if !validRange(q.Range) || (q.Granularity == "hour" && q.Range.End-q.Range.Start > statsMaxHourlySpan) {
			return nil, ErrStatsInvalid
		}
		if req.Scope == "token" && (q.Dataset != "consumption" || len(q.Filters.TokenIDs) == 0 || q.Mode == "inactive" || q.IncludeLastEvent) ||
			q.Dataset == "adjustment" && (req.Scope != "self" || !access.Credit) || q.Mode == "inactive" && (req.Scope != "self" || !access.Inventory) {
			return nil, ErrStatsForbidden
		}
		if q.Filters.RequestID != "" {
			return nil, ErrStatsUnsupported
		}
		if err := validateStatsFilters(access, q.Filters, q.Dataset); err != nil {
			return nil, err
		}
		if err := validateStatsQuery(access, q); err != nil {
			return nil, err
		}
		if q.Dataset == "request" || q.Dataset == "attempt" {
			quality = append(quality, q)
			continue
		}
		hasLogs = hasLogs || q.Dataset != "adjustment"
		key, err := common.Marshal([]any{q.Dataset, q.Range, q.Filters, q.Candidates})
		if err != nil {
			return nil, err
		}
		if len(groups[string(key)]) == 0 {
			keys = append(keys, string(key))
		}
		groups[string(key)] = append(groups[string(key)], q)
	}
	results := make(map[string]any, len(req.Queries))
	remaining, operations := statsBatchLimit, statsBatchOperations
	read := func(tx *gorm.DB) error {
		for _, key := range keys {
			if err := ctx.Err(); err != nil {
				return err
			}
			batch := groups[key]
			q := batch[0]
			views := make([]*statsView, len(batch))
			for i, item := range batch {
				views[i] = newStatsView(item, loc)
			}
			consume := func(f *StatsFact) error {
				operations -= len(views)
				if operations < 0 {
					return ErrStatsComplex
				}
				n := 0
				for _, view := range views {
					if err := view.add(f); err != nil {
						return err
					}
					n += view.groups()
				}
				if n > statsBatchGroups {
					return ErrStatsComplex
				}
				return nil
			}
			var coverage StatsCoverage
			var err error
			if q.Dataset == "adjustment" {
				db := tx
				if DB != LOG_DB {
					db = DB.WithContext(ctx)
				}
				coverage, err = statsAdjustments(db, access, q, &remaining, consume)
			} else {
				filter := q.Filters
				if q.Candidates.TokenIDs != nil {
					filter.TokenIDs = q.Candidates.TokenIDs
				}
				event := map[string]int{"consumption": LogTypeConsume, "refund": LogTypeRefund, "errors": LogTypeError}[q.Dataset]
				coverage, err = loadStatsFacts(tx, access.Owner, event, q.Range.Start, q.Range.End, filter, &remaining, consume)
			}
			if err != nil {
				return err
			}
			for i, item := range batch {
				if err := ctx.Err(); err != nil {
					return err
				}
				result, err := views[i].finish(tx, access)
				if err != nil {
					return err
				}
				result["coverage"], result["status"] = coverage, coverage.Status
				results[item.ID] = result
			}
		}
		return ctx.Err()
	}
	if hasLogs {
		if err := statsReadTx(ctx, read); err != nil {
			return nil, err
		}
	} else if len(keys) > 0 {
		if err := read(DB.WithContext(ctx)); err != nil {
			return nil, err
		}
	}
	for _, q := range quality {
		result, err := statsQualityQuery(ctx, access, q, loc, &remaining)
		if err != nil {
			return nil, err
		}
		if req.Consistency != "allow_partial" && result["status"] != "complete" {
			return nil, ErrStatsCoverage
		}
		results[q.ID] = result
	}
	return map[string]any{"scope": req.Scope, "timezone": req.Timezone, "results": results, "observed_at": time.Now().Unix()}, ctx.Err()
}

// Only explicitly administrative operations that reached the durable ledger
// are adjustments. Payment credits and relay refunds have different sources.
func statsAdjustments(tx *gorm.DB, access StatsAccess, q StatsQuery, remaining *int, consume func(*StatsFact) error) (StatsCoverage, error) {
	coverage := StatsCoverage{Basis: "applied_administrative_token_credits", Status: "complete", RequestedStart: q.Range.Start, RequestedEnd: q.Range.End, CoveredThrough: q.Range.End, MissingRanges: []StatsRange{}, DefinitionVersion: 1}
	var credits []TokenCredit
	db := tx.Model(&TokenCredit{}).Select("id", "user_id", "token_id", "quota_delta", "created_at").
		Where("administrative = ? AND db_applied = ? AND created_at >= ? AND created_at < ?", true, true, time.Unix(q.Range.Start, 0).UTC(), time.Unix(q.Range.End, 0).UTC())
	if err := applyStatsFilters(db, access, q.Filters, false).Limit(min(statsRawLimit, *remaining) + 1).Find(&credits).Error; err != nil {
		return coverage, err
	}
	if len(credits) > min(statsRawLimit, *remaining) {
		return coverage, ErrStatsComplex
	}
	*remaining -= len(credits)
	for _, credit := range credits {
		ts := credit.CreatedAt.Unix()
		if err := consume(&StatsFact{UserID: credit.UserID, TokenID: credit.TokenID, QuotaSum: credit.QuotaDelta, EventCount: 1, BucketStart: ts - ts%3600, FirstAt: ts, LastAt: ts, FirstLogID: credit.ID, LastLogID: credit.ID}); err != nil {
			return coverage, err
		}
	}
	return coverage, nil
}
