package controller

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

func CreateTokenProvision(c *gin.Context) { addToken(c, true) }

func GetTokenProvision(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	receipt, err := model.GetTokenProvision(c.Request.Context(), c.GetInt("id"), c.Param("operation_id"))
	if err != nil {
		writeTokenProvisionError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "data": receipt})
}

func GetTokenSnapshots(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 16384)
	var input struct {
		IDs []int `json:"token_ids"`
	}
	if err := common.DecodeJson(c.Request.Body, &input); err != nil {
		writeTokenUsageError(c, model.ErrTokenUsageInvalid)
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 10*time.Second)
	defer cancel()
	result, err := model.ReadTokenSnapshots(ctx, c.GetInt("id"), input.IDs)
	if err != nil {
		writeTokenUsageError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "data": result})
}

func GetManagerUsageSummary(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 4096)
	var input struct {
		Start      int64 `json:"start_timestamp"`
		End        int64 `json:"end_timestamp"`
		SevenStart int64 `json:"seven_day_start"`
		Bucket     int   `json:"bucket_seconds"`
	}
	if err := common.DecodeJson(c.Request.Body, &input); err != nil {
		writeTokenUsageError(c, model.ErrTokenUsageInvalid)
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 10*time.Second)
	defer cancel()
	result, err := model.ReadManagerUsageSummary(ctx, c.GetInt("id"), input.Start, input.End, input.SevenStart, input.Bucket, time.Now())
	if err != nil {
		writeTokenUsageError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "data": result})
}

func GetManagerCostBreakdown(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 4096)
	var input struct {
		Start  int64 `json:"start_timestamp"`
		End    int64 `json:"end_timestamp"`
		Bucket int   `json:"bucket_seconds"`
	}
	if err := common.DecodeJson(c.Request.Body, &input); err != nil {
		writeTokenUsageError(c, model.ErrTokenUsageInvalid)
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 15*time.Second)
	defer cancel()
	result, err := model.ReadManagerCostBreakdown(ctx, c.GetInt("id"), c.GetInt("role"), input.Start, input.End, input.Bucket, time.Now())
	if errors.Is(err, model.ErrCostRangeTooLarge) {
		c.JSON(http.StatusRequestEntityTooLarge, gin.H{"success": false, "code": "cost_range_too_large"})
		return
	}
	if err != nil {
		writeTokenUsageError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "data": result})
}

func getTokenUsageHistory(c *gin.Context, id int) (any, error) {
	page, pageSize := 1, 20
	var err error
	if value, exists := c.GetQuery("page"); exists {
		page, err = strconv.Atoi(value)
	}
	if err != nil {
		return nil, model.ErrTokenUsageInvalid
	}
	if value, exists := c.GetQuery("page_size"); exists {
		pageSize, err = strconv.Atoi(value)
	}
	if err != nil {
		return nil, model.ErrTokenUsageInvalid
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 10*time.Second)
	defer cancel()
	return model.ReadTokenUsageHistory(ctx, c.GetInt("id"), id, page, pageSize, c.Query("snapshot"), time.Now())
}

func writeTokenProvisionError(c *gin.Context, err error) {
	status, message := http.StatusServiceUnavailable, "创建结果暂未确认，请按原编号重试"
	switch {
	case errors.Is(err, model.ErrTokenProvisionLimit):
		status, message = http.StatusConflict, "令牌数量已达上限"
	case errors.Is(err, model.ErrTokenCreditInvalid):
		status, message = http.StatusBadRequest, "创建令牌参数无效"
	case errors.Is(err, model.ErrTokenCreditConflict):
		status, message = http.StatusConflict, "创建编号已绑定其他请求"
	case errors.Is(err, gorm.ErrRecordNotFound):
		status, message = http.StatusNotFound, "创建目标或记录不存在"
	}
	c.JSON(status, gin.H{"success": false, "message": message})
}
