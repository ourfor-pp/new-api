package model

import (
	"cmp"
	"reflect"
	"slices"
	"strconv"
	"time"

	"gorm.io/gorm"
)

func validateStatsActivity(q StatsQuery, fields statsDatasetFields) error {
	if !slices.Contains(fields.ActivityModes, q.Mode) || !slices.Contains(fields.ActivityEntities, q.Entity) ||
		len(q.Metrics) != 0 || len(q.GroupBy) != 0 || len(q.OrderBy) != 0 {
		return ErrStatsInvalid
	}
	if (q.Mode == "active_trend") != (q.Granularity != "") {
		return ErrStatsInvalid
	}
	if q.IncludeLastEvent && (q.Limit > 100 || q.Mode == "inactive" || q.Mode == "active_count" || q.Mode == "active_trend") {
		return ErrStatsInvalid
	}
	if (q.Mode == "active_count" || q.Mode == "active_trend") && q.Entity != "token" && q.Entity != "user" {
		return ErrStatsInvalid
	}
	candidates := q.Candidates
	if q.Mode == "inactive" {
		if q.Entity != "token" || (candidates.TokenIDs != nil && (len(candidates.TokenIDs) == 0 || len(candidates.TokenIDs) > 100 || q.Filters.TokenIDs != nil)) {
			return ErrStatsInvalid
		}
		for i, id := range candidates.TokenIDs {
			if id <= 0 || slices.Contains(candidates.TokenIDs[:i], id) {
				return ErrStatsInvalid
			}
		}
		candidates.TokenIDs = nil
	}
	if !reflect.ValueOf(candidates).IsZero() {
		return ErrStatsInvalid
	}
	return nil
}

type statsActivitySpan struct {
	entity                           any
	firstAt, firstID, lastAt, lastID int64
}

func (v *statsView) addActivity(f *StatsFact) error {
	id := statsDimension(f, v.entityDim)
	if id == nil {
		return nil
	}
	span := v.spans[id]
	if span == nil {
		if len(v.spans) >= statsGroupLimit {
			return ErrStatsComplex
		}
		v.spans[id] = &statsActivitySpan{id, f.FirstAt, f.FirstLogID, f.LastAt, f.LastLogID}
		return nil
	}
	if f.FirstAt < span.firstAt || (f.FirstAt == span.firstAt && f.FirstLogID < span.firstID) {
		span.firstAt, span.firstID = f.FirstAt, f.FirstLogID
	}
	if f.LastAt > span.lastAt || (f.LastAt == span.lastAt && f.LastLogID > span.lastID) {
		span.lastAt, span.lastID = f.LastAt, f.LastLogID
	}
	return nil
}

func (v *statsView) finishActivity(tx *gorm.DB, access StatsAccess) (map[string]any, error) {
	q, loc, spans, dim := v.query, v.loc, v.spans, v.entityDim
	if q.Mode == "inactive" {
		return statsInactiveTokens(tx, access, q, loc, spans)
	}
	ordered := make([]*statsActivitySpan, 0, len(spans))
	for _, span := range spans {
		ordered = append(ordered, span)
	}
	slices.SortFunc(ordered, func(a, b *statsActivitySpan) int {
		if q.Mode == "first" {
			return cmp.Or(cmp.Compare(a.firstAt, b.firstAt), cmp.Compare(a.firstID, b.firstID), compareStatsValues(a.entity, b.entity, false))
		}
		return cmp.Or(cmp.Compare(b.lastAt, a.lastAt), cmp.Compare(b.lastID, a.lastID), compareStatsValues(a.entity, b.entity, false))
	})

	items := make([]map[string]any, 0, len(ordered))
	for _, span := range ordered {
		items = append(items, map[string]any{dim: span.entity, "first_consumed_at": span.firstAt, "last_consumed_at": span.lastAt})
	}
	result, err := statsPageWindow(access, q, loc, items, statsPageSnapshot{activity: ordered})
	if err != nil {
		return nil, err
	}
	page := result["rows"].([]map[string]any)
	result["items"] = page
	delete(result, "rows")
	if q.IncludeTotal {
		result["total"] = strconv.Itoa(len(items))
	}
	if q.IncludeLastEvent && len(page) > 0 {
		if err := attachLastEvents(tx, access, q, dim, spans, page); err != nil {
			return nil, err
		}
	}
	return result, nil
}

// Subtract consumption from the observed token inventory. A deleted, unknown,
// out-of-scope or not-yet-created token is never classified as inactive.
func statsInactiveTokens(tx *gorm.DB, access StatsAccess, q StatsQuery, loc *time.Location, active map[any]*statsActivitySpan) (map[string]any, error) {
	db := tx
	if DB != LOG_DB {
		db = DB.WithContext(tx.Statement.Context)
	}
	query := db.Model(&Token{}).Where("created_time < ?", q.Range.End)
	if access.Owner > 0 {
		query = query.Where("user_id = ?", access.Owner)
	}
	if len(q.Filters.UserIDs) > 0 {
		query = query.Where("user_id IN ?", q.Filters.UserIDs)
	}
	ids := q.Candidates.TokenIDs
	if ids == nil {
		ids = q.Filters.TokenIDs
	}
	if len(ids) > 0 {
		query = query.Where("id IN ?", ids)
	}
	var visible []int
	if err := query.Order("id").Limit(statsGroupLimit+1).Pluck("id", &visible).Error; err != nil {
		return nil, err
	}
	if len(visible) > statsGroupLimit {
		return nil, ErrStatsComplex
	}
	observed := time.Now().UTC().Format(time.RFC3339Nano)
	items := make([]map[string]any, 0, len(visible))
	for _, id := range visible {
		if active[id] == nil {
			items = append(items, map[string]any{"token_id": id})
		}
	}
	result, err := statsPageWindow(access, q, loc, items, statsPageSnapshot{})
	if err != nil {
		return nil, err
	}
	result["items"] = result["rows"]
	delete(result, "rows")
	if q.IncludeTotal {
		result["total"] = strconv.Itoa(len(items))
	}
	result["candidate_observed_at"] = observed
	result["candidate_count"] = strconv.Itoa(len(visible))
	excluded := make([]int, 0)
	for _, id := range ids {
		if _, ok := slices.BinarySearch(visible, id); !ok {
			excluded = append(excluded, id)
		}
	}
	result["excluded_candidate_ids"] = excluded
	return result, nil
}

func attachLastEvents(tx *gorm.DB, access StatsAccess, q StatsQuery, dim string, spans map[any]*statsActivitySpan, items []map[string]any) error {
	ids := make([]int64, 0, len(items))
	for _, item := range items {
		id := spans[item[dim]].lastID
		if id <= 0 {
			return ErrStatsUnsupported
		}
		ids = append(ids, id)
	}
	var logs []Log
	query := applyStatsFilters(tx.Model(&Log{}), access, q.Filters, false)
	err := query.Select("id", "type", "user_id", "token_id", "channel_id", "model_name", "group", "created_at", "quota", "prompt_tokens", "completion_tokens", "use_time", "is_stream", "request_id").
		Where("type = ? AND id IN ? AND created_at >= ? AND created_at < ?", LogTypeConsume, ids, q.Range.Start, q.Range.End).
		Find(&logs).Error
	if err != nil {
		return err
	}
	byID := make(map[int64]*Log, len(logs))
	for i := range logs {
		byID[int64(logs[i].Id)] = &logs[i]
	}
	for i, item := range items {
		log := byID[ids[i]]
		if log == nil || log.CreatedAt != spans[item[dim]].lastAt || (access.Owner > 0 && log.UserId != access.Owner) {
			return ErrStatsCoverage
		}
		f := statsFactFromLog(log)
		if statsDimension(&f, dim) != item[dim] {
			return ErrStatsCoverage
		}
		item["last_event"] = statsEventItem(access, log)
	}
	return nil
}
