package controller

import (
	"encoding/json"
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
	"net/http"
	"strconv"
)

func PatchTokenAttributes(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil || id <= 0 {
		writeTokenCreditError(c, model.ErrTokenCreditInvalid)
		return
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 16384)
	var fields map[string]json.RawMessage
	if err = common.DecodeJson(c.Request.Body, &fields); err != nil {
		writeTokenCreditError(c, model.ErrTokenCreditInvalid)
		return
	}
	for field := range fields {
		switch field {
		case "expected_token_fingerprint", "name", "expired_time", "model_limits_enabled", "model_limits":
		default:
			writeTokenCreditError(c, model.ErrTokenCreditInvalid)
			return
		}
	}
	data, err := common.Marshal(fields)
	var input model.TokenAttributesInput
	if err != nil || common.Unmarshal(data, &input) != nil {
		writeTokenCreditError(c, model.ErrTokenCreditInvalid)
		return
	}
	if err = model.PatchTokenAttributes(c.Request.Context(), c.GetInt("id"), id, input); err != nil {
		writeTokenCreditError(c, err)
		return
	}
	common.SetContextKey(c, constant.ContextKeyTokenAuditSucceeded, true)
	c.JSON(http.StatusOK, gin.H{"success": true, "message": ""})
}
