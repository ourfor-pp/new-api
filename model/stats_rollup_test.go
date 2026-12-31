package model

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/schema"
)

func setupStatsRollupDB(t *testing.T, dialect common.DatabaseType) *gorm.DB {
	t.Helper()
	var driver gorm.Dialector
	switch dialect {
	case common.DatabaseTypeSQLite:
		driver = sqlite.Open(filepath.Join(t.TempDir(), "log.db"))
	case common.DatabaseTypeMySQL:
		if os.Getenv("TEST_MYSQL_DSN") == "" {
			t.Skip("TEST_MYSQL_DSN is not set")
		}
		driver = mysql.Open(os.Getenv("TEST_MYSQL_DSN"))
	case common.DatabaseTypePostgreSQL:
		if os.Getenv("TEST_POSTGRES_DSN") == "" {
			t.Skip("TEST_POSTGRES_DSN is not set")
		}
		driver = postgres.Open(os.Getenv("TEST_POSTGRES_DSN"))
	}
	t.Setenv("STATS_ROLLUP_ENABLED", "true")
	t.Setenv("STATS_ROLLUP_EPOCH", "1")
	db, err := gorm.Open(driver, &gorm.Config{NamingStrategy: schema.NamingStrategy{TablePrefix: fmt.Sprintf("sr_%x_", time.Now().UnixNano())}})
	require.NoError(t, err)
	conn, err := db.DB()
	require.NoError(t, err)
	conn.SetMaxOpenConns(1)
	oldMaster, oldLogType, oldDB := common.IsMasterNode, common.LogDatabaseType(), LOG_DB
	oldConfig := activeStatsRollup.Load()
	common.IsMasterNode, LOG_DB = true, db
	common.SetLogDatabaseType(dialect)
	initCol()
	t.Cleanup(func() {
		activeStatsRollup.Store(oldConfig)
		common.IsMasterNode, LOG_DB = oldMaster, oldDB
		common.SetLogDatabaseType(oldLogType)
		initCol()
		assert.NoError(t, db.Migrator().DropTable(&statsUsageHour{}, &statsBucketState{}, &statsRollupControl{}, &Log{}))
		assert.NoError(t, conn.Close())
	})
	require.NoError(t, db.AutoMigrate(&Log{}))
	return db
}

func TestStatsRollupDatabaseMatrix(t *testing.T) {
	for _, dialect := range []common.DatabaseType{common.DatabaseTypeSQLite, common.DatabaseTypeMySQL, common.DatabaseTypePostgreSQL} {
		t.Run(string(dialect), func(t *testing.T) {
			db := setupStatsRollupDB(t, dialect)
			ctx := t.Context()
			const hour int64 = 1740002400
			logs := []Log{
				{Type: LogTypeConsume, UserId: 7, Username: "user", TokenId: 1, TokenName: "A", Group: "g", ModelName: "m", CreatedAt: hour + 2, Quota: 17, PromptTokens: 9, Other: `{"cache_tokens":3,"cache_creation_tokens":2}`},
				{Type: LogTypeConsume, UserId: 7, Username: "user", TokenId: 1, TokenName: "A", Group: "g", ModelName: "m", CreatedAt: hour + 2, Quota: -2, CompletionTokens: 11},
				{Type: LogTypeConsume, UserId: 7, Username: "user", TokenId: 1, TokenName: "a", Group: "g", ModelName: "m", CreatedAt: hour + 3, Quota: 1},
				{Type: LogTypeRefund, UserId: 7, TokenId: 1, CreatedAt: hour + 4, Quota: 40},
				{Type: LogTypeError, UserId: 7, TokenId: 1, CreatedAt: hour + 5, Other: `{"status_code":502,"error_type":"gateway","error_code":"failed"}`},
				{Type: LogTypeManage, CreatedAt: hour + 6, Quota: 70},
				{Type: LogTypeConsume, UserId: 7, TokenId: 1, CreatedAt: hour + 3600, Quota: 100},
			}
			require.NoError(t, db.Create(&logs).Error)
			require.NoError(t, InitStatsRollup())
			require.True(t, StatsRollupEnabled())
			require.NoError(t, RebuildStatsHour(ctx, hour))
			require.NoError(t, db.Model(&statsUsageHour{}).Where("bucket_start = ?", hour).Update("quota_sum", 999).Error)
			require.NoError(t, RebuildStatsHour(ctx, hour))
			require.NoError(t, InitStatsRollup())
			ready, err := statsReadyHours(db, hour, hour+3600)
			require.NoError(t, err)
			require.Equal(t, []int64{hour}, ready)
			catalog, err := StatsCapabilities(ctx, StatsAccess{Actor: 7, Admin: true, MaxRange: 86400}, "all")
			require.NoError(t, err)
			assert.Equal(t, hour+2, *catalog.(map[string]any)["earliest_persisted_at"].(*int64))
			self, err := StatsCapabilities(ctx, StatsAccess{Actor: 7, Owner: 7, MaxRange: 86400}, "self")
			require.NoError(t, err)
			assert.Nil(t, self.(map[string]any)["earliest_persisted_at"])
			var facts []StatsFact
			require.NoError(t, db.Model(&statsUsageHour{}).Order("event_type, first_log_id").Find(&facts).Error)
			require.Len(t, facts, 4)
			expected := statsFactFromLog(&logs[0])
			require.NoError(t, expected.merge(statsFactFromLog(&logs[1])))
			assert.Equal(t, expected, facts[0])
			assert.Equal(t, statsFactFromLog(&logs[2]), facts[1])
			assert.Equal(t, statsFactFromLog(&logs[4]), facts[2])
			assert.Equal(t, statsFactFromLog(&logs[3]), facts[3])

			// A late event races a publication based on an older snapshot.
			var state statsBucketState
			require.NoError(t, db.Where("bucket_start = ?", hour).First(&state).Error)
			require.NoError(t, createLog(&Log{Type: LogTypeConsume, UserId: 9, CreatedAt: hour + 1, Quota: 123}))
			require.ErrorIs(t, publishStatsHour(db, state, nil, false), errStatsHourChanged)
			ready, err = statsReadyHours(db, hour, hour+3600)
			require.NoError(t, err)
			assert.Empty(t, ready)
			require.NoError(t, RebuildStatsHour(ctx, hour))
			var count int64
			require.NoError(t, db.Model(&statsUsageHour{}).Where("user_id = ?", 9).Count(&count).Error)
			assert.Equal(t, int64(1), count)

			// A rolled-back application knows only the raw log table.
			require.NoError(t, db.Create(&Log{Type: LogTypeConsume, CreatedAt: hour + 40, Quota: 99}).Error)
			require.NoError(t, InitStatsRollup())
			ready, err = statsReadyHours(db, hour, hour+3600)
			require.NoError(t, err)
			assert.Empty(t, ready)
			require.NoError(t, RebuildStatsHour(ctx, hour))

			deleted, err := DeleteOldLogBatch(ctx, time.Now().UnixMilli(), 1)
			require.ErrorIs(t, err, ErrStatsInvalid)
			assert.Zero(t, deleted)
			floor, err := StatsRetainedSince(db)
			require.NoError(t, err)
			assert.Zero(t, floor)
			deleted, err = DeleteOldLogBatch(ctx, hour+3, 1)
			require.NoError(t, err)
			assert.Equal(t, int64(1), deleted)
			floor, err = StatsRetainedSince(db)
			require.NoError(t, err)
			assert.Equal(t, hour+3, floor)
			require.NoError(t, db.Model(&statsUsageHour{}).Count(&count).Error)
			assert.Zero(t, count)
			require.NoError(t, RebuildStatsHour(ctx, hour))
			require.NoError(t, db.Model(&statsUsageHour{}).Where("user_id = ?", 9).Count(&count).Error)
			assert.Zero(t, count)
			require.NoError(t, db.Model(&statsUsageHour{}).Where("event_type = ?", LogTypeConsume).Select("SUM(quota_sum)").Scan(&count).Error)
			assert.Equal(t, int64(115), count)

			t.Setenv("STATS_ROLLUP_ENABLED", "false")
			require.NoError(t, InitStatsRollup())
			assert.False(t, StatsRollupEnabled())
			floor, err = StatsRetainedSince(db)
			require.NoError(t, err)
			assert.Equal(t, hour+3, floor)
			require.NoError(t, createLog(&Log{Type: LogTypeConsume, CreatedAt: hour + 50}))
			t.Setenv("STATS_ROLLUP_ENABLED", "true")
			require.NoError(t, InitStatsRollup())
			ready, err = statsReadyHours(db, hour, hour+3600)
			require.NoError(t, err)
			assert.Empty(t, ready)

			// Losing the control row loses the retention cutoff. Do not reuse
			// previous coverage either before or after a restart.
			require.NoError(t, RebuildStatsHour(ctx, hour))
			require.NoError(t, db.Delete(&statsRollupControl{}, 1).Error)
			_, err = StatsRetainedSince(db)
			require.ErrorIs(t, err, ErrStatsCoverage)
			ready, err = statsReadyHours(db, hour, hour+3600)
			require.NoError(t, err)
			assert.Empty(t, ready)
			require.NoError(t, InitStatsRollup())
			floor, err = StatsRetainedSince(db)
			require.NoError(t, err)
			assert.Greater(t, floor, hour)

			// Fail both optional writes. Keep exactly one raw event even
			// on engines that abort a failed transaction.
			require.NoError(t, db.Migrator().DropTable(&statsBucketState{}, &statsRollupControl{}))
			require.NoError(t, createLog(&Log{Type: LogTypeRefund, CreatedAt: hour + 99, Quota: 41}))
			require.NoError(t, db.Model(&Log{}).Where("type = ? AND quota = ?", LogTypeRefund, 41).Count(&count).Error)
			assert.Equal(t, int64(1), count)
			assert.False(t, StatsRollupEnabled())
		})
	}
}

func TestStatsRollupPublicationRecovery(t *testing.T) {
	for _, dialect := range []common.DatabaseType{common.DatabaseTypeSQLite, common.DatabaseTypeMySQL, common.DatabaseTypePostgreSQL} {
		t.Run(string(dialect), func(t *testing.T) {
			db := setupStatsRollupDB(t, dialect)
			ctx := t.Context()
			t.Setenv("STATS_ROLLUP_DAYS", "1")
			t.Setenv("STATS_ROLLUP_BATCH_HOURS", "4")
			t.Setenv("STATS_ROLLUP_EPOCH", "V1")
			hour := time.Now().Unix()/3600*3600 - 3600
			require.NoError(t, db.Create(&[]Log{
				{Type: LogTypeConsume, CreatedAt: hour - 1, UserId: 7, Quota: 23},
				{Type: LogTypeConsume, CreatedAt: hour + 1, UserId: 7, TokenId: 1, Quota: 70},
				{Type: LogTypeConsume, CreatedAt: hour + 2, UserId: 7, TokenId: 2, Quota: 7},
			}).Error)
			require.NoError(t, InitStatsRollup())
			_, err := RunStatsRollupBatch(ctx)
			require.NoError(t, err)

			// Mixed-case revisions are different even under MySQL's _ci collations.
			t.Setenv("STATS_ROLLUP_EPOCH", "v1")
			require.NoError(t, InitStatsRollup())
			ready, err := statsReadyHours(db, hour-7200, hour+3600)
			require.NoError(t, err)
			assert.Empty(t, ready)
			_, err = RunStatsRollupBatch(ctx)
			require.NoError(t, err)
			ready, err = statsReadyHours(db, hour-7200, hour+3600)
			require.NoError(t, err)
			require.Equal(t, []int64{hour - 7200, hour - 3600, hour}, ready)

			// Losing one of two rows makes this whole hour untrustworthy.
			partial := db.Where("bucket_start = ? AND token_id = ?", hour, 2).Delete(&statsUsageHour{})
			require.NoError(t, partial.Error)
			require.EqualValues(t, 1, partial.RowsAffected)
			ready, err = statsReadyHours(db, hour-7200, hour+3600)
			require.NoError(t, err)
			assert.Equal(t, []int64{hour - 7200, hour - 3600}, ready)
			count, projected, err := statsConsumptionCount(db, 7, 0, hour-3600, hour+3600)
			require.NoError(t, err)
			require.True(t, projected)
			assert.Equal(t, int64(3), count)
			_, err = RunStatsRollupBatch(ctx)
			require.NoError(t, err)
			ready, err = statsReadyHours(db, hour, hour+3600)
			require.NoError(t, err)
			assert.Equal(t, []int64{hour}, ready)

			// A stray row in an empty bucket and a legacy state with no
			// recorded projection size both require reconciliation.
			require.NoError(t, db.Create(&statsUsageHour{StatsFact: StatsFact{BucketStart: hour - 7200, EventType: LogTypeConsume, EventCount: 1}}).Error)
			require.NoError(t, db.Model(&statsBucketState{}).Where("bucket_start = ?", hour).Update("projected_rows", 0).Error)
			require.NoError(t, db.Where("bucket_start = ?", hour).Delete(&statsUsageHour{}).Error)
			ready, err = statsReadyHours(db, hour-7200, hour+3600)
			require.NoError(t, err)
			assert.Equal(t, []int64{hour - 3600}, ready)
			_, err = RunStatsRollupBatch(ctx)
			require.NoError(t, err)

			// AutoMigrate recreates a missing table. Only the previously
			// empty hour is usable before rebuilding the others.
			require.NoError(t, db.Migrator().DropTable(&statsUsageHour{}))
			require.NoError(t, InitStatsRollup())
			ready, err = statsReadyHours(db, hour-7200, hour+3600)
			require.NoError(t, err)
			assert.Equal(t, []int64{hour - 7200}, ready)
			count, projected, err = statsConsumptionCount(db, 7, 0, hour-7200, hour+3600)
			require.NoError(t, err)
			require.True(t, projected)
			assert.Equal(t, int64(3), count)
			_, err = RunStatsRollupBatch(ctx)
			require.NoError(t, err)
			var quota int64
			require.NoError(t, db.Model(&statsUsageHour{}).Select("SUM(quota_sum)").Scan(&quota).Error)
			assert.Equal(t, int64(100), quota)
			t.Setenv("STATS_ROLLUP_EPOCH", " ")
			require.Error(t, InitStatsRollup())
			assert.False(t, StatsRollupEnabled())
		})
	}
}

func TestStatsRollupCleanupOfNewestID(t *testing.T) {
	for _, dialect := range []common.DatabaseType{common.DatabaseTypeSQLite, common.DatabaseTypeMySQL, common.DatabaseTypePostgreSQL} {
		t.Run(string(dialect), func(t *testing.T) {
			db := setupStatsRollupDB(t, dialect)
			ctx := t.Context()
			const hour int64 = 1740002400
			require.NoError(t, InitStatsRollup())
			require.NoError(t, createLog(&Log{Type: LogTypeConsume, CreatedAt: hour + 600, Quota: 23}))
			require.NoError(t, createLog(&Log{Type: LogTypeConsume, CreatedAt: hour - 10, Quota: 17}))
			require.NoError(t, RebuildStatsHour(ctx, hour-3600))
			require.NoError(t, RebuildStatsHour(ctx, hour))
			require.NoError(t, InitStatsRollup())
			ready, err := statsReadyHours(db, hour-3600, hour+3600)
			require.NoError(t, err)
			require.Equal(t, []int64{hour - 3600, hour}, ready)

			// Delete the ID recorded at startup, then a newer ID seen only
			// by the hourly marker. Neither cleanup removed the quiet interval
			// between its cutoff and the first surviving event.
			for _, cutoff := range []int64{hour, hour + 60} {
				if cutoff > hour {
					require.NoError(t, createLog(&Log{Type: LogTypeRefund, CreatedAt: hour + 15, Quota: 4}))
				}
				n, err := DeleteOldLogBatch(ctx, cutoff, 100)
				require.NoError(t, err)
				require.EqualValues(t, 1, n)
				require.NoError(t, InitStatsRollup())
				floor, err := StatsRetainedSince(db)
				require.NoError(t, err)
				assert.Equal(t, cutoff, floor)
			}
		})
	}
}

func TestStatsRollupLegacyCleanupBeforeFirstPublication(t *testing.T) {
	previous := common.LogConsumeEnabled
	common.LogConsumeEnabled = true
	t.Cleanup(func() { common.LogConsumeEnabled = previous })
	for _, dialect := range []common.DatabaseType{common.DatabaseTypeSQLite, common.DatabaseTypeMySQL, common.DatabaseTypePostgreSQL} {
		t.Run(string(dialect), func(t *testing.T) {
			db := setupStatsRollupDB(t, dialect)
			const hour int64 = 1740002400
			require.NoError(t, InitStatsRollup())
			for _, at := range []int64{hour + 5, hour + 30} {
				require.NoError(t, createLog(&Log{Type: LogTypeConsume, CreatedAt: at, UserId: 7, Quota: 10}))
			}

			// The old gateway removes the first ID while the hour is dirty.
			// A new epoch rebuilds the projection but cannot restore that log.
			require.NoError(t, db.Where("created_at < ?", hour+20).Delete(&Log{}).Error)
			t.Setenv("STATS_ROLLUP_EPOCH", "2")
			require.NoError(t, InitStatsRollup())
			floor, err := StatsRetainedSince(db)
			require.NoError(t, err)
			assert.Equal(t, hour+30, floor)
			_, err = StatsEvents(t.Context(), StatsAccess{Actor: 7, Owner: 7, MaxRange: 3600}, StatsEventRequest{
				Dataset: "consumption", Range: StatsRange{Start: hour, End: hour + 20},
			})
			assert.ErrorIs(t, err, ErrStatsCoverage)

			// After a full cleanup, an ordinary log can precede the first
			// tracked write. A restart must keep the exact cleanup cutoff.
			n, err := DeleteOldLogBatch(t.Context(), hour+60, 100)
			require.NoError(t, err)
			require.EqualValues(t, 1, n)
			require.NoError(t, createLog(&Log{Type: LogTypeManage, CreatedAt: hour + 70}))
			require.NoError(t, createLog(&Log{Type: LogTypeRefund, CreatedAt: hour + 80}))
			require.NoError(t, InitStatsRollup())
			floor, err = StatsRetainedSince(db)
			require.NoError(t, err)
			assert.Equal(t, hour+60, floor)

			// The first tracked write after cleanup must also establish
			// a boundary without a restart or a published hour.
			n, err = DeleteOldLogBatch(t.Context(), hour+90, 100)
			require.NoError(t, err)
			require.EqualValues(t, 2, n)
			for _, at := range []int64{hour + 100, hour + 120} {
				require.NoError(t, createLog(&Log{Type: LogTypeConsume, CreatedAt: at, UserId: 7, Quota: 10}))
			}
			require.NoError(t, db.Where("created_at < ?", hour+110).Delete(&Log{}).Error)
			require.NoError(t, InitStatsRollup())
			floor, err = StatsRetainedSince(db)
			require.NoError(t, err)
			assert.Equal(t, hour+120, floor)
		})
	}
}

func TestStatsRollupLockedMarkersPreserveLogs(t *testing.T) {
	for _, dialect := range []common.DatabaseType{common.DatabaseTypeMySQL, common.DatabaseTypePostgreSQL} {
		t.Run(string(dialect), func(t *testing.T) {
			db := setupStatsRollupDB(t, dialect)
			if dialect == common.DatabaseTypeMySQL {
				// Exercise the gateway's prepared statements across cancelled connections.
				db = db.Session(&gorm.Session{PrepareStmt: true})
				LOG_DB = db
			}
			conn, err := db.DB()
			require.NoError(t, err)
			conn.SetMaxOpenConns(2)
			require.NoError(t, InitStatsRollup())
			hour := time.Now().Unix() / 3600 * 3600
			require.NoError(t, createLog(&Log{Type: LogTypeConsume, CreatedAt: hour, RequestId: "first"}))

			// Keep both locks until the writes have returned. Cancellation is
			// only a deadlock guard; a released lock must fail the assertion.
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			held := db.WithContext(ctx).Begin()
			require.NoError(t, held.Error)
			lock := held.Model(&statsBucketState{}).Where("bucket_start = ?", hour).Update("revision", common.GetUUID())
			require.NoError(t, lock.Error)
			require.EqualValues(t, 1, lock.RowsAffected)
			require.NoError(t, createLog(&Log{Type: LogTypeError, CreatedAt: hour, RequestId: "hour-locked"}))
			require.False(t, StatsRollupEnabled())
			var control statsRollupControl
			require.NoError(t, db.First(&control, 1).Error)
			require.True(t, control.Unsafe)

			lock = held.Model(&statsRollupControl{}).Where("id = ?", 1).Update("unsafe", false)
			require.NoError(t, lock.Error)
			require.EqualValues(t, 1, lock.RowsAffected)
			require.NoError(t, createLog(&Log{Type: LogTypeRefund, CreatedAt: hour, RequestId: "both-locked"}))
			require.NoError(t, held.Rollback().Error)
			var requests []string
			require.NoError(t, db.Model(&Log{}).Order("id").Pluck("request_id", &requests).Error)
			assert.Equal(t, []string{"first", "hour-locked", "both-locked"}, requests)

			// Reproduce a later success masking two untracked writes, one
			// into an already populated hour and one into a published empty hour.
			require.NoError(t, InitStatsRollup())
			earlier := hour - 7200
			require.NoError(t, createLog(&Log{Type: LogTypeConsume, CreatedAt: earlier, RequestId: "seed"}))
			require.NoError(t, RebuildStatsHour(t.Context(), earlier))
			require.NoError(t, RebuildStatsHour(t.Context(), earlier+3600))
			require.NoError(t, InitStatsRollup())
			ready, err := statsReadyHours(db, earlier, hour)
			require.NoError(t, err)
			require.Len(t, ready, 2)
			ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
			defer stop()
			blocked := db.WithContext(ctx).Begin()
			require.NoError(t, blocked.Error)
			lock = blocked.Model(&statsBucketState{}).Where("bucket_start IN ?", ready).Update("revision", common.GetUUID())
			require.NoError(t, lock.Error)
			require.EqualValues(t, 2, lock.RowsAffected)
			lock = blocked.Model(&statsRollupControl{}).Where("id = ?", 1).Update("unsafe", true)
			require.NoError(t, lock.Error)
			require.EqualValues(t, 1, lock.RowsAffected)
			require.NoError(t, createLog(&Log{Type: LogTypeConsume, CreatedAt: earlier + 10, RequestId: "untracked"}))
			require.NoError(t, createLog(&Log{Type: LogTypeConsume, CreatedAt: earlier + 3610, RequestId: "untracked-empty"}))
			later := Log{Type: LogTypeConsume, CreatedAt: hour + 5, RequestId: "tracked"}
			require.NoError(t, createLog(&later))
			require.NoError(t, blocked.Rollback().Error)
			var current statsBucketState
			require.NoError(t, db.Where("bucket_start = ?", hour).First(&current).Error)
			require.EqualValues(t, later.Id, current.LastSeenID)
			require.NoError(t, db.First(&control, 1).Error)
			require.False(t, control.Unsafe)
			require.NoError(t, InitStatsRollup())
			ready, err = statsReadyHours(db, earlier, hour)
			require.NoError(t, err)
			assert.Empty(t, ready)
			for _, at := range []int64{earlier, earlier + 3600} {
				require.NoError(t, RebuildStatsHour(t.Context(), at))
			}
			total, projected, err := statsConsumptionCount(db, 0, 0, earlier, hour)
			require.NoError(t, err)
			require.True(t, projected)
			assert.EqualValues(t, 3, total)
		})
	}
}

// Commit the real SQLite transaction, then lose its acknowledgement.
type statsLostAckDB struct{ *sql.DB }
type statsLostAckTx struct{ *sql.Tx }

func (db statsLostAckDB) BeginTx(ctx context.Context, opts *sql.TxOptions) (gorm.ConnPool, error) {
	tx, err := db.DB.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	return &statsLostAckTx{tx}, nil
}

func (tx statsLostAckTx) Commit() error {
	if err := tx.Tx.Commit(); err != nil {
		return err
	}
	return io.ErrUnexpectedEOF
}

func TestStatsRollupUncertainCommitNeverRetries(t *testing.T) {
	db := setupStatsRollupDB(t, common.DatabaseTypeSQLite)
	require.NoError(t, InitStatsRollup())
	conn, err := db.DB()
	require.NoError(t, err)
	db.Statement.ConnPool = statsLostAckDB{conn}
	defer func() { db.Statement.ConnPool = conn }()
	require.ErrorIs(t, createLog(&Log{Type: LogTypeConsume, RequestId: "normal"}), io.ErrUnexpectedEOF)
	require.True(t, StatsRollupEnabled())
	t.Setenv("STATS_ROLLUP_EPOCH", " ")
	require.Error(t, InitStatsRollup())
	require.ErrorIs(t, createLog(&Log{Type: LogTypeRefund, RequestId: "degraded"}), io.ErrUnexpectedEOF)
	var requests []string
	require.NoError(t, db.Model(&Log{}).Order("id").Pluck("request_id", &requests).Error)
	assert.Equal(t, []string{"normal", "degraded"}, requests)
}

func TestStatsRollupRecovery(t *testing.T) {
	db := setupStatsRollupDB(t, common.DatabaseTypeSQLite)
	t.Setenv("STATS_ROLLUP_DAYS", "1")
	t.Setenv("STATS_ROLLUP_BATCH_HOURS", "2")
	require.NoError(t, InitStatsRollup())
	hour := time.Now().Unix() / 3600 * 3600
	require.NoError(t, createLog(&Log{Type: LogTypeConsume, CreatedAt: hour - 1, Quota: 100}))
	require.ErrorIs(t, RebuildStatsHour(t.Context(), hour), ErrStatsInvalid)
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, RebuildStatsHour(cancelled, hour-3600), context.Canceled)
	done, err := RunStatsRollupBatch(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 2, done)
	require.NoError(t, InitStatsRollup())
	done, err = RunStatsRollupBatch(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 2, done)
	ready, err := statsReadyHours(db, hour-86400, hour)
	require.NoError(t, err)
	assert.Equal(t, []int64{hour - 14400, hour - 10800, hour - 7200, hour - 3600}, ready)
	t.Setenv("STATS_ROLLUP_EPOCH", "2")
	require.NoError(t, InitStatsRollup())
	ready, err = statsReadyHours(db, hour-86400, hour)
	require.NoError(t, err)
	assert.Empty(t, ready)

	// Losing the mutation marker must neither lose nor double-write the log.
	require.NoError(t, db.Migrator().DropTable(&statsBucketState{}))
	require.NoError(t, createLog(&Log{Type: LogTypeRefund, CreatedAt: hour - 50, Quota: 13}))
	assert.False(t, StatsRollupEnabled())
	_, err = StatsRetainedSince(db)
	require.ErrorIs(t, err, ErrStatsCoverage)
	common.IsMasterNode = false
	require.NoError(t, InitStatsRollup())
	_, err = StatsRetainedSince(db)
	require.ErrorIs(t, err, ErrStatsCoverage)
	common.IsMasterNode = true
	var count int64
	require.NoError(t, db.Model(&Log{}).Where("type = ?", LogTypeRefund).Count(&count).Error)
	assert.Equal(t, int64(1), count)
	require.NoError(t, InitStatsRollup())
	require.NoError(t, RebuildStatsHour(t.Context(), hour-3600))
	require.NoError(t, db.Model(&statsUsageHour{}).Where("event_type = ?", LogTypeRefund).Count(&count).Error)
	assert.Equal(t, int64(1), count)
}

func TestStatsRollupLegacyCleanupAndBackfillProgress(t *testing.T) {
	db := setupStatsRollupDB(t, common.DatabaseTypeSQLite)
	t.Setenv("STATS_ROLLUP_DAYS", "1")
	t.Setenv("STATS_ROLLUP_BATCH_HOURS", "1")
	require.NoError(t, InitStatsRollup())
	hour := time.Now().Unix()/3600*3600 - 3600
	// A rollback deletes the oldest event by timestamp. The smallest and
	// largest primary key survive because the deleted row arrived late.
	for _, at := range []int64{hour + 5, hour + 1, hour + 7} {
		require.NoError(t, createLog(&Log{Type: LogTypeConsume, CreatedAt: at, Quota: 1}))
	}
	require.NoError(t, RebuildStatsHour(t.Context(), hour))
	require.NoError(t, db.Where("created_at < ?", hour+3).Delete(&Log{}).Error)
	require.NoError(t, InitStatsRollup())
	floor, err := StatsRetainedSince(db)
	require.NoError(t, err)
	assert.Equal(t, hour+5, floor)
	ready, err := statsReadyHours(db, hour, hour+3600)
	require.NoError(t, err)
	assert.Empty(t, ready)

	// An overflowing hour cannot be reported as zero or monopolize the job.
	require.NoError(t, createLog(&Log{Type: LogTypeConsume, CreatedAt: hour + 6, Other: `{"cache_tokens":9223372036854775807}`}))
	require.NoError(t, createLog(&Log{Type: LogTypeConsume, CreatedAt: hour + 6, Other: `{"cache_tokens":1}`}))
	_, err = RunStatsRollupBatch(t.Context())
	require.ErrorIs(t, err, ErrStatsTooLarge)
	done, err := RunStatsRollupBatch(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, done)
	ready, err = statsReadyHours(db, hour-3600, hour+3600)
	require.NoError(t, err)
	assert.Equal(t, []int64{hour - 3600}, ready)
	catalog, err := StatsCapabilities(t.Context(), StatsAccess{Actor: 7, Admin: true, MaxRange: 86400}, "all")
	require.NoError(t, err)
	publication := catalog.(map[string]any)["publication"].(map[string]any)
	assert.Equal(t, 1, publication["ready_hours"])
	assert.Equal(t, publication["end"], publication["contiguous_from"])
}
