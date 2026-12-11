package service

import (
	"context"
	"net/http"
	"strings"
)

// IsSingleAccountRetry reports whether the request context is flagged (either
// explicitly or via lazy group probe) as targeting a single-account pool.
func IsSingleAccountRetry(ctx context.Context) bool {
	return isSingleAccountRetry(ctx)
}

// WithSingleOpenAIAccountGroupProbe attaches a lazy single-account probe for
// the target OpenAI-compatible group and platform. It is only evaluated when an
// error path (bare 429, transient cooldown, or capacity-shed 503) queries
// isSingleAccountRetry(ctx), incurring zero overhead on the happy path.
func (s *OpenAIGatewayService) WithSingleOpenAIAccountGroupProbe(ctx context.Context, groupID *int64, platform string) context.Context {
	if s == nil {
		return ctx
	}
	var probeGroupID *int64
	if groupID != nil {
		id := *groupID
		probeGroupID = &id
	}
	probePlatform := strings.TrimSpace(platform)
	if probePlatform == "" {
		probePlatform = PlatformOpenAI
	}
	return WithSingleAccountRetryProbe(ctx, func(probeCtx context.Context) bool {
		return s.isSingleOpenAIAccountGroup(probeCtx, probeGroupID, probePlatform)
	})
}

// isSingleOpenAIAccountGroup reports whether the target group has exactly one
// active, schedulable, non-shadow account for the platform.
func (s *OpenAIGatewayService) isSingleOpenAIAccountGroup(ctx context.Context, groupID *int64, platform string) bool {
	if s == nil || (s.schedulerSnapshot == nil && s.accountRepo == nil) {
		return false
	}
	accounts, err := s.listSchedulableAccounts(ctx, groupID, platform)
	if err != nil {
		return false
	}
	activeCount := 0
	for i := range accounts {
		a := &accounts[i]
		if a.Status != StatusActive || !a.Schedulable || a.IsShadow() {
			continue
		}
		activeCount++
		if activeCount > 1 {
			return false
		}
	}
	return activeCount == 1
}

// ShouldRetryOpenAISingleAccountCapacityShed reports whether a non-pool OpenAI
// capacity-shed 503 with a long Retry-After (>8s) should fall back to bounded
// same-account retry (using the existing 8s cap and retry budget) when the
// group only has one active schedulable account. Configured model-scoped
// temporary-unschedulable rules still take precedence.
func ShouldRetryOpenAISingleAccountCapacityShed(ctx context.Context, account *Account, failoverErr *UpstreamFailoverError) bool {
	if account == nil || failoverErr == nil {
		return false
	}
	if account.Platform != PlatformOpenAI || account.IsPoolMode() {
		return false
	}
	if failoverErr.RetryableOnSameAccount || failoverErr.StatusCode != http.StatusServiceUnavailable || !failoverErr.RequestScopedTransient {
		return false
	}
	if openAICapacityShedAllowsSameAccountRetry(failoverErr.UpstreamRetryAfter) {
		return false
	}
	if account.IsTempUnschedulableEnabled() {
		ruleBody := openAICapacityShedRuleBody(failoverErr.ResponseBody)
		matches := matchTempUnschedulableRules(account, failoverErr.StatusCode, ruleBody)
		if len(matches) > 0 && matches[0].rule.Scope == TempUnschedScopeModel {
			return false
		}
	}
	return isSingleAccountRetry(ctx)
}

// PromoteOpenAISingleAccountCapacityShedRetry marks failoverErr as retryable on
// the same account when single-account capacity-shed fallback applies.
func PromoteOpenAISingleAccountCapacityShedRetry(ctx context.Context, account *Account, failoverErr *UpstreamFailoverError) bool {
	if !ShouldRetryOpenAISingleAccountCapacityShed(ctx, account, failoverErr) {
		return false
	}
	failoverErr.RetryableOnSameAccount = true
	return true
}
