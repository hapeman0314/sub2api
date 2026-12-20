package service

import (
	"context"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

func TestOpenAIProxyFailoverAdaptiveWeighting_StaysOnHealthyBackupAfterCooldown(t *testing.T) {
	base := time.Unix(1_800_000_000, 0)
	primary := makeFailoverTestProxy(10, "primary.example.com", FallbackModeNone, nil)
	backup1 := makeFailoverTestProxy(20, "backup1.example.com", FallbackModeNone, nil)
	backup2 := makeFailoverTestProxy(30, "backup2.example.com", FallbackModeNone, nil)
	repo := newFailoverStubProxyRepo(primary, backup1, backup2)

	account := &Account{
		ID:       101,
		Platform: PlatformOpenAI,
		Type:     AccountTypeOAuth,
		ProxyID:  failoverInt64Ptr(primary.ID),
		Proxy:    primary,
		Extra: map[string]any{
			AccountExtraProxyFailoverChain: []any{backup1.ID, backup2.ID},
		},
	}

	router := newOpenAIProxyFailoverRouter(openAIProxyFailoverSettings{
		adaptiveWeighting:         true,
		transportFailureThreshold: 1,
		streamFailureThreshold:    1,
		failureWindow:             time.Minute,
		failoverTTL:               5 * time.Minute,
		maxFailoverTTL:            30 * time.Minute,
		switchMargin:              10.0,
		primaryBonus:              5.0,
		recoveryHalfLife:          15 * time.Minute,
		maxEntries:                32,
		lookupTTL:                 time.Minute,
	})

	// 1. All healthy -> prefers primary because of primaryBonus.
	r1 := router.resolveRoute(context.Background(), repo, account, nil, base)
	require.Equal(t, primary.ID, r1.EffectiveID)
	require.False(t, r1.IsFailover)

	// 2. Primary fails -> drops score by 45 and trips for 5m -> immediately switches to backup1.
	tripped, until := router.recordFailure(primary.ID, openAIProxyFailureKindTransport, false, base)
	require.True(t, tripped)
	require.Equal(t, base.Add(5*time.Minute), until)

	r2 := router.resolveRoute(context.Background(), repo, account, nil, base.Add(time.Second))
	require.Equal(t, backup1.ID, r2.EffectiveID)
	require.True(t, r2.IsFailover)
	require.False(t, r2.IsProbe)
	router.recordSuccessWithLatency(backup1.ID, 180*time.Millisecond, base.Add(2*time.Second))

	// 3. After primary's 5m cooldown expires, primary is still penalized (~60 vs backup1's 100),
	// so traffic stays smoothly on backup1 with zero blind probe on primary.
	r3 := router.resolveRoute(context.Background(), repo, account, nil, until.Add(time.Minute))
	require.Equal(t, backup1.ID, r3.EffectiveID)
	require.True(t, r3.IsFailover)
	require.False(t, r3.IsProbe)

	// 4. Even an hour later when primary passively recovers near cap (95+5=100),
	// sticky hysteresis keeps traffic on healthy backup1 (score 100, diff < switchMargin).
	r4 := router.resolveRoute(context.Background(), repo, account, nil, until.Add(2*time.Hour))
	require.Equal(t, backup1.ID, r4.EffectiveID)
	require.True(t, r4.IsFailover)

	// 5. If backup1 then fails while primary is only partially recovered (say at until+2m,
	// primary score < 70), router chooses the highest-scoring healthy candidate: backup2 (score 100).
	failBackupAt := until.Add(2 * time.Minute)
	router.recordFailure(primary.ID, openAIProxyFailureKindTransport, false, base.Add(time.Second)) // keep primary low
	router.recordFailure(backup1.ID, openAIProxyFailureKindTransport, false, failBackupAt)
	r5 := router.resolveRoute(context.Background(), repo, account, nil, failBackupAt.Add(time.Second))
	require.Equal(t, backup2.ID, r5.EffectiveID)
	require.True(t, r5.IsFailover)
}

func TestOpenAIProxyFailoverAdaptiveWeighting_LatencyDemotesSlowProxyWithHysteresis(t *testing.T) {
	base := time.Unix(1_800_000_000, 0)
	primary := makeFailoverTestProxy(10, "primary.example.com", FallbackModeNone, nil)
	backup := makeFailoverTestProxy(20, "backup.example.com", FallbackModeNone, nil)
	repo := newFailoverStubProxyRepo(primary, backup)

	account := &Account{
		ID:       102,
		Platform: PlatformOpenAI,
		Type:     AccountTypeOAuth,
		ProxyID:  failoverInt64Ptr(primary.ID),
		Proxy:    primary,
		Extra: map[string]any{
			AccountExtraProxyFailoverChain: []any{backup.ID},
		},
	}

	router := newOpenAIProxyFailoverRouter(openAIProxyFailoverSettings{
		adaptiveWeighting: true,
		switchMargin:      10.0,
		primaryBonus:      5.0,
		recoveryHalfLife:  15 * time.Minute,
	})

	// Initial pick is primary.
	r1 := router.resolveRoute(context.Background(), repo, account, nil, base)
	require.Equal(t, primary.ID, r1.EffectiveID)

	// Mild latency (1200ms -> penalty 2 pts, primary score 103 vs backup 100): stays sticky on primary.
	router.recordSuccessWithLatency(primary.ID, 1200*time.Millisecond, base.Add(time.Second))
	r2 := router.resolveRoute(context.Background(), repo, account, nil, base.Add(2*time.Second))
	require.Equal(t, primary.ID, r2.EffectiveID)

	// Severe sustained latency (5000ms -> max penalty 20 pts -> primary score 85 vs backup 100;
	// backup leads by 15 > switchMargin 10): smoothly switches to fast backup without waiting for an error.
	for i := 0; i < 12; i++ {
		router.recordSuccessWithLatency(primary.ID, 5*time.Second, base.Add(time.Duration(3+i)*time.Second))
	}
	r3 := router.resolveRoute(context.Background(), repo, account, nil, base.Add(20*time.Second))
	require.Equal(t, backup.ID, r3.EffectiveID)
	require.True(t, r3.IsFailover)
}

func TestOpenAIProxyFailoverAdaptiveWeighting_AllTrippedFailClosedAndExhausted(t *testing.T) {
	base := time.Unix(1_800_000_000, 0)
	primary := makeFailoverTestProxy(10, "primary.example.com", FallbackModeNone, nil)
	backup := makeFailoverTestProxy(20, "backup.example.com", FallbackModeNone, nil)
	repo := newFailoverStubProxyRepo(primary, backup)

	account := &Account{
		ID:       103,
		Platform: PlatformOpenAI,
		Type:     AccountTypeOAuth,
		ProxyID:  failoverInt64Ptr(primary.ID),
		Proxy:    primary,
		Extra: map[string]any{
			AccountExtraProxyFailoverChain: []any{backup.ID},
		},
	}

	router := newOpenAIProxyFailoverRouter(openAIProxyFailoverSettings{
		adaptiveWeighting:         true,
		transportFailureThreshold: 1,
		failoverTTL:               5 * time.Minute,
	})

	// Primary trips at T+0 (recovers at T+5m); backup trips at T+2m (recovers at T+7m).
	router.recordFailure(primary.ID, openAIProxyFailureKindTransport, false, base)
	router.recordFailure(backup.ID, openAIProxyFailureKindTransport, false, base.Add(2*time.Minute))

	// First attempt picks earliest-recovering proxy (primary, fail-closed, never direct "").
	r1 := router.resolveRoute(context.Background(), repo, account, nil, base.Add(3*time.Minute))
	require.False(t, r1.Exhausted)
	require.Equal(t, primary.ID, r1.EffectiveID)
	require.Equal(t, primary.URL(), r1.ProxyURL)

	// Once primary is already tried in this request and no healthy proxy remains, report Exhausted.
	r2 := router.resolveRoute(context.Background(), repo, account, map[int64]struct{}{primary.ID: {}}, base.Add(3*time.Minute))
	require.True(t, r2.Exhausted)
}

func TestOpenAIProxyFailover_GetAccountProxyPoolStatus(t *testing.T) {
	primary := makeFailoverTestProxy(10, "primary.example.com", FallbackModeNone, nil)
	backup := makeFailoverTestProxy(20, "backup.example.com", FallbackModeNone, nil)
	repo := newFailoverStubProxyRepo(primary, backup)

	account := &Account{
		ID:       104,
		Platform: PlatformOpenAI,
		Type:     AccountTypeOAuth,
		ProxyID:  failoverInt64Ptr(primary.ID),
		Proxy:    primary,
		Extra: map[string]any{
			AccountExtraProxyFailoverChain: []any{backup.ID},
		},
	}

	cfg := &config.Config{}
	cfg.Gateway.OpenAIProxyFailover.AdaptiveWeighting = true
	cfg.Gateway.OpenAIProxyFailover.TransportFailureThreshold = 1
	cfg.Gateway.OpenAIProxyFailover.FailoverTTLSeconds = 300
	svc := &OpenAIGatewayService{
		cfg:       cfg,
		proxyRepo: repo,
	}

	// Initially primary is active with full health score (100) + primary bonus.
	snap1 := svc.GetAccountProxyPoolStatus(context.Background(), account)
	require.True(t, snap1.AdaptiveWeighting)
	require.Equal(t, primary.ID, snap1.ActiveProxyID)
	require.Len(t, snap1.Proxies, 2)
	require.True(t, snap1.Proxies[0].IsPrimary)
	require.True(t, snap1.Proxies[0].IsActive)
	require.Equal(t, 100.0, snap1.Proxies[0].HealthScore)
	require.False(t, snap1.Proxies[1].IsActive)

	// Trip primary and resolve route so backup becomes sticky active.
	now := time.Now()
	router := svc.getOpenAIProxyFailoverRouter()
	router.recordFailure(primary.ID, openAIProxyFailureKindTransport, false, now)
	router.recordSuccessWithLatency(backup.ID, 150*time.Millisecond, now)
	route := router.resolveRoute(context.Background(), repo, account, nil, now.Add(time.Second))
	require.Equal(t, backup.ID, route.EffectiveID)

	snap2 := svc.GetAccountProxyPoolStatus(context.Background(), account)
	require.Equal(t, backup.ID, snap2.ActiveProxyID)
	require.True(t, snap2.Proxies[0].InCooldown)
	require.Less(t, snap2.Proxies[0].HealthScore, 100.0)
	require.False(t, snap2.Proxies[0].IsActive)
	require.True(t, snap2.Proxies[1].IsActive)
	require.Equal(t, 150.0, snap2.Proxies[1].LatencyEWMAMs)
}
