package service

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"net"
	"strings"
	"sync"
	"time"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/Wei-Shaw/sub2api/internal/pkg/proxyurl"
	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
)

// AccountExtraProxyFailoverChain stores an ordered list of backup proxy IDs
// configured at the account level for OpenAI proxy failover.
const AccountExtraProxyFailoverChain = "proxy_failover_chain"

const (
	defaultOpenAIProxyFailoverTransportThreshold = 1
	defaultOpenAIProxyFailoverStreamThreshold    = 1
	defaultOpenAIProxyFailoverFailureWindow      = time.Minute
	defaultOpenAIProxyFailoverTTL                = 5 * time.Minute
	defaultOpenAIProxyFailoverMaxTTL             = 30 * time.Minute
	defaultOpenAIProxyFailoverProbeLease         = 30 * time.Second
	defaultOpenAIProxyFailoverMaxEntries         = 4096
	defaultOpenAIProxyFailoverStreamCollapse     = 3 * time.Second
	defaultOpenAIProxyFailoverLookupTTL          = 30 * time.Second
	defaultOpenAIProxyFailoverLookupMaxEntries   = 4096
	openAIProxyFailoverLookupTimeout             = 3 * time.Second
	maxOpenAIProxyFailoverHops                   = 4

	defaultOpenAIProxyAdaptiveSwitchMargin      = 10.0
	defaultOpenAIProxyAdaptivePrimaryBonus      = 5.0
	defaultOpenAIProxyAdaptiveRecoveryHalfLife  = 15 * time.Minute
	openAIProxyAdaptiveBaseScore                = 100.0
	openAIProxyAdaptivePassiveRecoveryCap       = 95.0
	openAIProxyAdaptiveTransportPenalty         = 45.0
	openAIProxyAdaptiveStreamPenalty            = 35.0
	openAIProxyAdaptiveSuccessGain              = 15.0
	openAIProxyAdaptiveLatencyFreeMs            = 800.0
	openAIProxyAdaptiveLatencyPenaltyMsPerPoint = 200.0
	openAIProxyAdaptiveLatencyMaxPenalty        = 20.0
	openAIProxyAdaptiveLatencyEWMAAlpha         = 0.25

	openAIProxyRouteContextKey           = "openai_proxy_route"
	openAIProxyFailoverAttemptContextKey = "openai_proxy_failover_attempt"
)

type openAIProxyFailureKind uint8

const (
	openAIProxyFailureKindTransport openAIProxyFailureKind = iota
	openAIProxyFailureKindStream
)

type openAIProxyPrimaryState uint8

const (
	openAIProxyPrimaryClosed openAIProxyPrimaryState = iota
	openAIProxyPrimaryOpen
	openAIProxyPrimaryProbe
)

type openAIProxyFailoverSettings struct {
	disabled                  bool
	adaptiveWeighting         bool
	transportFailureThreshold int
	streamFailureThreshold    int
	failureWindow             time.Duration
	failoverTTL               time.Duration
	maxFailoverTTL            time.Duration
	probeLease                time.Duration
	streamCollapseInterval    time.Duration
	maxEntries                int
	lookupTTL                 time.Duration
	switchMargin              float64
	primaryBonus              float64
	recoveryHalfLife          time.Duration
}

type openAIProxyFailoverEntry struct {
	transportFailures int
	streamFailures    int
	windowStart       time.Time
	lastStreamFailAt  time.Time
	failoverUntil     time.Time
	consecutiveTrips  int
	probing           bool
	probeLeaseUntil   time.Time
	lastTouched       time.Time

	scoreInitialized bool
	score            float64
	scoreUpdatedAt   time.Time
	ewmaLatencyMs    float64
}

type openAIProxyCacheEntry struct {
	proxy     *Proxy
	found     bool
	expiresAt time.Time
}

// openAIProxyRoute describes the resolved proxy path for a single upstream
// attempt. ProxyURL is always fail-closed (never "" when account.ProxyID != nil).
type openAIProxyRoute struct {
	PrimaryProxyID int64
	EffectiveProxy *Proxy
	EffectiveID    int64
	ProxyURL       string
	IsFailover     bool
	IsProbe        bool
	ProbeProxyID   int64
	Exhausted      bool
}

// accountView returns a shallow clone of account pointing at the effective
// proxy when failover occurred (or when account.Proxy was not preloaded), so
// callers never mutate shared *Account pointers.
func (r openAIProxyRoute) accountView(account *Account) *Account {
	if account == nil || r.EffectiveProxy == nil || r.EffectiveID <= 0 {
		return account
	}
	if !r.IsFailover && account.ProxyID != nil && *account.ProxyID == r.EffectiveID &&
		account.Proxy != nil && account.Proxy.ID == r.EffectiveID {
		return account
	}
	clone := *account
	id := r.EffectiveID
	clone.ProxyID = &id
	clone.Proxy = r.EffectiveProxy
	return &clone
}

// openAIProxyFailoverRetrySignal instructs an outer request loop to retry the
// current request on nextRoute while zero output bytes have been written to the
// downstream client.
type openAIProxyFailoverRetrySignal struct {
	failedProxyID int64
	nextRoute     openAIProxyRoute
	cause         error
}

func (e *openAIProxyFailoverRetrySignal) Error() string {
	if e == nil || e.cause == nil {
		return "openai proxy failover retry"
	}
	return e.cause.Error()
}

func (e *openAIProxyFailoverRetrySignal) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

// openAIProxyFailoverRouter is a bounded, in-process, proxyID-keyed failover
// state machine with a short-TTL proxy metadata cache.
type openAIProxyFailoverRouter struct {
	mu                   sync.Mutex
	settings             openAIProxyFailoverSettings
	entries              map[int64]openAIProxyFailoverEntry
	activeProxyByAccount map[int64]int64

	cacheMu    sync.Mutex
	proxyCache map[int64]openAIProxyCacheEntry
}

func resolveOpenAIProxyFailoverSettings(s *OpenAIGatewayService) openAIProxyFailoverSettings {
	settings := openAIProxyFailoverSettings{
		transportFailureThreshold: defaultOpenAIProxyFailoverTransportThreshold,
		streamFailureThreshold:    defaultOpenAIProxyFailoverStreamThreshold,
		failureWindow:             defaultOpenAIProxyFailoverFailureWindow,
		failoverTTL:               defaultOpenAIProxyFailoverTTL,
		maxFailoverTTL:            defaultOpenAIProxyFailoverMaxTTL,
		probeLease:                defaultOpenAIProxyFailoverProbeLease,
		streamCollapseInterval:    defaultOpenAIProxyFailoverStreamCollapse,
		maxEntries:                defaultOpenAIProxyFailoverMaxEntries,
		lookupTTL:                 defaultOpenAIProxyFailoverLookupTTL,
		switchMargin:              defaultOpenAIProxyAdaptiveSwitchMargin,
		primaryBonus:              defaultOpenAIProxyAdaptivePrimaryBonus,
		recoveryHalfLife:          defaultOpenAIProxyAdaptiveRecoveryHalfLife,
	}
	if s == nil || s.cfg == nil {
		return settings
	}
	cfg := s.cfg.Gateway.OpenAIProxyFailover
	settings.disabled = cfg.Disabled
	settings.adaptiveWeighting = cfg.AdaptiveWeighting
	if cfg.TransportFailureThreshold > 0 {
		settings.transportFailureThreshold = cfg.TransportFailureThreshold
	}
	if cfg.StreamFailureThreshold > 0 {
		settings.streamFailureThreshold = cfg.StreamFailureThreshold
	}
	if cfg.FailureWindowSeconds > 0 {
		settings.failureWindow = time.Duration(cfg.FailureWindowSeconds) * time.Second
	}
	if cfg.FailoverTTLSeconds > 0 {
		settings.failoverTTL = time.Duration(cfg.FailoverTTLSeconds) * time.Second
	}
	if cfg.MaxFailoverTTLSeconds > 0 {
		settings.maxFailoverTTL = time.Duration(cfg.MaxFailoverTTLSeconds) * time.Second
	}
	if cfg.ProbeLeaseSeconds > 0 {
		settings.probeLease = time.Duration(cfg.ProbeLeaseSeconds) * time.Second
	}
	if cfg.SwitchMargin > 0 {
		settings.switchMargin = cfg.SwitchMargin
	}
	if cfg.PrimaryBonus > 0 {
		settings.primaryBonus = cfg.PrimaryBonus
	}
	if cfg.RecoveryHalfLifeSeconds > 0 {
		settings.recoveryHalfLife = time.Duration(cfg.RecoveryHalfLifeSeconds) * time.Second
	}
	if settings.maxFailoverTTL < settings.failoverTTL {
		settings.maxFailoverTTL = settings.failoverTTL
	}
	return settings
}

func newOpenAIProxyFailoverRouter(settings openAIProxyFailoverSettings) *openAIProxyFailoverRouter {
	if settings.transportFailureThreshold <= 0 {
		settings.transportFailureThreshold = defaultOpenAIProxyFailoverTransportThreshold
	}
	if settings.streamFailureThreshold <= 0 {
		settings.streamFailureThreshold = defaultOpenAIProxyFailoverStreamThreshold
	}
	if settings.failureWindow <= 0 {
		settings.failureWindow = defaultOpenAIProxyFailoverFailureWindow
	}
	if settings.failoverTTL <= 0 {
		settings.failoverTTL = defaultOpenAIProxyFailoverTTL
	}
	if settings.maxFailoverTTL <= 0 {
		settings.maxFailoverTTL = defaultOpenAIProxyFailoverMaxTTL
	}
	if settings.maxFailoverTTL < settings.failoverTTL {
		settings.maxFailoverTTL = settings.failoverTTL
	}
	if settings.probeLease <= 0 {
		settings.probeLease = defaultOpenAIProxyFailoverProbeLease
	}
	if settings.streamCollapseInterval < 0 {
		settings.streamCollapseInterval = 0
	}
	if settings.switchMargin <= 0 {
		settings.switchMargin = defaultOpenAIProxyAdaptiveSwitchMargin
	}
	if settings.primaryBonus < 0 {
		settings.primaryBonus = 0
	}
	if settings.recoveryHalfLife <= 0 {
		settings.recoveryHalfLife = defaultOpenAIProxyAdaptiveRecoveryHalfLife
	}
	if settings.maxEntries <= 0 {
		settings.maxEntries = defaultOpenAIProxyFailoverMaxEntries
	}
	if settings.lookupTTL <= 0 {
		settings.lookupTTL = defaultOpenAIProxyFailoverLookupTTL
	}
	return &openAIProxyFailoverRouter{
		settings:             settings,
		entries:              make(map[int64]openAIProxyFailoverEntry),
		activeProxyByAccount: make(map[int64]int64),
		proxyCache:           make(map[int64]openAIProxyCacheEntry),
	}
}

func (s *OpenAIGatewayService) getOpenAIProxyFailoverRouter() *openAIProxyFailoverRouter {
	if s == nil {
		return nil
	}
	s.openaiProxyFailoverOnce.Do(func() {
		if s.openaiProxyFailover == nil {
			s.openaiProxyFailover = newOpenAIProxyFailoverRouter(resolveOpenAIProxyFailoverSettings(s))
		}
	})
	return s.openaiProxyFailover
}

func defaultOpenAIProxyRoute(account *Account) openAIProxyRoute {
	if account == nil || account.ProxyID == nil || *account.ProxyID <= 0 {
		return openAIProxyRoute{ProxyURL: AccountProxyURLFailClosed(account)}
	}
	primaryID := *account.ProxyID
	var primaryProxy *Proxy
	if account.Proxy != nil && (account.Proxy.ID == 0 || account.Proxy.ID == primaryID) {
		primaryProxy = account.Proxy
	}
	return openAIProxyRoute{
		PrimaryProxyID: primaryID,
		EffectiveProxy: primaryProxy,
		EffectiveID:    primaryID,
		ProxyURL:       AccountProxyURLFailClosed(account),
	}
}

func cloneProxyShallow(p *Proxy) *Proxy {
	if p == nil {
		return nil
	}
	cp := *p
	if p.BackupProxyID != nil {
		id := *p.BackupProxyID
		cp.BackupProxyID = &id
	}
	if p.ExpiresAt != nil {
		exp := *p.ExpiresAt
		cp.ExpiresAt = &exp
	}
	return &cp
}

func usableFailoverProxyURL(p *Proxy, now time.Time) (string, bool) {
	if p == nil || p.ID <= 0 {
		return "", false
	}
	if !p.IsActive() || p.IsExpired(now) {
		return "", false
	}
	if strings.TrimSpace(p.Host) == "" {
		return "", false
	}
	rawURL := strings.TrimSpace(p.URL())
	if rawURL == "" {
		return "", false
	}
	parsedURL, _, err := proxyurl.Parse(rawURL)
	if err != nil || parsedURL == "" {
		return "", false
	}
	return rawURL, true
}

func hasTriedProxyID(tried map[int64]struct{}, id int64) bool {
	if len(tried) == 0 || id <= 0 {
		return false
	}
	_, ok := tried[id]
	return ok
}

func (r *openAIProxyFailoverRouter) lookupProxy(ctx context.Context, repo ProxyRepository, proxyID int64, now time.Time) (*Proxy, bool) {
	if r == nil || proxyID <= 0 {
		return nil, false
	}
	r.cacheMu.Lock()
	if cached, ok := r.proxyCache[proxyID]; ok && now.Before(cached.expiresAt) {
		r.cacheMu.Unlock()
		return cloneProxyShallow(cached.proxy), cached.found
	}
	r.cacheMu.Unlock()

	if repo == nil {
		return nil, false
	}

	baseCtx := ctx
	if baseCtx == nil || baseCtx.Err() != nil {
		baseCtx = context.Background()
	}
	lookupCtx, cancel := context.WithTimeout(baseCtx, openAIProxyFailoverLookupTimeout)
	defer cancel()

	p, err := repo.GetByID(lookupCtx, proxyID)
	if err != nil {
		if errors.Is(err, ErrProxyNotFound) {
			r.storeProxyCache(proxyID, nil, false, now)
		}
		return nil, false
	}
	if p == nil {
		r.storeProxyCache(proxyID, nil, false, now)
		return nil, false
	}
	cp := cloneProxyShallow(p)
	r.storeProxyCache(proxyID, cp, true, now)
	return cloneProxyShallow(cp), true
}

func (r *openAIProxyFailoverRouter) storeProxyCache(proxyID int64, proxy *Proxy, found bool, now time.Time) {
	r.cacheMu.Lock()
	defer r.cacheMu.Unlock()

	if len(r.proxyCache) >= defaultOpenAIProxyFailoverLookupMaxEntries {
		for id, entry := range r.proxyCache {
			if !now.Before(entry.expiresAt) {
				delete(r.proxyCache, id)
			}
		}
		if len(r.proxyCache) >= defaultOpenAIProxyFailoverLookupMaxEntries {
			var oldestID int64
			var oldestExp time.Time
			hasOldest := false
			for id, entry := range r.proxyCache {
				if !hasOldest || entry.expiresAt.Before(oldestExp) {
					oldestID = id
					oldestExp = entry.expiresAt
					hasOldest = true
				}
			}
			if hasOldest {
				delete(r.proxyCache, oldestID)
			}
		}
	}
	r.proxyCache[proxyID] = openAIProxyCacheEntry{
		proxy:     cloneProxyShallow(proxy),
		found:     found,
		expiresAt: now.Add(r.settings.lookupTTL),
	}
}

func (r *openAIProxyFailoverRouter) computeBackoffTTL(consecutiveTrips int) time.Duration {
	ttl := r.settings.failoverTTL
	for i := 1; i < consecutiveTrips && ttl < r.settings.maxFailoverTTL; i++ {
		if ttl > r.settings.maxFailoverTTL/2 {
			ttl = r.settings.maxFailoverTTL
			break
		}
		ttl *= 2
	}
	if ttl > r.settings.maxFailoverTTL {
		ttl = r.settings.maxFailoverTTL
	}
	return ttl
}

func (r *openAIProxyFailoverRouter) isProxyTripped(proxyID int64, now time.Time) bool {
	if r == nil || r.settings.disabled || proxyID <= 0 {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	entry, ok := r.entries[proxyID]
	if !ok || entry.failoverUntil.IsZero() {
		return false
	}
	return now.Before(entry.failoverUntil)
}

func (r *openAIProxyFailoverRouter) inspectPrimaryReadOnly(proxyID int64) openAIProxyPrimaryState {
	if r == nil || r.settings.disabled || proxyID <= 0 {
		return openAIProxyPrimaryClosed
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	entry, ok := r.entries[proxyID]
	if !ok || entry.failoverUntil.IsZero() {
		return openAIProxyPrimaryClosed
	}
	// While primary is Open or unrecovered Half-Open, read-only callers stay on
	// healthy backup without claiming the single-flight probe lease.
	return openAIProxyPrimaryOpen
}

func (r *openAIProxyFailoverRouter) inspectOrClaimPrimary(proxyID int64, now time.Time) openAIProxyPrimaryState {
	if r == nil || r.settings.disabled || proxyID <= 0 {
		return openAIProxyPrimaryClosed
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	entry, ok := r.entries[proxyID]
	if !ok || entry.failoverUntil.IsZero() {
		return openAIProxyPrimaryClosed
	}
	if now.Before(entry.failoverUntil) {
		return openAIProxyPrimaryOpen
	}
	// Half-open: grant single-flight probe lease to at most one caller.
	if entry.probing && now.Before(entry.probeLeaseUntil) {
		return openAIProxyPrimaryOpen
	}
	entry.probing = true
	entry.probeLeaseUntil = now.Add(r.settings.probeLease)
	entry.lastTouched = now
	r.entries[proxyID] = entry
	return openAIProxyPrimaryProbe
}

func (r *openAIProxyFailoverRouter) recordFailure(
	proxyID int64,
	kind openAIProxyFailureKind,
	isProbe bool,
	now time.Time,
) (bool, time.Time) {
	if r == nil || r.settings.disabled || proxyID <= 0 {
		return false, time.Time{}
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	entry, exists := r.entries[proxyID]
	if !exists {
		r.ensureCapacityLocked(now)
	}

	if !entry.scoreInitialized {
		entry.score = openAIProxyAdaptiveBaseScore
		entry.scoreInitialized = true
		entry.scoreUpdatedAt = now
	} else {
		entry.score = r.recoveredBaseScoreLocked(entry, now)
	}
	penalty := openAIProxyAdaptiveTransportPenalty
	if kind == openAIProxyFailureKindStream {
		penalty = openAIProxyAdaptiveStreamPenalty
	}
	entry.score = math.Max(0, entry.score-penalty)
	entry.scoreUpdatedAt = now

	if isProbe {
		entry.consecutiveTrips++
		ttl := r.computeBackoffTTL(entry.consecutiveTrips)
		entry.failoverUntil = now.Add(ttl)
		entry.probing = false
		entry.probeLeaseUntil = time.Time{}
		entry.transportFailures = 0
		entry.streamFailures = 0
		entry.windowStart = now
		entry.lastTouched = now
		r.entries[proxyID] = entry
		return true, entry.failoverUntil
	}

	if exists && !entry.failoverUntil.IsZero() && now.Before(entry.failoverUntil) {
		entry.lastTouched = now
		r.entries[proxyID] = entry
		return false, entry.failoverUntil
	}

	if entry.windowStart.IsZero() || now.Before(entry.windowStart) || now.Sub(entry.windowStart) > r.settings.failureWindow {
		entry.transportFailures = 0
		entry.streamFailures = 0
		entry.windowStart = now
	}

	if kind == openAIProxyFailureKindStream {
		if r.settings.streamFailureThreshold > 1 && r.settings.streamCollapseInterval > 0 &&
			!entry.lastStreamFailAt.IsZero() &&
			now.Sub(entry.lastStreamFailAt) >= 0 &&
			now.Sub(entry.lastStreamFailAt) < r.settings.streamCollapseInterval {
			entry.lastTouched = now
			r.entries[proxyID] = entry
			return false, time.Time{}
		}
		entry.streamFailures++
		entry.lastStreamFailAt = now
	} else {
		entry.transportFailures++
	}

	tripped := (kind == openAIProxyFailureKindTransport && entry.transportFailures >= r.settings.transportFailureThreshold) ||
		(kind == openAIProxyFailureKindStream && entry.streamFailures >= r.settings.streamFailureThreshold)
	if tripped {
		entry.consecutiveTrips++
		ttl := r.computeBackoffTTL(entry.consecutiveTrips)
		entry.failoverUntil = now.Add(ttl)
		entry.probing = false
		entry.probeLeaseUntil = time.Time{}
		entry.transportFailures = 0
		entry.streamFailures = 0
	}
	entry.lastTouched = now
	r.entries[proxyID] = entry
	return tripped, entry.failoverUntil
}

func (r *openAIProxyFailoverRouter) recordSuccess(proxyID int64) bool {
	return r.recordSuccessWithLatency(proxyID, 0, time.Now())
}

func (r *openAIProxyFailoverRouter) recordSuccessWithLatency(proxyID int64, latency time.Duration, now time.Time) bool {
	if r == nil || proxyID <= 0 {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	entry, ok := r.entries[proxyID]
	if !r.settings.adaptiveWeighting {
		if !ok {
			return false
		}
		wasTripped := !entry.failoverUntil.IsZero() || entry.probing
		delete(r.entries, proxyID)
		return wasTripped
	}

	wasTripped := ok && (!entry.failoverUntil.IsZero() || entry.probing)
	if !ok {
		r.ensureCapacityLocked(now)
		entry = openAIProxyFailoverEntry{
			scoreInitialized: true,
			score:            openAIProxyAdaptiveBaseScore,
			scoreUpdatedAt:   now,
		}
	} else {
		base := r.recoveredBaseScoreLocked(entry, now)
		entry.score = math.Min(openAIProxyAdaptiveBaseScore, base+openAIProxyAdaptiveSuccessGain)
		entry.scoreInitialized = true
		entry.scoreUpdatedAt = now
	}
	if latency > 0 {
		ms := float64(latency.Milliseconds())
		if ms < 1 {
			ms = float64(latency.Microseconds()) / 1000.0
		}
		if entry.ewmaLatencyMs <= 0 {
			entry.ewmaLatencyMs = ms
		} else {
			entry.ewmaLatencyMs = openAIProxyAdaptiveLatencyEWMAAlpha*ms + (1-openAIProxyAdaptiveLatencyEWMAAlpha)*entry.ewmaLatencyMs
		}
	}
	entry.failoverUntil = time.Time{}
	entry.probing = false
	entry.probeLeaseUntil = time.Time{}
	entry.transportFailures = 0
	entry.streamFailures = 0
	if entry.consecutiveTrips > 0 {
		entry.consecutiveTrips--
	}
	entry.lastTouched = now
	r.entries[proxyID] = entry
	return wasTripped
}

func (r *openAIProxyFailoverRouter) recoveredBaseScoreLocked(entry openAIProxyFailoverEntry, now time.Time) float64 {
	if !entry.scoreInitialized {
		return openAIProxyAdaptiveBaseScore
	}
	score := entry.score
	if score >= openAIProxyAdaptivePassiveRecoveryCap {
		return score
	}
	// While still inside the failure cooldown, keep the penalized score frozen.
	if !entry.failoverUntil.IsZero() && now.Before(entry.failoverUntil) {
		return score
	}
	ref := entry.scoreUpdatedAt
	if !entry.failoverUntil.IsZero() && entry.failoverUntil.After(ref) {
		ref = entry.failoverUntil
	}
	if ref.IsZero() || !now.After(ref) || r.settings.recoveryHalfLife <= 0 {
		return score
	}
	elapsed := now.Sub(ref).Seconds()
	halfLife := r.settings.recoveryHalfLife.Seconds()
	decay := math.Exp(-math.Ln2 * elapsed / halfLife)
	return openAIProxyAdaptivePassiveRecoveryCap - (openAIProxyAdaptivePassiveRecoveryCap-score)*decay
}

func (r *openAIProxyFailoverRouter) effectiveScoreLocked(proxyID int64, isPrimary bool, now time.Time) float64 {
	score := openAIProxyAdaptiveBaseScore
	if entry, ok := r.entries[proxyID]; ok {
		score = r.recoveredBaseScoreLocked(entry, now)
		if entry.ewmaLatencyMs > openAIProxyAdaptiveLatencyFreeMs {
			penalty := (entry.ewmaLatencyMs - openAIProxyAdaptiveLatencyFreeMs) / openAIProxyAdaptiveLatencyPenaltyMsPerPoint
			if penalty > openAIProxyAdaptiveLatencyMaxPenalty {
				penalty = openAIProxyAdaptiveLatencyMaxPenalty
			}
			score -= penalty
		}
	}
	if isPrimary {
		score += r.settings.primaryBonus
	}
	return score
}

func (r *openAIProxyFailoverRouter) setAccountActiveProxyLocked(accountID, proxyID int64) {
	if accountID <= 0 || proxyID <= 0 {
		return
	}
	if r.activeProxyByAccount == nil {
		r.activeProxyByAccount = make(map[int64]int64)
	}
	if len(r.activeProxyByAccount) >= r.settings.maxEntries {
		if _, exists := r.activeProxyByAccount[accountID]; !exists {
			// Bounded memory: clear stale mapping when full; entries rebuild on demand.
			clear(r.activeProxyByAccount)
		}
	}
	r.activeProxyByAccount[accountID] = proxyID
}

func (r *openAIProxyFailoverRouter) releaseProbe(proxyID int64) {
	if r == nil || proxyID <= 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	entry, ok := r.entries[proxyID]
	if !ok || !entry.probing {
		return
	}
	entry.probing = false
	entry.probeLeaseUntil = time.Time{}
	r.entries[proxyID] = entry
}

func (r *openAIProxyFailoverRouter) ensureCapacityLocked(now time.Time) {
	if len(r.entries) < r.settings.maxEntries {
		return
	}
	for id, entry := range r.entries {
		staleObservation := entry.failoverUntil.IsZero() && now.Sub(entry.lastTouched) > r.settings.failureWindow
		expiredIdle := !entry.failoverUntil.IsZero() && !entry.probing && !now.Before(entry.failoverUntil) && now.Sub(entry.failoverUntil) > r.settings.maxFailoverTTL
		if staleObservation || expiredIdle {
			delete(r.entries, id)
		}
	}
	if len(r.entries) < r.settings.maxEntries {
		return
	}
	var oldestID int64
	var oldest time.Time
	found := false
	for id, entry := range r.entries {
		if !found || entry.lastTouched.Before(oldest) {
			oldestID = id
			oldest = entry.lastTouched
			found = true
		}
	}
	if found {
		delete(r.entries, oldestID)
	}
}

func parsePositiveProxyID(raw any) (int64, bool) {
	switch v := raw.(type) {
	case int64:
		return v, v > 0
	case int:
		return int64(v), v > 0
	case int32:
		return int64(v), v > 0
	case int16:
		return int64(v), v > 0
	case int8:
		return int64(v), v > 0
	case uint64:
		if v == 0 || v > math.MaxInt64 {
			return 0, false
		}
		return int64(v), true
	case uint:
		if v == 0 || uint64(v) > math.MaxInt64 {
			return 0, false
		}
		return int64(v), true
	case uint32:
		if v == 0 {
			return 0, false
		}
		return int64(v), true
	case uint16:
		if v == 0 {
			return 0, false
		}
		return int64(v), true
	case uint8:
		if v == 0 {
			return 0, false
		}
		return int64(v), true
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 || math.Trunc(v) != v || v >= math.Exp2(63) {
			return 0, false
		}
		return int64(v), true
	case float32:
		f := float64(v)
		if math.IsNaN(f) || math.IsInf(f, 0) || f <= 0 || math.Trunc(f) != f || f >= math.Exp2(63) {
			return 0, false
		}
		return int64(f), true
	case json.Number:
		n, err := v.Int64()
		if err != nil || n <= 0 {
			return 0, false
		}
		return n, true
	default:
		return 0, false
	}
}

func parseProxyFailoverChainStrict(raw any, primaryProxyID *int64) ([]int64, error) {
	if raw == nil {
		return nil, nil
	}

	seen := make(map[int64]struct{}, maxOpenAIProxyFailoverHops)
	chain := make([]int64, 0, maxOpenAIProxyFailoverHops)
	addID := func(id int64) {
		if primaryProxyID != nil && *primaryProxyID > 0 && id == *primaryProxyID {
			return
		}
		if _, dup := seen[id]; dup {
			return
		}
		seen[id] = struct{}{}
		chain = append(chain, id)
	}

	switch typed := raw.(type) {
	case []int64:
		for _, v := range typed {
			if v <= 0 {
				return nil, infraerrors.BadRequest("INVALID_PROXY_FAILOVER_CHAIN", "proxy_failover_chain entries must be positive integers")
			}
			addID(v)
		}
	case []int:
		for _, v := range typed {
			if v <= 0 {
				return nil, infraerrors.BadRequest("INVALID_PROXY_FAILOVER_CHAIN", "proxy_failover_chain entries must be positive integers")
			}
			addID(int64(v))
		}
	case []float64:
		for _, v := range typed {
			id, ok := parsePositiveProxyID(v)
			if !ok {
				return nil, infraerrors.BadRequest("INVALID_PROXY_FAILOVER_CHAIN", "proxy_failover_chain entries must be positive integers")
			}
			addID(id)
		}
	case []any:
		for _, elem := range typed {
			id, ok := parsePositiveProxyID(elem)
			if !ok {
				return nil, infraerrors.BadRequest("INVALID_PROXY_FAILOVER_CHAIN", "proxy_failover_chain entries must be positive integers")
			}
			addID(id)
		}
	default:
		return nil, infraerrors.BadRequest("INVALID_PROXY_FAILOVER_CHAIN", "proxy_failover_chain must be an array of positive proxy IDs")
	}

	if len(chain) > maxOpenAIProxyFailoverHops {
		return nil, infraerrors.BadRequest(
			"INVALID_PROXY_FAILOVER_CHAIN",
			fmt.Sprintf("proxy_failover_chain supports at most %d backup proxies", maxOpenAIProxyFailoverHops),
		)
	}
	return chain, nil
}

// GetProxyFailoverChain returns the account's ordered backup proxy IDs when a
// primary proxy is configured, defensively skipping invalid entries, the
// primary proxy ID itself, and duplicates, capped at maxOpenAIProxyFailoverHops.
func (a *Account) GetProxyFailoverChain() []int64 {
	if a == nil || a.ProxyID == nil || *a.ProxyID <= 0 || a.Extra == nil {
		return nil
	}
	raw, ok := a.Extra[AccountExtraProxyFailoverChain]
	if !ok || raw == nil {
		return nil
	}

	primaryID := *a.ProxyID
	seen := make(map[int64]struct{}, maxOpenAIProxyFailoverHops)
	chain := make([]int64, 0, maxOpenAIProxyFailoverHops)
	appendID := func(id int64) bool {
		if id <= 0 || id == primaryID {
			return false
		}
		if _, dup := seen[id]; dup {
			return false
		}
		seen[id] = struct{}{}
		chain = append(chain, id)
		return len(chain) >= maxOpenAIProxyFailoverHops
	}

	switch typed := raw.(type) {
	case []int64:
		for _, v := range typed {
			if appendID(v) {
				break
			}
		}
	case []int:
		for _, v := range typed {
			if appendID(int64(v)) {
				break
			}
		}
	case []float64:
		for _, v := range typed {
			if id, ok := parsePositiveProxyID(v); ok && appendID(id) {
				break
			}
		}
	case []any:
		for _, elem := range typed {
			if id, ok := parsePositiveProxyID(elem); ok && appendID(id) {
				break
			}
		}
	default:
		return nil
	}

	if len(chain) == 0 {
		return nil
	}
	return chain
}

// ValidateProxyFailoverChainExtra performs stateless validation of
// extra.proxy_failover_chain for HTTP handler entry points.
func ValidateProxyFailoverChainExtra(extra map[string]any) error {
	if extra == nil {
		return nil
	}
	raw, exists := extra[AccountExtraProxyFailoverChain]
	if !exists || raw == nil {
		return nil
	}
	_, err := parseProxyFailoverChainStrict(raw, nil)
	return err
}

func normalizeProxyFailoverChainExtra(
	platform string,
	primaryProxyID *int64,
	extra map[string]any,
	isPartialMerge bool,
) (map[string]any, error) {
	if extra == nil {
		return extra, nil
	}
	raw, exists := extra[AccountExtraProxyFailoverChain]
	if !exists {
		return extra, nil
	}

	normalized := maps.Clone(extra)
	if platform != PlatformOpenAI {
		if raw != nil {
			if _, err := parseProxyFailoverChainStrict(raw, nil); err != nil {
				return nil, err
			}
		}
		delete(normalized, AccountExtraProxyFailoverChain)
		return normalized, nil
	}

	chain, err := parseProxyFailoverChainStrict(raw, primaryProxyID)
	if err != nil {
		return nil, err
	}

	if primaryProxyID == nil || *primaryProxyID <= 0 || len(chain) == 0 {
		if isPartialMerge {
			normalized[AccountExtraProxyFailoverChain] = []int64{}
		} else {
			delete(normalized, AccountExtraProxyFailoverChain)
		}
		return normalized, nil
	}

	normalized[AccountExtraProxyFailoverChain] = chain
	return normalized, nil
}

func (r *openAIProxyFailoverRouter) resolveBackupProxy(
	ctx context.Context,
	repo ProxyRepository,
	primaryID int64,
	preloadedPrimary *Proxy,
	accountChain []int64,
	triedProxyIDs map[int64]struct{},
	now time.Time,
) (*Proxy, string, bool) {
	if r == nil || r.settings.disabled || primaryID <= 0 {
		return nil, "", false
	}

	if len(accountChain) > 0 {
		visited := map[int64]struct{}{primaryID: {}}
		checked := 0
		for _, candidateID := range accountChain {
			if candidateID <= 0 {
				continue
			}
			if _, seen := visited[candidateID]; seen {
				continue
			}
			visited[candidateID] = struct{}{}
			checked++
			if checked > maxOpenAIProxyFailoverHops {
				break
			}

			candidate, ok := r.lookupProxy(ctx, repo, candidateID, now)
			if !ok || candidate == nil {
				continue
			}

			urlStr, validURL := usableFailoverProxyURL(candidate, now)
			if validURL && !hasTriedProxyID(triedProxyIDs, candidate.ID) && !r.isProxyTripped(candidate.ID, now) {
				return candidate, urlStr, true
			}
		}
		// Account-level failover chain is explicit and strictly fail-closed:
		// when exhausted, never fall through to direct "" or primary's BackupProxyID.
		return nil, "", false
	}

	primary := preloadedPrimary
	if fresh, ok := r.lookupProxy(ctx, repo, primaryID, now); ok && fresh != nil {
		primary = fresh
	}
	if primary == nil || primary.FallbackMode != FallbackModeProxy || primary.BackupProxyID == nil || *primary.BackupProxyID <= 0 {
		return nil, "", false
	}

	visited := map[int64]struct{}{primaryID: {}}
	curID := *primary.BackupProxyID

	for hop := 0; hop < maxOpenAIProxyFailoverHops; hop++ {
		if curID <= 0 {
			break
		}
		if _, seen := visited[curID]; seen {
			break
		}
		visited[curID] = struct{}{}

		candidate, ok := r.lookupProxy(ctx, repo, curID, now)
		if !ok || candidate == nil {
			break
		}

		urlStr, validURL := usableFailoverProxyURL(candidate, now)
		if validURL && !hasTriedProxyID(triedProxyIDs, candidate.ID) && !r.isProxyTripped(candidate.ID, now) {
			return candidate, urlStr, true
		}

		// Candidate is unusable, already tried, or tripped: follow its proxy
		// backup chain only when explicitly configured with FallbackModeProxy.
		// FallbackModeDirect strictly stops here (fail-closed, never direct).
		if candidate.FallbackMode == FallbackModeProxy && candidate.BackupProxyID != nil && *candidate.BackupProxyID > 0 {
			curID = *candidate.BackupProxyID
			continue
		}
		break
	}
	return nil, "", false
}

func (r *openAIProxyFailoverRouter) resolveRoute(
	ctx context.Context,
	repo ProxyRepository,
	account *Account,
	triedProxyIDs map[int64]struct{},
	now time.Time,
) openAIProxyRoute {
	return r.resolveRouteWithMode(ctx, repo, account, triedProxyIDs, now, true)
}

func (r *openAIProxyFailoverRouter) resolveRouteReadOnly(
	ctx context.Context,
	repo ProxyRepository,
	account *Account,
	triedProxyIDs map[int64]struct{},
	now time.Time,
) openAIProxyRoute {
	return r.resolveRouteWithMode(ctx, repo, account, triedProxyIDs, now, false)
}

func (r *openAIProxyFailoverRouter) resolveRouteWithMode(
	ctx context.Context,
	repo ProxyRepository,
	account *Account,
	triedProxyIDs map[int64]struct{},
	now time.Time,
	allowProbeClaim bool,
) openAIProxyRoute {
	base := defaultOpenAIProxyRoute(account)
	if base.PrimaryProxyID <= 0 {
		return base
	}
	if r == nil || r.settings.disabled {
		if hasTriedProxyID(triedProxyIDs, base.PrimaryProxyID) {
			base.Exhausted = true
		}
		return base
	}

	accountChain := account.GetProxyFailoverChain()
	if r.settings.adaptiveWeighting {
		return r.resolveAdaptiveRoute(ctx, repo, account, base, accountChain, triedProxyIDs, now, allowProbeClaim)
	}

	// Primary was already tried in this request: strictly search untried healthy backups.
	if hasTriedProxyID(triedProxyIDs, base.PrimaryProxyID) {
		if backup, backupURL, ok := r.resolveBackupProxy(ctx, repo, base.PrimaryProxyID, base.EffectiveProxy, accountChain, triedProxyIDs, now); ok {
			return openAIProxyRoute{
				PrimaryProxyID: base.PrimaryProxyID,
				EffectiveProxy: backup,
				EffectiveID:    backup.ID,
				ProxyURL:       backupURL,
				IsFailover:     true,
			}
		}
		base.Exhausted = true
		return base
	}

	var state openAIProxyPrimaryState
	if allowProbeClaim {
		state = r.inspectOrClaimPrimary(base.PrimaryProxyID, now)
	} else {
		state = r.inspectPrimaryReadOnly(base.PrimaryProxyID)
	}
	switch state {
	case openAIProxyPrimaryClosed:
		return base
	case openAIProxyPrimaryProbe:
		base.IsProbe = true
		base.ProbeProxyID = base.PrimaryProxyID
		return base
	default: // openAIProxyPrimaryOpen
		if backup, backupURL, ok := r.resolveBackupProxy(ctx, repo, base.PrimaryProxyID, base.EffectiveProxy, accountChain, triedProxyIDs, now); ok {
			return openAIProxyRoute{
				PrimaryProxyID: base.PrimaryProxyID,
				EffectiveProxy: backup,
				EffectiveID:    backup.ID,
				ProxyURL:       backupURL,
				IsFailover:     true,
			}
		}
		if len(triedProxyIDs) > 0 {
			// Already attempted at least one backup in this request and no
			// further healthy backup exists; do not fall back to an open primary.
			base.Exhausted = true
			return base
		}
		// All-failed degradation on first attempt: keep primary's fail-closed URL
		// (never direct "") so normal transport error handling + account failover run.
		return base
	}
}

type adaptiveProxyCandidate struct {
	id        int64
	proxy     *Proxy
	url       string
	isPrimary bool
}

func (r *openAIProxyFailoverRouter) collectAdaptiveCandidates(
	ctx context.Context,
	repo ProxyRepository,
	primaryID int64,
	preloadedPrimary *Proxy,
	baseProxyURL string,
	accountChain []int64,
	now time.Time,
) []adaptiveProxyCandidate {
	candidates := make([]adaptiveProxyCandidate, 0, 1+maxOpenAIProxyFailoverHops)
	visited := map[int64]struct{}{primaryID: {}}

	primary := preloadedPrimary
	if primary == nil {
		if fresh, ok := r.lookupProxy(ctx, repo, primaryID, now); ok && fresh != nil {
			primary = fresh
		}
	}
	if primary != nil {
		if urlStr, valid := usableFailoverProxyURL(primary, now); valid {
			candidates = append(candidates, adaptiveProxyCandidate{
				id:        primaryID,
				proxy:     primary,
				url:       urlStr,
				isPrimary: true,
			})
		}
	} else if baseProxyURL != "" && baseProxyURL != FailClosedProxyURL {
		candidates = append(candidates, adaptiveProxyCandidate{
			id:        primaryID,
			url:       baseProxyURL,
			isPrimary: true,
		})
	}

	if len(accountChain) > 0 {
		checked := 0
		for _, candidateID := range accountChain {
			if candidateID <= 0 {
				continue
			}
			if _, seen := visited[candidateID]; seen {
				continue
			}
			visited[candidateID] = struct{}{}
			checked++
			if checked > maxOpenAIProxyFailoverHops {
				break
			}
			candidate, ok := r.lookupProxy(ctx, repo, candidateID, now)
			if !ok || candidate == nil {
				continue
			}
			if urlStr, valid := usableFailoverProxyURL(candidate, now); valid {
				candidates = append(candidates, adaptiveProxyCandidate{
					id:    candidate.ID,
					proxy: candidate,
					url:   urlStr,
				})
			}
		}
		return candidates
	}

	if fresh, ok := r.lookupProxy(ctx, repo, primaryID, now); ok && fresh != nil {
		primary = fresh
	}
	if primary == nil || primary.FallbackMode != FallbackModeProxy || primary.BackupProxyID == nil || *primary.BackupProxyID <= 0 {
		return candidates
	}
	curID := *primary.BackupProxyID
	for hop := 0; hop < maxOpenAIProxyFailoverHops; hop++ {
		if curID <= 0 {
			break
		}
		if _, seen := visited[curID]; seen {
			break
		}
		visited[curID] = struct{}{}

		candidate, ok := r.lookupProxy(ctx, repo, curID, now)
		if !ok || candidate == nil {
			break
		}
		if urlStr, valid := usableFailoverProxyURL(candidate, now); valid {
			candidates = append(candidates, adaptiveProxyCandidate{
				id:    candidate.ID,
				proxy: candidate,
				url:   urlStr,
			})
		}
		if candidate.FallbackMode == FallbackModeProxy && candidate.BackupProxyID != nil && *candidate.BackupProxyID > 0 {
			curID = *candidate.BackupProxyID
			continue
		}
		break
	}
	return candidates
}

func (r *openAIProxyFailoverRouter) resolveAdaptiveRoute(
	ctx context.Context,
	repo ProxyRepository,
	account *Account,
	base openAIProxyRoute,
	accountChain []int64,
	triedProxyIDs map[int64]struct{},
	now time.Time,
	updateSticky bool,
) openAIProxyRoute {
	candidates := r.collectAdaptiveCandidates(ctx, repo, base.PrimaryProxyID, base.EffectiveProxy, base.ProxyURL, accountChain, now)
	if len(candidates) == 0 {
		if len(triedProxyIDs) > 0 {
			base.Exhausted = true
		}
		return base
	}

	var accountID int64
	if account != nil {
		accountID = account.ID
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	type scoredCandidate struct {
		cand          adaptiveProxyCandidate
		score         float64
		tripped       bool
		failoverUntil time.Time
	}
	healthy := make([]scoredCandidate, 0, len(candidates))
	tripped := make([]scoredCandidate, 0, len(candidates))

	for _, cand := range candidates {
		if hasTriedProxyID(triedProxyIDs, cand.id) {
			continue
		}
		entry := r.entries[cand.id]
		isTripped := !entry.failoverUntil.IsZero() && now.Before(entry.failoverUntil)
		sc := scoredCandidate{
			cand:          cand,
			score:         r.effectiveScoreLocked(cand.id, cand.isPrimary, now),
			tripped:       isTripped,
			failoverUntil: entry.failoverUntil,
		}
		if isTripped {
			tripped = append(tripped, sc)
		} else {
			healthy = append(healthy, sc)
		}
	}

	if len(healthy) > 0 {
		bestIdx := 0
		for i := 1; i < len(healthy); i++ {
			if healthy[i].score > healthy[bestIdx].score {
				bestIdx = i
			}
		}
		chosen := healthy[bestIdx]
		if accountID > 0 {
			if stickyID := r.activeProxyByAccount[accountID]; stickyID > 0 && stickyID != chosen.cand.id {
				for i := range healthy {
					if healthy[i].cand.id == stickyID {
						if healthy[i].score+r.settings.switchMargin >= chosen.score {
							chosen = healthy[i]
						}
						break
					}
				}
			}
			if updateSticky {
				r.setAccountActiveProxyLocked(accountID, chosen.cand.id)
			}
		}
		return openAIProxyRoute{
			PrimaryProxyID: base.PrimaryProxyID,
			EffectiveProxy: chosen.cand.proxy,
			EffectiveID:    chosen.cand.id,
			ProxyURL:       chosen.cand.url,
			IsFailover:     chosen.cand.id != base.PrimaryProxyID,
		}
	}

	if len(triedProxyIDs) > 0 || len(tripped) == 0 {
		base.Exhausted = true
		return base
	}

	// All candidates are currently cooling down on first attempt: degrade
	// fail-closed to the candidate closest to recovery (tie-break by score).
	bestIdx := 0
	for i := 1; i < len(tripped); i++ {
		if tripped[i].failoverUntil.Before(tripped[bestIdx].failoverUntil) ||
			(tripped[i].failoverUntil.Equal(tripped[bestIdx].failoverUntil) && tripped[i].score > tripped[bestIdx].score) {
			bestIdx = i
		}
	}
	chosen := tripped[bestIdx]
	return openAIProxyRoute{
		PrimaryProxyID: base.PrimaryProxyID,
		EffectiveProxy: chosen.cand.proxy,
		EffectiveID:    chosen.cand.id,
		ProxyURL:       chosen.cand.url,
		IsFailover:     chosen.cand.id != base.PrimaryProxyID,
	}
}

func (r *openAIProxyFailoverRouter) hasHealthyBackupProxy(
	ctx context.Context,
	repo ProxyRepository,
	account *Account,
	excludeProxyIDs map[int64]struct{},
	now time.Time,
) bool {
	if r == nil || r.settings.disabled || account == nil || account.ProxyID == nil || *account.ProxyID <= 0 {
		return false
	}
	primaryID := *account.ProxyID
	var preloaded *Proxy
	if account.Proxy != nil && (account.Proxy.ID == 0 || account.Proxy.ID == primaryID) {
		preloaded = account.Proxy
	}
	if r.settings.adaptiveWeighting {
		candidates := r.collectAdaptiveCandidates(ctx, repo, primaryID, preloaded, AccountProxyURLFailClosed(account), account.GetProxyFailoverChain(), now)
		for _, cand := range candidates {
			if !hasTriedProxyID(excludeProxyIDs, cand.id) && !r.isProxyTripped(cand.id, now) {
				return true
			}
		}
		return false
	}
	_, _, ok := r.resolveBackupProxy(ctx, repo, primaryID, preloaded, account.GetProxyFailoverChain(), excludeProxyIDs, now)
	return ok
}

// isLocalUpstreamHostValidationError reports errors returned locally by
// validateRequestHost / urlvalidator / redirect limit before any proxy network
// problem occurred. Switching proxies cannot fix these local validation failures.
func isLocalUpstreamHostValidationError(err error) bool {
	if err == nil {
		return false
	}
	lower := strings.ToLower(strings.TrimSpace(err.Error()))
	if lower == "" {
		return false
	}
	localMarkers := []string{
		"request url is nil",
		"request host is empty",
		"host is not allowed",
		"is not allowed",
		"allowlist is not configured",
		"invalid url:",
		"invalid url scheme:",
		"invalid host",
		"invalid port",
		"stopped after 10 redirects",
	}
	for _, marker := range localMarkers {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

// shouldTriggerOpenAIProxyTransportFailover classifies pre-output transport
// errors that indicate proxy/dial/TLS/egress failure rather than client
// cancellation, caller deadline, plugin hand-off, or local SSRF validation.
func shouldTriggerOpenAIProxyTransportFailover(ctx context.Context, err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) {
		return false
	}
	if ctx != nil && ctx.Err() != nil {
		return false
	}
	if openAIUpstreamRequestMayHaveReachedUpstreamViaPlugin(err) {
		return false
	}
	if errors.Is(err, ErrUpstreamResponseBodyTooLarge) {
		return false
	}
	if isLocalUpstreamHostValidationError(err) {
		return false
	}

	if classifyUpstreamTransportError(err) != upstreamTransportTransient {
		return true
	}
	if isOpenAIUpstreamConnectionResetError(err) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	// Dial / TLS handshake timeout when the caller context itself has not timed out
	// (e.g. tlsfingerprint/dialer.go "TLS handshake failed: context deadline exceeded").
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		return true
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return true
	}

	lower := strings.ToLower(strings.TrimSpace(err.Error()))
	if lower == "" {
		return false
	}
	transportMarkers := []string{
		"proxyconnect",
		"socks",
		"tls handshake",
		"remote error: tls",
		"i/o timeout",
		"client.timeout",
		"timeout awaiting response headers",
		"unexpected eof",
	}
	for _, marker := range transportMarkers {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	if strings.Contains(lower, "context deadline exceeded") && (ctx == nil || ctx.Err() == nil) {
		return true
	}
	return false
}

// shouldTriggerOpenAIProxyStreamFailover classifies upstream stream read or
// truncation failures caused by proxy/egress instability, excluding client
// cancellation, caller deadline, response-size/scanner limits, and reader panics.
func shouldTriggerOpenAIProxyStreamFailover(ctx context.Context, err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) {
		return false
	}
	if ctx != nil && ctx.Err() != nil {
		return false
	}
	if errors.Is(err, bufio.ErrTooLong) ||
		errors.Is(err, ErrUpstreamResponseBodyTooLarge) ||
		errors.Is(err, errOpenAISSEPanic) ||
		errors.Is(err, errOpenAIFirstOutputScannerLimit) ||
		errors.Is(err, errSSETransportLimit) {
		return false
	}
	var failoverErr *UpstreamFailoverError
	if errors.As(err, &failoverErr) {
		return false
	}
	if _, ok := asOpenAICompactFallbackSignal(err); ok {
		return false
	}
	if isLocalUpstreamHostValidationError(err) {
		return false
	}

	if errors.Is(err, ErrOpenAIUpstreamStreamTruncated) ||
		isOpenAIUpstreamConnectionResetError(err) ||
		errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		return true
	}
	var streamReadErr *openAIUpstreamStreamReadError
	if errors.As(err, &streamReadErr) {
		return true
	}

	lower := strings.ToLower(strings.TrimSpace(err.Error()))
	if lower == "" {
		return false
	}
	streamMarkers := []string{
		"stream error: stream id",
		"missing terminal event",
		"ended before terminal event",
		"ended before a terminal event",
		"unexpected eof",
		"connection reset",
		"broken pipe",
		"i/o timeout",
		"http2:",
		"proxyconnect",
		"socks",
	}
	for _, marker := range streamMarkers {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

func openAIProxyFailoverRetryAllowed(c *gin.Context, ctx context.Context, outputSizeBefore int) bool {
	if ctx != nil && ctx.Err() != nil {
		return false
	}
	if c == nil || c.Writer == nil {
		return true
	}
	if IsResponseCommitted(c) {
		return false
	}
	return OpenAICompactKeepaliveAdjustedWrittenSize(c) == outputSizeBefore
}

type openAIProxyFailoverAttempt struct {
	account          *Account
	route            openAIProxyRoute
	triedProxyIDs    map[int64]struct{}
	outputSizeBefore int
	allowProxyRetry  bool
}

func setOpenAIProxyRoute(c *gin.Context, route openAIProxyRoute) {
	if c == nil {
		return
	}
	c.Set(openAIProxyRouteContextKey, route)
}

func setOpenAIProxyFailoverAttempt(c *gin.Context, attempt openAIProxyFailoverAttempt) {
	if c == nil {
		return
	}
	c.Set(openAIProxyRouteContextKey, attempt.route)
	c.Set(openAIProxyFailoverAttemptContextKey, attempt)
}

func getOpenAIProxyFailoverAttempt(c *gin.Context) (openAIProxyFailoverAttempt, bool) {
	if c == nil {
		return openAIProxyFailoverAttempt{}, false
	}
	raw, ok := c.Get(openAIProxyFailoverAttemptContextKey)
	if !ok {
		return openAIProxyFailoverAttempt{}, false
	}
	attempt, valid := raw.(openAIProxyFailoverAttempt)
	return attempt, valid
}

func getOpenAIProxyRoute(c *gin.Context, account *Account) openAIProxyRoute {
	if c != nil {
		if raw, ok := c.Get(openAIProxyRouteContextKey); ok {
			if route, valid := raw.(openAIProxyRoute); valid && (route.EffectiveID > 0 || route.PrimaryProxyID > 0) {
				return route
			}
		}
	}
	return defaultOpenAIProxyRoute(account)
}

func getOpenAIProxyPrimaryAccount(c *gin.Context, fallback *Account) *Account {
	if attempt, ok := getOpenAIProxyFailoverAttempt(c); ok && attempt.account != nil {
		return attempt.account
	}
	return fallback
}

func (s *OpenAIGatewayService) resolveOpenAIProxyRoute(
	ctx context.Context,
	account *Account,
	triedProxyIDs map[int64]struct{},
) openAIProxyRoute {
	if s == nil {
		return defaultOpenAIProxyRoute(account)
	}
	router := s.getOpenAIProxyFailoverRouter()
	if router == nil {
		return defaultOpenAIProxyRoute(account)
	}
	return router.resolveRoute(ctx, s.openAIProxyRepo(), account, triedProxyIDs, time.Now())
}

func (s *OpenAIGatewayService) resolveOpenAIProxyRouteReadOnly(
	ctx context.Context,
	account *Account,
	triedProxyIDs map[int64]struct{},
) openAIProxyRoute {
	if s == nil {
		return defaultOpenAIProxyRoute(account)
	}
	router := s.getOpenAIProxyFailoverRouter()
	if router == nil {
		return defaultOpenAIProxyRoute(account)
	}
	return router.resolveRouteReadOnly(ctx, s.openAIProxyRepo(), account, triedProxyIDs, time.Now())
}

func (s *OpenAIGatewayService) resolveNextOpenAIProxyRoute(
	ctx context.Context,
	account *Account,
	triedProxyIDs map[int64]struct{},
	failedProxyID int64,
) openAIProxyRoute {
	nextTried := make(map[int64]struct{}, len(triedProxyIDs)+1)
	for id := range triedProxyIDs {
		nextTried[id] = struct{}{}
	}
	if failedProxyID > 0 {
		nextTried[failedProxyID] = struct{}{}
	}
	return s.resolveOpenAIProxyRoute(ctx, account, nextTried)
}

// ResolveOpenAIProxyAccountView resolves the current runtime failover proxy
// route for account without claiming Half-Open probe leases and returns
// (effectiveAccount, proxyURL). Used by auxiliary OpenAI callers such as quota
// probes so they follow active backup failovers without stealing probe leases.
func (s *OpenAIGatewayService) ResolveOpenAIProxyAccountView(ctx context.Context, account *Account) (*Account, string) {
	route := s.resolveOpenAIProxyRouteReadOnly(ctx, account, nil)
	return route.accountView(account), route.ProxyURL
}

func (s *OpenAIGatewayService) recordOpenAIProxyTransportSuccess(route openAIProxyRoute) {
	s.recordOpenAIProxyTransportSuccessWithLatency(route, 0)
}

func (s *OpenAIGatewayService) recordOpenAIProxyTransportSuccessWithLatency(route openAIProxyRoute, latency time.Duration) {
	if s == nil || route.EffectiveID <= 0 {
		return
	}
	router := s.getOpenAIProxyFailoverRouter()
	if router == nil {
		return
	}
	if recovered := router.recordSuccessWithLatency(route.EffectiveID, latency, time.Now()); recovered {
		logger.L().With(zap.String("component", "service.openai_gateway")).Info(
			"openai.proxy_failover_recovered",
			zap.Int64("proxy_id", route.EffectiveID),
			zap.Int64("primary_proxy_id", route.PrimaryProxyID),
			zap.Bool("was_probe", route.IsProbe),
		)
	}
}

func (s *OpenAIGatewayService) releaseOpenAIProxyProbe(route openAIProxyRoute) {
	if s == nil || !route.IsProbe || route.ProbeProxyID <= 0 {
		return
	}
	if router := s.getOpenAIProxyFailoverRouter(); router != nil {
		router.releaseProbe(route.ProbeProxyID)
	}
}

func (s *OpenAIGatewayService) recordOpenAIProxyTransportFailure(account *Account, route openAIProxyRoute, err error) bool {
	if s == nil || route.EffectiveID <= 0 || err == nil {
		return false
	}
	router := s.getOpenAIProxyFailoverRouter()
	if router == nil {
		return false
	}
	tripped, until := router.recordFailure(route.EffectiveID, openAIProxyFailureKindTransport, route.IsProbe, time.Now())
	if tripped {
		var accountID int64
		if account != nil {
			accountID = account.ID
		}
		logger.L().With(zap.String("component", "service.openai_gateway")).Warn(
			"openai.proxy_failover_tripped",
			zap.Int64("proxy_id", route.EffectiveID),
			zap.Int64("primary_proxy_id", route.PrimaryProxyID),
			zap.Int64("account_id", accountID),
			zap.String("reason", "transport"),
			zap.Bool("was_probe", route.IsProbe),
			zap.Time("until", until),
			zap.String("error", sanitizeUpstreamErrorMessage(err.Error())),
		)
	}
	return tripped
}

func (s *OpenAIGatewayService) handleOpenAIProxyTransportFailure(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	route openAIProxyRoute,
	triedProxyIDs map[int64]struct{},
	outputSizeBefore int,
	allowProxyRetry bool,
	err error,
) *openAIProxyFailoverRetrySignal {
	if s == nil || account == nil || route.EffectiveID <= 0 || !shouldTriggerOpenAIProxyTransportFailover(ctx, err) {
		return nil
	}
	s.recordOpenAIProxyTransportFailure(account, route, err)
	if !allowProxyRetry || !openAIProxyFailoverRetryAllowed(c, ctx, outputSizeBefore) {
		return nil
	}
	nextRoute := s.resolveNextOpenAIProxyRoute(ctx, account, triedProxyIDs, route.EffectiveID)
	if nextRoute.Exhausted || nextRoute.EffectiveID <= 0 || nextRoute.EffectiveID == route.EffectiveID {
		return nil
	}
	logger.L().With(zap.String("component", "service.openai_gateway")).Warn(
		"openai.proxy_failover_retry",
		zap.Int64("account_id", account.ID),
		zap.Int64("from_proxy_id", route.EffectiveID),
		zap.Int64("to_proxy_id", nextRoute.EffectiveID),
		zap.Int64("primary_proxy_id", route.PrimaryProxyID),
		zap.String("reason", "transport"),
		zap.String("error", sanitizeUpstreamErrorMessage(err.Error())),
	)
	return &openAIProxyFailoverRetrySignal{
		failedProxyID: route.EffectiveID,
		nextRoute:     nextRoute,
		cause:         err,
	}
}

func (s *OpenAIGatewayService) recordOpenAIProxyStreamFailure(
	ctx context.Context,
	account *Account,
	route openAIProxyRoute,
	streamErr error,
	upstreamRequestID string,
) {
	if s == nil || account == nil || streamErr == nil {
		return
	}
	now := time.Now()
	effectiveAccount := route.accountView(account)
	router := s.getOpenAIProxyFailoverRouter()
	if shouldTriggerOpenAIProxyStreamFailover(ctx, streamErr) && router != nil && !router.settings.disabled && route.EffectiveID > 0 {
		tripped, until := router.recordFailure(route.EffectiveID, openAIProxyFailureKindStream, route.IsProbe, now)
		if tripped {
			logger.L().With(zap.String("component", "service.openai_gateway")).Warn(
				"openai.proxy_failover_tripped",
				zap.Int64("proxy_id", route.EffectiveID),
				zap.Int64("primary_proxy_id", route.PrimaryProxyID),
				zap.Int64("account_id", account.ID),
				zap.String("reason", "stream"),
				zap.Bool("was_probe", route.IsProbe),
				zap.Time("until", until),
				zap.String("upstream_request_id", upstreamRequestID),
				zap.String("error", sanitizeUpstreamErrorMessage(streamErr.Error())),
			)
		}
		exclude := map[int64]struct{}{route.EffectiveID: {}}
		if router.hasHealthyBackupProxy(ctx, s.openAIProxyRepo(), account, exclude, now) {
			// Healthy backup proxy is available: skip account-level stream
			// quarantine so single-account pools stay schedulable via backup.
			return
		}
	}

	if errors.Is(streamErr, bufio.ErrTooLong) ||
		errors.Is(streamErr, ErrUpstreamResponseBodyTooLarge) ||
		errors.Is(streamErr, errOpenAISSEPanic) ||
		errors.Is(streamErr, errOpenAIFirstOutputScannerLimit) ||
		errors.Is(streamErr, errSSETransportLimit) {
		return
	}
	s.recordOpenAIProxyStreamDisconnect(effectiveAccount, streamErr, upstreamRequestID)
	if route.IsFailover && account.ProxyID != nil && *account.ProxyID > 0 && *account.ProxyID != route.EffectiveID {
		s.recordOpenAIProxyStreamDisconnect(account, streamErr, upstreamRequestID)
	}
}

func (s *OpenAIGatewayService) recordOpenAIProxyStreamRouterFailure(
	ctx context.Context,
	account *Account,
	route openAIProxyRoute,
	streamErr error,
	reason string,
	upstreamRequestID string,
) bool {
	if s == nil || account == nil || route.EffectiveID <= 0 || !shouldTriggerOpenAIProxyStreamFailover(ctx, streamErr) {
		return false
	}
	router := s.getOpenAIProxyFailoverRouter()
	if router == nil || router.settings.disabled {
		return false
	}
	tripped, until := router.recordFailure(route.EffectiveID, openAIProxyFailureKindStream, route.IsProbe, time.Now())
	if tripped {
		logger.L().With(zap.String("component", "service.openai_gateway")).Warn(
			"openai.proxy_failover_tripped",
			zap.Int64("proxy_id", route.EffectiveID),
			zap.Int64("primary_proxy_id", route.PrimaryProxyID),
			zap.Int64("account_id", account.ID),
			zap.String("reason", reason),
			zap.Bool("was_probe", route.IsProbe),
			zap.Time("until", until),
			zap.String("upstream_request_id", upstreamRequestID),
			zap.String("error", sanitizeUpstreamErrorMessage(streamErr.Error())),
		)
	}
	return tripped
}

func (s *OpenAIGatewayService) handleOpenAIProxyPreOutputStreamFailure(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	route openAIProxyRoute,
	triedProxyIDs map[int64]struct{},
	outputSizeBefore int,
	allowProxyRetry bool,
	streamErr error,
	upstreamRequestID string,
) *openAIProxyFailoverRetrySignal {
	if s == nil || account == nil || route.EffectiveID <= 0 || !shouldTriggerOpenAIProxyStreamFailover(ctx, streamErr) {
		return nil
	}
	s.recordOpenAIProxyStreamRouterFailure(ctx, account, route, streamErr, "stream_pre_output", upstreamRequestID)
	if !allowProxyRetry || !openAIProxyFailoverRetryAllowed(c, ctx, outputSizeBefore) {
		return nil
	}
	nextRoute := s.resolveNextOpenAIProxyRoute(ctx, account, triedProxyIDs, route.EffectiveID)
	if nextRoute.Exhausted || nextRoute.EffectiveID <= 0 || nextRoute.EffectiveID == route.EffectiveID {
		return nil
	}
	logger.L().With(zap.String("component", "service.openai_gateway")).Warn(
		"openai.proxy_failover_retry",
		zap.Int64("account_id", account.ID),
		zap.Int64("from_proxy_id", route.EffectiveID),
		zap.Int64("to_proxy_id", nextRoute.EffectiveID),
		zap.Int64("primary_proxy_id", route.PrimaryProxyID),
		zap.String("reason", "stream_pre_output"),
		zap.String("upstream_request_id", upstreamRequestID),
		zap.String("error", sanitizeUpstreamErrorMessage(streamErr.Error())),
	)
	return &openAIProxyFailoverRetrySignal{
		failedProxyID: route.EffectiveID,
		nextRoute:     nextRoute,
		cause:         streamErr,
	}
}

func (s *OpenAIGatewayService) tryOpenAIProxyPreOutputStreamFailoverFromContext(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	streamErr error,
	upstreamRequestID string,
) *openAIProxyFailoverRetrySignal {
	attempt, ok := getOpenAIProxyFailoverAttempt(c)
	if !ok {
		return nil
	}
	primaryAccount := attempt.account
	if primaryAccount == nil {
		primaryAccount = account
	}
	return s.handleOpenAIProxyPreOutputStreamFailure(
		ctx,
		c,
		primaryAccount,
		attempt.route,
		attempt.triedProxyIDs,
		attempt.outputSizeBefore,
		attempt.allowProxyRetry,
		streamErr,
		upstreamRequestID,
	)
}

func (s *OpenAIGatewayService) clearOpenAIProxyStreamFailure(account *Account, route openAIProxyRoute) {
	if s == nil || account == nil {
		return
	}
	s.recordOpenAIProxyTransportSuccess(route)
	effectiveAccount := route.accountView(account)
	s.clearOpenAIProxyStreamDisconnect(effectiveAccount)
	if route.IsFailover && account.ProxyID != nil && *account.ProxyID > 0 && *account.ProxyID != route.EffectiveID {
		s.clearOpenAIProxyStreamDisconnect(account)
	}
}

// OpenAIProxyHealthItem describes the live adaptive health metrics for one
// proxy inside an account's proxy pool.
type OpenAIProxyHealthItem struct {
	ProxyID              int64   `json:"proxy_id"`
	IsPrimary            bool    `json:"is_primary"`
	IsActive             bool    `json:"is_active"`
	HealthScore          float64 `json:"health_score"`
	EffectiveScore       float64 `json:"effective_score"`
	LatencyEWMAMs        float64 `json:"latency_ewma_ms"`
	InCooldown           bool    `json:"in_cooldown"`
	CooldownRemainingSec int64   `json:"cooldown_remaining_sec"`
	ConsecutiveFailures  int     `json:"consecutive_failures"`
}

// OpenAIProxyPoolStatusSnapshot is returned by the admin live proxy-pool status
// endpoint so operators can inspect real-time proxy health scores and which
// proxy is currently sticky-active for an account.
type OpenAIProxyPoolStatusSnapshot struct {
	AdaptiveWeighting bool                    `json:"adaptive_weighting"`
	ActiveProxyID     int64                   `json:"active_proxy_id"`
	Proxies           []OpenAIProxyHealthItem `json:"proxies"`
}

// GetAccountProxyPoolStatus computes a live, read-only snapshot of every proxy
// configured in the account's proxy pool (primary + failover chain, or primary
// backup when no explicit chain is set) without mutating router state.
func (s *OpenAIGatewayService) GetAccountProxyPoolStatus(ctx context.Context, account *Account) *OpenAIProxyPoolStatusSnapshot {
	snap := &OpenAIProxyPoolStatusSnapshot{
		Proxies: []OpenAIProxyHealthItem{},
	}
	if s == nil || account == nil || account.ProxyID == nil || *account.ProxyID <= 0 {
		return snap
	}
	r := s.getOpenAIProxyFailoverRouter()
	if r == nil {
		return snap
	}
	snap.AdaptiveWeighting = r.settings.adaptiveWeighting

	primaryID := *account.ProxyID
	candidateIDs := []int64{primaryID}
	seen := map[int64]struct{}{primaryID: {}}
	chainIDs := account.GetProxyFailoverChain()
	if len(chainIDs) > 0 {
		for _, id := range chainIDs {
			if id > 0 {
				if _, dup := seen[id]; !dup {
					seen[id] = struct{}{}
					candidateIDs = append(candidateIDs, id)
				}
			}
		}
	} else {
		now := time.Now()
		primaryProxy := account.Proxy
		if primaryProxy == nil || primaryProxy.ID != primaryID {
			if loaded, ok := r.lookupProxy(ctx, s.proxyRepo, primaryID, now); ok {
				primaryProxy = loaded
			}
		}
		if primaryProxy != nil && primaryProxy.BackupProxyID != nil && *primaryProxy.BackupProxyID > 0 {
			bid := *primaryProxy.BackupProxyID
			if _, dup := seen[bid]; !dup {
				seen[bid] = struct{}{}
				candidateIDs = append(candidateIDs, bid)
			}
		}
	}

	now := time.Now()
	r.mu.Lock()
	defer r.mu.Unlock()

	stickyActive := int64(0)
	if r.activeProxyByAccount != nil && account.ID > 0 {
		if id := r.activeProxyByAccount[account.ID]; id > 0 {
			if _, ok := seen[id]; ok {
				stickyActive = id
			}
		}
	}

	items := make([]OpenAIProxyHealthItem, 0, len(candidateIDs))
	bestCandidateID := int64(0)
	bestCandidateScore := -1.0
	for i, id := range candidateIDs {
		isPrimary := i == 0
		entry, ok := r.entries[id]
		baseScore := openAIProxyAdaptiveBaseScore
		latencyMs := 0.0
		inCooldown := false
		cooldownSec := int64(0)
		consecutive := 0
		if ok {
			baseScore = r.recoveredBaseScoreLocked(entry, now)
			latencyMs = math.Round(entry.ewmaLatencyMs*10) / 10
			if !entry.failoverUntil.IsZero() && now.Before(entry.failoverUntil) {
				inCooldown = true
				cooldownSec = int64(math.Ceil(entry.failoverUntil.Sub(now).Seconds()))
			}
			consecutive = entry.consecutiveTrips
		}
		effScore := r.effectiveScoreLocked(id, isPrimary, now)
		item := OpenAIProxyHealthItem{
			ProxyID:              id,
			IsPrimary:            isPrimary,
			HealthScore:          math.Round(baseScore*10) / 10,
			EffectiveScore:       math.Round(effScore*10) / 10,
			LatencyEWMAMs:        latencyMs,
			InCooldown:           inCooldown,
			CooldownRemainingSec: cooldownSec,
			ConsecutiveFailures:  consecutive,
		}
		items = append(items, item)
		if !inCooldown && (bestCandidateID == 0 || effScore > bestCandidateScore) {
			bestCandidateID = id
			bestCandidateScore = effScore
		}
	}

	activeID := stickyActive
	if activeID == 0 {
		activeID = bestCandidateID
	}
	// If sticky active proxy is currently in cooldown while another healthy candidate exists, highlight the healthy candidate.
	if activeID != 0 {
		for _, item := range items {
			if item.ProxyID == activeID && item.InCooldown && bestCandidateID != 0 {
				activeID = bestCandidateID
				break
			}
		}
	}
	snap.ActiveProxyID = activeID
	for i := range items {
		items[i].IsActive = items[i].ProxyID == activeID && activeID > 0
	}
	snap.Proxies = items
	return snap
}
