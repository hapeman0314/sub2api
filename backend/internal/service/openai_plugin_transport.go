package service

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
)

// groupSmartWSAttemptKey / groupSmartWSAttempt guard HTTP->WS upgraded turns
// (used by SIWC HTTP-to-WebSocket) against post-dispatch replay.
type groupSmartWSAttemptKey struct{}

var errSmartWSAlreadyDispatched = errors.New("smart WS request already dispatched")

type groupSmartWSAttempt struct {
	sent     atomic.Bool
	apiKeyID int64
}

func beginGroupSmartWSAttempt(ctx context.Context, c *gin.Context) (context.Context, *groupSmartWSAttempt) {
	if attempt, ok := ctx.Value(groupSmartWSAttemptKey{}).(*groupSmartWSAttempt); ok {
		return ctx, attempt
	}
	attempt := &groupSmartWSAttempt{apiKeyID: getAPIKeyIDFromContext(c)}
	return context.WithValue(ctx, groupSmartWSAttemptKey{}, attempt), attempt
}

func groupSmartWSDispatched(ctx context.Context) bool {
	attempt, _ := ctx.Value(groupSmartWSAttemptKey{}).(*groupSmartWSAttempt)
	return attempt != nil && attempt.sent.Load()
}

func groupSmartWSFailureUsage(ctx context.Context, usage *OpenAIUsage) *OpenAIUsage {
	if groupSmartWSDispatched(ctx) && openAIUsageHasTokens(usage) {
		return usage
	}
	return nil
}

func finishGroupSmartWSAttempt(attempt *groupSmartWSAttempt, err error) error {
	if err == nil || attempt == nil || !attempt.sent.Load() {
		return err
	}
	// Core's normal early-stream failover policy must not replay a WS generation.
	return &PluginTransportError{
		Code:        "SMART_WS_REQUEST_SENT",
		Message:     "WS upstream attempt ended after dispatch; automatic replay is disabled",
		RequestSent: true,
	}
}

func snapshotHTTPRequestBody(req *http.Request) ([]byte, error) {
	if req == nil {
		return nil, nil
	}
	if req.GetBody != nil {
		body, err := req.GetBody()
		if err != nil {
			return nil, err
		}
		defer func() { _ = body.Close() }()
		return io.ReadAll(body)
	}
	if req.Body == nil {
		return nil, nil
	}
	raw, err := io.ReadAll(req.Body)
	_ = req.Body.Close()
	return raw, err
}

func (s *OpenAIGatewayService) SetPluginManager(manager *PluginManager) {
	s.pluginManager = manager
}

// doOpenAIUpstreamOnce executes a single upstream HTTP round-trip on proxyURL
// without applying runtime backup proxy failover retries.
func (s *OpenAIGatewayService) doOpenAIUpstreamOnce(request *http.Request, proxyURL string, account *Account) (*http.Response, error) {
	if request == nil || account == nil {
		return nil, errors.New("OpenAI request or account is missing")
	}
	if attempt, _ := request.Context().Value(groupSmartWSAttemptKey{}).(*groupSmartWSAttempt); attempt != nil && attempt.sent.Load() {
		return nil, finishGroupSmartWSAttempt(attempt, errSmartWSAlreadyDispatched)
	}
	if account.IsOpenAISIWC() {
		// Both SIWC transports use the fixed public endpoint, without Codex
		// plugins, tickets or the shared Codex connection pool.
		if !account.SIWCAllowed(request.Context()) || request.Method != http.MethodPost || request.URL == nil || request.URL.String() != openaiPlatformAPIURL {
			return nil, errors.New("invalid Responses target")
		}
		if resp, handled, err := s.trySIWCHTTPWebSocket(request, proxyURL, account); handled {
			return resp, err
		}
		return s.httpUpstream.Do(request, proxyURL, account.ID, account.Concurrency)
	}
	if s.pluginManager != nil {
		response, handled, err := s.pluginManager.RoundTripOpenAIOAuth(request.Context(), request, proxyURL, account)
		if handled {
			return response, err
		}
	}
	// Compress only what goes over the wire, after every step that reads or
	// rewrites the body (including plugins) has run.
	if err := applyCodexRequestCompression(request, account); err != nil {
		return nil, err
	}
	if account != nil && s.tlsFPProfileService != nil {
		if profile := s.tlsFPProfileService.ResolveOpenAITLSProfile(account); profile != nil {
			return s.httpUpstream.DoWithTLS(request, proxyURL, account.ID, account.Concurrency, profile)
		}
	}
	return s.httpUpstream.Do(request, proxyURL, account.ID, account.Concurrency)
}

// doOpenAIUpstreamOnRoute executes a single upstream HTTP round-trip on the
// resolved proxy route, updating probe/recovery state on transport completion.
func (s *OpenAIGatewayService) doOpenAIUpstreamOnRoute(
	ctx context.Context,
	request *http.Request,
	route openAIProxyRoute,
	account *Account,
) (*http.Response, error) {
	effectiveAccount := route.accountView(account)
	startedAt := time.Now()
	resp, err := s.doOpenAIUpstreamOnce(request, route.ProxyURL, effectiveAccount)
	if err == nil {
		s.recordOpenAIProxyTransportSuccessWithLatency(route, time.Since(startedAt))
		return resp, nil
	}
	if route.IsProbe && !shouldTriggerOpenAIProxyTransportFailover(ctx, err) {
		s.releaseOpenAIProxyProbe(route)
	}
	return resp, err
}

// doOpenAIUpstream 只在 OpenAI OAuth 能力绑定已启用时把真实请求交给插件。
// 插件返回标准 http.Response，响应解析、错误映射、SSE 和计费仍由现有核心链处理。
// 当账号绑定了代理且调用方使用默认 AccountProxyURLFailClosed 路径时，会自动应用
// 运行时备用代理路由并在可重放请求遇到预输出传输故障时透明切换备用代理。
func (s *OpenAIGatewayService) doOpenAIUpstream(request *http.Request, proxyURL string, account *Account) (*http.Response, error) {
	resp, _, err := s.doOpenAIUpstreamWithRoute(request, proxyURL, account)
	return resp, err
}

func (s *OpenAIGatewayService) doOpenAIUpstreamForGin(
	c *gin.Context,
	request *http.Request,
	proxyURL string,
	account *Account,
) (*http.Response, openAIProxyRoute, error) {
	resp, route, err := s.doOpenAIUpstreamWithRoute(request, proxyURL, account)
	if c != nil && (route.EffectiveID > 0 || route.PrimaryProxyID > 0) {
		setOpenAIProxyRoute(c, route)
	}
	return resp, route, err
}

func (s *OpenAIGatewayService) doOpenAIUpstreamWithRoute(
	request *http.Request,
	proxyURL string,
	account *Account,
) (*http.Response, openAIProxyRoute, error) {
	if s == nil || request == nil || account == nil || account.ProxyID == nil || *account.ProxyID <= 0 ||
		proxyURL != AccountProxyURLFailClosed(account) {
		resp, err := s.doOpenAIUpstreamOnce(request, proxyURL, account)
		return resp, defaultOpenAIProxyRoute(account), err
	}

	ctx := request.Context()
	triedProxyIDs := make(map[int64]struct{})
	route := s.resolveOpenAIProxyRoute(ctx, account, triedProxyIDs)
	routeSettled := false
	defer func() {
		if !routeSettled {
			s.releaseOpenAIProxyProbe(route)
		}
	}()
	baseUncompressedBody := snapshotUncompressedOpenAICodexBody(request, account)
	attemptReq := rewriteOpenAICodexRequestBodyForRoute(request, account, route, baseUncompressedBody)

	for attempt := 0; attempt <= maxOpenAIProxyFailoverHops; attempt++ {
		resp, err := s.doOpenAIUpstreamOnRoute(ctx, attemptReq, route, account)
		if err == nil {
			routeSettled = true
			route.IsProbe = false
			return resp, route, nil
		}
		if !shouldTriggerOpenAIProxyTransportFailover(ctx, err) || groupSmartWSDispatched(ctx) {
			routeSettled = true
			route.IsProbe = false
			return resp, route, err
		}
		s.recordOpenAIProxyTransportFailure(account, route, err)
		routeSettled = true
		route.IsProbe = false

		if attempt >= maxOpenAIProxyFailoverHops || ctx.Err() != nil {
			return resp, route, err
		}
		if request.Body != nil && request.Body != http.NoBody && request.GetBody == nil {
			return resp, route, err
		}
		nextRoute := s.resolveNextOpenAIProxyRoute(ctx, account, triedProxyIDs, route.EffectiveID)
		if nextRoute.Exhausted || nextRoute.EffectiveID <= 0 || nextRoute.EffectiveID == route.EffectiveID {
			return resp, route, err
		}

		retryReq := request.Clone(ctx)
		if request.Body != nil && request.Body != http.NoBody {
			bodyCopy, bodyErr := request.GetBody()
			if bodyErr != nil {
				return resp, route, err
			}
			retryReq.Body = bodyCopy
		}
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		logger.L().With(zap.String("component", "service.openai_gateway")).Warn(
			"openai.proxy_failover_retry",
			zap.Int64("account_id", account.ID),
			zap.Int64("from_proxy_id", route.EffectiveID),
			zap.Int64("to_proxy_id", nextRoute.EffectiveID),
			zap.Int64("primary_proxy_id", route.PrimaryProxyID),
			zap.String("reason", "transport"),
			zap.String("error", sanitizeUpstreamErrorMessage(err.Error())),
		)
		if route.EffectiveID > 0 {
			triedProxyIDs[route.EffectiveID] = struct{}{}
		}
		route = nextRoute
		routeSettled = false
		attemptReq = rewriteOpenAICodexRequestBodyForRoute(retryReq, account, nextRoute, baseUncompressedBody)
	}

	return nil, route, context.Canceled
}

func snapshotUncompressedOpenAICodexBody(req *http.Request, account *Account) []byte {
	if req == nil || account == nil || !account.UsesOpenAICodexProtocol() || account.Platform == PlatformGrok {
		return nil
	}
	if !codexWireTimezoneEnabled(account) || req.Body == nil || req.Body == http.NoBody || req.GetBody == nil {
		return nil
	}
	if req.Header != nil && req.Header.Get("Content-Encoding") != "" {
		return nil
	}
	rc, err := req.GetBody()
	if err != nil {
		return nil
	}
	raw, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil || len(raw) == 0 {
		return nil
	}
	return raw
}

func rewriteOpenAICodexRequestBodyForRoute(req *http.Request, account *Account, route openAIProxyRoute, baseUncompressedBody []byte) *http.Request {
	if req == nil || account == nil || !account.UsesOpenAICodexProtocol() || account.Platform == PlatformGrok {
		return req
	}
	if !codexWireTimezoneEnabled(account) || len(baseUncompressedBody) == 0 {
		return req
	}
	rewritten := rewriteCodexEnvironmentTimezoneForRoute(account, route, baseUncompressedBody)
	rewritten = rewriteCodexWebSearchUserLocationForRoute(account, route, rewritten)
	if bytes.Equal(rewritten, baseUncompressedBody) && (req.Header == nil || req.Header.Get("Content-Encoding") == "") {
		return req
	}
	cloned := req.Clone(req.Context())
	cloned.Header.Del("Content-Encoding")
	cloned.Body = io.NopCloser(bytes.NewReader(rewritten))
	cloned.ContentLength = int64(len(rewritten))
	cloned.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(rewritten)), nil
	}
	return cloned
}

// doOpenAIAccountTestUpstream 让 OpenAI OAuth 账号测试与真实转发使用同一插件路径。
// API Key 和未命中插件的账号保持各自原有的 HTTPUpstream 行为。
func (s *AccountTestService) doOpenAIAccountTestUpstream(
	request *http.Request,
	proxyURL string,
	account *Account,
	useTLSFallback bool,
) (*http.Response, error) {
	if s.pluginManager != nil && !account.IsOpenAISIWC() {
		response, handled, err := s.pluginManager.RoundTripOpenAIOAuth(request.Context(), request, proxyURL, account)
		if handled {
			return response, err
		}
	}
	if useTLSFallback || (account != nil && account.UsesOpenAICodexProtocol()) {
		return s.httpUpstream.DoWithTLS(
			request,
			proxyURL,
			account.ID,
			account.Concurrency,
			s.tlsFPProfileService.ResolveOpenAITLSProfile(account),
		)
	}
	return s.httpUpstream.Do(request, proxyURL, account.ID, account.Concurrency)
}
