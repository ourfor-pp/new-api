package model

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
)

const (
	qualityDetailDays = 14
	qualityHourDays   = 366
	qualityBatchSize  = 128
)

// Quality is operational telemetry. These rows deliberately contain no raw
// request/response bodies, credentials, URLs, upstream errors or billing data.
type StatsQualityDimensions struct {
	UserID     int
	TokenID    int
	ChannelID  int
	ModelName  string `gorm:"type:text"`
	UsageGroup string `gorm:"type:text"`
	IsStream   bool
}

// StatsQualityTask is optional private provenance for the terminal task hook.
type StatsQualityTask struct {
	StartedMS int64 `json:"started_ms"`
	Attempts  int   `json:"attempts"`
	Switches  int   `json:"switches"`
	IsStream  bool  `json:"is_stream"`
}

type StatsQualityEvent struct {
	ID                     string `gorm:"type:varchar(64);primaryKey"`
	StatsQualityDimensions `gorm:"embedded"`
	RequestID              string `gorm:"type:varchar(64)"`
	Attempt                int    // 0 = logical terminal result, 1..n = dispatched channel attempts
	ObservedAt             int64  `gorm:"index"`
	Outcome                string `gorm:"type:varchar(16)"`
	LatencyMS              int64
	TTFTMS                 *int64
	OutputTokens           int64
	GenerationMS           int64
	Retries                int
	ChannelSwitches        int
}

// The digest preserves case-sensitive dimensions even with case-insensitive
// database collations. A single row holds the mergeable distribution per hour.
type statsQualityHour struct {
	ID                     string `gorm:"type:varchar(64);primaryKey"`
	StatsQualityDimensions `gorm:"embedded"`
	Bucket                 int64 `gorm:"index"`
	IsAttempt              bool
	Counters               string `gorm:"type:text"`
	Revision               int64
}

// A window is extended in the same transaction as the data it covers. A
// restart, failed write or queue overflow breaks the interval. Boundaries
// exclude the uncertain second at either end. Scope is a single gateway.
// An empty window (Since == Until) persists a clock rewind's resume boundary.
type statsQualityWindow struct {
	ID    int64 `gorm:"primaryKey"`
	Since int64
	Until int64 `gorm:"index"`
}

type qualityRetentionTarget struct {
	table     any
	condition string
	days      int64
}

func qualityRetentionPolicy() [3]qualityRetentionTarget {
	return [3]qualityRetentionTarget{
		{&StatsQualityEvent{}, "observed_at < ?", qualityDetailDays},
		{&statsQualityHour{}, "bucket < ?", qualityHourDays},
		{&statsQualityWindow{}, "until < ?", qualityHourDays},
	}
}

func qualityRetentionFloor(now, days int64) int64 {
	return now/3600*3600 - days*86400
}

func qualityConfigured() bool {
	return !common.UsingLogDatabase(common.DatabaseTypeClickHouse) && common.GetEnvOrDefaultBool("STATS_QUALITY_ENABLED", false)
}

func MigrateStatsQuality(db *gorm.DB) error {
	if !qualityConfigured() {
		return nil
	}
	tables, err := db.Migrator().GetTables()
	if err != nil {
		return err
	}
	name := db.NamingStrategy.TableName
	if slices.Contains(tables, name("statsQualityWindow")) &&
		(!slices.Contains(tables, name("StatsQualityEvent")) || !slices.Contains(tables, name("statsQualityHour"))) {
		// A coverage window certifies both detail and hourly results. Revoke
		// it before recreating either missing store, even if migration stops
		// midway. Keep the surviving samples for diagnostics.
		if err := db.Where("until > since").Delete(&statsQualityWindow{}).Error; err != nil {
			return err
		}
	}
	return db.AutoMigrate(&StatsQualityEvent{}, &statsQualityHour{}, &statsQualityWindow{})
}

type qualityCollector struct {
	mu        sync.Mutex
	pending   []StatsQualityEvent
	dropped   bool
	closed    bool
	wake      chan struct{}
	stop      chan struct{}
	done      chan struct{}
	db        *gorm.DB
	window    statsQualityWindow
	lastFlush int64
	trimAt    int64 // uncommitted end of coverage after a clock rewind
	prunedAt  atomic.Int64
	retention [3]qualityRetentionTarget
}

var qualityWriter atomic.Pointer[qualityCollector]

func StatsQualityEnabled() bool {
	return qualityWriter.Load() != nil
}

// StartStatsQuality returns a drain function to call before closing LOG_DB.
// A gateway that never opted in has no quality tables or background work.
// On the master, existing data still expires after collection is switched off.
func StartStatsQuality() func() {
	collect := qualityConfigured()
	if LOG_DB == nil || common.UsingLogDatabase(common.DatabaseTypeClickHouse) || (!collect && !common.IsMasterNode) {
		return func() {}
	}
	retention := qualityRetentionPolicy()
	var existing bool
	for i, target := range retention {
		if LOG_DB.Migrator().HasTable(target.table) {
			existing = true
			continue
		}
		if collect {
			common.SysError(common.LogText("Statistics quality collection disabled because the database is not ready"))
			return func() {}
		}
		retention[i].table = nil
	}
	if !existing {
		return func() {}
	}
	s := &qualityCollector{
		stop: make(chan struct{}), done: make(chan struct{}),
		db: LOG_DB, retention: retention,
	}
	if collect {
		// Reconcile a previous process's clock before exposing its windows.
		var last, observed int64
		if err := s.db.Model(&statsQualityWindow{}).Select("COALESCE(MAX(until),0)").Scan(&last).Error; err != nil {
			common.SysError(common.LogText("Could not read statistics quality coverage: %v", err))
			return func() {}
		}
		// A crash can leave committed samples beyond the last heartbeat.
		// Their seconds cannot be certified again after the clock rewinds.
		if err := s.db.Model(&StatsQualityEvent{}).Select("COALESCE(MAX(observed_at),0)").Scan(&observed).Error; err != nil {
			common.SysError(common.LogText("Could not read statistics quality coverage: %v", err))
			return func() {}
		}
		s.lastFlush = time.Now().Unix()
		s.window.Since = max(s.lastFlush+1, last, observed+1)
		if max(last, observed) > s.lastFlush {
			s.trimAt = s.lastFlush
			s.prunedAt.Store(max(last, observed))
			if err := s.persist(nil, s.window); err != nil {
				common.SysError(common.LogText("Could not reconcile statistics quality coverage: %v", err))
				return func() {}
			}
		}
		s.window.Since = max(s.window.Since, time.Now().Unix()+1)
		s.wake = make(chan struct{}, 1)
		if !qualityWriter.CompareAndSwap(nil, s) {
			return func() {}
		}
	}
	go s.run()
	return sync.OnceFunc(func() {
		qualityWriter.CompareAndSwap(s, nil)
		s.mu.Lock()
		s.closed = true
		s.mu.Unlock()
		close(s.stop)
		<-s.done
	})
}

// MarkStatsQualityGap fences completeness when a lifecycle transition
// cannot be attributed to a single request with certainty.
func MarkStatsQualityGap() {
	if s := qualityWriter.Load(); s != nil {
		s.mu.Lock()
		s.dropped = true
		s.mu.Unlock()
	}
}

// RecordStatsQuality runs on the relay path. Never wait on database I/O or
// enqueue an unbounded number of requests. The timestamp and queue snapshot
// share a short lock so a committed watermark cannot overtake a pending event.
func RecordStatsQuality(e StatsQualityEvent) {
	s := qualityWriter.Load()
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	if len(s.pending) >= 2048 || e.RequestID == "" || len(e.RequestID) > 64 || len(e.ModelName) > 1024 || len(e.UsageGroup) > 256 {
		s.dropped = true
		return
	}
	e.ObservedAt = time.Now().Unix()
	s.pending = append(s.pending, e)
	if len(s.pending) >= qualityBatchSize {
		select {
		case s.wake <- struct{}{}:
		default:
		}
	}
}

func (s *qualityCollector) run() {
	defer close(s.done)
	var flush <-chan time.Time
	if s.wake != nil {
		tick := time.NewTicker(5 * time.Second)
		defer tick.Stop()
		flush = tick.C
	} else {
		s.prune(time.Now().Unix())
	}
	clean := time.NewTicker(time.Minute)
	defer clean.Stop()
	for {
		select {
		case <-s.stop:
			if flush != nil {
				s.flush()
			}
			return
		case <-s.wake:
			s.flush()
		case <-flush:
			s.flush()
		case <-clean.C:
			s.prune(time.Now().Unix())
		}
	}
}

func (s *qualityCollector) flush() {
	s.mu.Lock()
	events, dropped, now := s.pending, s.dropped, time.Now().Unix()
	s.pending, s.dropped = nil, false
	s.mu.Unlock()
	s.flushBatch(events, dropped, now)
}

func (s *qualityCollector) flushBatch(events []StatsQualityEvent, dropped bool, now int64) {
	// Observe the queue in arrival order. A rewind can occur within one
	// batch, even if the clock has caught up by the time we flush it.
	previous := max(s.lastFlush, s.window.Until)
	resume := s.window.Since
	for i := range len(events) + 1 {
		at := now
		if i < len(events) {
			at = events[i].ObservedAt
		}
		if at < previous {
			if s.trimAt == 0 || at < s.trimAt {
				s.trimAt = at
			}
			resume = max(resume, previous+1)
			dropped = true
		}
		previous = at
	}
	s.lastFlush = now
	if dropped {
		s.window = statsQualityWindow{Since: max(resume, now+1)}
	}
	// Bound the write lock of each transaction. Only the last batch may
	// advance the watermark, even if a process exits between batches.
	for {
		batch := events[:min(len(events), qualityBatchSize)]
		events = events[len(batch):]
		next := s.window
		if len(events) == 0 && now > next.Since {
			next.Until = now
		}
		if len(batch) == 0 && next.Until == s.window.Until && s.trimAt == 0 {
			return
		}
		if err := s.persist(batch, next); err != nil {
			s.window = statsQualityWindow{Since: max(s.window.Since, now+1)}
			common.SysError(common.LogText("Statistics quality batch failed, leaving a coverage gap: %s", err.Error()))
			return
		}
		if len(events) == 0 {
			return
		}
	}
}

func qualityEventID(requestID string, attempt int) string {
	digest := sha256.Sum256([]byte(requestID + "/" + strconv.Itoa(attempt)))
	return hex.EncodeToString(digest[:])
}

func (s *qualityCollector) persist(events []StatsQualityEvent, next statsQualityWindow) error {
	// Replaying an acknowledged batch cannot increment the same hourly
	// counters twice. A concurrent unique-key or revision conflict is retried
	// from a fresh transaction, including the check for existing events.
	for range 2 {
		window := next
		ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
		err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			// Revoke only the suffix whose timestamps could now be reused.
			// Keep the cutoff until commit, including across failed flushes.
			if s.trimAt != 0 {
				if err := tx.Model(&statsQualityWindow{}).Where("until > since AND until > ?", s.trimAt).Update("until", s.trimAt).Error; err != nil {
					return err
				}
				// Keep the ambiguous interval excluded across another restart,
				// including when the superseded detail has already expired.
				fence := statsQualityWindow{Since: window.Since, Until: window.Since}
				if err := tx.Where("until = ? AND since = ?", fence.Until, fence.Since).FirstOrCreate(&fence).Error; err != nil {
					return err
				}
			}
			if len(events) > 0 {
				if err := writeQualityEvents(tx, events); err != nil {
					return err
				}
			}
			if window.Until <= window.Since || window.Until == s.window.Until {
				return nil
			}
			if window.ID == 0 {
				return tx.Create(&window).Error
			}
			return tx.Model(&window).Update("until", window.Until).Error
		})
		cancel()
		if err == nil {
			s.window = window
			s.trimAt = 0
			return nil
		}
		if ctx.Err() == context.DeadlineExceeded {
			return err
		}
	}
	return errors.New("quality batch commit failed")
}

func writeQualityEvents(tx *gorm.DB, batch []StatsQualityEvent) error {
	ids := make([]string, 0, len(batch))
	for i := range batch {
		batch[i].ID = qualityEventID(batch[i].RequestID, batch[i].Attempt)
		ids = append(ids, batch[i].ID)
	}
	var existing []string
	if err := tx.Model(&StatsQualityEvent{}).Where("id IN ?", ids).Pluck("id", &existing).Error; err != nil {
		return err
	}
	seen := make(map[string]bool, len(ids))
	for _, id := range existing {
		seen[id] = true
	}
	events := make([]StatsQualityEvent, 0, len(batch))
	groups := make(map[string][]StatsQualityEvent)
	for _, e := range batch {
		if seen[e.ID] {
			continue
		}
		seen[e.ID] = true
		events = append(events, e)
		key, err := common.Marshal([]any{e.ObservedAt / 3600, e.Attempt > 0, e.StatsQualityDimensions})
		if err != nil {
			return err
		}
		hash := sha256.Sum256(key)
		id := hex.EncodeToString(hash[:])
		groups[id] = append(groups[id], e)
	}
	if len(events) == 0 {
		return nil
	}
	if err := tx.CreateInBatches(&events, 40).Error; err != nil {
		return err
	}
	ids = ids[:0]
	for id := range groups {
		ids = append(ids, id)
	}
	var old []statsQualityHour
	if err := tx.Where("id IN ?", ids).Find(&old).Error; err != nil {
		return err
	}
	for _, h := range old {
		var counts qualityCounters
		if err := common.UnmarshalJsonStr(h.Counters, &counts); err != nil {
			return err
		}
		for _, e := range groups[h.ID] {
			counts.add(e)
		}
		delete(groups, h.ID)
		payload, err := common.Marshal(counts)
		if err != nil {
			return err
		}
		res := tx.Model(&h).Where("revision = ?", h.Revision).Updates(map[string]any{"revision": h.Revision + 1, "counters": string(payload)})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected != 1 {
			return errors.New("concurrent quality aggregation")
		}
	}
	if len(groups) == 0 {
		return nil
	}
	hours := make([]statsQualityHour, 0, len(groups))
	for id, group := range groups {
		var counts qualityCounters
		for _, e := range group {
			counts.add(e)
		}
		payload, err := common.Marshal(counts)
		if err != nil {
			return err
		}
		e := group[0]
		hours = append(hours, statsQualityHour{ID: id, StatsQualityDimensions: e.StatsQualityDimensions, Bucket: e.ObservedAt / 3600 * 3600, IsAttempt: e.Attempt > 0, Counters: string(payload), Revision: 1})
	}
	return tx.CreateInBatches(&hours, 50).Error
}

// Limit each delete to a bounded set of primary keys on all three engines.
// Round the raw retention floor down so a retained edge hour is always intact.
func (s *qualityCollector) prune(now int64) {
	// A clock rewind cannot restore physically expired detail or hours.
	if now > s.prunedAt.Load() {
		s.prunedAt.Store(now)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	db := s.db.WithContext(ctx)
	targets := s.retention
	// Round-robin avoids starving either table after an extended outage.
	const batch = 400
	for range 8 {
		more := false
		for i, target := range targets {
			if ctx.Err() != nil {
				return
			}
			if target.table == nil {
				continue
			}
			var ids []string
			if err := db.Model(target.table).Where(target.condition, qualityRetentionFloor(now, target.days)).Limit(batch).Pluck("id", &ids).Error; err != nil {
				common.SysError(common.LogText("Statistics quality retention failed: %s", err.Error()))
				return
			}
			if len(ids) < batch {
				targets[i].table = nil
			} else {
				more = true
			}
			if len(ids) > 0 {
				if err := db.Where("id IN ?", ids).Delete(target.table).Error; err != nil {
					common.SysError(common.LogText("Statistics quality retention failed: %s", err.Error()))
					return
				}
			}
		}
		if !more {
			return
		}
	}
}

type StatsQualityOutcome struct {
	FinalOutcome     string `json:"final_outcome"`
	RecoveredByRetry *bool  `json:"recovered_by_retry,omitempty"`
}

// Batch lookup stays in the event query's LOG_DB snapshot. Even with a
// matching gateway ID do not cross account or token boundaries.
func StatsQualityOutcomes(tx *gorm.DB, logs []*Log) (map[int]StatsQualityOutcome, error) {
	out := make(map[int]StatsQualityOutcome)
	if !StatsQualityEnabled() {
		return out, nil
	}
	ids := make([]string, 0, len(logs))
	for _, l := range logs {
		if l != nil && l.RequestId != "" && l.UserId > 0 {
			ids = append(ids, qualityEventID(l.RequestId, 0))
		}
	}
	if len(ids) == 0 {
		return out, nil
	}
	var results []StatsQualityEvent
	if err := tx.Where("id IN ? AND observed_at >= ?", ids, qualityRetentionFloor(time.Now().Unix(), qualityDetailDays)).Find(&results).Error; err != nil {
		return nil, err
	}
	byRequest := make(map[string]StatsQualityEvent, len(results))
	for _, e := range results {
		byRequest[e.RequestID] = e
	}
	for _, l := range logs {
		if l == nil {
			continue
		}
		e, ok := byRequest[l.RequestId]
		if !ok || e.UserID != l.UserId || e.TokenID != l.TokenId {
			continue
		}
		value := StatsQualityOutcome{FinalOutcome: e.Outcome}
		if l.Type == LogTypeError && (e.Outcome != "success" || e.Retries > 0) {
			recovered := e.Outcome == "success" && e.Retries > 0
			value.RecoveredByRetry = &recovered
		}
		out[l.Id] = value
	}
	return out, nil
}
