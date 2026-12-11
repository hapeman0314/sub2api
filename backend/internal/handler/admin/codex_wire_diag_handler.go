package admin

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/response"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
)

const codexWireGeoRefreshHTTPTimeout = 45 * time.Second

type codexWireDiagRunner interface {
	RefreshGeo(ctx context.Context, accountID int64) (*service.CodexWireGeoRefreshResult, error)
	Preview(ctx context.Context, accountID int64) (*service.CodexWirePreviewResult, error)
}

// CodexWireDiagHandler serves admin Codex wire diagnostics endpoints:
// exit-IP geo force-refresh and read-only outbound fingerprint dry-run preview.
type CodexWireDiagHandler struct {
	diagSvc codexWireDiagRunner
}

// NewCodexWireDiagHandler constructs CodexWireDiagHandler.
func NewCodexWireDiagHandler(diagSvc *service.CodexWireDiagService) *CodexWireDiagHandler {
	return &CodexWireDiagHandler{diagSvc: diagSvc}
}

// RefreshGeo handles POST /api/v1/admin/accounts/:id/codex-wire-geo/refresh.
func (h *CodexWireDiagHandler) RefreshGeo(c *gin.Context) {
	if h == nil || h.diagSvc == nil {
		response.InternalError(c, "codex wire diagnostics service is unavailable")
		return
	}
	accountID, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || accountID <= 0 {
		response.BadRequest(c, "Invalid account ID")
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), codexWireGeoRefreshHTTPTimeout)
	defer cancel()

	result, err := h.diagSvc.RefreshGeo(ctx, accountID)
	if err != nil {
		switch {
		case errors.Is(err, service.ErrAccountNotFound):
			response.NotFound(c, "Account not found")
		case errors.Is(err, service.ErrCodexWireUnsupportedAccount):
			response.BadRequest(c, err.Error())
		case errors.Is(err, service.ErrCodexWireGeoRefreshFailed):
			response.Error(c, http.StatusBadGateway, err.Error())
		default:
			slog.Error("codex_wire_geo_refresh_internal_error", "account_id", accountID, "error", err)
			response.InternalError(c, "Failed to refresh Codex exit geo")
		}
		return
	}
	response.Success(c, result)
}

// Preview handles GET /api/v1/admin/accounts/:id/codex-wire-preview.
func (h *CodexWireDiagHandler) Preview(c *gin.Context) {
	if h == nil || h.diagSvc == nil {
		response.InternalError(c, "codex wire diagnostics service is unavailable")
		return
	}
	accountID, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || accountID <= 0 {
		response.BadRequest(c, "Invalid account ID")
		return
	}

	result, err := h.diagSvc.Preview(c.Request.Context(), accountID)
	if err != nil {
		switch {
		case errors.Is(err, service.ErrAccountNotFound):
			response.NotFound(c, "Account not found")
		case errors.Is(err, service.ErrCodexWireUnsupportedAccount):
			response.BadRequest(c, err.Error())
		default:
			slog.Error("codex_wire_preview_internal_error", "account_id", accountID, "error", err)
			response.InternalError(c, "Failed to preview Codex wire configuration")
		}
		return
	}
	response.Success(c, result)
}
