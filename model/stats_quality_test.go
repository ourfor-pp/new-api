package model

import (
	"math"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStatsQualityDatabaseMatrix(t *testing.T) {
	for _, dialect := range []common.DatabaseType{common.DatabaseTypeSQLite, common.DatabaseTypeMySQL, common.DatabaseTypePostgreSQL} {
		t.Run(string(dialect), func(t *testing.T) {
			db := setupStatsRollupDB(t, dialect)
			t.Setenv("STATS_QUALITY_ENABLED", "true")
			require.NoError(t, MigrateStatsQuality(db))
			t.Cleanup(func() {
				assert.NoError(t, db.Migrator().DropTable(&StatsQualityEvent{}, &statsQualityHour{}, &statsQualityWindow{}))
			})
			worker := &qualityCollector{db: db, retention: qualityRetentionPolicy()}
			old := qualityWriter.Swap(worker)
			t.Cleanup(func() { qualityWriter.Store(old) })
			base := time.Now().Unix()/3600*3600 - 3*3600
			dim := StatsQualityDimensions{UserID: 7, TokenID: 10, ChannelID: 3, ModelName: "M", UsageGroup: "default", IsStream: true}
			other := dim
			other.UserID = 8
			another := dim
			another.ModelName = "m"
			first := StatsQualityEvent{StatsQualityDimensions: dim, RequestID: "A", Outcome: "success", ObservedAt: base - 1, LatencyMS: 1, TTFTMS: common.GetPointer(int64(0)), GenerationMS: 1, OutputTokens: 1}
			recovered := StatsQualityEvent{StatsQualityDimensions: dim, RequestID: "B", Outcome: "success", ObservedAt: base + 60, LatencyMS: 2, TTFTMS: common.GetPointer(int64(1)), GenerationMS: 2, OutputTokens: 5, Retries: 1, ChannelSwitches: 1}
			last := StatsQualityEvent{StatsQualityDimensions: dim, RequestID: "C", Outcome: "failure", ObservedAt: base + 3600, LatencyMS: 9}
			failed := StatsQualityEvent{StatsQualityDimensions: dim, RequestID: "B", Attempt: 1, Outcome: "failure", ObservedAt: base + 1, LatencyMS: 1}
			failed.ChannelID = 4
			retry := StatsQualityEvent{StatsQualityDimensions: dim, RequestID: "B", Attempt: 2, Outcome: "success", ObservedAt: base + 60, LatencyMS: 1}
			window := statsQualityWindow{Since: base - 100, Until: base + 3700}
			require.NoError(t, worker.persist([]StatsQualityEvent{first, recovered, last, failed, retry, recovered}, window))
			require.NoError(t, MigrateStatsQuality(db))
			window = worker.window
			window.Until += 1
			require.NoError(t, worker.persist([]StatsQualityEvent{recovered,
				{StatsQualityDimensions: other, RequestID: "other", Outcome: "failure", ObservedAt: base, LatencyMS: 100},
				{StatsQualityDimensions: another, RequestID: "lower", Outcome: "failure", ObservedAt: base + 1, LatencyMS: 100},
				{StatsQualityDimensions: dim, RequestID: "D", Outcome: "rejected", ObservedAt: base + 500, LatencyMS: 2},
				{StatsQualityDimensions: dim, RequestID: "E", Outcome: "cancelled", ObservedAt: base + 3601, LatencyMS: 500},
			}, window))
			access := StatsAccess{Owner: 7, Actor: 7, Channel: true, MaxRange: 86400}
			q := StatsQuery{Dataset: "request", Range: StatsRange{Start: base - 1, End: base + 3601}, Metrics: statsQualityMetrics("request"), GroupBy: []string{"model", "usage_group"}, Filters: StatsFilters{Models: []string{"M"}, TokenIDs: []int{10}}, IncludeTotal: true}
			query := func(q StatsQuery) map[string]any {
				q.ID = "sample"
				result, err := QueryStats(t.Context(), access, StatsRequest{Scope: "self", Timezone: "UTC", Consistency: "allow_partial", Queries: []StatsQuery{q}})
				require.NoError(t, err)
				return result["results"].(map[string]any)["sample"].(map[string]any)
			}
			budget := 2
			_, err := statsQualityQuery(t.Context(), access, q, time.UTC, &budget)
			require.ErrorIs(t, err, ErrStatsComplex)
			budget = 3
			_, err = statsQualityQuery(t.Context(), access, q, time.UTC, &budget)
			require.NoError(t, err)
			assert.Zero(t, budget)
			page := query(q)
			require.Equal(t, "complete", page["status"])
			rows := page["rows"].([]map[string]any)
			require.Len(t, rows, 1)
			row := rows[0]
			assert.Equal(t, "4", row["request_count"])
			assert.Equal(t, "2", row["success_count"])
			assert.Equal(t, "1", row["failure_count"])
			assert.Equal(t, "1", row["rejected_count"])
			assert.Equal(t, "0", row["cancelled_count"])
			assert.Equal(t, 2.0/3, row["success_rate"])
			assert.Equal(t, "1", row["retry_count"])
			assert.Equal(t, "1", row["channel_switch_count"])
			assert.Equal(t, 3.5, row["avg_latency_ms"])
			assert.Equal(t, int64(2), row["p50_latency_ms"])
			assert.Equal(t, int64(9), row["p99_latency_ms"])
			assert.Equal(t, "2", row["ttft_samples"])
			assert.Equal(t, 0.5, row["avg_ttft_ms"])
			assert.Equal(t, 2000.0, row["output_tps"])
			assert.Equal(t, row["p95_latency_ms"], page["total"].(map[string]any)["p95_latency_ms"])

			edge := q
			edge.Range = StatsRange{Start: base + 10, End: base + 3600}
			assert.True(t, query(edge)["coverage"].(StatsCoverage).RawTailIncluded)
			edge.Range.Start = base
			assert.False(t, query(edge)["coverage"].(StatsCoverage).RawTailIncluded)

			empty := q
			empty.Filters.Models = []string{"idle"}
			empty.Metrics = []string{"request_count", "success_rate", "avg_rpm"}
			page = query(empty)
			assert.Empty(t, page["rows"])
			assert.Equal(t, map[string]any{"request_count": "0", "success_rate": nil, "avg_rpm": 0.0}, page["total"])
			empty.Range.End = base + 3800
			assert.NotContains(t, query(empty), "total")

			attempts := q
			attempts.Dataset = "attempt"
			attempts.GroupBy = []string{"channel_id"}
			attempts.Metrics = []string{"attempt_count", "success_count", "failure_count", "avg_ttft_ms"}
			page = query(attempts)
			assert.Equal(t, []map[string]any{
				{"channel_id": 3, "attempt_count": "1", "success_count": "1", "failure_count": "0", "avg_ttft_ms": nil},
				{"channel_id": 4, "attempt_count": "1", "success_count": "0", "failure_count": "1", "avg_ttft_ms": nil},
			}, page["rows"])
			_, err = statsQualityQuery(t.Context(), StatsAccess{Owner: 7, Actor: 7}, attempts, time.UTC, &budget)
			require.ErrorIs(t, err, ErrStatsForbidden)

			// A heartbeat changes only the coverage of the longer query. Both
			// rankings and their totals stay the same across the two reads.
			complete := attempts
			complete.ID, complete.Limit, complete.Granularity = "sample", 1, "hour"
			complete.Metrics = []string{"attempt_count", "avg_rpm"}
			page = query(complete)
			assert.Equal(t, 120.0/3602, page["total"].(map[string]any)["avg_rpm"])
			partial := complete
			partial.Range.End = base + 3800
			partial.Cursor = query(partial)["page"].(map[string]any)["next_cursor"].(string)
			complete.Cursor = page["page"].(map[string]any)["next_cursor"].(string)
			window.Until++
			require.NoError(t, worker.persist(nil, window))
			assert.Equal(t, 4, query(complete)["rows"].([]map[string]any)[0]["channel_id"])
			_, err = QueryStats(t.Context(), access, StatsRequest{Scope: "self", Timezone: "UTC", Consistency: "allow_partial", Queries: []StatsQuery{partial}})
			require.ErrorIs(t, err, ErrStatsCursor)
			lookups, err := StatsQualityOutcomes(db, []*Log{
				{Id: 1, UserId: 7, TokenId: 10, RequestId: "B", Type: LogTypeError},
				{Id: 2, UserId: 7, TokenId: 11, RequestId: "B", Type: LogTypeError},
				{Id: 3, UserId: 8, TokenId: 10, RequestId: "B", Type: LogTypeError},
				{Id: 4, UserId: 7, TokenId: 10, RequestId: "missing", Type: LogTypeError},
			})
			require.NoError(t, err)
			require.Len(t, lookups, 1)
			assert.Equal(t, "success", lookups[1].FinalOutcome)
			require.NotNil(t, lookups[1].RecoveredByRetry)
			assert.True(t, *lookups[1].RecoveredByRetry)
			// Time outside acknowledged windows is missing, not a zero sample.
			q.Range.End = base + 3800
			page = query(q)
			assert.Equal(t, "partial", page["status"])
			assert.Equal(t, []StatsRange{{Start: window.Until, End: q.Range.End}}, page["coverage"].(StatsCoverage).MissingRanges)
			assert.Nil(t, page["total"].(map[string]any)["avg_rpm"])
			q.Range.Start = base + 3790
			page = query(q)
			assert.Equal(t, "unavailable", page["status"])
			assert.Empty(t, page["rows"])
			assert.NotContains(t, page, "total")
			// A batch may have committed but not advanced the watermark before a crash.
			// The next heartbeat must not certify those records retroactively.
			restarted := qualityCollector{db: db}
			require.NoError(t, restarted.persist([]StatsQualityEvent{
				{StatsQualityDimensions: dim, RequestID: "gap", ObservedAt: base + 3795, Outcome: "failure"},
				{StatsQualityDimensions: dim, RequestID: "resumed", ObservedAt: base + 3950, Outcome: "success"},
			}, statsQualityWindow{Since: base + 3900, Until: base + 4000}))
			q.Range = StatsRange{Start: base + 3600, End: base + 4000}
			page = query(q)
			assert.Equal(t, "partial", page["status"])
			assert.Equal(t, []StatsRange{{Start: window.Until, End: base + 3900}}, page["coverage"].(StatsCoverage).MissingRanges)
			assert.Equal(t, "3", page["total"].(map[string]any)["request_count"])
			assert.Equal(t, "1", page["total"].(map[string]any)["failure_count"])
			q.ID = "incomplete"
			_, err = QueryStats(t.Context(), access, StatsRequest{Scope: "self", Queries: []StatsQuery{q}})
			require.ErrorIs(t, err, ErrStatsCoverage)
			// A rollback within one pending batch must not re-certify old
			// samples when the clock passes through their seconds again.
			replay := qualityCollector{db: db}
			start := base + 5000
			require.NoError(t, replay.persist([]StatsQualityEvent{
				{StatsQualityDimensions: dim, RequestID: "old", ObservedAt: start + 70, Outcome: "failure"},
			}, statsQualityWindow{Since: start, Until: start + 100}))
			replay.flushBatch([]StatsQualityEvent{
				{StatsQualityDimensions: dim, RequestID: "late", ObservedAt: start + 120, Outcome: "failure"},
				{StatsQualityDimensions: dim, RequestID: "reused", ObservedAt: start + 60, Outcome: "failure"},
			}, false, start+80)
			replay.flushBatch(nil, true, start+110)
			replay.flushBatch([]StatsQualityEvent{
				{StatsQualityDimensions: dim, RequestID: "after", ObservedAt: start + 121, Outcome: "success"},
			}, false, start+150)
			q.Range = StatsRange{Start: start, End: start + 150}
			page = query(q)
			assert.Equal(t, []StatsRange{{Start: start + 60, End: start + 121}}, page["coverage"].(StatsCoverage).MissingRanges)
			assert.Equal(t, "1", page["total"].(map[string]any)["request_count"])
			assert.Equal(t, "0", page["total"].(map[string]any)["failure_count"])
			q.Range = StatsRange{Start: base + 3600, End: base + 4000}
			// The old wall clock confirmed a future interval. A flush after
			// rewind must keep past coverage and revoke the overlapping tail.
			future := time.Now().Unix() + 3600
			require.NoError(t, worker.persist(nil, statsQualityWindow{Since: base, Until: future}))
			_, err = qualityCoverage(db, q.Range)
			require.ErrorIs(t, err, ErrStatsCoverage)
			worker.flush()
			assert.Equal(t, "complete", query(q)["status"])
			rewound, err := qualityCoverage(db, StatsRange{Start: future - 60, End: future})
			require.NoError(t, err)
			assert.Equal(t, "unavailable", rewound.Status)

			// A later prune followed by an earlier read cannot bring back
			// expired detail. Only complete hours are still reconstructable.
			worker.prune(base + 16*86400)
			q.Range = StatsRange{Start: base + 1, End: base + 100}
			assert.Equal(t, "unavailable", query(q)["status"])
			q.Range = StatsRange{Start: base, End: base + 3600}
			page = query(q)
			assert.Equal(t, "2", page["total"].(map[string]any)["request_count"])
			var details int64
			require.NoError(t, db.Model(&StatsQualityEvent{}).Count(&details).Error)
			assert.Zero(t, details)
			worker.prune(base + 370*86400)
			assert.Equal(t, "unavailable", query(q)["status"])

			// A partial database restore must not turn a missing fact table
			// into a confirmed interval with zero traffic.
			qualityWriter.Store(&restarted)
			for _, missing := range []any{&statsQualityHour{}, &StatsQualityEvent{}} {
				require.NoError(t, db.Create(&statsQualityWindow{Since: base, Until: base + 3600}).Error)
				require.NoError(t, db.Migrator().DropTable(missing))
				require.NoError(t, MigrateStatsQuality(db))
				require.NoError(t, MigrateStatsQuality(db))
				assert.Equal(t, "unavailable", query(q)["status"])
			}
		})
	}
}

func TestStatsQualityRetentionAfterDisable(t *testing.T) {
	db := setupStatsRollupDB(t, common.DatabaseTypeSQLite)
	t.Setenv("STATS_QUALITY_ENABLED", "true")
	require.NoError(t, MigrateStatsQuality(db))
	now := time.Now().Unix()
	worker := qualityCollector{db: db}
	require.NoError(t, worker.persist([]StatsQualityEvent{
		{RequestID: "expired", ObservedAt: now - 16*86400, Outcome: "success"},
		{RequestID: "retained", ObservedAt: now - 86400, Outcome: "success"},
	}, statsQualityWindow{Since: now - 16*86400, Until: now - 60}))
	t.Setenv("STATS_QUALITY_ENABLED", "false")
	stop := StartStatsQuality()
	t.Cleanup(stop)
	assert.False(t, StatsQualityEnabled())
	RecordStatsQuality(StatsQualityEvent{RequestID: "disabled", Outcome: "failure"})
	stop()
	var ids []string
	require.NoError(t, db.Model(&StatsQualityEvent{}).Pluck("request_id", &ids).Error)
	assert.Equal(t, []string{"retained"}, ids)
	var hours int64
	require.NoError(t, db.Model(&statsQualityHour{}).Count(&hours).Error)
	assert.EqualValues(t, 2, hours)
	var windows []statsQualityWindow
	require.NoError(t, db.Find(&windows).Error)
	assert.Equal(t, []statsQualityWindow{worker.window}, windows)
	// Reconcile a future watermark on restart before the first timer tick.
	require.NoError(t, db.Create(&statsQualityWindow{Since: now - 60, Until: now + 3600}).Error)
	// An unconfirmed last batch can be newer than the last watermark.
	require.NoError(t, worker.persist([]StatsQualityEvent{
		{RequestID: "future", ObservedAt: now + 3605, Outcome: "failure"},
	}, worker.window))
	t.Setenv("STATS_QUALITY_ENABLED", "true")
	stop = StartStatsQuality()
	t.Cleanup(stop)
	require.True(t, StatsQualityEnabled())
	coverage, err := qualityCoverage(db, StatsRange{Start: now + 3500, End: now + 3600})
	require.NoError(t, err)
	assert.Equal(t, "unavailable", coverage.Status)
	stop()
	t.Setenv("STATS_QUALITY_ENABLED", "false")
	stop = StartStatsQuality()
	stop()
	// After detail ages out the surviving hourly counters still contain
	// the old event. A second restart must honor the durable boundary.
	require.NoError(t, db.Where("request_id = ?", "future").Delete(&StatsQualityEvent{}).Error)
	t.Setenv("STATS_QUALITY_ENABLED", "true")
	stop = StartStatsQuality()
	resumed := qualityWriter.Load()
	stop()
	require.NotNil(t, resumed)
	resumed.flushBatch(nil, false, now+3700)
	var restored statsQualityWindow
	require.NoError(t, db.Where("until = ? AND until > since", now+3700).First(&restored).Error)
	assert.Equal(t, now+3606, restored.Since)
	t.Setenv("STATS_QUALITY_ENABLED", "false")

	// A partial restore still needs to expire the surviving request IDs.
	require.NoError(t, db.Migrator().DropTable(&statsQualityHour{}))
	require.NoError(t, db.Model(&StatsQualityEvent{}).Where("request_id = ?", "retained").
		UpdateColumn("observed_at", now-16*86400).Error)
	stop = StartStatsQuality()
	stop()
	var count int64
	require.NoError(t, db.Model(&StatsQualityEvent{}).Count(&count).Error)
	assert.Zero(t, count)
	assert.False(t, db.Migrator().HasTable(&statsQualityHour{}))
}

func TestStatsQualityThroughputLargeSamples(t *testing.T) {
	var a, b qualityCounters
	sample := StatsQualityEvent{Outcome: "success", GenerationMS: 1000, OutputTokens: math.MaxInt64}
	a.add(sample)
	b.add(sample)
	a.merge(b)
	assert.Equal(t, float64(math.MaxInt64), a.measures([]string{"output_tps"}, 1)["output_tps"])
}
