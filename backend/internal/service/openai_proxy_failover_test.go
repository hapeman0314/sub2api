package service

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/gin-gonic/gin"
	"github.com/imroc/req/v3"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

type failoverStubProxyRepo struct {
	ProxyRepository
	mu      sync.Mutex
	proxies map[int64]*Proxy
	err     error
	gets    map[int64]int
}

func newFailoverStubProxyRepo(proxies ...*Proxy) *failoverStubProxyRepo {
	m := make(map[int64]*Proxy, len(proxies))
	for _, p := range proxies {
		if p != nil {
			m[p.ID] = cloneProxyShallow(p)
		}
	}
	return &failoverStubProxyRepo{
		proxies: m,
		gets:    make(map[int64]int),
	}
}

func (r *failoverStubProxyRepo) GetByID(_ context.Context, id int64) (*Proxy, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.gets[id]++
	if r.err != nil {
		return nil, r.err
	}
	p, ok := r.proxies[id]
	if !ok {
		return nil, ErrProxyNotFound
	}
	return cloneProxyShallow(p), nil
}

func (r *failoverStubProxyRepo) getCount(id int64) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.gets[id]
}

type failoverStubHTTPUpstream struct {
	mu        sync.Mutex
	proxyURLs []string
	bodies    [][]byte
	handler   func(attempt int, req *http.Request, proxyURL string) (*http.Response, error)
}

func (u *failoverStubHTTPUpstream) Do(req *http.Request, proxyURL string, _ int64, _ int) (*http.Response, error) {
	u.mu.Lock()
	attempt := len(u.proxyURLs)
	u.proxyURLs = append(u.proxyURLs, proxyURL)
	var bodyCopy []byte
	if req != nil && req.Body != nil {
		b, _ := io.ReadAll(req.Body)
		bodyCopy = append([]byte(nil), b...)
		_ = req.Body.Close()
		req.Body = io.NopCloser(bytes.NewReader(b))
	}
	u.bodies = append(u.bodies, bodyCopy)
	handler := u.handler
	u.mu.Unlock()

	if handler == nil {
		return nil, errors.New("unexpected upstream call")
	}
	return handler(attempt, req, proxyURL)
}

func (u *failoverStubHTTPUpstream) DoWithTLS(req *http.Request, proxyURL string, accountID int64, accountConcurrency int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return u.Do(req, proxyURL, accountID, accountConcurrency)
}

type failoverStubWSDialer struct {
	mu        sync.Mutex
	proxyURLs []string
	handler   func(attempt int, proxyURL string) (openAIWSClientConn, int, http.Header, error)
}

func (d *failoverStubWSDialer) Dial(_ context.Context, _ string, _ http.Header, proxyURL string) (openAIWSClientConn, int, http.Header, error) {
	d.mu.Lock()
	attempt := len(d.proxyURLs)
	d.proxyURLs = append(d.proxyURLs, proxyURL)
	handler := d.handler
	d.mu.Unlock()
	return handler(attempt, proxyURL)
}

func (d *failoverStubWSDialer) recordedProxyURLs() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.proxyURLs...)
}

type failoverErrThenDataBody struct {
	chunks [][]byte
	err    error
	index  int
}

func (b *failoverErrThenDataBody) Read(p []byte) (int, error) {
	if b.index < len(b.chunks) {
		n := copy(p, b.chunks[b.index])
		if n < len(b.chunks[b.index]) {
			b.chunks[b.index] = b.chunks[b.index][n:]
		} else {
			b.index++
		}
		return n, nil
	}
	if b.err != nil {
		return 0, b.err
	}
	return 0, io.EOF
}

func (b *failoverErrThenDataBody) Close() error { return nil }

func makeFailoverTestProxy(id int64, host string, fallbackMode string, backupID *int64) *Proxy {
	return &Proxy{
		ID:            id,
		Name:          fmt.Sprintf("proxy-%d", id),
		Protocol:      "socks5",
		Host:          host,
		Port:          1080,
		Status:        StatusActive,
		FallbackMode:  fallbackMode,
		BackupProxyID: backupID,
	}
}

func failoverInt64Ptr(v int64) *int64 { return &v }

func TestOpenAIProxyFailoverRouterStateMachine(t *testing.T) {
	base := time.Unix(1_800_000_000, 0)
	primary := makeFailoverTestProxy(10, "primary.example.com", FallbackModeProxy, failoverInt64Ptr(20))
	backup := makeFailoverTestProxy(20, "backup.example.com", FallbackModeNone, nil)
	repo := newFailoverStubProxyRepo(primary, backup)

	account := &Account{
		ID:       1,
		Platform: PlatformOpenAI,
		Type:     AccountTypeOAuth,
		ProxyID:  failoverInt64Ptr(primary.ID),
		Proxy:    primary,
	}

	router := newOpenAIProxyFailoverRouter(openAIProxyFailoverSettings{
		transportFailureThreshold: 1,
		streamFailureThreshold:    1,
		failureWindow:             time.Minute,
		failoverTTL:               5 * time.Minute,
		maxFailoverTTL:            30 * time.Minute,
		probeLease:                30 * time.Second,
		maxEntries:                16,
		lookupTTL:                 30 * time.Second,
	})

	// 1. Closed: routes directly to primary without hitting repo.
	route := router.resolveRoute(context.Background(), repo, account, nil, base)
	require.False(t, route.IsFailover)
	require.False(t, route.IsProbe)
	require.Equal(t, primary.ID, route.EffectiveID)
	require.Equal(t, primary.URL(), route.ProxyURL)
	require.Zero(t, repo.getCount(primary.ID))
	require.Zero(t, repo.getCount(backup.ID))

	// 2. Trip primary -> Open for 5m.
	tripped, until := router.recordFailure(primary.ID, openAIProxyFailureKindTransport, false, base)
	require.True(t, tripped)
	require.Equal(t, base.Add(5*time.Minute), until)

	openRoute := router.resolveRoute(context.Background(), repo, account, nil, base.Add(time.Minute))
	require.True(t, openRoute.IsFailover)
	require.False(t, openRoute.IsProbe)
	require.Equal(t, backup.ID, openRoute.EffectiveID)
	require.Equal(t, backup.URL(), openRoute.ProxyURL)

	// 3. Half-open single-flight probe: only first caller probes; concurrent caller stays on backup.
	halfOpenAt := until
	probeRoute := router.resolveRoute(context.Background(), repo, account, nil, halfOpenAt)
	require.False(t, probeRoute.IsFailover)
	require.True(t, probeRoute.IsProbe)
	require.Equal(t, primary.ID, probeRoute.ProbeProxyID)
	require.Equal(t, primary.ID, probeRoute.EffectiveID)

	concurrentRoute := router.resolveRoute(context.Background(), repo, account, nil, halfOpenAt.Add(5*time.Second))
	require.True(t, concurrentRoute.IsFailover)
	require.False(t, concurrentRoute.IsProbe)
	require.Equal(t, backup.ID, concurrentRoute.EffectiveID)

	// 4. Probe canceled by client -> releaseProbe frees probing without altering failoverUntil.
	router.releaseProbe(primary.ID)
	retryProbe := router.resolveRoute(context.Background(), repo, account, nil, halfOpenAt.Add(6*time.Second))
	require.True(t, retryProbe.IsProbe)
	require.Equal(t, primary.ID, retryProbe.ProbeProxyID)

	// 5. Probe fails -> exponential backoff 10m -> 20m -> 30m cap.
	fail1At := halfOpenAt.Add(7 * time.Second)
	tripped, until2 := router.recordFailure(primary.ID, openAIProxyFailureKindTransport, true, fail1At)
	require.True(t, tripped)
	require.Equal(t, fail1At.Add(10*time.Minute), until2)

	fail2At := until2
	probe2 := router.resolveRoute(context.Background(), repo, account, nil, fail2At)
	require.True(t, probe2.IsProbe)
	tripped, until3 := router.recordFailure(primary.ID, openAIProxyFailureKindTransport, true, fail2At)
	require.True(t, tripped)
	require.Equal(t, fail2At.Add(20*time.Minute), until3)

	fail3At := until3
	probe3 := router.resolveRoute(context.Background(), repo, account, nil, fail3At)
	require.True(t, probe3.IsProbe)
	tripped, until4 := router.recordFailure(primary.ID, openAIProxyFailureKindTransport, true, fail3At)
	require.True(t, tripped)
	require.Equal(t, fail3At.Add(30*time.Minute), until4, "backoff must cap at maxFailoverTTL")

	// 6. Probe succeeds -> resets to Closed and consecutiveTrips = 0.
	probe4 := router.resolveRoute(context.Background(), repo, account, nil, until4)
	require.True(t, probe4.IsProbe)
	require.True(t, router.recordSuccess(primary.ID))

	recoveredRoute := router.resolveRoute(context.Background(), repo, account, nil, until4.Add(time.Second))
	require.False(t, recoveredRoute.IsFailover)
	require.False(t, recoveredRoute.IsProbe)
	require.Equal(t, primary.ID, recoveredRoute.EffectiveID)

	// Subsequent failure starts back at baseTTL (5m).
	reTripAt := until4.Add(2 * time.Second)
	tripped, reTripUntil := router.recordFailure(primary.ID, openAIProxyFailureKindTransport, false, reTripAt)
	require.True(t, tripped)
	require.Equal(t, reTripAt.Add(5*time.Minute), reTripUntil)
}

func TestOpenAIProxyFailoverChainResolutionAndFailClosed(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	expiredAt := now.Add(-time.Hour)

	t.Run("multi_hop_skips_inactive_expired_tripped_and_invalid", func(t *testing.T) {
		pA := makeFailoverTestProxy(1, "a.example.com", FallbackModeProxy, failoverInt64Ptr(2))
		pB := makeFailoverTestProxy(2, "b.example.com", FallbackModeProxy, failoverInt64Ptr(3))
		pB.Status = StatusDisabled
		pC := makeFailoverTestProxy(3, "c.example.com", FallbackModeProxy, failoverInt64Ptr(4))
		pC.ExpiresAt = &expiredAt
		pD := makeFailoverTestProxy(4, "d.example.com", FallbackModeNone, nil)
		repo := newFailoverStubProxyRepo(pA, pB, pC, pD)

		router := newOpenAIProxyFailoverRouter(openAIProxyFailoverSettings{})
		router.recordFailure(pA.ID, openAIProxyFailureKindTransport, false, now)

		acc := &Account{ID: 1, Platform: PlatformOpenAI, ProxyID: failoverInt64Ptr(pA.ID), Proxy: pA}
		route := router.resolveRoute(context.Background(), repo, acc, nil, now)
		require.True(t, route.IsFailover)
		require.Equal(t, pD.ID, route.EffectiveID)
		require.Equal(t, pD.URL(), route.ProxyURL)

		// accountView shallow-clones without mutating the shared *Account.
		view := route.accountView(acc)
		require.NotSame(t, acc, view)
		require.Equal(t, pD.ID, *view.ProxyID)
		require.Equal(t, pD.ID, view.Proxy.ID)
		require.Equal(t, pA.ID, *acc.ProxyID)
		require.Equal(t, pA.ID, acc.Proxy.ID)
	})

	t.Run("cycle_terminates_and_stays_fail_closed", func(t *testing.T) {
		pA := makeFailoverTestProxy(10, "a.example.com", FallbackModeProxy, failoverInt64Ptr(11))
		pB := makeFailoverTestProxy(11, "b.example.com", FallbackModeProxy, failoverInt64Ptr(10))
		pB.Status = StatusDisabled
		repo := newFailoverStubProxyRepo(pA, pB)

		router := newOpenAIProxyFailoverRouter(openAIProxyFailoverSettings{})
		router.recordFailure(pA.ID, openAIProxyFailureKindTransport, false, now)

		acc := &Account{ID: 2, Platform: PlatformOpenAI, ProxyID: failoverInt64Ptr(pA.ID), Proxy: pA}
		route := router.resolveRoute(context.Background(), repo, acc, nil, now)
		require.False(t, route.IsFailover)
		require.False(t, route.Exhausted)
		require.Equal(t, pA.URL(), route.ProxyURL)
		require.NotEmpty(t, route.ProxyURL)

		// After primary is already tried, route reports Exhausted.
		retryRoute := router.resolveRoute(context.Background(), repo, acc, map[int64]struct{}{pA.ID: {}}, now)
		require.True(t, retryRoute.Exhausted)
		require.Equal(t, pA.URL(), retryRoute.ProxyURL)
	})

	t.Run("fallback_mode_direct_is_strictly_fail_closed", func(t *testing.T) {
		pA := makeFailoverTestProxy(20, "a.example.com", FallbackModeDirect, nil)
		repo := newFailoverStubProxyRepo(pA)

		router := newOpenAIProxyFailoverRouter(openAIProxyFailoverSettings{})
		router.recordFailure(pA.ID, openAIProxyFailureKindTransport, false, now)

		acc := &Account{ID: 3, Platform: PlatformOpenAI, ProxyID: failoverInt64Ptr(pA.ID), Proxy: pA}
		route := router.resolveRoute(context.Background(), repo, acc, nil, now)
		require.False(t, route.IsFailover)
		require.Equal(t, pA.URL(), route.ProxyURL)
		require.NotEmpty(t, route.ProxyURL, "must never fall back to direct empty proxy URL")

		// Even when primary's backup points to a node with FallbackModeDirect, stop fail-closed.
		pA2 := makeFailoverTestProxy(21, "a2.example.com", FallbackModeProxy, failoverInt64Ptr(22))
		pB2 := makeFailoverTestProxy(22, "b2.example.com", FallbackModeDirect, nil)
		pB2.Status = StatusDisabled
		repo2 := newFailoverStubProxyRepo(pA2, pB2)
		router.recordFailure(pA2.ID, openAIProxyFailureKindTransport, false, now)
		acc2 := &Account{ID: 4, Platform: PlatformOpenAI, ProxyID: failoverInt64Ptr(pA2.ID), Proxy: pA2}
		route2 := router.resolveRoute(context.Background(), repo2, acc2, nil, now)
		require.False(t, route2.IsFailover)
		require.Equal(t, pA2.URL(), route2.ProxyURL)
		require.NotEmpty(t, route2.ProxyURL)
	})

	t.Run("fallback_mode_none_ignores_stale_backup_proxy_id", func(t *testing.T) {
		pA := makeFailoverTestProxy(30, "a.example.com", FallbackModeNone, failoverInt64Ptr(31))
		pB := makeFailoverTestProxy(31, "b.example.com", FallbackModeNone, nil)
		repo := newFailoverStubProxyRepo(pA, pB)

		router := newOpenAIProxyFailoverRouter(openAIProxyFailoverSettings{})
		router.recordFailure(pA.ID, openAIProxyFailureKindTransport, false, now)

		acc := &Account{ID: 5, Platform: PlatformOpenAI, ProxyID: failoverInt64Ptr(pA.ID), Proxy: pA}
		route := router.resolveRoute(context.Background(), repo, acc, nil, now)
		require.False(t, route.IsFailover)
		require.Equal(t, pA.ID, route.EffectiveID)
	})

	t.Run("lookup_cache_avoids_repeated_db_reads_and_skips_transient_errors", func(t *testing.T) {
		pA := makeFailoverTestProxy(40, "a.example.com", FallbackModeProxy, failoverInt64Ptr(41))
		pB := makeFailoverTestProxy(41, "b.example.com", FallbackModeNone, nil)
		repo := newFailoverStubProxyRepo(pA, pB)
		repo.err = errors.New("temporary db hiccup")

		router := newOpenAIProxyFailoverRouter(openAIProxyFailoverSettings{lookupTTL: 30 * time.Second})
		router.recordFailure(pA.ID, openAIProxyFailureKindTransport, false, now)
		acc := &Account{ID: 6, Platform: PlatformOpenAI, ProxyID: failoverInt64Ptr(pA.ID), Proxy: pA}

		// Transient DB error fails lookup without negative-caching.
		r1 := router.resolveRoute(context.Background(), repo, acc, nil, now)
		require.False(t, r1.IsFailover)

		// Once DB recovers, immediate next call succeeds and populates 30s cache.
		repo.err = nil
		r2 := router.resolveRoute(context.Background(), repo, acc, nil, now.Add(time.Second))
		require.True(t, r2.IsFailover)
		require.Equal(t, pB.ID, r2.EffectiveID)
		getsAfterPopulate := repo.getCount(pB.ID)

		// Within TTL, backup resolution uses cache with zero extra DB calls.
		r3 := router.resolveRoute(context.Background(), repo, acc, nil, now.Add(10*time.Second))
		require.True(t, r3.IsFailover)
		require.Equal(t, pB.ID, r3.EffectiveID)
		require.Equal(t, getsAfterPopulate, repo.getCount(pB.ID))
	})

	t.Run("non_nil_zero_proxy_id_stays_fail_closed", func(t *testing.T) {
		router := newOpenAIProxyFailoverRouter(openAIProxyFailoverSettings{})
		accNoProxy := &Account{ID: 8, Platform: PlatformOpenAI, ProxyID: failoverInt64Ptr(0)}
		route := router.resolveRoute(context.Background(), nil, accNoProxy, nil, now)
		require.Equal(t, FailClosedProxyURL, route.ProxyURL, "non-nil *ProxyID <= 0 without loaded proxy must remain fail-closed")

		handBuilt := &Proxy{ID: 0, Protocol: "socks5", Host: "handbuilt.example.com", Port: 1080, Status: StatusActive}
		accHandBuilt := &Account{ID: 9, Platform: PlatformOpenAI, ProxyID: failoverInt64Ptr(0), Proxy: handBuilt}
		routeHandBuilt := router.resolveRoute(context.Background(), nil, accHandBuilt, nil, now)
		require.Equal(t, handBuilt.URL(), routeHandBuilt.ProxyURL)
		require.NotEmpty(t, routeHandBuilt.ProxyURL)
	})

	t.Run("disabled_router_never_fails_over", func(t *testing.T) {
		pA := makeFailoverTestProxy(50, "a.example.com", FallbackModeProxy, failoverInt64Ptr(51))
		pB := makeFailoverTestProxy(51, "b.example.com", FallbackModeNone, nil)
		repo := newFailoverStubProxyRepo(pA, pB)
		router := newOpenAIProxyFailoverRouter(openAIProxyFailoverSettings{disabled: true})
		tripped, _ := router.recordFailure(pA.ID, openAIProxyFailureKindTransport, false, now)
		require.False(t, tripped)

		acc := &Account{ID: 7, Platform: PlatformOpenAI, ProxyID: failoverInt64Ptr(pA.ID), Proxy: pA}
		route := router.resolveRoute(context.Background(), repo, acc, nil, now)
		require.False(t, route.IsFailover)
		require.Equal(t, pA.ID, route.EffectiveID)
	})
}

func TestOpenAIProxyFailoverErrorClassifiers(t *testing.T) {
	bgCtx := context.Background()
	canceledCtx, cancelFn := context.WithCancel(bgCtx)
	cancelFn()
	expiredCtx, expireCancel := context.WithDeadline(bgCtx, time.Now().Add(-time.Second))
	defer expireCancel()

	tlsTimeoutErr := fmt.Errorf("TLS handshake failed: %w", context.DeadlineExceeded)
	require.True(t, shouldTriggerOpenAIProxyTransportFailover(bgCtx, tlsTimeoutErr),
		"TLS handshake timeout with active caller ctx must trigger proxy failover")
	require.False(t, shouldTriggerOpenAIProxyTransportFailover(expiredCtx, tlsTimeoutErr),
		"caller deadline exceeded must NOT trigger proxy failover")
	require.False(t, shouldTriggerOpenAIProxyTransportFailover(canceledCtx, context.Canceled))
	require.False(t, shouldTriggerOpenAIProxyTransportFailover(bgCtx, context.Canceled))
	require.False(t, shouldTriggerOpenAIProxyTransportFailover(bgCtx, &PluginTransportError{Code: "upstream", Message: "sent", RequestSent: true}))
	require.False(t, shouldTriggerOpenAIProxyTransportFailover(bgCtx, ErrUpstreamResponseBodyTooLarge))
	require.False(t, shouldTriggerOpenAIProxyTransportFailover(bgCtx, errors.New("resolved ip 127.0.0.1 is not allowed")))
	require.False(t, shouldTriggerOpenAIProxyTransportFailover(bgCtx, errors.New("host is not allowed: localhost")))
	require.False(t, shouldTriggerOpenAIProxyTransportFailover(expiredCtx, &net.OpError{
		Op:  "read",
		Net: "tcp",
		Err: os.ErrDeadlineExceeded,
	}), "caller deadline exceeded arriving as *net.OpError must NOT trigger proxy failover")

	require.True(t, shouldTriggerOpenAIProxyTransportFailover(bgCtx, &net.OpError{
		Op:  "dial",
		Net: "tcp",
		Err: &os.SyscallError{Syscall: "connect", Err: syscall.ECONNREFUSED},
	}))
	require.True(t, shouldTriggerOpenAIProxyTransportFailover(bgCtx, errors.New("proxyconnect tcp: i/o timeout")))
	require.True(t, shouldTriggerOpenAIProxyTransportFailover(bgCtx, errors.New("socks connect: username/password authentication failed")))
	require.True(t, shouldTriggerOpenAIProxyTransportFailover(bgCtx, io.ErrUnexpectedEOF))
	require.True(t, shouldTriggerOpenAIProxyTransportFailover(bgCtx, syscall.ECONNRESET))

	// Stream failure classifier.
	require.True(t, shouldTriggerOpenAIProxyStreamFailover(bgCtx, io.ErrUnexpectedEOF))
	require.True(t, shouldTriggerOpenAIProxyStreamFailover(bgCtx, ErrOpenAIUpstreamStreamTruncated))
	require.True(t, shouldTriggerOpenAIProxyStreamFailover(bgCtx, errors.New("stream error: stream ID 7; INTERNAL_ERROR")))
	require.True(t, shouldTriggerOpenAIProxyStreamFailover(bgCtx, syscall.ECONNRESET))
	require.False(t, shouldTriggerOpenAIProxyStreamFailover(canceledCtx, io.ErrUnexpectedEOF))
	require.False(t, shouldTriggerOpenAIProxyStreamFailover(expiredCtx, io.ErrUnexpectedEOF))
	require.False(t, shouldTriggerOpenAIProxyStreamFailover(bgCtx, context.Canceled))
	require.False(t, shouldTriggerOpenAIProxyStreamFailover(bgCtx, bufio.ErrTooLong))
	require.False(t, shouldTriggerOpenAIProxyStreamFailover(bgCtx, ErrUpstreamResponseBodyTooLarge))
	require.False(t, shouldTriggerOpenAIProxyStreamFailover(bgCtx, errOpenAISSEPanic))
	require.False(t, shouldTriggerOpenAIProxyStreamFailover(bgCtx, errOpenAIFirstOutputScannerLimit))
	require.False(t, shouldTriggerOpenAIProxyStreamFailover(bgCtx, errSSETransportLimit))
	require.False(t, shouldTriggerOpenAIProxyStreamFailover(bgCtx, errors.New("upstream response failed: internal_error")),
		"bare OpenAI application internal_error must NOT trip healthy proxy")
	require.False(t, shouldTriggerOpenAIProxyStreamFailover(bgCtx, &UpstreamFailoverError{StatusCode: http.StatusBadGateway}),
		"UpstreamFailoverError must NOT trip healthy proxy as stream error")
	require.False(t, shouldTriggerOpenAIProxyStreamFailover(bgCtx, &openAICompactFallbackSignal{message: "unsupported model"}),
		"compact fallback signal must NOT trip healthy proxy")
}

func TestOpenAIProxyFailoverSkipsStreamCircuitWhenHealthyBackupExists(t *testing.T) {
	primary := makeFailoverTestProxy(101, "p1.example.com", FallbackModeProxy, failoverInt64Ptr(102))
	backup := makeFailoverTestProxy(102, "p2.example.com", FallbackModeNone, nil)
	repo := newFailoverStubProxyRepo(primary, backup)

	svc := &OpenAIGatewayService{
		cfg: &config.Config{},
		openaiProxyStreamCircuit: newOpenAIProxyStreamCircuit(openAIProxyStreamCircuitSettings{
			failureThreshold: 1,
			failureWindow:    time.Minute,
			quarantineTTL:    10 * time.Minute,
			maxEntries:       16,
		}),
	}
	svc.SetProxyRepository(repo)

	account := &Account{
		ID:       701,
		Platform: PlatformOpenAI,
		Type:     AccountTypeOAuth,
		ProxyID:  failoverInt64Ptr(primary.ID),
		Proxy:    primary,
	}
	route := svc.resolveOpenAIProxyRoute(context.Background(), account, nil)
	svc.recordOpenAIProxyStreamFailure(context.Background(), account, route, io.ErrUnexpectedEOF, "req_1")

	// Primary is tripped in failover router, so next request immediately uses backup.
	nextRoute := svc.resolveOpenAIProxyRoute(context.Background(), account, nil)
	require.True(t, nextRoute.IsFailover)
	require.Equal(t, backup.ID, nextRoute.EffectiveID)
	// Account MUST NOT be quarantined in openAIProxyStreamCircuit while healthy backup exists.
	require.False(t, svc.isOpenAIProxyStreamQuarantined(context.Background(), account))

	// When backup itself also fails and no further healthy backup exists, stream circuit quarantines.
	svc.recordOpenAIProxyStreamFailure(context.Background(), account, nextRoute, io.ErrUnexpectedEOF, "req_2")
	require.True(t, svc.isOpenAIProxyStreamQuarantined(context.Background(), account))
}

func TestOpenAIProxyFailover_ResponsesForwardSameRequestTransportAndPreOutputStream(t *testing.T) {
	gin.SetMode(gin.TestMode)

	primary := makeFailoverTestProxy(201, "primary.example.com", FallbackModeProxy, failoverInt64Ptr(202))
	backup := makeFailoverTestProxy(202, "backup.example.com", FallbackModeNone, nil)
	repo := newFailoverStubProxyRepo(primary, backup)

	okSSE := "event: response.completed\n" +
		`data: {"type":"response.completed","response":{"id":"resp_ok","model":"gpt-5.4","status":"completed","usage":{"input_tokens":5,"output_tokens":3}}}` + "\n\n"

	upstream := &failoverStubHTTPUpstream{
		handler: func(attempt int, _ *http.Request, proxyURL string) (*http.Response, error) {
			if attempt == 0 {
				require.Equal(t, primary.URL(), proxyURL)
				return nil, fmt.Errorf("TLS handshake failed: %w", context.DeadlineExceeded)
			}
			require.Equal(t, backup.URL(), proxyURL)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "x-request-id": []string{"req_backup"}},
				Body:       io.NopCloser(strings.NewReader(okSSE)),
			}, nil
		},
	}

	svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
	svc.SetProxyRepository(repo)

	account := &Account{
		ID:          801,
		Name:        "oauth-acc",
		Platform:    PlatformOpenAI,
		Type:        AccountTypeOAuth,
		Concurrency: 1,
		Status:      StatusActive,
		Schedulable: true,
		ProxyID:     failoverInt64Ptr(primary.ID),
		Proxy:       primary,
		Credentials: map[string]any{"access_token": "tok", "chatgpt_account_id": "cg_1"},
	}

	reqBody := []byte(`{"model":"gpt-5.4","stream":true,"instructions":"test","input":[{"role":"user","content":"hi"}]}`)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(reqBody))
	c.Request.Header.Set("Content-Type", "application/json")

	res, err := svc.Forward(context.Background(), c, account, reqBody)
	require.NoError(t, err)
	require.NotNil(t, res)
	require.Equal(t, "resp_ok", res.ResponseID)
	require.Equal(t, []string{primary.URL(), backup.URL()}, upstream.proxyURLs)

	// Next request immediately routes to backup without hitting tripped primary.
	rec2 := httptest.NewRecorder()
	c2, _ := gin.CreateTestContext(rec2)
	c2.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(reqBody))
	c2.Request.Header.Set("Content-Type", "application/json")
	res2, err := svc.Forward(context.Background(), c2, account, reqBody)
	require.NoError(t, err)
	require.NotNil(t, res2)
	require.Equal(t, []string{primary.URL(), backup.URL(), backup.URL()}, upstream.proxyURLs)

	// Pre-output stream disconnect on fresh router also transparently fails over in the same request.
	upstream2 := &failoverStubHTTPUpstream{
		handler: func(attempt int, _ *http.Request, proxyURL string) (*http.Response, error) {
			if attempt == 0 {
				require.Equal(t, primary.URL(), proxyURL)
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "x-request-id": []string{"req_eof"}},
					Body:       &failoverErrThenDataBody{err: io.ErrUnexpectedEOF},
				}, nil
			}
			require.Equal(t, backup.URL(), proxyURL)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "x-request-id": []string{"req_ok2"}},
				Body:       io.NopCloser(strings.NewReader(okSSE)),
			}, nil
		},
	}
	svc2 := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream2}
	svc2.SetProxyRepository(repo)

	rec3 := httptest.NewRecorder()
	c3, _ := gin.CreateTestContext(rec3)
	c3.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(reqBody))
	c3.Request.Header.Set("Content-Type", "application/json")
	res3, err := svc2.Forward(context.Background(), c3, account, reqBody)
	require.NoError(t, err)
	require.NotNil(t, res3)
	require.Equal(t, []string{primary.URL(), backup.URL()}, upstream2.proxyURLs)
}

func TestOpenAIProxyFailover_ResponsesPassthroughSameRequestAndMidStreamTrip(t *testing.T) {
	gin.SetMode(gin.TestMode)

	primary := makeFailoverTestProxy(211, "pt-primary.example.com", FallbackModeProxy, failoverInt64Ptr(212))
	backup := makeFailoverTestProxy(212, "pt-backup.example.com", FallbackModeNone, nil)
	repo := newFailoverStubProxyRepo(primary, backup)

	okSSE := "event: response.output_text.delta\n" +
		`data: {"type":"response.output_text.delta","delta":"hello"}` + "\n\n" +
		"event: response.completed\n" +
		`data: {"type":"response.completed","response":{"id":"resp_pt","model":"gpt-5.4","status":"completed","usage":{"input_tokens":4,"output_tokens":2}}}` + "\n\n"

	// 1. Same-request transport failover in passthrough mode.
	upstream := &failoverStubHTTPUpstream{
		handler: func(attempt int, _ *http.Request, proxyURL string) (*http.Response, error) {
			if attempt == 0 {
				require.Equal(t, primary.URL(), proxyURL)
				return nil, fmt.Errorf("TLS handshake failed: %w", context.DeadlineExceeded)
			}
			require.Equal(t, backup.URL(), proxyURL)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "x-request-id": []string{"req_pt_ok"}},
				Body:       io.NopCloser(strings.NewReader(okSSE)),
			}, nil
		},
	}
	svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
	svc.SetProxyRepository(repo)

	account := &Account{
		ID:          802,
		Name:        "oauth-pt",
		Platform:    PlatformOpenAI,
		Type:        AccountTypeOAuth,
		Concurrency: 1,
		Status:      StatusActive,
		Schedulable: true,
		ProxyID:     failoverInt64Ptr(primary.ID),
		Proxy:       primary,
		Credentials: map[string]any{"access_token": "tok", "chatgpt_account_id": "cg_2"},
		Extra:       map[string]any{"openai_passthrough": true},
	}

	reqBody := []byte(`{"model":"gpt-5.4","stream":true,"instructions":"test","input":[{"role":"user","content":"hi"}]}`)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(reqBody))
	c.Request.Header.Set("Content-Type", "application/json")
	res, err := svc.Forward(context.Background(), c, account, reqBody)
	require.NoError(t, err)
	require.NotNil(t, res)
	require.Equal(t, []string{primary.URL(), backup.URL()}, upstream.proxyURLs)

	// 2. Mid-stream EOF in passthrough trips primary so the next request immediately hits backup.
	midStreamUpstream := &failoverStubHTTPUpstream{
		handler: func(attempt int, _ *http.Request, proxyURL string) (*http.Response, error) {
			if attempt == 0 {
				require.Equal(t, primary.URL(), proxyURL)
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "x-request-id": []string{"req_pt_mid"}},
					Body: &failoverErrThenDataBody{
						chunks: [][]byte{
							[]byte("event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"part\"}\n\n"),
						},
						err: io.ErrUnexpectedEOF,
					},
				}, nil
			}
			require.Equal(t, backup.URL(), proxyURL)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "x-request-id": []string{"req_pt_next"}},
				Body:       io.NopCloser(strings.NewReader(okSSE)),
			}, nil
		},
	}
	svcMid := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: midStreamUpstream}
	svcMid.SetProxyRepository(repo)

	recMid := httptest.NewRecorder()
	cMid, _ := gin.CreateTestContext(recMid)
	cMid.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(reqBody))
	cMid.Request.Header.Set("Content-Type", "application/json")
	_, err = svcMid.Forward(context.Background(), cMid, account, reqBody)
	require.Error(t, err)
	require.Equal(t, []string{primary.URL()}, midStreamUpstream.proxyURLs)

	// Next request immediately goes to backup proxy without touching primary.
	recNext := httptest.NewRecorder()
	cNext, _ := gin.CreateTestContext(recNext)
	cNext.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(reqBody))
	cNext.Request.Header.Set("Content-Type", "application/json")
	resNext, err := svcMid.Forward(context.Background(), cNext, account, reqBody)
	require.NoError(t, err)
	require.NotNil(t, resNext)
	require.Equal(t, []string{primary.URL(), backup.URL()}, midStreamUpstream.proxyURLs)
}

func TestOpenAIProxyFailover_ChatCompletionsSameRequestFailover(t *testing.T) {
	gin.SetMode(gin.TestMode)

	primary := makeFailoverTestProxy(221, "cc-primary.example.com", FallbackModeProxy, failoverInt64Ptr(222))
	backup := makeFailoverTestProxy(222, "cc-backup.example.com", FallbackModeNone, nil)
	repo := newFailoverStubProxyRepo(primary, backup)

	okSSE := "event: response.completed\n" +
		`data: {"type":"response.completed","response":{"id":"resp_cc","model":"gpt-5.4","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"hello"}]}],"usage":{"input_tokens":5,"output_tokens":2}}}` + "\n\n"

	upstream := &failoverStubHTTPUpstream{
		handler: func(attempt int, _ *http.Request, proxyURL string) (*http.Response, error) {
			if attempt == 0 {
				require.Equal(t, primary.URL(), proxyURL)
				return nil, fmt.Errorf("TLS handshake failed: %w", context.DeadlineExceeded)
			}
			require.Equal(t, backup.URL(), proxyURL)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "x-request-id": []string{"req_cc_ok"}},
				Body:       io.NopCloser(strings.NewReader(okSSE)),
			}, nil
		},
	}

	svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
	svc.SetProxyRepository(repo)

	account := &Account{
		ID:          803,
		Name:        "oauth-cc",
		Platform:    PlatformOpenAI,
		Type:        AccountTypeOAuth,
		Concurrency: 1,
		Status:      StatusActive,
		Schedulable: true,
		ProxyID:     failoverInt64Ptr(primary.ID),
		Proxy:       primary,
		Credentials: map[string]any{"access_token": "tok", "chatgpt_account_id": "cg_3"},
	}

	chatBody := []byte(`{"model":"gpt-5.4","stream":false,"messages":[{"role":"user","content":"hi"}]}`)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(chatBody))
	c.Request.Header.Set("Content-Type", "application/json")

	res, err := svc.ForwardAsChatCompletions(context.Background(), c, account, chatBody, "", "")
	require.NoError(t, err)
	require.NotNil(t, res)
	require.Equal(t, []string{primary.URL(), backup.URL()}, upstream.proxyURLs)
	require.Equal(t, http.StatusOK, rec.Code)
}

func TestOpenAIProxyFailover_DoOpenAIUpstreamTransparentRetry(t *testing.T) {
	primary := makeFailoverTestProxy(231, "raw-primary.example.com", FallbackModeProxy, failoverInt64Ptr(232))
	backup := makeFailoverTestProxy(232, "raw-backup.example.com", FallbackModeNone, nil)
	repo := newFailoverStubProxyRepo(primary, backup)

	upstream := &failoverStubHTTPUpstream{
		handler: func(attempt int, _ *http.Request, proxyURL string) (*http.Response, error) {
			if attempt == 0 {
				require.Equal(t, primary.URL(), proxyURL)
				return nil, errors.New("proxyconnect tcp: i/o timeout")
			}
			require.Equal(t, backup.URL(), proxyURL)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"ok":true}`)),
			}, nil
		},
	}

	svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
	svc.SetProxyRepository(repo)

	account := &Account{
		ID:          804,
		Platform:    PlatformOpenAI,
		Type:        AccountTypeAPIKey,
		Concurrency: 1,
		ProxyID:     failoverInt64Ptr(primary.ID),
		Proxy:       primary,
	}

	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "https://api.openai.com/v1/embeddings", bytes.NewReader([]byte(`{"input":"hi"}`)))
	require.NoError(t, err)

	resp, err := svc.doOpenAIUpstream(req, AccountProxyURLFailClosed(account), account)
	require.NoError(t, err)
	require.NotNil(t, resp)
	_ = resp.Body.Close()
	require.Equal(t, []string{primary.URL(), backup.URL()}, upstream.proxyURLs)
	require.Equal(t, `{"input":"hi"}`, string(upstream.bodies[1]))
}

func TestOpenAIProxyFailover_WSPassthroughDialFailover(t *testing.T) {
	gin.SetMode(gin.TestMode)

	primary := makeFailoverTestProxy(241, "ws-primary.example.com", FallbackModeProxy, failoverInt64Ptr(242))
	backup := makeFailoverTestProxy(242, "ws-backup.example.com", FallbackModeNone, nil)
	repo := newFailoverStubProxyRepo(primary, backup)

	upstream := newStagedPassthroughConn()
	var dialCalls atomic.Int32
	dialer := &failoverStubWSDialer{
		handler: func(attempt int, proxyURL string) (openAIWSClientConn, int, http.Header, error) {
			dialCalls.Add(1)
			if attempt == 0 {
				require.Equal(t, primary.URL(), proxyURL)
				return nil, 0, nil, fmt.Errorf("TLS handshake failed: %w", context.DeadlineExceeded)
			}
			require.Equal(t, backup.URL(), proxyURL)
			return upstream, http.StatusSwitchingProtocols, http.Header{"x-request-id": []string{"ws_backup_req"}}, nil
		},
	}

	controlCtx, cancelControl := context.WithCancelCause(context.Background())
	defer cancelControl(context.Canceled)

	account := passthroughLifecycleAccount()
	account.ProxyID = failoverInt64Ptr(primary.ID)
	account.Proxy = primary

	svc := newPassthroughLifecycleService(passthroughLifecycleConfig(), upstream)
	svc.openaiWSPassthroughDialer = dialer
	svc.SetProxyRepository(repo)

	server, serverErr := startPassthroughLifecycleServer(t, controlCtx, svc, account)
	defer server.Close()

	clientConn := dialPassthroughLifecycleClient(t, server)
	defer func() { _ = clientConn.CloseNow() }()

	firstRequest := requirePassthroughUpstreamWrite(t, upstream, 2*time.Second)
	require.Equal(t, "response.create", gjson.GetBytes(firstRequest, "type").String())
	require.Equal(t, int32(2), dialCalls.Load())
	require.Equal(t, []string{primary.URL(), backup.URL()}, dialer.recordedProxyURLs())

	upstream.Send(`{"type":"response.completed","response":{"id":"resp_ws_backup","model":"gpt-5.1","usage":{"input_tokens":1,"output_tokens":1}}}`)
	completed, err := readPassthroughLifecycleFrame(t, clientConn, 2*time.Second)
	require.NoError(t, err)
	require.Equal(t, "response.completed", gjson.GetBytes(completed, "type").String())

	_ = clientConn.CloseNow()
	cancelControl(context.Canceled)
	select {
	case <-serverErr:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for websocket passthrough server to exit")
	}
}

func TestOpenAIProxyFailover_CodexWireGeoAlignment(t *testing.T) {
	primary := makeFailoverTestProxy(251, "geo-primary.example.com", FallbackModeProxy, failoverInt64Ptr(252))
	backup := makeFailoverTestProxy(252, "geo-backup.example.com", FallbackModeNone, nil)
	primaryTag := codexWireTimezoneProxyTagFor(&primary.ID, primary.URL())
	backupTag := codexWireTimezoneProxyTagFor(&backup.ID, backup.URL())

	codexWireProxyGeoCache.Delete(backupTag)
	t.Cleanup(func() {
		codexWireProxyGeoCache.Delete(backupTag)
	})

	account := &Account{
		ID:       805,
		Platform: PlatformOpenAI,
		Type:     AccountTypeOAuth,
		ProxyID:  failoverInt64Ptr(primary.ID),
		Proxy:    primary,
		Extra: map[string]any{
			codexWireTimezoneResolvedExtraKey:      "America/Los_Angeles",
			codexWireTimezoneResolvedProxyExtraKey: primaryTag,
			codexWireTimezoneResolvedAtExtraKey:    time.Now().UTC().Format(time.RFC3339),
			codexWireLocationCityExtraKey:          "Los Angeles",
			codexWireLocationRegionExtraKey:        "California",
			codexWireLocationCountryExtraKey:       "US",
		},
	}

	primaryRoute := openAIProxyRoute{
		PrimaryProxyID: primary.ID,
		EffectiveProxy: primary,
		EffectiveID:    primary.ID,
		ProxyURL:       primary.URL(),
		IsFailover:     false,
	}
	backupRoute := openAIProxyRoute{
		PrimaryProxyID: primary.ID,
		EffectiveProxy: backup,
		EffectiveID:    backup.ID,
		ProxyURL:       backup.URL(),
		IsFailover:     true,
	}

	// Primary route uses persisted account.Extra geo.
	require.Equal(t, "America/Los_Angeles", codexWireTimezoneNameForRoute(account, primaryRoute))
	city, region, country, ok := codexWireLocationForRoute(account, primaryRoute)
	require.True(t, ok)
	require.Equal(t, "Los Angeles", city)
	require.Equal(t, "California", region)
	require.Equal(t, "US", country)

	// Backup failover cache miss MUST NOT leak stale primary timezone or city.
	require.Empty(t, codexWireTimezoneNameForRoute(account, backupRoute))
	_, _, _, ok = codexWireLocationForRoute(account, backupRoute)
	require.False(t, ok)

	// Populating per-proxy in-memory cache aligns backup payloads without touching account.Extra.
	setCodexWireProxyGeoCache(backupTag, codexWireExit{
		ip:       "203.0.113.55",
		timezone: "Asia/Tokyo",
		city:     "Tokyo",
		region:   "Tokyo",
		country:  "JP",
	})
	require.Equal(t, "Asia/Tokyo", codexWireTimezoneNameForRoute(account, backupRoute))
	city, region, country, ok = codexWireLocationForRoute(account, backupRoute)
	require.True(t, ok)
	require.Equal(t, "Tokyo", city)
	require.Equal(t, "Tokyo", region)
	require.Equal(t, "JP", country)

	payload := []byte(`{
		"input": [{
			"type": "message",
			"role": "user",
			"internal_chat_message_metadata_passthrough": {
				"create_time": 1735689600,
				"content_item_kinds": ["environments.environment_context"]
			},
			"content": [{
				"type": "input_text",
				"text": "<environment_context>\n  <timezone>UTC</timezone>\n  <current_date>2025-01-01</current_date>\n</environment_context>"
			}]
		}],
		"tools": [{
			"type": "web_search",
			"user_location": {"type": "approximate", "city": "Shanghai", "region": "Shanghai", "country": "CN"}
		}]
	}`)
	rewritten := rewriteCodexEnvironmentTimezoneForRoute(account, backupRoute, payload)
	rewritten = rewriteCodexWebSearchUserLocationForRoute(account, backupRoute, rewritten)
	require.Contains(t, string(rewritten), "<timezone>Asia/Tokyo</timezone>")
	require.Equal(t, "Tokyo", gjson.GetBytes(rewritten, "tools.0.user_location.city").String())
	require.Equal(t, "JP", gjson.GetBytes(rewritten, "tools.0.user_location.country").String())
	require.Equal(t, "Asia/Tokyo", gjson.GetBytes(rewritten, "tools.0.user_location.timezone").String())

	// Primary account.Extra must remain untouched.
	require.Equal(t, "America/Los_Angeles", account.GetExtraString(codexWireTimezoneResolvedExtraKey))
	require.Equal(t, "Los Angeles", account.GetExtraString(codexWireLocationCityExtraKey))

	// Valid manual override on account.Extra still wins on failover.
	account.Extra[codexWireTimezoneExtraKey] = "Europe/London"
	require.Equal(t, "Europe/London", codexWireTimezoneNameForRoute(account, backupRoute))
	_, _, _, ok = codexWireLocationForRoute(account, backupRoute)
	require.False(t, ok)
}

func TestOpenAIProxyFailover_QuotaServiceUsesActiveFailoverRoute(t *testing.T) {
	primary := makeFailoverTestProxy(261, "quota-primary.example.com", FallbackModeProxy, failoverInt64Ptr(262))
	backup := makeFailoverTestProxy(262, "quota-backup.example.com", FallbackModeNone, nil)
	proxyRepo := newFailoverStubProxyRepo(primary, backup)

	gw := &OpenAIGatewayService{cfg: &config.Config{}}
	gw.SetProxyRepository(proxyRepo)

	account := &Account{
		ID:       806,
		Platform: PlatformOpenAI,
		Type:     AccountTypeOAuth,
		ProxyID:  failoverInt64Ptr(primary.ID),
		Proxy:    primary,
		Credentials: map[string]any{
			"chatgpt_account_id":        "cg_quota",
			openAIAuthModeCredentialKey: OpenAIAuthModeAgentIdentity,
		},
	}

	// Trip primary in gateway failover router.
	gw.recordOpenAIProxyTransportFailure(account, gw.resolveOpenAIProxyRoute(context.Background(), account, nil), syscall.ECONNREFUSED)

	view, routedURL := gw.ResolveOpenAIProxyAccountView(context.Background(), account)
	require.Equal(t, backup.ID, *view.ProxyID)
	require.Equal(t, backup.URL(), routedURL)

	accountRepo := &stubWireTimezoneAccountRepo{
		accounts: map[int64]*Account{account.ID: account},
	}
	quotaSvc := NewOpenAIQuotaService(accountRepo, proxyRepo, nil, func(string) (*req.Client, error) {
		return req.C(), nil
	}, nil)
	quotaSvc.proxyRouteResolver = gw
	_, chatGPTAccountID, resolvedProxyURL, _, err := quotaSvc.prepareUpstreamCall(context.Background(), account.ID)
	require.NoError(t, err)
	require.Equal(t, "cg_quota", chatGPTAccountID)
	require.Equal(t, "socks5h://quota-backup.example.com:1080", resolvedProxyURL)

	// At Half-Open, ResolveOpenAIProxyAccountView MUST stay read-only (route to backup
	// without claiming probing), leaving the single-flight probe intact for real gateway traffic.
	router := gw.getOpenAIProxyFailoverRouter()
	router.mu.Lock()
	entry := router.entries[primary.ID]
	entry.failoverUntil = time.Now().Add(-time.Second)
	entry.probing = false
	router.entries[primary.ID] = entry
	router.mu.Unlock()

	halfOpenView, halfOpenURL := gw.ResolveOpenAIProxyAccountView(context.Background(), account)
	require.Equal(t, backup.ID, *halfOpenView.ProxyID)
	require.Equal(t, backup.URL(), halfOpenURL)

	gatewayProbe := gw.resolveOpenAIProxyRoute(context.Background(), account, nil)
	require.True(t, gatewayProbe.IsProbe, "read-only quota resolution must not steal Half-Open probe lease")
	require.Equal(t, primary.ID, gatewayProbe.ProbeProxyID)
	gw.releaseOpenAIProxyProbe(gatewayProbe)
}

func TestOpenAIProxyFailover_WSLocalPoolQueueFullReleasesProbeWithoutRecovery(t *testing.T) {
	gin.SetMode(gin.TestMode)

	primary := makeFailoverTestProxy(271, "ws-pool-primary.example.com", FallbackModeProxy, failoverInt64Ptr(272))
	backup := makeFailoverTestProxy(272, "ws-pool-backup.example.com", FallbackModeNone, nil)
	repo := newFailoverStubProxyRepo(primary, backup)

	cfg := passthroughLifecycleConfig()
	svc := &OpenAIGatewayService{
		cfg:              cfg,
		openaiWSResolver: NewOpenAIWSProtocolResolver(cfg),
		toolCorrector:    NewCodexToolCorrector(),
	}
	svc.SetProxyRepository(repo)
	defer svc.getOpenAIWSConnPool().Close()

	account := passthroughLifecycleAccount()
	account.Concurrency = 0 // forces effectiveMaxConnsByAccount == 0 -> immediate errOpenAIWSConnQueueFull
	account.ProxyID = failoverInt64Ptr(primary.ID)
	account.Proxy = primary

	// Put primary into Half-Open state.
	router := svc.getOpenAIProxyFailoverRouter()
	router.recordFailure(primary.ID, openAIProxyFailureKindTransport, false, time.Now().Add(-10*time.Minute))

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	decision := OpenAIWSProtocolDecision{Transport: OpenAIUpstreamTransportResponsesWebsocketV2}

	_, err := svc.forwardOpenAIWSV2(
		context.Background(),
		c,
		account,
		map[string]any{"model": "gpt-5.1", "input": "hi"},
		"",
		"",
		"sk-test",
		decision,
		false,
		false,
		"gpt-5.1",
		"gpt-5.1",
		time.Now(),
		1,
		"",
		nil,
	)
	require.Error(t, err)
	require.ErrorIs(t, err, errOpenAIWSConnQueueFull)

	// Dead primary must NOT be marked recovered, and probing must be released.
	router.mu.Lock()
	afterEntry, exists := router.entries[primary.ID]
	router.mu.Unlock()
	require.True(t, exists, "local pool queue-full must NOT mark dead primary recovered")
	require.False(t, afterEntry.probing, "local pool queue-full must release probe lease")

	nextProbe := svc.resolveOpenAIProxyRoute(context.Background(), account, nil)
	require.True(t, nextProbe.IsProbe)
	svc.releaseOpenAIProxyProbe(nextProbe)
}

func TestOpenAIProxyFailover_WSPassthroughDialFailoverPreservesFastPolicy(t *testing.T) {
	gin.SetMode(gin.TestMode)

	primary := makeFailoverTestProxy(281, "ws-fast-primary.example.com", FallbackModeProxy, failoverInt64Ptr(282))
	backup := makeFailoverTestProxy(282, "ws-fast-backup.example.com", FallbackModeNone, nil)
	repo := newFailoverStubProxyRepo(primary, backup)

	upstream := newStagedPassthroughConn()
	dialer := &failoverStubWSDialer{
		handler: func(attempt int, proxyURL string) (openAIWSClientConn, int, http.Header, error) {
			if attempt == 0 {
				require.Equal(t, primary.URL(), proxyURL)
				return nil, 0, nil, fmt.Errorf("TLS handshake failed: %w", context.DeadlineExceeded)
			}
			require.Equal(t, backup.URL(), proxyURL)
			return upstream, http.StatusSwitchingProtocols, http.Header{"x-request-id": []string{"ws_fast_backup"}}, nil
		},
	}

	controlCtx, cancelControl := context.WithCancelCause(context.Background())
	defer cancelControl(context.Canceled)

	account := passthroughLifecycleAccount()
	account.ProxyID = failoverInt64Ptr(primary.ID)
	account.Proxy = primary

	svc := newPassthroughLifecycleService(passthroughLifecycleConfig(), upstream)
	svc.openaiWSPassthroughDialer = dialer
	svc.settingService = newOpenAIGatewayServiceWithSettings(t, openAIFastFilterPriorityPolicy()).settingService
	svc.SetProxyRepository(repo)

	server, serverErr := startPassthroughLifecycleServer(t, controlCtx, svc, account)
	defer server.Close()

	clientConn := dialPassthroughLifecycleClientWithPayload(
		t,
		server,
		`{"type":"response.create","model":"gpt-5.1","service_tier":"priority","stream":false}`,
	)
	defer func() { _ = clientConn.CloseNow() }()

	firstRequest := requirePassthroughUpstreamWrite(t, upstream, 2*time.Second)
	require.Equal(t, []string{primary.URL(), backup.URL()}, dialer.recordedProxyURLs())
	require.False(t, gjson.GetBytes(firstRequest, "service_tier").Exists(),
		"WS dial proxy failover must preserve fast policy filtering of service_tier")

	upstream.Send(`{"type":"response.completed","response":{"id":"resp_ws_fast","model":"gpt-5.1","usage":{"input_tokens":1,"output_tokens":1}}}`)
	completed, err := readPassthroughLifecycleFrame(t, clientConn, 2*time.Second)
	require.NoError(t, err)
	require.Equal(t, "response.completed", gjson.GetBytes(completed, "type").String())

	_ = clientConn.CloseNow()
	cancelControl(context.Canceled)
	select {
	case <-serverErr:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for websocket passthrough server to exit")
	}
}

func TestAccountGetProxyFailoverChain(t *testing.T) {
	var nilAcc *Account
	require.Nil(t, nilAcc.GetProxyFailoverChain())

	require.Nil(t, (&Account{
		Platform: PlatformOpenAI,
		Extra:    map[string]any{AccountExtraProxyFailoverChain: []int64{20, 30}},
	}).GetProxyFailoverChain(), "direct account without primary proxy must ignore failover chain")

	require.Nil(t, (&Account{
		Platform: PlatformOpenAI,
		ProxyID:  failoverInt64Ptr(0),
		Extra:    map[string]any{AccountExtraProxyFailoverChain: []int64{20, 30}},
	}).GetProxyFailoverChain())

	require.Nil(t, (&Account{
		Platform: PlatformOpenAI,
		ProxyID:  failoverInt64Ptr(10),
	}).GetProxyFailoverChain())

	accInt64 := &Account{
		Platform: PlatformOpenAI,
		ProxyID:  failoverInt64Ptr(10),
		Extra: map[string]any{
			AccountExtraProxyFailoverChain: []int64{0, -5, 10, 20, 30, 20, 40, 50, 60},
		},
	}
	require.Equal(t, []int64{20, 30, 40, 50}, accInt64.GetProxyFailoverChain(),
		"must skip <=0, primary, duplicates, and cap at maxOpenAIProxyFailoverHops")

	accInt := &Account{
		Platform: PlatformOpenAI,
		ProxyID:  failoverInt64Ptr(10),
		Extra: map[string]any{
			AccountExtraProxyFailoverChain: []int{10, 21, 22, 21},
		},
	}
	require.Equal(t, []int64{21, 22}, accInt.GetProxyFailoverChain())

	accFloat := &Account{
		Platform: PlatformOpenAI,
		ProxyID:  failoverInt64Ptr(10),
		Extra: map[string]any{
			AccountExtraProxyFailoverChain: []float64{10, 25, 25.5, -1, 26},
		},
	}
	require.Equal(t, []int64{25, 26}, accFloat.GetProxyFailoverChain())

	accAny := &Account{
		Platform: PlatformOpenAI,
		ProxyID:  failoverInt64Ptr(10),
		Extra: map[string]any{
			AccountExtraProxyFailoverChain: []any{
				json.Number("31"),
				float64(32),
				int(10),
				"bad",
				true,
				nil,
				float64(33.5),
				uint64(33),
				json.Number("31"),
				int32(34),
				int64(35),
			},
		},
	}
	require.Equal(t, []int64{31, 32, 33, 34}, accAny.GetProxyFailoverChain())
}

func TestOpenAIProxyFailover_AccountChainResolution(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	expiredAt := now.Add(-time.Hour)

	t.Run("overrides_primary_fallback_mode_none_and_proxy_backup", func(t *testing.T) {
		pPrimaryNone := makeFailoverTestProxy(10, "primary-none.example.com", FallbackModeNone, nil)
		pPrimaryProxy := makeFailoverTestProxy(11, "primary-proxy.example.com", FallbackModeProxy, failoverInt64Ptr(99))
		pProxyBackup := makeFailoverTestProxy(99, "proxy-backup.example.com", FallbackModeNone, nil)
		pAccountB1 := makeFailoverTestProxy(20, "acc-b1.example.com", FallbackModeNone, nil)
		pAccountB2 := makeFailoverTestProxy(21, "acc-b2.example.com", FallbackModeNone, nil)
		repo := newFailoverStubProxyRepo(pPrimaryNone, pPrimaryProxy, pProxyBackup, pAccountB1, pAccountB2)

		router := newOpenAIProxyFailoverRouter(openAIProxyFailoverSettings{})
		router.recordFailure(pPrimaryNone.ID, openAIProxyFailureKindTransport, false, now)
		router.recordFailure(pPrimaryProxy.ID, openAIProxyFailureKindTransport, false, now)

		accNone := &Account{
			ID:       1,
			Platform: PlatformOpenAI,
			ProxyID:  failoverInt64Ptr(pPrimaryNone.ID),
			Proxy:    pPrimaryNone,
			Extra: map[string]any{
				AccountExtraProxyFailoverChain: []int64{pAccountB1.ID, pAccountB2.ID},
			},
		}
		routeNone := router.resolveRoute(context.Background(), repo, accNone, nil, now)
		require.True(t, routeNone.IsFailover)
		require.Equal(t, pAccountB1.ID, routeNone.EffectiveID)
		require.Equal(t, pAccountB1.URL(), routeNone.ProxyURL)

		accOverride := &Account{
			ID:       2,
			Platform: PlatformOpenAI,
			ProxyID:  failoverInt64Ptr(pPrimaryProxy.ID),
			Proxy:    pPrimaryProxy,
			Extra: map[string]any{
				AccountExtraProxyFailoverChain: []int64{pAccountB2.ID},
			},
		}
		routeOverride := router.resolveRoute(context.Background(), repo, accOverride, nil, now)
		require.True(t, routeOverride.IsFailover)
		require.Equal(t, pAccountB2.ID, routeOverride.EffectiveID)
		require.Equal(t, pAccountB2.URL(), routeOverride.ProxyURL)
	})

	t.Run("multi_hop_skips_missing_inactive_expired_invalid_tried_and_tripped", func(t *testing.T) {
		pPrimary := makeFailoverTestProxy(100, "p-main.example.com", FallbackModeNone, nil)
		pInactive := makeFailoverTestProxy(101, "p-inactive.example.com", FallbackModeNone, nil)
		pInactive.Status = StatusDisabled
		pExpired := makeFailoverTestProxy(102, "p-expired.example.com", FallbackModeNone, nil)
		pExpired.ExpiresAt = &expiredAt
		pInvalid := makeFailoverTestProxy(103, "", FallbackModeNone, nil)
		pTripped := makeFailoverTestProxy(104, "p-tripped.example.com", FallbackModeNone, nil)
		pHealthy := makeFailoverTestProxy(105, "p-healthy.example.com", FallbackModeNone, nil)
		repo := newFailoverStubProxyRepo(pPrimary, pInactive, pExpired, pInvalid, pTripped, pHealthy)

		router := newOpenAIProxyFailoverRouter(openAIProxyFailoverSettings{})
		router.recordFailure(pPrimary.ID, openAIProxyFailureKindTransport, false, now)
		router.recordFailure(pTripped.ID, openAIProxyFailureKindTransport, false, now)

		// Missing + inactive + expired -> healthy (4 hops).
		acc1 := &Account{
			ID:       10,
			Platform: PlatformOpenAI,
			ProxyID:  failoverInt64Ptr(pPrimary.ID),
			Proxy:    pPrimary,
			Extra: map[string]any{
				AccountExtraProxyFailoverChain: []int64{9999, pInactive.ID, pExpired.ID, pHealthy.ID},
			},
		}
		r1 := router.resolveRoute(context.Background(), repo, acc1, nil, now)
		require.True(t, r1.IsFailover)
		require.Equal(t, pHealthy.ID, r1.EffectiveID)

		// Invalid URL + tripped + already-tried -> healthy (4 hops).
		pTried := makeFailoverTestProxy(106, "p-tried.example.com", FallbackModeNone, nil)
		repo2 := newFailoverStubProxyRepo(pPrimary, pInvalid, pTripped, pTried, pHealthy)
		acc2 := &Account{
			ID:       11,
			Platform: PlatformOpenAI,
			ProxyID:  failoverInt64Ptr(pPrimary.ID),
			Proxy:    pPrimary,
			Extra: map[string]any{
				AccountExtraProxyFailoverChain: []int64{pInvalid.ID, pTripped.ID, pTried.ID, pHealthy.ID},
			},
		}
		r2 := router.resolveRoute(context.Background(), repo2, acc2, map[int64]struct{}{pTried.ID: {}}, now)
		require.True(t, r2.IsFailover)
		require.Equal(t, pHealthy.ID, r2.EffectiveID)
	})

	t.Run("exhausted_account_chain_fails_closed_without_proxy_backup_leak", func(t *testing.T) {
		pPrimary := makeFailoverTestProxy(200, "p-exhaust.example.com", FallbackModeProxy, failoverInt64Ptr(299))
		pProxyBackup := makeFailoverTestProxy(299, "p-proxy-backup.example.com", FallbackModeNone, nil)
		pAccB1 := makeFailoverTestProxy(201, "p-acc-b1.example.com", FallbackModeNone, nil)
		pAccB2 := makeFailoverTestProxy(202, "p-acc-b2.example.com", FallbackModeNone, nil)
		repo := newFailoverStubProxyRepo(pPrimary, pProxyBackup, pAccB1, pAccB2)

		router := newOpenAIProxyFailoverRouter(openAIProxyFailoverSettings{})
		router.recordFailure(pPrimary.ID, openAIProxyFailureKindTransport, false, now)
		router.recordFailure(pAccB1.ID, openAIProxyFailureKindTransport, false, now)
		router.recordFailure(pAccB2.ID, openAIProxyFailureKindTransport, false, now)

		acc := &Account{
			ID:       20,
			Platform: PlatformOpenAI,
			ProxyID:  failoverInt64Ptr(pPrimary.ID),
			Proxy:    pPrimary,
			Extra: map[string]any{
				AccountExtraProxyFailoverChain: []int64{pAccB1.ID, pAccB2.ID},
			},
		}

		// First attempt with all chain hops tripped stays fail-closed on primary (never direct "", never proxy backup 299).
		rFirst := router.resolveRoute(context.Background(), repo, acc, nil, now)
		require.False(t, rFirst.IsFailover)
		require.Equal(t, pPrimary.ID, rFirst.EffectiveID)
		require.Equal(t, pPrimary.URL(), rFirst.ProxyURL)
		require.NotEmpty(t, rFirst.ProxyURL)

		// Same-request retry after primary tried reports Exhausted and never falls through to 299 or direct "".
		rRetry := router.resolveRoute(context.Background(), repo, acc, map[int64]struct{}{pPrimary.ID: {}}, now)
		require.True(t, rRetry.Exhausted)
		require.Equal(t, pPrimary.URL(), rRetry.ProxyURL)
		require.NotEmpty(t, rRetry.ProxyURL)
	})

	t.Run("empty_or_unset_chain_preserves_proxy_level_fallback", func(t *testing.T) {
		pPrimary := makeFailoverTestProxy(300, "p-compat-main.example.com", FallbackModeProxy, failoverInt64Ptr(301))
		pProxyBackup := makeFailoverTestProxy(301, "p-compat-backup.example.com", FallbackModeNone, nil)
		repo := newFailoverStubProxyRepo(pPrimary, pProxyBackup)

		router := newOpenAIProxyFailoverRouter(openAIProxyFailoverSettings{})
		router.recordFailure(pPrimary.ID, openAIProxyFailureKindTransport, false, now)

		for _, extra := range []map[string]any{
			nil,
			{},
			{AccountExtraProxyFailoverChain: []int64{}},
		} {
			acc := &Account{
				ID:       30,
				Platform: PlatformOpenAI,
				ProxyID:  failoverInt64Ptr(pPrimary.ID),
				Proxy:    pPrimary,
				Extra:    extra,
			}
			route := router.resolveRoute(context.Background(), repo, acc, nil, now)
			require.True(t, route.IsFailover)
			require.Equal(t, pProxyBackup.ID, route.EffectiveID)
		}
	})

	t.Run("direct_account_with_chain_stays_direct_and_has_no_backup", func(t *testing.T) {
		pBackup := makeFailoverTestProxy(401, "p-direct-b1.example.com", FallbackModeNone, nil)
		repo := newFailoverStubProxyRepo(pBackup)
		router := newOpenAIProxyFailoverRouter(openAIProxyFailoverSettings{})

		acc := &Account{
			ID:       40,
			Platform: PlatformOpenAI,
			ProxyID:  nil,
			Extra: map[string]any{
				AccountExtraProxyFailoverChain: []int64{pBackup.ID},
			},
		}
		route := router.resolveRoute(context.Background(), repo, acc, nil, now)
		require.False(t, route.IsFailover)
		require.Empty(t, route.ProxyURL)
		require.Zero(t, route.PrimaryProxyID)
		require.False(t, router.hasHealthyBackupProxy(context.Background(), repo, acc, nil, now))
	})

	t.Run("shared_fault_domain_skips_proxy_tripped_by_other_account", func(t *testing.T) {
		pA := makeFailoverTestProxy(501, "p-a.example.com", FallbackModeNone, nil)
		pB := makeFailoverTestProxy(502, "p-b.example.com", FallbackModeNone, nil)
		pShared := makeFailoverTestProxy(503, "p-shared.example.com", FallbackModeNone, nil)
		pFallbackB := makeFailoverTestProxy(504, "p-fb-b.example.com", FallbackModeNone, nil)
		repo := newFailoverStubProxyRepo(pA, pB, pShared, pFallbackB)

		router := newOpenAIProxyFailoverRouter(openAIProxyFailoverSettings{})
		// Account A trips pShared; Account B's primary pB is also tripped.
		router.recordFailure(pShared.ID, openAIProxyFailureKindTransport, false, now)
		router.recordFailure(pB.ID, openAIProxyFailureKindTransport, false, now)

		accB := &Account{
			ID:       52,
			Platform: PlatformOpenAI,
			ProxyID:  failoverInt64Ptr(pB.ID),
			Proxy:    pB,
			Extra: map[string]any{
				AccountExtraProxyFailoverChain: []int64{pShared.ID, pFallbackB.ID},
			},
		}
		routeB := router.resolveRoute(context.Background(), repo, accB, nil, now)
		require.True(t, routeB.IsFailover)
		require.Equal(t, pFallbackB.ID, routeB.EffectiveID)
	})

	t.Run("stream_failure_skips_quarantine_until_account_chain_exhausted", func(t *testing.T) {
		pPrimary := makeFailoverTestProxy(601, "p-stream-main.example.com", FallbackModeNone, nil)
		pB1 := makeFailoverTestProxy(602, "p-stream-b1.example.com", FallbackModeNone, nil)
		repo := newFailoverStubProxyRepo(pPrimary, pB1)

		svc := &OpenAIGatewayService{
			cfg: &config.Config{},
			openaiProxyStreamCircuit: newOpenAIProxyStreamCircuit(openAIProxyStreamCircuitSettings{
				failureThreshold: 1,
				failureWindow:    time.Minute,
				quarantineTTL:    10 * time.Minute,
				maxEntries:       16,
			}),
		}
		svc.SetProxyRepository(repo)

		acc := &Account{
			ID:       60,
			Platform: PlatformOpenAI,
			Type:     AccountTypeOAuth,
			ProxyID:  failoverInt64Ptr(pPrimary.ID),
			Proxy:    pPrimary,
			Extra: map[string]any{
				AccountExtraProxyFailoverChain: []int64{pB1.ID},
			},
		}

		firstRoute := svc.resolveOpenAIProxyRoute(context.Background(), acc, nil)
		svc.recordOpenAIProxyStreamFailure(context.Background(), acc, firstRoute, io.ErrUnexpectedEOF, "req_acc_chain_1")
		require.False(t, svc.isOpenAIProxyStreamQuarantined(context.Background(), acc),
			"healthy account-chain backup must skip account quarantine")

		backupRoute := svc.resolveOpenAIProxyRoute(context.Background(), acc, nil)
		require.True(t, backupRoute.IsFailover)
		require.Equal(t, pB1.ID, backupRoute.EffectiveID)

		// Exhausting the last hop in the account chain triggers account stream quarantine.
		svc.recordOpenAIProxyStreamFailure(context.Background(), acc, backupRoute, io.ErrUnexpectedEOF, "req_acc_chain_2")
		require.True(t, svc.isOpenAIProxyStreamQuarantined(context.Background(), acc))
	})

	t.Run("read_only_account_view_follows_account_chain_without_claiming_probe", func(t *testing.T) {
		pPrimary := makeFailoverTestProxy(701, "p-ro-main.example.com", FallbackModeNone, nil)
		pB1 := makeFailoverTestProxy(702, "p-ro-b1.example.com", FallbackModeNone, nil)
		repo := newFailoverStubProxyRepo(pPrimary, pB1)

		gw := &OpenAIGatewayService{cfg: &config.Config{}}
		gw.SetProxyRepository(repo)

		acc := &Account{
			ID:       70,
			Platform: PlatformOpenAI,
			Type:     AccountTypeOAuth,
			ProxyID:  failoverInt64Ptr(pPrimary.ID),
			Proxy:    pPrimary,
			Extra: map[string]any{
				AccountExtraProxyFailoverChain: []int64{pB1.ID},
			},
		}

		// Place primary into Half-Open state.
		router := gw.getOpenAIProxyFailoverRouter()
		router.recordFailure(pPrimary.ID, openAIProxyFailureKindTransport, false, time.Now().Add(-10*time.Minute))

		view, proxyURL := gw.ResolveOpenAIProxyAccountView(context.Background(), acc)
		require.Equal(t, pB1.ID, *view.ProxyID)
		require.Equal(t, pB1.URL(), proxyURL)
		require.Equal(t, []int64{pB1.ID}, view.Extra[AccountExtraProxyFailoverChain], "accountView must preserve account Extra")

		// Real gateway route must still be able to claim the Half-Open probe lease.
		probeRoute := gw.resolveOpenAIProxyRoute(context.Background(), acc, nil)
		require.True(t, probeRoute.IsProbe)
		require.Equal(t, pPrimary.ID, probeRoute.ProbeProxyID)
		gw.releaseOpenAIProxyProbe(probeRoute)
	})

	t.Run("end_to_end_http_transport_retry_walks_account_chain", func(t *testing.T) {
		gin.SetMode(gin.TestMode)

		pPrimary := makeFailoverTestProxy(801, "e2e-main.example.com", FallbackModeNone, nil)
		pB1 := makeFailoverTestProxy(802, "e2e-b1.example.com", FallbackModeNone, nil)
		pB2 := makeFailoverTestProxy(803, "e2e-b2.example.com", FallbackModeNone, nil)
		repo := newFailoverStubProxyRepo(pPrimary, pB1, pB2)

		okSSE := "event: response.completed\n" +
			`data: {"type":"response.completed","response":{"id":"resp_chain_ok","model":"gpt-5.4","status":"completed","usage":{"input_tokens":5,"output_tokens":3}}}` + "\n\n"

		upstream := &failoverStubHTTPUpstream{
			handler: func(attempt int, _ *http.Request, proxyURL string) (*http.Response, error) {
				switch attempt {
				case 0:
					require.Equal(t, pPrimary.URL(), proxyURL)
					return nil, fmt.Errorf("TLS handshake failed: %w", context.DeadlineExceeded)
				case 1:
					require.Equal(t, pB1.URL(), proxyURL)
					return nil, errors.New("proxyconnect tcp: i/o timeout")
				default:
					require.Equal(t, pB2.URL(), proxyURL)
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "x-request-id": []string{"req_b2_ok"}},
						Body:       io.NopCloser(strings.NewReader(okSSE)),
					}, nil
				}
			},
		}

		svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
		svc.SetProxyRepository(repo)

		acc := &Account{
			ID:          880,
			Name:        "oauth-chain",
			Platform:    PlatformOpenAI,
			Type:        AccountTypeOAuth,
			Concurrency: 1,
			Status:      StatusActive,
			Schedulable: true,
			ProxyID:     failoverInt64Ptr(pPrimary.ID),
			Proxy:       pPrimary,
			Credentials: map[string]any{"access_token": "tok", "chatgpt_account_id": "cg_chain"},
			Extra: map[string]any{
				AccountExtraProxyFailoverChain: []int64{pB1.ID, pB2.ID},
			},
		}

		reqBody := []byte(`{"model":"gpt-5.4","stream":true,"instructions":"test","input":[{"role":"user","content":"hi"}]}`)
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(reqBody))
		c.Request.Header.Set("Content-Type", "application/json")

		res, err := svc.Forward(context.Background(), c, acc, reqBody)
		require.NoError(t, err)
		require.NotNil(t, res)
		require.Equal(t, "resp_chain_ok", res.ResponseID)
		require.Equal(t, []string{pPrimary.URL(), pB1.URL(), pB2.URL()}, upstream.proxyURLs)
	})
}
