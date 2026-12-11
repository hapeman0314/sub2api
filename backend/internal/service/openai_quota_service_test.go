package service

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/imroc/req/v3"
	"github.com/stretchr/testify/require"
)

type stubQuotaProxyRepo struct {
	ProxyRepository
	proxies map[int64]*Proxy
	err     error
}

func (r *stubQuotaProxyRepo) GetByID(_ context.Context, id int64) (*Proxy, error) {
	if r.err != nil {
		return nil, r.err
	}
	return r.proxies[id], nil
}

func TestOpenAIQuotaHeaders_DeBrowseredAndAccountIdentity(t *testing.T) {
	customUA := "codex_cli_rs/0.118.0 (Ubuntu 24.04.1; x86_64) xterm-256color"
	account := &Account{
		ID:       501,
		Platform: PlatformOpenAI,
		Type:     AccountTypeOAuth,
		Status:   StatusActive,
		Credentials: map[string]any{
			"chatgpt_account_id":         "workspace-501",
			"user_agent":                 customUA,
			"chatgpt_account_is_fedramp": true,
		},
	}
	repo := &stubQuotaAccountRepo{accounts: map[int64]*Account{account.ID: account}}
	tokens := &stubQuotaTokenCache{tokens: map[string]string{OpenAITokenCacheKey(account): "tok-501"}}

	var captured http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/backend-api/wham/usage" {
			captured = r.Header.Clone()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"plan_type":"pro"}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	svc := NewOpenAIQuotaService(repo, nil, NewOpenAITokenProvider(repo, tokens, nil), newQuotaRedirectingFactory(srv), nil)
	usage, err := svc.QueryUsage(context.Background(), account.ID)
	require.NoError(t, err)
	require.NotNil(t, usage)

	expectedUA := resolveCodexOutboundIdentity(customUA).userAgent
	require.Equal(t, expectedUA, captured.Get("User-Agent"))
	require.Equal(t, "Bearer tok-501", captured.Get("Authorization"))
	require.Equal(t, "workspace-501", captured.Get("ChatGPT-Account-ID"))
	require.Equal(t, "application/json", captured.Get("Accept"))
	require.Equal(t, "true", captured.Get("X-OpenAI-FedRAMP"))

	for _, forbidden := range []string{
		"OpenAI-Beta",
		"OAI-Language",
		"Originator",
		"Sec-Fetch-Site",
		"Sec-Fetch-Mode",
		"Sec-Fetch-Dest",
		"Priority",
	} {
		require.Empty(t, captured.Get(forbidden), "unexpected browser/desktop header %s", forbidden)
	}
}

func TestOpenAIQuotaHeaders_NilAccountFallsBackToCanonicalUA(t *testing.T) {
	svc := &OpenAIQuotaService{}
	headers, _, err := svc.buildCodexQuotaHeaders(context.Background(), 999, "tok", "acc-999", false)
	require.NoError(t, err)
	require.Equal(t, CodexCanonicalUserAgent(), headers["user-agent"])
	require.Equal(t, "Bearer tok", headers["authorization"])
	require.Equal(t, "acc-999", headers["chatgpt-account-id"])
	require.Equal(t, "application/json", headers["accept"])
	for _, forbidden := range []string{
		"openai-beta",
		"oai-language",
		"originator",
		"sec-fetch-site",
		"sec-fetch-mode",
		"sec-fetch-dest",
		"priority",
		"x-openai-fedramp",
	} {
		require.NotContains(t, headers, forbidden)
	}
}

func TestOpenAIQuotaService_PrefersCodexClientFactoryOverPrivacyFactory(t *testing.T) {
	account := &Account{
		ID:       502,
		Platform: PlatformOpenAI,
		Type:     AccountTypeOAuth,
		Status:   StatusActive,
		Credentials: map[string]any{
			"chatgpt_account_id": "workspace-502",
		},
	}
	repo := &stubQuotaAccountRepo{accounts: map[int64]*Account{account.ID: account}}
	tokens := &stubQuotaTokenCache{tokens: map[string]string{OpenAITokenCacheKey(account): "tok-502"}}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"plan_type":"plus"}`))
	}))
	defer srv.Close()

	privacyCalled := false
	privacyFactory := func(_ string) (*req.Client, error) {
		privacyCalled = true
		return nil, errors.New("privacy factory must not be used when codexClientFactory is set")
	}
	codexCalled := false
	redirectFactory := newQuotaRedirectingFactory(srv)
	codexFactory := func(proxyURL string) (*req.Client, error) {
		codexCalled = true
		return redirectFactory(proxyURL)
	}

	svc := NewOpenAIQuotaService(repo, nil, NewOpenAITokenProvider(repo, tokens, nil), privacyFactory, nil)
	svc.SetCodexClientFactory(codexFactory)

	usage, err := svc.QueryUsage(context.Background(), account.ID)
	require.NoError(t, err)
	require.NotNil(t, usage)
	require.True(t, codexCalled)
	require.False(t, privacyCalled)
}

func TestPrepareUpstreamCall_FailClosedProxyResolution(t *testing.T) {
	proxyID := int64(77)

	baseAccount := func(proxy *Proxy) *Account {
		return &Account{
			ID:       600,
			Platform: PlatformOpenAI,
			Type:     AccountTypeOAuth,
			Status:   StatusActive,
			ProxyID:  &proxyID,
			Proxy:    proxy,
			Credentials: map[string]any{
				"chatgpt_account_id": "workspace-proxy-test",
			},
		}
	}

	tests := []struct {
		name           string
		account        *Account
		proxyRepo      ProxyRepository
		wantSecretsOut []string
	}{
		{
			name:      "proxy repo nil with non-nil ProxyID fails closed",
			account:   baseAccount(nil),
			proxyRepo: nil,
		},
		{
			name:      "proxy repo lookup error fails closed",
			account:   baseAccount(nil),
			proxyRepo: &stubQuotaProxyRepo{err: errors.New("db timeout")},
		},
		{
			name:      "proxy repo returns nil proxy fails closed",
			account:   baseAccount(nil),
			proxyRepo: &stubQuotaProxyRepo{proxies: map[int64]*Proxy{}},
		},
		{
			name:      "stale cached proxy with mismatched ID fails closed when repo cannot load bound proxy",
			account:   baseAccount(&Proxy{ID: proxyID + 99, Protocol: "http", Host: "stale-proxy.internal", Port: 8080}),
			proxyRepo: &stubQuotaProxyRepo{proxies: map[int64]*Proxy{}},
		},
		{
			name:    "eager proxy with empty host fails closed",
			account: baseAccount(&Proxy{ID: proxyID, Protocol: "http", Host: "", Port: 8080}),
		},
		{
			name: "invalid proxy scheme never leaks credentials or raw URL",
			account: baseAccount(&Proxy{
				ID:       proxyID,
				Protocol: "ftp",
				Host:     "secret-proxy.internal",
				Port:     9000,
				Username: "proxyuser",
				Password: "super-secret-password",
			}),
			wantSecretsOut: []string{"proxyuser", "super-secret-password", "secret-proxy.internal"},
		},
		{
			name:    "repo proxy with invalid scheme control char fails url.Parse without leaking credentials",
			account: baseAccount(nil),
			proxyRepo: &stubQuotaProxyRepo{proxies: map[int64]*Proxy{
				proxyID: {
					ID:       proxyID,
					Protocol: "bad\nscheme",
					Host:     "proxy.internal",
					Port:     8080,
					Username: "alice",
					Password: "s3cr3t-value",
				},
			}},
			wantSecretsOut: []string{"alice", "s3cr3t-value", "proxy.internal"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			repo := &stubQuotaAccountRepo{accounts: map[int64]*Account{tc.account.ID: tc.account}}
			tokens := &stubQuotaTokenCache{tokens: map[string]string{OpenAITokenCacheKey(tc.account): "tok-proxy"}}
			clientCalled := false
			svc := NewOpenAIQuotaService(repo, tc.proxyRepo, NewOpenAITokenProvider(repo, tokens, nil), func(_ string) (*req.Client, error) {
				clientCalled = true
				return req.C(), nil
			}, nil)

			_, err := svc.QueryUsage(context.Background(), tc.account.ID)
			require.Error(t, err)
			require.Equal(t, http.StatusBadGateway, infraerrors.Code(err))
			require.Equal(t, "OPENAI_QUOTA_PROXY_UNAVAILABLE", infraerrors.Reason(err))
			require.False(t, clientCalled, "fail-closed proxy failure must never invoke client factory or fall back to direct IP")

			msg := strings.ToLower(err.Error())
			for _, secret := range tc.wantSecretsOut {
				require.NotContains(t, msg, strings.ToLower(secret))
			}
		})
	}

	t.Run("valid socks5 proxy upgrades to socks5h", func(t *testing.T) {
		acc := baseAccount(nil)
		repo := &stubQuotaAccountRepo{accounts: map[int64]*Account{acc.ID: acc}}
		proxyRepo := &stubQuotaProxyRepo{proxies: map[int64]*Proxy{
			proxyID: {
				ID:       proxyID,
				Protocol: "socks5",
				Host:     "127.0.0.1",
				Port:     1080,
			},
		}}
		tokens := &stubQuotaTokenCache{tokens: map[string]string{OpenAITokenCacheKey(acc): "tok-proxy"}}
		svc := NewOpenAIQuotaService(repo, proxyRepo, NewOpenAITokenProvider(repo, tokens, nil), func(_ string) (*req.Client, error) {
			return req.C(), nil
		}, nil)

		_, _, gotProxyURL, _, err := svc.prepareUpstreamCall(context.Background(), acc.ID)
		require.NoError(t, err)
		require.Equal(t, "socks5h://127.0.0.1:1080", gotProxyURL)
	})
}
