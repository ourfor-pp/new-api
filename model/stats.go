package model

import (
	"errors"
	"math"
	"time"

	"github.com/QuantumNous/new-api/common"
)

var (
	ErrStatsInvalid     = errors.New("invalid_query")
	ErrStatsForbidden   = errors.New("scope_forbidden")
	ErrStatsTooLarge    = errors.New("result_too_large")
	ErrStatsNotReady    = errors.New("stats_not_ready")
	ErrStatsUnsupported = errors.New("unsupported_combination")
	ErrStatsCursor      = errors.New("snapshot_expired")
	ErrStatsComplex     = errors.New("query_too_complex")
	ErrStatsCoverage    = errors.New("coverage_incomplete")
)

// StatsAccess is resolved by the authenticated route. Never bind it from JSON.
// A zero Owner is reserved for an explicitly authorized site-wide query.
type StatsAccess struct {
	Scope             string
	Owner, Actor      int
	Channel, Admin    bool
	Credit, Inventory bool
	MaxRange          int64
}

type StatsRange struct {
	Start int64 `json:"start"`
	End   int64 `json:"end"`
}

type StatsFilters struct {
	TokenIDs    []int    `json:"token_ids"`
	UserIDs     []int    `json:"user_ids"`
	ChannelIDs  []int    `json:"channel_ids"`
	Models      []string `json:"models"`
	UsageGroups []string `json:"usage_groups"`
	IsStream    *bool    `json:"is_stream"`
	StatusCodes []int    `json:"status_codes"`
	ErrorTypes  []string `json:"error_types"`
	ErrorCodes  []string `json:"error_codes"`
	RequestID   string   `json:"request_id"`
}

type StatsOrder struct {
	Field     string `json:"field"`
	Direction string `json:"direction"`
}

type StatsQuery struct {
	ID               string       `json:"id"`
	Dataset          string       `json:"dataset"`
	Granularity      string       `json:"granularity"`
	Range            StatsRange   `json:"range"`
	Filters          StatsFilters `json:"filters"`
	Metrics          []string     `json:"metrics"`
	GroupBy          []string     `json:"group_by"`
	OrderBy          []StatsOrder `json:"order_by"`
	IncludeTotal     bool         `json:"include_total"`
	Limit            int          `json:"limit"`
	Cursor           string       `json:"cursor"`
	Mode             string       `json:"mode"`
	Entity           string       `json:"entity"`
	IncludeLastEvent bool         `json:"include_last_event"`
	Candidates       StatsFilters `json:"candidates"`
}

type StatsCoverage struct {
	Collection        string       `json:"collection,omitempty"`
	Status            string       `json:"status"`
	Basis             string       `json:"basis"`
	RequestedStart    int64        `json:"requested_start"`
	RequestedEnd      int64        `json:"requested_end"`
	CoveredThrough    int64        `json:"covered_through"`
	MissingRanges     []StatsRange `json:"missing_ranges"`
	RawTailIncluded   bool         `json:"raw_tail_included"`
	DefinitionVersion int          `json:"definition_version"`
}

// StatsFact has identical semantics for raw edge rows and published full hours.
// Names are historical labels. Entity identity is always the numeric ID.
type StatsFact struct {
	BucketStart                                                                  int64 `gorm:"index;index:,composite:event_hour,priority:2;index:,composite:owner_event_hour,priority:3;index:,composite:token_event_hour,priority:3"`
	UserID                                                                       int   `gorm:"index:,composite:owner_event_hour,priority:1"`
	TokenID                                                                      int   `gorm:"index:,composite:token_event_hour,priority:1"`
	ChannelID                                                                    int
	EventType                                                                    int `gorm:"index:,composite:event_hour,priority:1;index:,composite:owner_event_hour,priority:2;index:,composite:token_event_hour,priority:2"`
	Username, TokenName, ModelName, UsageGroup                                   string
	IsStream                                                                     bool
	QuotaSum, EventCount, PromptTokensSum, CompletionTokensSum                   int64
	CacheReadTokensSum, CacheWriteTokensSum, CacheReadSamples, CacheWriteSamples int64
	FirstAt, FirstLogID, LastAt, LastLogID                                       int64
	ErrorType, ErrorCode                                                         string
	StatusCode                                                                   int
}

func statsFactFromLog(log *Log) StatsFact {
	f := StatsFact{
		BucketStart: log.CreatedAt - log.CreatedAt%3600, UserID: log.UserId, TokenID: log.TokenId, ChannelID: log.ChannelId, EventType: log.Type,
		Username: log.Username, TokenName: log.TokenName, ModelName: log.ModelName, UsageGroup: log.Group, IsStream: log.IsStream,
		QuotaSum: int64(log.Quota), EventCount: 1, PromptTokensSum: int64(log.PromptTokens), CompletionTokensSum: int64(log.CompletionTokens),
		FirstAt: log.CreatedAt, LastAt: log.CreatedAt, FirstLogID: int64(log.Id), LastLogID: int64(log.Id),
	}
	if log.Other == "" {
		return f
	}
	if log.Type == LogTypeError {
		var meta struct {
			ErrorType string `json:"error_type"`
			ErrorCode string `json:"error_code"`
			Status    int    `json:"status_code"`
		}
		if common.UnmarshalJsonStr(log.Other, &meta) == nil {
			f.ErrorType, f.ErrorCode = meta.ErrorType, meta.ErrorCode
			if meta.Status >= 100 && meta.Status <= 599 {
				f.StatusCode = meta.Status
			}
		}
		return f
	}
	if log.Type != LogTypeConsume {
		return f
	}
	var meta struct {
		Read  *int64 `json:"cache_tokens"`
		Write *int64 `json:"cache_write_tokens"`
		Total *int64 `json:"cache_creation_tokens"`
		Short *int64 `json:"cache_creation_tokens_5m"`
		Long  *int64 `json:"cache_creation_tokens_1h"`
	}
	if common.UnmarshalJsonStr(log.Other, &meta) != nil {
		return f
	}
	if meta.Read != nil && *meta.Read >= 0 {
		f.CacheReadTokensSum, f.CacheReadSamples = *meta.Read, 1
	}
	if meta.Write != nil {
		if *meta.Write >= 0 {
			f.CacheWriteTokensSum, f.CacheWriteSamples = *meta.Write, 1
		}
		return f
	}
	// Older logs may contain both a total and a breakdown. Match settlement.
	if meta.Total != nil || meta.Short != nil || meta.Long != nil {
		var amounts [3]int64
		for i, v := range []*int64{meta.Total, meta.Short, meta.Long} {
			if v != nil {
				if *v < 0 {
					return f
				}
				amounts[i] = *v
			}
		}
		if amounts[1] <= math.MaxInt64-amounts[2] {
			f.CacheWriteTokensSum = max(amounts[0], amounts[1]+amounts[2])
			f.CacheWriteSamples = 1
		}
	}
	return f
}

func (f *StatsFact) merge(other StatsFact) error {
	if f.EventCount == 0 || other.FirstAt < f.FirstAt || (other.FirstAt == f.FirstAt && other.FirstLogID < f.FirstLogID) {
		f.FirstAt, f.FirstLogID = other.FirstAt, other.FirstLogID
	}
	if f.EventCount == 0 || other.LastAt > f.LastAt || (other.LastAt == f.LastAt && other.LastLogID > f.LastLogID) {
		f.LastAt, f.LastLogID = other.LastAt, other.LastLogID
	}
	for _, add := range [...]struct {
		dst   *int64
		value int64
	}{
		{&f.QuotaSum, other.QuotaSum}, {&f.EventCount, other.EventCount},
		{&f.PromptTokensSum, other.PromptTokensSum}, {&f.CompletionTokensSum, other.CompletionTokensSum},
		{&f.CacheReadTokensSum, other.CacheReadTokensSum}, {&f.CacheWriteTokensSum, other.CacheWriteTokensSum},
		{&f.CacheReadSamples, other.CacheReadSamples}, {&f.CacheWriteSamples, other.CacheWriteSamples},
	} {
		if add.value > 0 && *add.dst > math.MaxInt64-add.value || add.value < 0 && *add.dst < math.MinInt64-add.value {
			return ErrStatsTooLarge
		}
		*add.dst += add.value
	}
	return nil
}

func statsBucket(ts int64, granularity string, loc *time.Location) int64 {
	t := time.Unix(ts, 0).In(loc)
	y, m, d := t.Date()
	switch granularity {
	case "hour":
		return ts - ts%3600
	case "day":
		return time.Date(y, m, d, 0, 0, 0, 0, loc).Unix()
	case "week":
		return time.Date(y, m, d-(int(t.Weekday())+6)%7, 0, 0, 0, 0, loc).Unix()
	case "month":
		return time.Date(y, m, 1, 0, 0, 0, 0, loc).Unix()
	}
	return 0
}
