package controller

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relay/channel"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/model_setting"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/QuantumNous/new-api/setting/system_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRelayEmptyStreamBillingAndRetry(t *testing.T) {
	require.NoError(t, i18n.Init())
	service.InitHttpClient()
	t.Setenv("TEST_TASK_DB_DIALECT", "sqlite")
	t.Setenv("STATS_QUALITY_ENABLED", "true")
	previousDB := model.DB
	initModelListColumnNames(t)
	model.DB = previousDB
	global := model_setting.GetGlobalSettings()
	oldPolicy, oldPassthrough := global.ChatCompletionsToResponsesPolicy, global.PassThroughRequestEnabled
	oldRetry := common.RetryTimes
	oldTimeout, oldCount, oldErrors := constant.StreamingTimeout, constant.CountToken, constant.ErrorLogEnabled
	oldModel, oldGroup := ratio_setting.ModelRatio2JSONString(), ratio_setting.GroupRatio2JSONString()
	oldTrust := operation_setting.GetQuotaSetting().TrustQuotaUSD
	t.Cleanup(func() {
		global.ChatCompletionsToResponsesPolicy, global.PassThroughRequestEnabled = oldPolicy, oldPassthrough
		common.RetryTimes = oldRetry
		constant.StreamingTimeout, constant.CountToken, constant.ErrorLogEnabled = oldTimeout, oldCount, oldErrors
		operation_setting.GetQuotaSetting().TrustQuotaUSD = oldTrust
		require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(oldModel))
		require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(oldGroup))
	})
	global.PassThroughRequestEnabled = false
	constant.StreamingTimeout, constant.CountToken, constant.ErrorLogEnabled = 20, true, false
	operation_setting.GetQuotaSetting().TrustQuotaUSD = 0
	require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(`{"gpt-4o":1}`))
	require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(`{"default":1}`))

	const chatPath = "/v1/chat/completions"
	const responsesPath = "/v1/responses"
	const claudePath = "/v1/messages"
	for _, tc := range []struct {
		name, path                      string
		provider                        int
		convert, waive, retry, buffered bool
	}{
		{name: "direct_refund", waive: true},
		{name: "converted_refund", convert: true, waive: true},
		{name: "claude_via_responses", path: claudePath, convert: true, waive: true},
		{name: "buffered_responses", convert: true, waive: true, buffered: true},
		{name: "native_responses", path: responsesPath, waive: true},
		{name: "responses_via_claude", path: responsesPath, provider: constant.ChannelTypeAnthropic, waive: true},
		{name: "responses_via_gemini", path: responsesPath, provider: constant.ChannelTypeGemini, waive: true},
		{name: "chat_via_claude", provider: constant.ChannelTypeAnthropic, waive: true},
		{name: "chat_via_gemini", provider: constant.ChannelTypeGemini, waive: true},
		{name: "direct_charged"},
		{name: "converted_charged", convert: true},
		{name: "direct_retry", waive: true, retry: true},
		{name: "converted_retry", convert: true, waive: true, retry: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := setupTaskBillingDatabase(t)
			require.NoError(t, db.AutoMigrate(&model.Ability{}))
			require.NoError(t, model.MigrateStatsQuality(db))
			stop := model.StartStatsQuality()
			t.Cleanup(stop)
			const initial = 100000
			user := model.User{
				Username: "stream-user", Group: "default", Status: common.UserStatusEnabled, Quota: initial,
				Setting: `{"billing_preference":"wallet_only","quota_warning_enabled":false}`,
			}
			require.NoError(t, db.Create(&user).Error)
			token := model.Token{UserId: user.Id, Key: "streamfixture", Status: common.TokenStatusEnabled, ExpiredTime: -1, RemainQuota: initial}
			require.NoError(t, db.Create(&token).Error)

			common.RetryTimes = 0
			if tc.retry {
				common.RetryTimes = 1
			}
			provider, upstreamPath := tc.provider, chatPath
			switch provider {
			case constant.ChannelTypeAnthropic:
				upstreamPath = claudePath
			case constant.ChannelTypeGemini:
				upstreamPath = "/" + model_setting.GetGeminiVersionSetting("gpt-4o") + "/models/gpt-4o:streamGenerateContent"
			default:
				provider = constant.ChannelTypeOpenAI
				if tc.convert || tc.path == responsesPath {
					upstreamPath = responsesPath
				}
			}
			var calls atomic.Int32
			var reserved atomic.Int64
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				if calls.Add(1) == 1 {
					assert.Equal(t, upstreamPath, r.URL.Path)
					var account model.User
					if assert.NoError(t, db.First(&account, user.Id).Error) {
						reserved.Store(int64(initial - account.Quota))
					}
					if provider == constant.ChannelTypeOpenAI {
						_, _ = io.WriteString(w, "data: [DONE]\n\n")
					}
					return
				}
				assert.Equal(t, chatPath, r.URL.Path)
				_, _ = io.WriteString(w, `data: {"choices":[{"index":0,"delta":{"content":"recovered"},"finish_reason":"stop"}],"usage":{"prompt_tokens":9,"completion_tokens":2,"total_tokens":11}}`+"\n\ndata: [DONE]\n\n")
			}))
			t.Cleanup(upstream.Close)
			for i := range common.RetryTimes + 1 {
				ch := model.Channel{
					Id: i + 1, Name: tc.name + strconv.Itoa(i), Type: provider, Key: "fixture",
					Status: common.ChannelStatusEnabled, Models: "gpt-4o", Group: "default",
					Priority: common.GetPointer(int64(2 - i)), BaseURL: &upstream.URL,
				}
				ch.SetSetting(dto.ChannelSettings{NoChargeEmptyFailure: tc.waive})
				require.NoError(t, db.Create(&ch).Error)
				require.NoError(t, ch.AddAbilities(db))
			}
			global.ChatCompletionsToResponsesPolicy = model_setting.ChatCompletionsToResponsesPolicy{Enabled: tc.convert, ChannelIDs: []int{1}, ModelPatterns: []string{"^gpt-4o$"}}
			path, format := chatPath, types.RelayFormatOpenAI
			body := `{"model":"gpt-4o","max_tokens":16,"stream":` + strconv.FormatBool(!tc.buffered) + `,"messages":[{"role":"user","content":"a short message for a quota check"}]}`
			switch tc.path {
			case claudePath:
				path, format = claudePath, types.RelayFormatClaude
			case responsesPath:
				path, format = responsesPath, types.RelayFormatOpenAIResponses
				body = `{"model":"gpt-4o","stream":true,"input":"a short message for a quota check"}`
			}
			engine := gin.New()
			engine.POST(path, middleware.TokenAuth(), middleware.Distribute(), func(c *gin.Context) {
				defer common.CleanupBodyStorage(c)
				c.Set(common.RequestIdKey, tc.name)
				Relay(c, format)
			})
			req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
			req.Header.Set("Authorization", "Bearer sk-"+token.Key)
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			engine.ServeHTTP(rec, req)
			stop()
			require.EqualValues(t, 1+common.RetryTimes, calls.Load(), rec.Body.String())
			assert.Positive(t, reserved.Load(), "the first upstream request must have an active reservation")
			if tc.waive && !tc.retry {
				require.Equal(t, http.StatusBadGateway, rec.Code, rec.Body.String())
				assert.Contains(t, rec.Header().Get("Content-Type"), "application/json")
				var failure dto.GeneralErrorResponse
				require.NoError(t, common.Unmarshal(rec.Body.Bytes(), &failure))
				assert.NotEmpty(t, failure.ToMessage())
				assert.NotContains(t, rec.Body.String(), "[DONE]")
				assert.NotContains(t, rec.Body.String(), `"usage"`)
			} else {
				require.Equal(t, http.StatusOK, rec.Code)
				assert.Equal(t, 1, strings.Count(rec.Body.String(), "data: [DONE]"))
				assert.True(t, strings.HasSuffix(strings.TrimSpace(rec.Body.String()), "data: [DONE]"))
				assert.NotContains(t, rec.Body.String(), `"error"`)
				if tc.retry {
					assert.Contains(t, rec.Body.String(), "recovered")
					assert.Equal(t, 1, strings.Count(rec.Body.String(), `"usage"`))
				}
			}
			var logs []model.Log
			require.NoError(t, db.Order("id").Find(&logs).Error)
			require.Len(t, logs, 1+common.RetryTimes)
			assert.Contains(t, logs[0].Other, `"empty_failure":true`)
			if tc.waive {
				assert.Equal(t, model.LogTypeError, logs[0].Type)
				assert.Zero(t, logs[0].Quota)
				assert.Contains(t, logs[0].Other, `"empty_response"`)
			}
			charged := 0
			if !tc.waive || tc.retry {
				bill := logs[len(logs)-1]
				assert.Equal(t, model.LogTypeConsume, bill.Type)
				assert.Positive(t, bill.Quota)
				assert.Equal(t, 1+common.RetryTimes, bill.ChannelId)
				if tc.retry {
					assert.Equal(t, 9, bill.PromptTokens)
					assert.Equal(t, 2, bill.CompletionTokens)
					assert.NotContains(t, bill.Other, `"empty_failure"`)
				} else {
					assert.EqualValues(t, reserved.Load(), bill.Quota)
					assert.Equal(t, bill.PromptTokens, bill.Quota)
					assert.Zero(t, bill.CompletionTokens)
				}
				charged = bill.Quota
			}
			// A terminal failure returns its reservation asynchronously.
			require.EventuallyWithT(t, func(check *assert.CollectT) {
				var account model.User
				var current model.Token
				require.NoError(check, db.First(&account, user.Id).Error)
				require.NoError(check, db.First(&current, token.Id).Error)
				assert.Equal(check, initial-charged, account.Quota)
				assert.Equal(check, initial-charged, current.RemainQuota)
				assert.Equal(check, charged, current.UsedQuota)
			}, 3*time.Second, 10*time.Millisecond)
			var events []model.StatsQualityEvent
			require.NoError(t, db.Where("request_id = ?", tc.name).Order("attempt").Find(&events).Error)
			require.Len(t, events, 2+common.RetryTimes)
			assert.Equal(t, "failure", events[1].Outcome)
			assert.Nil(t, events[1].TTFTMS)
			assert.Equal(t, common.RetryTimes, events[0].ChannelSwitches)
			assert.Equal(t, common.RetryTimes, events[0].Retries)
			if tc.retry {
				assert.Equal(t, "success", events[0].Outcome)
				assert.Equal(t, "success", events[2].Outcome)
				assert.EqualValues(t, 2, events[0].OutputTokens)
				assert.NotNil(t, events[0].TTFTMS)
			} else {
				assert.Equal(t, "failure", events[0].Outcome)
			}
		})
	}
}

func TestRelayKeepAliveDuringImagePreparation(t *testing.T) {
	settings := operation_setting.GetGeneralSetting()
	previousEnabled, previousInterval := settings.PingIntervalEnabled, settings.PingIntervalSeconds
	previousCount, previousMedia := constant.CountToken, constant.GetMediaToken
	fetchSettings := system_setting.GetFetchSetting()
	previousFetchSettings := *fetchSettings
	fetchSettings.AllowPrivateIp = true
	fetchSettings.AllowedPorts = []string{"1-65535"}
	settings.PingIntervalEnabled, settings.PingIntervalSeconds = true, 1
	constant.CountToken, constant.GetMediaToken = true, true
	t.Cleanup(func() {
		settings.PingIntervalEnabled, settings.PingIntervalSeconds = previousEnabled, previousInterval
		constant.CountToken, constant.GetMediaToken = previousCount, previousMedia
		*fetchSettings = previousFetchSettings
	})
	service.InitHttpClient()

	imageRequested := make(chan struct{})
	releaseImage := make(chan struct{})
	var releaseOnce sync.Once
	imageServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(imageRequested)
		<-releaseImage
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer imageServer.Close()
	engine := gin.New()
	engine.POST("/v1/messages", func(c *gin.Context) {
		common.SetContextKey(c, constant.ContextKeyOriginalModel, "claude-sonnet-4-20250514")
		Relay(c, types.RelayFormatClaude)
	})
	gateway := httptest.NewServer(engine)
	defer gateway.Close()
	defer releaseOnce.Do(func() { close(releaseImage) })

	body := `{"model":"claude-sonnet-4-20250514","max_tokens":16,"stream":true,"messages":[{"role":"user","content":[{"type":"image","source":{"type":"url","url":"` + imageServer.URL + `"}}]}]}`
	client := &http.Client{Timeout: 4 * time.Second}
	response, err := client.Post(gateway.URL+"/v1/messages", "application/json", strings.NewReader(body))
	require.NoError(t, err, "the gateway must send keepalive while its image download is blocked")
	defer response.Body.Close()
	require.Equal(t, http.StatusOK, response.StatusCode)
	require.Equal(t, "text/event-stream", response.Header.Get("Content-Type"))
	reader := bufio.NewReader(response.Body)
	for range 2 {
		line, readErr := reader.ReadString('\n')
		require.NoError(t, readErr)
		require.Equal(t, ": PING\n", line)
		line, readErr = reader.ReadString('\n')
		require.NoError(t, readErr)
		require.Equal(t, "\n", line)
	}
	select {
	case <-imageRequested:
	default:
		t.Fatal("the request never reached image preparation")
	}
	releaseOnce.Do(func() { close(releaseImage) })
	remaining, err := io.ReadAll(reader)
	require.NoError(t, err)
	require.Contains(t, string(remaining), "event: error\n")
	require.Contains(t, string(remaining), `"type":"error"`)
	require.Contains(t, string(remaining), "data: ")
}

func TestRelayKeepAliveAcrossUpstreamRetries(t *testing.T) {
	settings := operation_setting.GetGeneralSetting()
	previousEnabled, previousInterval := settings.PingIntervalEnabled, settings.PingIntervalSeconds
	settings.PingIntervalEnabled, settings.PingIntervalSeconds = true, 1
	t.Cleanup(func() {
		settings.PingIntervalEnabled, settings.PingIntervalSeconds = previousEnabled, previousInterval
	})
	service.InitHttpClient()
	var attempts atomic.Int32
	retryStarted, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if attempts.Add(1) == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		close(retryStarted)
		select {
		case <-release:
			_, _ = io.WriteString(w, "data: ok\n\n")
		case <-r.Context().Done():
		}
	}))
	defer upstream.Close()
	engine := gin.New()
	engine.POST("/v1/messages", func(c *gin.Context) {
		stop := helper.StartStreamKeepAlive(c, 10*time.Millisecond)
		defer stop()
		if !assert.NoError(t, http.NewResponseController(c.Writer).SetWriteDeadline(time.Now().Add(5*time.Second))) {
			return
		}
		info := &relaycommon.RelayInfo{IsStream: true, ChannelMeta: &relaycommon.ChannelMeta{}}
		for range 2 {
			request, err := http.NewRequestWithContext(c.Request.Context(), http.MethodPost, upstream.URL, strings.NewReader("{}"))
			if !assert.NoError(t, err) {
				return
			}
			response, err := channel.DoRequest(c, request, info)
			if !assert.NoError(t, err) {
				return
			}
			if response.StatusCode == http.StatusTooManyRequests {
				response.Body.Close()
				continue
			}
			_, _ = io.Copy(c.Writer, response.Body)
			response.Body.Close()
		}
	})
	gateway := httptest.NewServer(engine)
	defer gateway.Close()
	defer releaseOnce.Do(func() { close(release) })
	client := &http.Client{Timeout: 4 * time.Second}
	response, err := client.Post(gateway.URL+"/v1/messages", "application/json", strings.NewReader("{}"))
	require.NoError(t, err)
	defer response.Body.Close()
	select {
	case <-retryStarted:
	case <-time.After(time.Second):
		t.Fatal("the upstream retry did not start")
	}
	reader := bufio.NewReader(response.Body)
	for range 2 {
		line, readErr := reader.ReadString('\n')
		require.NoError(t, readErr)
		require.Equal(t, ": PING\n", line)
		line, readErr = reader.ReadString('\n')
		require.NoError(t, readErr)
		require.Equal(t, "\n", line)
	}
	releaseOnce.Do(func() { close(release) })
	body, err := io.ReadAll(reader)
	require.NoError(t, err)
	require.Contains(t, string(body), "data: ok\n\n")
	require.Equal(t, int32(2), attempts.Load())
}

func TestRelayKeepAlivePreservesValidationErrors(t *testing.T) {
	settings := operation_setting.GetGeneralSetting()
	previousEnabled := settings.PingIntervalEnabled
	settings.PingIntervalEnabled = true
	t.Cleanup(func() { settings.PingIntervalEnabled = previousEnabled })
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"claude-sonnet-4-20250514","stream":true}`))
	c.Request.Header.Set("Content-Type", "application/json")
	Relay(c, types.RelayFormatClaude)
	require.Equal(t, http.StatusBadRequest, recorder.Code)
	require.Contains(t, recorder.Header().Get("Content-Type"), "application/json")
	require.NotContains(t, recorder.Body.String(), ": PING")
}

func TestStreamKeepAlivePreservesFastHTTPFailures(t *testing.T) {
	settings := operation_setting.GetGeneralSetting()
	previousEnabled, previousInterval := settings.PingIntervalEnabled, settings.PingIntervalSeconds
	settings.PingIntervalEnabled, settings.PingIntervalSeconds = true, 60
	t.Cleanup(func() {
		settings.PingIntervalEnabled, settings.PingIntervalSeconds = previousEnabled, previousInterval
	})
	service.InitHttpClient()
	for _, status := range []int{http.StatusUnauthorized, http.StatusPaymentRequired, http.StatusForbidden, http.StatusTooManyRequests} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(status)
				_, _ = io.WriteString(w, `{"error":"request rejected"}`)
			}))
			defer upstream.Close()
			engine := gin.New()
			engine.POST("/v1/messages", func(c *gin.Context) {
				stop := helper.StartStreamKeepAlive(c, time.Minute)
				defer stop()
				request, err := http.NewRequestWithContext(c.Request.Context(), http.MethodPost, upstream.URL, strings.NewReader("{}"))
				if !assert.NoError(t, err) {
					return
				}
				info := &relaycommon.RelayInfo{IsStream: true, ChannelMeta: &relaycommon.ChannelMeta{}}
				response, err := channel.DoRequest(c, request, info)
				if !assert.NoError(t, err) {
					return
				}
				defer response.Body.Close()
				body, err := io.ReadAll(response.Body)
				if assert.NoError(t, err) {
					c.Header("Content-Type", "application/json")
					c.Data(response.StatusCode, "application/json", body)
				}
			})
			gateway := httptest.NewServer(engine)
			defer gateway.Close()
			client := &http.Client{Timeout: 4 * time.Second}
			response, err := client.Post(gateway.URL+"/v1/messages", "application/json", strings.NewReader("{}"))
			require.NoError(t, err)
			defer response.Body.Close()
			body, err := io.ReadAll(response.Body)
			require.NoError(t, err)
			require.Equal(t, status, response.StatusCode)
			require.Equal(t, "application/json", response.Header.Get("Content-Type"))
			require.JSONEq(t, `{"error":"request rejected"}`, string(body))
		})
	}
}

func TestRelayKeepAliveHonorsStreamSettings(t *testing.T) {
	settings := operation_setting.GetGeneralSetting()
	previousEnabled := settings.PingIntervalEnabled
	previousCount, previousMedia, previousNonStreamMedia := constant.CountToken, constant.GetMediaToken, constant.GetMediaTokenNotStream
	constant.CountToken, constant.GetMediaToken, constant.GetMediaTokenNotStream = true, true, true
	t.Cleanup(func() {
		settings.PingIntervalEnabled = previousEnabled
		constant.CountToken, constant.GetMediaToken, constant.GetMediaTokenNotStream = previousCount, previousMedia, previousNonStreamMedia
	})
	for _, test := range []struct {
		name    string
		enabled bool
		stream  bool
	}{
		{name: "ping disabled", enabled: false, stream: true},
		{name: "non-streaming", enabled: true, stream: false},
		{name: "fast streaming failure", enabled: true, stream: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			settings.PingIntervalEnabled = test.enabled
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			body := `{"model":"claude-sonnet-4-20250514","max_tokens":16,"stream":` + strconv.FormatBool(test.stream) + `,"messages":[{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"!"}}]}]}`
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
			c.Request.Header.Set("Content-Type", "application/json")
			common.SetContextKey(c, constant.ContextKeyOriginalModel, "claude-sonnet-4-20250514")
			Relay(c, types.RelayFormatClaude)
			require.Equal(t, http.StatusInternalServerError, recorder.Code)
			require.Contains(t, recorder.Header().Get("Content-Type"), "application/json")
			require.NotContains(t, recorder.Body.String(), ": PING")
			var response map[string]any
			require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
			require.Equal(t, "error", response["type"])
		})
	}
}

func TestRelayStreamErrorAfterKeepAlive(t *testing.T) {
	for _, format := range []types.RelayFormat{types.RelayFormatClaude, types.RelayFormatOpenAI} {
		t.Run(string(format), func(t *testing.T) {
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequest(http.MethodPost, "/stream", nil)
			helper.SetEventStreamHeaders(c)
			require.NoError(t, helper.PingData(c))
			common.SetContextKey(c, constant.ContextKeyChannelBaseUrl, "https://provider.example")
			common.SetContextKey(c, constant.ContextKeyUpstreamRequestOrigin, "https://provider.example")
			apiError := types.NewErrorWithStatusCode(errors.New("upstream rejected input at https://provider.example/v1/messages"), types.ErrorCodeBadResponseStatusCode, http.StatusBadRequest)
			helper.StreamErrorData(c, format, apiError)
			require.Equal(t, http.StatusOK, recorder.Code)
			require.Equal(t, "text/event-stream", recorder.Header().Get("Content-Type"))
			require.Contains(t, recorder.Body.String(), "upstream rejected input")
			require.NotContains(t, recorder.Body.String(), "provider.example")
			status, ok := common.GetContextKeyType[*relaycommon.StreamStatus](c, constant.ContextKeyResponseStreamStatus)
			require.True(t, ok)
			require.True(t, status.ResponseFailed(), "stream errors must not consume the successful-request rate limit")
			require.Equal(t, http.StatusBadRequest, status.OutcomeSnapshot().ErrorStatus)
			if format == types.RelayFormatClaude {
				require.Contains(t, recorder.Body.String(), "event: error\n")
			} else {
				require.Contains(t, recorder.Body.String(), "data: [DONE]")
			}
		})
	}
}

func TestStreamKeepAliveCancellation(t *testing.T) {
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	requestContext, cancel := context.WithCancel(context.Background())
	defer cancel()
	c.Request = httptest.NewRequest(http.MethodPost, "/stream", nil).WithContext(requestContext)
	stop := helper.StartStreamKeepAlive(c, time.Hour)
	cancel()
	stopped := make(chan struct{})
	go func() {
		stop()
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("keepalive did not stop after client cancellation")
	}
	_, err := c.Writer.WriteString("data: done\n\n")
	require.NoError(t, err)
	require.True(t, strings.HasSuffix(recorder.Body.String(), "data: done\n\n"))
}
