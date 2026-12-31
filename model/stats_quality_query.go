package model

import (
	"context"
	"maps"
	"slices"
	"strconv"
	"time"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
)

// Merge bucket counts before taking a percentile. Every returned value is an
// upper bound (exact for 0..10 ms, within 10% thereafter), including long tasks.
type qualityDistribution struct {
	Samples int64           `json:"n"`
	Sum     int64           `json:"s"`
	Bins    map[int64]int64 `json:"b,omitempty"`
}

func (d *qualityDistribution) add(ms int64) {
	if ms < 0 {
		return
	}
	var upper int64
	for upper < ms {
		upper += max(1, upper/10)
	}
	if d.Bins == nil {
		d.Bins = make(map[int64]int64)
	}
	d.Samples++
	d.Sum += ms
	d.Bins[upper]++
}

func (d *qualityDistribution) merge(other qualityDistribution) {
	d.Samples += other.Samples
	d.Sum += other.Sum
	if len(other.Bins) > 0 && d.Bins == nil {
		d.Bins = make(map[int64]int64)
	}
	for bound, n := range other.Bins {
		d.Bins[bound] += n
	}
}

func (d *qualityDistribution) percentile(p int64) any {
	if d.Samples == 0 {
		return nil
	}
	rank := (d.Samples*p + 99) / 100
	for _, bound := range slices.Sorted(maps.Keys(d.Bins)) {
		rank -= d.Bins[bound]
		if rank <= 0 {
			return bound
		}
	}
	return nil
}

type qualityCounters struct {
	Success       int64               `json:"s,omitempty"`
	Failure       int64               `json:"f,omitempty"`
	Rejected      int64               `json:"r,omitempty"`
	Cancelled     int64               `json:"c,omitempty"`
	Retries       int64               `json:"rt,omitempty"`
	Switches      int64               `json:"sw,omitempty"`
	Latency       qualityDistribution `json:"l"`
	TTFT          qualityDistribution `json:"t"`
	OutputSamples int64               `json:"n,omitempty"`
	// Only used for the throughput ratio. A provider's int64 quantity can
	// overflow integer addition or scaling even with a small sample count.
	OutputTokens float64 `json:"o,omitempty"`
	GenerationMS int64   `json:"g,omitempty"`
}

func (a *qualityCounters) add(e StatsQualityEvent) {
	switch e.Outcome {
	case "success":
		a.Success++
		if e.TTFTMS != nil {
			a.TTFT.add(*e.TTFTMS)
		}
		if e.OutputTokens > 0 && e.GenerationMS > 0 {
			a.OutputSamples++
			a.OutputTokens += float64(e.OutputTokens)
			a.GenerationMS += e.GenerationMS
		}
	case "failure":
		a.Failure++
	case "cancelled":
		a.Cancelled++
	case "rejected":
		a.Rejected++
	}
	a.Latency.add(e.LatencyMS)
	a.Retries += int64(e.Retries)
	a.Switches += int64(e.ChannelSwitches)
}

func (a *qualityCounters) merge(o qualityCounters) {
	a.Success += o.Success
	a.Failure += o.Failure
	a.Rejected += o.Rejected
	a.Cancelled += o.Cancelled
	a.Retries += o.Retries
	a.Switches += o.Switches
	a.Latency.merge(o.Latency)
	a.TTFT.merge(o.TTFT)
	a.OutputSamples += o.OutputSamples
	a.OutputTokens += o.OutputTokens
	a.GenerationMS += o.GenerationMS
}

func statsQualityMetrics(dataset string) []string {
	metrics := []string{
		"success_count", "failure_count", "rejected_count", "cancelled_count", "health_sample_count", "success_rate", "failure_rate",
		"latency_samples", "avg_latency_ms", "p50_latency_ms", "p95_latency_ms", "p99_latency_ms",
		"ttft_samples", "avg_ttft_ms", "p50_ttft_ms", "p95_ttft_ms", "p99_ttft_ms", "output_samples", "output_tps", "avg_rpm",
	}
	if dataset == "request" {
		return append(metrics, "request_count", "retry_count", "channel_switch_count")
	}
	return append(metrics, "attempt_count")
}

const qualityMaxSegments = 16

func StatsQualityCapabilities(access StatsAccess) map[string]any {
	result := make(map[string]any)
	for _, dataset := range []string{"request", "attempt"} {
		fields := statsFields(access, dataset)
		result[dataset] = map[string]any{
			"enabled":               StatsQualityEnabled(),
			"single_gateway_only":   true,
			"max_rows":              statsFactLimit,
			"max_detail_rows":       statsRawLimit,
			"max_segments":          qualityMaxSegments,
			"filters":               fields.Filters,
			"dimensions":            fields.Dimensions,
			"metrics":               fields.Metrics,
			"granularities":         fields.Granularities,
			"retention_days":        qualityHourDays,
			"detail_retention_days": qualityDetailDays,
			"basis":                 "observed_relay_terminals_and_instrumented_dispatches",
			"time_field":            "observed_at",
			"percentiles":           "histogram_upper_bound_10_percent",
			"health_denominator":    "success_count+failure_count",
			"excludes": []string{
				"pre_relay_middleware", "realtime_sessions", "standalone_tools", "midjourney",
				"uninstrumented_sdk_attempts", "xunfei_native_ws_attempts",
				"provider_plugin_direct_ws_attempts", "transport_internal_retries",
			},
		}
	}
	return result
}

func qualityRatio(n, d int64) any {
	if d == 0 {
		return nil
	}
	return float64(n) / float64(d)
}

func (a *qualityCounters) measures(metrics []string, seconds int64) map[string]any {
	row := make(map[string]any, len(metrics))
	health := a.Success + a.Failure
	count := health + a.Rejected + a.Cancelled
	for _, metric := range metrics {
		switch metric {
		case "attempt_count", "request_count":
			row[metric] = strconv.FormatInt(count, 10)
		case "success_count":
			row[metric] = strconv.FormatInt(a.Success, 10)
		case "failure_count":
			row[metric] = strconv.FormatInt(a.Failure, 10)
		case "rejected_count":
			row[metric] = strconv.FormatInt(a.Rejected, 10)
		case "cancelled_count":
			row[metric] = strconv.FormatInt(a.Cancelled, 10)
		case "retry_count":
			row[metric] = strconv.FormatInt(a.Retries, 10)
		case "channel_switch_count":
			row[metric] = strconv.FormatInt(a.Switches, 10)
		case "health_sample_count":
			row[metric] = strconv.FormatInt(health, 10)
		case "success_rate":
			row[metric] = qualityRatio(a.Success, health)
		case "failure_rate":
			row[metric] = qualityRatio(a.Failure, health)
		case "avg_rpm":
			row[metric] = qualityRatio(count*60, seconds)
		case "latency_samples":
			row[metric] = strconv.FormatInt(a.Latency.Samples, 10)
		case "avg_latency_ms":
			row[metric] = qualityRatio(a.Latency.Sum, a.Latency.Samples)
		case "p50_latency_ms":
			row[metric] = a.Latency.percentile(50)
		case "p95_latency_ms":
			row[metric] = a.Latency.percentile(95)
		case "p99_latency_ms":
			row[metric] = a.Latency.percentile(99)
		case "ttft_samples":
			row[metric] = strconv.FormatInt(a.TTFT.Samples, 10)
		case "avg_ttft_ms":
			row[metric] = qualityRatio(a.TTFT.Sum, a.TTFT.Samples)
		case "p50_ttft_ms":
			row[metric] = a.TTFT.percentile(50)
		case "p95_ttft_ms":
			row[metric] = a.TTFT.percentile(95)
		case "p99_ttft_ms":
			row[metric] = a.TTFT.percentile(99)
		case "output_samples":
			row[metric] = strconv.FormatInt(a.OutputSamples, 10)
		case "output_tps":
			row[metric] = nil
			if a.GenerationMS > 0 {
				row[metric] = a.OutputTokens * 1000 / float64(a.GenerationMS)
			}
		}
	}
	return row
}

func qualityCoverage(tx *gorm.DB, r StatsRange) (StatsCoverage, error) {
	out := StatsCoverage{RequestedStart: r.Start, RequestedEnd: r.End, DefinitionVersion: 1, Basis: "observed_relay_quality", MissingRanges: []StatsRange{}, Status: "complete"}
	var windows []statsQualityWindow
	if err := tx.Where("until > since AND until > ? AND since < ?", r.Start, r.End).Order("since").Limit(1001).Find(&windows).Error; err != nil {
		return out, err
	}
	if len(windows) > 1000 {
		return out, ErrStatsComplex
	}
	// Establish the database snapshot before taking both cutoffs. Waiting
	// for a connection may have crossed an hourly retention boundary.
	now := time.Now().Unix()
	retentionTime := now
	if collector := qualityWriter.Load(); collector != nil {
		retentionTime = max(now, collector.prunedAt.Load())
	}
	hourFloor := qualityRetentionFloor(retentionTime, qualityHourDays)
	detailFloor := qualityRetentionFloor(retentionTime, qualityDetailDays)
	next := r.Start
	for _, window := range windows {
		// A future watermark signals a clock rewind. The collector will
		// trim it on its next successful flush.
		if window.Until > now {
			return out, ErrStatsCoverage
		}
		left, right := max(r.Start, hourFloor, window.Since), min(window.Until, r.End)
		// Before detail retention only hours entirely inside this confirmed
		// collection window are reconstructable.
		if left < detailFloor {
			left = (left + 3599) / 3600 * 3600
		}
		if right < detailFloor {
			right = right / 3600 * 3600
		}
		if right <= left || right <= next {
			continue
		}
		if next < left {
			out.MissingRanges = append(out.MissingRanges, StatsRange{Start: next, End: left})
		}
		next = right
		out.CoveredThrough = right
	}
	if next < r.End {
		out.MissingRanges = append(out.MissingRanges, StatsRange{Start: next, End: r.End})
	}
	if out.CoveredThrough == 0 {
		out.Status = "unavailable"
	} else if len(out.MissingRanges) > 0 {
		out.Status = "partial"
	}
	return out, nil
}

type qualityResults struct {
	query                StatsQuery
	loc                  *time.Location
	groups               map[statsGroup]*qualityCounters
	total                qualityCounters
	budget               *int
	factRows, detailRows int
}

func (r *qualityResults) accumulate(d StatsQualityDimensions, ts int64, value qualityCounters) error {
	f := r.query.Filters
	// SQL equality may be case insensitive. Model and group identity isn't.
	if len(f.Models) > 0 && !slices.Contains(f.Models, d.ModelName) || len(f.UsageGroups) > 0 && !slices.Contains(f.UsageGroups, d.UsageGroup) {
		return nil
	}
	fact := StatsFact{TokenID: d.TokenID, UserID: d.UserID, ChannelID: d.ChannelID, ModelName: d.ModelName, UsageGroup: d.UsageGroup, IsStream: d.IsStream}
	key := statsGroup{Bucket: statsBucket(ts, r.query.Granularity, r.loc)}
	for i, dim := range r.query.GroupBy {
		key.Values[i] = statsDimension(&fact, dim)
	}
	acc := r.groups[key]
	if acc == nil {
		if len(r.groups) >= statsGroupLimit {
			return ErrStatsComplex
		}
		acc = &qualityCounters{}
		r.groups[key] = acc
	}
	acc.merge(value)
	if r.query.IncludeTotal {
		r.total.merge(value)
	}
	return nil
}

func (r *qualityResults) read(tx *gorm.DB, access StatsAccess, span StatsRange) error {
	first, last := (span.Start+3599)/3600*3600, span.End/3600*3600
	remaining := statsFactLimit - r.factRows
	if r.budget != nil {
		remaining = min(remaining, *r.budget)
	}
	attempt := r.query.Dataset == "attempt"
	if first < last {
		// Read a single projection cursor. Loading every histogram before
		// merging would retain the entire window in process memory.
		db := applyStatsFilters(tx, access, r.query.Filters, true).Model(&statsQualityHour{}).
			Select("bucket,user_id,token_id,channel_id,model_name,usage_group,is_stream,counters").
			Where("bucket >= ? AND bucket < ? AND is_attempt = ?", first, last, attempt)
		rows, err := db.Limit(remaining + 1).Rows()
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			if remaining == 0 {
				return ErrStatsComplex
			}
			remaining--
			r.factRows++
			if r.budget != nil {
				*r.budget--
			}
			var h statsQualityHour
			if err := rows.Scan(&h.Bucket, &h.UserID, &h.TokenID, &h.ChannelID, &h.ModelName, &h.UsageGroup, &h.IsStream, &h.Counters); err != nil {
				return err
			}
			var counts qualityCounters
			if err := common.UnmarshalJsonStr(h.Counters, &counts); err != nil {
				return err
			}
			if err := r.accumulate(h.StatsQualityDimensions, h.Bucket, counts); err != nil {
				return err
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}
	}
	remaining = min(remaining, statsRawLimit-r.detailRows)
	// At most two index-bounded edge queries. Never scan raw history to
	// reconstruct an expired edge, nor include an entire overlapping hour.
	edges := []StatsRange{{Start: span.Start, End: min(first, span.End)}, {Start: max(last, first), End: span.End}}
	for _, edge := range edges {
		if edge.Start >= edge.End {
			continue
		}
		var events []StatsQualityEvent
		db := applyStatsFilters(tx, access, r.query.Filters, true).Where("observed_at >= ? AND observed_at < ?", edge.Start, edge.End)
		if attempt {
			db = db.Where("attempt > 0")
		} else {
			db = db.Where("attempt = 0")
		}
		if err := db.Limit(remaining + 1).Find(&events).Error; err != nil {
			return err
		}
		if len(events) > remaining {
			return ErrStatsComplex
		}
		remaining -= len(events)
		r.factRows += len(events)
		r.detailRows += len(events)
		if r.budget != nil {
			*r.budget -= len(events)
		}
		for _, event := range events {
			if err := tx.Statement.Context.Err(); err != nil {
				return err
			}
			var counts qualityCounters
			counts.add(event)
			if err := r.accumulate(event.StatsQualityDimensions, event.ObservedAt, counts); err != nil {
				return err
			}
		}
	}
	return nil
}

func statsQualityQuery(ctx context.Context, access StatsAccess, q StatsQuery, loc *time.Location, remaining *int) (map[string]any, error) {
	if q.Dataset != "request" && q.Dataset != "attempt" || q.Mode != "" || q.Filters.RequestID != "" {
		return nil, ErrStatsUnsupported
	}
	if err := validateStatsFilters(access, q.Filters, q.Dataset); err != nil {
		return nil, err
	}
	if err := validateStatsQuery(access, q); err != nil {
		return nil, err
	}
	if q.Range.Start <= 0 || q.Range.End <= q.Range.Start || q.Range.End-q.Range.Start > access.MaxRange || q.Range.End > time.Now().Unix() || loc == nil {
		return nil, ErrStatsInvalid
	}
	if !StatsQualityEnabled() {
		return nil, ErrStatsNotReady
	}
	result := qualityResults{query: q, loc: loc, groups: make(map[statsGroup]*qualityCounters), budget: remaining}
	var coverage StatsCoverage
	err := statsReadTx(ctx, func(tx *gorm.DB) error {
		var err error
		coverage, err = qualityCoverage(tx, q.Range)
		if err != nil || coverage.Status == "unavailable" {
			return err
		}
		// A crash can leave already committed batches inside a gap. Only
		// merge confirmed intervals, including in allow_partial mode.
		start := q.Range.Start
		segments := 0
		for i := range len(coverage.MissingRanges) + 1 {
			end := q.Range.End
			if i < len(coverage.MissingRanges) {
				end = coverage.MissingRanges[i].Start
			}
			if start < end {
				segments++
				if segments > qualityMaxSegments {
					return ErrStatsComplex
				}
				coverage.RawTailIncluded = coverage.RawTailIncluded || start%3600 != 0 || end%3600 != 0
				if err := result.read(tx, access, StatsRange{Start: start, End: end}); err != nil {
					return err
				}
			}
			if i < len(coverage.MissingRanges) {
				start = coverage.MissingRanges[i].End
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	var totalSeconds int64
	if coverage.Status == "complete" {
		totalSeconds = q.Range.End - q.Range.Start
		if q.Granularity == "" && len(q.GroupBy) == 0 && len(result.groups) == 0 {
			result.groups[statsGroup{}] = &qualityCounters{}
		}
	}
	rows := make([]map[string]any, 0, len(result.groups))
	for key, a := range result.groups {
		seconds := totalSeconds
		if coverage.Status == "complete" && q.Granularity != "" {
			seconds = statsBucketSeconds(q, key.Bucket, loc)
		}
		row := a.measures(q.Metrics, seconds)
		if q.Granularity != "" {
			row["bucket_start"] = key.Bucket
		}
		for i, dim := range q.GroupBy {
			row[dim] = key.Values[i]
		}
		rows = append(rows, row)
	}
	// The query already fixes the requested range. Its gaps describe exactly
	// which seconds contributed, independent of later collector heartbeats.
	snapshot := statsPageSnapshot{missingRanges: coverage.MissingRanges}
	if q.IncludeTotal && (coverage.Status == "complete" || len(rows) > 0) {
		snapshot.total = result.total.measures(q.Metrics, totalSeconds)
	}
	page, err := statsPage(access, q, loc, rows, snapshot)
	if err != nil {
		return nil, err
	}
	page["status"], page["coverage"] = coverage.Status, coverage
	page["percentiles"] = "histogram_upper_bound_10_percent"
	page["dispatch_scope"] = "instrumented_channel_attempts"
	return page, nil
}
