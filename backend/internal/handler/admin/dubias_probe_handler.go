package admin

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/response"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
)

const dubiasProbeHTTPTimeout = 5 * time.Minute

type dubiasProbeRunner interface {
	RunProbe(ctx context.Context, accountID int64, req service.DubiasProbeRequest) (*service.DubiasProbeResult, error)
}

// DubiasProbeHandler serves on-demand Dubias fingerprint probes for admin accounts.
type DubiasProbeHandler struct {
	probeSvc dubiasProbeRunner
}

// NewDubiasProbeHandler constructs DubiasProbeHandler.
func NewDubiasProbeHandler(probeSvc *service.DubiasProbeService) *DubiasProbeHandler {
	return &DubiasProbeHandler{probeSvc: probeSvc}
}

// RunProbe handles POST /api/v1/admin/accounts/:id/dubias-probe.
func (h *DubiasProbeHandler) RunProbe(c *gin.Context) {
	if h == nil || h.probeSvc == nil {
		response.InternalError(c, "dubias probe service is unavailable")
		return
	}
	accountID, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || accountID <= 0 {
		response.BadRequest(c, "Invalid account ID")
		return
	}

	var req service.DubiasProbeRequest
	if err := c.ShouldBindJSON(&req); err != nil && !errors.Is(err, io.EOF) {
		response.BadRequest(c, "Invalid request body: "+err.Error())
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), dubiasProbeHTTPTimeout)
	defer cancel()

	result, err := h.probeSvc.RunProbe(ctx, accountID, req)
	if err != nil {
		switch {
		case errors.Is(err, service.ErrDubiasProbeBusy):
			response.Error(c, http.StatusConflict, err.Error())
		case errors.Is(err, service.ErrAccountNotFound):
			response.NotFound(c, "Account not found")
		case errors.Is(err, service.ErrDubiasProbeInvalidRequest):
			response.BadRequest(c, err.Error())
		default:
			response.InternalError(c, "Failed to run dubias probe: "+err.Error())
		}
		return
	}
	response.Success(c, result)
}
