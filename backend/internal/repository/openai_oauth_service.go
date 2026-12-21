package repository

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/imroc/req/v3"
)

const openaiExcelOAuthUserAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/134.0.0.0 Safari/537.36 Edg/134.0.0.0"

// NewOpenAIOAuthClient creates a new OpenAI OAuth client
func NewOpenAIOAuthClient() service.OpenAIOAuthClient {
	return &openaiOAuthService{tokenURL: openai.TokenURL}
}

type openaiOAuthService struct {
	tokenURL      string
	clientFactory func(proxyURL, clientID, targetURL string) (*req.Client, error)
}

func (s *openaiOAuthService) reqClient(ctx context.Context, proxyURL, clientID, targetURL string) (*req.Client, error) {
	if s != nil && s.clientFactory != nil {
		return s.clientFactory(proxyURL, clientID, targetURL)
	}
	return createOpenAIOAuthReqClientForAccount(proxyURL, clientID, targetURL, service.OpenAIOAuthAccountIDFromContext(ctx))
}

func (s *openaiOAuthService) tokenURLForClient(clientID string) string {
	if clientID != openai.ExcelClientID {
		return s.tokenURL
	}
	u, err := url.Parse(s.tokenURL)
	if err != nil {
		return s.tokenURL
	}
	query := u.Query()
	query.Set("unified", "true")
	u.RawQuery = query.Encode()
	return u.String()
}

func (s *openaiOAuthService) ExchangeCode(ctx context.Context, code, codeVerifier, redirectURI, proxyURL, clientID string) (*openai.TokenResponse, error) {
	if redirectURI == "" {
		redirectURI = openai.DefaultRedirectURI
	}
	clientID = strings.TrimSpace(clientID)
	if clientID == "" {
		clientID = openai.ClientID
	}

	targetURL := s.tokenURLForClient(clientID)
	client, err := s.reqClient(ctx, proxyURL, clientID, targetURL)
	if err != nil {
		return nil, infraerrors.Newf(http.StatusBadGateway, "OPENAI_OAUTH_CLIENT_INIT_FAILED", "create HTTP client: %v", err)
	}

	formData := url.Values{}
	formData.Set("grant_type", "authorization_code")
	formData.Set("client_id", clientID)
	formData.Set("code", code)
	formData.Set("redirect_uri", redirectURI)
	formData.Set("code_verifier", codeVerifier)

	var tokenResp openai.TokenResponse

	request := client.R().
		SetContext(ctx).
		SetFormDataFromValues(formData).
		SetSuccessResult(&tokenResp)
	if clientID != openai.ExcelClientID {
		authUA, authOriginator := service.CodexCanonicalAuthIdentity()
		request.SetHeader("User-Agent", authUA).SetHeader("originator", authOriginator)
	} else {
		request.SetHeader("User-Agent", openaiExcelOAuthUserAgent).SetHeader("Accept-Language", "en-US,en;q=0.9")
	}
	resp, err := request.Post(targetURL)

	if err != nil {
		if shouldReturnOpenAINoProxyHint(ctx, proxyURL, err) {
			return nil, newOpenAINoProxyHintError(err)
		}
		return nil, infraerrors.Newf(http.StatusBadGateway, "OPENAI_OAUTH_REQUEST_FAILED", "request failed: %v", err)
	}

	if !resp.IsSuccessState() {
		if clientID == openai.ExcelClientID {
			return nil, infraerrors.Newf(http.StatusBadGateway, "OPENAI_OAUTH_TOKEN_EXCHANGE_FAILED", "Excel OAuth token exchange failed: status %d", resp.StatusCode)
		}
		return nil, infraerrors.Newf(http.StatusBadGateway, "OPENAI_OAUTH_TOKEN_EXCHANGE_FAILED", "token exchange failed: status %d, body: %s", resp.StatusCode, resp.String())
	}

	return &tokenResp, nil
}

func (s *openaiOAuthService) RefreshToken(ctx context.Context, refreshToken, proxyURL string) (*openai.TokenResponse, error) {
	return s.RefreshTokenWithClientID(ctx, refreshToken, proxyURL, "")
}

func (s *openaiOAuthService) RefreshTokenWithClientID(ctx context.Context, refreshToken, proxyURL string, clientID string) (*openai.TokenResponse, error) {
	// 调用方应始终传入正确的 client_id；为兼容旧数据，未指定时默认使用 OpenAI ClientID
	clientID = strings.TrimSpace(clientID)
	if clientID == "" {
		clientID = openai.ClientID
	}
	return s.refreshTokenWithClientID(ctx, refreshToken, proxyURL, clientID)
}

func (s *openaiOAuthService) refreshTokenWithClientID(ctx context.Context, refreshToken, proxyURL, clientID string) (*openai.TokenResponse, error) {
	targetURL := s.tokenURLForClient(clientID)
	client, err := s.reqClient(ctx, proxyURL, clientID, targetURL)
	if err != nil {
		return nil, infraerrors.Newf(http.StatusBadGateway, "OPENAI_OAUTH_CLIENT_INIT_FAILED", "create HTTP client: %v", err)
	}

	formData := url.Values{}
	formData.Set("grant_type", "refresh_token")
	formData.Set("refresh_token", refreshToken)
	formData.Set("client_id", clientID)
	if clientID != openai.ExcelClientID {
		formData.Set("scope", openai.RefreshScopes)
	}

	var tokenResp openai.TokenResponse

	request := client.R().
		SetContext(ctx).
		SetFormDataFromValues(formData).
		SetSuccessResult(&tokenResp)
	if clientID != openai.ExcelClientID {
		authUA, authOriginator := service.CodexCanonicalAuthIdentity()
		request.SetHeader("User-Agent", authUA).SetHeader("originator", authOriginator)
	} else {
		request.SetHeader("User-Agent", openaiExcelOAuthUserAgent).SetHeader("Accept-Language", "en-US,en;q=0.9")
	}
	resp, err := request.Post(targetURL)

	if err != nil {
		if shouldReturnOpenAINoProxyHint(ctx, proxyURL, err) {
			return nil, newOpenAINoProxyHintError(err)
		}
		return nil, infraerrors.Newf(http.StatusBadGateway, "OPENAI_OAUTH_REQUEST_FAILED", "request failed: %v", err)
	}

	if !resp.IsSuccessState() {
		return nil, infraerrors.Newf(http.StatusBadGateway, "OPENAI_OAUTH_TOKEN_REFRESH_FAILED", "token refresh failed: status %d, body: %s", resp.StatusCode, resp.String())
	}

	return &tokenResp, nil
}

func createOpenAIReqClient(proxyURL string) (*req.Client, error) {
	return createOpenAIReqClientForAccount(proxyURL, 0)
}

func createOpenAIReqClientForAccount(proxyURL string, accountID int64) (*req.Client, error) {
	return getSharedReqClient(reqClientOptions{
		ProxyURL:  proxyURL,
		Timeout:   120 * time.Second,
		AccountID: accountID,
	})
}

func openAIOAuthReqClientOptions(proxyURL, clientID, targetURL string) reqClientOptions {
	return openAIOAuthReqClientOptionsForAccount(proxyURL, clientID, targetURL, 0)
}

func openAIOAuthReqClientOptionsForAccount(proxyURL, clientID, targetURL string, accountID int64) reqClientOptions {
	isHTTPS := strings.HasPrefix(strings.ToLower(strings.TrimSpace(targetURL)), "https://")
	if clientID == openai.ExcelClientID {
		// Do NOT set ForceHTTP2 here: imroc/req/v3 skips Transport.Proxy when
		// EnableForceHTTP2() is combined with SetProxyURL (bypassing bound/fail-closed proxies).
		// Normal ALPN negotiation with ImpersonateChrome still negotiates h2 over HTTPS proxies.
		return reqClientOptions{
			ProxyURL:          proxyURL,
			Timeout:           120 * time.Second,
			ForceHTTP2:        false,
			ImpersonateChrome: true,
			AccountID:         accountID,
		}
	}
	return reqClientOptions{
		ProxyURL:   proxyURL,
		Timeout:    120 * time.Second,
		ForceHTTP2: isHTTPS,
		CodexTLS:   true,
		AccountID:  accountID,
	}
}

func createOpenAIOAuthReqClient(proxyURL, clientID, targetURL string) (*req.Client, error) {
	return createOpenAIOAuthReqClientForAccount(proxyURL, clientID, targetURL, 0)
}

func createOpenAIOAuthReqClientForAccount(proxyURL, clientID, targetURL string, accountID int64) (*req.Client, error) {
	return getSharedReqClient(openAIOAuthReqClientOptionsForAccount(proxyURL, clientID, targetURL, accountID))
}

func shouldReturnOpenAINoProxyHint(ctx context.Context, proxyURL string, err error) bool {
	if strings.TrimSpace(proxyURL) != "" || err == nil {
		return false
	}
	if ctx != nil && ctx.Err() != nil {
		return false
	}
	return !errors.Is(err, context.Canceled)
}

func newOpenAINoProxyHintError(cause error) error {
	return infraerrors.New(
		http.StatusBadGateway,
		"OPENAI_OAUTH_PROXY_REQUIRED",
		"OpenAI OAuth request failed: no proxy is configured and this server could not reach OpenAI directly. Select a proxy that can access OpenAI, then retry; if the authorization code has expired, regenerate the authorization URL.",
	).WithCause(cause)
}
