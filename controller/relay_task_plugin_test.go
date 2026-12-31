package controller

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	pluginruntime "github.com/QuantumNous/new-api/pkg/jsplugin"
	perfmetrics "github.com/QuantumNous/new-api/pkg/perf_metrics"
	"github.com/QuantumNous/new-api/relay"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	kitdto "github.com/QuantumNous/new-api/relaykit/dto"
	kittypes "github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/types"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/schema"
)

type taskSubmissionTestBilling struct {
	events     *[]string
	settleErr  error
	reserveErr error
	onSettle   func()
	refunds    int
}

func (b *taskSubmissionTestBilling) Settle(int) error {
	*b.events = append(*b.events, "settle")
	if b.onSettle != nil {
		b.onSettle()
	}
	return b.settleErr
}

func (b *taskSubmissionTestBilling) Refund(*gin.Context) {
	*b.events = append(*b.events, "refund")
	b.refunds++
}

func (b *taskSubmissionTestBilling) NeedsRefund() bool        { return b.refunds == 0 }
func (b *taskSubmissionTestBilling) GetPreConsumedQuota() int { return 0 }
func (b *taskSubmissionTestBilling) Reserve(int) error {
	*b.events = append(*b.events, "reserve")
	return b.reserveErr
}

func (b *taskSubmissionTestBilling) ReserveBeforeSubmit(quota int) error { return b.Reserve(quota) }

func TestPresentTaskSubmissionUsesNativePresenterAfterPersistence(t *testing.T) {
	plugin, err := pluginruntime.CompilePlugin(`
export const meta = {apiVersion:1,key:"presenter-test",name:"Presenter",version:"1.0.0",author:{name:"Test"},models:["model"],fetchMode:"per_task",routes:[{method:"POST",path:"/vendor/jobs",type:"submit",decode:"decode",render:"created"}]};
export const native = {decode:function(ctx){return {kind:"submit",model:"model",requestBody:ctx.body.value};},created:function(ctx,task){return {data:{task_id:task.task_id},upstream:task.data};}};
export function buildSubmitRequest(){return {}} export function parseSubmitResponse(){return {taskId:"upstream"}} export function buildQueryRequest(){return {}} export function parseTaskResult(){return {status:"SUCCESS"}}
`, pluginruntime.Options{})
	require.NoError(t, err)
	priceData := types.PriceData{}
	priceData.AddOtherRatio("seconds", 5)
	task := &model.Task{TaskID: "task_public", SubmitTime: 123}
	task.SetData(map[string]any{"task_id": "upstream_private"})
	outcome := &taskSubmissionOutcome{
		Result:    &relay.TaskSubmitResult{},
		Task:      task,
		RelayInfo: &relaycommon.RelayInfo{PriceData: priceData},
	}
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/vendor/jobs", strings.NewReader(`{"model":"model"}`))
	c.Set(pluginruntime.ContextKeyPinnedRoute, pluginruntime.PinnedRoute{Plugin: plugin, Route: plugin.Meta.Routes[0]})
	c.Set(pluginruntime.ContextKeyRouteRequest, pluginruntime.RouteRequestContext{Path: "/vendor/jobs", Method: http.MethodPost, Body: map[string]any{"kind": "json", "value": map[string]any{"model": "model"}}})

	presentTaskSubmission(c, outcome)

	assert.JSONEq(t, `{
		"data":{"task_id":"task_public"},
		"upstream":{"task_id":"upstream_private"}
	}`, recorder.Body.String())
	assert.JSONEq(t, `{"seconds":5}`, recorder.Header().Get("X-New-Api-Other-Ratios"))
}

// The submit presenter may answer with the vendor's status; a native route that
// already relayed the vendor's event stream gets nothing more.
func TestPresentTaskSubmissionHonorsReplyWrapperAndRelayedStreams(t *testing.T) {
	plugin, err := pluginruntime.CompilePlugin(`
export const meta = {apiVersion:1,key:"accepted-test",name:"Accepted",version:"1.0.0",author:{name:"Test"},models:["model"],fetchMode:"per_task",routes:[{method:"POST",path:"/vendor/jobs",type:"submit",decode:"decode",render:"created"}]};
export const native = {decode:function(ctx){return {kind:"submit",model:"model",requestBody:ctx.body.value};},created:function(ctx,task){return {__status:202,__body:{id:task.task_id}};}};
export function buildSubmitRequest(){return {}} export function parseSubmitResponse(){return {taskId:"upstream"}} export function buildQueryRequest(){return {}} export function parseTaskResult(){return {status:"SUCCESS"}}
`, pluginruntime.Options{})
	require.NoError(t, err)
	present := func(recorder *httptest.ResponseRecorder, written bool) {
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodPost, "/vendor/jobs", strings.NewReader(`{"model":"model"}`))
		c.Set(pluginruntime.ContextKeyPinnedRoute, pluginruntime.PinnedRoute{Plugin: plugin, Route: plugin.Meta.Routes[0]})
		c.Set(pluginruntime.ContextKeyRouteRequest, pluginruntime.RouteRequestContext{Path: "/vendor/jobs", Method: http.MethodPost, Body: map[string]any{"kind": "json", "value": map[string]any{"model": "model"}}})
		if written {
			_, _ = c.Writer.WriteString("data: {}\n\n")
		}
		presentTaskSubmission(c, &taskSubmissionOutcome{Result: &relay.TaskSubmitResult{}, Task: &model.Task{TaskID: "task_public"}, RelayInfo: &relaycommon.RelayInfo{}})
	}

	accepted := httptest.NewRecorder()
	present(accepted, false)
	assert.Equal(t, http.StatusAccepted, accepted.Code)
	assert.JSONEq(t, `{"id":"task_public"}`, accepted.Body.String())

	streamed := httptest.NewRecorder()
	present(streamed, true)
	assert.Equal(t, "data: {}\n\n", streamed.Body.String())
}

func TestPresentTaskSubmissionFallbackUsesPersistedPublicID(t *testing.T) {
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	outcome := &taskSubmissionOutcome{
		Result:    &relay.TaskSubmitResult{},
		Task:      &model.Task{TaskID: "task_persisted", SubmitTime: 456},
		RelayInfo: &relaycommon.RelayInfo{OriginModelName: "video-model"},
	}

	presentTaskSubmission(c, outcome)

	assert.JSONEq(t, `{
		"id":"task_persisted",
		"task_id":"task_persisted",
		"status":"queued",
		"model":"video-model",
		"created_at":456
	}`, recorder.Body.String())
}

func TestPresentTaskSubmissionUsesHostOpenAIVideoCreateReceipt(t *testing.T) {
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Set(pluginruntime.ContextKeyPinnedEndpoint, pluginruntime.PinnedEndpoint{
		Protocol:  "openai_video",
		Operation: pluginruntime.HostProtocolOperation{Name: "create"},
	})
	task := &model.Task{
		TaskID:     "task_public",
		Status:     model.TaskStatusSubmitted,
		Progress:   "0%",
		CreatedAt:  456,
		Properties: model.Properties{OriginModelName: "video-model"},
	}
	outcome := &taskSubmissionOutcome{Result: &relay.TaskSubmitResult{}, Task: task, RelayInfo: &relaycommon.RelayInfo{}}

	presentTaskSubmission(c, outcome)

	assert.JSONEq(t, `{"id":"task_public","object":"video","model":"video-model","status":"queued","progress":0,"created_at":456}`, recorder.Body.String())
	assert.NotContains(t, recorder.Body.String(), "task_id")
}

func TestExecuteTaskSubmissionRefundsWhenInsertFails(t *testing.T) {
	events := make([]string, 0, 3)
	database := setupTaskSubmissionDatabase(t, false, &events)
	_ = database
	billing := &taskSubmissionTestBilling{events: &events}
	c := taskSubmissionTestContext()
	info := taskSubmissionRelayInfo(billing)

	outcome, taskErr := executeTaskSubmissionWith(c, info, func(*gin.Context, *relaycommon.RelayInfo) (*relay.TaskSubmitResult, *dto.TaskError) {
		return &relay.TaskSubmitResult{
			UpstreamTaskID: "upstream_private",
			Platform:       constant.TaskPlatform("plugin"),
		}, nil
	})

	assert.Nil(t, outcome)
	require.NotNil(t, taskErr)
	assert.Equal(t, "task_insert_failed", taskErr.Code)
	assert.Equal(t, []string{"reserve", "insert", "refund"}, events)
	assert.Equal(t, 1, billing.refunds)
	assert.False(t, c.Writer.Written())
}

func TestExecuteTaskSubmissionSettlementFailureStaysDurableAndWritesNothing(t *testing.T) {
	events := make([]string, 0, 3)
	database := setupTaskSubmissionDatabase(t, true, &events)
	billing := &taskSubmissionTestBilling{events: &events, settleErr: errors.New("settlement failed")}
	c := taskSubmissionTestContext()
	info := taskSubmissionRelayInfo(billing)

	outcome, taskErr := executeTaskSubmissionWith(c, info, func(*gin.Context, *relaycommon.RelayInfo) (*relay.TaskSubmitResult, *dto.TaskError) {
		return &relay.TaskSubmitResult{
			UpstreamTaskID: "upstream_private",
			Platform:       constant.TaskPlatform("plugin"),
		}, nil
	})

	assert.Nil(t, outcome)
	require.NotNil(t, taskErr)
	assert.Equal(t, "task_billing_settlement_failed", taskErr.Code)
	assert.Equal(t, []string{"reserve", "insert", "settle"}, events)
	assert.Zero(t, billing.refunds)
	var count int64
	require.NoError(t, database.Model(&model.Task{}).Where("task_id = ?", "task_public").Count(&count).Error)
	assert.Equal(t, int64(1), count)
	assert.False(t, c.Writer.Written())
}

func TestExecuteTaskSubmissionPersistsPinnedPluginProvenance(t *testing.T) {
	events := make([]string, 0, 3)
	database := setupTaskSubmissionDatabase(t, true, &events)
	previousLogConsumeEnabled := common.LogConsumeEnabled
	common.LogConsumeEnabled = false
	t.Cleanup(func() { common.LogConsumeEnabled = previousLogConsumeEnabled })

	c := taskSubmissionTestContext()
	c.Set(common.RequestIdKey, "request-public")
	c.Set(pluginruntime.ContextKeyPinnedPlugin, pluginruntime.PinnedPlugin{
		Generation: &pluginruntime.RoutingGeneration{Number: 42},
		Plugin: &pluginruntime.LoadedPlugin{Meta: pluginruntime.Meta{
			Key:        "document-parser",
			Name:       "Document Parser",
			Version:    "1.2.3",
			APIVersion: 1,
			Author: pluginruntime.AuthorMeta{
				Name: "Community Author",
				URL:  "https://plugins.example/author",
			},
		}},
	})
	billing := &taskSubmissionTestBilling{events: &events}
	info := taskSubmissionRelayInfo(billing)

	outcome, taskErr := executeTaskSubmissionWith(c, info, func(*gin.Context, *relaycommon.RelayInfo) (*relay.TaskSubmitResult, *dto.TaskError) {
		return &relay.TaskSubmitResult{
			UpstreamTaskID: "upstream-private",
			Platform:       constant.TaskPlatform("document-parser"),
		}, nil
	})

	require.Nil(t, taskErr)
	require.NotNil(t, outcome)
	require.NotNil(t, outcome.Task.PrivateData.Execution)
	require.NotNil(t, outcome.Task.PrivateData.Execution.TaskPlugin)
	assert.Equal(t, "request-public", outcome.Task.PrivateData.Execution.RequestID)
	assert.Equal(t, "/plugin/submit", outcome.Task.PrivateData.Execution.RequestPath)
	assert.Equal(t, "1.2.3", outcome.Task.PrivateData.Execution.TaskPlugin.Version)
	assert.Equal(t, uint64(42), outcome.Task.PrivateData.Execution.TaskPlugin.Generation)
	require.NotNil(t, outcome.Task.PrivateData.Execution.TaskPlugin.Author)
	assert.Equal(t, "Community Author", outcome.Task.PrivateData.Execution.TaskPlugin.Author.Name)
	assert.Equal(t, "https://plugins.example/author", outcome.Task.PrivateData.Execution.TaskPlugin.Author.URL)

	var stored model.Task
	require.NoError(t, database.Where("task_id = ?", "task_public").First(&stored).Error)
	require.NotNil(t, stored.PrivateData.Execution)
	require.NotNil(t, stored.PrivateData.Execution.TaskPlugin)
	assert.Equal(t, "document-parser", stored.PrivateData.Execution.TaskPlugin.Key)
	require.NotNil(t, stored.PrivateData.Execution.TaskPlugin.Author)
	assert.Equal(t, "Community Author", stored.PrivateData.Execution.TaskPlugin.Author.Name)
	assert.Equal(t, "upstream-private", stored.PrivateData.UpstreamTaskID)
}

// A submit route declaring retainResult: false persists the task row for
// billing but never writes the upstream snapshot for an immediate terminal
// result, while the in-memory task still carries it for the presenter. An
// asynchronous result on the same route is retained because polling and
// retrieval depend on it.
func TestExecuteTaskSubmissionHonorsRouteRetainResult(t *testing.T) {
	retainFalse := false
	for _, tc := range []struct {
		name          string
		immediate     *relaycommon.TaskInfo
		wantDiscarded bool
	}{
		{"immediate success is discarded", &relaycommon.TaskInfo{Status: model.TaskStatusSuccess, Progress: "100%"}, true},
		{"immediate failure is discarded", &relaycommon.TaskInfo{Status: model.TaskStatusFailure, Reason: "rejected"}, true},
		{"asynchronous result is retained", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			events := make([]string, 0, 3)
			database, _ := openTaskDialectDatabase(t, &model.Task{}, &model.User{}, &model.Channel{})
			previousDB := model.DB
			model.DB = database
			t.Cleanup(func() { model.DB = previousDB })
			previousLogConsumeEnabled := common.LogConsumeEnabled
			common.LogConsumeEnabled = false
			t.Cleanup(func() { common.LogConsumeEnabled = previousLogConsumeEnabled })

			c := taskSubmissionTestContext()
			c.Set(pluginruntime.ContextKeyPinnedRoute, pluginruntime.PinnedRoute{
				Plugin: &pluginruntime.LoadedPlugin{Meta: pluginruntime.Meta{Key: "sync-images"}},
				Route:  pluginruntime.Route{Method: http.MethodPost, Path: "/sync/images", Type: pluginruntime.RouteTypeSubmit, RetainResult: &retainFalse},
			})
			info := taskSubmissionRelayInfo(&taskSubmissionTestBilling{events: &events})
			info.StartTime = time.Now().Add(-30 * time.Second)
			upstream := []byte(`{"data":[{"url":"https://cdn.example/a.png"}]}`)

			outcome, taskErr := executeTaskSubmissionWith(c, info, func(*gin.Context, *relaycommon.RelayInfo) (*relay.TaskSubmitResult, *dto.TaskError) {
				return &relay.TaskSubmitResult{
					UpstreamTaskID: "task_public",
					Platform:       constant.TaskPlatform("sync-images"),
					TaskData:       upstream,
					Immediate:      tc.immediate,
				}, nil
			})
			require.Nil(t, taskErr)
			require.NotNil(t, outcome)
			assert.JSONEq(t, string(upstream), string(outcome.Task.Data), "presenter keeps the in-memory snapshot")
			assert.Equal(t, tc.wantDiscarded, outcome.Task.PrivateData.ResultDiscarded)
			assert.Equal(t, !tc.wantDiscarded, outcome.Task.ResultRetrievable())

			var stored model.Task
			require.NoError(t, database.Where("task_id = ?", "task_public").First(&stored).Error)
			assert.Equal(t, tc.wantDiscarded, stored.PrivateData.ResultDiscarded)
			var nullCount int64
			require.NoError(t, database.Model(&model.Task{}).Where("task_id = ? AND data IS NULL", "task_public").Count(&nullCount).Error)
			if tc.wantDiscarded {
				assert.Equal(t, int64(1), nullCount, "snapshot column must stay NULL")
				artifacts, err := projectTaskArtifacts(&stored)
				require.NoError(t, err)
				assert.Empty(t, artifacts)
			} else {
				assert.Greater(t, stored.SubmitTime, info.StartTime.Unix())
				assert.Zero(t, stored.StartTime)
				assert.Zero(t, stored.FinishTime)
				assert.Equal(t, int64(0), nullCount)
				assert.JSONEq(t, string(upstream), string(stored.Data))
			}
			listed := model.TaskGetAllUserTask(1, 0, 10, model.SyncTaskQueryParams{})
			require.Len(t, listed, 1)
			assert.Empty(t, listed[0].Data, "task lists never select the snapshot column")
		})
	}
}

func TestExecuteTaskSubmissionRefundsCancellationBeforeDurableBarrier(t *testing.T) {
	events := make([]string, 0, 2)
	setupTaskSubmissionDatabase(t, true, &events)
	billing := &taskSubmissionTestBilling{events: &events}
	c := taskSubmissionTestContext()
	requestContext, cancel := context.WithCancel(c.Request.Context())
	c.Request = c.Request.WithContext(requestContext)
	info := taskSubmissionRelayInfo(billing)

	outcome, taskErr := executeTaskSubmissionWith(c, info, func(*gin.Context, *relaycommon.RelayInfo) (*relay.TaskSubmitResult, *dto.TaskError) {
		cancel()
		return &relay.TaskSubmitResult{
			UpstreamTaskID: "upstream_private",
			Platform:       constant.TaskPlatform("plugin"),
		}, nil
	})

	assert.Nil(t, outcome)
	require.NotNil(t, taskErr)
	assert.Equal(t, "request_cancelled", taskErr.Code)
	assert.Equal(t, []string{"refund"}, events)
	assert.Equal(t, 1, billing.refunds)
	assert.False(t, c.Writer.Written())
}

func TestExecuteTaskSubmissionDisconnectBeforeUpstreamAcceptanceSkipsSubmitAndRefunds(t *testing.T) {
	events := make([]string, 0, 1)
	setupTaskSubmissionDatabase(t, true, &events)
	billing := &taskSubmissionTestBilling{events: &events}
	c := taskSubmissionTestContext()
	requestContext, cancel := context.WithCancel(c.Request.Context())
	cancel()
	c.Request = c.Request.WithContext(requestContext)
	info := taskSubmissionRelayInfo(billing)
	submitted := false

	outcome, taskErr := executeTaskSubmissionWith(c, info, func(*gin.Context, *relaycommon.RelayInfo) (*relay.TaskSubmitResult, *dto.TaskError) {
		submitted = true
		return nil, nil
	})

	assert.Nil(t, outcome)
	require.NotNil(t, taskErr)
	assert.Equal(t, "request_cancelled", taskErr.Code)
	assert.False(t, submitted)
	assert.Equal(t, []string{"refund"}, events)
	assert.Equal(t, 1, billing.refunds)
	assert.False(t, c.Writer.Written())
}

func TestExecuteTaskSubmissionCallerCancellationDuringSubmitRefundsBeforeDurableBarrier(t *testing.T) {
	events := make([]string, 0, 1)
	setupTaskSubmissionDatabase(t, true, &events)
	billing := &taskSubmissionTestBilling{events: &events}
	c := taskSubmissionTestContext()
	requestContext, cancel := context.WithCancel(c.Request.Context())
	c.Request = c.Request.WithContext(requestContext)
	info := taskSubmissionRelayInfo(billing)
	submitStarted := make(chan struct{})
	done := make(chan struct{})
	var outcome *taskSubmissionOutcome
	var taskErr *dto.TaskError

	go func() {
		defer close(done)
		outcome, taskErr = executeTaskSubmissionWith(c, info, func(c *gin.Context, _ *relaycommon.RelayInfo) (*relay.TaskSubmitResult, *dto.TaskError) {
			close(submitStarted)
			<-c.Request.Context().Done()
			return nil, service.TaskErrorWrapperLocal(c.Request.Context().Err(), "do_request_failed", http.StatusInternalServerError)
		})
	}()
	select {
	case <-submitStarted:
	case <-time.After(2 * time.Second):
		require.FailNow(t, "submission did not start")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		require.FailNow(t, "submission did not stop after disconnect")
	}

	assert.Nil(t, outcome)
	require.NotNil(t, taskErr)
	assert.Equal(t, "request_cancelled", taskErr.Code)
	assert.Equal(t, []string{"refund"}, events)
	assert.Equal(t, 1, billing.refunds)
	assert.False(t, c.Writer.Written())
}

func TestExecuteTaskSubmissionDisconnectAfterDurableInsertDoesNotRefund(t *testing.T) {
	events := make([]string, 0, 3)
	database := setupTaskSubmissionDatabase(t, true, &events)
	previousLogConsumeEnabled := common.LogConsumeEnabled
	common.LogConsumeEnabled = false
	t.Cleanup(func() { common.LogConsumeEnabled = previousLogConsumeEnabled })
	c := taskSubmissionTestContext()
	requestContext, cancel := context.WithCancel(c.Request.Context())
	c.Request = c.Request.WithContext(requestContext)
	billing := &taskSubmissionTestBilling{
		events:   &events,
		onSettle: cancel,
	}
	info := taskSubmissionRelayInfo(billing)

	outcome, taskErr := executeTaskSubmissionWith(c, info, func(*gin.Context, *relaycommon.RelayInfo) (*relay.TaskSubmitResult, *dto.TaskError) {
		return &relay.TaskSubmitResult{
			UpstreamTaskID: "upstream_private",
			Platform:       constant.TaskPlatform("plugin"),
		}, nil
	})

	require.Nil(t, taskErr)
	require.NotNil(t, outcome)
	assert.Equal(t, "task_public", outcome.Task.TaskID)
	assert.Equal(t, []string{"reserve", "insert", "settle"}, events)
	assert.Zero(t, billing.refunds)
	var count int64
	require.NoError(t, database.Model(&model.Task{}).Where("task_id = ?", "task_public").Count(&count).Error)
	assert.Equal(t, int64(1), count)
	assert.False(t, c.Writer.Written())
}

// setupTaskSubmissionDatabase opens the dialect selected by
// TEST_TASK_DB_DIALECT (SQLite in memory by default) and records every task
// INSERT in events so tests can assert the reserve → insert → settle order.
// Without migrate the task table does not exist and inserts fail.
func setupTaskSubmissionDatabase(t *testing.T, migrate bool, events *[]string) *gorm.DB {
	t.Helper()
	previousDB := model.DB
	var models []any
	if migrate {
		models = append(models, &model.Task{})
	}
	database, _ := openTaskDialectDatabase(t, models...)
	require.NoError(t, database.Callback().Create().Before("gorm:create").Register("test:task-submit-order", func(*gorm.DB) {
		*events = append(*events, "insert")
	}))
	model.DB = database
	t.Cleanup(func() { model.DB = previousDB })
	return database
}

func taskSubmissionTestContext() *gin.Context {
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/plugin/submit", strings.NewReader(`{}`))
	return c
}

func taskSubmissionRelayInfo(billing relaycommon.BillingSettler) *relaycommon.RelayInfo {
	return &relaycommon.RelayInfo{
		UserId:          1,
		UsingGroup:      "default",
		OriginModelName: "plugin-model",
		Billing:         billing,
		TaskRelayInfo: &relaycommon.TaskRelayInfo{
			PublicTaskID:  "task_public",
			LockedChannel: &model.Channel{Id: 1, Type: constant.ChannelTypeTaskPlugin, Name: "plugin"},
		},
		ChannelMeta: &relaycommon.ChannelMeta{ChannelId: 1, ChannelType: constant.ChannelTypeTaskPlugin},
	}
}

// Uses the real submit adaptor, expression evaluator, BillingSession, task row
// and consume log. Set TEST_TASK_DB_DIALECT plus TEST_MYSQL_DSN or
// TEST_POSTGRES_DSN to exercise the same contract on an external test database.
// Unique table prefixes keep the fixture isolated from all existing tables.
// openTaskDialectDatabase opens the engine selected by TEST_TASK_DB_DIALECT
// (default SQLite in memory; MySQL and PostgreSQL through TEST_MYSQL_DSN and
// TEST_POSTGRES_DSN) with a unique table prefix, migrates the given models and
// drops them on cleanup. It logs the engine version so database verification
// runs leave a record.
func openTaskDialectDatabase(t *testing.T, models ...any) (*gorm.DB, common.DatabaseType) {
	t.Helper()
	dialect := common.DatabaseType(os.Getenv("TEST_TASK_DB_DIALECT"))
	var driver gorm.Dialector
	switch dialect {
	case "", common.DatabaseTypeSQLite:
		dialect = common.DatabaseTypeSQLite
		driver = sqlite.Open(":memory:")
	case common.DatabaseTypeMySQL:
		require.NotEmpty(t, os.Getenv("TEST_MYSQL_DSN"))
		driver = mysql.Open(os.Getenv("TEST_MYSQL_DSN"))
	case common.DatabaseTypePostgreSQL:
		require.NotEmpty(t, os.Getenv("TEST_POSTGRES_DSN"))
		driver = postgres.New(postgres.Config{DSN: os.Getenv("TEST_POSTGRES_DSN"), PreferSimpleProtocol: true})
	default:
		t.Fatalf("unsupported test dialect %q", dialect)
	}
	db, err := gorm.Open(driver, &gorm.Config{NamingStrategy: schema.NamingStrategy{TablePrefix: fmt.Sprintf("tsubmit_%d_", time.Now().UnixNano())}})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	if dialect == common.DatabaseTypeSQLite {
		// SQLite :memory: databases are private to each connection.
		sqlDB.SetMaxOpenConns(1)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	require.NoError(t, db.AutoMigrate(models...))
	t.Cleanup(func() { require.NoError(t, db.Migrator().DropTable(models...)) })
	var version string
	if dialect == common.DatabaseTypeSQLite {
		require.NoError(t, db.Raw("SELECT sqlite_version()").Scan(&version).Error)
	} else {
		require.NoError(t, db.Raw("SELECT version()").Scan(&version).Error)
	}
	t.Logf("database: %s %s", dialect, version)
	return db, dialect
}

func setupTaskBillingDatabase(t *testing.T) *gorm.DB {
	t.Helper()
	db, dialect := openTaskDialectDatabase(
		t,
		&model.User{},
		&model.Channel{},
		&model.Task{},
		&model.Log{},
		&model.Token{},
		&model.SubscriptionPlan{},
		&model.UserSubscription{},
		&model.SubscriptionPreConsumeRecord{},
	)
	oldDB, oldLogDB := model.DB, model.LOG_DB
	oldMain, oldLog := common.MainDatabaseType(), common.LogDatabaseType()
	oldRedis, oldMemory, oldBatch, oldConsume, oldExport := common.RedisEnabled, common.MemoryCacheEnabled, common.BatchUpdateEnabled, common.LogConsumeEnabled, common.DataExportEnabled
	model.DB, model.LOG_DB = db, db
	common.SetDatabaseTypes(dialect, dialect)
	common.RedisEnabled, common.MemoryCacheEnabled, common.BatchUpdateEnabled, common.LogConsumeEnabled, common.DataExportEnabled = false, false, false, true, false
	t.Cleanup(func() {
		model.DB, model.LOG_DB = oldDB, oldLogDB
		common.SetDatabaseTypes(oldMain, oldLog)
		common.RedisEnabled, common.MemoryCacheEnabled, common.BatchUpdateEnabled, common.LogConsumeEnabled, common.DataExportEnabled = oldRedis, oldMemory, oldBatch, oldConsume, oldExport
		_ = model.PurgeSubscriptionPlanCache()
	})

	return db
}

func TestImmediateTaskSettlementDatabase(t *testing.T) {
	db := setupTaskBillingDatabase(t)
	const expression = `u("units") == 7 ? tier("missing", u("missing") * 1.0) : u("units") == 8 ? tier("invalid", -1.0) : u("units") > 3 ? tier("bulk", u("units") * 0.01) : tier("small", u("units") * 0.01)`
	withTieredBillingConfig(t, map[string]string{"document-model": "tiered_expr"}, map[string]string{"document-model": expression})
	const source = `
export const meta={apiVersion:1,key:"generic-settlement",name:"Generic settlement",version:"1.0.0",author:{name:"Test"},models:["document-model"],fetchMode:"per_task",usageSchema:{units:{type:"number",unit:"count"}}};
export function buildSubmitRequest(ctx){return {url:ctx.baseUrl+"/compile",body:ctx.requestBody};}
export function parseSubmitResponse(ctx,resp){return {taskId:"vendor-job",taskData:resp.body,immediate:{status:resp.body.status,reason:"provider rejected job"}};}
export function extractUsage(){return {units:4};}
export function extractUsageOnComplete(ctx,result,body){return body.usage;}
export function parseTaskResult(){throw new Error("completed submissions must not poll");}
export function buildQueryRequest(){throw new Error("completed submissions must not poll");}
`
	plugin, err := pluginruntime.CompilePlugin(source, pluginruntime.Options{})
	require.NoError(t, err)
	for index, tc := range []struct {
		name, status string
		actual       any
		count        float64
	}{
		{"partial", "SUCCESS", 2, 2}, {"zero", "SUCCESS", 0, 0}, {"larger", "SUCCESS", 6, 6},
		{"invalid usage", "SUCCESS", -1, 4}, {"expression failure", "SUCCESS", 7, 4}, {"negative result", "SUCCESS", 8, 4}, {"missing usage", "SUCCESS", nil, 4}, {"failed", "FAILURE", 9, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				body := map[string]any{"status": tc.status}
				if tc.actual != nil {
					body["usage"] = map[string]any{"units": tc.actual}
				}
				encoded, err := common.Marshal(body)
				if err != nil {
					panic(err)
				}
				_, _ = w.Write(encoded)
			}))
			defer server.Close()
			initial := int(20 * common.QuotaPerUnit)
			user := model.User{Username: fmt.Sprintf("task_user_%d", index), AffCode: fmt.Sprintf("task_aff_%d", index), Quota: initial}
			require.NoError(t, db.Create(&user).Error)
			ch := model.Channel{Name: "test provider", Type: constant.ChannelTypeTaskPlugin}
			require.NoError(t, db.Create(&ch).Error)
			c := taskSubmissionTestContext()
			c.Set("group", "default")
			c.Set("username", user.Username)
			c.Set("task_request", map[string]any{"model": "document-model"})
			c.Set(pluginruntime.ContextKeyPinnedPlugin, pluginruntime.PinnedPlugin{Plugin: plugin})
			common.SetContextKey(c, constant.ContextKeyOriginalModel, "document-model")
			common.SetContextKey(c, constant.ContextKeyChannelBaseUrl, server.URL)
			common.SetContextKey(c, constant.ContextKeyChannelId, ch.Id)
			common.SetContextKey(c, constant.ContextKeyChannelType, ch.Type)
			info := taskSubmissionRelayInfo(nil)
			info.StartTime = time.Now().Add(-30 * time.Second)
			info.UserId = user.Id
			info.OriginModelName = "document-model"
			info.UserGroup = "default"
			info.UsingGroup = "default"
			info.IsPlayground = true
			info.UserSetting.BillingPreference = "wallet_only"
			info.PublicTaskID = model.GenerateTaskID()
			info.LockedChannel = &ch
			outcome, taskErr := executeTaskSubmission(c, info)
			require.Nil(t, taskErr)
			require.NotNil(t, outcome)
			want := common.QuotaRound(tc.count * 0.01 * common.QuotaPerUnit)
			assert.Equal(t, want, outcome.Result.Quota)
			assert.Equal(t, want, info.PriceData.Quota)
			var stored model.Task
			require.NoError(t, db.Where("task_id = ?", info.PublicTaskID).First(&stored).Error)
			assert.Equal(t, want, stored.Quota)
			assert.Equal(t, model.TaskStatus(tc.status), stored.Status)
			assert.Equal(t, info.StartTime.Unix(), stored.SubmitTime)
			assert.Equal(t, stored.SubmitTime, stored.StartTime)
			assert.GreaterOrEqual(t, stored.FinishTime-stored.StartTime, int64(30))
			assert.Equal(t, float64(4), info.TieredBillingSnapshot.EstimatedQuotaBeforeGroup/(0.01*common.QuotaPerUnit))
			if tc.status == "SUCCESS" {
				assert.Equal(t, tc.count, stored.PrivateData.BillingContext.TieredSnapshot.UsageFacts["units"])
			}
			var updated model.User
			require.NoError(t, db.First(&updated, user.Id).Error)
			assert.Equal(t, initial-want, updated.Quota)
			assert.Equal(t, want, updated.UsedQuota)
			var logs []model.Log
			require.NoError(t, db.Where("user_id = ?", user.Id).Find(&logs).Error)
			require.Len(t, logs, 1)
			assert.Equal(t, want, logs[0].Quota)
			assert.Equal(t, int(stored.FinishTime-info.StartTime.Unix()), logs[0].UseTime)
			var other map[string]any
			require.NoError(t, common.UnmarshalJsonStr(logs[0].Other, &other))
			if tc.status == "SUCCESS" {
				assert.Equal(t, tc.count, other["usage_facts"].(map[string]any)["units"])
			}
			assert.False(t, c.Writer.Written(), "presentation must follow persistence and settlement")
			require.NoError(t, info.Billing.Settle(want))
			info.Billing.Refund(c)
			require.NoError(t, db.First(&updated, user.Id).Error)
			assert.Equal(t, initial-want, updated.Quota, "terminal settlement is idempotent")
		})
	}
}

func TestSubmissionDifferenceRecoveredBeforePolling(t *testing.T) {
	for _, status := range []model.TaskStatus{model.TaskStatusSuccess, model.TaskStatusQueued} {
		t.Run(string(status), func(t *testing.T) {
			db := setupTaskBillingDatabase(t)
			user := model.User{Username: "adjusted", AffCode: "adjusted", Quota: 1000, Status: common.UserStatusEnabled}
			require.NoError(t, db.Create(&user).Error)
			token := model.Token{UserId: user.Id, Key: "adjusted-test-key", RemainQuota: 1000, Status: common.TokenStatusEnabled}
			require.NoError(t, db.Create(&token).Error)
			c := taskSubmissionTestContext()
			info := taskSubmissionRelayInfo(nil)
			info.UserId, info.TokenId, info.TokenKey = user.Id, token.Id, token.Key
			info.ForcePreConsume = true
			info.RequestId = "adjusted-submit"
			info.UserSetting.BillingPreference = "wallet_only"
			info.UserSetting.QuotaWarningEnabled = common.GetPointer(false)
			_, taskErr := executeTaskSubmissionWith(c, info, func(c *gin.Context, info *relaycommon.RelayInfo) (*relay.TaskSubmitResult, *dto.TaskError) {
				require.Nil(t, service.PreConsumeBilling(c, 100, info))
				require.NoError(t, db.Callback().Update().Before("gorm:update").Register("test:fail-token-difference", func(tx *gorm.DB) {
					if _, ok := tx.Statement.Model.(*model.Token); ok {
						tx.AddError(errors.New("token write failed"))
					}
				}))
				return &relay.TaskSubmitResult{UpstreamTaskID: "accepted", Platform: "plugin", Quota: 60,
					Immediate: &relaycommon.TaskInfo{Status: string(status)}}, nil
			})
			require.NotNil(t, taskErr)
			require.Equal(t, "task_billing_settlement_failed", taskErr.Code)
			require.NoError(t, db.Callback().Update().Remove("test:fail-token-difference"))
			var held model.Task
			require.NoError(t, db.First(&held).Error)
			require.Equal(t, 100, held.Quota)
			require.True(t, held.RefundPending)
			assert.Empty(t, model.GetAllUnFinishSyncTasks(10))
			require.NoError(t, db.First(&user, user.Id).Error)
			assert.Equal(t, 900, user.Quota)
			require.NoError(t, db.First(&token, token.Id).Error)
			assert.Equal(t, 900, token.RemainQuota)

			// Only the database survives a restart. Retry twice and replay the
			// old session: exactly 40 must return to both balances.
			for range 2 {
				require.NoError(t, model.RetryPendingTaskRefunds(t.Context()))
			}
			info.Billing.Refund(c)
			require.NoError(t, info.Billing.Settle(60))
			var done model.Task
			require.NoError(t, db.First(&done, held.ID).Error)
			assert.Equal(t, 60, done.Quota)
			assert.False(t, done.RefundPending)
			assert.Equal(t, status, done.Status)
			assert.Equal(t, status == model.TaskStatusQueued, model.HasUnfinishedSyncTasks())
			require.NoError(t, db.First(&user, user.Id).Error)
			assert.Equal(t, 940, user.Quota)
			assert.Equal(t, 60, user.UsedQuota)
			assert.Equal(t, 1, user.RequestCount)
			var logs []model.Log
			require.NoError(t, db.Where("type = ?", model.LogTypeConsume).Find(&logs).Error)
			require.Len(t, logs, 1)
			assert.Equal(t, 60, logs[0].Quota)
			assert.Equal(t, token.Id, logs[0].TokenId)
			require.NoError(t, db.First(&token, token.Id).Error)
			assert.Equal(t, 940, token.RemainQuota)
			assert.Equal(t, 60, token.UsedQuota)
		})
	}
}

func TestImmediateTaskSettlementRecoversRolledBackRefund(t *testing.T) {
	for _, scenario := range []string{"wallet_only", "subscription_only", "subscription_reset", "manual_reset", "subscription_deleted"} {
		t.Run(scenario, func(t *testing.T) {
			pref := "subscription_only"
			if scenario == "wallet_only" {
				pref = scenario
			}
			db := setupTaskBillingDatabase(t)
			user := model.User{Username: "held", AffCode: "held", Quota: 1000, Status: common.UserStatusEnabled}
			require.NoError(t, db.Create(&user).Error)
			token := model.Token{UserId: user.Id, Name: "held", Key: "held-test-key", RemainQuota: 1000, Status: common.TokenStatusEnabled}
			require.NoError(t, db.Create(&token).Error)
			var sub model.UserSubscription
			if pref == "subscription_only" {
				plan := model.SubscriptionPlan{Title: "test", DurationUnit: model.SubscriptionDurationDay, DurationValue: 1,
					TotalAmount: 1000, QuotaResetPeriod: model.SubscriptionResetNever, Enabled: true}
				if scenario == "subscription_reset" {
					plan.QuotaResetPeriod = model.SubscriptionResetDaily
				}
				require.NoError(t, db.Create(&plan).Error)
				now := model.GetDBTimestamp()
				sub = model.UserSubscription{UserId: user.Id, PlanId: plan.Id, AmountTotal: 1000, AmountUsed: 20,
					StartTime: now, EndTime: now + 3600, Status: "active"}
				require.NoError(t, db.Create(&sub).Error)
			}
			c := taskSubmissionTestContext()
			info := taskSubmissionRelayInfo(nil)
			info.UserId, info.TokenId, info.TokenKey = user.Id, token.Id, token.Key
			info.ForcePreConsume = true
			info.RequestId = "failed-submit-" + pref
			info.UserSetting.BillingPreference = pref
			info.UserSetting.QuotaWarningEnabled = common.GetPointer(false)
			_, taskErr := executeTaskSubmissionWith(c, info, func(c *gin.Context, info *relaycommon.RelayInfo) (*relay.TaskSubmitResult, *dto.TaskError) {
				require.Nil(t, service.PreConsumeBilling(c, 100, info))
				require.NoError(t, db.Callback().Update().Before("gorm:update").Register("test:fail-token-credit", func(tx *gorm.DB) {
					if _, ok := tx.Statement.Model.(*model.Token); ok {
						tx.AddError(errors.New("token write failed"))
					}
				}))
				return &relay.TaskSubmitResult{UpstreamTaskID: "failed", Platform: "plugin", Quota: 0,
					Immediate: &relaycommon.TaskInfo{Status: model.TaskStatusFailure, Reason: "provider declined"}}, nil
			})
			require.NotNil(t, taskErr)
			require.Equal(t, "task_billing_settlement_failed", taskErr.Code)
			require.NoError(t, db.Callback().Update().Remove("test:fail-token-credit"))
			var held model.Task
			require.NoError(t, db.First(&held).Error)
			require.True(t, held.RefundPending)
			assert.Equal(t, 100, held.Quota)
			assert.EqualValues(t, model.TaskStatusFailure, held.Status)
			require.NoError(t, db.First(&token, token.Id).Error)
			assert.Equal(t, 900, token.RemainQuota)
			if sub.Id != 0 {
				require.NoError(t, db.First(&sub, sub.Id).Error)
				assert.EqualValues(t, 120, sub.AmountUsed)
			} else {
				require.NoError(t, db.First(&user, user.Id).Error)
				assert.Equal(t, 900, user.Quota)
			}

			wantUsed := int64(20)
			switch scenario {
			case "subscription_reset":
				now := model.GetDBTimestamp()
				require.NoError(t, db.Model(&sub).Updates(map[string]any{"last_reset_time": now - 86400, "next_reset_time": now - 1}).Error)
				n, err := model.ResetDueSubscriptions(10)
				require.NoError(t, err)
				require.Equal(t, 1, n)
			case "manual_reset":
				_, err := model.AdminResetUserSubscriptionsByPlan(user.Id, sub.PlanId, false)
				require.NoError(t, err)
			case "subscription_deleted":
				_, err := model.AdminDeleteUserSubscription(sub.Id)
				require.NoError(t, err)
			}
			if scenario == "manual_reset" || scenario == "subscription_reset" {
				wantUsed = 45
				require.NoError(t, model.PostConsumeUserSubscriptionDelta(sub.Id, wantUsed))
			}

			// Poll using only persisted state, then replay a concurrent stale copy.
			oldFactory := service.GetTaskAdaptorFunc
			service.GetTaskAdaptorFunc = func(constant.TaskPlatform) service.TaskPollingAdaptor { return nil }
			t.Cleanup(func() { service.GetTaskAdaptorFunc = oldFactory })
			require.True(t, (asyncTaskPollHandler{}).Enabled())
			service.RunTaskPollingOnce(t.Context(), nil)
			assert.False(t, (asyncTaskPollHandler{}).Enabled())
			var done model.Task
			require.NoError(t, db.First(&done, held.ID).Error)
			require.False(t, done.RefundPending)
			assert.Zero(t, done.Quota)
			_, replayErr := held.SettleSubmission()
			require.NoError(t, replayErr)
			info.Billing.Refund(c)
			require.NoError(t, info.Billing.Settle(0))
			require.NoError(t, db.First(&token, token.Id).Error)
			assert.Equal(t, 1000, token.RemainQuota)
			assert.Zero(t, token.UsedQuota)
			require.NoError(t, db.First(&user, user.Id).Error)
			assert.Equal(t, 1000, user.Quota)
			assert.Zero(t, user.UsedQuota)
			if sub.Id != 0 {
				if scenario == "subscription_deleted" {
					require.ErrorIs(t, db.First(&sub, sub.Id).Error, gorm.ErrRecordNotFound)
				} else {
					require.NoError(t, db.First(&sub, sub.Id).Error)
					assert.Equal(t, wantUsed, sub.AmountUsed)
				}
				var record model.SubscriptionPreConsumeRecord
				require.NoError(t, db.Where("request_id = ?", info.RequestId).First(&record).Error)
				assert.Equal(t, "refunded", record.Status)
			}
		})
	}
}

func TestStatsQualityTaskRetryWithoutChannel(t *testing.T) {
	require.NoError(t, i18n.Init())
	t.Setenv("TEST_TASK_DB_DIALECT", string(common.DatabaseTypeSQLite))
	db := setupTaskBillingDatabase(t)
	require.NoError(t, db.AutoMigrate(&model.Ability{}))
	common.MemoryCacheEnabled = true
	model.InitChannelCache()
	t.Setenv("STATS_QUALITY_ENABLED", "true")
	require.NoError(t, model.MigrateStatsQuality(db))
	stop := model.StartStatsQuality()
	t.Cleanup(stop)
	previous := common.RetryTimes
	common.RetryTimes = 1
	t.Cleanup(func() { common.RetryTimes = previous })

	c := taskSubmissionTestContext()
	c.Set(common.RequestIdKey, "retry-no-channel")
	common.SetContextKey(c, constant.ContextKeyChannelId, 1)
	info := taskSubmissionRelayInfo(nil)
	info.TokenGroup = "default"
	_, taskErr := executeTaskSubmissionWith(c, info, func(c *gin.Context, info *relaycommon.RelayInfo) (*relay.TaskSubmitResult, *dto.TaskError) {
		perfmetrics.MarkQualityDispatch(c)
		// The first channel was pinned. The retry must select from the
		// empty ability table, leaving Gin's original channel untouched.
		info.LockedChannel = nil
		return nil, service.TaskErrorWrapperLocal(errors.New("invalid upstream response"), "parse_error", http.StatusBadGateway)
	})
	require.NotNil(t, taskErr)
	require.Equal(t, "get_channel_failed", taskErr.Code)
	assert.Equal(t, 1, common.GetContextKeyInt(c, constant.ContextKeyChannelId))
	stop()
	var rows []model.StatsQualityEvent
	require.NoError(t, db.Order("attempt").Find(&rows).Error)
	require.Len(t, rows, 2)
	assert.Equal(t, "failure", rows[0].Outcome)
	assert.Zero(t, rows[0].ChannelID)
	assert.Zero(t, rows[0].Retries)
	assert.Zero(t, rows[0].ChannelSwitches)
	assert.Equal(t, 1, rows[1].ChannelID)
	assert.Equal(t, "failure", rows[1].Outcome)
}

func TestStatsQualityExcludesStandaloneTools(t *testing.T) {
	t.Setenv("TEST_TASK_DB_DIALECT", string(common.DatabaseTypeSQLite))
	db := setupTaskBillingDatabase(t)
	t.Setenv("STATS_QUALITY_ENABLED", "true")
	require.NoError(t, model.MigrateStatsQuality(db))
	stop := model.StartStatsQuality()
	t.Cleanup(stop)
	for _, tc := range []struct {
		path   string
		format kittypes.RelayFormat
	}{
		{"/v1/alpha/search", kittypes.RelayFormatOpenAIAlphaSearch},
		{"/v1/tools/search", kittypes.RelayFormatDeepSeekTools},
		{"/v1/tools/fetch", kittypes.RelayFormatDeepSeekTools},
		{"/v1/chat/completions", kittypes.RelayFormatOpenAI},
	} {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Set(common.RequestIdKey, tc.path)
		c.Request = httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader("{"))
		c.Request.Header.Set("Content-Type", "application/json")
		Relay(c, tc.format)
		assert.Equal(t, http.StatusBadRequest, rec.Code)
	}
	stop()
	var rows []model.StatsQualityEvent
	require.NoError(t, db.Find(&rows).Error)
	require.Len(t, rows, 1)
	assert.Equal(t, "/v1/chat/completions", rows[0].RequestID)
	assert.Equal(t, "rejected", rows[0].Outcome)
}

// Exercise real route preparation, channel re-pinning and wallet/token/
// subscription accounting. Only selection of the second channel is
// deterministic here.
func TestStructuredTaskRetryDatabase(t *testing.T) {
	db := setupTaskBillingDatabase(t)
	previousRetries, previousDisable, previousLog := common.RetryTimes, common.AutomaticDisableChannelEnabled, constant.ErrorLogEnabled
	common.RetryTimes, common.AutomaticDisableChannelEnabled, constant.ErrorLogEnabled = 1, false, false
	t.Cleanup(func() {
		common.RetryTimes, common.AutomaticDisableChannelEnabled, constant.ErrorLogEnabled = previousRetries, previousDisable, previousLog
	})
	service.InitHttpClient()
	withTieredBillingConfig(t, map[string]string{"document-model": "tiered_expr"}, map[string]string{"document-model": `tier("fixed",0.01)`})
	const source = `
export const meta={apiVersion:1,key:"KEY",name:"Retry test",version:"1.0.0",author:{name:"Test"},models:["document-model"],fetchMode:"per_task",
routes:[{method:"POST",path:"/plugin/submit",type:"submit",decode:"create",render:"show"OPT}]};
export const native={
  create(ctx){return {kind:"submit",model:ctx.body.value.model,requestBody:ctx.body.value};},
  show(ctx,task){return {id:task.task_id};},
  error(ctx,e){return {by:meta.key,upstream:e.upstream || null,message:e.message};}
};
export function buildSubmitRequest(ctx){return {url:ctx.baseUrl+"/"+meta.key,body:ctx.requestBody};}
export function parseSubmitResponse(ctx,resp){return {taskId:resp.body.id,taskData:resp.body};}
export function buildQueryRequest(){return {};}
export function parseTaskResult(){return {status:"SUCCESS"};}
`
	registry := pluginruntime.NewRegistry()
	for _, spec := range []struct {
		key string
		opt string
	}{
		{"retry-alpha", `,upstreamError:"structured"`},
		{"retry-beta", `,upstreamError:"structured"`},
		{"retry-plain", ""},
	} {
		code := strings.Replace(strings.Replace(source, "KEY", spec.key, 1), "OPT", spec.opt, 1)
		_, err := registry.Register(code, pluginruntime.Options{})
		require.NoError(t, err)
	}
	gen := registry.Generation()
	candidates := gen.LookupDeclaredRoutes("POST", "/plugin/submit")
	require.Len(t, candidates, 3)
	for i, tc := range []struct {
		name        string
		secondIdx   int
		status      int
		billingPref string
		want        string
	}{
		{"final HTTP failure", 1, 400, "wallet_only", `{"by":"retry-beta","upstream":{"status":400,"code":2101,"retryAfter":"2"},"message":"Invalid request"}`},
		{"retry switches to non-structured plugin", 2, 400, "wallet_only", `{"by":"retry-plain","upstream":null,"message":"{\"error\":{\"code\":2101,\"message\":\"last-private\"}}"}`},
		{"local failure", 1, 0, "wallet_only", `{"by":"retry-beta","upstream":null,"message":"Task request failed"}`},
		{"retry succeeds", 1, 200, "wallet_only", ""},
		{"subscription final failure refunds", 1, 503, "subscription_only", `{"by":"retry-beta","upstream":{"status":503,"retryAfter":"2"},"message":"Task request failed"}`},
		{"subscription retry succeeds and settles idempotently", 1, 200, "subscription_only", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			initial := int(20 * common.QuotaPerUnit)
			charge := common.QuotaRound(0.01 * common.QuotaPerUnit)
			user := model.User{Username: fmt.Sprintf("retry_user_%d", i), AffCode: fmt.Sprintf("retry_%d", i), Quota: initial}
			require.NoError(t, db.Create(&user).Error)
			token := model.Token{UserId: user.Id, Key: fmt.Sprintf("retry-token-%d", i), RemainQuota: initial}
			require.NoError(t, db.Create(&token).Error)
			var sub *model.UserSubscription
			if tc.billingPref == "subscription_only" {
				plan := model.SubscriptionPlan{
					Title:               fmt.Sprintf("RetryPlan-%d", i),
					DurationUnit:        model.SubscriptionDurationDay,
					DurationValue:       1,
					TotalAmount:         int64(initial),
					QuotaResetPeriod:    model.SubscriptionResetNever,
					AllowWalletOverflow: common.GetPointer(false),
					Enabled:             true,
				}
				require.NoError(t, db.Create(&plan).Error)
				now := model.GetDBTimestamp()
				created := model.UserSubscription{
					UserId:              user.Id,
					PlanId:              plan.Id,
					AmountTotal:         int64(initial),
					AmountUsed:          0,
					StartTime:           now,
					EndTime:             now + 3600,
					Status:              "active",
					AllowWalletOverflow: false,
				}
				require.NoError(t, db.Create(&created).Error)
				sub = &created
			}
			secondKey := candidates[tc.secondIdx].Plugin.Meta.Key
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if sub != nil {
					var heldSub model.UserSubscription
					assert.NoError(t, db.First(&heldSub, sub.Id).Error)
					assert.Equal(t, int64(charge), heldSub.AmountUsed)
				} else {
					var held model.User
					assert.NoError(t, db.First(&held, user.Id).Error)
					assert.Equal(t, initial-charge, held.Quota)
				}
				w.Header().Set("Content-Type", "application/json")
				if calls.Add(1) == 1 {
					assert.Equal(t, "/retry-alpha", r.URL.Path)
					w.Header().Set("Retry-After", "9")
					w.WriteHeader(http.StatusUnauthorized)
					_, _ = w.Write([]byte(`{"code":123,"message":"first-private"}`))
					return
				}
				assert.Equal(t, "/"+secondKey, r.URL.Path)
				w.Header().Set("Retry-After", "2")
				w.WriteHeader(tc.status)
				if tc.status == 200 {
					_, _ = w.Write([]byte(`{"id":"vendor-job"}`))
					return
				}
				_, _ = w.Write([]byte(`{"error":{"code":2101,"message":"last-private"}}`))
			}))
			defer server.Close()
			channels := make([]model.Channel, len(candidates))
			for j, candidate := range candidates {
				channels[j] = model.Channel{Name: candidate.Plugin.Meta.Key, Type: constant.ChannelTypeTaskPlugin, Key: "test", BaseURL: &server.URL}
				channels[j].SetSetting(kitdto.ChannelSettings{TaskPluginKey: candidate.Plugin.Meta.Key})
				require.NoError(t, db.Create(&channels[j]).Error)
			}
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest("POST", "/plugin/submit", strings.NewReader(`{"model":"document-model"}`))
			c.Request.Header.Set("Content-Type", "application/json")
			c.Set("group", "default")
			c.Set("username", user.Username)
			c.Set("id", user.Id)
			c.Set(pluginruntime.ContextKeyPinnedRoute, pluginruntime.PinnedRoute{Generation: gen, Plugin: candidates[0].Plugin, Route: candidates[0].Route, Candidates: candidates})
			middleware.PrepareTaskPluginRoute()(c)
			require.False(t, c.IsAborted(), rec.Body.String())
			require.Nil(t, middleware.SetupContextForSelectedChannel(c, &channels[0], "document-model"))
			info := taskSubmissionRelayInfo(nil)
			info.RequestId = fmt.Sprintf("retry-req-%d", i)
			info.UserId, info.TokenId, info.TokenKey = user.Id, token.Id, token.Key
			info.UserGroup, info.OriginModelName = "default", "document-model"
			info.UserSetting.BillingPreference = tc.billingPref
			info.PublicTaskID, info.LockedChannel = model.GenerateTaskID(), &channels[0]
			var stopQuality func()
			if tc.status == http.StatusBadRequest && common.UsingLogDatabase(common.DatabaseTypeSQLite) {
				c.Set(common.RequestIdKey, info.RequestId)
				t.Setenv("STATS_QUALITY_ENABLED", "true")
				require.NoError(t, model.MigrateStatsQuality(db))
				stopQuality = model.StartStatsQuality()
				t.Cleanup(stopQuality)
			}
			outcome, taskErr := executeTaskSubmissionWith(c, info, func(ctx *gin.Context, ri *relaycommon.RelayInfo) (*relay.TaskSubmitResult, *dto.TaskError) {
				if ri.RetryIndex == 1 && tc.status == 0 {
					return nil, service.TaskErrorWrapperLocal(errors.New("local failure"), "local", 500)
				}
				result, err := relay.RelayTaskSubmit(ctx, ri)
				if err != nil && tc.secondIdx != 2 {
					assert.NotContains(t, fmt.Sprint(err.Error, err.Message), "private")
				}
				ri.LockedChannel = &channels[tc.secondIdx]
				return result, err
			})
			require.False(t, c.Writer.Written())
			expectedCalls := int32(2)
			if tc.status == 0 {
				expectedCalls = 1
			}
			require.Equal(t, expectedCalls, calls.Load(), "%+v", taskErr)
			if stopQuality != nil {
				stopQuality()
				var rows []model.StatsQualityEvent
				require.NoError(t, db.Where("request_id = ?", info.RequestId).Order("attempt").Find(&rows).Error)
				require.Len(t, rows, 3)
				assert.Equal(t, "rejected", rows[0].Outcome)
				assert.Equal(t, "failure", rows[1].Outcome)
				assert.Equal(t, "rejected", rows[2].Outcome)
			}
			var tasks int64
			require.NoError(t, db.Model(&model.Task{}).Where("user_id = ?", user.Id).Count(&tasks).Error)
			if tc.status == 200 {
				require.Nil(t, taskErr)
				require.NotNil(t, outcome)
				assert.Equal(t, int64(1), tasks)
				require.NoError(t, info.Billing.Settle(charge))
				info.Billing.Refund(c)
			} else {
				require.NotNil(t, taskErr)
				assert.Nil(t, outcome)
				assert.Zero(t, tasks)
				respondTaskSubmissionError(c, taskErr)
				assert.Equal(t, taskErr.StatusCode, rec.Code)
				assert.JSONEq(t, tc.want, rec.Body.String())
				charge = 0
			}
			require.Eventually(t, func() bool {
				var u model.User
				var tok model.Token
				if db.First(&u, user.Id).Error != nil || db.First(&tok, token.Id).Error != nil {
					return false
				}
				if sub != nil {
					var s model.UserSubscription
					if db.First(&s, sub.Id).Error != nil {
						return false
					}
					if tc.status != 200 {
						var recRow model.SubscriptionPreConsumeRecord
						if db.Where("request_id = ?", info.RequestId).First(&recRow).Error != nil || recRow.Status != "refunded" {
							return false
						}
					}
					return s.AmountUsed == int64(charge) && u.Quota == initial && u.UsedQuota == charge && tok.RemainQuota == initial-charge && tok.UsedQuota == charge
				}
				return u.Quota == initial-charge && u.UsedQuota == charge && tok.RemainQuota == initial-charge && tok.UsedQuota == charge
			}, 3*time.Second, 10*time.Millisecond)
		})
	}
}

func TestStructuredSubmitPreservesRetryPolicy(t *testing.T) {
	c := taskSubmissionTestContext()
	c.Set(pluginruntime.ContextKeyPinnedRoute, pluginruntime.PinnedRoute{
		Route: pluginruntime.Route{Type: pluginruntime.RouteTypeSubmit, UpstreamError: pluginruntime.RouteUpstreamErrorStructured},
	})
	for _, tc := range []struct {
		status int
		want   string
	}{
		{400, "stop"}, {408, "stop"}, {504, "stop"}, {524, "stop"},
		{401, "retry"}, {403, "retry"}, {429, "retry"}, {503, "retry"},
	} {
		taskErr := &dto.TaskError{StatusCode: tc.status, Upstream: &dto.TaskUpstreamError{Status: tc.status}}
		assert.Equal(t, tc.want, decideTaskRetry(c, taskErr, 1).Action, tc.status)
		assert.Equal(t, "stop", decideTaskRetry(c, taskErr, 0).Action, tc.status)
	}
}

func TestAcceptedSubmitStreamNeverRetries(t *testing.T) {
	c := taskSubmissionTestContext()
	assert.Equal(t, service.PolicyDecision{Action: "stop", Reason: "task_accepted", Source: "system"}, decideTaskRetry(c, &dto.TaskError{StatusCode: 502, LocalError: true, NoRetry: true}, 3))
}

// Local task rejections carry a message but no cause; the response and the
// decision record must still be produced.
func TestRespondTaskSubmissionErrorWithoutCause(t *testing.T) {
	previousErrorLog := constant.ErrorLogEnabled
	constant.ErrorLogEnabled = false
	t.Cleanup(func() { constant.ErrorLogEnabled = previousErrorLog })
	c := taskSubmissionTestContext()
	taskErr := &dto.TaskError{Code: "get_channel_failed", Message: "no channel", StatusCode: http.StatusServiceUnavailable, LocalError: true}
	require.NotPanics(t, func() { respondTaskSubmissionError(c, taskErr) })
	assert.Equal(t, http.StatusServiceUnavailable, c.Writer.Status())
	events := service.RequestPolicy(c).Events()
	require.Len(t, events, 1)
	assert.Equal(t, service.PolicyDecision{Action: "stop", Reason: "request_failed", Source: "system"}, events[0].Decision)
	assert.Equal(t, http.StatusServiceUnavailable, events[0].Status)
	assert.Equal(t, service.PolicyDecision{Action: "stop", Reason: "local_rejection", Source: "system"}, decideTaskRetry(c, &dto.TaskError{StatusCode: http.StatusForbidden, LocalError: true, Message: "billing"}, 2), "local errors stop once the status rules do not force a retry")
}

func TestExecuteTaskSubmissionRefundsWhenFinalReserveFails(t *testing.T) {
	events := []string{}
	setupTaskSubmissionDatabase(t, true, &events)
	billing := &taskSubmissionTestBilling{events: &events, reserveErr: errors.New("insufficient funds")}
	c := taskSubmissionTestContext()
	info := taskSubmissionRelayInfo(billing)
	outcome, taskErr := executeTaskSubmissionWith(c, info, func(*gin.Context, *relaycommon.RelayInfo) (*relay.TaskSubmitResult, *dto.TaskError) {
		return &relay.TaskSubmitResult{Platform: "plugin", Quota: 600, Immediate: &relaycommon.TaskInfo{Status: "SUCCESS"}}, nil
	})
	require.Nil(t, outcome)
	require.NotNil(t, taskErr)
	assert.Equal(t, http.StatusForbidden, taskErr.StatusCode)
	assert.Equal(t, []string{"reserve", "refund"}, events)
	assert.Equal(t, 1, billing.refunds)
	assert.False(t, c.Writer.Written())
}

// 令牌预扣失败属于本机校验拒绝：不发起上游请求、不触发重试、不归因成上游响应，也不写渠道错误日志或触发渠道自动禁用。
func TestTaskPreConsumeFailureIsLocalAndDoesNotRetryOrLogChannelError(t *testing.T) {
	db := setupTaskBillingDatabase(t)
	previousRetries, previousDisable, previousErrorLog := common.RetryTimes, common.AutomaticDisableChannelEnabled, constant.ErrorLogEnabled
	common.RetryTimes, common.AutomaticDisableChannelEnabled, constant.ErrorLogEnabled = 2, true, true
	t.Cleanup(func() {
		common.RetryTimes, common.AutomaticDisableChannelEnabled, constant.ErrorLogEnabled = previousRetries, previousDisable, previousErrorLog
	})
	service.InitHttpClient()
	withTieredBillingConfig(t, map[string]string{"document-model": "tiered_expr"}, map[string]string{"document-model": `tier("fixed",0.01)`})

	const source = `
export const meta={apiVersion:1,key:"preconsume-local",name:"Preconsume local",version:"1.0.0",author:{name:"Test"},models:["document-model"],fetchMode:"per_task",
routes:[{method:"POST",path:"/plugin/preconsume",type:"submit",decode:"create",render:"show"}]};
export const native={
  create(ctx){return {kind:"submit",model:ctx.body.value.model,requestBody:ctx.body.value};},
  show(ctx,task){return {id:task.task_id};}
};
export function buildSubmitRequest(ctx){return {url:ctx.baseUrl+"/submit",body:ctx.requestBody};}
export function parseSubmitResponse(ctx,resp){return {taskId:resp.body.id,taskData:resp.body};}
export function buildQueryRequest(){return {};}
export function parseTaskResult(){return {status:"SUCCESS"};}
`
	registry := pluginruntime.NewRegistry()
	_, err := registry.Register(source, pluginruntime.Options{})
	require.NoError(t, err)
	gen := registry.Generation()
	candidates := gen.LookupDeclaredRoutes("POST", "/plugin/preconsume")
	require.Len(t, candidates, 1)

	var upstreamCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"should-not-run"}`))
	}))
	defer server.Close()

	user := model.User{Username: "preconsume_user", AffCode: "preconsume_u", Quota: int(20 * common.QuotaPerUnit)}
	require.NoError(t, db.Create(&user).Error)
	token := model.Token{UserId: user.Id, Key: "preconsume-exhausted-token", Name: "exhausted-key", RemainQuota: -17065, UnlimitedQuota: false}
	require.NoError(t, db.Create(&token).Error)
	channel := model.Channel{
		Name:    "upstream-channel",
		Type:    constant.ChannelTypeTaskPlugin,
		Key:     "test-key",
		Status:  common.ChannelStatusEnabled,
		AutoBan: common.GetPointer(1),
		BaseURL: &server.URL,
	}
	channel.SetSetting(kitdto.ChannelSettings{TaskPluginKey: candidates[0].Plugin.Meta.Key})
	require.NoError(t, db.Create(&channel).Error)

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/plugin/preconsume", strings.NewReader(`{"model":"document-model"}`))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set("group", "default")
	c.Set("username", user.Username)
	c.Set("id", user.Id)
	c.Set("token_id", token.Id)
	c.Set("token_name", token.Name)
	c.Set("original_model", "document-model")
	c.Set("auto_ban", true)
	c.Set(pluginruntime.ContextKeyPinnedRoute, pluginruntime.PinnedRoute{
		Generation: gen,
		Plugin:     candidates[0].Plugin,
		Route:      candidates[0].Route,
		Candidates: candidates,
	})
	middleware.PrepareTaskPluginRoute()(c)
	require.False(t, c.IsAborted(), rec.Body.String())
	require.Nil(t, middleware.SetupContextForSelectedChannel(c, &channel, "document-model"))

	info := taskSubmissionRelayInfo(nil)
	info.RequestId = "preconsume-local-req"
	info.UserId, info.TokenId, info.TokenKey = user.Id, token.Id, token.Key
	info.UserGroup, info.OriginModelName = "default", "document-model"
	info.UserSetting.BillingPreference = "wallet_only"
	info.PublicTaskID, info.LockedChannel = model.GenerateTaskID(), &channel

	outcome, taskErr := executeTaskSubmissionWith(c, info, relay.RelayTaskSubmit)
	require.Nil(t, outcome)
	require.NotNil(t, taskErr)
	assert.Equal(t, http.StatusForbidden, taskErr.StatusCode)
	assert.Equal(t, string(kittypes.ErrorCodePreConsumeTokenQuotaFailed), taskErr.Code)
	assert.True(t, taskErr.LocalError)
	assert.Contains(t, taskErr.Message, "token quota is not enough")
	assert.Zero(t, upstreamCalls.Load(), "预扣费失败不得向上游发请求")
	assert.Equal(t, 1, service.RequestPolicy(c).Attempts, "本机令牌额度不足不得重试")
	assert.Len(t, c.GetStringSlice("use_channel"), 1)

	events := service.RequestPolicy(c).Events()
	require.Len(t, events, 3)
	assert.Equal(t, service.PolicyDecision{Action: "attempt", Reason: "channel_selected", Source: "routing"}, events[0].Decision)
	assert.Equal(t, "local", events[1].ErrorSource)
	assert.Equal(t, string(kittypes.ErrorCodePreConsumeTokenQuotaFailed), events[1].ErrorCode)
	assert.Equal(t, service.PolicyDecision{Action: "failure", Reason: "local_rejection", Source: "local"}, events[1].Decision)
	assert.Equal(t, service.PolicyDecision{Action: "stop", Reason: "local_rejection", Source: "system"}, events[2].Decision)
	assert.Equal(t, "unchanged", events[2].Health)

	var errorLogCount int64
	require.NoError(t, db.Model(&model.Log{}).Where("type = ?", model.LogTypeError).Count(&errorLogCount).Error)
	assert.Zero(t, errorLogCount, "本机预扣费失败不应写入渠道错误日志")

	var storedChannel model.Channel
	require.NoError(t, db.First(&storedChannel, channel.Id).Error)
	assert.Equal(t, common.ChannelStatusEnabled, storedChannel.Status)

	respondTaskSubmissionError(c, taskErr)
	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.Len(t, service.RequestPolicy(c).Events(), 3, "已有终止决策时不重复追加终态事件")
}

func TestTaskErrorAdaptationAndRetryPolicy(t *testing.T) {
	previousAutoDisable := common.AutomaticDisableChannelEnabled
	common.AutomaticDisableChannelEnabled = true
	t.Cleanup(func() { common.AutomaticDisableChannelEnabled = previousAutoDisable })

	assert.Nil(t, service.TaskErrorFromAPIError(nil))
	assert.Nil(t, taskSubmissionAPIError(nil))

	nilCauseLocalErr := kittypes.NewErrorWithStatusCode(
		errors.New("placeholder"),
		kittypes.ErrorCodePreConsumeTokenQuotaFailed,
		http.StatusForbidden,
		kittypes.ErrOptionWithSkipRetry(),
	)
	nilCauseLocalErr.Err = nil

	for _, tc := range []struct {
		name           string
		taskErr        *dto.TaskError
		retryTimes     int
		wantLocal      bool
		wantSource     string
		wantCode       kittypes.ErrorCode
		wantDisable    bool
		wantDecision   service.PolicyDecision
		wantMsgContain string
	}{
		{
			name: "pre-consume token quota 403",
			taskErr: service.TaskErrorFromAPIError(kittypes.NewErrorWithStatusCode(
				errors.New("token quota is not enough, token remain quota: ＄-0.034130, need quota: ＄0.002764"),
				kittypes.ErrorCodePreConsumeTokenQuotaFailed,
				http.StatusForbidden,
				kittypes.ErrOptionWithSkipRetry(),
				kittypes.ErrOptionWithNoRecordErrorLog(),
			)),
			retryTimes:     2,
			wantLocal:      true,
			wantSource:     "local",
			wantCode:       kittypes.ErrorCodePreConsumeTokenQuotaFailed,
			wantDisable:    false,
			wantDecision:   service.PolicyDecision{Action: "stop", Reason: "local_rejection", Source: "system"},
			wantMsgContain: "token quota is not enough",
		},
		{
			name: "pre-consume db 500 skip retry",
			taskErr: service.TaskErrorFromAPIError(kittypes.NewError(
				errors.New("database unavailable"),
				kittypes.ErrorCodeUpdateDataError,
				kittypes.ErrOptionWithSkipRetry(),
			)),
			retryTimes:   2,
			wantLocal:    true,
			wantSource:   "local",
			wantCode:     kittypes.ErrorCodeUpdateDataError,
			wantDisable:  false,
			wantDecision: service.PolicyDecision{Action: "stop", Reason: "local_rejection", Source: "system"},
		},
		{
			name:         "TaskErrorFromAPIError handles nil inner Err",
			taskErr:      service.TaskErrorFromAPIError(nilCauseLocalErr),
			retryTimes:   1,
			wantLocal:    true,
			wantSource:   "local",
			wantCode:     kittypes.ErrorCodePreConsumeTokenQuotaFailed,
			wantDisable:  false,
			wantDecision: service.PolicyDecision{Action: "stop", Reason: "local_rejection", Source: "system"},
		},
		{
			name: "TaskErrorFromAPIError preserves upstream error",
			taskErr: service.TaskErrorFromAPIError(kittypes.NewOpenAIError(
				errors.New("Permission denied"),
				kittypes.ErrorCodeBadResponseStatusCode,
				http.StatusForbidden,
			)),
			retryTimes:   1,
			wantLocal:    false,
			wantSource:   "upstream",
			wantCode:     kittypes.ErrorCodeBadResponseStatusCode,
			wantDisable:  true,
			wantDecision: service.PolicyDecision{Action: "retry", Reason: "retry_status_matched", Source: "system"},
		},
		{
			name:         "local wrapper without NewAPIError stays local",
			taskErr:      &dto.TaskError{Code: "get_channel_failed", Message: "Permission denied", StatusCode: http.StatusForbidden, LocalError: true},
			retryTimes:   2,
			wantLocal:    true,
			wantSource:   "local",
			wantCode:     kittypes.ErrorCodeGetChannelFailed,
			wantDisable:  false,
			wantDecision: service.PolicyDecision{Action: "stop", Reason: "local_rejection", Source: "system"},
		},
		{
			name:         "transport error keeps transport source",
			taskErr:      service.TaskErrorWrapper(errors.New("dial tcp timeout"), "do_request_failed", http.StatusInternalServerError),
			retryTimes:   1,
			wantLocal:    false,
			wantSource:   "transport",
			wantCode:     kittypes.ErrorCodeDoRequestFailed,
			wantDisable:  false,
			wantDecision: service.PolicyDecision{Action: "retry", Reason: "retry_status_matched", Source: "system"},
		},
		{
			name:         "upstream 403 keeps upstream source and disable check",
			taskErr:      service.TaskErrorWrapper(errors.New("Permission denied"), "fail_to_fetch_task", http.StatusForbidden),
			retryTimes:   1,
			wantLocal:    false,
			wantSource:   "upstream",
			wantCode:     kittypes.ErrorCodeBadResponseStatusCode,
			wantDisable:  true,
			wantDecision: service.PolicyDecision{Action: "retry", Reason: "retry_status_matched", Source: "system"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NotNil(t, tc.taskErr)
			assert.Equal(t, tc.wantLocal, tc.taskErr.LocalError)
			if tc.wantMsgContain != "" {
				assert.Contains(t, tc.taskErr.Message, tc.wantMsgContain)
			}

			apiErr := taskSubmissionAPIError(tc.taskErr)
			require.NotNil(t, apiErr)
			assert.Equal(t, tc.wantSource, service.RelayErrorSource(apiErr))
			assert.Equal(t, tc.wantCode, apiErr.GetErrorCode())
			assert.Equal(t, tc.wantDisable, service.ShouldDisableChannel(apiErr))

			c := taskSubmissionTestContext()
			assert.Equal(t, tc.wantDecision, decideTaskRetry(c, tc.taskErr, tc.retryTimes))
		})
	}
}
