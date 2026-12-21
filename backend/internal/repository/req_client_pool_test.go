package repository

import (
	"context"
	"crypto/x509"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
	"unsafe"

	"github.com/Wei-Shaw/sub2api/internal/pkg/servertiming"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/imroc/req/v3"
	"github.com/stretchr/testify/require"
)

func forceHTTPVersion(t *testing.T, client *req.Client) string {
	t.Helper()
	transport := client.GetTransport()
	field := reflect.ValueOf(transport).Elem().FieldByName("forceHttpVersion")
	require.True(t, field.IsValid(), "forceHttpVersion field not found")
	require.True(t, field.CanAddr(), "forceHttpVersion field not addressable")
	return reflect.NewAt(field.Type(), unsafe.Pointer(field.UnsafeAddr())).Elem().String()
}

func TestGetSharedReqClient_ForceHTTP2SeparatesCache(t *testing.T) {
	sharedReqClients = sync.Map{}
	base := reqClientOptions{
		ProxyURL: "http://proxy.local:8080",
		Timeout:  time.Second,
	}
	clientDefault, err := getSharedReqClient(base)
	require.NoError(t, err)

	force := base
	force.ForceHTTP2 = true
	clientForce, err := getSharedReqClient(force)
	require.NoError(t, err)

	require.NotSame(t, clientDefault, clientForce)
	require.NotEqual(t, buildReqClientKey(base), buildReqClientKey(force))
}

func TestGetSharedReqClient_ReuseCachedClient(t *testing.T) {
	sharedReqClients = sync.Map{}
	opts := reqClientOptions{
		ProxyURL: "http://proxy.local:8080",
		Timeout:  2 * time.Second,
	}
	first, err := getSharedReqClient(opts)
	require.NoError(t, err)
	second, err := getSharedReqClient(opts)
	require.NoError(t, err)
	require.Same(t, first, second)
}

func TestGetSharedReqClient_IgnoresNonClientCache(t *testing.T) {
	sharedReqClients = sync.Map{}
	opts := reqClientOptions{
		ProxyURL: " http://proxy.local:8080 ",
		Timeout:  3 * time.Second,
	}
	key := buildReqClientKey(opts)
	sharedReqClients.Store(key, "invalid")

	client, err := getSharedReqClient(opts)
	require.NoError(t, err)

	require.NotNil(t, client)
	loaded, ok := sharedReqClients.Load(key)
	require.True(t, ok)
	require.IsType(t, "invalid", loaded)
}

func TestGetSharedReqClient_ImpersonateAndProxy(t *testing.T) {
	sharedReqClients = sync.Map{}
	opts := reqClientOptions{
		ProxyURL:    "  http://proxy.local:8080  ",
		Timeout:     4 * time.Second,
		Impersonate: true,
	}
	client, err := getSharedReqClient(opts)
	require.NoError(t, err)

	require.NotNil(t, client)
	require.Equal(t, "http://proxy.local:8080|4s|true|false", buildReqClientKey(opts))
}

func TestGetSharedReqClient_InvalidProxyURL(t *testing.T) {
	sharedReqClients = sync.Map{}
	opts := reqClientOptions{
		ProxyURL: "://missing-scheme",
		Timeout:  time.Second,
	}
	_, err := getSharedReqClient(opts)
	require.Error(t, err)
	require.Contains(t, err.Error(), "invalid proxy URL")
}

func TestGetSharedReqClient_ProxyURLMissingHost(t *testing.T) {
	sharedReqClients = sync.Map{}
	opts := reqClientOptions{
		ProxyURL: "http://",
		Timeout:  time.Second,
	}
	_, err := getSharedReqClient(opts)
	require.Error(t, err)
	require.Contains(t, err.Error(), "proxy URL missing host")
}

func TestCreateOpenAIReqClient_Timeout120Seconds(t *testing.T) {
	sharedReqClients = sync.Map{}
	client, err := createOpenAIReqClient("http://proxy.local:8080")
	require.NoError(t, err)
	require.Equal(t, 120*time.Second, client.GetClient().Timeout)
}

func TestCreateGeminiReqClient_ForceHTTP2Disabled(t *testing.T) {
	sharedReqClients = sync.Map{}
	client, err := createGeminiReqClient("http://proxy.local:8080")
	require.NoError(t, err)
	require.Equal(t, "", forceHTTPVersion(t, client))
}

func TestInstrumentReqClientRecordsDependency(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	collector := servertiming.New(time.Now())
	ctx := servertiming.WithCollector(context.Background(), collector)
	client := instrumentReqClient(req.C())
	response, err := client.R().SetContext(ctx).Get(server.URL)
	require.NoError(t, err)
	require.Equal(t, http.StatusNoContent, response.StatusCode)

	header := collector.HeaderValue(time.Now(), "bypass")
	require.True(t, strings.Contains(header, "dep_http;dur="), header)
}

func TestGetSharedReqClient_ImpersonateUsesFirefoxFingerprint(t *testing.T) {
	sharedReqClients = sync.Map{}
	client, err := getSharedReqClient(reqClientOptions{Timeout: time.Second, Impersonate: true})
	require.NoError(t, err)
	// chatgpt.com 的 Cloudflare 会质询 req 内置的 Chrome/120 伪装，必须保持 Firefox 指纹。
	require.Contains(t, client.Headers.Get("User-Agent"), "Firefox/")
	require.NotContains(t, client.Headers.Get("User-Agent"), "Chrome/")
}

func TestCreateCodexBackendReqClient_NonBrowserHTTP2WithCodexTLS(t *testing.T) {
	sharedReqClients = sync.Map{}
	client, err := CreateCodexBackendReqClient("")
	require.NoError(t, err)
	require.NotNil(t, client)
	require.Equal(t, 30*time.Second, client.GetClient().Timeout)
	require.Contains(t, forceHTTPVersion(t, client), "2")
	require.NotNil(t, client.GetTransport().DialTLSContext)

	// Must not carry browser impersonation headers.
	require.NotContains(t, client.Headers.Get("User-Agent"), "Firefox/")
	require.NotContains(t, client.Headers.Get("User-Agent"), "Chrome/")
	for key := range client.Headers {
		lower := strings.ToLower(key)
		require.False(t, strings.HasPrefix(lower, "sec-fetch-"), "unexpected browser header %s", key)
		require.False(t, strings.HasPrefix(lower, "sec-ch-ua"), "unexpected client hint header %s", key)
	}

	// Reuses cached Codex client, and stays separate from CreatePrivacyReqClient.
	again, err := CreateCodexBackendReqClient("")
	require.NoError(t, err)
	require.Same(t, client, again)

	privacyClient, err := CreatePrivacyReqClient("")
	require.NoError(t, err)
	require.NotSame(t, client, privacyClient)
	require.Contains(t, privacyClient.Headers.Get("User-Agent"), "Firefox/")
}

func TestCreateCodexBackendReqClient_ProxySchemes(t *testing.T) {
	httpsReq, err := http.NewRequest(http.MethodGet, "https://chatgpt.com/backend-api/wham/usage", nil)
	require.NoError(t, err)
	httpReq, err := http.NewRequest(http.MethodGet, "http://example.com/health", nil)
	require.NoError(t, err)

	for _, tc := range []struct {
		name              string
		proxyURL          string
		wantDialTLS       bool
		wantHTTPSProxyURL string
		wantHTTPProxyURL  string
	}{
		{
			name:              "http proxy uses DialTLSContext for https",
			proxyURL:          "http://proxy.local:8080",
			wantDialTLS:       true,
			wantHTTPSProxyURL: "",
			wantHTTPProxyURL:  "http://proxy.local:8080",
		},
		{
			name:              "socks5 proxy upgrades to socks5h and uses DialTLSContext for https",
			proxyURL:          "socks5://proxy.local:1080",
			wantDialTLS:       true,
			wantHTTPSProxyURL: "",
			wantHTTPProxyURL:  "socks5h://proxy.local:1080",
		},
		{
			name:              "https proxy uses HTTPSProxyDialer DialTLSContext for https",
			proxyURL:          "https://proxy.local:8443",
			wantDialTLS:       true,
			wantHTTPSProxyURL: "",
			wantHTTPProxyURL:  "https://proxy.local:8443",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sharedReqClients = sync.Map{}
			client, err := CreateCodexBackendReqClient(tc.proxyURL)
			require.NoError(t, err)
			if tc.wantDialTLS {
				require.NotNil(t, client.GetTransport().DialTLSContext)
			} else {
				require.Nil(t, client.GetTransport().DialTLSContext)
			}
			proxyFn := client.GetTransport().Proxy
			require.NotNil(t, proxyFn)

			gotHTTPS, err := proxyFn(httpsReq)
			require.NoError(t, err)
			require.Equal(t, tc.wantHTTPSProxyURL, proxyURLString(gotHTTPS))

			gotHTTP, err := proxyFn(httpReq)
			require.NoError(t, err)
			require.Equal(t, tc.wantHTTPProxyURL, proxyURLString(gotHTTP))
		})
	}

	t.Run("invalid proxy URL fails fast", func(t *testing.T) {
		sharedReqClients = sync.Map{}
		_, err := CreateCodexBackendReqClient("://bad-proxy")
		require.Error(t, err)
	})
}

func proxyURLString(u *url.URL) string {
	if u == nil {
		return ""
	}
	return u.String()
}

func TestCreateCodexBackendReqClient_ServerTimingAndNoBrowserWireHeaders(t *testing.T) {
	sharedReqClients = sync.Map{}
	t.Cleanup(func() { sharedReqClients = sync.Map{} })

	var captured http.Header
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		captured = r.Header.Clone()
		w.WriteHeader(http.StatusNoContent)
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()

	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())

	client, err := CreateCodexBackendReqClient("")
	require.NoError(t, err)

	profile := tlsfingerprint.CodexRustlsProfile()
	profile.RootCAs = roots
	dialTLS, err := tlsfingerprint.NewDialTLSContext(profile, nil)
	require.NoError(t, err)
	client.GetTransport().DialTLSContext = dialTLS

	collector := servertiming.New(time.Now())
	ctx := servertiming.WithCollector(context.Background(), collector)
	resp, err := client.R().
		SetContext(ctx).
		SetHeader("User-Agent", "codex_cli_rs/0.118.0 (Mac OS 15.3.0; arm64) Apple_Terminal/455").
		Get(server.URL)
	require.NoError(t, err)
	require.Equal(t, http.StatusNoContent, resp.StatusCode)

	require.Contains(t, collector.HeaderValue(time.Now(), "bypass"), "dep_http;dur=")
	require.Equal(t, "codex_cli_rs/0.118.0 (Mac OS 15.3.0; arm64) Apple_Terminal/455", captured.Get("User-Agent"))
	for key := range captured {
		lower := strings.ToLower(key)
		require.False(t, strings.HasPrefix(lower, "sec-fetch-"), "unexpected sec-fetch header: %s", key)
		require.False(t, strings.HasPrefix(lower, "sec-ch-ua"), "unexpected sec-ch-ua header: %s", key)
	}
}

func TestCreateCodexBackendReqClient_HTTPSNegotiatesHTTP2EndToEnd(t *testing.T) {
	sharedReqClients = sync.Map{}
	t.Cleanup(func() { sharedReqClients = sync.Map{} })

	var (
		gotProto   string
		gotALPN    string
		gotHeaders http.Header
	)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotProto = r.Proto
		if r.TLS != nil {
			gotALPN = r.TLS.NegotiatedProtocol
		}
		gotHeaders = r.Header.Clone()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()

	roots := x509.NewCertPool()
	roots.AddCert(srv.Certificate())

	client, err := CreateCodexBackendReqClient("")
	require.NoError(t, err)

	profile := tlsfingerprint.CodexRustlsProfile()
	profile.RootCAs = roots
	dialTLS, err := tlsfingerprint.NewDialTLSContext(profile, nil)
	require.NoError(t, err)
	client.GetTransport().DialTLSContext = dialTLS

	resp, err := client.R().
		SetHeader("User-Agent", "codex_cli_rs/0.118.0 (Mac OS 15.3.0; arm64) Apple_Terminal/455").
		Get(srv.URL)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, `{"ok":true}`, resp.String())
	require.Equal(t, "HTTP/2.0", gotProto)
	require.Equal(t, "h2", gotALPN)
	for key := range gotHeaders {
		lower := strings.ToLower(key)
		require.False(t, strings.HasPrefix(lower, "sec-fetch-"), "unexpected sec-fetch header: %s", key)
		require.False(t, strings.HasPrefix(lower, "sec-ch-ua"), "unexpected sec-ch-ua header: %s", key)
	}
}

func TestCreateCodexBackendReqClient_DirectIgnoresEnvProxy(t *testing.T) {
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	sharedReqClients = sync.Map{}
	t.Cleanup(func() { sharedReqClients = sync.Map{} })

	client, err := CreateCodexBackendReqClient("")
	require.NoError(t, err)
	require.NotNil(t, client.GetTransport().DialTLSContext)
	require.Nil(t, client.GetTransport().Proxy, "direct Codex client must clear http.ProxyFromEnvironment so env proxies never bypass uTLS")
}

func TestGetSharedReqClient_DisablesCookieJarAndIsolatesAccounts(t *testing.T) {
	sharedReqClients = sync.Map{}
	t.Cleanup(func() { sharedReqClients = sync.Map{} })

	var receivedCookies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedCookies = append(receivedCookies, r.Header.Get("Cookie"))
		http.SetCookie(w, &http.Cookie{Name: "__cf_bm", Value: "leaked_token"})
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	for _, tc := range []struct {
		name        string
		impersonate bool
	}{
		{name: "standard", impersonate: false},
		{name: "firefox_impersonate", impersonate: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			receivedCookies = nil
			client, err := getSharedReqClient(reqClientOptions{
				Timeout:     5 * time.Second,
				Impersonate: tc.impersonate,
			})
			require.NoError(t, err)
			require.Nil(t, client.GetClient().Jar, "shared req client must disable CookieJar to prevent cross-account cookie leakage")

			_, err = client.R().Get(srv.URL)
			require.NoError(t, err)
			_, err = client.R().Get(srv.URL)
			require.NoError(t, err)
			require.Equal(t, []string{"", ""}, receivedCookies, "cookies set by upstream must not be echoed on subsequent requests")
		})
	}

	acct1A, err := CreateCodexBackendReqClientForAccount(101, "")
	require.NoError(t, err)
	acct1B, err := CreateCodexBackendReqClientForAccount(101, "")
	require.NoError(t, err)
	acct2, err := CreateCodexBackendReqClientForAccount(202, "")
	require.NoError(t, err)
	require.Same(t, acct1A, acct1B)
	require.NotSame(t, acct1A, acct2, "distinct accounts must use isolated req clients")

	oauth1A, err := createOpenAIOAuthReqClientForAccount("http://proxy.local:8080", "app_codex", "https://auth.openai.com/oauth/token", 101)
	require.NoError(t, err)
	oauth1B, err := createOpenAIOAuthReqClientForAccount("http://proxy.local:8080", "app_codex", "https://auth.openai.com/oauth/token", 101)
	require.NoError(t, err)
	oauth2, err := createOpenAIOAuthReqClientForAccount("http://proxy.local:8080", "app_codex", "https://auth.openai.com/oauth/token", 202)
	require.NoError(t, err)
	require.Same(t, oauth1A, oauth1B, "same account should reuse its OAuth req.Client")
	require.NotSame(t, oauth1A, oauth2, "distinct accounts sharing a proxy must not share an OAuth req.Client pool")
}
