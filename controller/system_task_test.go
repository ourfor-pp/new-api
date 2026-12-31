package controller

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func setupSystemTaskControllerDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	previousDB := model.DB
	previousMain, previousLog := common.MainDatabaseType(), common.LogDatabaseType()
	model.DB = db
	common.SetDatabaseTypes(common.DatabaseTypeSQLite, previousLog)
	t.Cleanup(func() {
		model.DB = previousDB
		common.SetDatabaseTypes(previousMain, previousLog)
		require.NoError(t, sqlDB.Close())
	})
	require.NoError(t, db.AutoMigrate(&model.SystemTask{}))
	return db
}

func TestAsyncTaskPollSchedulesPendingRefunds(t *testing.T) {
	oldUpdate, oldTimeout, oldFactory := constant.UpdateTask, constant.TaskTimeoutMinutes, service.GetTaskAdaptorFunc
	oldRedis, oldBatch := common.RedisEnabled, common.BatchUpdateEnabled
	t.Cleanup(func() {
		constant.UpdateTask, constant.TaskTimeoutMinutes, service.GetTaskAdaptorFunc = oldUpdate, oldTimeout, oldFactory
		common.RedisEnabled, common.BatchUpdateEnabled = oldRedis, oldBatch
	})
	constant.TaskTimeoutMinutes = 1
	common.RedisEnabled, common.BatchUpdateEnabled = false, false
	service.GetTaskAdaptorFunc = func(constant.TaskPlatform) service.TaskPollingAdaptor { return nil }

	for _, tc := range []struct {
		name   string
		update bool
	}{
		{"only_terminal_tasks", true},
		{"polling_disabled", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := setupSystemTaskControllerDB(t)
			require.NoError(t, db.AutoMigrate(&model.SystemTaskLock{}, &model.Task{}, &model.User{}))
			constant.UpdateTask = tc.update
			handler := asyncTaskPollHandler{}
			user := model.User{Username: "refund", Quota: 80}
			require.NoError(t, db.Create(&user).Error)
			// This overdue job must remain untouched when upstream polling is off.
			other := model.Task{TaskID: "other", Status: model.TaskStatusQueued, SubmitTime: common.GetTimestamp() - 120}
			if !tc.update {
				require.NoError(t, db.Create(&other).Error)
			}
			require.False(t, handler.Enabled())
			held := model.Task{UserId: user.Id, TaskID: "held", Status: model.TaskStatusFailure,
				Quota: 20, RefundPending: true, PrivateData: model.TaskPrivateData{BillingSource: "wallet"}}
			require.NoError(t, held.Insert())
			require.True(t, handler.Enabled())
			// A damaged record must fail this run without starving later rows.
			blocked := model.Task{UserId: user.Id + 1, TaskID: "blocked", Status: model.TaskStatusFailure,
				Quota: 10, RefundPending: true, PrivateData: model.TaskPrivateData{BillingSource: "wallet"}}
			require.NoError(t, blocked.Insert())
			job, err := model.CreateSystemTask(handler.Type(), handler.NewPayload(), nil)
			require.NoError(t, err)
			claimed, ok, err := model.ClaimSystemTask(job.ID, handler.Type(), "runner", common.GetTimestamp()+60)
			require.NoError(t, err)
			require.True(t, ok)
			handler.Run(t.Context(), claimed, "runner")
			require.NoError(t, db.First(job, job.ID).Error)
			assert.Equal(t, model.SystemTaskStatusFailed, job.Status)
			require.True(t, handler.Enabled())
			require.NoError(t, db.First(&user, user.Id).Error)
			assert.Equal(t, 100, user.Quota)
			restored := model.User{Username: "restored", AffCode: "restored", Id: blocked.UserId, Quota: 40}
			require.NoError(t, db.Create(&restored).Error)
			job, err = model.CreateSystemTask(handler.Type(), handler.NewPayload(), nil)
			require.NoError(t, err)
			claimed, ok, err = model.ClaimSystemTask(job.ID, handler.Type(), "runner", common.GetTimestamp()+60)
			require.NoError(t, err)
			require.True(t, ok)
			handler.Run(t.Context(), claimed, "runner")
			require.NoError(t, db.First(job, job.ID).Error)
			assert.Equal(t, model.SystemTaskStatusSucceeded, job.Status)
			require.NoError(t, db.First(&restored, restored.Id).Error)
			assert.Equal(t, 50, restored.Quota)
			require.NoError(t, db.First(&user, user.Id).Error)
			assert.Equal(t, 100, user.Quota)
			assert.False(t, handler.Enabled())
			if !tc.update {
				require.NoError(t, db.First(&other, other.ID).Error)
				assert.EqualValues(t, model.TaskStatusQueued, other.Status)
			}
		})
	}
}

func TestSystemTaskListFiltersAndPaginationResponse(t *testing.T) {
	db := setupSystemTaskControllerDB(t)
	require.NoError(t, db.Create(&[]model.SystemTask{
		{TaskID: "older", Type: model.SystemTaskTypeModelUpdate, Status: model.SystemTaskStatusFailed},
		{TaskID: "newer", Type: model.SystemTaskTypeModelUpdate, Status: model.SystemTaskStatusFailed},
		{TaskID: "other-status", Type: model.SystemTaskTypeModelUpdate, Status: model.SystemTaskStatusSucceeded},
		{TaskID: "other-type", Type: model.SystemTaskTypeChannelTest, Status: model.SystemTaskStatusFailed},
	}).Error)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodGet, "/api/system-task/list?scope=history&type=model_update&status=failed&offset=1&limit=1", nil)
	ListSystemTasks(c)
	require.Equal(t, http.StatusOK, recorder.Code)
	var response struct {
		Success bool                       `json:"success"`
		Total   int64                      `json:"total"`
		Data    []model.SystemTaskResponse `json:"data"`
	}
	require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
	assert.True(t, response.Success)
	assert.EqualValues(t, 2, response.Total)
	require.Len(t, response.Data, 1)
	assert.Equal(t, "older", response.Data[0].TaskID)
}

func TestSystemTaskInvalidFiltersAreRejected(t *testing.T) {
	for _, tc := range []struct {
		query   string
		handler gin.HandlerFunc
	}{
		{"?scope=invalid", ListSystemTasks},
		{"?status=unknown", ListSystemTasks},
		{"?offset=-1", ListSystemTasks},
		{"?limit=invalid", ListSystemTasks},
		{"?status=unknown", DeleteSystemTaskHistory},
		{"?scope=invalid", DeleteSystemTaskHistory},
	} {
		t.Run(tc.query, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequest(http.MethodGet, "/"+tc.query, nil)
			tc.handler(c)
			assert.Equal(t, http.StatusBadRequest, recorder.Code)
			assert.JSONEq(t, `{"success":false,"message":"invalid system task filters"}`, recorder.Body.String())
		})
	}
}
