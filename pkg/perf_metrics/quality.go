package perfmetrics

import (
	"context"
	"errors"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/jsplugin"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/gin-gonic/gin"
)

// A single relay owns this state, including across image-channel switches.
// Unlike a billing request ID the gateway correlation ID survives refunds.
const qualityTraceKey = "stats_quality_trace"

type qualityTrace struct {
	requestID    string
	started      time.Time
	dispatch     time.Time
	attempts     int
	switches     int
	channel      int // attribution of the current attempt or final outcome
	lastSent     int // survives local failures between two observed dispatches
	clientStream bool
	durable      bool
}

func BeginQuality(c *gin.Context) {
	if !model.StatsQualityEnabled() {
		return
	}
	start := common.GetContextKeyTime(c, constant.ContextKeyRequestStartTime)
	if start.IsZero() {
		start = time.Now()
	}
	t := &qualityTrace{requestID: c.GetString(common.RequestIdKey), started: start}
	// The Responses bridge submits a non-streaming task even when its
	// client observes the result via SSE. Leave the submission mode alone.
	if req, ok := common.GetContextKeyType[jsplugin.ProtocolRequestContext](c, jsplugin.ContextKeyProtocolRequest); ok && req.Protocol == string(types.RelayFormatOpenAIResponses) {
		t.clientStream = req.Stream
	}
	c.Set(qualityTraceKey, t)
}

func requestQuality(c *gin.Context) *qualityTrace {
	if !model.StatsQualityEnabled() || c == nil {
		return nil
	}
	v, _ := c.Get(qualityTraceKey)
	trace, _ := v.(*qualityTrace)
	return trace
}

// BeginQualityAttempt runs before selection. If selection itself fails, Gin
// can still carry the preceding channel and no dispatch or end hook will run.
// Keep lastSent for comparisons across observed upstream calls.
func BeginQualityAttempt(c *gin.Context) {
	if t := requestQuality(c); t != nil {
		t.channel = 0
	}
}

// MarkQualityDispatch is called after local validation, at the actual HTTP
// Do / WebSocket dial or send boundary. Multiple low-level calls during a
// single channel attempt count once. A channel selection alone counts zero.
func MarkQualityDispatch(c *gin.Context) {
	t := requestQuality(c)
	if t == nil || !t.dispatch.IsZero() {
		return
	}
	channel := common.GetContextKeyInt(c, constant.ContextKeyChannelId)
	if t.lastSent > 0 && channel > 0 && t.lastSent != channel {
		t.switches++
	}
	t.lastSent, t.channel = channel, channel
	t.attempts++
	t.dispatch = time.Now()
}

func qualityOutcome(ctx context.Context, info *relaycommon.RelayInfo, apiErr *types.NewAPIError) string {
	// A reply plugin can stop a completed response or cause an upstream
	// cancellation. The local rejection is the client's final outcome.
	if apiErr != nil && apiErr.GetErrorType() == types.ErrorTypeNewAPIError {
		switch apiErr.GetErrorCode() {
		case types.ErrorCodeRequestRejected, types.ErrorCodeResponseRejected:
			return "rejected"
		}
	}
	if info == nil {
		info = &relaycommon.RelayInfo{}
	}
	switch ClassifyRelayOutcome(ctx, info, apiErr) {
	case OutcomeFailure:
		return "failure"
	case OutcomeSuccess:
		return "success"
	}
	stream := info.StreamStatus.OutcomeSnapshot()
	if errors.Is(ctx.Err(), context.Canceled) || apiErr != nil && errors.Is(apiErr, context.Canceled) ||
		stream.Response == relaycommon.ResponseOutcomeCancelled || stream.EndReason == relaycommon.StreamEndReasonClientGone ||
		stream.EndReason == relaycommon.StreamEndReasonPingFail {
		return "cancelled"
	}
	return "rejected"
}

func (t *qualityTrace) record(c *gin.Context, info *relaycommon.RelayInfo, apiErr *types.NewAPIError, attempt bool, taskTokens int64) {
	now, start := time.Now(), t.started
	e := model.StatsQualityEvent{RequestID: t.requestID, Outcome: qualityOutcome(c.Request.Context(), info, apiErr)}
	if attempt {
		start = t.dispatch
		e.Attempt = t.attempts
	} else {
		e.Retries = max(t.attempts-1, 0)
		e.ChannelSwitches = t.switches
		if apiErr == nil && c.Writer != nil && c.Writer.Status() >= 400 {
			e.Outcome = "failure"
		}
	}
	e.UserID = common.GetContextKeyInt(c, constant.ContextKeyUserId)
	e.TokenID = common.GetContextKeyInt(c, constant.ContextKeyTokenId)
	e.ModelName = common.GetContextKeyString(c, constant.ContextKeyOriginalModel)
	e.UsageGroup = common.GetContextKeyString(c, constant.ContextKeyUsingGroup)
	if t.channel == common.GetContextKeyInt(c, constant.ContextKeyChannelId) {
		e.ChannelID = t.channel
	}
	e.LatencyMS = now.Sub(start).Milliseconds()
	if info != nil {
		// HTTP reply checks write their own error body or SSE event.
		// Only the request should inherit this client-facing result.
		if !attempt && (apiErr == nil || errors.Is(apiErr, context.Canceled)) {
			for _, entry := range info.RequestPluginRecord {
				if entry.Stage != jsplugin.ReplyHook || entry.Rejected == nil {
					continue
				}
				e.Outcome = "rejected"
				if entry.Rejected.Code == string(types.ErrorCodeRequestPluginFailed) {
					e.Outcome = "failure"
				}
				break
			}
		}
		if info.OriginModelName != "" {
			e.ModelName = info.OriginModelName
		}
		if info.UsingGroup != "" {
			e.UsageGroup = info.UsingGroup
		}
		e.IsStream = t.clientStream || info.IsStream
		if e.Outcome == "success" && taskTokens > 0 {
			e.OutputTokens = taskTokens
			e.GenerationMS = e.LatencyMS
		} else if e.Outcome == "success" && info.TaskRelayInfo == nil {
			e.OutputTokens = info.PerformanceOutputTokens
			first := info.FirstResponseTime
			if info.QualityRetryFirstResponse != nil {
				first = *info.QualityRetryFirstResponse
			}
			if !e.IsStream {
				e.GenerationMS = e.LatencyMS
			} else if !first.Before(start) {
				ttft := first.Sub(start).Milliseconds()
				e.TTFTMS = &ttft
				e.GenerationMS = now.Sub(first).Milliseconds()
			}
		}
	}
	model.RecordStatsQuality(e)
}

func EndQualityAttempt(c *gin.Context, info *relaycommon.RelayInfo, apiErr *types.NewAPIError) {
	if t := requestQuality(c); t != nil {
		t.endAttempt(c, info, apiErr, 0)
	}
}

// Task attempts have output only when the submission itself completed.
// Native routes relay SSE to the client before the task is persisted.
func EndQualityTaskAttempt(c *gin.Context, info *relaycommon.RelayInfo, apiErr *types.NewAPIError, platform constant.TaskPlatform, immediate *relaycommon.TaskInfo) {
	t := requestQuality(c)
	if t == nil {
		return
	}
	if c.Writer != nil && c.Writer.Written() && c.Writer.Header().Get("Content-Type") == "text/event-stream" {
		t.clientStream = true
	}
	var tokens int64
	if apiErr == nil && immediate != nil {
		switch immediate.Status {
		case model.TaskStatusFailure:
			apiErr = types.NewError(errors.New("task failed"), types.ErrorCodeBadResponse)
		case model.TaskStatusSuccess:
			tokens = qualityTaskOutputTokens(string(platform), immediate)
		}
	}
	t.endAttempt(c, info, apiErr, tokens)
}

func (t *qualityTrace) endAttempt(c *gin.Context, info *relaycommon.RelayInfo, apiErr *types.NewAPIError, taskTokens int64) {
	if t.dispatch.IsZero() {
		// A local rejection or adapter using an uninstrumented transport
		// must never inherit the preceding attempt's channel.
		t.channel = 0
	} else {
		// Some adapters assign FirstResponseTime directly on each attempt.
		if info != nil && info.QualityRetryFirstResponse != nil && !info.FirstResponseTime.Before(t.dispatch) {
			info.QualityRetryFirstResponse = nil
		}
		t.record(c, info, apiErr, true, taskTokens)
		t.dispatch = time.Time{}
	}
	if apiErr != nil && info != nil && info.IsStream && info.HasSendResponse() {
		// A stream's first event can itself be a retryable upstream error.
		// Even a transport without a dispatch hook can set that timestamp.
		// Preserve the original for logs and legacy performance metrics.
		info.QualityRetryFirstResponse = new(time.Time)
	}
}

// Defer at the outer logical request boundary. Async task submissions are
// never reported as successful generations. A panic remains a panic.
func EndQuality(c *gin.Context, info **relaycommon.RelayInfo, apiErr **types.NewAPIError) {
	recovered := recover()
	t := requestQuality(c)
	if t != nil && !t.durable {
		finalErr := *apiErr
		if recovered != nil {
			finalErr = types.NewError(errors.New("relay panic"), types.ErrorCodeBadResponse)
		}
		if !t.dispatch.IsZero() {
			EndQualityAttempt(c, *info, finalErr)
		}
		t.record(c, *info, finalErr, false, 0)
	}
	if recovered != nil {
		panic(recovered)
	}
}

// The existing private provenance JSON survives a restart. Tasks submitted
// before collection was enabled have no trace and cannot be reconstructed.
func PrepareQualityTask(c *gin.Context, task *model.Task, info *relaycommon.RelayInfo) {
	t := requestQuality(c)
	if t == nil || task.PrivateData.Execution == nil {
		return
	}
	task.PrivateData.Execution.Quality = &model.StatsQualityTask{
		StartedMS: t.started.UnixMilli(), Attempts: t.attempts, Switches: t.switches, IsStream: t.clientStream || info.IsStream,
	}
}

func QualityTaskCreated(c *gin.Context, task *model.Task, result *relaycommon.TaskInfo) {
	if t := requestQuality(c); t != nil {
		t.durable = true
		RecordQualityTask(task, result)
	}
}

func qualityTaskOutputTokens(plugin string, result *relaycommon.TaskInfo) int64 {
	if result == nil || result.CompletionTokens <= 0 {
		return 0
	}
	// Kling reports resource credits in both legacy token fields. The
	// adaptor also copies a positive upstreamUnits deduction into both.
	// Neither quantity establishes a generated token count.
	if units, _ := result.UsageFacts["upstreamUnits"].(float64); units >= 1 || plugin == "kling" {
		return 0
	}
	return int64(result.CompletionTokens)
}

func RecordQualityTask(task *model.Task, result *relaycommon.TaskInfo) {
	if !model.StatsQualityEnabled() || task == nil || task.Status != model.TaskStatusSuccess && task.Status != model.TaskStatusFailure {
		return
	}
	if task.PrivateData.Execution == nil || task.PrivateData.Execution.Quality == nil {
		model.MarkStatsQualityGap()
		return
	}
	trace := task.PrivateData.Execution.Quality
	e := model.StatsQualityEvent{
		RequestID: task.PrivateData.Execution.RequestID, Outcome: "failure",
		LatencyMS: time.Now().UnixMilli() - trace.StartedMS, Retries: max(trace.Attempts-1, 0), ChannelSwitches: trace.Switches,
	}
	e.UserID = task.UserId
	e.TokenID = task.PrivateData.TokenId
	e.ChannelID = task.ChannelId
	e.ModelName = task.Properties.OriginModelName
	if bc := task.PrivateData.BillingContext; bc != nil && bc.OriginModelName != "" {
		e.ModelName = bc.OriginModelName
	}
	e.UsageGroup = task.Group
	e.IsStream = trace.IsStream
	if task.Status == model.TaskStatusSuccess {
		e.Outcome = "success"
		plugin := string(task.Platform)
		if snapshot := task.PrivateData.Execution.TaskPlugin; snapshot != nil && snapshot.Key != "" {
			plugin = snapshot.Key
		}
		e.OutputTokens = qualityTaskOutputTokens(plugin, result)
		if e.OutputTokens > 0 {
			e.GenerationMS = e.LatencyMS
		}
	}
	model.RecordStatsQuality(e)
}
