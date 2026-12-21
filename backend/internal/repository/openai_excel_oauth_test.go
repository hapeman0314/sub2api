package repository

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/stretchr/testify/require"
)

func TestOpenAIExcelOAuthClient_UsesUnifiedEndpointAndOmitsCodexHeaders(t *testing.T) {
	var seenQuery string
	var seenOriginator string
	var seenUserAgent string
	var seenScope string
	var seenClientID string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, r.ParseForm())
		seenQuery = r.URL.RawQuery
		seenOriginator = r.Header.Get("originator")
		seenUserAgent = r.Header.Get("User-Agent")
		seenScope = r.PostForm.Get("scope")
		seenClientID = r.PostForm.Get("client_id")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"at_1","refresh_token":"rt_1","expires_in":3600}`))
	}))
	defer srv.Close()

	client := &openaiOAuthService{tokenURL: srv.URL + "/oauth/token"}

	// ExchangeCode for Excel client
	resp, err := client.ExchangeCode(context.Background(), "code1", "ver1", openai.ExcelRedirectURI, "", openai.ExcelClientID)
	require.NoError(t, err)
	require.Equal(t, "at_1", resp.AccessToken)
	require.Equal(t, "unified=true", seenQuery)
	require.Empty(t, seenOriginator)
	require.Contains(t, seenUserAgent, "Edg/")
	require.NotContains(t, seenUserAgent, "req/v3")
	require.Equal(t, openai.ExcelClientID, seenClientID)

	// RefreshTokenWithClientID for Excel client omits scope & originator
	resp, err = client.RefreshTokenWithClientID(context.Background(), "rt_old", "", openai.ExcelClientID)
	require.NoError(t, err)
	require.Equal(t, "at_1", resp.AccessToken)
	require.Equal(t, "unified=true", seenQuery)
	require.Empty(t, seenOriginator)
	require.Contains(t, seenUserAgent, "Edg/")
	require.NotContains(t, seenUserAgent, "req/v3")
	require.Empty(t, seenScope)
	require.Equal(t, openai.ExcelClientID, seenClientID)

	// RefreshTokenWithClientID for Codex client keeps scope & originator and no unified=true
	resp, err = client.RefreshTokenWithClientID(context.Background(), "rt_codex", "", openai.ClientID)
	require.NoError(t, err)
	require.Equal(t, "at_1", resp.AccessToken)
	require.Empty(t, seenQuery)
	require.NotEmpty(t, seenOriginator)
	require.Equal(t, openai.RefreshScopes, seenScope)
}
