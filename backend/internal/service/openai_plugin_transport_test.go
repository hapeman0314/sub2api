package service

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/stretchr/testify/require"
)

type pluginTransportTLSRecorder struct {
	doCalls        int
	doWithTLSCalls int
	lastProfile    *tlsfingerprint.Profile
}

func (u *pluginTransportTLSRecorder) Do(*http.Request, string, int64, int) (*http.Response, error) {
	u.doCalls++
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader("ok")),
	}, nil
}

func (u *pluginTransportTLSRecorder) DoWithTLS(_ *http.Request, _ string, _ int64, _ int, profile *tlsfingerprint.Profile) (*http.Response, error) {
	u.doWithTLSCalls++
	u.lastProfile = profile
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader("ok-tls")),
	}, nil
}

func TestOpenAIPluginTransport_DoOpenAIUpstreamTLSFingerprintRouting(t *testing.T) {
	t.Run("codex_oauth_uses_codex_rustls_when_profile_service_wired", func(t *testing.T) {
		upstream := &pluginTransportTLSRecorder{}
		svc := &OpenAIGatewayService{httpUpstream: upstream}
		svc.SetTLSFingerprintProfileService(&TLSFingerprintProfileService{})

		req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "https://chatgpt.com/backend-api/codex/responses", nil)
		require.NoError(t, err)
		resp, err := svc.doOpenAIUpstream(req, "", &Account{
			ID:          1,
			Platform:    PlatformOpenAI,
			Type:        AccountTypeOAuth,
			Concurrency: 2,
		})
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		require.Equal(t, 0, upstream.doCalls)
		require.Equal(t, 1, upstream.doWithTLSCalls)
		require.NotNil(t, upstream.lastProfile)
		require.Equal(t, tlsfingerprint.CodexRustlsProfile().Name, upstream.lastProfile.Name)
	})

	t.Run("codex_oauth_explicit_opt_out_uses_plain_do", func(t *testing.T) {
		upstream := &pluginTransportTLSRecorder{}
		svc := &OpenAIGatewayService{httpUpstream: upstream}
		svc.SetTLSFingerprintProfileService(&TLSFingerprintProfileService{})

		req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "https://chatgpt.com/backend-api/codex/responses", nil)
		require.NoError(t, err)
		resp, err := svc.doOpenAIUpstream(req, "", &Account{
			ID:          2,
			Platform:    PlatformOpenAI,
			Type:        AccountTypeOAuth,
			Concurrency: 2,
			Extra: map[string]any{
				"enable_tls_fingerprint": false,
			},
		})
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		require.Equal(t, 1, upstream.doCalls)
		require.Equal(t, 0, upstream.doWithTLSCalls)
	})

	t.Run("openai_api_key_uses_plain_do", func(t *testing.T) {
		upstream := &pluginTransportTLSRecorder{}
		svc := &OpenAIGatewayService{httpUpstream: upstream}
		svc.SetTLSFingerprintProfileService(&TLSFingerprintProfileService{})

		req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "https://api.openai.com/v1/responses", nil)
		require.NoError(t, err)
		resp, err := svc.doOpenAIUpstream(req, "", &Account{
			ID:          3,
			Platform:    PlatformOpenAI,
			Type:        AccountTypeAPIKey,
			Concurrency: 2,
		})
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		require.Equal(t, 1, upstream.doCalls)
		require.Equal(t, 0, upstream.doWithTLSCalls)
	})

	t.Run("nil_profile_service_preserves_plain_do", func(t *testing.T) {
		upstream := &pluginTransportTLSRecorder{}
		svc := &OpenAIGatewayService{httpUpstream: upstream}

		req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "https://chatgpt.com/backend-api/codex/responses", nil)
		require.NoError(t, err)
		resp, err := svc.doOpenAIUpstream(req, "", &Account{
			ID:          4,
			Platform:    PlatformOpenAI,
			Type:        AccountTypeOAuth,
			Concurrency: 2,
		})
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		require.Equal(t, 1, upstream.doCalls)
		require.Equal(t, 0, upstream.doWithTLSCalls)
	})
}
