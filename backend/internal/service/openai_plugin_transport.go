package service

import (
	"context"
	"net/http"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
)

func (s *OpenAIGatewayService) SetPluginManager(manager *PluginManager) {
	s.pluginManager = manager
}

// doOpenAIUpstreamOnce executes a single upstream HTTP round-trip on proxyURL
// without applying runtime backup proxy failover retries.
func (s *OpenAIGatewayService) doOpenAIUpstreamOnce(request *http.Request, proxyURL string, account *Account) (*http.Response, error) {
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
	attemptReq := request

	for attempt := 0; attempt <= maxOpenAIProxyFailoverHops; attempt++ {
		resp, err := s.doOpenAIUpstreamOnRoute(ctx, attemptReq, route, account)
		if err == nil {
			routeSettled = true
			route.IsProbe = false
			return resp, route, nil
		}
		if !shouldTriggerOpenAIProxyTransportFailover(ctx, err) {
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
		attemptReq = retryReq
	}

	return nil, route, context.Canceled
}

// doOpenAIAccountTestUpstream 让 OpenAI OAuth 账号测试与真实转发使用同一插件路径。
// API Key 和未命中插件的账号保持各自原有的 HTTPUpstream 行为。
func (s *AccountTestService) doOpenAIAccountTestUpstream(
	request *http.Request,
	proxyURL string,
	account *Account,
	useTLSFallback bool,
) (*http.Response, error) {
	if s.pluginManager != nil {
		response, handled, err := s.pluginManager.RoundTripOpenAIOAuth(request.Context(), request, proxyURL, account)
		if handled {
			return response, err
		}
	}
	if useTLSFallback {
		return s.httpUpstream.DoWithTLS(
			request,
			proxyURL,
			account.ID,
			account.Concurrency,
			s.tlsFPProfileService.ResolveTLSProfile(account),
		)
	}
	return s.httpUpstream.Do(request, proxyURL, account.ID, account.Concurrency)
}
