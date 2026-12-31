package controller

import (
	"errors"
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"net/http"
	"strconv"
)

func CreateTokenCredit(c *gin.Context) { createTokenQuotaChange(c, false) }
func AdjustTokenQuota(c *gin.Context)  { createTokenQuotaChange(c, true) }
func createTokenQuotaChange(c *gin.Context, administrative bool) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil || id <= 0 {
		writeTokenCreditError(c, model.ErrTokenCreditInvalid)
		return
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 4096)
	var input struct {
		model.TokenCreditInput
		MinimumRemaining string `json:"minimum_remaining"`
	}
	if err = common.DecodeJson(c.Request.Body, &input); err != nil {
		writeTokenCreditError(c, model.ErrTokenCreditInvalid)
		return
	}
	var op model.TokenCredit
	var created bool
	if administrative {
		minimum, e := strconv.ParseInt(input.MinimumRemaining, 10, 64)
		if e != nil || strconv.FormatInt(minimum, 10) != input.MinimumRemaining {
			writeTokenCreditError(c, model.ErrTokenCreditInvalid)
			return
		}
		op, created, err = model.AdjustTokenQuota(c.Request.Context(), c.GetInt("id"), id, input.TokenCreditInput, minimum)
	} else {
		op, created, err = model.CreateTokenCredit(c.Request.Context(), c.GetInt("id"), id, input.TokenCreditInput)
	}
	if err != nil {
		writeTokenCreditError(c, err)
		return
	}
	params := tokenAuditParams(c)
	params["operation_id"] = op.OperationID
	params["quota_delta"] = op.QuotaDelta
	common.SetContextKey(c, constant.ContextKeyTokenAuditSucceeded, true)
	status := http.StatusOK
	if op.Status != "completed" {
		status = http.StatusAccepted
	} else if created {
		status = http.StatusCreated
	}
	c.JSON(status, gin.H{"success": true, "message": "", "data": op})
}

func GetTokenCredit(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil || id <= 0 {
		writeTokenCreditError(c, model.ErrTokenCreditInvalid)
		return
	}
	op, err := model.GetTokenCredit(c.Request.Context(), c.GetInt("id"), id, c.Param("operation_id"))
	if err != nil {
		writeTokenCreditError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "message": "", "data": op})
}

func writeTokenCreditError(c *gin.Context, err error) {
	status, message := http.StatusServiceUnavailable, "充值结果暂未确认，请按原编号查询"
	switch {
	case errors.Is(err, model.ErrTokenCreditInvalid):
		status, message = http.StatusBadRequest, "充值参数或令牌状态无效"
	case errors.Is(err, model.ErrTokenCreditConflict):
		status, message = http.StatusConflict, "充值编号或目标冲突"
	case errors.Is(err, gorm.ErrRecordNotFound):
		status, message = http.StatusNotFound, "充值目标或记录不存在"
	}
	c.JSON(status, gin.H{"success": false, "message": message})
}
