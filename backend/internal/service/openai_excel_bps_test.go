package service

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/url"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/stretchr/testify/require"
)

type stubExcelOAuthClient struct {
	lastClientID    string
	lastRedirectURI string
	lastRefreshRT   string
	exchangeResp    *openai.TokenResponse
	refreshResp     *openai.TokenResponse
}

func (s *stubExcelOAuthClient) ExchangeCode(_ context.Context, _, _, redirectURI, _, clientID string) (*openai.TokenResponse, error) {
	s.lastClientID = clientID
	s.lastRedirectURI = redirectURI
	return s.exchangeResp, nil
}

func (s *stubExcelOAuthClient) RefreshToken(_ context.Context, refreshToken, _ string) (*openai.TokenResponse, error) {
	s.lastRefreshRT = refreshToken
	return s.refreshResp, nil
}

func (s *stubExcelOAuthClient) RefreshTokenWithClientID(_ context.Context, refreshToken, _, clientID string) (*openai.TokenResponse, error) {
	s.lastClientID = clientID
	s.lastRefreshRT = refreshToken
	return s.refreshResp, nil
}

func makeTestJWT(t *testing.T, claims map[string]any) string {
	t.Helper()
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`))
	raw, err := json.Marshal(claims)
	require.NoError(t, err)
	payload := base64.RawURLEncoding.EncodeToString(raw)
	return header + "." + payload + ".sig"
}

func TestOpenAIExcelOAuth_GenerateExchangeAndRefresh(t *testing.T) {
	idTok := makeTestJWT(t, map[string]any{
		"sub":   "user_excel_123",
		"email": "excel@example.com",
		"https://api.openai.com/auth": map[string]any{
			"chatgpt_account_id": "acct_excel_001",
			"chatgpt_user_id":    "user_excel_123",
			"chatgpt_plan_type":  "pro",
		},
	})
	client := &stubExcelOAuthClient{
		exchangeResp: &openai.TokenResponse{
			AccessToken:  idTok,
			RefreshToken: "rt_excel_1",
			IDToken:      idTok,
			ExpiresIn:    3600,
		},
		refreshResp: &openai.TokenResponse{
			AccessToken:  idTok,
			RefreshToken: "", // upstream omits new RT -> must preserve old RT
			IDToken:      idTok,
			ExpiresIn:    3600,
		},
	}

	svc := NewOpenAIOAuthService(nil, client)

	// Reject non-official redirect URI for Excel OAuth.
	_, err := svc.GenerateAuthURLWithProxyURL(context.Background(), "", "http://localhost:1455/auth/callback", "openai", "excel")
	require.Error(t, err)

	res, err := svc.GenerateAuthURLWithProxyURL(context.Background(), "", "", "openai", "excel")
	require.NoError(t, err)
	require.NotEmpty(t, res.SessionID)

	u, err := url.Parse(res.AuthURL)
	require.NoError(t, err)
	require.Equal(t, "auth.openai.com", u.Host)
	require.Equal(t, "/api/accounts/authorize", u.Path)
	require.Equal(t, openai.ExcelClientID, u.Query().Get("client_id"))
	require.Equal(t, openai.ExcelRedirectURI, u.Query().Get("redirect_uri"))
	require.Equal(t, "PC", u.Query().Get("platform"))
	state := u.Query().Get("state")
	require.True(t, strings.HasPrefix(state, "bps."))
	require.True(t, strings.HasSuffix(state, ".PC"))

	// Reject mismatched callback URI on exchange.
	_, err = svc.ExchangeCode(context.Background(), &OpenAIExchangeCodeInput{
		SessionID:   res.SessionID,
		Code:        "code_123",
		State:       state,
		RedirectURI: "http://localhost:1455/auth/callback",
	})
	require.Error(t, err)

	info, err := svc.ExchangeCode(context.Background(), &OpenAIExchangeCodeInput{
		SessionID:   res.SessionID,
		Code:        "code_123",
		State:       state,
		RedirectURI: openai.ExcelRedirectURI,
	})
	require.NoError(t, err)
	require.Equal(t, openai.ExcelClientID, client.lastClientID)
	require.Equal(t, openai.ExcelRedirectURI, client.lastRedirectURI)
	require.Equal(t, "excel", info.OAuthClient)
	require.Equal(t, openai.ExcelClientID, info.ClientID)
	require.Equal(t, "acct_excel_001", info.ChatGPTAccountID)
	require.Equal(t, "excel@example.com", info.Email)

	refreshed, err := svc.RefreshTokenWithClientID(context.Background(), "rt_excel_1", "", openai.ExcelClientID)
	require.NoError(t, err)
	require.Equal(t, "rt_excel_1", refreshed.RefreshToken)
	require.Equal(t, openai.ExcelClientID, refreshed.ClientID)
	require.Equal(t, "excel", refreshed.OAuthClient)
}

func TestAccount_ExcelBPSHelpersAndFreePlanGuard(t *testing.T) {
	freeAcc := &Account{
		Platform: PlatformOpenAI,
		Type:     AccountTypeOAuth,
		Credentials: map[string]any{
			"client_id": openai.ExcelClientID,
			"plan_type": "FREE",
		},
		Extra: map[string]any{
			AccountExtraOpenAIExcelBPS: true,
		},
	}
	require.True(t, freeAcc.IsExcelOAuth())
	require.False(t, freeAcc.IsExcelBPSEnabled(), "free plan accounts must never route via BPS")
	require.False(t, freeAcc.IsExcelBPSEnabledForModel("gpt-6.3-astra"))

	scopedAcc := &Account{
		Platform: PlatformOpenAI,
		Type:     AccountTypeOAuth,
		Credentials: map[string]any{
			"client_id": openai.ExcelClientID,
			"plan_type": "pro",
			"model_mapping": map[string]any{
				"my-astra": "gpt-6.3-astra",
			},
		},
		Extra: map[string]any{
			AccountExtraOpenAIExcelBPS:                     true,
			AccountExtraOpenAIExcelBPSModels:               []any{"gpt-6.3-astra", "gpt-5.6-sol"},
			"openai_oauth_responses_websockets_v2_enabled": true,
		},
	}
	require.True(t, scopedAcc.IsExcelBPSEnabled())
	require.True(t, scopedAcc.IsExcelBPSEnabledForModel("gpt-6.3-astra"))
	require.True(t, scopedAcc.IsExcelBPSEnabledForModel("my-astra"))
	require.False(t, scopedAcc.IsExcelBPSEnabledForModel("gpt-5.6-luna"))
	require.True(t, scopedAcc.IsOpenAIResponsesWebSocketV2Enabled(), "scoped BPS keeps WS available for non-BPS models")

	allModelsAcc := &Account{
		Platform: PlatformOpenAI,
		Type:     AccountTypeOAuth,
		Credentials: map[string]any{
			"client_id": openai.ExcelClientID,
			"plan_type": "plus",
		},
		Extra: map[string]any{
			AccountExtraOpenAIExcelBPS:                     true,
			"openai_passthrough":                           true,
			"openai_oauth_responses_websockets_v2_enabled": true,
		},
	}
	require.True(t, allModelsAcc.IsExcelBPSEnabledForModel("anything"))
	require.False(t, allModelsAcc.IsOpenAIPassthroughEnabled())
	require.False(t, allModelsAcc.IsOpenAIResponsesWebSocketV2Enabled())
}

func TestExcelBPS_RequestHeadersAndEncryptedReasoningStrip(t *testing.T) {
	token := makeTestJWT(t, map[string]any{
		"https://api.openai.com/auth": map[string]any{
			"chatgpt_account_id": "acct_jwt_99",
			"chatgpt_user_id":    "user_jwt_77",
		},
	})
	require.Equal(t, "acct_jwt_99", excelBPSAccountID(&Account{}, token))

	req, err := newExcelBPSRequest(context.Background(), []byte(`{"model":"gpt-6.3-astra"}`), token, "acct_jwt_99")
	require.NoError(t, err)
	require.Equal(t, "https://bps.openai.com/basispoints/api/responses", req.URL.String())
	require.Equal(t, "Bearer "+token, req.Header.Get("Authorization"))
	require.Equal(t, "acct_jwt_99", req.Header.Get("Chatgpt-Account-Id"))
	require.Equal(t, "acct_jwt_99", req.Header.Get("X-Openai-Account-Id"))
	require.Equal(t, "user_jwt_77", req.Header.Get("X-Openai-Account-User-Id"))
	require.Equal(t, "chatgpt", req.Header.Get("X-Basispoints-Auth-Mode"))
	require.Equal(t, "basispoints-excel-plugin", req.Header.Get("X-Openai-Internal-Basispoints-Client-Product"))
	require.Equal(t, "excel", req.Header.Get("X-Openai-Internal-Basispoints-Client-Agent-Profile"))
	require.NotEqual(t, "Mozilla/5.0", req.Header.Get("User-Agent"))
	require.Contains(t, req.Header.Get("User-Agent"), "Edg/")
	require.Equal(t, "en-US,en;q=0.9", req.Header.Get("Accept-Language"))

	require.True(t, isExcelBPSInvalidEncryptedContent([]byte(`{"error":{"code":"invalid_encrypted_content","message":"cannot decrypt"}}`)))
	require.False(t, isExcelBPSInvalidEncryptedContent([]byte(`{"error":{"code":"rate_limit_exceeded","message":"slow down"}}`)))

	raw := []byte(`{"model":"gpt-6.3-astra","input":[{"type":"reasoning","encrypted_content":"abc"},{"type":"message","role":"user","content":"hi"}]}`)
	stripped, changed := stripExcelBPSOpaqueReasoningItems(raw)
	require.True(t, changed)
	require.NotContains(t, string(stripped), "encrypted_content")
	require.Contains(t, string(stripped), `"role":"user"`)
}
