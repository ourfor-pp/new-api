package model

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Each ready bucket contains one row per distinct set of historical labels and
// IDs. Only the CAS winner may replace a bucket, in the publication transaction.
type statsUsageHour struct {
	ID        int64 `gorm:"primaryKey"`
	StatsFact `gorm:"embedded"`
}

// An empty epoch marks a dirty hour, including when a previously empty hour
// receives a late event. A revision changes on *every* mutation and publication.
type statsBucketState struct {
	BucketStart   int64  `gorm:"primaryKey;autoIncrement:false"`
	Revision      string `gorm:"size:32;not null"`
	Epoch         string `gorm:"size:64;not null"`
	LastSeenID    int64
	SourceCount   int64
	ProjectedRows int64
	LegacyNulls   bool
	BuiltAt       int64
	RetryAfter    int64
}

// Singleton in LOG_DB. Keep capture running even when reads or the worker are
// paused. An untracked write must disable reads on all nodes until recovery.
type statsRollupControl struct {
	ID            int `gorm:"primaryKey;autoIncrement:false"`
	FirstID       int64
	HighID        int64
	RetainedSince int64
	Unsafe        bool
}

type statsRollupConfig struct {
	db               *gorm.DB
	epoch            string
	enabled          bool
	degraded         bool
	labelsCompatible bool
	needsFirstID     atomic.Bool
}

var activeStatsRollup atomic.Pointer[statsRollupConfig]

func statsCaptureEnabled() bool {
	config := activeStatsRollup.Load()
	return config != nil && config.db == LOG_DB && !common.UsingLogDatabase(common.DatabaseTypeClickHouse)
}

func StatsRollupEnabled() bool {
	config := activeStatsRollup.Load()
	return config != nil && config.db == LOG_DB && config.enabled && !common.UsingLogDatabase(common.DatabaseTypeClickHouse)
}

// InitStatsRollup runs after the shared or separate log DB is initialized.
// Before reusing a persisted result, check for legacy writes beyond the last
// captured ID and for deletion of the oldest raw row during a rollback.
// Out-of-band in-place edits/imports must change STATS_ROLLUP_EPOCH.
func InitStatsRollup() error {
	activeStatsRollup.Store(nil)
	if LOG_DB == nil || common.UsingLogDatabase(common.DatabaseTypeClickHouse) {
		return nil
	}
	// Failing to initialize statistics must not stop the gateway. Writers in
	// this state fence shared readers in the same transaction as the raw log.
	activeStatsRollup.Store(&statsRollupConfig{db: LOG_DB, degraded: true})
	config := &statsRollupConfig{
		db:      LOG_DB,
		epoch:   common.GetEnvOrDefaultString("STATS_ROLLUP_EPOCH", "1"),
		enabled: common.GetEnvOrDefaultBool("STATS_ROLLUP_ENABLED", true),
	}
	if len(config.epoch) == 0 || len(config.epoch) > 64 || strings.TrimSpace(config.epoch) != config.epoch {
		return errors.New("invalid STATS_ROLLUP_EPOCH")
	}
	if common.IsMasterNode {
		if err := LOG_DB.AutoMigrate(&statsRollupControl{}, &statsBucketState{}, &statsUsageHour{}); err != nil {
			return err
		}
		if err := LOG_DB.Transaction(config.checkStatsLogContinuity); err != nil {
			return err
		}
	} else {
		var control statsRollupControl
		if err := LOG_DB.First(&control, 1).Error; err != nil {
			return err
		}
		config.enabled = config.enabled && !control.Unsafe
	}
	if config.enabled {
		config.labelsCompatible = managerLabelsCompatible(LOG_DB)
	}
	activeStatsRollup.Store(config)
	return nil
}

func (config *statsRollupConfig) checkStatsLogContinuity(tx *gorm.DB) error {
	// A missing control row with surviving buckets means the previous
	// retention boundary is unknown. Never resurrect their old coverage.
	var existing int
	if err := tx.Model(&statsBucketState{}).Select("1").Limit(1).Scan(&existing).Error; err != nil {
		return err
	}
	initial := statsRollupControl{ID: 1}
	if existing != 0 {
		initial.Unsafe, initial.RetainedSince = true, common.GetTimestamp()
	}
	if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&initial).Error; err != nil {
		return err
	}
	var control statsRollupControl
	if err := tx.First(&control, 1).Error; err != nil {
		return err
	}
	var firstID, highID, seen int64
	if err := tx.Model(&Log{}).Select("COALESCE(MIN(id),0)").Scan(&firstID).Error; err != nil {
		return err
	}
	if err := tx.Model(&Log{}).Select("COALESCE(MAX(id),0)").Scan(&highID).Error; err != nil {
		return err
	}
	if err := tx.Model(&statsBucketState{}).Select("COALESCE(MAX(last_seen_id),0)").Scan(&seen).Error; err != nil {
		return err
	}

	deleted := control.FirstID != 0 && firstID != control.FirstID || highID < max(control.HighID, seen)
	// A legacy cleanup deletes by event time, potentially leaving the first
	// and last IDs intact (late events, or a database initially empty). The
	// first non-empty published bucket is enough to detect prefix removal.
	var publishedFirst int64
	firstHour := tx.Model(&statsBucketState{}).Select("bucket_start").
		Where("epoch <> ? AND source_count > ?", "", 0).Order("bucket_start").Limit(1)
	if err := tx.Model(&statsUsageHour{}).Select("COALESCE(MIN(first_at),0)").
		Where("bucket_start = (?)", firstHour).Scan(&publishedFirst).Error; err != nil {
		return err
	}
	var oldest int64
	if err := tx.Model(&Log{}).Select("COALESCE(MIN(created_at),?)", common.GetTimestamp()).Scan(&oldest).Error; err != nil {
		return err
	}
	deleted = deleted || (publishedFirst > 0 && oldest > publishedFirst)
	var untracked int
	if existing != 0 && !control.Unsafe && !deleted && highID > control.HighID {
		// Only scan IDs added since startup. A later tracked event in another
		// hour can mask a failed capture if we compare global maxima. Dirty or
		// absent hours are already excluded from reads, including on a new DB.
		const hour = "created_at - (created_at % 3600)"
		recent := tx.Model(&Log{}).Select(hour+" AS hour_start, MAX(id) AS newest_id").
			Where("id > ? AND id <= ? AND type IN ?", control.HighID, highID,
				[]int{LogTypeConsume, LogTypeRefund, LogTypeError}).Group(hour)
		if err := tx.Model(&statsBucketState{}).Select("1").
			Joins("JOIN (?) AS recent ON recent.hour_start = bucket_start", recent).
			Where("epoch <> ? AND recent.newest_id > COALESCE(last_seen_id, 0)", "").
			Limit(1).Scan(&untracked).Error; err != nil {
			return err
		}
	}
	if control.Unsafe || deleted || untracked != 0 {
		if err := tx.Model(&statsBucketState{}).Where("revision <> ?", "").
			Updates(map[string]any{"epoch": "", "revision": common.GetUUID(), "last_seen_id": 0, "retry_after": 0}).Error; err != nil {
			return err
		}
		if deleted {
			// A legacy cleanup has no recorded cutoff. Claim no coverage before
			// the oldest remaining event (or before now for an empty log).
			control.RetainedSince = max(control.RetainedSince, oldest)
		}
	}
	control.HighID, control.FirstID, control.Unsafe = highID, firstID, false
	config.needsFirstID.Store(firstID == 0)
	return tx.Save(&control).Error
}

// StatsRetainedSince reports a conservative lower bound after log retention.
// A zero means no deletion has been observed by this deployment.
func StatsRetainedSince(tx *gorm.DB) (int64, error) {
	config := activeStatsRollup.Load()
	if config == nil || config.db != LOG_DB || common.UsingLogDatabase(common.DatabaseTypeClickHouse) {
		return 0, nil
	}
	if config.degraded {
		return 0, ErrStatsCoverage
	}
	var control statsRollupControl
	if err := tx.First(&control, 1).Error; err != nil {
		return 0, errors.Join(ErrStatsCoverage, err)
	}
	if control.Unsafe {
		return 0, ErrStatsCoverage
	}
	return control.RetainedSince, nil
}

// Readers and backfill must agree on publication. AutoMigrate may have
// recreated an empty projection while the state table survived. Count the
// indexed bucket keys in the same snapshot to catch partial loss, too.
func publishedStatsBucket(tx *gorm.DB, epoch string) clause.Expr {
	epochColumn := "epoch"
	if common.UsingLogDatabase(common.DatabaseTypeMySQL) {
		// Epochs identify distinct rebuilds even on case-insensitive databases.
		epochColumn = "CAST(epoch AS BINARY)"
	}
	hour := clause.Column{Table: tx.NamingStrategy.TableName("statsBucketState"), Name: "bucket_start"}
	facts := tx.Model(&statsUsageHour{}).Select("COUNT(*)").Where("bucket_start = ?", hour)
	return gorm.Expr(epochColumn+" = ? AND (source_count > 0) = (projected_rows > 0) AND projected_rows = (?)", epoch, facts)
}

func statsReadyHours(tx *gorm.DB, start, end int64) ([]int64, error) {
	config := activeStatsRollup.Load()
	if config == nil || !config.enabled || config.db != LOG_DB || end <= start {
		return nil, nil
	}
	var hours []int64
	err := tx.Model(&statsBucketState{}).Where(publishedStatsBucket(tx, config.epoch)).
		Where("EXISTS (?)", tx.Model(&statsRollupControl{}).Select("1").Where("id = ? AND unsafe = ?", 1, false)).
		Where("bucket_start >= ? AND bucket_start < ?", start, end).
		Order("bucket_start").Pluck("bucket_start", &hours).Error
	return hours, err
}

func markStatsHour(tx *gorm.DB, hour, logID int64) error {
	// Cleanup passes zero because the previous maximum may have been deleted.
	// A subsequent publication records the maximum actually scanned.
	return tx.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "bucket_start"}},
		DoUpdates: clause.AssignmentColumns([]string{"revision", "epoch", "retry_after", "last_seen_id"}),
	}).Create(&statsBucketState{BucketStart: hour, Revision: common.GetUUID(), LastSeenID: logID}).Error
}

func createStatsLog(log *Log) error {
	config := activeStatsRollup.Load()
	degraded := config != nil && config.degraded
	originalID := log.Id
	var failures error
	// Normally invalidate the hour first. After a failure, prefer fencing
	// all readers until recovery. A cancelled statement may close the entire
	// connection, so each fallback needs a fresh transaction, not a savepoint.
	for _, fence := range [...]bool{degraded, !degraded} {
		var markerErr error
		var captureFirst bool
		err := LOG_DB.Transaction(func(tx *gorm.DB) error {
			if err := tx.Create(log).Error; err != nil {
				return err
			}
			// Limit only the optional write. Never cancel the accounting log
			// or its commit just because the statistics table is locked.
			ctx, cancel := context.WithTimeout(tx.Statement.Context, 250*time.Millisecond)
			defer cancel()
			if fence {
				markerErr = tx.WithContext(ctx).Clauses(clause.OnConflict{
					Columns: []clause.Column{{Name: "id"}}, DoUpdates: clause.AssignmentColumns([]string{"unsafe"}),
				}).Create(&statsRollupControl{ID: 1, Unsafe: true, RetainedSince: common.GetTimestamp()}).Error
			} else {
				markerErr = markStatsHour(tx.WithContext(ctx), log.CreatedAt-log.CreatedAt%3600, int64(log.Id))
				// A cleanup can empty the log while this insert waits for the writer.
				captureFirst = config != nil && config.needsFirstID.Load()
				if markerErr == nil && captureFirst {
					// An empty DB has no startup ID or published hour to detect
					// legacy cleanup. Include earlier non-statistical logs and
					// let concurrent first inserts commit in either order.
					first := tx.Model(&Log{}).Select("MIN(id)")
					markerErr = tx.WithContext(ctx).Model(&statsRollupControl{}).
						Where("id = ? AND (first_id = 0 OR first_id > ?)", 1, log.Id).
						Update("first_id", first).Error
				}
			}
			return markerErr
		})
		if markerErr == nil {
			if err == nil && captureFirst && !fence {
				config.needsFirstID.Store(false)
			}
			// No retry on insert errors or an uncertain commit. Only an
			// explicit marker failure above prevents COMMIT from being sent.
			return err
		}
		if !degraded && !fence {
			common.SysError(common.LogText("stats capture failed, disabling rollups: %v", markerErr))
			activeStatsRollup.Store(&statsRollupConfig{db: LOG_DB, degraded: true})
		}
		failures = errors.Join(failures, markerErr)
		log.Id = originalID
	}
	common.SysError(common.LogText("failed to invalidate shared stats: %v", failures))
	return LOG_DB.Create(log).Error
}

// Select bounded primary keys explicitly. DELETE LIMIT is not portable, and
// invalidation must cover exactly the hours from which records were removed.
func deleteStatsLogs(ctx context.Context, cutoff int64, limit int) (int64, error) {
	if !ValidLogCleanupCutoff(cutoff) {
		return 0, ErrStatsInvalid
	}
	var deleted int64
	err := LOG_DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var logs []Log
		if err := tx.Select("id", "created_at").Where("created_at < ?", cutoff).
			Order("created_at, id").Limit(min(limit, 500)).Find(&logs).Error; err != nil || len(logs) == 0 {
			return err
		}
		ids := make([]int, 0, len(logs))
		var previous int64
		for i, log := range logs {
			ids = append(ids, log.Id)
			hour := log.CreatedAt - log.CreatedAt%3600
			if i != 0 && hour == previous {
				continue
			}
			previous = hour
			if err := markStatsHour(tx, hour, 0); err != nil {
				return err
			}
			if err := tx.Where("bucket_start = ?", hour).Delete(&statsUsageHour{}).Error; err != nil {
				return err
			}
		}
		result := tx.Where("id IN ? AND created_at < ?", ids, cutoff).Delete(&Log{})
		if result.Error != nil {
			return result.Error
		}
		deleted = result.RowsAffected
		// A late event below the cutoff can be the newest ID. Lower the
		// startup checkpoint if necessary, never advance past unchecked logs.
		var highID int64
		if err := tx.Model(&Log{}).Select("COALESCE(MAX(id),0)").Scan(&highID).Error; err != nil {
			return err
		}
		if highID == 0 {
			if config := activeStatsRollup.Load(); config != nil {
				config.needsFirstID.Store(true)
			}
		}
		return tx.Model(&statsRollupControl{}).Where("id = ?", 1).Updates(map[string]any{
			"first_id":       tx.Model(&Log{}).Select("COALESCE(MIN(id),0)"),
			"high_id":        gorm.Expr("CASE WHEN high_id > ? THEN ? ELSE high_id END", highID, highID),
			"retained_since": gorm.Expr("CASE WHEN retained_since < ? THEN ? ELSE retained_since END", cutoff, cutoff),
		}).Error
	})
	if err != nil {
		return 0, err
	}
	return deleted, nil
}

type statsDimensions struct {
	user, token, channel, event, status int
	username, tokenName, model, group   string
	errorType, errorCode                string
	stream                              bool
}

var errStatsHourChanged = errors.New("stats bucket changed during rebuild")

// RebuildStatsHour is also the bounded repair/backfill primitive. Read without
// a write lock and reject publication if any writer changed the hour after
// the revision read. A cancelled job never exposes intermediate results.
func RebuildStatsHour(ctx context.Context, hour int64) error {
	config := activeStatsRollup.Load()
	if config == nil || !config.enabled || config.db != LOG_DB {
		return ErrStatsNotReady
	}
	if hour < 0 || hour%3600 != 0 || hour > common.GetTimestamp()-3600 {
		return ErrStatsInvalid
	}
	db := LOG_DB.WithContext(ctx)
	var state statsBucketState
	result := db.Where("bucket_start = ?", hour).Limit(1).Find(&state)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		state = statsBucketState{BucketStart: hour, Revision: common.GetUUID()}
		if err := db.Clauses(clause.OnConflict{DoNothing: true}).Create(&state).Error; err != nil {
			return err
		}
		// A concurrent insert keeps its own revision and will fail our CAS.
	}
	rows, err := db.Model(&Log{}).
		Select("id, created_at, user_id, token_id, channel_id, type, username, token_name, model_name, "+logGroupCol+", is_stream, quota, prompt_tokens, completion_tokens, other, "+
			"(model_name IS NULL OR token_id IS NULL OR channel_id IS NULL OR token_name IS NULL) AS legacy_nulls").
		Where("created_at >= ? AND created_at < ? AND type IN ?", hour, hour+3600, []int{LogTypeConsume, LogTypeRefund, LogTypeError}).
		Rows()
	if err != nil {
		return err
	}
	defer rows.Close()
	positions := make(map[statsDimensions]int)
	var facts []statsUsageHour
	count := int64(0)
	state.LastSeenID, state.LegacyNulls = 0, false
	for rows.Next() {
		var entry struct {
			Log         `gorm:"embedded"`
			LegacyNulls bool
		}
		if err := db.ScanRows(rows, &entry); err != nil {
			return err
		}
		state.LastSeenID = max(state.LastSeenID, int64(entry.Id))
		if entry.Type == LogTypeConsume && entry.LegacyNulls {
			state.LegacyNulls = true
		}
		f := statsFactFromLog(&entry.Log)
		key := statsDimensions{f.UserID, f.TokenID, f.ChannelID, f.EventType, f.StatusCode,
			f.Username, f.TokenName, f.ModelName, f.UsageGroup, f.ErrorType, f.ErrorCode, f.IsStream}
		count++
		if pos, ok := positions[key]; ok {
			if err := facts[pos].merge(f); err != nil {
				return err
			}
			continue
		}
		// Bound memory and the duration of the SQLite publication transaction.
		// Oversize hours remain on the guarded raw query path.
		if len(facts) >= 4096 {
			return ErrStatsTooLarge
		}
		positions[key] = len(facts)
		facts = append(facts, statsUsageHour{StatsFact: f})
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	// Reconciliation compares complete rows (including samples, labels and
	// first/last IDs). Avoid rewriting a healthy bucket during routine audits.
	var unchanged bool
	if state.Epoch == config.epoch && count == state.SourceCount {
		var stored []StatsFact
		if err := db.Model(&statsUsageHour{}).Where("bucket_start = ?", hour).Limit(len(facts) + 1).Find(&stored).Error; err != nil {
			return err
		}
		if len(facts) == len(stored) {
			missing := make(map[StatsFact]bool, len(facts))
			for _, f := range facts {
				missing[f.StatsFact] = true
			}
			for _, f := range stored {
				delete(missing, f)
			}
			unchanged = len(missing) == 0
		}
	}
	state.SourceCount = count
	return publishStatsHour(db, state, facts, unchanged)
}

func publishStatsHour(db *gorm.DB, state statsBucketState, facts []statsUsageHour, unchanged bool) error {
	config := activeStatsRollup.Load()
	if config == nil || !config.enabled {
		return ErrStatsNotReady
	}
	return db.Transaction(func(tx *gorm.DB) error {
		result := tx.Model(&statsBucketState{}).Where("bucket_start = ? AND revision = ?", state.BucketStart, state.Revision).
			Updates(map[string]any{"epoch": config.epoch, "revision": common.GetUUID(), "retry_after": 0,
				"last_seen_id": state.LastSeenID, "projected_rows": len(facts), "legacy_nulls": state.LegacyNulls,
				"source_count": state.SourceCount, "built_at": common.GetTimestamp()})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return errStatsHourChanged
		}
		if unchanged {
			return nil
		}
		if err := tx.Where("bucket_start = ?", state.BucketStart).Delete(&statsUsageHour{}).Error; err != nil {
			return err
		}
		if len(facts) == 0 {
			return nil
		}
		return tx.CreateInBatches(&facts, 24).Error
	})
}

// RunStatsRollupBatch prioritizes closed dirty hours and then recent history.
// The published states themselves are the durable progress cursor. Revisit
// one older bucket per pass to repair drift even after initial catch-up.
func RunStatsRollupBatch(ctx context.Context) (int, error) {
	config := activeStatsRollup.Load()
	if config == nil || !config.enabled || config.db != LOG_DB {
		return 0, ErrStatsNotReady
	}
	days := min(max(common.GetEnvOrDefault("STATS_ROLLUP_DAYS", 366), 1), 3660)
	limit := min(max(common.GetEnvOrDefault("STATS_ROLLUP_BATCH_HOURS", 24), 1), 96)
	now := time.Now().Unix()
	end := now - now%3600
	start := end - int64(days)*86400
	db := LOG_DB.WithContext(ctx)
	if _, err := StatsRetainedSince(db); err != nil {
		return 0, err
	}
	var skip []int64
	if err := db.Model(&statsBucketState{}).Where("bucket_start >= ? AND bucket_start < ?", start, end).
		Where("(? OR retry_after > ?)", publishedStatsBucket(db, config.epoch), now).Order("bucket_start").Pluck("bucket_start", &skip).Error; err != nil {
		return 0, err
	}
	var work []int64
	i := len(skip) - 1
	for hour := end - 3600; hour >= start && len(work) < limit; hour -= 3600 {
		if i >= 0 && skip[i] == hour {
			i--
			continue
		}
		work = append(work, hour)
	}
	if len(work) < limit {
		var oldest statsBucketState
		result := db.Where("bucket_start >= ? AND bucket_start < ? AND built_at < ?", start, end, now-86400).
			Where(publishedStatsBucket(db, config.epoch)).Where("retry_after <= ?", now).
			Order("built_at, bucket_start").Limit(1).Find(&oldest)
		if result.Error != nil {
			return 0, result.Error
		}
		if result.RowsAffected > 0 {
			work = append(work, oldest.BucketStart)
		}
	}
	repaired := 0
	var firstErr error
	for _, hour := range work {
		if err := ctx.Err(); err != nil {
			return repaired, err
		}
		hourCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		err := RebuildStatsHour(hourCtx, hour)
		cancel()
		if err != nil {
			if errors.Is(err, errStatsHourChanged) {
				continue
			}
			if ctx.Err() != nil {
				return repaired, ctx.Err()
			}
			// An oversized or slow hour cannot starve the rest of the backlog,
			// including when the configured batch size is one.
			if delayErr := db.Model(&statsBucketState{}).Where("bucket_start = ?", hour).Update("retry_after", now+900).Error; delayErr != nil {
				return repaired, errors.Join(err, delayErr)
			}
			if firstErr == nil {
				firstErr = fmt.Errorf("stats hour %d: %w", hour, err)
			}
			continue
		}
		repaired++
	}
	return repaired, firstErr
}
