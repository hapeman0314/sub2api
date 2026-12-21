package repository

import (
	"bytes"
	"compress/flate"
	"compress/gzip"
	"compress/zlib"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/oauth"
	"github.com/Wei-Shaw/sub2api/internal/pkg/servertiming"
	"github.com/imroc/req/v3"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
)

type ClaudeOAuthServiceSuite struct {
	suite.Suite
	client *claudeOAuthService
}

// requestCapture holds captured request data for assertions in the main goroutine.
type requestCapture struct {
	path        string
	method      string
	cookies     []*http.Cookie
	body        []byte
	bodyJSON    map[string]any
	contentType string
}

func newTestReqClient(rt http.RoundTripper) *req.Client {
	c := req.C()
	c.GetClient().Transport = rt
	return c
}

func (s *ClaudeOAuthServiceSuite) TestGetOrganizationUUID() {
	tests := []struct {
		name       string
		handler    http.HandlerFunc
		wantErr    bool
		errContain string
		wantUUID   string
		validate   func(captured requestCapture)
	}{
		{
			name: "success",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`[{"uuid":"org-1"}]`))
			},
			wantUUID: "org-1",
			validate: func(captured requestCapture) {
				require.Equal(s.T(), "/api/organizations", captured.path, "unexpected path")
				require.Len(s.T(), captured.cookies, 1, "expected 1 cookie")
				require.Equal(s.T(), "sessionKey", captured.cookies[0].Name)
				require.Equal(s.T(), "sess", captured.cookies[0].Value)
			},
		},
		{
			name: "non_200_returns_error",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte("unauthorized"))
			},
			wantErr:    true,
			errContain: "401",
		},
		{
			name: "invalid_json_returns_error",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte("not-json"))
			},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		s.Run(tt.name, func() {
			var captured requestCapture

			rt := newInProcessTransport(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				captured.path = r.URL.Path
				captured.cookies = r.Cookies()
				tt.handler(w, r)
			}), nil)

			client, ok := NewClaudeOAuthClient().(*claudeOAuthService)
			require.True(s.T(), ok, "type assertion failed")
			s.client = client
			s.client.baseURL = "http://in-process"
			s.client.webClientFactory = func(string) (*req.Client, error) { return newTestReqClient(rt), nil }

			got, err := s.client.GetOrganizationUUID(context.Background(), "sess", "")

			if tt.wantErr {
				require.Error(s.T(), err)
				if tt.errContain != "" {
					require.ErrorContains(s.T(), err, tt.errContain)
				}
				return
			}

			require.NoError(s.T(), err)
			require.Equal(s.T(), tt.wantUUID, got)
			if tt.validate != nil {
				tt.validate(captured)
			}
		})
	}
}

func (s *ClaudeOAuthServiceSuite) TestGetAuthorizationCode() {
	tests := []struct {
		name     string
		handler  http.HandlerFunc
		wantErr  bool
		wantCode string
		validate func(captured requestCapture)
	}{
		{
			name: "parses_redirect_uri",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]string{
					"redirect_uri": oauth.RedirectURI + "?code=AUTH&state=STATE",
				})
			},
			wantCode: "AUTH#STATE",
			validate: func(captured requestCapture) {
				require.True(s.T(), strings.HasPrefix(captured.path, "/v1/oauth/") && strings.HasSuffix(captured.path, "/authorize"), "unexpected path: %s", captured.path)
				require.Equal(s.T(), http.MethodPost, captured.method, "expected POST")
				require.Len(s.T(), captured.cookies, 1, "expected 1 cookie")
				require.Equal(s.T(), "sess", captured.cookies[0].Value)
				require.Equal(s.T(), "org-1", captured.bodyJSON["organization_uuid"])
				require.Equal(s.T(), oauth.ClientID, captured.bodyJSON["client_id"])
				require.Equal(s.T(), oauth.RedirectURI, captured.bodyJSON["redirect_uri"])
				require.Equal(s.T(), "st", captured.bodyJSON["state"])
			},
		},
		{
			name: "missing_code_returns_error",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]string{
					"redirect_uri": oauth.RedirectURI + "?state=STATE", // no code
				})
			},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		s.Run(tt.name, func() {
			var captured requestCapture

			rt := newInProcessTransport(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				captured.path = r.URL.Path
				captured.method = r.Method
				captured.cookies = r.Cookies()
				captured.body, _ = io.ReadAll(r.Body)
				_ = json.Unmarshal(captured.body, &captured.bodyJSON)
				tt.handler(w, r)
			}), nil)

			client, ok := NewClaudeOAuthClient().(*claudeOAuthService)
			require.True(s.T(), ok, "type assertion failed")
			s.client = client
			s.client.baseURL = "http://in-process"
			s.client.webClientFactory = func(string) (*req.Client, error) { return newTestReqClient(rt), nil }

			code, err := s.client.GetAuthorizationCode(context.Background(), "sess", "org-1", oauth.ScopeInference, "cc", "st", "")

			if tt.wantErr {
				require.Error(s.T(), err)
				return
			}

			require.NoError(s.T(), err)
			require.Equal(s.T(), tt.wantCode, code)
			if tt.validate != nil {
				tt.validate(captured)
			}
		})
	}
}

func (s *ClaudeOAuthServiceSuite) TestExchangeCodeForToken() {
	tests := []struct {
		name         string
		handler      http.HandlerFunc
		code         string
		isSetupToken bool
		wantErr      bool
		wantResp     *oauth.TokenResponse
		validate     func(captured requestCapture)
	}{
		{
			name: "sends_state_when_embedded",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(oauth.TokenResponse{
					AccessToken:  "at",
					TokenType:    "bearer",
					ExpiresIn:    3600,
					RefreshToken: "rt",
					Scope:        "s",
				})
			},
			code:         "AUTH#STATE2",
			isSetupToken: false,
			wantResp: &oauth.TokenResponse{
				AccessToken:  "at",
				RefreshToken: "rt",
			},
			validate: func(captured requestCapture) {
				require.Equal(s.T(), http.MethodPost, captured.method, "expected POST")
				require.True(s.T(), strings.HasPrefix(captured.contentType, "application/json"), "unexpected content-type")
				require.Equal(s.T(), "AUTH", captured.bodyJSON["code"])
				require.Equal(s.T(), "STATE2", captured.bodyJSON["state"])
				require.Equal(s.T(), oauth.ClientID, captured.bodyJSON["client_id"])
				require.Equal(s.T(), oauth.RedirectURI, captured.bodyJSON["redirect_uri"])
				require.Equal(s.T(), "ver", captured.bodyJSON["code_verifier"])
				// Regular OAuth should not include expires_in
				require.Nil(s.T(), captured.bodyJSON["expires_in"], "regular OAuth should not include expires_in")
			},
		},
		{
			name: "setup_token_omits_expires_in",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(oauth.TokenResponse{
					AccessToken: "at",
					TokenType:   "bearer",
					ExpiresIn:   31536000,
				})
			},
			code:         "AUTH",
			isSetupToken: true,
			wantResp: &oauth.TokenResponse{
				AccessToken: "at",
			},
			validate: func(captured requestCapture) {
				require.Nil(s.T(), captured.bodyJSON["expires_in"], "setup token should not include expires_in")
			},
		},
		{
			name: "non_200_returns_error",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte("bad request"))
			},
			code:         "AUTH",
			isSetupToken: false,
			wantErr:      true,
		},
	}

	for _, tt := range tests {
		s.Run(tt.name, func() {
			var captured requestCapture

			rt := newInProcessTransport(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				captured.method = r.Method
				captured.contentType = r.Header.Get("Content-Type")
				captured.body, _ = io.ReadAll(r.Body)
				_ = json.Unmarshal(captured.body, &captured.bodyJSON)
				tt.handler(w, r)
			}), nil)

			client, ok := NewClaudeOAuthClient().(*claudeOAuthService)
			require.True(s.T(), ok, "type assertion failed")
			s.client = client
			s.client.tokenURL = "http://in-process/token"
			s.client.clientFactory = func(string) (*req.Client, error) { return newTestReqClient(rt), nil }

			resp, err := s.client.ExchangeCodeForToken(context.Background(), tt.code, "ver", "", "", tt.isSetupToken)

			if tt.wantErr {
				require.Error(s.T(), err)
				return
			}

			require.NoError(s.T(), err)
			require.Equal(s.T(), tt.wantResp.AccessToken, resp.AccessToken)
			require.Equal(s.T(), tt.wantResp.RefreshToken, resp.RefreshToken)
			if tt.validate != nil {
				tt.validate(captured)
			}
		})
	}
}

func (s *ClaudeOAuthServiceSuite) TestRefreshToken() {
	tests := []struct {
		name     string
		handler  http.HandlerFunc
		wantErr  bool
		wantResp *oauth.TokenResponse
		validate func(captured requestCapture)
	}{
		{
			name: "sends_json_format",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(oauth.TokenResponse{
					AccessToken:  "new_access_token",
					TokenType:    "bearer",
					ExpiresIn:    28800,
					RefreshToken: "new_refresh_token",
					Scope:        "user:profile user:inference",
				})
			},
			wantResp: &oauth.TokenResponse{
				AccessToken:  "new_access_token",
				RefreshToken: "new_refresh_token",
			},
			validate: func(captured requestCapture) {
				require.Equal(s.T(), http.MethodPost, captured.method, "expected POST")
				// 验证使用 JSON 格式（不是 form 格式）
				require.True(s.T(), strings.HasPrefix(captured.contentType, "application/json"),
					"expected JSON content-type, got: %s", captured.contentType)
				// 验证 JSON body 内容
				require.Equal(s.T(), "refresh_token", captured.bodyJSON["grant_type"])
				require.Equal(s.T(), "rt", captured.bodyJSON["refresh_token"])
				require.Equal(s.T(), oauth.ClientID, captured.bodyJSON["client_id"])
			},
		},
		{
			name: "returns_new_refresh_token",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(oauth.TokenResponse{
					AccessToken:  "at",
					TokenType:    "bearer",
					ExpiresIn:    28800,
					RefreshToken: "rotated_rt", // Anthropic rotates refresh tokens
				})
			},
			wantResp: &oauth.TokenResponse{
				AccessToken:  "at",
				RefreshToken: "rotated_rt",
			},
		},
		{
			name: "non_200_returns_error",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
			},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		s.Run(tt.name, func() {
			var captured requestCapture

			rt := newInProcessTransport(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				captured.method = r.Method
				captured.contentType = r.Header.Get("Content-Type")
				captured.body, _ = io.ReadAll(r.Body)
				_ = json.Unmarshal(captured.body, &captured.bodyJSON)
				tt.handler(w, r)
			}), nil)

			client, ok := NewClaudeOAuthClient().(*claudeOAuthService)
			require.True(s.T(), ok, "type assertion failed")
			s.client = client
			s.client.tokenURL = "http://in-process/token"
			s.client.clientFactory = func(string) (*req.Client, error) { return newTestReqClient(rt), nil }

			resp, err := s.client.RefreshToken(context.Background(), "rt", "")

			if tt.wantErr {
				require.Error(s.T(), err)
				return
			}

			require.NoError(s.T(), err)
			require.Equal(s.T(), tt.wantResp.AccessToken, resp.AccessToken)
			require.Equal(s.T(), tt.wantResp.RefreshToken, resp.RefreshToken)
			if tt.validate != nil {
				tt.validate(captured)
			}
		})
	}
}

func TestClaudeOAuthServiceSuite(t *testing.T) {
	suite.Run(t, new(ClaudeOAuthServiceSuite))
}

func TestClaudeOAuthCreateReqClient_NoSecChUAAndUsesUTLS(t *testing.T) {
	client, err := createReqClient("")
	require.NoError(t, err)
	require.NotNil(t, client)
	require.Equal(t, 60*time.Second, client.GetClient().Timeout)
	require.Nil(t, client.GetClient().Jar, "CookieJar should be disabled")
	require.NotNil(t, client.GetTransport().DialTLSContext, "direct client should attach Node.js uTLS DialTLSContext")
	require.NotContains(t, client.Headers.Get("User-Agent"), "Chrome/")
	for key := range client.Headers {
		lower := strings.ToLower(key)
		require.False(t, strings.HasPrefix(lower, "sec-ch-ua"), "unexpected browser header %q", key)
		require.False(t, strings.HasPrefix(lower, "sec-fetch-"), "unexpected browser header %q", key)
	}

	var capturedHeaders http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedHeaders = r.Header.Clone()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(oauth.TokenResponse{
			AccessToken:  "access-token",
			TokenType:    "bearer",
			ExpiresIn:    3600,
			RefreshToken: "refresh-token",
		})
	}))
	defer srv.Close()

	svc, ok := NewClaudeOAuthClient().(*claudeOAuthService)
	require.True(t, ok)
	svc.tokenURL = srv.URL + "/v1/oauth/token"

	collector := servertiming.New(time.Now())
	ctx := servertiming.WithCollector(context.Background(), collector)

	tokenResp, err := svc.RefreshToken(ctx, "rt-1", "")
	require.NoError(t, err)
	require.Equal(t, "access-token", tokenResp.AccessToken)
	require.Equal(t, "axios/1.13.6", capturedHeaders.Get("User-Agent"))
	require.Equal(t, axiosAcceptEncoding, capturedHeaders.Get("Accept-Encoding"))
	for key := range capturedHeaders {
		lower := strings.ToLower(key)
		require.False(t, strings.HasPrefix(lower, "sec-ch-ua"), "token request must not send %q", key)
		require.False(t, strings.HasPrefix(lower, "sec-fetch-"), "token request must not send %q", key)
	}
	require.Contains(t, collector.HeaderValue(time.Now(), "bypass"), "dep_http;dur=")

	for _, proxyURL := range []string{"http://127.0.0.1:8080", "socks5://127.0.0.1:1080", "socks5h://127.0.0.1:1080"} {
		proxied, err := createReqClient(proxyURL)
		require.NoError(t, err, proxyURL)
		require.NotNil(t, proxied.GetTransport().DialTLSContext, "proxy %s should configure uTLS DialTLSContext", proxyURL)
		require.NotNil(t, proxied.GetTransport().Proxy, "proxy %s should configure conditional Proxy func", proxyURL)

		httpsReq := &http.Request{URL: &url.URL{Scheme: "https", Host: "claude.ai"}}
		resolvedHTTPS, err := proxied.GetTransport().Proxy(httpsReq)
		require.NoError(t, err)
		require.Nil(t, resolvedHTTPS, "https must return nil proxy so req/v3 invokes DialTLSContext")

		httpReq := &http.Request{URL: &url.URL{Scheme: "http", Host: "example.com"}}
		resolvedHTTP, err := proxied.GetTransport().Proxy(httpReq)
		require.NoError(t, err)
		require.NotNil(t, resolvedHTTP, "non-https must still route through proxy")
	}

	httpsProxy, err := createReqClient("https://127.0.0.1:8443")
	require.NoError(t, err)
	require.NotNil(t, httpsProxy.GetTransport().DialTLSContext, "https proxy should use HTTPSProxyDialer uTLS")
	require.NotNil(t, httpsProxy.GetTransport().Proxy)

	_, err = createReqClient("://invalid-proxy")
	require.Error(t, err)
}

func TestClaudeOAuthCreateReqClient_DirectIgnoresEnvHTTPSProxy(t *testing.T) {
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:9999")
	t.Setenv("https_proxy", "http://127.0.0.1:9999")

	client, err := createReqClient("")
	require.NoError(t, err)
	require.NotNil(t, client)
	require.Nil(t, client.GetTransport().Proxy, "direct client must clear default ProxyFromEnvironment so HTTPS_PROXY cannot bypass uTLS")
	require.NotNil(t, client.GetTransport().DialTLSContext)
}

func TestClaudeOAuthCreateWebReqClient_ImpersonatesChrome134AndSupportsProxiesAndLocalHTTP(t *testing.T) {
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:9999")
	t.Setenv("https_proxy", "http://127.0.0.1:9999")

	webClient, err := createClaudeAIWebReqClient("")
	require.NoError(t, err)
	require.NotNil(t, webClient)
	require.Nil(t, webClient.GetClient().Jar, "CookieJar should be disabled")
	require.Nil(t, webClient.GetTransport().Proxy, "direct web client must ignore env HTTPS_PROXY")
	require.Equal(t, claudeAIWebUserAgent, webClient.Headers.Get("user-agent"))
	require.Equal(t, claudeAIWebSecChUA, webClient.Headers.Get("sec-ch-ua"))
	require.Equal(t, "?0", webClient.Headers.Get("sec-ch-ua-mobile"))
	require.Equal(t, `"macOS"`, webClient.Headers.Get("sec-ch-ua-platform"))
	require.Equal(t, "same-origin", webClient.Headers.Get("sec-fetch-site"))
	require.Equal(t, "cors", webClient.Headers.Get("sec-fetch-mode"))
	require.Equal(t, "empty", webClient.Headers.Get("sec-fetch-dest"))
	require.Empty(t, webClient.Headers.Get("upgrade-insecure-requests"))
	require.Empty(t, webClient.Headers.Get("sec-fetch-user"))

	// Local http:// test server compatibility for both claude.ai web endpoints.
	var capturedOrgHeaders, capturedAuthHeaders http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/organizations":
			capturedOrgHeaders = r.Header.Clone()
			_, _ = w.Write([]byte(`[{"uuid":"org-chrome-1"}]`))
		case "/v1/oauth/org-chrome-1/authorize":
			capturedAuthHeaders = r.Header.Clone()
			_ = json.NewEncoder(w).Encode(map[string]string{
				"redirect_uri": oauth.RedirectURI + "?code=CODE1&state=ST1",
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	svc, ok := NewClaudeOAuthClient().(*claudeOAuthService)
	require.True(t, ok)
	svc.baseURL = srv.URL

	orgUUID, err := svc.GetOrganizationUUID(context.Background(), "sk-ant-sid01-test", "")
	require.NoError(t, err)
	require.Equal(t, "org-chrome-1", orgUUID)
	require.Equal(t, claudeAIWebUserAgent, capturedOrgHeaders.Get("User-Agent"))
	require.Equal(t, claudeAIWebSecChUA, capturedOrgHeaders.Get("Sec-Ch-Ua"))
	require.Equal(t, "cors", capturedOrgHeaders.Get("Sec-Fetch-Mode"))

	code, err := svc.GetAuthorizationCode(context.Background(), "sk-ant-sid01-test", orgUUID, oauth.ScopeInference, "cc", "ST1", "")
	require.NoError(t, err)
	require.Equal(t, "CODE1#ST1", code)
	require.Equal(t, claudeAIWebUserAgent, capturedAuthHeaders.Get("User-Agent"))
	require.Equal(t, claudeAIWebSecChUA, capturedAuthHeaders.Get("Sec-Ch-Ua"))
	require.Equal(t, "same-origin", capturedAuthHeaders.Get("Sec-Fetch-Site"))

	// Proxy schemes (http/https/socks5/socks5h) + invalid proxy validation.
	for _, proxyURL := range []string{"http://127.0.0.1:8080", "https://127.0.0.1:8443", "socks5://127.0.0.1:1080", "socks5h://127.0.0.1:1080"} {
		proxied, pErr := createClaudeAIWebReqClient(proxyURL)
		require.NoError(t, pErr, proxyURL)
		require.NotNil(t, proxied.GetTransport().Proxy, "proxy %s must configure Proxy func", proxyURL)
		resolved, rErr := proxied.GetTransport().Proxy(&http.Request{URL: &url.URL{Scheme: "https", Host: "claude.ai"}})
		require.NoError(t, rErr)
		require.NotNil(t, resolved)
	}
	_, err = createClaudeAIWebReqClient("://invalid-proxy")
	require.Error(t, err)
}

func TestClaudeOAuthService_AutoDecompressesGzipResponseWithExplicitAcceptEncoding(t *testing.T) {
	cases := []struct {
		name     string
		encoding string
		compress func(t *testing.T, payload []byte) []byte
	}{
		{
			name:     "gzip",
			encoding: "gzip",
			compress: func(t *testing.T, payload []byte) []byte {
				var buf bytes.Buffer
				gw := gzip.NewWriter(&buf)
				_, err := gw.Write(payload)
				require.NoError(t, err)
				require.NoError(t, gw.Close())
				return buf.Bytes()
			},
		},
		{
			name:     "RFC 9110 zlib deflate",
			encoding: "deflate",
			compress: func(t *testing.T, payload []byte) []byte {
				var buf bytes.Buffer
				zw := zlib.NewWriter(&buf)
				_, err := zw.Write(payload)
				require.NoError(t, err)
				require.NoError(t, zw.Close())
				return buf.Bytes()
			},
		},
		{
			name:     "legacy raw RFC 1951 deflate",
			encoding: "deflate",
			compress: func(t *testing.T, payload []byte) []byte {
				var buf bytes.Buffer
				fw, err := flate.NewWriter(&buf, flate.DefaultCompression)
				require.NoError(t, err)
				_, err = fw.Write(payload)
				require.NoError(t, err)
				require.NoError(t, fw.Close())
				return buf.Bytes()
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var seenAcceptEncoding string
			rawJSON, err := json.Marshal(oauth.TokenResponse{
				AccessToken:  "decoded-access-" + tc.name,
				TokenType:    "bearer",
				ExpiresIn:    3600,
				RefreshToken: "decoded-refresh-" + tc.name,
			})
			require.NoError(t, err)
			compressed := tc.compress(t, rawJSON)

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				seenAcceptEncoding = r.Header.Get("Accept-Encoding")
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Content-Encoding", tc.encoding)
				_, _ = w.Write(compressed)
			}))
			defer srv.Close()

			svc, ok := NewClaudeOAuthClient().(*claudeOAuthService)
			require.True(t, ok)
			svc.tokenURL = srv.URL + "/v1/oauth/token"

			resp, err := svc.RefreshToken(context.Background(), "rt-compressed", "")
			require.NoError(t, err)
			require.Equal(t, "gzip, deflate, br", seenAcceptEncoding)
			require.Equal(t, "decoded-access-"+tc.name, resp.AccessToken)
			require.Equal(t, "decoded-refresh-"+tc.name, resp.RefreshToken)
		})
	}
}
