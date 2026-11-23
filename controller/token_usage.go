package controller

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

// 只向 Manager 返回令牌消费白名单，不返回密钥、渠道、IP 或日志正文。
func GetTokenUsageSection(c *gin.Context) {
	c.Header("X-Token-Usage-Version", "1")
	c.Header("Cache-Control", "no-store")
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil || id <= 0 {
		writeTokenUsageError(c, model.ErrTokenUsageInvalid)
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 10*time.Second)
	defer cancel()
	var data any
	switch c.Param("section") {
	case "history":
		data, err = getTokenUsageHistory(c, id)
	case "overview":
		data, err = model.ReadTokenUsageOverview(ctx, c.GetInt("id"), id)
	case "daily":
		days := 30
		if value, exists := c.GetQuery("days"); exists {
			days, err = strconv.Atoi(value)
		}
		if err == nil {
			data, err = model.ReadTokenUsageDaily(ctx, c.GetInt("id"), id, days, time.Now())
		}
	case "logs":
		limit := 200
		if value, exists := c.GetQuery("limit"); exists {
			limit, err = strconv.Atoi(value)
		}
		if err == nil {
			data, err = model.ReadTokenUsageLogs(ctx, c.GetInt("id"), id, limit, time.Now())
		}
	default:
		err = model.ErrTokenUsageInvalid
	}
	if err != nil {
		var invalidNumber *strconv.NumError
		if errors.As(err, &invalidNumber) {
			err = model.ErrTokenUsageInvalid
		}
		writeTokenUsageError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "message": "", "data": data})
}
func writeTokenUsageError(c *gin.Context, err error) {
	status, message := http.StatusServiceUnavailable, "积分统计暂不可用"
	switch {
	case errors.Is(err, model.ErrTokenUsageInvalid):
		status, message = http.StatusBadRequest, "积分统计参数无效"
	case errors.Is(err, gorm.ErrRecordNotFound):
		status, message = http.StatusNotFound, "令牌不存在"
	case errors.Is(err, model.ErrTokenUsageLogsDisabled):
		message = "消费日志未开启，统计暂不可用"
	case errors.Is(err, model.ErrTokenUsageUnsupported):
		status, message = http.StatusNotImplemented, "当前日志存储不支持稳定消费明细"
	}
	c.JSON(status, gin.H{"success": false, "message": message})
}
