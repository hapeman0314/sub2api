package repository

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/Wei-Shaw/sub2api/internal/pkg/oauth"
	"github.com/Wei-Shaw/sub2api/internal/pkg/proxyurl"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/Wei-Shaw/sub2api/internal/util/logredact"

	"github.com/imroc/req/v3"
	utls "github.com/refraction-networking/utls"
)

const (
	claudeAIWebUserAgent    = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/134.0.0.0 Safari/537.36"
	claudeAIWebSecChUA      = `"Chromium";v="134", "Not:A-Brand";v="24", "Google Chrome";v="134"`
	axiosAcceptEncoding     = "gzip, deflate, br"
)

func NewClaudeOAuthClient() service.ClaudeOAuthClient {
	return &claudeOAuthService{
		baseURL:          "https://claude.ai",
		tokenURL:         oauth.TokenURL,
		clientFactory:    createReqClient,
		webClientFactory: createClaudeAIWebReqClient,
	}
}

type claudeOAuthService struct {
	baseURL          string
	tokenURL         string
	clientFactory    func(proxyURL string) (*req.Client, error)
	webClientFactory func(proxyURL string) (*req.Client, error)
}

func (s *claudeOAuthService) newWebClient(proxyURL string) (*req.Client, error) {
	if s.webClientFactory != nil {
		return s.webClientFactory(proxyURL)
	}
	return s.clientFactory(proxyURL)
}

func (s *claudeOAuthService) GetOrganizationUUID(ctx context.Context, sessionKey, proxyURL string) (string, error) {
	client, err := s.newWebClient(proxyURL)
	if err != nil {
		return "", fmt.Errorf("create HTTP client: %w", err)
	}

	var orgs []struct {
		UUID      string  `json:"uuid"`
		Name      string  `json:"name"`
		RavenType *string `json:"raven_type"` // nil for personal, "team" for team organization
	}

	targetURL := s.baseURL + "/api/organizations"
	logger.LegacyPrintf("repository.claude_oauth", "[OAuth] Step 1: Getting organization UUID from %s", targetURL)

	resp, err := client.R().
		SetContext(ctx).
		SetHeader("Accept", "application/json").
		SetHeader("Accept-Language", "en-US,en;q=0.9").
		SetHeader("Origin", "https://claude.ai").
		SetHeader("Referer", "https://claude.ai/").
		SetHeader("User-Agent", claudeAIWebUserAgent).
		SetCookies(&http.Cookie{
			Name:  "sessionKey",
			Value: sessionKey,
		}).
		SetSuccessResult(&orgs).
		Get(targetURL)

	if err != nil {
		logger.LegacyPrintf("repository.claude_oauth", "[OAuth] Step 1 FAILED - Request error: %v", err)
		return "", fmt.Errorf("request failed: %w", err)
	}

	logger.LegacyPrintf("repository.claude_oauth", "[OAuth] Step 1 Response - Status: %d", resp.StatusCode)

	if !resp.IsSuccessState() {
		return "", fmt.Errorf("failed to get organizations: status %d, body: %s", resp.StatusCode, resp.String())
	}

	if len(orgs) == 0 {
		return "", fmt.Errorf("no organizations found")
	}

	// 如果只有一个组织，直接使用
	if len(orgs) == 1 {
		logger.LegacyPrintf("repository.claude_oauth", "[OAuth] Step 1 SUCCESS - Single org found, UUID: %s, Name: %s", orgs[0].UUID, orgs[0].Name)
		return orgs[0].UUID, nil
	}

	// 如果有多个组织，优先选择 raven_type 为 "team" 的组织
	for _, org := range orgs {
		if org.RavenType != nil && *org.RavenType == "team" {
			logger.LegacyPrintf("repository.claude_oauth", "[OAuth] Step 1 SUCCESS - Selected team org, UUID: %s, Name: %s, RavenType: %s",
				org.UUID, org.Name, *org.RavenType)
			return org.UUID, nil
		}
	}

	// 如果没有 team 类型的组织，使用第一个
	logger.LegacyPrintf("repository.claude_oauth", "[OAuth] Step 1 SUCCESS - No team org found, using first org, UUID: %s, Name: %s", orgs[0].UUID, orgs[0].Name)
	return orgs[0].UUID, nil
}

func (s *claudeOAuthService) GetAuthorizationCode(ctx context.Context, sessionKey, orgUUID, scope, codeChallenge, state, proxyURL string) (string, error) {
	client, err := s.newWebClient(proxyURL)
	if err != nil {
		return "", fmt.Errorf("create HTTP client: %w", err)
	}

	authURL := fmt.Sprintf("%s/v1/oauth/%s/authorize", s.baseURL, orgUUID)

	reqBody := map[string]any{
		"response_type":         "code",
		"client_id":             oauth.ClientID,
		"organization_uuid":     orgUUID,
		"redirect_uri":          oauth.RedirectURI,
		"scope":                 scope,
		"state":                 state,
		"code_challenge":        codeChallenge,
		"code_challenge_method": "S256",
	}

	logger.LegacyPrintf("repository.claude_oauth", "[OAuth] Step 2: Getting authorization code from %s", authURL)
	reqBodyJSON, _ := json.Marshal(logredact.RedactMap(reqBody))
	logger.LegacyPrintf("repository.claude_oauth", "[OAuth] Step 2 Request Body: %s", string(reqBodyJSON))

	var result struct {
		RedirectURI string `json:"redirect_uri"`
	}

	resp, err := client.R().
		SetContext(ctx).
		SetCookies(&http.Cookie{
			Name:  "sessionKey",
			Value: sessionKey,
		}).
		SetHeader("Accept", "application/json").
		SetHeader("Accept-Language", "en-US,en;q=0.9").
		SetHeader("Cache-Control", "no-cache").
		SetHeader("Origin", "https://claude.ai").
		SetHeader("Referer", "https://claude.ai/new").
		SetHeader("User-Agent", claudeAIWebUserAgent).
		SetHeader("Content-Type", "application/json").
		SetBody(reqBody).
		SetSuccessResult(&result).
		Post(authURL)

	if err != nil {
		logger.LegacyPrintf("repository.claude_oauth", "[OAuth] Step 2 FAILED - Request error: %v", err)
		return "", fmt.Errorf("request failed: %w", err)
	}

	logger.LegacyPrintf("repository.claude_oauth", "[OAuth] Step 2 Response - Status: %d, Body: %s", resp.StatusCode, logredact.RedactJSON(resp.Bytes()))

	if !resp.IsSuccessState() {
		return "", fmt.Errorf("failed to get authorization code: status %d, body: %s", resp.StatusCode, resp.String())
	}

	if result.RedirectURI == "" {
		return "", fmt.Errorf("no redirect_uri in response")
	}

	parsedURL, err := url.Parse(result.RedirectURI)
	if err != nil {
		return "", fmt.Errorf("failed to parse redirect_uri: %w", err)
	}

	queryParams := parsedURL.Query()
	authCode := queryParams.Get("code")
	responseState := queryParams.Get("state")

	if authCode == "" {
		return "", fmt.Errorf("no authorization code in redirect_uri")
	}

	fullCode := authCode
	if responseState != "" {
		fullCode = authCode + "#" + responseState
	}

	logger.LegacyPrintf("repository.claude_oauth", "[OAuth] Step 2 SUCCESS - Got authorization code")
	return fullCode, nil
}

func (s *claudeOAuthService) ExchangeCodeForToken(ctx context.Context, code, codeVerifier, state, proxyURL string, isSetupToken bool) (*oauth.TokenResponse, error) {
	client, err := s.clientFactory(proxyURL)
	if err != nil {
		return nil, fmt.Errorf("create HTTP client: %w", err)
	}

	// Parse code which may contain state in format "authCode#state"
	authCode := code
	codeState := ""
	if idx := strings.Index(code, "#"); idx != -1 {
		authCode = code[:idx]
		codeState = code[idx+1:]
	}

	reqBody := map[string]any{
		"code":          authCode,
		"grant_type":    "authorization_code",
		"client_id":     oauth.ClientID,
		"redirect_uri":  oauth.RedirectURI,
		"code_verifier": codeVerifier,
	}

	if codeState != "" {
		reqBody["state"] = codeState
	}

	logger.LegacyPrintf("repository.claude_oauth", "[OAuth] Step 3: Exchanging code for token at %s", s.tokenURL)
	reqBodyJSON, _ := json.Marshal(logredact.RedactMap(reqBody))
	logger.LegacyPrintf("repository.claude_oauth", "[OAuth] Step 3 Request Body: %s", string(reqBodyJSON))

	var tokenResp oauth.TokenResponse

	resp, err := client.R().
		SetContext(ctx).
		SetHeader("Accept", "application/json, text/plain, */*").
		SetHeader("Accept-Encoding", axiosAcceptEncoding).
		SetHeader("Content-Type", "application/json").
		SetHeader("User-Agent", "axios/1.13.6").
		SetBody(reqBody).
		SetSuccessResult(&tokenResp).
		Post(s.tokenURL)

	if err != nil {
		logger.LegacyPrintf("repository.claude_oauth", "[OAuth] Step 3 FAILED - Request error: %v", err)
		return nil, fmt.Errorf("request failed: %w", err)
	}

	logger.LegacyPrintf("repository.claude_oauth", "[OAuth] Step 3 Response - Status: %d, Body: %s", resp.StatusCode, logredact.RedactJSON(resp.Bytes()))

	if !resp.IsSuccessState() {
		return nil, fmt.Errorf("token exchange failed: status %d, body: %s", resp.StatusCode, resp.String())
	}

	logger.LegacyPrintf("repository.claude_oauth", "[OAuth] Step 3 SUCCESS - Got access token")
	return &tokenResp, nil
}

func (s *claudeOAuthService) RefreshToken(ctx context.Context, refreshToken, proxyURL string) (*oauth.TokenResponse, error) {
	client, err := s.clientFactory(proxyURL)
	if err != nil {
		return nil, fmt.Errorf("create HTTP client: %w", err)
	}

	reqBody := map[string]any{
		"grant_type":    "refresh_token",
		"refresh_token": refreshToken,
		"client_id":     oauth.ClientID,
	}

	var tokenResp oauth.TokenResponse

	resp, err := client.R().
		SetContext(ctx).
		SetHeader("Accept", "application/json, text/plain, */*").
		SetHeader("Accept-Encoding", axiosAcceptEncoding).
		SetHeader("Content-Type", "application/json").
		SetHeader("User-Agent", "axios/1.13.6").
		SetBody(reqBody).
		SetSuccessResult(&tokenResp).
		Post(s.tokenURL)

	if err != nil {
		return nil, fmt.Errorf("request failed: %w", err)
	}

	if !resp.IsSuccessState() {
		return nil, fmt.Errorf("token refresh failed: status %d, body: %s", resp.StatusCode, resp.String())
	}

	return &tokenResp, nil
}

// createClaudeAIWebReqClient builds a Chrome-impersonated req/v3 client for
// claude.ai web endpoints (GetOrganizationUUID, GetAuthorizationCode).
// ImpersonateChrome() sets Chrome H2 settings/flow/pseudo-header order/priority
// and uTLS GREASE, upgraded to HelloChrome_Auto (Chrome 133+) with aligned
// Chrome 134 Client Hints and CORS Fetch Metadata.
func createClaudeAIWebReqClient(proxyURL string) (*req.Client, error) {
	trimmed, parsedProxy, err := proxyurl.Parse(proxyURL)
	if err != nil {
		return nil, err
	}

	client := req.C().
		ImpersonateChrome().
		SetTLSFingerprint(utls.HelloChrome_Auto).
		SetTimeout(60 * time.Second).
		DisableAutoDecompress().
		SetCookieJar(nil)

	// Replace ImpersonateChrome's document-navigation headers with Chrome 134
	// fetch/XHR Client Hints & Fetch Metadata matching claudeAIWebUserAgent.
	client.Headers.Del("upgrade-insecure-requests")
	client.Headers.Del("sec-fetch-user")
	client.Headers.Del("pragma")
	client.SetCommonHeaders(map[string]string{
		"sec-ch-ua":          claudeAIWebSecChUA,
		"sec-ch-ua-mobile":   "?0",
		"sec-ch-ua-platform": `"macOS"`,
		"sec-fetch-site":     "same-origin",
		"sec-fetch-mode":     "cors",
		"sec-fetch-dest":     "empty",
		"user-agent":         claudeAIWebUserAgent,
	})

	if parsedProxy != nil {
		// req/v3 uses SetTLSHandshake (not DialTLSContext) for SetTLSFingerprint,
		// so SetProxyURL preserves Chrome uTLS across http/https/socks5/socks5h proxies
		// while keeping plain http:// test servers working cleanly.
		client.SetProxyURL(trimmed)
	} else {
		client.SetProxy(nil)
	}

	// Use shared decompressResponseBody instead of req/v3's AutoDecompression
	// because req/v3@v3.59.0 decodes Content-Encoding: deflate with raw
	// flate.NewReader and fails on RFC 9110 zlib-wrapped deflate responses.
	client.GetTransport().WrapRoundTripFunc(func(rt http.RoundTripper) req.HttpRoundTripFunc {
		return func(r *http.Request) (*http.Response, error) {
			resp, err := rt.RoundTrip(r)
			if err == nil && resp != nil {
				decompressResponseBody(resp)
			}
			return resp, err
		}
	})

	return instrumentReqClient(client), nil
}

func createReqClient(proxyURL string) (*req.Client, error) {
	// 禁用 CookieJar，确保每次授权都是干净的会话。
	// 使用非浏览器 req.Client + Node.js 24.x uTLS 指纹，避免 ImpersonateChrome()
	// 注入过期的 Chrome/120 TLS 与 sec-ch-ua 请求头与 User-Agent: axios/1.13.6 冲突。
	client := req.C().
		SetTimeout(60 * time.Second).
		DisableAutoDecompress().
		SetCookieJar(nil) // 禁用 CookieJar

	trimmed, parsedProxy, err := proxyurl.Parse(proxyURL)
	if err != nil {
		return nil, err
	}
	scheme := ""
	if parsedProxy != nil {
		scheme = strings.ToLower(parsedProxy.Scheme)
	}
	switch scheme {
	case "", "http", "https", "socks5", "socks5h":
		dialTLS, dialErr := tlsfingerprint.NewDialTLSContext(tlsfingerprint.NodeJSDefaultProfile(), parsedProxy)
		if dialErr != nil {
			return nil, dialErr
		}
		client.GetTransport().DialTLSContext = dialTLS
		if parsedProxy != nil {
			// HTTPS requests tunnel through DialTLSContext (CONNECT/SOCKS5 + utls).
			// Preserve proxy routing for non-HTTPS requests so plain HTTP never dials direct.
			proxyCopy := *parsedProxy
			client.SetProxy(func(r *http.Request) (*url.URL, error) {
				if r != nil && r.URL != nil && strings.EqualFold(r.URL.Scheme, "https") {
					return nil, nil
				}
				return &proxyCopy, nil
			})
		} else {
			// Clear default http.ProxyFromEnvironment so HTTPS_PROXY in env does not
			// cause req/v3 to skip DialTLSContext and fall back to stdlib crypto/tls.
			client.SetProxy(nil)
		}
	default:
		if trimmed != "" {
			client.SetProxyURL(trimmed)
		}
	}

	// Use shared decompressResponseBody instead of req/v3's AutoDecompression
	// because req/v3@v3.59.0 decodes Content-Encoding: deflate with raw
	// flate.NewReader and fails on RFC 9110 zlib-wrapped deflate responses.
	client.GetTransport().WrapRoundTripFunc(func(rt http.RoundTripper) req.HttpRoundTripFunc {
		return func(r *http.Request) (*http.Response, error) {
			resp, err := rt.RoundTrip(r)
			if err == nil && resp != nil {
				decompressResponseBody(resp)
			}
			return resp, err
		}
	})

	return instrumentReqClient(client), nil
}
