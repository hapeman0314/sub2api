//go:build unit

package service

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

type singleAccountOpenAIRepoStub struct {
	imageQuotaAccountRepoStub
	accounts          []Account
	listCalls         int
	setErrorCalls     int
	lastSetErrorMsg   string
	setTempUnschedCnt int
}

func (r *singleAccountOpenAIRepoStub) ListSchedulableByGroupIDAndPlatform(_ context.Context, _ int64, _ string) ([]Account, error) {
	r.listCalls++
	return append([]Account(nil), r.accounts...), nil
}

func (r *singleAccountOpenAIRepoStub) ListSchedulableByPlatform(_ context.Context, _ string) ([]Account, error) {
	r.listCalls++
	return append([]Account(nil), r.accounts...), nil
}

func (r *singleAccountOpenAIRepoStub) ListSchedulableUngroupedByPlatform(_ context.Context, _ string) ([]Account, error) {
	r.listCalls++
	return append([]Account(nil), r.accounts...), nil
}

func (r *singleAccountOpenAIRepoStub) SetError(_ context.Context, _ int64, errMsg string) error {
	r.setErrorCalls++
	r.lastSetErrorMsg = errMsg
	return nil
}

func (r *singleAccountOpenAIRepoStub) SetTempUnschedulable(_ context.Context, _ int64, _ time.Time, _ string) error {
	r.setTempUnschedCnt++
	return nil
}

func TestWithSingleOpenAIAccountGroupProbe_LazyAndShadowAware(t *testing.T) {
	parentID := int64(10)
	groupID := int64(5)
	repo := &singleAccountOpenAIRepoStub{
		accounts: []Account{
			{ID: 10, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive, Schedulable: true},
			{ID: 11, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive, Schedulable: true, ParentAccountID: &parentID},
		},
	}
	svc := &OpenAIGatewayService{accountRepo: repo, cfg: &config.Config{}}

	ctx := svc.WithSingleOpenAIAccountGroupProbe(context.Background(), &groupID, PlatformOpenAI)
	require.Zero(t, repo.listCalls, "probe must not query until read")
	require.True(t, IsSingleAccountRetry(ctx), "shadow account must not inflate active account count")
	require.True(t, IsSingleAccountRetry(ctx), "cached result must not re-query")
	require.Equal(t, 1, repo.listCalls)

	repo.accounts = append(repo.accounts, Account{ID: 12, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive, Schedulable: true})
	ctx2 := svc.WithSingleOpenAIAccountGroupProbe(context.Background(), &groupID, PlatformOpenAI)
	require.False(t, IsSingleAccountRetry(ctx2))
}

func TestSingleAccountOpenAI_Bare429SkipsSelfLockButRespectsAuthAndHardQuota(t *testing.T) {
	bare429Body := []byte(`{"error":{"type":"rate_limit_exceeded","message":"Rate limit reached"}}`)
	singleCtx := WithSingleAccountRetryProbe(context.Background(), func(context.Context) bool { return true })

	t.Run("bare 429 skips memory block and DB fallback rate limit without infinite retry loop", func(t *testing.T) {
		repo := &singleAccountOpenAIRepoStub{}
		rateLimits := NewRateLimitService(repo, nil, &config.Config{}, nil, nil)
		svc := &OpenAIGatewayService{
			rateLimitService: rateLimits,
		}
		rateLimits.SetAccountRuntimeBlocker(svc)
		account := &Account{ID: 51, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive, Schedulable: true}
		// Simulate exhausted OAuth 429 retry window so markOpenAIOAuth429RateLimited
		// reaches the fallback cooldown path instead of early-returning inside the window.
		svc.openaiOAuth429RetryStartedAt.Store(account.ID, time.Now().Add(-openAIOAuth429RetryWindow-time.Second))

		disabled := svc.handleOpenAIAccountUpstreamError(singleCtx, account, http.StatusTooManyRequests, http.Header{}, bare429Body, "gpt-5.4")

		require.False(t, disabled)
		require.False(t, svc.isOpenAIAccountRuntimeBlocked(account), "single-account bare 429 must not block scheduling")
		require.Zero(t, repo.rateLimitedCalls, "single-account bare 429 must not persist fallback rate limit")
		require.Empty(t, repo.modelRateLimitCalls)
		// Once the 2m window is exhausted, retry checks must return false rather than
		// starting a brand-new 2m window and looping infinitely.
		require.False(t, svc.ShouldRetryOpenAIOAuth429(account, http.Header{}, bare429Body))
		require.False(t, svc.shouldRetryOpenAIOAuth429OnSameAccountWithResponse(account, http.StatusTooManyRequests, false, http.Header{}, bare429Body))
		failoverErr := svc.newOpenAIAccountFailoverError(account, http.StatusTooManyRequests, http.Header{}, bare429Body, "", false, false)
		require.False(t, failoverErr.RetryableOnSameAccount)

		// A subsequent successful request clears the stale window so future bare 429s
		// can use a fresh bounded retry window again.
		svc.ReportOpenAIAccountScheduleResult(account, "gpt-5.4", true, nil)
		require.True(t, svc.ShouldRetryOpenAIOAuth429(account, http.Header{}, bare429Body))
	})

	t.Run("multi-account bare 429 still applies fallback rate limit", func(t *testing.T) {
		repo := &singleAccountOpenAIRepoStub{}
		svc := &OpenAIGatewayService{
			rateLimitService: NewRateLimitService(repo, nil, &config.Config{}, nil, nil),
		}
		account := &Account{ID: 52, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive, Schedulable: true}
		svc.openaiOAuth429RetryStartedAt.Store(account.ID, time.Now().Add(-openAIOAuth429RetryWindow-time.Second))

		svc.handleOpenAIAccountUpstreamError(context.Background(), account, http.StatusTooManyRequests, http.Header{}, bare429Body, "gpt-5.4")

		require.Equal(t, 1, repo.rateLimitedCalls)
		require.True(t, svc.isOpenAIAccountRuntimeBlocked(account))
	})

	t.Run("explicit 5h quota exhaustion still limits text scope in single-account group", func(t *testing.T) {
		repo := &singleAccountOpenAIRepoStub{}
		svc := &OpenAIGatewayService{
			rateLimitService: NewRateLimitService(repo, nil, &config.Config{}, nil, nil),
		}
		account := &Account{ID: 53, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive, Schedulable: true}

		svc.handleOpenAIAccountUpstreamError(singleCtx, account, http.StatusTooManyRequests, codexText5hLimitHeaders(), []byte(codexTextUsageLimitBody), "gpt-5.4")

		require.Len(t, repo.modelRateLimitCalls, 1)
		require.Equal(t, openAICodexTextRateLimitKey, repo.modelRateLimitCalls[0].scope)
	})

	t.Run("hard 401 token_revoked is never skipped in single-account group", func(t *testing.T) {
		repo := &singleAccountOpenAIRepoStub{}
		svc := &OpenAIGatewayService{
			rateLimitService: NewRateLimitService(repo, nil, &config.Config{}, nil, nil),
		}
		account := &Account{ID: 54, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive, Schedulable: true}

		disabled := svc.handleOpenAIAccountUpstreamError(singleCtx, account, http.StatusUnauthorized, http.Header{}, []byte(`{"error":{"code":"token_revoked","message":"Token revoked"}}`), "gpt-5.4")

		require.True(t, disabled)
		require.Equal(t, 1, repo.setErrorCalls)
		require.True(t, svc.isOpenAIAccountRuntimeBlocked(account))
	})

	t.Run("hard 403 account error is never skipped in single-account group", func(t *testing.T) {
		repo := &singleAccountOpenAIRepoStub{}
		svc := &OpenAIGatewayService{
			rateLimitService: NewRateLimitService(repo, nil, &config.Config{}, nil, nil),
		}
		account := &Account{ID: 55, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Status: StatusActive, Schedulable: true}

		disabled := svc.handleOpenAIAccountUpstreamError(singleCtx, account, http.StatusForbidden, http.Header{}, []byte(`{"error":{"message":"Account forbidden"}}`), "gpt-5.4")

		require.True(t, disabled)
		require.Equal(t, 1, repo.setErrorCalls)
	})

	t.Run("single-account API key transient 503 skips self-locking model transient cooldown", func(t *testing.T) {
		repo := &singleAccountOpenAIRepoStub{}
		svc := &OpenAIGatewayService{
			rateLimitService: NewRateLimitService(repo, nil, &config.Config{}, nil, nil),
		}
		account := &Account{ID: 56, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Status: StatusActive, Schedulable: true}

		for range 3 {
			svc.handleOpenAIAccountUpstreamError(singleCtx, account, http.StatusBadGateway, http.Header{}, []byte(`{"error":{"message":"bad gateway"}}`), "gpt-5.4")
		}
		require.False(t, svc.isOpenAIAccountModelRuntimeBlocked(account, "gpt-5.4"), "single-account group must not self-lock on transient model cooldown")
	})
}

func TestPromoteOpenAISingleAccountCapacityShedRetry(t *testing.T) {
	singleCtx := WithSingleAccountRetryProbe(context.Background(), func(context.Context) bool { return true })
	multiCtx := WithSingleAccountRetryProbe(context.Background(), func(context.Context) bool { return false })

	body := []byte(`{"error":{"code":"server_is_overloaded","message":"Our servers are currently overloaded."}}`)
	makeErr := func() *UpstreamFailoverError {
		return &UpstreamFailoverError{
			StatusCode:             http.StatusServiceUnavailable,
			ResponseBody:           body,
			RequestScopedTransient: true,
			UpstreamRetryAfter:     315 * time.Second,
			SameAccountRetryDelay:  8 * time.Second,
			RetryableOnSameAccount: false,
		}
	}

	account := &Account{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive, Schedulable: true}

	multiErr := makeErr()
	require.False(t, PromoteOpenAISingleAccountCapacityShedRetry(multiCtx, account, multiErr))
	require.False(t, multiErr.RetryableOnSameAccount)

	singleErr := makeErr()
	require.True(t, PromoteOpenAISingleAccountCapacityShedRetry(singleCtx, account, singleErr))
	require.True(t, singleErr.RetryableOnSameAccount)
	require.Equal(t, 8*time.Second, singleErr.SameAccountRetryDelay)

	// Explicit model-scoped temp-unschedulable rule still takes precedence over retry.
	ruledAccount := openAICapacityShedModelRuleAccount(AccountTypeOAuth)
	ruledErr := makeErr()
	require.False(t, PromoteOpenAISingleAccountCapacityShedRetry(singleCtx, ruledAccount, ruledErr))
	require.False(t, ruledErr.RetryableOnSameAccount)
}
