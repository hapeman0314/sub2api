package handler

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	pkghttputil "github.com/Wei-Shaw/sub2api/internal/pkg/httputil"
	middleware2 "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"go.uber.org/zap"
)

type cprNativeVideoRouteKind string

const (
	cprNativeVideoKindFiles    cprNativeVideoRouteKind = "files"
	cprNativeVideoKindUploaded cprNativeVideoRouteKind = "uploaded"
	cprNativeVideoKindMCP      cprNativeVideoRouteKind = "mcp"
)

// CPRNativeVideoFiles proxies POST /v1/openai/backend-api/files (and /backend-api/files)
// to a CPR account and binds the created file_id to that account for the caller's API key.
func (h *OpenAIGatewayHandler) CPRNativeVideoFiles(c *gin.Context) {
	h.handleCPRNativeVideo(c, cprNativeVideoKindFiles)
}

// CPRNativeVideoUploaded proxies POST /v1/openai/backend-api/files/:file_id/uploaded
// (and /backend-api/files/:file_id/uploaded) to the CPR account that created file_id.
func (h *OpenAIGatewayHandler) CPRNativeVideoUploaded(c *gin.Context) {
	h.handleCPRNativeVideo(c, cprNativeVideoKindUploaded)
}

// CPRNativeVideoMCP proxies POST /v1/openai/backend-api/ps/mcp (and /backend-api/ps/mcp)
// to CPR, pinning tools/call requests carrying a file_id to the creating CPR account.
func (h *OpenAIGatewayHandler) CPRNativeVideoMCP(c *gin.Context) {
	h.handleCPRNativeVideo(c, cprNativeVideoKindMCP)
}

func (h *OpenAIGatewayHandler) handleCPRNativeVideo(c *gin.Context, kind cprNativeVideoRouteKind) {
	streamStarted := false
	defer h.recoverResponsesPanic(c, &streamStarted)
	setOpenAIClientTransportHTTP(c)
	// 非计费视频控制面端点豁免文本利润门（与 count_tokens / images / live 约定一致）。
	c.Request = c.Request.WithContext(service.WithOpenAIProfitControlSuppressed(c.Request.Context()))
	requestStart := time.Now()

	apiKey, ok := middleware2.GetAPIKeyFromContext(c)
	if !ok || apiKey == nil || apiKey.Group == nil {
		h.errorResponse(c, http.StatusUnauthorized, "authentication_error", "Invalid API key")
		return
	}
	if apiKey.Group.Platform != service.PlatformOpenAI && apiKey.Group.Platform != service.PlatformComposite {
		h.errorResponse(c, http.StatusNotFound, "not_found_error", "Codex native video API is only available for OpenAI and Composite groups")
		return
	}
	subject, ok := middleware2.GetAuthSubjectFromContext(c)
	if !ok {
		h.errorResponse(c, http.StatusInternalServerError, "api_error", "User context not found")
		return
	}
	reqLog := requestLogger(
		c,
		"handler.openai_gateway.cpr_native_video",
		zap.String("video_endpoint", string(kind)),
		zap.Int64("user_id", subject.UserID),
		zap.Int64("api_key_id", apiKey.ID),
		zap.Any("group_id", apiKey.GroupID),
	)
	if !h.ensureResponsesDependencies(c, reqLog) {
		return
	}

	body, err := pkghttputil.ReadRequestBodyWithPrealloc(c.Request)
	if err != nil {
		if handleRequestBodyReadError(c, reqLog, err) {
			return
		}
		status, message := requestBodyReadFailure(reqLog, c.Request, err)
		h.errorResponse(c, status, "invalid_request_error", message)
		return
	}
	if len(body) == 0 {
		if kind != cprNativeVideoKindUploaded {
			h.errorResponse(c, http.StatusBadRequest, "invalid_request_error", "Request body is empty")
			return
		}
	} else {
		if !gjson.ValidBytes(body) || !gjson.ParseBytes(body).IsObject() {
			logRequestBodyParseFailure(reqLog, body, nil)
			h.errorResponse(c, http.StatusBadRequest, "invalid_request_error", "Failed to parse request body")
			return
		}
	}

	var requestedModel string
	if kind == cprNativeVideoKindFiles {
		if m := gjson.GetBytes(body, "codex_model"); m.Exists() && m.Type == gjson.String {
			requestedModel = strings.TrimSpace(m.String())
		}
		publicModel := requestedModel
		if pm, ok := service.RequestedPublicModelFromContext(c.Request.Context()); ok && pm != "" {
			publicModel = pm
		}
		if publicModel != "" && apiKey.Group.ModelAllowlistEnabled() && !apiKey.Group.ModelAllowlist.Allows(publicModel) {
			middleware2.MarkIngressRejected(c, middleware2.IngressRejectModelNotAllowed)
			service.MarkOpsClientBusinessLimited(c, service.OpsClientBusinessLimitedReasonLocalModelConfiguration)
			h.errorResponse(c, http.StatusNotFound, "not_found_error", fmt.Sprintf("Model %q is not available for this group", publicModel))
			return
		}
		if requestedModel != "" && !compositeTargetPlatformAllowed(c, apiKey, requestedModel, service.PlatformOpenAI) {
			h.errorResponse(c, http.StatusNotFound, "not_found_error", "Codex native video API only supports OpenAI models for Composite groups")
			return
		}
	}

	setOpsRequestContext(c, requestedModel, false)
	setOpsEndpointContext(c, "", int16(service.RequestTypeSync))
	subscription, _ := middleware2.GetSubscriptionFromContext(c)
	service.SetOpsLatencyMs(c, service.OpsAuthLatencyMsKey, time.Since(requestStart).Milliseconds())

	userRelease, acquired := h.acquireResponsesUserSlot(c, subject.UserID, subject.Concurrency, false, &streamStarted, reqLog)
	if !acquired {
		return
	}
	if userRelease != nil {
		defer userRelease()
	}

	quotaPlatform := service.QuotaPlatform(c.Request.Context(), apiKey)
	if quotaPlatform == "" && apiKey.Group.Platform == service.PlatformComposite {
		quotaPlatform = service.PlatformOpenAI
	}
	if err := h.billingCacheService.CheckBillingEligibility(c.Request.Context(), apiKey.User, apiKey, apiKey.Group, subscription, quotaPlatform); err != nil {
		status, code, message, retryAfter := billingErrorDetails(err)
		if retryAfter > 0 {
			c.Header("Retry-After", strconv.Itoa(retryAfter))
		}
		h.errorResponse(c, status, code, message)
		return
	}

	// 确定目标 CPR 账号：/uploaded 与 MCP tools/call 必须严格 fail-closed 校验并钉死原创建账号，
	// 创建文件与 MCP 发现按独立命名空间的会话亲和选一个具备原生视频能力的 CPR 账号。
	var pinnedFileID string
	switch kind {
	case cprNativeVideoKindUploaded:
		pinnedFileID = c.Param("file_id")
		if !service.ValidateCPRVideoFileID(pinnedFileID) {
			writeCPRVideoError(c, http.StatusBadRequest, "invalid_request_error", "invalid_video_request", "Invalid video file_id.", "file_id")
			return
		}
	case cprNativeVideoKindMCP:
		id, parseErr := service.ParseCPRNativeVideoMCPRequest(body)
		if parseErr != nil {
			writeCPRVideoError(c, http.StatusBadRequest, "invalid_request_error", "invalid_video_request", "Invalid MCP video request.", "file_id")
			return
		}
		pinnedFileID = id
	}

	routingStart := time.Now()
	var (
		selection   *service.AccountSelectionResult
		sessionHash string
	)
	if pinnedFileID != "" {
		var resolveErr error
		selection, resolveErr = h.gatewayService.SelectPinnedCPRVideoAccount(c.Request.Context(), apiKey.GroupID, apiKey.ID, pinnedFileID)
		if resolveErr != nil {
			if failoverClientGone(c) {
				reqLog.Info("openai_cpr_native_video.pinned_select_aborted_client_disconnected", zap.Error(resolveErr))
				return
			}
			if errors.Is(resolveErr, service.ErrCPRVideoFileUnavailable) {
				writeCPRVideoError(c, http.StatusBadRequest, "invalid_request_error", "video_file_unavailable", "The video file is unavailable or has expired.", "file_id")
				return
			}
			reqLog.Warn("openai_cpr_native_video.pinned_select_failed", zap.Error(resolveErr))
			h.errorResponse(c, http.StatusServiceUnavailable, "api_error", "Video file state is temporarily unavailable.")
			return
		}
	} else {
		threadSeed := ""
		if kind == cprNativeVideoKindFiles {
			if tid := gjson.GetBytes(body, "codex_thread_id"); tid.Exists() && tid.Type == gjson.String {
				threadSeed = strings.TrimSpace(tid.String())
			}
		}
		sessionHash = h.gatewayService.GenerateCPRNativeVideoSessionHash(c, threadSeed)
		var selectErr error
		selection, _, selectErr = h.gatewayService.SelectAccountWithSchedulerForCapability(
			c.Request.Context(),
			apiKey.GroupID,
			"",
			sessionHash,
			requestedModel,
			nil,
			service.OpenAIUpstreamTransportHTTPSSE,
			service.OpenAIEndpointCapabilityCodexNativeVideo,
			false,
			false,
			false,
			service.PlatformOpenAI,
		)
		if selectErr != nil || selection == nil || selection.Account == nil {
			if failoverClientGone(c) {
				reqLog.Info("openai_cpr_native_video.account_select_aborted_client_disconnected", zap.Error(selectErr))
				return
			}
			cls := classifyNoAccountErrorFromGin(c, h.gatewayService, apiKey, requestedModel, requestedModel, service.PlatformOpenAI)
			if !cls.ModelNotFound {
				markOpsRoutingCapacityLimitedIfNoAvailable(c, selectErr)
			}
			h.errorResponse(c, cls.Status, cls.ErrType, cls.Message)
			return
		}
	}

	account := selection.Account
	if rejectSelectedAccountIfModerated(c, account.ID, selectionReleaseFunc(selection), h.openAISecurityAuditError) {
		return
	}
	setOpsSelectedAccount(c, account.ID, account.Platform)
	accountRelease, slotResult := h.acquireResponsesAccountSlot(c, apiKey.GroupID, sessionHash, selection, false, &streamStarted, reqLog)
	if slotResult != openAISlotAcquireOK {
		if slotResult == openAISlotAcquireProfitVetoed && !c.Writer.Written() {
			markOpsRoutingCapacityLimited(c)
			h.errorResponse(c, http.StatusServiceUnavailable, "api_error", "No available accounts")
		}
		return
	}
	if selection.Account != nil {
		account = selection.Account
	}
	service.SetOpsLatencyMs(c, service.OpsRoutingLatencyMsKey, time.Since(routingStart).Milliseconds())

	writerSizeBeforeForward := c.Writer.Size()
	forwardStart := time.Now()
	_, forwardErr := func() (*service.CPRNativeVideoForwardResult, error) {
		if accountRelease != nil {
			defer accountRelease()
		}
		return h.gatewayService.ForwardCPRNativeVideo(c.Request.Context(), c, account, body, service.CPRNativeVideoForwardOptions{
			GroupID:              apiKey.GroupID,
			APIKeyID:             apiKey.ID,
			RequestedModel:       requestedModel,
			CaptureCreatedFileID: kind == cprNativeVideoKindFiles,
			AllowStream:          kind == cprNativeVideoKindMCP,
		})
	}()
	service.SetOpsLatencyMs(c, service.OpsResponseLatencyMsKey, time.Since(forwardStart).Milliseconds())

	if forwardErr != nil {
		if failoverClientGone(c) {
			reqLog.Info("openai_cpr_native_video.forward_aborted_client_disconnected", zap.Int64("account_id", account.ID), zap.Error(forwardErr))
			return
		}
		if c.Writer.Size() == writerSizeBeforeForward && !service.IsResponseCommitted(c) {
			if errors.Is(forwardErr, service.ErrCPRVideoFileBindingUnavailable) {
				h.errorResponse(c, http.StatusServiceUnavailable, "api_error", "Video file state is temporarily unavailable.")
			} else {
				h.errorResponse(c, http.StatusBadGateway, "upstream_error", "Upstream request failed")
			}
		}
		reqLog.Warn("openai_cpr_native_video.forward_failed", zap.Int64("account_id", account.ID), zap.Error(forwardErr))
		return
	}
}

func writeCPRVideoError(c *gin.Context, status int, errType, code, message, param string) {
	errObj := gin.H{
		"type":    errType,
		"code":    code,
		"message": message,
	}
	if param != "" {
		errObj["param"] = param
	}
	c.JSON(status, gin.H{"error": errObj})
}
