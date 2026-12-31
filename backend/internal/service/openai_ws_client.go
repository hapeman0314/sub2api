package service

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/proxyutil"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	openaiwsv2 "github.com/Wei-Shaw/sub2api/internal/service/openai_ws_v2"
	coderws "github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

const openAIWSMessageReadLimitBytes int64 = 16 * 1024 * 1024
const (
	openAIWSProxyTransportMaxIdleConns        = 128
	openAIWSProxyTransportMaxIdleConnsPerHost = 64
	openAIWSProxyTransportIdleConnTimeout     = 90 * time.Second
	openAIWSProxyClientCacheMaxEntries        = 256
	openAIWSProxyClientCacheIdleTTL           = 15 * time.Minute
	openAIWSStandardDialTimeout               = 10 * time.Second
	openAIWSStandardDialKeepAlive             = 30 * time.Second
)

type OpenAIWSTransportMetricsSnapshot struct {
	ProxyClientCacheHits   int64   `json:"proxy_client_cache_hits"`
	ProxyClientCacheMisses int64   `json:"proxy_client_cache_misses"`
	TransportReuseRatio    float64 `json:"transport_reuse_ratio"`
}

// openAIWSClientConn 抽象 WS 客户端连接，便于替换底层实现。
type openAIWSClientConn interface {
	WriteJSON(ctx context.Context, value any) error
	ReadMessage(ctx context.Context) ([]byte, error)
	Ping(ctx context.Context) error
	Close() error
}

// openAIWSIdlePingCapable is intentionally separate from openAIWSClientConn.
// A pool probe happens while no goroutine is reading an idle connection, which
// is not safe for every WebSocket implementation.
type openAIWSIdlePingCapable interface {
	SupportsIdlePingWithoutReader() bool
}

// openAIWSReaderLoopCapable 声明该实现的控制帧只在阻塞读期间被消费，
// 连接池需为其常驻一个读循环，否则空闲连接无法应答上游 ping。
type openAIWSReaderLoopCapable interface {
	RequiresReaderLoop() bool
}

// openAIWSUpstreamPingCounter 报告连接收到过多少个上游 ping 帧，用于核对读循环是否在应答保活。
type openAIWSUpstreamPingCounter interface {
	UpstreamPingCount() int64
}

// openAIWSForceCloser 不做关闭握手直接切断连接，用于对端已不响应的场景。
type openAIWSForceCloser interface {
	CloseNow() error
}

// openAIWSClientDialer 抽象 WS 建连器。
type openAIWSClientDialer interface {
	Dial(ctx context.Context, wsURL string, headers http.Header, proxyURL string) (openAIWSClientConn, int, http.Header, error)
}

type openAIWSTransportMetricsDialer interface {
	SnapshotTransportMetrics() OpenAIWSTransportMetricsSnapshot
}

type openAIWSDialAccountIDContextKey struct{}
type openAIWSDialStandardTLSContextKey struct{}

func withOpenAIWSDialAccountID(ctx context.Context, accountID int64) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if accountID <= 0 {
		return ctx
	}
	return context.WithValue(ctx, openAIWSDialAccountIDContextKey{}, accountID)
}

func withOpenAIWSDialStandardTLS(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, openAIWSDialStandardTLSContextKey{}, true)
}

func openAIWSDialUsesStandardTLS(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	useStd, _ := ctx.Value(openAIWSDialStandardTLSContextKey{}).(bool)
	return useStd
}

func openAIWSDialAccountIDFromContext(ctx context.Context) int64 {
	if ctx == nil {
		return 0
	}
	if id, ok := ctx.Value(openAIWSDialAccountIDContextKey{}).(int64); ok && id > 0 {
		return id
	}
	return 0
}

// openAIWSTLSAccountKey derives the per-account HTTP client / transport isolation
// bucket for WebSocket dials so distinct accounts never share pooled clients.
func openAIWSTLSAccountKey(ctx context.Context, headers http.Header) string {
	if accountID := openAIWSDialAccountIDFromContext(ctx); accountID > 0 {
		return "acct:" + strconv.FormatInt(accountID, 10)
	}
	if headers != nil {
		chatGPTAccountID := strings.TrimSpace(headers.Get("chatgpt-account-id"))
		authHash := ""
		if auth := strings.TrimSpace(headers.Get("authorization")); auth != "" {
			sum := sha256.Sum256([]byte(auth))
			authHash = hex.EncodeToString(sum[:8])
		}
		switch {
		case chatGPTAccountID != "" && authHash != "":
			return "chatgpt:" + chatGPTAccountID + "|auth:" + authHash
		case chatGPTAccountID != "":
			return "chatgpt:" + chatGPTAccountID
		case authHash != "":
			return "auth:" + authHash
		}
	}
	return ""
}

func newDefaultOpenAIWSClientDialer() openAIWSClientDialer {
	return &coderOpenAIWSClientDialer{
		proxyClients:     make(map[string]*openAIWSProxyClientEntry),
		directTLSClients: make(map[string]*openAIWSProxyClientEntry),
	}
}

type coderOpenAIWSClientDialer struct {
	proxyMu            sync.Mutex
	proxyClients       map[string]*openAIWSProxyClientEntry
	directMu           sync.Mutex
	directTLSClients   map[string]*openAIWSProxyClientEntry
	tlsProfile         *tlsfingerprint.Profile // nil defaults to tlsfingerprint.CodexWSRustlsProfile()
	standardTLSRootCAs *x509.CertPool          // optional custom root CAs for standard crypto/tls dials (tests)
	proxyHits          atomic.Int64
	proxyMisses        atomic.Int64
}

// openAIWSHandshakeError keeps a bounded, non-logged HTTP error body so the
// Agent Identity recovery path can distinguish an invalid task from other
// 401 handshake failures.
type openAIWSHandshakeError struct {
	Body []byte
	Err  error
}

func (e *openAIWSHandshakeError) Error() string {
	if e == nil || e.Err == nil {
		return "openai ws handshake failed"
	}
	return e.Err.Error()
}

func (e *openAIWSHandshakeError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

type openAIWSProxyClientEntry struct {
	client           *http.Client
	lastUsedUnixNano int64
}

func (d *coderOpenAIWSClientDialer) Dial(
	ctx context.Context,
	wsURL string,
	headers http.Header,
	proxyURL string,
) (openAIWSClientConn, int, http.Header, error) {
	targetURL := strings.TrimSpace(wsURL)
	if targetURL == "" {
		return nil, 0, nil, errors.New("ws url is empty")
	}

	wrapped := &coderOpenAIWSClientConn{}
	opts := &coderws.DialOptions{
		HTTPHeader:      cloneHeader(headers),
		CompressionMode: coderws.CompressionDisabled,
		OnPingReceived: func(context.Context, []byte) bool {
			wrapped.upstreamPings.Add(1)
			return true
		},
	}
	accountScope := openAIWSTLSAccountKey(ctx, headers)
	useStandardTLS := openAIWSDialUsesStandardTLS(ctx)
	if proxy := strings.TrimSpace(proxyURL); proxy != "" {
		var (
			proxyClient *http.Client
			err         error
		)
		if useStandardTLS {
			if accountScope == "" {
				proxyClient, err = d.newEphemeralStandardProxyHTTPClient(proxy)
			} else {
				proxyClient, err = d.standardProxyHTTPClientForScope(proxy, accountScope)
			}
		} else if accountScope == "" {
			// Unscoped dials have no account identity; use an ephemeral uncached
			// client so unrelated dials never share pooled HTTP transports.
			proxyClient, err = d.newEphemeralProxyHTTPClient(proxy)
		} else {
			proxyClient, err = d.proxyHTTPClientForScope(proxy, accountScope)
		}
		if err != nil {
			return nil, 0, nil, err
		}
		opts.HTTPClient = proxyClient
	} else if useStandardTLS || isSecureOpenAIWSURL(targetURL) {
		var (
			directClient *http.Client
			err          error
		)
		if useStandardTLS {
			directClient, err = d.standardDirectTLSHTTPClientForScope(accountScope)
		} else {
			directClient, err = d.directTLSHTTPClientForScope(accountScope)
		}
		if err != nil {
			return nil, 0, nil, err
		}
		opts.HTTPClient = directClient
	}

	conn, resp, err := coderws.Dial(ctx, targetURL, opts)
	if err != nil {
		status := 0
		respHeaders := http.Header(nil)
		if resp != nil {
			status = resp.StatusCode
			respHeaders = cloneHeader(resp.Header)
		}
		var body []byte
		if resp != nil && resp.Body != nil {
			body, _ = io.ReadAll(io.LimitReader(resp.Body, 8<<10))
			_ = resp.Body.Close()
		}
		return nil, status, respHeaders, &openAIWSHandshakeError{Body: body, Err: err}
	}
	// coder/websocket 默认单消息读取上限为 32KB，Codex WS 事件（如 rate_limits/大 delta）
	// 可能超过该阈值，需显式提高上限，避免本地 read_fail(message too big)。
	conn.SetReadLimit(openAIWSMessageReadLimitBytes)
	respHeaders := http.Header(nil)
	if resp != nil {
		respHeaders = cloneHeader(resp.Header)
	}
	wrapped.conn = conn
	return wrapped, 0, respHeaders, nil
}

func (d *coderOpenAIWSClientDialer) buildProxyHTTPClient(parsedProxyURL *url.URL) (*http.Client, error) {
	transport := &http.Transport{
		MaxIdleConns:        openAIWSProxyTransportMaxIdleConns,
		MaxIdleConnsPerHost: openAIWSProxyTransportMaxIdleConnsPerHost,
		IdleConnTimeout:     openAIWSProxyTransportIdleConnTimeout,
		TLSHandshakeTimeout: 10 * time.Second,
		ForceAttemptHTTP2:   false,
		DisableCompression:  true,
	}
	scheme := strings.ToLower(strings.TrimSpace(parsedProxyURL.Scheme))
	switch scheme {
	case "http", "https", "socks5", "socks5h":
		dialTLS, dialErr := tlsfingerprint.NewDialTLSContext(d.codexWSProfile(), parsedProxyURL)
		if dialErr != nil {
			return nil, dialErr
		}
		transport.DialTLSContext = dialTLS
		// net/http.Transport only invokes DialTLSContext when Proxy returns (nil, nil)
		// for https:// requests (coder/websocket dials wss:// as https://).
		// Keep proxy routing for non-HTTPS (ws://) so plain WebSockets never bypass the proxy.
		proxyCopy := *parsedProxyURL
		transport.Proxy = func(r *http.Request) (*url.URL, error) {
			if r != nil && r.URL != nil && strings.EqualFold(r.URL.Scheme, "https") {
				return nil, nil
			}
			return &proxyCopy, nil
		}
	default:
		transport.Proxy = http.ProxyURL(parsedProxyURL)
	}
	return &http.Client{Transport: transport}, nil
}

func (d *coderOpenAIWSClientDialer) newEphemeralProxyHTTPClient(proxy string) (*http.Client, error) {
	if d == nil {
		return nil, errors.New("openai ws dialer is nil")
	}
	normalizedProxy := strings.TrimSpace(proxy)
	if normalizedProxy == "" {
		return nil, errors.New("proxy url is empty")
	}
	parsedProxyURL, err := url.Parse(normalizedProxy)
	if err != nil {
		return nil, fmt.Errorf("invalid proxy url: %w", err)
	}
	client, err := d.buildProxyHTTPClient(parsedProxyURL)
	if err != nil {
		return nil, err
	}
	if tr, ok := client.Transport.(*http.Transport); ok && tr != nil {
		tr.DisableKeepAlives = true
	}
	return client, nil
}

func (d *coderOpenAIWSClientDialer) proxyHTTPClient(proxy string) (*http.Client, error) {
	return d.proxyHTTPClientForScope(proxy, "")
}

func (d *coderOpenAIWSClientDialer) proxyHTTPClientForScope(proxy string, accountScope string) (*http.Client, error) {
	if d == nil {
		return nil, errors.New("openai ws dialer is nil")
	}
	normalizedProxy := strings.TrimSpace(proxy)
	if normalizedProxy == "" {
		return nil, errors.New("proxy url is empty")
	}
	parsedProxyURL, err := url.Parse(normalizedProxy)
	if err != nil {
		return nil, fmt.Errorf("invalid proxy url: %w", err)
	}
	cacheKey := normalizedProxy
	if trimmedScope := strings.TrimSpace(accountScope); trimmedScope != "" {
		cacheKey = trimmedScope + "|" + normalizedProxy
	}
	now := time.Now().UnixNano()

	d.proxyMu.Lock()
	defer d.proxyMu.Unlock()
	if d.proxyClients == nil {
		d.proxyClients = make(map[string]*openAIWSProxyClientEntry)
	}
	if entry, ok := d.proxyClients[cacheKey]; ok && entry != nil && entry.client != nil {
		if !isOpenAIWSClientEntryExpired(entry, now) {
			entry.lastUsedUnixNano = now
			d.proxyHits.Add(1)
			return entry.client, nil
		}
		closeOpenAIWSProxyClient(entry.client)
		delete(d.proxyClients, cacheKey)
	}
	cleanupOpenAIWSClientEntriesLocked(d.proxyClients, now)
	client, err := d.buildProxyHTTPClient(parsedProxyURL)
	if err != nil {
		return nil, err
	}
	d.proxyClients[cacheKey] = &openAIWSProxyClientEntry{
		client:           client,
		lastUsedUnixNano: now,
	}
	ensureOpenAIWSClientCapacityLocked(d.proxyClients, openAIWSProxyClientCacheMaxEntries)
	d.proxyMisses.Add(1)
	return client, nil
}

func (d *coderOpenAIWSClientDialer) codexWSProfile() *tlsfingerprint.Profile {
	if d != nil && d.tlsProfile != nil {
		return d.tlsProfile
	}
	return tlsfingerprint.CodexWSRustlsProfile()
}

func (d *coderOpenAIWSClientDialer) buildDirectTLSHTTPClient(ephemeral bool) (*http.Client, error) {
	dialTLS, err := tlsfingerprint.NewDialTLSContext(d.codexWSProfile(), nil)
	if err != nil {
		return nil, err
	}
	transport := &http.Transport{
		DialTLSContext:      dialTLS,
		MaxIdleConns:        openAIWSProxyTransportMaxIdleConns,
		MaxIdleConnsPerHost: openAIWSProxyTransportMaxIdleConnsPerHost,
		IdleConnTimeout:     openAIWSProxyTransportIdleConnTimeout,
		TLSHandshakeTimeout: 10 * time.Second,
		ForceAttemptHTTP2:   false,
		DisableCompression:  true,
		DisableKeepAlives:   ephemeral,
	}
	return &http.Client{Transport: transport}, nil
}

func (d *coderOpenAIWSClientDialer) directTLSHTTPClientForScope(accountScope string) (*http.Client, error) {
	if d == nil {
		return nil, errors.New("openai ws dialer is nil")
	}
	cacheKey := strings.TrimSpace(accountScope)
	if cacheKey == "" {
		// Unscoped dials have no account identity; return a fresh ephemeral
		// client so unrelated dials never share a uTLS session cache.
		return d.buildDirectTLSHTTPClient(true)
	}
	now := time.Now().UnixNano()

	d.directMu.Lock()
	defer d.directMu.Unlock()
	if d.directTLSClients == nil {
		d.directTLSClients = make(map[string]*openAIWSProxyClientEntry)
	}
	if entry, ok := d.directTLSClients[cacheKey]; ok && entry != nil && entry.client != nil {
		if !isOpenAIWSClientEntryExpired(entry, now) {
			entry.lastUsedUnixNano = now
			return entry.client, nil
		}
		closeOpenAIWSProxyClient(entry.client)
		delete(d.directTLSClients, cacheKey)
	}
	cleanupOpenAIWSClientEntriesLocked(d.directTLSClients, now)

	client, err := d.buildDirectTLSHTTPClient(false)
	if err != nil {
		return nil, err
	}
	d.directTLSClients[cacheKey] = &openAIWSProxyClientEntry{
		client:           client,
		lastUsedUnixNano: now,
	}
	ensureOpenAIWSClientCapacityLocked(d.directTLSClients, openAIWSProxyClientCacheMaxEntries)
	return client, nil
}

func (d *coderOpenAIWSClientDialer) buildStandardTLSConfig() *tls.Config {
	tlsCfg := &tls.Config{
		MinVersion: tls.VersionTLS12,
		NextProtos: []string{"http/1.1"},
	}
	if d != nil && d.standardTLSRootCAs != nil {
		tlsCfg.RootCAs = d.standardTLSRootCAs
	}
	return tlsCfg
}

func wrapOpenAIWSBoundedDialContext(base func(ctx context.Context, network, addr string) (net.Conn, error), timeout time.Duration) func(ctx context.Context, network, addr string) (net.Conn, error) {
	if base == nil || timeout <= 0 {
		return base
	}
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		dialCtx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		return base(dialCtx, network, addr)
	}
}

func (d *coderOpenAIWSClientDialer) buildStandardProxyHTTPClient(parsedProxyURL *url.URL, ephemeral bool) (*http.Client, error) {
	baseDialer := (&net.Dialer{
		Timeout:   openAIWSStandardDialTimeout,
		KeepAlive: openAIWSStandardDialKeepAlive,
	}).DialContext
	transport := &http.Transport{
		DialContext:         baseDialer,
		TLSClientConfig:     d.buildStandardTLSConfig(),
		MaxIdleConns:        openAIWSProxyTransportMaxIdleConns,
		MaxIdleConnsPerHost: openAIWSProxyTransportMaxIdleConnsPerHost,
		IdleConnTimeout:     openAIWSProxyTransportIdleConnTimeout,
		TLSHandshakeTimeout: 10 * time.Second,
		ForceAttemptHTTP2:   false,
		DisableCompression:  true,
		DisableKeepAlives:   ephemeral,
	}
	if err := proxyutil.ConfigureTransportProxy(transport, parsedProxyURL); err != nil {
		return nil, err
	}
	// Bound both direct proxy TCP connects and SOCKS5/SOCKS5H negotiation even when
	// net/http.Transport detaches request cancellation via context.WithoutCancel.
	transport.DialContext = wrapOpenAIWSBoundedDialContext(transport.DialContext, openAIWSStandardDialTimeout)
	return &http.Client{Transport: transport}, nil
}

func (d *coderOpenAIWSClientDialer) newEphemeralStandardProxyHTTPClient(proxy string) (*http.Client, error) {
	if d == nil {
		return nil, errors.New("openai ws dialer is nil")
	}
	normalizedProxy := strings.TrimSpace(proxy)
	if normalizedProxy == "" {
		return nil, errors.New("proxy url is empty")
	}
	parsedProxyURL, err := url.Parse(normalizedProxy)
	if err != nil {
		return nil, fmt.Errorf("invalid proxy url: %w", err)
	}
	return d.buildStandardProxyHTTPClient(parsedProxyURL, true)
}

func (d *coderOpenAIWSClientDialer) standardProxyHTTPClientForScope(proxy string, accountScope string) (*http.Client, error) {
	if d == nil {
		return nil, errors.New("openai ws dialer is nil")
	}
	normalizedProxy := strings.TrimSpace(proxy)
	if normalizedProxy == "" {
		return nil, errors.New("proxy url is empty")
	}
	parsedProxyURL, err := url.Parse(normalizedProxy)
	if err != nil {
		return nil, fmt.Errorf("invalid proxy url: %w", err)
	}
	cacheKey := "std|" + normalizedProxy
	if trimmedScope := strings.TrimSpace(accountScope); trimmedScope != "" {
		cacheKey = "std|" + trimmedScope + "|" + normalizedProxy
	}
	now := time.Now().UnixNano()

	d.proxyMu.Lock()
	defer d.proxyMu.Unlock()
	if d.proxyClients == nil {
		d.proxyClients = make(map[string]*openAIWSProxyClientEntry)
	}
	if entry, ok := d.proxyClients[cacheKey]; ok && entry != nil && entry.client != nil {
		if !isOpenAIWSClientEntryExpired(entry, now) {
			entry.lastUsedUnixNano = now
			d.proxyHits.Add(1)
			return entry.client, nil
		}
		closeOpenAIWSProxyClient(entry.client)
		delete(d.proxyClients, cacheKey)
	}
	cleanupOpenAIWSClientEntriesLocked(d.proxyClients, now)
	client, err := d.buildStandardProxyHTTPClient(parsedProxyURL, false)
	if err != nil {
		return nil, err
	}
	d.proxyClients[cacheKey] = &openAIWSProxyClientEntry{
		client:           client,
		lastUsedUnixNano: now,
	}
	ensureOpenAIWSClientCapacityLocked(d.proxyClients, openAIWSProxyClientCacheMaxEntries)
	d.proxyMisses.Add(1)
	return client, nil
}

func (d *coderOpenAIWSClientDialer) buildStandardDirectTLSHTTPClient(ephemeral bool) *http.Client {
	baseDialer := (&net.Dialer{
		Timeout:   openAIWSStandardDialTimeout,
		KeepAlive: openAIWSStandardDialKeepAlive,
	}).DialContext
	transport := &http.Transport{
		DialContext:         wrapOpenAIWSBoundedDialContext(baseDialer, openAIWSStandardDialTimeout),
		TLSClientConfig:     d.buildStandardTLSConfig(),
		Proxy:               nil,
		MaxIdleConns:        openAIWSProxyTransportMaxIdleConns,
		MaxIdleConnsPerHost: openAIWSProxyTransportMaxIdleConnsPerHost,
		IdleConnTimeout:     openAIWSProxyTransportIdleConnTimeout,
		TLSHandshakeTimeout: 10 * time.Second,
		ForceAttemptHTTP2:   false,
		DisableCompression:  true,
		DisableKeepAlives:   ephemeral,
	}
	return &http.Client{Transport: transport}
}

func (d *coderOpenAIWSClientDialer) standardDirectTLSHTTPClientForScope(accountScope string) (*http.Client, error) {
	if d == nil {
		return nil, errors.New("openai ws dialer is nil")
	}
	trimmedScope := strings.TrimSpace(accountScope)
	if trimmedScope == "" {
		return d.buildStandardDirectTLSHTTPClient(true), nil
	}
	cacheKey := "std|" + trimmedScope
	now := time.Now().UnixNano()

	d.directMu.Lock()
	defer d.directMu.Unlock()
	if d.directTLSClients == nil {
		d.directTLSClients = make(map[string]*openAIWSProxyClientEntry)
	}
	if entry, ok := d.directTLSClients[cacheKey]; ok && entry != nil && entry.client != nil {
		if !isOpenAIWSClientEntryExpired(entry, now) {
			entry.lastUsedUnixNano = now
			return entry.client, nil
		}
		closeOpenAIWSProxyClient(entry.client)
		delete(d.directTLSClients, cacheKey)
	}
	cleanupOpenAIWSClientEntriesLocked(d.directTLSClients, now)

	client := d.buildStandardDirectTLSHTTPClient(false)
	d.directTLSClients[cacheKey] = &openAIWSProxyClientEntry{
		client:           client,
		lastUsedUnixNano: now,
	}
	ensureOpenAIWSClientCapacityLocked(d.directTLSClients, openAIWSProxyClientCacheMaxEntries)
	return client, nil
}

func isOpenAIWSClientEntryExpired(entry *openAIWSProxyClientEntry, nowUnixNano int64) bool {
	if entry == nil || entry.client == nil {
		return true
	}
	if openAIWSProxyClientCacheIdleTTL <= 0 {
		return false
	}
	return time.Unix(0, nowUnixNano).Sub(time.Unix(0, entry.lastUsedUnixNano)) > openAIWSProxyClientCacheIdleTTL
}

func isSecureOpenAIWSURL(raw string) bool {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return false
	}
	return strings.EqualFold(parsed.Scheme, "wss") || strings.EqualFold(parsed.Scheme, "https")
}

func cleanupOpenAIWSClientEntriesLocked(entries map[string]*openAIWSProxyClientEntry, nowUnixNano int64) {
	if len(entries) == 0 {
		return
	}
	idleTTL := openAIWSProxyClientCacheIdleTTL
	if idleTTL <= 0 {
		return
	}
	now := time.Unix(0, nowUnixNano)
	for key, entry := range entries {
		if entry == nil || entry.client == nil {
			delete(entries, key)
			continue
		}
		lastUsed := time.Unix(0, entry.lastUsedUnixNano)
		if now.Sub(lastUsed) > idleTTL {
			closeOpenAIWSProxyClient(entry.client)
			delete(entries, key)
		}
	}
}

func ensureOpenAIWSClientCapacityLocked(entries map[string]*openAIWSProxyClientEntry, maxEntries int) {
	if len(entries) == 0 || maxEntries <= 0 {
		return
	}
	for len(entries) > maxEntries {
		var oldestKey string
		var oldestLastUsed int64
		hasOldest := false
		for key, entry := range entries {
			lastUsed := int64(0)
			if entry != nil {
				lastUsed = entry.lastUsedUnixNano
			}
			if !hasOldest || lastUsed < oldestLastUsed {
				hasOldest = true
				oldestKey = key
				oldestLastUsed = lastUsed
			}
		}
		if !hasOldest {
			return
		}
		if entry := entries[oldestKey]; entry != nil {
			closeOpenAIWSProxyClient(entry.client)
		}
		delete(entries, oldestKey)
	}
}

func closeOpenAIWSProxyClient(client *http.Client) {
	if client == nil || client.Transport == nil {
		return
	}
	if transport, ok := client.Transport.(*http.Transport); ok && transport != nil {
		transport.CloseIdleConnections()
	}
}

func (d *coderOpenAIWSClientDialer) SnapshotTransportMetrics() OpenAIWSTransportMetricsSnapshot {
	if d == nil {
		return OpenAIWSTransportMetricsSnapshot{}
	}
	hits := d.proxyHits.Load()
	misses := d.proxyMisses.Load()
	total := hits + misses
	reuseRatio := 0.0
	if total > 0 {
		reuseRatio = float64(hits) / float64(total)
	}
	return OpenAIWSTransportMetricsSnapshot{
		ProxyClientCacheHits:   hits,
		ProxyClientCacheMisses: misses,
		TransportReuseRatio:    reuseRatio,
	}
}

type coderOpenAIWSClientConn struct {
	conn          *coderws.Conn
	upstreamPings atomic.Int64
}

func (c *coderOpenAIWSClientConn) UpstreamPingCount() int64 {
	if c == nil {
		return 0
	}
	return c.upstreamPings.Load()
}

var _ openaiwsv2.FrameConn = (*coderOpenAIWSClientConn)(nil)

// openAIWSWriteContext stands in for the request context during one write:
// coder/websocket keeps a write's context on the connection until the next write.
type openAIWSWriteContext struct {
	request atomic.Pointer[context.Context]
}

func (c *openAIWSWriteContext) release() {
	background := context.Background()
	c.request.Store(&background)
}

func (c *openAIWSWriteContext) Deadline() (time.Time, bool) { return (*c.request.Load()).Deadline() }
func (c *openAIWSWriteContext) Done() <-chan struct{}       { return (*c.request.Load()).Done() }
func (c *openAIWSWriteContext) Err() error                  { return (*c.request.Load()).Err() }
func (c *openAIWSWriteContext) Value(key any) any           { return (*c.request.Load()).Value(key) }

func (c *coderOpenAIWSClientConn) WriteJSON(ctx context.Context, value any) error {
	if c == nil || c.conn == nil {
		return errOpenAIWSConnClosed
	}
	if ctx == nil {
		ctx = context.Background()
	}
	writeCtx := &openAIWSWriteContext{}
	writeCtx.request.Store(&ctx)
	defer writeCtx.release()
	return wsjson.Write(writeCtx, c.conn, value)
}

func (c *coderOpenAIWSClientConn) ReadMessage(ctx context.Context) ([]byte, error) {
	if c == nil || c.conn == nil {
		return nil, errOpenAIWSConnClosed
	}
	if ctx == nil {
		ctx = context.Background()
	}

	msgType, payload, err := c.conn.Read(ctx)
	if err != nil {
		return nil, err
	}
	switch msgType {
	case coderws.MessageText, coderws.MessageBinary:
		return payload, nil
	default:
		return nil, errOpenAIWSConnClosed
	}
}

func (c *coderOpenAIWSClientConn) ReadFrame(ctx context.Context) (coderws.MessageType, []byte, error) {
	if c == nil || c.conn == nil {
		return coderws.MessageText, nil, errOpenAIWSConnClosed
	}
	if ctx == nil {
		ctx = context.Background()
	}
	msgType, payload, err := c.conn.Read(ctx)
	if err != nil {
		return coderws.MessageText, nil, err
	}
	return msgType, payload, nil
}

func (c *coderOpenAIWSClientConn) WriteFrame(ctx context.Context, msgType coderws.MessageType, payload []byte) error {
	if c == nil || c.conn == nil {
		return errOpenAIWSConnClosed
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return c.conn.Write(ctx, msgType, payload)
}

func (c *coderOpenAIWSClientConn) Ping(ctx context.Context) error {
	if c == nil || c.conn == nil {
		return errOpenAIWSConnClosed
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return c.conn.Ping(ctx)
}

// SupportsIdlePingWithoutReader reports the actual coder/websocket contract.
// Conn.Ping waits for a pong, while control frames are only consumed by Read.
// Without a reader, using Ping as a health probe would deterministically time
// out a healthy socket; the pool compensates with a resident reader loop.
func (*coderOpenAIWSClientConn) SupportsIdlePingWithoutReader() bool {
	return false
}

// RequiresReaderLoop 让池为 coder/websocket 连接常驻读循环，空闲期也能应答 ping。
func (*coderOpenAIWSClientConn) RequiresReaderLoop() bool {
	return true
}

func (c *coderOpenAIWSClientConn) Close() error {
	if c == nil || c.conn == nil {
		return nil
	}
	// Close 为幂等，忽略重复关闭错误。
	_ = c.conn.Close(coderws.StatusNormalClosure, "")
	_ = c.conn.CloseNow()
	return nil
}

func (c *coderOpenAIWSClientConn) CloseNow() error {
	if c == nil || c.conn == nil {
		return nil
	}
	_ = c.conn.CloseNow()
	return nil
}
