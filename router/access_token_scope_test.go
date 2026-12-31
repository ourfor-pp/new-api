package router

import (
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/service/authz"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// accessTokenExemptRoutes are /api routes that never reach dashboard
// authentication, so a personal access token has no rule to satisfy there.
var accessTokenExemptRoutes = []string{
	// Anonymous pages and setup.
	"GET /api/setup",
	"POST /api/setup",
	"GET /api/status",
	"GET /api/uptime/status",
	"GET /api/notice",
	"GET /api/user-agreement",
	"GET /api/privacy-policy",
	"GET /api/about",
	"GET /api/home_page_content",
	"GET /api/ratio_config",
	"GET /api/user/groups",

	// Anonymous account entry points.
	"GET /api/verification",
	"GET /api/reset_password",
	"POST /api/user/reset",
	"POST /api/user/register",
	"GET /api/user/login/encryption-key",
	"POST /api/user/login",
	"POST /api/user/login/2fa",
	"POST /api/user/login/verify",
	"POST /api/user/login/passkey/begin",
	"POST /api/user/login/passkey/finish",
	"POST /api/user/passkey/login/begin",
	"POST /api/user/passkey/login/finish",
	"GET /api/oauth/wechat",
	"GET /api/oauth/telegram/login",
	"GET /api/oauth/telegram/bind/:flow_token",

	// Browser session cookie endpoints.
	"POST /api/user/auth/refresh",
	"POST /api/user/auth/logout",

	// Payment callbacks.
	"POST /api/stripe/webhook",
	"POST /api/creem/webhook",
	"POST /api/waffo/webhook",
	"POST /api/waffo-pancake/webhook/:env",
	"GET /api/user/epay/notify",
	"POST /api/user/epay/notify",
	"GET /api/subscription/epay/notify",
	"POST /api/subscription/epay/notify",
	"GET /api/subscription/epay/return",
	"POST /api/subscription/epay/return",

	// API key authentication (TokenAuthReadOnly).
	"GET /api/usage/token/",
	"GET /api/log/token",
}

// accessTokenHelperRoutes are declared through handlePermissionRoute outside
// channelPermissionRoutes.
var accessTokenHelperRoutes = map[string]authz.Permission{
	"GET /api/task_plugin_options": authz.TaskPluginBind,
	"GET /api/audit":               authz.AuditRead,
}

func newAccessTokenScopeTestEngine(t *testing.T) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	engine := gin.New()
	// A permission route that is also in the static table panics here.
	require.NotPanics(t, func() {
		SetApiRouter(engine)
		SetDashboardRouter(engine)
		SetRelayRouter(engine)
		SetTaskPluginProtocolRouter(engine)
		SetVideoRouter(engine)
		SetTaskRouter(engine)
	})
	return engine
}

func TestAccessTokenRouteRulesCoverEveryDashboardRoute(t *testing.T) {
	engine := newAccessTokenScopeTestEngine(t)
	exempt := map[string]bool{}
	for _, key := range accessTokenExemptRoutes {
		exempt[key] = true
	}
	registered := map[string]bool{}
	panel := map[string]bool{}
	for _, route := range engine.Routes() {
		if !strings.HasPrefix(route.Path, "/api/") && !strings.HasPrefix(route.Path, "/pg/") {
			continue
		}
		key := route.Method + " " + route.Path
		registered[key] = true
		if !exempt[key] {
			panel[key] = true
		}
	}
	for _, key := range accessTokenExemptRoutes {
		assert.True(t, registered[key], "exempt route %s is no longer registered", key)
	}

	declared := map[string]int{}
	for _, key := range middleware.AccessTokenRouteRuleKeys() {
		declared[key]++
	}
	for key := range panel {
		assert.Equal(t, 1, declared[key], "panel route %s must be declared exactly once", key)
	}
	for key := range declared {
		assert.True(t, panel[key], "declared route %s is not a registered panel route", key)
	}

	permissionRoutes := map[string]authz.Permission{}
	for _, route := range channelPermissionRoutes {
		permissionRoutes[route.method+" "+joinPaths("/api/channel", route.path)] = route.permission
	}
	for key, permission := range accessTokenHelperRoutes {
		permissionRoutes[key] = permission
	}
	for key, permission := range permissionRoutes {
		rule, ok := middleware.AccessTokenRouteRule(key)
		require.True(t, ok, key)
		assert.Equal(t, "scope", rule.Kind(), key)
		assert.Equal(t, service.AccessTokenScopeOf(permission), rule.Scope(), key)
	}
}

func TestDashboardPerfMetricsRequiresAdminReadAccess(t *testing.T) {
	setupRelayRouterTestDB(t)
	require.NoError(t, model.DB.AutoMigrate(&model.UserAccessToken{}, &model.AuditLog{}, &model.PerfMetric{}))
	engine := gin.New()
	SetApiRouter(engine)
	for _, tc := range []struct {
		name, scope string
		role, want  int
	}{
		{"guest", "", 0, http.StatusUnauthorized},
		{"member", "log:read", common.RoleCommonUser, http.StatusForbidden},
		{"admin-profile", "profile:read", common.RoleAdminUser, http.StatusForbidden},
		{"admin-log", "log:read", common.RoleAdminUser, http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/api/data/perf-metrics/summary", nil)
			if tc.role != 0 {
				user := model.User{Username: tc.name, AffCode: tc.name, Role: tc.role, Group: "default", Status: common.UserStatusEnabled}
				require.NoError(t, model.DB.Create(&user).Error)
				suffix, err := common.GenerateRandomCharsKey(43)
				require.NoError(t, err)
				raw := model.AccessTokenPrefix + suffix
				token := model.UserAccessToken{Name: tc.name, TokenHash: model.AccessTokenFingerprint(raw), TokenHint: model.AccessTokenHint(raw)}
				require.NoError(t, token.SetScopes([]string{tc.scope}))
				require.NoError(t, model.CreateUserAccessToken(user.Id, &token, service.AccessTokenMaxPerUser))
				req.Header.Set("Authorization", "Bearer "+raw)
			}
			recorder := httptest.NewRecorder()
			engine.ServeHTTP(recorder, req)
			assert.Equal(t, tc.want, recorder.Code)
			assert.Contains(t, recorder.Header().Get("Cache-Control"), "no-store")
		})
	}
}

func TestAccessTokenCatalogCoversEveryPermission(t *testing.T) {
	catalog := service.AccessTokenCatalog(1, common.RoleRootUser)
	scopes := map[string]bool{}
	resources := map[string]int{}
	for _, group := range catalog {
		for _, resource := range group.Resources {
			resources[resource.Resource]++
			for _, action := range resource.Actions {
				scopes[resource.Resource+":"+action.Action] = true
			}
		}
	}
	for _, permission := range authz.AllPermissions() {
		assert.True(t, scopes[service.AccessTokenScopeOf(permission)], "root catalog lacks %s", service.AccessTokenScopeOf(permission))
	}
	for resource, count := range resources {
		assert.Equal(t, 1, count, "resource %s appears in more than one catalog entry", resource)
	}
}

func TestAccessTokenVerificationScopesAreAllListed(t *testing.T) {
	files, err := filepath.Glob("../service/*.go")
	require.NoError(t, err)
	fileSet := token.NewFileSet()
	var scopes []string
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		parsed, err := parser.ParseFile(fileSet, file, nil, 0)
		require.NoError(t, err)
		for _, declaration := range parsed.Decls {
			general, ok := declaration.(*ast.GenDecl)
			if !ok || general.Tok != token.CONST {
				continue
			}
			for _, spec := range general.Specs {
				value := spec.(*ast.ValueSpec)
				for i, name := range value.Names {
					if !strings.HasPrefix(name.Name, "VerificationScope") || i >= len(value.Values) {
						continue
					}
					literal, ok := value.Values[i].(*ast.BasicLit)
					require.True(t, ok, name.Name)
					scope, err := strconv.Unquote(literal.Value)
					require.NoError(t, err)
					scopes = append(scopes, scope)
				}
			}
		}
	}
	require.NotEmpty(t, scopes)
	for _, scope := range scopes {
		_, listed := service.AccessTokenVerificationScope(scope)
		assert.True(t, listed, "verification scope %s has no access token rule", scope)
	}
}

func TestStatisticsRouteScopesAndCoverage(t *testing.T) {
	setupRelayRouterTestDB(t)
	require.NoError(t, model.DB.AutoMigrate(&model.UserAccessToken{}, &model.AuditLog{}, &model.Log{}, &model.TokenCredit{}))
	oldLimit, oldConsume := common.SearchRateLimitEnable, common.LogConsumeEnabled
	common.SearchRateLimitEnable, common.LogConsumeEnabled = false, true
	t.Cleanup(func() { common.SearchRateLimitEnable, common.LogConsumeEnabled = oldLimit, oldConsume })
	engine := gin.New()
	SetApiRouter(engine)
	newActor := func(name string, role int, scopes ...string) (int, string) {
		t.Helper()
		u := model.User{Username: name, AffCode: name, Role: role, Group: "default", Status: common.UserStatusEnabled}
		require.NoError(t, model.DB.Create(&u).Error)
		suffix, err := common.GenerateRandomCharsKey(43)
		require.NoError(t, err)
		raw := model.AccessTokenPrefix + suffix
		pat := model.UserAccessToken{Name: name, TokenHash: model.AccessTokenFingerprint(raw), TokenHint: model.AccessTokenHint(raw)}
		require.NoError(t, pat.SetScopes(scopes))
		require.NoError(t, model.CreateUserAccessToken(u.Id, &pat, service.AccessTokenMaxPerUser))
		return u.Id, raw
	}
	alice, own := newActor("stat1", common.RoleCommonUser, "usage:read")
	bob, admin := newActor("stat2", common.RoleRootUser, "log:read", "usage:read", "channel:read", "token_credit:read", "api_key:read")
	_, profile := newActor("stat3", common.RoleRootUser, "profile:read")
	operator, token := newActor("stat4", common.RoleRootUser, "token_usage:read")
	_, site := newActor("stat5", common.RoleCommonUser, "log:read")
	require.NoError(t, model.DB.Create(&[]model.Log{
		{Type: model.LogTypeConsume, CreatedAt: 1000, UserId: alice, TokenId: 10, ChannelId: 5, Quota: 14, RequestId: "a"},
		{Type: model.LogTypeConsume, CreatedAt: 1010, UserId: bob, TokenId: 20, ChannelId: 6, Quota: 200, RequestId: "b"},
		{Type: model.LogTypeConsume, CreatedAt: 1010, UserId: operator, TokenId: 30, ChannelId: 7, Quota: 12, RequestId: "managed"},
		{Type: model.LogTypeRefund, CreatedAt: 1010, UserId: alice, TokenId: 10, Quota: 7},
		{Type: model.LogTypeConsume, CreatedAt: 1020, UserId: alice, TokenId: 10, Quota: 1100},
	}).Error)
	call := func(key, path, body string, want int) string {
		t.Helper()
		method := http.MethodPost
		if body == "" {
			method = http.MethodGet
		}
		req := httptest.NewRequest(method, "/api/stats/v1/"+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, req)
		require.Equal(t, want, w.Code, w.Body.String())
		assert.Contains(t, w.Header().Get("Cache-Control"), "no-store")
		return w.Body.String()
	}
	const span = `"range":{"start":1000,"end":1020}`
	const usage = `{` + span + `,"queries":[{"id":"usage","dataset":"consumption","metrics":["quota","consumption_count"]}]}`
	const all = `{"scope":"all",` + span + `,"queries":[{"id":"usage","dataset":"consumption","metrics":["quota","consumption_count"]}]}`
	call("", "capabilities", "", 401)
	call(profile, "query", usage, 403)
	call(site, "query", all, 403)
	call(own, "query", all, 403)
	// Filter limits are global. Only permitted fields should appear in
	// a dataset's available dimensions, filters and activity entities.
	for _, tc := range []struct {
		key, path string
		channel   bool
	}{
		{own, "capabilities", false},
		{admin, "capabilities?scope=all", true},
	} {
		var envelope struct {
			Data struct {
				Datasets map[string]struct {
					Dimensions []string `json:"dimensions"`
					Filters    []string `json:"filters"`
					Entities   []string `json:"activity_entities"`
				} `json:"datasets"`
			} `json:"data"`
		}
		require.NoError(t, common.UnmarshalJsonStr(call(tc.key, tc.path, "", 200), &envelope))
		require.Contains(t, envelope.Data.Datasets, "consumption")
		for name, fields := range envelope.Data.Datasets {
			if name == "adjustment" {
				continue
			}
			assert.Equal(t, tc.channel, slices.Contains(fields.Dimensions, "channel_id"), name)
			assert.Equal(t, tc.channel, slices.Contains(fields.Filters, "channel_ids"), name)
			if name == "consumption" {
				assert.Equal(t, tc.channel, slices.Contains(fields.Entities, "channel"))
			}
		}
	}
	assert.Contains(t, call(own, "query", usage, 200), `"quota":"14"`)
	assert.Contains(t, call(admin, "query", all, 200), `"quota":"226"`)
	assert.Contains(t, call(admin, "query", usage, 200), `"quota":"200"`)
	call(own, "query", strings.Replace(usage, `"metrics"`, `"group_by":["channel_id"],"metrics"`, 1), 403)
	call(own, "query", strings.Replace(usage, `"metrics"`, `"filters":{"user_ids":[`+strconv.Itoa(bob)+`]},"metrics"`, 1), 403)
	call(own, "query", strings.Replace(usage, `"metrics"`, `"filters":{"token_id":[10]},"metrics"`, 1), 400)
	call(own, "query", strings.Replace(usage, `"metrics"`, `"filters":{"token_ids":[]},"metrics"`, 1), 400)
	call(own, "query", usage+" {}", 400)
	call(own, "query", strings.Repeat(" ", 66000)+usage, 413)
	call(own, "query", `{`+span+`,"queries":[{"id":"adj","dataset":"adjustment","metrics":["quota_delta"]}]}`, 403)
	call(own, "query", `{`+span+`,"queries":[{"id":"a","dataset":"refund","metrics":["refund_count"]},{"id":"a","dataset":"errors","metrics":["error_count"]}]}`, 400)
	assert.NotContains(t, call(admin, "capabilities?scope=all", "", 200), `"adjustment"`)
	assert.Contains(t, call(admin, "capabilities", "", 200), `"adjustment"`)
	call(admin, "query", `{"scope":"all",`+span+`,"queries":[{"id":"adj","dataset":"adjustment","metrics":["quota_delta"]}]}`, 403)
	call(admin, "activity", `{"scope":"all",`+span+`,"mode":"inactive","entity":"token"}`, 403)
	call(own, "activity", `{`+span+`,"mode":"inactive","entity":"token"}`, 403)
	assert.Contains(t, call(own, "activity", `{`+span+`,"mode":"recent_distinct","entity":"token","include_last_event":true}`, 200), `"request_id":"a"`)
	assert.NotContains(t, call(own, "events", `{`+span+`,"dataset":"consumption"}`, 200), "channel_id")
	call(token, "events", `{`+span+`,"scope":"token","dataset":"consumption"}`, 403)
	call(token, "query", usage, 403)
	managed := strings.Replace(usage, `"range"`, `"scope":"token","range"`, 1)
	call(token, "query", managed, 403)
	assert.Contains(t, call(token, "query", strings.Replace(managed, `"metrics"`, `"filters":{"token_ids":[10,30]},"metrics"`, 1), 200), `"quota":"12"`)
	common.LogConsumeEnabled = false
	assert.Contains(t, call(own, "query", usage, 503), "stats_not_ready")
}
