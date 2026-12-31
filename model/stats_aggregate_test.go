package model

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func statsAggregate(access StatsAccess, q StatsQuery, loc *time.Location, facts []StatsFact) (map[string]any, error) {
	return statsActivity(nil, access, q, loc, facts)
}

func statsActivity(tx *gorm.DB, access StatsAccess, q StatsQuery, loc *time.Location, facts []StatsFact) (map[string]any, error) {
	view := newStatsView(q, loc)
	for i := range facts {
		if err := view.add(&facts[i]); err != nil {
			return nil, err
		}
	}
	return view.finish(tx, access)
}

func TestStatsAggregateRankingAndTotals(t *testing.T) {
	access := StatsAccess{Actor: 1, Admin: true}
	hour := statsFactFromLog(&Log{Type: LogTypeConsume, CreatedAt: 3700, UserId: 7, TokenId: 4, Quota: 12, PromptTokens: 7,
		Other: `{"cache_tokens":2,"cache_creation_tokens":3,"cache_creation_tokens_5m":3,"cache_creation_tokens_1h":2}`})
	require.NoError(t, hour.merge(statsFactFromLog(&Log{Type: LogTypeConsume, CreatedAt: 3750, UserId: 7, TokenId: 4, Quota: -2, CompletionTokens: 4,
		Other: `{"cache_tokens":0,"cache_write_tokens":0}`})))
	facts := []StatsFact{hour,
		statsFactFromLog(&Log{Type: LogTypeConsume, CreatedAt: 7200, UserId: 7, TokenId: 3, Quota: 9}),
		statsFactFromLog(&Log{Type: LogTypeConsume, CreatedAt: 7210, UserId: 8, TokenId: 5, Quota: 10}),
	}
	q := StatsQuery{Dataset: "consumption", GroupBy: []string{"token_id"}, Limit: 1, IncludeTotal: true,
		Metrics: []string{"quota", "consumption_count", "total_tokens", "cache_read_tokens", "cache_write_tokens", "active_token_count", "active_user_count", "first_consumed_at", "last_consumed_at"},
		OrderBy: []StatsOrder{{Field: "quota", Direction: "desc"}}}
	require.NoError(t, validateStatsQuery(access, q))
	first, err := statsAggregate(access, q, time.UTC, facts)
	require.NoError(t, err)
	assert.Equal(t, []map[string]any{{
		"token_id": 4, "quota": "10", "consumption_count": "2", "total_tokens": "11",
		"cache_read_tokens": "2", "cache_write_tokens": "5", "cache_read_samples": "2", "cache_write_samples": "2",
		"active_token_count": "1", "active_user_count": "1", "first_consumed_at": int64(3700), "last_consumed_at": int64(3750),
	}}, first["rows"])
	assert.Equal(t, map[string]any{
		"quota": "29", "consumption_count": "4", "total_tokens": "11",
		"cache_read_tokens": nil, "cache_write_tokens": nil, "cache_read_samples": "2", "cache_write_samples": "2",
		"active_token_count": "3", "active_user_count": "2", "first_consumed_at": int64(3700), "last_consumed_at": int64(7210),
	}, first["total"])

	q.Cursor = first["page"].(map[string]any)["next_cursor"].(string)
	second, err := statsAggregate(access, q, time.UTC, facts)
	require.NoError(t, err)
	assert.Equal(t, 5, second["rows"].([]map[string]any)[0]["token_id"])
	assert.Equal(t, first["total"], second["total"])
	_, err = statsAggregate(StatsAccess{Owner: 7, Actor: 7}, q, time.UTC, facts)
	assert.ErrorIs(t, err, ErrStatsCursor)
	_, err = statsAggregate(access, q, time.FixedZone("Asia/Shanghai", 28800), facts)
	assert.ErrorIs(t, err, ErrStatsCursor)
	// Every token still has one user, but the distinct total drops from two to one.
	facts[2].UserID = 7
	_, err = statsAggregate(access, q, time.UTC, facts)
	assert.ErrorIs(t, err, ErrStatsCursor)
	facts[2].UserID = 8
	facts[1].QuotaSum = 99
	_, err = statsAggregate(access, q, time.UTC, facts)
	assert.ErrorIs(t, err, ErrStatsCursor)
}

func TestStatsAggregateCalendarAndActivity(t *testing.T) {
	loc := time.FixedZone("Asia/Shanghai", 28800)
	// Jan 1 2024 is a Monday. All calendar boundaries coincide at midnight.
	midnight := time.Date(2024, 1, 1, 0, 0, 0, 0, loc)
	span := StatsRange{Start: midnight.Unix() - 30, End: midnight.Unix() + 90}
	facts := []StatsFact{
		statsFactFromLog(&Log{Type: LogTypeConsume, CreatedAt: span.Start, UserId: 1, TokenId: 1, PromptTokens: 10}),
		statsFactFromLog(&Log{Type: LogTypeConsume, CreatedAt: midnight.Unix(), UserId: 1, TokenId: 1, CompletionTokens: 8}),
		statsFactFromLog(&Log{Type: LogTypeConsume, CreatedAt: span.End - 1, UserId: 1, TokenId: 2, PromptTokens: 2, CompletionTokens: 2}),
	}
	access := StatsAccess{Actor: 1, Owner: 1}
	for granularity, start := range map[string]time.Time{
		"hour": midnight.Add(-time.Hour), "day": midnight.AddDate(0, 0, -1),
		"week": midnight.AddDate(0, 0, -7), "month": midnight.AddDate(0, -1, 0),
	} {
		q := StatsQuery{Dataset: "consumption", Range: span, Granularity: granularity,
			Metrics: []string{"avg_tpm", "avg_consumptions_per_minute"}, IncludeTotal: true}
		got, err := statsAggregate(access, q, loc, facts)
		require.NoError(t, err)
		assert.Equal(t, []map[string]any{
			{"bucket_start": start.Unix(), "avg_tpm": 20.0, "avg_consumptions_per_minute": 2.0},
			{"bucket_start": midnight.Unix(), "avg_tpm": 8.0, "avg_consumptions_per_minute": 4.0 / 3},
		}, got["rows"], granularity)
		assert.Equal(t, map[string]any{"avg_tpm": 11.0, "avg_consumptions_per_minute": 1.5}, got["total"])
	}
	q := StatsQuery{Dataset: "consumption", Range: span, Mode: "active_trend", Entity: "token", Granularity: "day", IncludeTotal: true}
	require.NoError(t, validateStatsQuery(access, q))
	got, err := statsActivity(nil, access, q, loc, facts)
	require.NoError(t, err)
	assert.Equal(t, []map[string]any{
		{"bucket_start": midnight.AddDate(0, 0, -1).Unix(), "active_token_count": "1"},
		{"bucket_start": midnight.Unix(), "active_token_count": "2"},
	}, got["rows"])
	assert.Equal(t, map[string]any{"active_token_count": "2"}, got["total"])
	q.Mode, q.Entity, q.Granularity = "active_count", "user", ""
	got, err = statsActivity(nil, access, q, loc, facts)
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"active_user_count": "1"}, got["total"])

	// The first UTC hour starts at Unix zero. Only one minute intersects the range.
	q = StatsQuery{Dataset: "consumption", Range: StatsRange{Start: 3540, End: 3660}, Granularity: "hour",
		Metrics: []string{"avg_tpm"}, IncludeTotal: true}
	got, err = statsAggregate(access, q, time.UTC, []StatsFact{
		statsFactFromLog(&Log{Type: LogTypeConsume, CreatedAt: 3540, PromptTokens: 10}),
		statsFactFromLog(&Log{Type: LogTypeConsume, CreatedAt: 3600, PromptTokens: 20}),
	})
	require.NoError(t, err)
	assert.Equal(t, []map[string]any{
		{"bucket_start": int64(0), "avg_tpm": 10.0},
		{"bucket_start": int64(3600), "avg_tpm": 20.0},
	}, got["rows"])
	assert.Equal(t, map[string]any{"avg_tpm": 15.0}, got["total"])
}

func TestStatsAggregateDomainsAndValidation(t *testing.T) {
	access := StatsAccess{Owner: 1, Actor: 1, Inventory: true}
	q := StatsQuery{Dataset: "errors", GroupBy: []string{"model", "status_code", "error_type"}, Metrics: []string{"error_count"}}
	require.NoError(t, validateStatsQuery(access, q))
	got, err := statsAggregate(access, q, time.UTC, []StatsFact{
		statsFactFromLog(&Log{Type: LogTypeError, ModelName: "m"}),
		statsFactFromLog(&Log{Type: LogTypeError, ModelName: "m", Other: `{"error_type":"upstream","status_code":502}`}),
	})
	require.NoError(t, err)
	assert.Equal(t, []map[string]any{
		{"model": "m", "status_code": 502, "error_type": "upstream", "error_count": "1"},
		{"model": "m", "status_code": nil, "error_type": nil, "error_count": "1"},
	}, got["rows"])

	for _, tc := range []struct {
		dataset, metric, count string
	}{
		{"refund", "refund_quota", "refund_count"},
		{"adjustment", "quota_delta", "adjustment_count"},
	} {
		q := StatsQuery{Dataset: tc.dataset, Metrics: []string{tc.metric, tc.count}}
		require.NoError(t, validateStatsQuery(access, q))
		out, err := statsAggregate(access, q, time.UTC, []StatsFact{{EventCount: 2, QuotaSum: -3}})
		require.NoError(t, err)
		assert.Equal(t, []map[string]any{{tc.metric: "-3", tc.count: "2"}}, out["rows"])
	}
	q = StatsQuery{Dataset: "consumption", Metrics: []string{"total_tokens", "first_consumed_at", "avg_tpm"}}
	got, err = statsAggregate(access, q, time.UTC, nil)
	require.NoError(t, err)
	assert.Equal(t, []map[string]any{{"total_tokens": "0", "first_consumed_at": nil, "avg_tpm": nil}}, got["rows"])
	_, err = statsAggregate(access, q, time.UTC, []StatsFact{{PromptTokensSum: math.MaxInt64, CompletionTokensSum: 1}})
	assert.ErrorIs(t, err, ErrStatsTooLarge)
	for _, bad := range []StatsQuery{
		{Dataset: "refund", Metrics: []string{"quota"}},
		{Dataset: "adjustment", Metrics: []string{"quota_delta"}, GroupBy: []string{"model"}},
		{Dataset: "errors", Metrics: []string{"error_count"}, OrderBy: []StatsOrder{{"quota", "asc"}}},
		{Dataset: "consumption", Metrics: []string{"quota"}, GroupBy: []string{"token_id", "token_id"}},
		{Dataset: "consumption", Mode: "active_trend", Entity: "model", Granularity: "hour"},
		{Dataset: "consumption", Mode: "inactive", Entity: "token", Candidates: StatsFilters{TokenIDs: []int{}}},
		{Dataset: "consumption", Mode: "last", Entity: "token", Candidates: StatsFilters{TokenIDs: []int{1}}},
	} {
		assert.ErrorIs(t, validateStatsQuery(access, bad), ErrStatsInvalid, "%+v", bad)
	}
	q.GroupBy = []string{"channel_id"}
	assert.ErrorIs(t, validateStatsQuery(access, q), ErrStatsForbidden)
	q = StatsQuery{Dataset: "consumption", Mode: "last", Entity: "channel"}
	assert.ErrorIs(t, validateStatsQuery(access, q), ErrStatsForbidden)
}

// A shared single-connection database catches attempts to open nested reads.
// Also exercise an independent main database with each log dialect.
func setupStatsQueryDB(t *testing.T, dialect common.DatabaseType) (shared, separate *gorm.DB) {
	t.Helper()
	shared = setupStatsRollupDB(t, dialect)
	previousDB, previousType, previousConsume := DB, common.MainDatabaseType(), common.LogConsumeEnabled
	t.Cleanup(func() {
		DB, common.LogConsumeEnabled = previousDB, previousConsume
		common.SetDatabaseTypes(previousType, dialect)
		initCol()
	})
	DB, common.LogConsumeEnabled = shared, true
	common.SetDatabaseTypes(dialect, dialect)
	initCol()
	separate, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	conn, err := separate.DB()
	require.NoError(t, err)
	conn.SetMaxOpenConns(1)
	t.Cleanup(func() { assert.NoError(t, conn.Close()) })
	return shared, separate
}

func TestStatsActivityDatabaseMatrix(t *testing.T) {
	for _, dialect := range []common.DatabaseType{common.DatabaseTypeSQLite, common.DatabaseTypeMySQL, common.DatabaseTypePostgreSQL} {
		t.Run(string(dialect), func(t *testing.T) {
			logs, separate := setupStatsQueryDB(t, dialect)
			const hour int64 = 1740002400
			// The less recent token is behind the old caller's 300-record cap.
			history := []Log{{Type: LogTypeConsume, CreatedAt: hour, UserId: 7, TokenId: 2, ModelName: "earlier"}}
			for i := range 301 {
				history = append(history, Log{UserId: 7, TokenId: 1, Type: LogTypeConsume, CreatedAt: hour + 1,
					Group: "normal", ModelName: "busy", ChannelId: 33, Quota: i, Content: "private"})
			}
			history = append(history,
				Log{Type: LogTypeRefund, CreatedAt: hour + 2, UserId: 7, TokenId: 3},
				Log{Type: LogTypeConsume, CreatedAt: hour + 3, UserId: 8, TokenId: 4},
				Log{Type: LogTypeConsume, CreatedAt: hour + 4, UserId: 7, TokenId: 1, IsStream: true, Quota: 400},
				Log{Type: LogTypeConsume, CreatedAt: hour + 3600, UserId: 7, TokenId: 3},
			)
			require.NoError(t, logs.CreateInBatches(history, 40).Error)
			// Older logs with no stream flag must match the same filter in
			// the raw scan, published hour and last-event lookup.
			require.NoError(t, logs.Model(&Log{}).Where("quota = ?", 300).Update("is_stream", nil).Error)
			require.NoError(t, InitStatsRollup())
			access := StatsAccess{Actor: 7, Owner: 7, MaxRange: 86400, Inventory: true}
			q := StatsQuery{Dataset: "consumption", Range: StatsRange{Start: hour, End: hour + 3600},
				Filters: StatsFilters{IsStream: common.GetPointer(false)},
				Mode:    "recent_distinct", Entity: "token", Limit: 2, IncludeLastEvent: true, IncludeTotal: true}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			read := func(q StatsQuery) map[string]any {
				t.Helper()
				q.ID = "activity"
				out, err := QueryStats(ctx, access, StatsRequest{Scope: "self", Timezone: "UTC", Queries: []StatsQuery{q}})
				require.NoError(t, err)
				return out["results"].(map[string]any)[q.ID].(map[string]any)
			}
			raw := read(q)
			require.NoError(t, RebuildStatsHour(ctx, hour))
			rolled := read(q)
			assert.True(t, raw["coverage"].(StatsCoverage).RawTailIncluded)
			assert.False(t, rolled["coverage"].(StatsCoverage).RawTailIncluded)
			assert.Equal(t, raw["items"], rolled["items"])
			items := raw["items"].([]map[string]any)
			require.Len(t, items, 2)
			assert.Equal(t, 1, items[0]["token_id"])
			assert.Equal(t, 2, items[1]["token_id"])
			assert.Equal(t, "2", raw["total"])
			last := items[0]["last_event"].(map[string]any)
			assert.Equal(t, "300", last["quota"])
			assert.Equal(t, false, last["is_stream"])
			assert.Equal(t, "normal", last["usage_group"])
			assert.NotContains(t, last, "channel_id")
			assert.NotContains(t, last, "content")
			assert.NotContains(t, last, "id")
			assert.NotContains(t, items[0], "last_log_id")

			// A late insert can replace the last event on page one without
			// changing either timestamp or the order of any entity.
			q.ID, q.Limit = "activity", 1
			next := q
			next.Cursor = read(q)["page"].(map[string]any)["next_cursor"].(string)
			assert.Equal(t, 2, read(next)["items"].([]map[string]any)[0]["token_id"])
			timesOnly := q
			timesOnly.IncludeLastEvent = false
			timesOnly.Cursor = read(timesOnly)["page"].(map[string]any)["next_cursor"].(string)
			require.NoError(t, createLog(&Log{Type: LogTypeConsume, UserId: 7, TokenId: 1, CreatedAt: hour + 1, Quota: 301}))
			_, err := QueryStats(ctx, access, StatsRequest{Scope: "self", Timezone: "UTC", Queries: []StatsQuery{next}})
			assert.ErrorIs(t, err, ErrStatsCursor)
			assert.Equal(t, 2, read(timesOnly)["items"].([]map[string]any)[0]["token_id"])
			latest := read(q)["items"].([]map[string]any)[0]
			assert.Equal(t, "301", latest["last_event"].(map[string]any)["quota"])
			assert.Equal(t, items[0]["last_consumed_at"], latest["last_consumed_at"])
			q.Mode, q.Limit = "first", 1
			assert.Equal(t, 2, read(q)["items"].([]map[string]any)[0]["token_id"])

			q = StatsQuery{Dataset: "consumption", Range: q.Range, Mode: "inactive", Entity: "token", IncludeTotal: true,
				Candidates: StatsFilters{TokenIDs: []int{1, 2, 3, 4, 5, 6, 99}}}
			for _, main := range []*gorm.DB{logs, separate} {
				DB = main
				if main == separate {
					common.SetDatabaseTypes(common.DatabaseTypeSQLite, dialect)
					initCol()
				}
				t.Cleanup(func() { assert.NoError(t, main.Migrator().DropTable(&Token{})) })
				require.NoError(t, main.AutoMigrate(&Token{}))
				tokens := []Token{
					{Id: 1, UserId: 7, Key: "active"},
					{Id: 2, UserId: 7, Key: "older"},
					{Id: 3, UserId: 7, Key: "adjusted", AccessedTime: hour + 100},
					{Id: 4, UserId: 8, Key: "other-owner"},
					{Id: 5, UserId: 7, Key: "future", CreatedTime: q.Range.End},
					{Id: 6, UserId: 7, Key: "deleted"},
				}
				require.NoError(t, main.Create(&tokens).Error)
				require.NoError(t, main.Delete(&tokens[5]).Error)
				out := read(q)
				assert.Equal(t, []map[string]any{{"token_id": 3}}, out["items"])
				assert.Equal(t, "1", out["total"])
				assert.Equal(t, "3", out["candidate_count"])
				assert.Equal(t, []int{4, 5, 6, 99}, out["excluded_candidate_ids"])
			}
		})
	}
}

func TestStatsAggregateQueryMatrix(t *testing.T) {
	for _, dialect := range []common.DatabaseType{common.DatabaseTypeSQLite, common.DatabaseTypeMySQL, common.DatabaseTypePostgreSQL} {
		t.Run(string(dialect), func(t *testing.T) {
			logs, separate := setupStatsQueryDB(t, dialect)
			const start int64 = 1740002400
			span := StatsRange{Start: start, End: start + 3600}
			history := []Log{
				{Type: LogTypeConsume, CreatedAt: start, UserId: 7, TokenId: 1, ModelName: "Mix", Group: "Paid", Quota: 10},
				{Type: LogTypeConsume, CreatedAt: start + 1, UserId: 7, TokenId: 1, ModelName: "Mix", Group: "Paid", Quota: 2},
				{Type: LogTypeConsume, CreatedAt: start + 2, UserId: 7, TokenId: 1, ModelName: "Mix", Group: "Paid", Quota: -1},
				{Type: LogTypeConsume, CreatedAt: start + 3, UserId: 7, TokenId: 1, ModelName: "mix", Group: "Paid", Quota: 100},
				{Type: LogTypeConsume, CreatedAt: start + 4, UserId: 7, TokenId: 1, ModelName: "Mix", Group: "paid", Quota: 200},
				{Type: LogTypeConsume, CreatedAt: start + 5, UserId: 8, TokenId: 2, ModelName: "Mix", Group: "Paid", Quota: 20},
				{Type: LogTypeConsume, CreatedAt: start + 6, UserId: 7, TokenId: 1, ModelName: "Mix", Group: "Paid", Quota: 77, IsStream: true},
				{Type: LogTypeConsume, CreatedAt: start + 7, UserId: 9, TokenId: 3, ModelName: "Mix", Group: "Paid", Quota: 88},
				{Type: LogTypeConsume, CreatedAt: span.End, UserId: 7, TokenId: 1, ModelName: "Mix", Group: "Paid", Quota: 300},
				{Type: LogTypeRefund, CreatedAt: start + 6, UserId: 7, TokenId: 1, ModelName: "Mix", Group: "Paid", Quota: 3},
			}
			require.NoError(t, logs.Create(&history).Error)
			require.NoError(t, logs.Model(&Log{}).Where("quota = ?", 10).Update("is_stream", nil).Error)
			require.NoError(t, logs.Model(&Log{}).Where("user_id = ?", 9).Update("created_at", nil).Error)
			require.NoError(t, InitStatsRollup())
			at := time.Unix(start, 0).UTC()
			for _, main := range []*gorm.DB{logs, separate} {
				t.Cleanup(func() { assert.NoError(t, main.Migrator().DropTable(&TokenCredit{})) })
				require.NoError(t, main.AutoMigrate(&TokenCredit{}))
				credits := []TokenCredit{
					{UserID: 7, TokenID: 1, CreditRevision: 1, OperationID: "grant", CreatedAt: at, QuotaDelta: 50, Administrative: true, DBApplied: true},
					{UserID: 7, TokenID: 1, CreditRevision: 2, OperationID: "reduce", CreatedAt: at, QuotaDelta: -20, Administrative: true, DBApplied: true},
					{UserID: 7, TokenID: 1, CreditRevision: 3, OperationID: "pending", CreatedAt: at, QuotaDelta: 88, Administrative: true},
					{UserID: 7, TokenID: 1, CreditRevision: 4, OperationID: "purchase", CreatedAt: at, QuotaDelta: 99, DBApplied: true},
					{UserID: 7, TokenID: 1, CreditRevision: 5, OperationID: "after", CreatedAt: at.Add(time.Hour), QuotaDelta: 11, Administrative: true, DBApplied: true},
					{UserID: 8, TokenID: 2, CreditRevision: 1, OperationID: "foreign", CreatedAt: at, QuotaDelta: 71, Administrative: true, DBApplied: true},
				}
				require.NoError(t, main.Create(&credits).Error)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			f := StatsFilters{Models: []string{"Mix"}, UsageGroups: []string{"Paid"}, TokenIDs: []int{1, 2}, IsStream: common.GetPointer(false)}
			usage := StatsQuery{ID: "usage", Dataset: "consumption", Filters: f, Metrics: []string{"quota", "consumption_count"}}
			adjustments := StatsQuery{ID: "adjustments", Dataset: "adjustment", Metrics: []string{"quota_delta", "adjustment_count"}}
			batch := StatsRequest{Scope: "self", Range: span, Queries: []StatsQuery{
				usage, {ID: "tokens", Dataset: "consumption", Filters: f, GroupBy: []string{"token_id"}, Metrics: []string{"quota"}},
				{ID: "active", Dataset: "consumption", Filters: f, Mode: "active_count", Entity: "user"},
				{ID: "refund", Dataset: "refund", Filters: f, Metrics: []string{"refund_quota", "refund_count"}}, adjustments,
			}}
			access := StatsAccess{Owner: 7, Actor: 7, Credit: true, MaxRange: 86400}
			events, err := StatsEvents(ctx, access, StatsEventRequest{Scope: "self", Dataset: "consumption", Range: span, Filters: f, IncludeTotal: true, Order: "asc"})
			require.NoError(t, err)
			details := events.(map[string]any)
			assert.Equal(t, "3", details["page"].(map[string]any)["total"])
			require.Len(t, details["items"], 3)
			assert.Equal(t, "10", details["items"].([]map[string]any)[0]["quota"])
			// Identical filters feed three views from one source, before and
			// after publication and with the credit ledger in either database.
			checkBatch := func() {
				t.Helper()
				out, err := QueryStats(ctx, access, batch)
				require.NoError(t, err)
				results := out["results"].(map[string]any)
				for id, row := range map[string]map[string]any{
					"usage": {"quota": "11", "consumption_count": "3"}, "tokens": {"token_id": 1, "quota": "11"},
					"active": {"active_user_count": "1"}, "refund": {"refund_quota": "3", "refund_count": "1"},
					"adjustments": {"quota_delta": "30", "adjustment_count": "2"},
				} {
					assert.Equal(t, []map[string]any{row}, results[id].(map[string]any)["rows"], id)
				}
			}
			checkBatch()
			require.NoError(t, RebuildStatsHour(ctx, start))
			checkBatch()
			DB = separate
			common.SetDatabaseTypes(common.DatabaseTypeSQLite, dialect)
			initCol()
			checkBatch()
			site := StatsAccess{Actor: 7, Admin: true, MaxRange: 86400}
			catalog, err := StatsCapabilities(ctx, site, "all")
			require.NoError(t, err)
			assert.Equal(t, common.GetPointer(start), catalog.(map[string]any)["earliest_persisted_at"])
			out, err := QueryStats(ctx, site, StatsRequest{Scope: "all", Range: span, Queries: []StatsQuery{usage}})
			require.NoError(t, err)
			assert.Equal(t, []map[string]any{{"quota": "31", "consumption_count": "4"}}, out["results"].(map[string]any)["usage"].(map[string]any)["rows"])

			token := StatsAccess{Actor: 7, Owner: 7, MaxRange: 86400}
			out, err = QueryStats(ctx, token, StatsRequest{Scope: "token", Range: span, Queries: []StatsQuery{usage}})
			require.NoError(t, err)
			assert.Equal(t, []map[string]any{{"quota": "11", "consumption_count": "3"}}, out["results"].(map[string]any)["usage"].(map[string]any)["rows"])
			for _, denied := range []StatsQuery{
				adjustments,
				{ID: "unbounded", Dataset: "consumption", Metrics: []string{"quota"}},
				{ID: "last", Dataset: "consumption", Mode: "last", Entity: "token", Filters: f, IncludeLastEvent: true},
				{ID: "inactive", Dataset: "consumption", Mode: "inactive", Entity: "token", Filters: f},
			} {
				_, err = QueryStats(ctx, token, StatsRequest{Scope: "token", Range: span, Queries: []StatsQuery{denied}})
				assert.ErrorIs(t, err, ErrStatsForbidden)
			}
			_, err = StatsEvents(ctx, token, StatsEventRequest{Scope: "token", Dataset: "consumption", Range: span, Filters: f})
			assert.ErrorIs(t, err, ErrStatsForbidden)
		})
	}
}
