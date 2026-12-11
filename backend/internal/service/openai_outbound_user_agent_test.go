package service

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// observeOutboundUserAgent sends a built request's method and headers to a real
// httptest.Server so net/http's default User-Agent injection (Go-http-client/1.1)
// is actually exercised on the wire.
func observeOutboundUserAgent(t *testing.T, req *http.Request) http.Header {
	t.Helper()
	gotCh := make(chan http.Header, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotCh <- r.Header.Clone()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	wireReq, err := http.NewRequestWithContext(context.Background(), req.Method, srv.URL, http.NoBody)
	require.NoError(t, err)
	wireReq.Header = req.Header.Clone()

	resp, err := srv.Client().Do(wireReq)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	return <-gotCh
}

func newOutboundUATestAccount(accountType string) *Account {
	return &Account{
		ID:          9401,
		Platform:    PlatformOpenAI,
		Type:        accountType,
		Status:      StatusActive,
		Schedulable: true,
		Concurrency: 1,
		Credentials: map[string]any{
			"access_token":       "offline-token",
			"chatgpt_account_id": "offline-chatgpt-account",
		},
	}
}

func newOutboundUAGinContext(method, path, clientUA string) *gin.Context {
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	req := httptest.NewRequest(method, path, http.NoBody)
	if clientUA != "" {
		req.Header.Set("User-Agent", clientUA)
	}
	req.Header.Set("Accept-Language", "zh-CN")
	c.Request = req
	return c
}

func TestOutboundUserAgent_AlphaSearchNeverLeaksClientOrGoDefaultUA(t *testing.T) {
	const rawClientUA = "curl/8.5.0"

	for _, accountType := range []string{AccountTypeOAuth, AccountTypeSetupToken} {
		t.Run(accountType, func(t *testing.T) {
			svc := &OpenAIGatewayService{cfg: &config.Config{}}
			account := newOutboundUATestAccount(accountType)
			c := newOutboundUAGinContext(http.MethodPost, "/v1/alpha/search", rawClientUA)

			req, err := svc.buildOpenAIAlphaSearchRequest(
				context.Background(),
				c,
				account,
				[]byte(`{"model":"gpt-5.4","commands":{"search_query":[{"q":"go"}]}}`),
				"offline-token",
			)
			require.NoError(t, err)
			require.Equal(t, "chatgpt.com", req.Host)
			require.Equal(t, "offline-chatgpt-account", req.Header.Get("chatgpt-account-id"))

			observed := observeOutboundUserAgent(t, req)
			require.Equal(t, CodexCanonicalUserAgent(), observed.Get("User-Agent"))
			require.NotContains(t, observed.Get("User-Agent"), "curl")
			require.NotContains(t, observed.Get("User-Agent"), "Go-http-client")
			require.NotEmpty(t, observed.Get("Originator"))
			require.Equal(t, CodexCanonicalClientVersion(), observed.Get("Version"))
		})
	}
}

func TestOutboundUserAgent_CountTokensNeverLeaksClientUA(t *testing.T) {
	for _, clientUA := range []string{
		"claude-cli/1.0.60 (external, cli)",
		"curl/8.5.0",
	} {
		for _, accountType := range []string{AccountTypeOAuth, AccountTypeSetupToken} {
			t.Run(accountType+"_"+clientUA, func(t *testing.T) {
				svc := &OpenAIGatewayService{cfg: &config.Config{}}
				account := newOutboundUATestAccount(accountType)
				c := newOutboundUAGinContext(http.MethodPost, "/v1/messages/count_tokens", clientUA)

				req, err := svc.buildInputTokensUpstreamRequest(
					context.Background(),
					c,
					account,
					[]byte(`{"model":"gpt-5.4","input":"hello"}`),
					"offline-token",
				)
				require.NoError(t, err)

				observed := observeOutboundUserAgent(t, req)
				require.Equal(t, CodexCanonicalUserAgent(), observed.Get("User-Agent"))
				require.NotContains(t, observed.Get("User-Agent"), "claude-cli")
				require.NotContains(t, observed.Get("User-Agent"), "curl")
				require.NotContains(t, observed.Get("User-Agent"), "Go-http-client")
				require.Equal(t, "zh-CN", observed.Get("Accept-Language"))
				require.Empty(t, observed.Get("Originator"))
				require.Equal(t, CodexCanonicalClientVersion(), observed.Get("Version"))
			})
		}
	}
}

func TestOutboundUserAgent_UpstreamModelsNeverSendsGoDefaultUA(t *testing.T) {
	t.Run("api_key", func(t *testing.T) {
		account := &Account{
			ID:       9402,
			Platform: PlatformOpenAI,
			Type:     AccountTypeAPIKey,
			Credentials: map[string]any{
				"api_key": "sk-test-models",
			},
		}
		req, err := buildOpenAIAPIKeyModelsRequest(context.Background(), account, func(raw string) (string, error) {
			return raw, nil
		})
		require.NoError(t, err)

		observed := observeOutboundUserAgent(t, req)
		require.Equal(t, CodexCanonicalUserAgent(), observed.Get("User-Agent"))
		require.NotContains(t, observed.Get("User-Agent"), "Go-http-client")
	})

	t.Run("oauth", func(t *testing.T) {
		svc := &AccountTestService{}
		account := newOutboundUATestAccount(AccountTypeOAuth)
		req, err := svc.buildOpenAIOAuthUpstreamModelsRequest(context.Background(), account)
		require.NoError(t, err)

		observed := observeOutboundUserAgent(t, req)
		require.Equal(t, CodexCanonicalUserAgent(), observed.Get("User-Agent"))
		require.NotContains(t, observed.Get("User-Agent"), "Go-http-client")
		require.NotEmpty(t, observed.Get("Originator"))
		require.Equal(t, CodexCanonicalClientVersion(), observed.Get("Version"))
	})
}
