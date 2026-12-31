package controller

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service/authz"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/gin-gonic/gin"
)

const statsBodyLimit = 64 << 10
const statsResponseLimit = 4 << 20

var statsSlots = make(chan struct{}, 2)
var statsActors sync.Map
var errStatsBusy = errors.New("rate_limited")

func statsAccess(c *gin.Context, scope string) (model.StatsAccess, error) {
	actor, role := c.GetInt("id"), c.GetInt("role")
	a := model.StatsAccess{Actor: actor, Owner: actor, Admin: role >= common.RoleAdminUser, MaxRange: 366 * 86400}
	if actor <= 0 {
		return a, model.ErrStatsForbidden
	}
	if !a.Admin {
		a.MaxRange = min(a.MaxRange, operation_setting.GetLogSetting().MaxRangeSeconds())
	}
	switch scope {
	case "self":
		if !middleware.DashboardScopeGranted(c, "usage:read") {
			return a, model.ErrStatsForbidden
		}
	case "all":
		if !a.Admin || !middleware.DashboardScopeGranted(c, "log:read") {
			return a, model.ErrStatsForbidden
		}
		a.Owner = 0
	case "token":
		if !middleware.DashboardScopeGranted(c, "token_usage:read") || !authz.Can(actor, role, authz.TokenUsageRead) {
			return a, model.ErrStatsForbidden
		}
	default:
		return a, model.ErrStatsInvalid
	}
	a.Channel = middleware.DashboardScopeGranted(c, "channel:read") && authz.Can(actor, role, authz.ChannelRead)
	// A site-wide log grant does not grant access to other users' token
	// inventories or credit ledgers. These are separate account resources.
	a.Inventory = scope == "self" && middleware.DashboardScopeGranted(c, "api_key:read")
	a.Credit = scope == "self" && middleware.DashboardScopeGranted(c, "token_credit:read") && authz.Can(actor, role, authz.TokenCreditRead)
	return a, nil
}

func statsError(c *gin.Context, err error) {
	status, code, message := http.StatusBadRequest, "invalid_query", "Invalid parameters"
	switch {
	case errors.Is(err, errStatsBusy):
		status, code, message = http.StatusTooManyRequests, errStatsBusy.Error(), "Too many requests"
		c.Header("Retry-After", "1")
	case errors.Is(err, model.ErrStatsForbidden):
		status, code, message = http.StatusForbidden, model.ErrStatsForbidden.Error(), "Unauthorized, insufficient privileges"
	case errors.Is(err, model.ErrStatsCursor):
		status, code = http.StatusConflict, model.ErrStatsCursor.Error()
	case errors.Is(err, model.ErrStatsNotReady):
		status, code, message = http.StatusServiceUnavailable, model.ErrStatsNotReady.Error(), "Failed to query statistics"
		c.Header("Retry-After", "5")
	case errors.Is(err, model.ErrStatsCoverage):
		status, code, message = http.StatusUnprocessableEntity, model.ErrStatsCoverage.Error(), "Failed to query statistics"
	case errors.Is(err, model.ErrStatsTooLarge):
		status, code = http.StatusRequestEntityTooLarge, model.ErrStatsTooLarge.Error()
	case errors.Is(err, model.ErrStatsComplex):
		status, code = http.StatusUnprocessableEntity, model.ErrStatsComplex.Error()
	case errors.Is(err, model.ErrStatsUnsupported):
		status, code = http.StatusUnprocessableEntity, model.ErrStatsUnsupported.Error()
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		status, code, message = http.StatusGatewayTimeout, "query_timeout", "Failed to query statistics"
	case !errors.Is(err, model.ErrStatsInvalid):
		status, code, message = http.StatusInternalServerError, "query_failed", "Failed to query statistics"
	}
	common.ApiErrorStatus(c, status, common.NewMessage(message), gin.H{"code": code})
}

func statsBody(c *gin.Context, v any) bool {
	r := http.MaxBytesReader(c.Writer, c.Request.Body, statsBodyLimit)
	if err := common.DecodeStrictJsonBody(r, v); err != nil {
		var large *http.MaxBytesError
		if errors.As(err, &large) || c.Request.ContentLength > statsBodyLimit {
			common.ApiErrorStatus(c, http.StatusRequestEntityTooLarge, common.NewMessage("Invalid parameters"), gin.H{"code": "request_too_large"})
		} else {
			statsError(c, model.ErrStatsInvalid)
		}
		return false
	}
	return true
}

type statsOperation func(context.Context, model.StatsAccess, string) (any, error)

func serveStats(c *gin.Context, scope string, run statsOperation) {
	if scope == "" {
		scope = "self"
	}
	access, err := statsAccess(c, scope)
	if err != nil {
		statsError(c, err)
		return
	}
	body, err := prepareStatsResponse(c.Request.Context(), access, scope, run)
	if err != nil {
		statsError(c, err)
		return
	}
	c.Data(http.StatusOK, "application/json; charset=utf-8", body)
}

// Retain query slots through serialization. Release them before any
// potentially blocking writes to a slow client.
func prepareStatsResponse(parent context.Context, access model.StatsAccess, scope string, run statsOperation) ([]byte, error) {
	if _, exists := statsActors.LoadOrStore(access.Actor, true); exists {
		return nil, errStatsBusy
	}
	defer statsActors.Delete(access.Actor)
	select {
	case statsSlots <- struct{}{}:
		defer func() { <-statsSlots }()
	default:
		return nil, errStatsBusy
	}
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()
	result, err := run(ctx, access, scope)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, err
	}
	body, err := common.Marshal(gin.H{"success": true, "data": result})
	if err != nil {
		return nil, err
	}
	if len(body) > statsResponseLimit {
		return nil, model.ErrStatsTooLarge
	}
	return body, ctx.Err()
}

func GetStatsCapabilities(c *gin.Context) {
	serveStats(c, c.Query("scope"), model.StatsCapabilities)
}

func QueryStats(c *gin.Context) {
	var req model.StatsRequest
	if !statsBody(c, &req) {
		return
	}
	serveStats(c, req.Scope, func(ctx context.Context, a model.StatsAccess, scope string) (any, error) {
		req.Scope = scope
		return model.QueryStats(ctx, a, req)
	})
}

func QueryStatsActivity(c *gin.Context) {
	var req struct {
		Scope    string `json:"scope"`
		Timezone string `json:"timezone"`
		model.StatsQuery
	}
	if !statsBody(c, &req) {
		return
	}
	if req.Mode == "" || req.ID != "" || req.Dataset != "" && req.Dataset != "consumption" {
		statsError(c, model.ErrStatsInvalid)
		return
	}
	req.Dataset, req.ID = "consumption", "activity"
	serveStats(c, req.Scope, func(ctx context.Context, a model.StatsAccess, scope string) (any, error) {
		response, err := model.QueryStats(ctx, a, model.StatsRequest{Scope: scope, Timezone: req.Timezone, Queries: []model.StatsQuery{req.StatsQuery}})
		if err != nil {
			return nil, err
		}
		result := response["results"].(map[string]any)["activity"].(map[string]any)
		result["scope"], result["timezone"], result["observed_at"] = scope, response["timezone"], response["observed_at"]
		return result, nil
	})
}

func QueryStatsEvents(c *gin.Context) {
	var req model.StatsEventRequest
	if !statsBody(c, &req) {
		return
	}
	serveStats(c, req.Scope, func(ctx context.Context, a model.StatsAccess, scope string) (any, error) {
		if scope == "token" {
			return nil, model.ErrStatsForbidden
		}
		req.Scope = scope
		return model.StatsEvents(ctx, a, req)
	})
}
