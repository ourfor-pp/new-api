package model

import (
	"context"
	"database/sql"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"gorm.io/gorm"
)

// A snapshot spans the plan, the published hours and any raw fragments. In
// particular, PostgreSQL's default READ COMMITTED is insufficient here.
func statsReadTx(ctx context.Context, fn func(*gorm.DB) error) error {
	if common.UsingLogDatabase(common.DatabaseTypeClickHouse) {
		return ErrStatsUnsupported
	}
	opts := &sql.TxOptions{ReadOnly: true}
	if !common.UsingLogDatabase(common.DatabaseTypeSQLite) {
		opts.Isolation = sql.LevelRepeatableRead
	}
	return LOG_DB.WithContext(ctx).Transaction(fn, opts)
}

type statsFactRange struct {
	Start, End int64
	Ready      bool
}

// statsFactRanges partitions [start,end) without overlapping the two partial
// edges, an open hour, or rebuilt buckets. Coalescing bounds the number of SQL
// statements, including UNION branches in legacy aggregations.
func statsFactRanges(tx *gorm.DB, start, end int64) ([]statsFactRange, error) {
	now := time.Now().Unix()
	if start <= 0 || start >= now || end <= start || end-start > 366*86400+3600 {
		return nil, ErrStatsNotReady
	}
	fullStart := (start + 3599) / 3600 * 3600
	fullEnd := min(end, now) / 3600 * 3600
	var ready []int64
	if StatsRollupEnabled() && fullEnd > fullStart {
		var err error
		ready, err = statsReadyHours(tx, fullStart, fullEnd)
		if err != nil {
			return nil, err
		}
		slices.Sort(ready)
	}
	ranges := make([]statsFactRange, 0, 5)
	cursor := start
	var rawSeconds int64
	for _, hour := range ready {
		if hour < cursor || hour < fullStart || hour >= fullEnd || hour%3600 != 0 {
			return nil, ErrStatsNotReady
		}
		if cursor < hour {
			ranges = append(ranges, statsFactRange{Start: cursor, End: hour})
			rawSeconds += hour - cursor
		}
		if n := len(ranges); n > 0 && ranges[n-1].Ready {
			ranges[n-1].End = hour + 3600
		} else {
			ranges = append(ranges, statsFactRange{Start: hour, End: hour + 3600, Ready: true})
		}
		cursor = hour + 3600
	}
	if cursor < end {
		ranges = append(ranges, statsFactRange{Start: cursor, End: end})
		rawSeconds += end - cursor
	}
	if len(ranges) > 17 || rawSeconds > 8*3600 {
		return nil, ErrStatsNotReady
	}
	return ranges, nil
}

func statsFirstLogAt(tx *gorm.DB) (int64, error) {
	var oldest []int64
	err := tx.Model(&Log{}).Where("created_at IS NOT NULL").Order("created_at ASC").Limit(1).Pluck("created_at", &oldest).Error
	if err != nil || len(oldest) == 0 {
		return 0, err
	}
	return oldest[0], nil
}

// Only a filter exactly representable by the consumption projection may use a
// projected count. Never clamp a legacy total to a page size or a sample.
func statsLogCount(tx *gorm.DB, owner int, filter LogFilter) (int64, bool, error) {
	if !StatsRollupEnabled() || filter.Type != LogTypeConsume || filter.RequestId != "" || filter.UpstreamRequestId != "" || filter.ModelName != "" || filter.TokenName != "" || filter.Channel != 0 || filter.Username != "" || filter.Group != "" {
		return 0, false, nil
	}
	start := filter.StartTimestamp
	// The console includes the coming hour. Keep its inclusive end in
	// the raw tail, even for records with a future timestamp.
	if filter.EndTimestamp <= 0 || filter.EndTimestamp == math.MaxInt64 || filter.EndTimestamp < start {
		return 0, false, nil
	}
	return statsConsumptionCount(tx, owner, 0, start, filter.EndTimestamp+1)
}

func validateStatsFilters(a StatsAccess, f StatsFilters, dataset string) error {
	if a.Actor <= 0 || (a.Owner != a.Actor && !(a.Owner == 0 && a.Admin)) || (!a.Channel && f.ChannelIDs != nil) {
		return ErrStatsForbidden
	}
	if a.Owner != 0 && f.UserIDs != nil && (len(f.UserIDs) != 1 || f.UserIDs[0] != a.Owner) {
		return ErrStatsForbidden
	}
	if len(f.ChannelIDs) > 50 || len(f.RequestID) > 64 {
		return ErrStatsInvalid
	}
	for _, ids := range [][]int{f.UserIDs, f.TokenIDs, f.ChannelIDs, f.StatusCodes} {
		if ids != nil && (len(ids) == 0 || len(ids) > 100) {
			return ErrStatsInvalid
		}
		for _, id := range ids {
			if id <= 0 {
				return ErrStatsInvalid
			}
		}
	}
	for _, codes := range f.StatusCodes {
		if codes < 100 || codes > 599 {
			return ErrStatsInvalid
		}
	}
	for _, values := range [][]string{f.Models, f.UsageGroups, f.ErrorTypes, f.ErrorCodes} {
		if values != nil && (len(values) == 0 || len(values) > 50) {
			return ErrStatsInvalid
		}
		for _, v := range values {
			if len(v) > 256 || strings.TrimSpace(v) == "" {
				return ErrStatsInvalid
			}
		}
	}
	if dataset != "errors" && (f.ErrorTypes != nil || f.ErrorCodes != nil || f.StatusCodes != nil) {
		return ErrStatsUnsupported
	}
	if dataset == "adjustment" && (f.ChannelIDs != nil || f.Models != nil || f.UsageGroups != nil || f.IsStream != nil || f.RequestID != "") {
		return ErrStatsUnsupported
	}
	return nil
}

// Use the same exact comparison on historical logs and published facts.
// Keep the ordinary predicate so an existing index can narrow the search.
func statsTextFilter(tx *gorm.DB, column string, values []string) *gorm.DB {
	switch {
	case common.UsingLogDatabase(common.DatabaseTypeSQLite):
		tx = tx.Where(column+" COLLATE BINARY IN ?", values)
	case common.UsingLogDatabase(common.DatabaseTypeMySQL):
		tx = tx.Where("BINARY "+column+" IN ?", values)
	case common.UsingLogDatabase(common.DatabaseTypePostgreSQL):
		tx = tx.Where(column+` COLLATE "C" IN ?`, values)
	}
	return tx.Where(column+" IN ?", values)
}

func applyStatsFilters(tx *gorm.DB, a StatsAccess, f StatsFilters, hourly bool) *gorm.DB {
	if a.Owner > 0 {
		tx = tx.Where("user_id = ?", a.Owner)
	}
	if len(f.UserIDs) > 0 {
		tx = tx.Where("user_id IN ?", f.UserIDs)
	}
	if len(f.TokenIDs) > 0 {
		tx = tx.Where("token_id IN ?", f.TokenIDs)
	}
	if len(f.ChannelIDs) > 0 {
		tx = tx.Where("channel_id IN ?", f.ChannelIDs)
	}
	if len(f.Models) > 0 {
		tx = statsTextFilter(tx, "model_name", f.Models)
	}
	if len(f.UsageGroups) > 0 {
		group := logGroupCol
		if hourly {
			group = "usage_group"
		}
		tx = statsTextFilter(tx, group, f.UsageGroups)
	}
	if f.IsStream != nil {
		// Older log schemas allow NULL. Both Log and the hourly projection
		// decode it as false, including the event returned by last activity.
		if !hourly && !*f.IsStream {
			tx = tx.Where("(is_stream = ? OR is_stream IS NULL)", false)
		} else {
			tx = tx.Where("is_stream = ?", *f.IsStream)
		}
	}
	if !hourly && f.RequestID != "" {
		tx = statsTextFilter(tx, "request_id", []string{f.RequestID})
	}
	if hourly {
		if len(f.StatusCodes) > 0 {
			tx = tx.Where("status_code IN ?", f.StatusCodes)
		}
		if len(f.ErrorTypes) > 0 {
			tx = statsTextFilter(tx, "error_type", f.ErrorTypes)
		}
		if len(f.ErrorCodes) > 0 {
			tx = statsTextFilter(tx, "error_code", f.ErrorCodes)
		}
	}
	return tx
}

const statsFactLimit = 64000
const statsRawLimit = 12000

func statsLogCoverage(eventType int, start, end int64) StatsCoverage {
	c := StatsCoverage{Status: "complete", Basis: "persisted_logs", RequestedStart: start, RequestedEnd: end, CoveredThrough: end, MissingRanges: []StatsRange{}, DefinitionVersion: 1}
	if eventType == LogTypeError {
		c.Collection = "selected_error_logs"
		if !constant.ErrorLogEnabled {
			c.Collection = "general_error_logging_disabled"
		}
	}
	return c
}

func loadStatsFacts(tx *gorm.DB, owner int, eventType int, start, end int64, filters StatsFilters, remaining *int, consume func(*StatsFact) error) (StatsCoverage, error) {
	coverage := statsLogCoverage(eventType, start, end)
	if eventType == LogTypeConsume && !common.LogConsumeEnabled {
		return coverage, ErrStatsNotReady
	}
	floor, err := StatsRetainedSince(tx)
	if err != nil {
		return coverage, err
	}
	if start < floor {
		return coverage, ErrStatsCoverage
	}
	// Empty periods before the first retained row need no raw scan. The contract
	// covers persisted rows only, never infers that every relay was logged.
	first, err := statsFirstLogAt(tx)
	if err != nil {
		return coverage, err
	}
	if first == 0 {
		var exists int64
		if err = tx.Model(&Log{}).Where("created_at >= ? AND created_at < ?", start, end).Select("1").Limit(1).Scan(&exists).Error; err != nil || exists == 0 {
			return coverage, err
		}
	}
	start = max(start, first-first%3600)
	if start >= end {
		return coverage, nil
	}
	plan, err := statsFactRanges(tx, start, end)
	if err != nil {
		return coverage, err
	}
	access := StatsAccess{Owner: owner}
	// Stream directly to the requested views. In particular, a 30-day
	// ranking does not require retaining a full copy of the hourly rows.
	raw, available := statsRawLimit, min(*remaining, statsFactLimit)
	for _, p := range plan {
		var base *gorm.DB
		limit := available
		if p.Ready {
			base = tx.Model(&statsUsageHour{}).Where("event_type = ? AND bucket_start >= ? AND bucket_start < ?", eventType, p.Start, p.End)
		} else {
			coverage.RawTailIncluded = true
			limit = min(limit, raw)
			base = tx.Model(&Log{}).Where("type = ? AND created_at >= ? AND created_at < ?", eventType, p.Start, p.End).
				Omit("Content", "Ip", "ChannelName", "UpstreamRequestId", "RequestId")
		}
		rows, err := applyStatsFilters(base, access, filters, p.Ready).Limit(limit + 1).Rows()
		if err != nil {
			return coverage, err
		}
		for rows.Next() {
			available--
			*remaining--
			if !p.Ready {
				raw--
			}
			if raw < 0 || available < 0 {
				rows.Close()
				return coverage, ErrStatsComplex
			}
			var f StatsFact
			if p.Ready {
				err = tx.ScanRows(rows, &f)
			} else {
				var entry Log
				err = tx.ScanRows(rows, &entry)
				f = statsFactFromLog(&entry)
			}
			if err != nil {
				rows.Close()
				return coverage, err
			}
			if !filters.matchesErrorMetadata(f) {
				continue
			}
			if err = consume(&f); err != nil {
				rows.Close()
				return coverage, err
			}
		}
		if err = rows.Close(); err != nil {
			return coverage, err
		}
		if err = rows.Err(); err != nil {
			return coverage, err
		}
	}
	return coverage, nil
}
