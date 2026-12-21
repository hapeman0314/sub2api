package service

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/imroc/req/v3"
	"github.com/stretchr/testify/require"
)

type openaiOAuthClientRefreshStub struct {
	refreshCalls  int32
	lastAccountID int64
	refreshResp   *openai.TokenResponse
}

func (s *openaiOAuthClientRefreshStub) ExchangeCode(ctx context.Context, code, codeVerifier, redirectURI, proxyURL, clientID string) (*openai.TokenResponse, error) {
	return nil, errors.New("not implemented")
}

func (s *openaiOAuthClientRefreshStub) RefreshToken(ctx context.Context, refreshToken, proxyURL string) (*openai.TokenResponse, error) {
	atomic.AddInt32(&s.refreshCalls, 1)
	atomic.StoreInt64(&s.lastAccountID, OpenAIOAuthAccountIDFromContext(ctx))
	if s.refreshResp != nil {
		return s.refreshResp, nil
	}
	return nil, errors.New("not implemented")
}

func (s *openaiOAuthClientRefreshStub) RefreshTokenWithClientID(ctx context.Context, refreshToken, proxyURL string, clientID string) (*openai.TokenResponse, error) {
	atomic.AddInt32(&s.refreshCalls, 1)
	atomic.StoreInt64(&s.lastAccountID, OpenAIOAuthAccountIDFromContext(ctx))
	if s.refreshResp != nil {
		return s.refreshResp, nil
	}
	return nil, errors.New("not implemented")
}

func TestOpenAIOAuthService_RefreshAccountToken_NoRefreshTokenUsesExistingAccessToken(t *testing.T) {
	client := &openaiOAuthClientRefreshStub{}
	svc := NewOpenAIOAuthService(nil, client)
	var privacyClientCalls int32
	svc.SetPrivacyClientFactory(func(proxyURL string) (*req.Client, error) {
		atomic.AddInt32(&privacyClientCalls, 1)
		return nil, errors.New("stop before request")
	})

	expiresAt := time.Now().Add(30 * time.Minute).UTC().Format(time.RFC3339)
	account := &Account{
		ID:       77,
		Platform: PlatformOpenAI,
		Type:     AccountTypeOAuth,
		Credentials: map[string]any{
			"access_token": "existing-access-token",
			"expires_at":   expiresAt,
			"client_id":    "client-id-1",
		},
	}

	info, err := svc.RefreshAccountToken(context.Background(), account)
	require.NoError(t, err)
	require.NotNil(t, info)
	require.Equal(t, "existing-access-token", info.AccessToken)
	require.Equal(t, "client-id-1", info.ClientID)
	require.Zero(t, atomic.LoadInt32(&client.refreshCalls), "existing access token should be reused without calling refresh")
	require.Positive(t, atomic.LoadInt32(&privacyClientCalls), "existing access token should still run enrichment")
}

func TestOpenAIOAuthService_RefreshAccountToken_PATIgnoresStaleRefreshToken(t *testing.T) {
	client := &openaiOAuthClientRefreshStub{}
	var whoamiCalls int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&whoamiCalls, 1)
		w.Header().Set("content-type", "application/json")
		_, _ = w.Write([]byte(`{
			"email":"user@example.com",
			"chatgpt_user_id":"user-123",
			"chatgpt_account_id":"acct-123",
			"chatgpt_plan_type":"plus",
			"chatgpt_account_is_fedramp":false
		}`))
	}))
	defer server.Close()

	originalURL := openAICodexPATWhoamiURL
	openAICodexPATWhoamiURL = server.URL
	defer func() { openAICodexPATWhoamiURL = originalURL }()

	svc := NewOpenAIOAuthService(nil, client)
	defer svc.Stop()

	account := &Account{
		ID:       77,
		Platform: PlatformOpenAI,
		Type:     AccountTypeOAuth,
		Credentials: map[string]any{
			"access_token":  "at-test-token",
			"refresh_token": "stale-refresh-token",
			"expires_at":    time.Now().Add(-time.Hour).UTC().Format(time.RFC3339),
			"auth_mode":     "personal_access_token",
		},
	}

	info, err := svc.RefreshAccountToken(context.Background(), account)
	require.NoError(t, err)
	require.Equal(t, OpenAIAuthModePersonalAccessToken, info.AuthMode)
	require.Equal(t, "at-test-token", info.AccessToken)
	require.Empty(t, info.RefreshToken)
	require.Equal(t, int32(1), atomic.LoadInt32(&whoamiCalls))
	require.Zero(t, atomic.LoadInt32(&client.refreshCalls), "PAT accounts must not call OAuth refresh even if stale refresh_token remains")
}

func TestOpenAITokenRefresher_NeedsRefresh_SkipsAccountWithoutRefreshToken(t *testing.T) {
	refresher := NewOpenAITokenRefresher(nil, nil)
	expiresAt := time.Now().Add(time.Minute).UTC().Format(time.RFC3339)

	withoutRT := &Account{
		Platform: PlatformOpenAI,
		Type:     AccountTypeOAuth,
		Credentials: map[string]any{
			"access_token": "access-token",
			"expires_at":   expiresAt,
		},
	}
	require.False(t, refresher.NeedsRefresh(withoutRT, 5*time.Minute))

	withRT := &Account{
		Platform: PlatformOpenAI,
		Type:     AccountTypeOAuth,
		Credentials: map[string]any{
			"access_token":  "access-token",
			"refresh_token": "refresh-token",
			"expires_at":    expiresAt,
		},
	}
	require.True(t, refresher.NeedsRefresh(withRT, 5*time.Minute))

	patWithStaleRT := &Account{
		Platform: PlatformOpenAI,
		Type:     AccountTypeOAuth,
		Credentials: map[string]any{
			"access_token":  "at-test-token",
			"refresh_token": "stale-refresh-token",
			"expires_at":    expiresAt,
			"auth_mode":     OpenAIAuthModePersonalAccessToken,
		},
	}
	require.False(t, refresher.NeedsRefresh(patWithStaleRT, 5*time.Minute))
}

func TestOpenAITokenRefresher_Refresh_PATRemovesStaleOAuthFields(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		_, _ = w.Write([]byte(`{
			"email":"user@example.com",
			"chatgpt_user_id":"user-123",
			"chatgpt_account_id":"acct-123",
			"chatgpt_plan_type":"plus",
			"chatgpt_account_is_fedramp":true
		}`))
	}))
	defer server.Close()

	originalURL := openAICodexPATWhoamiURL
	openAICodexPATWhoamiURL = server.URL
	defer func() { openAICodexPATWhoamiURL = originalURL }()

	svc := NewOpenAIOAuthService(nil, nil)
	defer svc.Stop()
	refresher := NewOpenAITokenRefresher(svc, nil)

	account := &Account{
		Platform: PlatformOpenAI,
		Type:     AccountTypeOAuth,
		Credentials: map[string]any{
			"access_token":  "at-test-token",
			"refresh_token": "stale-refresh-token",
			"id_token":      "stale-id-token",
			"expires_at":    time.Now().Add(-time.Hour).UTC().Format(time.RFC3339),
			"expires_in":    3600,
			"client_id":     "stale-client",
			"auth_mode":     OpenAIAuthModePersonalAccessToken,
			"model_mapping": map[string]any{"gpt-5": "gpt-5-codex"},
		},
	}

	credentials, err := refresher.Refresh(context.Background(), account)
	require.NoError(t, err)
	require.Equal(t, "at-test-token", credentials["access_token"])
	require.Equal(t, OpenAIAuthModePersonalAccessToken, credentials["auth_mode"])
	require.Equal(t, "personal_access_token", credentials["openai_auth_mode"])
	require.NotContains(t, credentials, "refresh_token")
	require.NotContains(t, credentials, "id_token")
	require.NotContains(t, credentials, "expires_at")
	require.NotContains(t, credentials, "expires_in")
	require.NotContains(t, credentials, "client_id")
	require.Equal(t, map[string]any{"gpt-5": "gpt-5-codex"}, credentials["model_mapping"])
}

func TestOpenAITokenProvider_NoRefreshTokenExpiredAccessTokenReturnsError(t *testing.T) {
	provider := NewOpenAITokenProvider(nil, nil, nil)
	expiresAt := time.Now().Add(-time.Minute).UTC().Format(time.RFC3339)
	account := &Account{
		Platform: PlatformOpenAI,
		Type:     AccountTypeOAuth,
		Credentials: map[string]any{
			"access_token": "expired-access-token",
			"expires_at":   expiresAt,
		},
	}

	token, err := provider.GetAccessToken(context.Background(), account)
	require.Error(t, err)
	require.Empty(t, token)
	require.Contains(t, err.Error(), "refresh_token is missing")
}

func TestOpenAIOAuthService_RoutineRefreshSkipsFirefoxEnrichAndPassesAccountID(t *testing.T) {
	client := &openaiOAuthClientRefreshStub{
		refreshResp: &openai.TokenResponse{
			AccessToken:  "fresh-access-token",
			RefreshToken: "fresh-refresh-token",
			ExpiresIn:    3600,
		},
	}
	svc := NewOpenAIOAuthService(nil, client)
	defer svc.Stop()

	var privacyCalls int32
	svc.SetPrivacyClientFactory(func(proxyURL string) (*req.Client, error) {
		atomic.AddInt32(&privacyCalls, 1)
		return nil, errors.New("must not be called on routine refresh")
	})
	svc.SetPrivacyAccountClientFactory(func(accountID int64, proxyURL string) (*req.Client, error) {
		atomic.AddInt32(&privacyCalls, 1)
		return nil, errors.New("must not be called on routine refresh")
	})

	account := &Account{
		ID:       88,
		Platform: PlatformOpenAI,
		Type:     AccountTypeOAuth,
		Credentials: map[string]any{
			"access_token":  "old-access-token",
			"refresh_token": "old-refresh-token",
			"client_id":     openai.ClientID,
		},
	}

	info, err := svc.RefreshAccountToken(context.Background(), account)
	require.NoError(t, err)
	require.NotNil(t, info)
	require.Equal(t, "fresh-access-token", info.AccessToken)
	require.Equal(t, int32(1), atomic.LoadInt32(&client.refreshCalls))
	require.Equal(t, int64(88), atomic.LoadInt64(&client.lastAccountID), "accountID must be passed via context for account-isolated req.Client pool")
	require.Zero(t, atomic.LoadInt32(&privacyCalls), "routine token refresh must NOT trigger Firefox enrichTokenInfo burst")
}

func TestOpenAIOAuthService_ImportRefreshTokenWithClientID_RunsEnrichWhileRoutineRefreshSkips(t *testing.T) {
	client := &openaiOAuthClientRefreshStub{
		refreshResp: &openai.TokenResponse{
			AccessToken:  "imported-access-token",
			RefreshToken: "imported-refresh-token",
			ExpiresIn:    3600,
		},
	}
	svc := NewOpenAIOAuthService(nil, client)
	defer svc.Stop()

	var enrichClientCalls int32
	svc.SetPrivacyClientFactory(func(proxyURL string) (*req.Client, error) {
		atomic.AddInt32(&enrichClientCalls, 1)
		return nil, errors.New("stop before network")
	})

	// Routine RefreshTokenWithClientID does not run Firefox enrichTokenInfo.
	_, err := svc.RefreshTokenWithClientID(context.Background(), "rt-routine", "", openai.ClientID)
	require.NoError(t, err)
	require.Zero(t, atomic.LoadInt32(&enrichClientCalls), "RefreshTokenWithClientID must skip enrichTokenInfo")

	// Initial RT import runs enrichTokenInfo to populate privacy & subscription metadata.
	info, err := svc.ImportRefreshTokenWithClientID(context.Background(), "rt-import", "", openai.ClientID)
	require.NoError(t, err)
	require.NotNil(t, info)
	require.Equal(t, "imported-access-token", info.AccessToken)
	require.Positive(t, atomic.LoadInt32(&enrichClientCalls), "ImportRefreshTokenWithClientID must run enrichTokenInfo")

	// CRS initial account import also enriches missing subscription metadata while passing accountID.
	atomic.StoreInt32(&enrichClientCalls, 0)
	account := &Account{
		ID:       91,
		Platform: PlatformOpenAI,
		Type:     AccountTypeOAuth,
		Credentials: map[string]any{
			"refresh_token": "rt-crs-import",
			"client_id":     openai.ClientID,
		},
	}
	imported, err := svc.ImportAccountToken(context.Background(), account)
	require.NoError(t, err)
	require.NotNil(t, imported)
	require.Equal(t, int64(91), atomic.LoadInt64(&client.lastAccountID))
	require.Positive(t, atomic.LoadInt32(&enrichClientCalls), "ImportAccountToken must run enrichTokenInfo for CRS imported accounts")
}

func TestOpenAIOAuthService_RefreshAccountToken_RefreshesExpiryOnlyNearOrPastExpiryWithCooldown(t *testing.T) {
	client := &openaiOAuthClientRefreshStub{
		refreshResp: &openai.TokenResponse{
			AccessToken:  "fresh-access-token",
			RefreshToken: "fresh-refresh-token",
			ExpiresIn:    3600,
		},
	}
	svc := NewOpenAIOAuthService(nil, client)
	defer svc.Stop()

	var (
		privacyClientCalls int32
		delayCalls         int32
		seenAccountID      int64
	)
	svc.subscriptionLookupDelay = func(ctx context.Context) error {
		atomic.AddInt32(&delayCalls, 1)
		return ctx.Err()
	}
	svc.SetPrivacyAccountClientFactory(func(accountID int64, proxyURL string) (*req.Client, error) {
		atomic.AddInt32(&privacyClientCalls, 1)
		atomic.StoreInt64(&seenAccountID, accountID)
		return nil, errors.New("stop before network")
	})

	// 1. Far from expiry (+15d): routine refresh must NOT hit ChatGPT web endpoints.
	farAccount := &Account{
		ID:       92,
		Platform: PlatformOpenAI,
		Type:     AccountTypeOAuth,
		Credentials: map[string]any{
			"refresh_token":           "rt-far",
			"client_id":               openai.ClientID,
			"subscription_expires_at": time.Now().Add(15 * 24 * time.Hour).UTC().Format(time.RFC3339),
		},
	}
	_, err := svc.RefreshAccountToken(context.Background(), farAccount)
	require.NoError(t, err)
	require.Zero(t, atomic.LoadInt32(&privacyClientCalls), "far-from-expiry account must skip subscription web lookup")

	// 2. Past/near expiry (-1h): routine refresh checks subscription expiry once (without privacy toggle).
	nearAccount := &Account{
		ID:       93,
		Platform: PlatformOpenAI,
		Type:     AccountTypeOAuth,
		Credentials: map[string]any{
			"refresh_token":           "rt-near",
			"client_id":               openai.ClientID,
			"subscription_expires_at": time.Now().Add(-time.Hour).UTC().Format(time.RFC3339),
		},
	}
	info, err := svc.RefreshAccountToken(context.Background(), nearAccount)
	require.NoError(t, err)
	require.Empty(t, info.PrivacyMode, "expiry-only refresh must not invoke disableOpenAITraining")
	require.Equal(t, int64(93), atomic.LoadInt64(&seenAccountID))
	require.Equal(t, int32(1), atomic.LoadInt32(&privacyClientCalls), "expired/near-expiry account should refresh subscription expiry once")

	// 3. Immediate second refresh within 24h cooldown must NOT repeat the web lookup.
	_, err = svc.RefreshAccountToken(context.Background(), nearAccount)
	require.NoError(t, err)
	require.Equal(t, int32(1), atomic.LoadInt32(&privacyClientCalls), "24h per-account cooldown must prevent repeated lookups")

	// 4. Explicit admin manual refresh bypasses both the 24h expiry window and cooldown
	//    (without invoking disableOpenAITraining).
	manualFarInfo, err := svc.ManualRefreshAccountToken(context.Background(), farAccount)
	require.NoError(t, err)
	require.Empty(t, manualFarInfo.PrivacyMode)
	require.Equal(t, int64(92), atomic.LoadInt64(&seenAccountID))
	require.Equal(t, int32(2), atomic.LoadInt32(&privacyClientCalls), "ManualRefreshAccountToken must refresh subscription expiry even when far from expiry")

	manualNearInfo, err := svc.ManualRefreshAccountToken(context.Background(), nearAccount)
	require.NoError(t, err)
	require.Empty(t, manualNearInfo.PrivacyMode)
	require.Equal(t, int64(93), atomic.LoadInt64(&seenAccountID))
	require.Equal(t, int32(3), atomic.LoadInt32(&privacyClientCalls), "ManualRefreshAccountToken must bypass 24h cooldown")

	// 5. No-RT account on routine RefreshAccountToken also honors 24h cooldown and
	//    checks expired subscription_expires_at without invoking disableOpenAITraining.
	noRTExpired := &Account{
		ID:       94,
		Platform: PlatformOpenAI,
		Type:     AccountTypeOAuth,
		Credentials: map[string]any{
			"access_token":            "existing-at",
			"plan_type":               "plus",
			"subscription_expires_at": time.Now().Add(-time.Hour).UTC().Format(time.RFC3339),
		},
	}
	noRTInfo, err := svc.RefreshAccountToken(context.Background(), noRTExpired)
	require.NoError(t, err)
	require.Empty(t, noRTInfo.PrivacyMode)
	require.NotEmpty(t, noRTInfo.SubscriptionExpiresAt, "failed lookup must preserve previous expiry")
	require.Equal(t, int32(4), atomic.LoadInt32(&privacyClientCalls))
	_, err = svc.RefreshAccountToken(context.Background(), noRTExpired)
	require.NoError(t, err)
	require.Equal(t, int32(4), atomic.LoadInt32(&privacyClientCalls), "no-RT account routine refresh must honor 24h cooldown")
	require.Equal(t, int32(2), atomic.LoadInt32(&delayCalls), "routine expiry refreshes must invoke the 1~3s call-gap delay hook")

	// 6. Default call-gap delay respects canceled context immediately.
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	require.ErrorIs(t, defaultOpenAISubscriptionLookupDelay(canceledCtx), context.Canceled)

	// 7. Concurrent refreshes on the same account claim cooldown atomically (at most 1 lookup),
	//    and a canceled call never deletes a newer cooldown set by another caller.
	concurrentAccount := &Account{
		ID:       95,
		Platform: PlatformOpenAI,
		Type:     AccountTypeOAuth,
		Credentials: map[string]any{
			"refresh_token":           "rt-concurrent",
			"client_id":               openai.ClientID,
			"subscription_expires_at": time.Now().Add(-time.Hour).UTC().Format(time.RFC3339),
		},
	}
	beforeConcurrent := atomic.LoadInt32(&privacyClientCalls)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, rErr := svc.RefreshAccountToken(context.Background(), concurrentAccount)
			require.NoError(t, rErr)
		}()
	}
	close(start)
	wg.Wait()
	require.Equal(t, beforeConcurrent+1, atomic.LoadInt32(&privacyClientCalls), "atomic cooldown must allow only one lookup under concurrency")

	// Release with a stale deadline must NOT clear a newer cooldown entry.
	newerDeadline := time.Now().UTC().Add(24 * time.Hour)
	svc.setSubscriptionRefreshCooldown(96, newerDeadline)
	svc.releaseSubscriptionRefreshCooldown(96, newerDeadline.Add(-time.Minute))
	_, claimedAgain := svc.tryClaimSubscriptionRefreshCooldown(96, time.Now().UTC())
	require.False(t, claimedAgain, "releasing a stale deadline must not erase a newer cooldown entry")
}
