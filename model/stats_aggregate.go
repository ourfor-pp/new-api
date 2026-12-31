package model

import (
	"cmp"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"reflect"
	"slices"
	"strconv"
	"time"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
)

const (
	statsGroupLimit = 10000
	statsPageLimit  = 500
)

type statsDatasetFields struct {
	Filters          []string `json:"filters"`
	Dimensions       []string `json:"dimensions"`
	Metrics          []string `json:"metrics"`
	Granularities    []string `json:"granularities"`
	ActivityModes    []string `json:"activity_modes,omitempty"`
	ActivityEntities []string `json:"activity_entities,omitempty"`
}

// Capability discovery and query validation use the same role-scoped catalogue.
func statsFields(access StatsAccess, dataset string) statsDatasetFields {
	fields := statsDatasetFields{
		Dimensions:    []string{"user_id", "token_id"},
		Filters:       []string{"user_ids", "token_ids"},
		Granularities: []string{"hour", "day", "week", "month"},
	}
	if dataset != "adjustment" {
		fields.Filters = append(fields.Filters, "models", "usage_groups", "is_stream")
		fields.Dimensions = append(fields.Dimensions, "model", "usage_group", "is_stream")
		if access.Channel {
			fields.Filters = append(fields.Filters, "channel_ids")
			fields.Dimensions = append(fields.Dimensions, "channel_id")
		}
	}
	switch dataset {
	case "consumption":
		fields.Metrics = []string{
			"quota", "consumption_count", "prompt_tokens", "completion_tokens", "total_tokens",
			"cache_read_tokens", "cache_write_tokens", "cache_read_samples", "cache_write_samples",
			"first_consumed_at", "last_consumed_at", "active_token_count", "active_user_count",
			"avg_tpm", "avg_consumptions_per_minute",
		}
		fields.ActivityModes = []string{"first", "last", "latest_per_group", "recent_distinct", "active", "active_count", "active_trend"}
		if access.Inventory {
			fields.ActivityModes = append(fields.ActivityModes, "inactive")
		}
		fields.ActivityEntities = []string{"token", "user", "model"}
		if access.Channel {
			fields.ActivityEntities = append(fields.ActivityEntities, "channel")
		}
	case "refund":
		fields.Metrics = []string{"refund_quota", "refund_count"}
	case "errors":
		fields.Filters = append(fields.Filters, "status_codes", "error_types", "error_codes")
		fields.Dimensions = append(fields.Dimensions, "status_code", "error_type", "error_code")
		fields.Metrics = []string{"error_count"}
	case "adjustment":
		fields.Metrics = []string{"quota_delta", "adjustment_count"}
	case "request", "attempt":
		fields.Metrics = statsQualityMetrics(dataset)
	}
	return fields
}

func statsCapabilities(access StatsAccess) map[string]any {
	result := make(map[string]any)
	for _, dataset := range []string{"consumption", "refund", "errors", "adjustment"} {
		result[dataset] = statsFields(access, dataset)
	}
	return result
}

func validateStatsQuery(access StatsAccess, q StatsQuery) error {
	fields := statsFields(access, q.Dataset)
	if len(fields.Metrics) == 0 {
		return ErrStatsUnsupported
	}
	if q.Limit < 0 || q.Limit > statsPageLimit || len(q.GroupBy) > 3 || len(q.Metrics) > len(fields.Metrics) {
		return ErrStatsInvalid
	}
	if q.Granularity != "" && !slices.Contains(fields.Granularities, q.Granularity) {
		return ErrStatsInvalid
	}
	if !access.Channel && (slices.Contains(q.GroupBy, "channel_id") || q.Entity == "channel") {
		return ErrStatsForbidden
	}
	if q.Mode != "" {
		return validateStatsActivity(q, fields)
	}
	if q.Entity != "" || q.IncludeLastEvent || !reflect.ValueOf(q.Candidates).IsZero() || len(q.Metrics) == 0 {
		return ErrStatsInvalid
	}
	for i, name := range q.GroupBy {
		if !slices.Contains(fields.Dimensions, name) || slices.Contains(q.GroupBy[:i], name) {
			return ErrStatsInvalid
		}
	}
	for i, name := range q.Metrics {
		if !slices.Contains(fields.Metrics, name) || slices.Contains(q.Metrics[:i], name) {
			return ErrStatsInvalid
		}
	}
	return statsValidateOrder(q)
}

func statsValidateOrder(q StatsQuery) error {
	if len(q.OrderBy) > 3 {
		return ErrStatsInvalid
	}
	for i, order := range q.OrderBy {
		if order.Direction != "asc" && order.Direction != "desc" {
			return ErrStatsInvalid
		}
		if !slices.Contains(q.GroupBy, order.Field) && !slices.Contains(q.Metrics, order.Field) &&
			!(q.Granularity != "" && order.Field == "bucket_start") {
			return ErrStatsInvalid
		}
		for _, prev := range q.OrderBy[:i] {
			if prev.Field == order.Field {
				return ErrStatsInvalid
			}
		}
	}
	return nil
}

type statsGroup struct {
	Bucket int64
	Values [3]any
}

func statsDimension(f *StatsFact, name string) any {
	switch name {
	case "user_id":
		if f.UserID > 0 {
			return f.UserID
		}
	case "token_id":
		if f.TokenID > 0 {
			return f.TokenID
		}
	case "channel_id":
		if f.ChannelID > 0 {
			return f.ChannelID
		}
	case "model":
		if f.ModelName != "" {
			return f.ModelName
		}
	case "usage_group":
		if f.UsageGroup != "" {
			return f.UsageGroup
		}
	case "is_stream":
		return f.IsStream
	case "status_code":
		if f.StatusCode > 0 {
			return f.StatusCode
		}
	case "error_type":
		if f.ErrorType != "" {
			return f.ErrorType
		}
	case "error_code":
		if f.ErrorCode != "" {
			return f.ErrorCode
		}
	}
	return nil
}

// Distinct entities are counted independently for every group and for the
// whole range. In particular the grand total cannot sum hourly active counts.
type statsAccumulator struct {
	fact   StatsFact
	tokens map[int]struct{}
	users  map[int]struct{}
}

func (a *statsAccumulator) add(f *StatsFact, tokens, users bool) error {
	if tokens && f.TokenID > 0 {
		if a.tokens == nil {
			a.tokens = make(map[int]struct{})
		}
		a.tokens[f.TokenID] = struct{}{}
	}
	if users && f.UserID > 0 {
		if a.users == nil {
			a.users = make(map[int]struct{})
		}
		a.users[f.UserID] = struct{}{}
	}
	return a.fact.merge(*f)
}

// Rates use the intersection of the requested half-open interval and the
// calendar bucket, including quiet seconds before and after recorded events.
func statsBucketSeconds(q StatsQuery, bucket int64, loc *time.Location) int64 {
	if q.Granularity == "" {
		return q.Range.End - q.Range.Start
	}
	t := time.Unix(bucket, 0).In(loc)
	end := bucket + 3600
	switch q.Granularity {
	case "day":
		end = t.AddDate(0, 0, 1).Unix()
	case "week":
		end = t.AddDate(0, 0, 7).Unix()
	case "month":
		end = t.AddDate(0, 1, 0).Unix()
	}
	return min(end, q.Range.End) - max(bucket, q.Range.Start)
}

func (a *statsAccumulator) measures(metrics []string, seconds int64) (map[string]any, error) {
	f := &a.fact
	row := make(map[string]any, len(metrics)+2)
	for _, metric := range metrics {
		var value int64
		switch metric {
		case "consumption_count", "refund_count", "error_count", "adjustment_count", "avg_consumptions_per_minute":
			value = f.EventCount
		case "quota", "refund_quota", "quota_delta":
			value = f.QuotaSum
		case "prompt_tokens":
			value = f.PromptTokensSum
		case "completion_tokens":
			value = f.CompletionTokensSum
		case "total_tokens", "avg_tpm":
			// Preserve logged units. Non-text providers may record other usage
			// quantities here, so these fields cannot infer actual text tokens.
			value = f.PromptTokensSum + f.CompletionTokensSum
			if (f.CompletionTokensSum > 0 && value < f.PromptTokensSum) || (f.CompletionTokensSum < 0 && value > f.PromptTokensSum) {
				return nil, ErrStatsTooLarge
			}
		case "cache_read_tokens":
			row["cache_read_samples"] = strconv.FormatInt(f.CacheReadSamples, 10)
			if f.CacheReadSamples != f.EventCount {
				row[metric] = nil
				continue
			}
			value = f.CacheReadTokensSum
		case "cache_write_tokens":
			row["cache_write_samples"] = strconv.FormatInt(f.CacheWriteSamples, 10)
			if f.CacheWriteSamples != f.EventCount {
				row[metric] = nil
				continue
			}
			value = f.CacheWriteTokensSum
		case "cache_read_samples":
			value = f.CacheReadSamples
		case "cache_write_samples":
			value = f.CacheWriteSamples
		case "active_token_count":
			value = int64(len(a.tokens))
		case "active_user_count":
			value = int64(len(a.users))
		case "first_consumed_at", "last_consumed_at":
			row[metric] = nil
			if f.EventCount > 0 {
				if metric == "first_consumed_at" {
					row[metric] = f.FirstAt
				} else {
					row[metric] = f.LastAt
				}
			}
			continue
		default:
			return nil, ErrStatsInvalid
		}
		if metric == "avg_tpm" || metric == "avg_consumptions_per_minute" {
			row[metric] = nil
			if seconds > 0 {
				row[metric] = float64(value) * 60 / float64(seconds)
			}
		} else {
			row[metric] = strconv.FormatInt(value, 10)
		}
	}
	return row, nil
}

// One validated query consumes a stream of facts. Retain only its group
// summaries or activity boundaries, never the raw facts or their pointers.
type statsView struct {
	query StatsQuery
	loc   *time.Location

	aggregates map[statsGroup]*statsAccumulator
	total      statsAccumulator
	tokens     bool
	users      bool

	entityDim string
	spans     map[any]*statsActivitySpan
}

func newStatsView(q StatsQuery, loc *time.Location) *statsView {
	v := &statsView{query: q, loc: loc}
	switch q.Mode {
	case "active_count", "active_trend":
		v.query.Metrics = []string{"active_" + q.Entity + "_count"}
	case "":
		// An ordinary aggregate shares the same exact distinct-count logic.
	default:
		v.entityDim = q.Entity + "_id"
		if q.Entity == "model" {
			v.entityDim = "model"
		}
		v.spans = make(map[any]*statsActivitySpan)
		return v
	}
	v.tokens = slices.Contains(v.query.Metrics, "active_token_count")
	v.users = slices.Contains(v.query.Metrics, "active_user_count")
	v.aggregates = make(map[statsGroup]*statsAccumulator)
	if q.Granularity == "" && len(q.GroupBy) == 0 {
		// A single summary still returns one row for an empty complete range.
		v.aggregates[statsGroup{}] = &v.total
	}
	return v
}

func (v *statsView) groups() int {
	return len(v.aggregates) + len(v.spans)
}

func (v *statsView) add(f *StatsFact) error {
	if v.spans != nil {
		return v.addActivity(f)
	}
	key := statsGroup{}
	if v.query.Granularity != "" {
		key.Bucket = statsBucket(f.BucketStart, v.query.Granularity, v.loc)
	}
	for j, dim := range v.query.GroupBy {
		key.Values[j] = statsDimension(f, dim)
	}
	acc := v.aggregates[key]
	if acc == nil {
		if len(v.aggregates) >= statsGroupLimit {
			return ErrStatsComplex
		}
		acc = &statsAccumulator{}
		v.aggregates[key] = acc
	}
	if err := acc.add(f, v.tokens, v.users); err != nil {
		return err
	}
	if v.query.IncludeTotal && acc != &v.total {
		return v.total.add(f, v.tokens, v.users)
	}
	return nil
}

func (v *statsView) finish(tx *gorm.DB, access StatsAccess) (map[string]any, error) {
	if v.spans != nil {
		return v.finishActivity(tx, access)
	}
	q, loc := v.query, v.loc
	rows := make([]map[string]any, 0, len(v.aggregates))
	for key, acc := range v.aggregates {
		row, err := acc.measures(q.Metrics, statsBucketSeconds(q, key.Bucket, loc))
		if err != nil {
			return nil, err
		}
		for j, dim := range q.GroupBy {
			row[dim] = key.Values[j]
		}
		if q.Granularity != "" {
			row["bucket_start"] = key.Bucket
		}
		rows = append(rows, row)
	}
	var snapshot statsPageSnapshot
	if q.IncludeTotal {
		total, err := v.total.measures(q.Metrics, q.Range.End-q.Range.Start)
		if err != nil {
			return nil, err
		}
		snapshot.total = total
	}
	return statsPage(access, q, loc, rows, snapshot)
}

// Keep group names lexical even when they consist of digits. Large counts and
// quota strings must compare numerically without a lossy float conversion.
func compareStatsValues(a, b any, metric bool) int {
	switch v := a.(type) {
	case string:
		w := b.(string)
		if metric {
			left, err1 := strconv.ParseInt(v, 10, 64)
			right, err2 := strconv.ParseInt(w, 10, 64)
			if err1 == nil && err2 == nil {
				return cmp.Compare(left, right)
			}
		}
		return cmp.Compare(v, w)
	case int:
		return cmp.Compare(v, b.(int))
	case int64:
		return cmp.Compare(v, b.(int64))
	case float64:
		return cmp.Compare(v, b.(float64))
	case bool:
		if v == b.(bool) {
			return 0
		}
		if v {
			return 1
		}
		return -1
	}
	return 0
}

// Some changes are invisible in the projected rows, including distinct
// totals, the confirmed part of a quality window, and same-second arrivals.
type statsPageSnapshot struct {
	total         map[string]any
	missingRanges []StatsRange
	activity      []*statsActivitySpan
}

func statsPage(access StatsAccess, q StatsQuery, loc *time.Location, rows []map[string]any, snapshot statsPageSnapshot) (map[string]any, error) {
	// Every requested dimension is also a deterministic tie-breaker.
	order := slices.Clone(q.OrderBy)
	if q.Granularity != "" {
		order = append(order, StatsOrder{Field: "bucket_start", Direction: "asc"})
	}
	for _, dim := range q.GroupBy {
		order = append(order, StatsOrder{Field: dim, Direction: "asc"})
	}
	slices.SortFunc(rows, func(a, b map[string]any) int {
		for _, sort := range order {
			left, right := a[sort.Field], b[sort.Field]
			if left == nil && right == nil {
				continue
			}
			if left == nil {
				return 1
			}
			if right == nil {
				return -1
			}
			c := compareStatsValues(left, right, slices.Contains(q.Metrics, sort.Field))
			if c != 0 {
				if sort.Direction == "desc" {
					return -c
				}
				return c
			}
		}
		return 0
	})
	return statsPageWindow(access, q, loc, rows, snapshot)
}

// Never silently page through a reordered ranking. Bind the cursor to the
// projected rows as well as the search, without holding an open SQL transaction.
func statsPageWindow(access StatsAccess, q StatsQuery, loc *time.Location, rows []map[string]any, snapshot statsPageSnapshot) (map[string]any, error) {
	limit := q.Limit
	if limit == 0 {
		limit = 100
	}
	if limit < 1 || limit > statsPageLimit {
		return nil, ErrStatsInvalid
	}
	position := 0
	var binding struct {
		Query         StatsQuery
		Timezone      string
		RowsDigest    string
		Total         map[string]any `json:",omitempty"`
		MissingRanges []StatsRange   `json:",omitempty"`
	}
	if len(rows) > limit || q.Cursor != "" {
		hash := sha256.New()
		for _, row := range rows {
			data, err := common.Marshal(row)
			if err != nil {
				return nil, err
			}
			hash.Write(data)
		}
		if q.IncludeLastEvent {
			// A same-second arrival can change last_event without changing
			// the public timestamps or ranking. Keep IDs out of the response.
			var id [8]byte
			for _, span := range snapshot.activity {
				binary.BigEndian.PutUint64(id[:], uint64(span.lastID))
				hash.Write(id[:])
			}
		}
		binding.RowsDigest = hex.EncodeToString(hash.Sum(nil))
		binding.Total = snapshot.total
		binding.MissingRanges = snapshot.missingRanges
		binding.Timezone = loc.String()
		binding.Query = q
		binding.Query.Cursor = ""
		if q.Cursor != "" {
			if err := readStatsCursor(q.Cursor, access, binding, &position); err != nil {
				return nil, err
			}
			if position <= 0 || position >= len(rows) {
				return nil, ErrStatsCursor
			}
		}
	}
	end := min(len(rows), position+limit)
	page := map[string]any{"has_more": end < len(rows)}
	if end < len(rows) {
		cursor, err := signStatsCursor(access, binding, end)
		if err != nil {
			return nil, err
		}
		page["next_cursor"] = cursor
	}
	result := map[string]any{"rows": slices.Clone(rows[position:end]), "page": page}
	if snapshot.total != nil {
		result["total"] = snapshot.total
	}
	return result, nil
}
