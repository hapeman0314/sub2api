package service

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	coderws "github.com/coder/websocket"
	"github.com/stretchr/testify/require"
)

func TestCoderOpenAIWSClientDialer_ProxyHTTPClientReuse(t *testing.T) {
	dialer := newDefaultOpenAIWSClientDialer()
	impl, ok := dialer.(*coderOpenAIWSClientDialer)
	require.True(t, ok)

	c1, err := impl.proxyHTTPClient("http://127.0.0.1:8080")
	require.NoError(t, err)
	c2, err := impl.proxyHTTPClient("http://127.0.0.1:8080")
	require.NoError(t, err)
	require.Same(t, c1, c2, "同一代理地址应复用同一个 HTTP 客户端")

	c3, err := impl.proxyHTTPClient("http://127.0.0.1:8081")
	require.NoError(t, err)
	require.NotSame(t, c1, c3, "不同代理地址应分离客户端")
}

func TestCoderOpenAIWSClientDialer_ProxyHTTPClientInvalidURL(t *testing.T) {
	dialer := newDefaultOpenAIWSClientDialer()
	impl, ok := dialer.(*coderOpenAIWSClientDialer)
	require.True(t, ok)

	_, err := impl.proxyHTTPClient("://bad")
	require.Error(t, err)
}

func TestCoderOpenAIWSClientDialer_TransportMetricsSnapshot(t *testing.T) {
	dialer := newDefaultOpenAIWSClientDialer()
	impl, ok := dialer.(*coderOpenAIWSClientDialer)
	require.True(t, ok)

	_, err := impl.proxyHTTPClient("http://127.0.0.1:18080")
	require.NoError(t, err)
	_, err = impl.proxyHTTPClient("http://127.0.0.1:18080")
	require.NoError(t, err)
	_, err = impl.proxyHTTPClient("http://127.0.0.1:18081")
	require.NoError(t, err)

	snapshot := impl.SnapshotTransportMetrics()
	require.Equal(t, int64(1), snapshot.ProxyClientCacheHits)
	require.Equal(t, int64(2), snapshot.ProxyClientCacheMisses)
	require.InDelta(t, 1.0/3.0, snapshot.TransportReuseRatio, 0.0001)
}

func TestCoderOpenAIWSClientDialer_ProxyClientCacheCapacity(t *testing.T) {
	dialer := newDefaultOpenAIWSClientDialer()
	impl, ok := dialer.(*coderOpenAIWSClientDialer)
	require.True(t, ok)

	total := openAIWSProxyClientCacheMaxEntries + 32
	for i := 0; i < total; i++ {
		_, err := impl.proxyHTTPClient(fmt.Sprintf("http://127.0.0.1:%d", 20000+i))
		require.NoError(t, err)
	}

	impl.proxyMu.Lock()
	cacheSize := len(impl.proxyClients)
	impl.proxyMu.Unlock()

	require.LessOrEqual(t, cacheSize, openAIWSProxyClientCacheMaxEntries, "代理客户端缓存应受容量上限约束")
}

func TestCoderOpenAIWSClientDialer_ProxyClientCacheIdleTTL(t *testing.T) {
	dialer := newDefaultOpenAIWSClientDialer()
	impl, ok := dialer.(*coderOpenAIWSClientDialer)
	require.True(t, ok)

	oldProxy := "http://127.0.0.1:28080"
	_, err := impl.proxyHTTPClient(oldProxy)
	require.NoError(t, err)

	impl.proxyMu.Lock()
	oldEntry := impl.proxyClients[oldProxy]
	require.NotNil(t, oldEntry)
	oldEntry.lastUsedUnixNano = time.Now().Add(-openAIWSProxyClientCacheIdleTTL - time.Minute).UnixNano()
	impl.proxyMu.Unlock()

	// 触发一次新的代理获取，驱动 TTL 清理。
	_, err = impl.proxyHTTPClient("http://127.0.0.1:28081")
	require.NoError(t, err)

	impl.proxyMu.Lock()
	_, exists := impl.proxyClients[oldProxy]
	impl.proxyMu.Unlock()

	require.False(t, exists, "超过空闲 TTL 的代理客户端应被回收")
}

func TestCoderOpenAIWSClientDialer_ProxyTransportTLSHandshakeTimeout(t *testing.T) {
	dialer := newDefaultOpenAIWSClientDialer()
	impl, ok := dialer.(*coderOpenAIWSClientDialer)
	require.True(t, ok)

	client, err := impl.proxyHTTPClient("http://127.0.0.1:38080")
	require.NoError(t, err)
	require.NotNil(t, client)

	transport, ok := client.Transport.(*http.Transport)
	require.True(t, ok)
	require.NotNil(t, transport)
	require.Equal(t, 10*time.Second, transport.TLSHandshakeTimeout)
}

func TestCoderOpenAIWSClientConn_DoesNotSupportIdlePingWithoutReader(t *testing.T) {
	require.False(t, (&coderOpenAIWSClientConn{}).SupportsIdlePingWithoutReader())
}

func TestCoderOpenAIWSClientDialer_WSSUsesRustlsUTLSClientHello(t *testing.T) {
	var (
		mu       sync.Mutex
		captured *tls.ClientHelloInfo
	)

	certSrv := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	certs := certSrv.TLS.Certificates
	leafCert := certSrv.Certificate()
	certSrv.Close()

	serverTLS := &tls.Config{
		Certificates: certs,
		NextProtos:   []string{"h2", "http/1.1"},
	}

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		wsConn, err := coderws.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = wsConn.CloseNow() }()

		msgType, payload, err := wsConn.Read(r.Context())
		if err != nil {
			return
		}
		_ = wsConn.Write(r.Context(), msgType, payload)
	}))
	srv.EnableHTTP2 = true
	srv.TLS = &tls.Config{
		Certificates: certs,
		NextProtos:   []string{"h2", "http/1.1"},
		GetConfigForClient: func(chi *tls.ClientHelloInfo) (*tls.Config, error) {
			mu.Lock()
			copied := *chi
			copied.CipherSuites = append([]uint16(nil), chi.CipherSuites...)
			copied.SupportedProtos = append([]string(nil), chi.SupportedProtos...)
			captured = &copied
			mu.Unlock()
			return serverTLS, nil
		},
	}
	srv.StartTLS()
	defer srv.Close()

	certPool := x509.NewCertPool()
	certPool.AddCert(leafCert)

	profile := tlsfingerprint.CodexWSRustlsProfile()
	profile.RootCAs = certPool

	dialer := &coderOpenAIWSClientDialer{
		proxyClients: make(map[string]*openAIWSProxyClientEntry),
		tlsProfile:   profile,
	}

	wssURL := "wss://" + strings.TrimPrefix(srv.URL, "https://")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	conn, status, _, err := dialer.Dial(ctx, wssURL, http.Header{"User-Agent": {"codex_cli_rs/0.146.0"}}, "")
	require.NoError(t, err)
	require.Zero(t, status)
	defer func() { _ = conn.Close() }()

	require.NoError(t, conn.WriteJSON(ctx, map[string]string{"type": "ping"}))
	got, err := conn.ReadMessage(ctx)
	require.NoError(t, err)
	require.JSONEq(t, `{"type":"ping"}`, string(got))

	mu.Lock()
	hello := captured
	mu.Unlock()
	require.NotNil(t, hello, "server should have observed TLS ClientHello")
	require.Equal(t, []string{"http/1.1"}, hello.SupportedProtos, "WS handshake must advertise http/1.1 ALPN only")
	require.Equal(t, tlsfingerprint.CodexWSRustlsProfile().CipherSuites, hello.CipherSuites, "WS handshake must use rustls cipher suites")
}

func TestCoderOpenAIWSClientDialer_PlainWSUntouched(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		wsConn, err := coderws.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = wsConn.CloseNow() }()
		msgType, payload, err := wsConn.Read(r.Context())
		if err != nil {
			return
		}
		_ = wsConn.Write(r.Context(), msgType, payload)
	}))
	defer srv.Close()

	dialer := newDefaultOpenAIWSClientDialer()
	wsURL := "ws://" + strings.TrimPrefix(srv.URL, "http://")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	conn, _, _, err := dialer.Dial(ctx, wsURL, nil, "")
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()

	require.NoError(t, conn.WriteJSON(ctx, map[string]string{"hello": "ws"}))
	got, err := conn.ReadMessage(ctx)
	require.NoError(t, err)
	require.JSONEq(t, `{"hello":"ws"}`, string(got))
}

func TestCoderOpenAIWSClientDialer_ProxyTransportsConfigureUTLS(t *testing.T) {
	impl, ok := newDefaultOpenAIWSClientDialer().(*coderOpenAIWSClientDialer)
	require.True(t, ok)

	for _, proxyURL := range []string{
		"http://127.0.0.1:38081",
		"socks5://127.0.0.1:38082",
		"socks5h://127.0.0.1:38083",
	} {
		client, err := impl.proxyHTTPClient(proxyURL)
		require.NoError(t, err, proxyURL)
		tr, ok := client.Transport.(*http.Transport)
		require.True(t, ok, proxyURL)
		require.NotNil(t, tr.DialTLSContext, "proxy %s should configure uTLS DialTLSContext", proxyURL)
		require.False(t, tr.ForceAttemptHTTP2, "WS transport must stay HTTP/1.1")
		require.NotNil(t, tr.Proxy)

		httpsReq := &http.Request{URL: &url.URL{Scheme: "https", Host: "chatgpt.com"}}
		resolvedHTTPS, err := tr.Proxy(httpsReq)
		require.NoError(t, err)
		require.Nil(t, resolvedHTTPS, "https/wss must return nil proxy so net/http.Transport calls DialTLSContext")

		httpReq := &http.Request{URL: &url.URL{Scheme: "http", Host: "example.com"}}
		resolvedHTTP, err := tr.Proxy(httpReq)
		require.NoError(t, err)
		require.NotNil(t, resolvedHTTP, "plain http/ws must still route through proxy")
		require.Equal(t, proxyURL, resolvedHTTP.String())
	}

	// HTTPS proxy now uses HTTPSProxyDialer (outer TLS + CONNECT + inner uTLS).
	httpsProxyClient, err := impl.proxyHTTPClient("https://127.0.0.1:38443")
	require.NoError(t, err)
	httpsTr, ok := httpsProxyClient.Transport.(*http.Transport)
	require.True(t, ok)
	require.NotNil(t, httpsTr.Proxy)
	require.NotNil(t, httpsTr.DialTLSContext)
	resolvedHTTPS, err := httpsTr.Proxy(&http.Request{URL: &url.URL{Scheme: "https", Host: "chatgpt.com"}})
	require.NoError(t, err)
	require.Nil(t, resolvedHTTPS)
	resolvedHTTP, err := httpsTr.Proxy(&http.Request{URL: &url.URL{Scheme: "http", Host: "example.com"}})
	require.NoError(t, err)
	require.Equal(t, "https://127.0.0.1:38443", resolvedHTTP.String())
}

func TestCoderOpenAIWSClientDialer_ProxiedWSSUsesRustlsUTLSThroughHTTPConnectProxy(t *testing.T) {
	var (
		mu           sync.Mutex
		captured     *tls.ClientHelloInfo
		connectCalls atomic.Int32
	)

	certSrv := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	certs := certSrv.TLS.Certificates
	leafCert := certSrv.Certificate()
	certSrv.Close()

	serverTLS := &tls.Config{
		Certificates: certs,
		NextProtos:   []string{"h2", "http/1.1"},
	}

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		wsConn, err := coderws.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = wsConn.CloseNow() }()

		msgType, payload, err := wsConn.Read(r.Context())
		if err != nil {
			return
		}
		_ = wsConn.Write(r.Context(), msgType, payload)
	}))
	srv.EnableHTTP2 = true
	srv.TLS = &tls.Config{
		Certificates: certs,
		NextProtos:   []string{"h2", "http/1.1"},
		GetConfigForClient: func(chi *tls.ClientHelloInfo) (*tls.Config, error) {
			mu.Lock()
			copied := *chi
			copied.CipherSuites = append([]uint16(nil), chi.CipherSuites...)
			copied.SupportedProtos = append([]string(nil), chi.SupportedProtos...)
			captured = &copied
			mu.Unlock()
			return serverTLS, nil
		},
	}
	srv.StartTLS()
	defer srv.Close()

	// Start a minimal local HTTP CONNECT proxy.
	proxyListener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = proxyListener.Close() }()

	go func() {
		for {
			clientConn, acceptErr := proxyListener.Accept()
			if acceptErr != nil {
				return
			}
			go func(c net.Conn) {
				defer func() { _ = c.Close() }()
				br := bufio.NewReader(c)
				req, readErr := http.ReadRequest(br)
				if readErr != nil || req.Method != http.MethodConnect {
					return
				}
				connectCalls.Add(1)
				upstreamConn, dialErr := net.DialTimeout("tcp", req.Host, 3*time.Second)
				if dialErr != nil {
					_, _ = io.WriteString(c, "HTTP/1.1 502 Bad Gateway\r\n\r\n")
					return
				}
				defer func() { _ = upstreamConn.Close() }()
				_, _ = io.WriteString(c, "HTTP/1.1 200 Connection Established\r\n\r\n")
				done := make(chan struct{}, 2)
				go func() { _, _ = io.Copy(upstreamConn, br); done <- struct{}{} }()
				go func() { _, _ = io.Copy(c, upstreamConn); done <- struct{}{} }()
				<-done
			}(clientConn)
		}
	}()

	certPool := x509.NewCertPool()
	certPool.AddCert(leafCert)

	profile := tlsfingerprint.CodexWSRustlsProfile()
	profile.RootCAs = certPool

	dialer := &coderOpenAIWSClientDialer{
		proxyClients: make(map[string]*openAIWSProxyClientEntry),
		tlsProfile:   profile,
	}

	wssURL := "wss://" + strings.TrimPrefix(srv.URL, "https://")
	proxyURL := "http://" + proxyListener.Addr().String()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	conn, status, _, err := dialer.Dial(ctx, wssURL, http.Header{"User-Agent": {"codex_cli_rs/0.146.0"}}, proxyURL)
	require.NoError(t, err)
	require.Zero(t, status)
	defer func() { _ = conn.Close() }()

	require.NoError(t, conn.WriteJSON(ctx, map[string]string{"via": "proxy"}))
	got, err := conn.ReadMessage(ctx)
	require.NoError(t, err)
	require.JSONEq(t, `{"via":"proxy"}`, string(got))

	require.Equal(t, int32(1), connectCalls.Load(), "proxied wss:// must tunnel through the HTTP CONNECT proxy")
	mu.Lock()
	hello := captured
	mu.Unlock()
	require.NotNil(t, hello, "server should have observed TLS ClientHello")
	require.Equal(t, []string{"http/1.1"}, hello.SupportedProtos, "proxied WS handshake must advertise http/1.1 ALPN only")
	require.Equal(t, tlsfingerprint.CodexWSRustlsProfile().CipherSuites, hello.CipherSuites, "proxied WS handshake must use rustls cipher suites instead of stdlib crypto/tls")
}

func TestCoderOpenAIWSClientDialer_WSSHandshakeOmitsDeflateAndAcceptEncoding(t *testing.T) {
	var (
		mu      sync.Mutex
		headers http.Header
	)

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		headers = r.Header.Clone()
		mu.Unlock()
		wsConn, err := coderws.Accept(w, r, &coderws.AcceptOptions{
			CompressionMode: coderws.CompressionContextTakeover,
		})
		if err != nil {
			return
		}
		defer func() { _ = wsConn.CloseNow() }()
		msgType, payload, err := wsConn.Read(r.Context())
		if err != nil {
			return
		}
		_ = wsConn.Write(r.Context(), msgType, payload)
	}))
	defer srv.Close()

	certPool := x509.NewCertPool()
	certPool.AddCert(srv.Certificate())

	profile := tlsfingerprint.CodexWSRustlsProfile()
	profile.RootCAs = certPool

	dialer := &coderOpenAIWSClientDialer{
		proxyClients: make(map[string]*openAIWSProxyClientEntry),
		tlsProfile:   profile,
	}

	wssURL := "wss://" + strings.TrimPrefix(srv.URL, "https://")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	conn, _, _, err := dialer.Dial(ctx, wssURL, http.Header{"User-Agent": {"codex_cli_rs/0.146.0"}}, "")
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()

	require.NoError(t, conn.WriteJSON(ctx, map[string]string{"type": "ping"}))
	got, err := conn.ReadMessage(ctx)
	require.NoError(t, err)
	require.JSONEq(t, `{"type":"ping"}`, string(got))

	mu.Lock()
	captured := headers
	mu.Unlock()
	require.Empty(t, captured.Get("Sec-WebSocket-Extensions"), "Codex WS handshake must not advertise permessage-deflate")
	require.Empty(t, captured.Get("Accept-Encoding"), "WS GET Upgrade must not carry Go auto-injected Accept-Encoding: gzip")
}

func TestCoderOpenAIWSClientDialer_IsolatesTLSSessionCachePerAccount(t *testing.T) {
	impl, ok := newDefaultOpenAIWSClientDialer().(*coderOpenAIWSClientDialer)
	require.True(t, ok)

	// 1. Direct TLS clients are isolated per accountScope (separate DialTLSContext / LRUClientSessionCache).
	scopeA := openAIWSTLSAccountKey(withOpenAIWSDialAccountID(context.Background(), 101), nil)
	scopeB := openAIWSTLSAccountKey(withOpenAIWSDialAccountID(context.Background(), 202), nil)
	require.NotEmpty(t, scopeA)
	require.NotEqual(t, scopeA, scopeB)

	directA1, err := impl.directTLSHTTPClientForScope(scopeA)
	require.NoError(t, err)
	directA2, err := impl.directTLSHTTPClientForScope(scopeA)
	require.NoError(t, err)
	directB, err := impl.directTLSHTTPClientForScope(scopeB)
	require.NoError(t, err)
	require.Same(t, directA1, directA2, "same account should reuse its direct TLS client")
	require.NotSame(t, directA1, directB, "distinct accounts must not share direct TLS client / uTLS session cache")

	// 2. Proxied TLS clients are isolated per (accountScope, proxyURL).
	const sharedProxy = "http://127.0.0.1:38090"
	proxyA1, err := impl.proxyHTTPClientForScope(sharedProxy, scopeA)
	require.NoError(t, err)
	proxyA2, err := impl.proxyHTTPClientForScope(sharedProxy, scopeA)
	require.NoError(t, err)
	proxyB, err := impl.proxyHTTPClientForScope(sharedProxy, scopeB)
	require.NoError(t, err)
	require.Same(t, proxyA1, proxyA2, "same account + proxy should reuse its proxied TLS client")
	require.NotSame(t, proxyA1, proxyB, "distinct accounts sharing a proxy must not share uTLS session cache")

	// 3. Fallback scoping from headers combines chatgpt-account-id with hashed authorization
	// so distinct credentials sharing a workspace/account ID never share a TLS session cache.
	hdrSameWorkspaceA := http.Header{"Chatgpt-Account-Id": {"chatgpt-shared"}, "Authorization": {"Bearer token-a"}}
	hdrSameWorkspaceB := http.Header{"Chatgpt-Account-Id": {"chatgpt-shared"}, "Authorization": {"Bearer token-b"}}
	scopeWorkspaceA := openAIWSTLSAccountKey(context.Background(), hdrSameWorkspaceA)
	scopeWorkspaceB := openAIWSTLSAccountKey(context.Background(), hdrSameWorkspaceB)
	require.Contains(t, scopeWorkspaceA, "chatgpt:chatgpt-shared|auth:")
	require.NotEqual(t, scopeWorkspaceA, scopeWorkspaceB, "same chatgpt-account-id with distinct tokens must isolate TLS session cache")
	require.NotEqual(t,
		openAIWSTLSAccountKey(context.Background(), http.Header{"Authorization": {"Bearer token-1"}}),
		openAIWSTLSAccountKey(context.Background(), http.Header{"Authorization": {"Bearer token-2"}}),
	)
	require.Empty(t, openAIWSTLSAccountKey(context.Background(), nil))

	// 4. Empty accountScope (no identity at all) must NOT share a pooled client/session cache.
	unscopedDirect1, err := impl.directTLSHTTPClientForScope("")
	require.NoError(t, err)
	unscopedDirect2, err := impl.directTLSHTTPClientForScope("")
	require.NoError(t, err)
	require.NotSame(t, unscopedDirect1, unscopedDirect2, "unscoped direct dials must use ephemeral uncached clients")
	unscopedProxy1, err := impl.newEphemeralProxyHTTPClient(sharedProxy)
	require.NoError(t, err)
	unscopedProxy2, err := impl.newEphemeralProxyHTTPClient(sharedProxy)
	require.NoError(t, err)
	require.NotSame(t, unscopedProxy1, unscopedProxy2, "unscoped proxied dials must use ephemeral uncached clients")

	// 5. Direct client cache respects capacity limit (separate from TTL test).
	boundedDialer, ok := newDefaultOpenAIWSClientDialer().(*coderOpenAIWSClientDialer)
	require.True(t, ok)
	for i := 0; i < openAIWSProxyClientCacheMaxEntries+16; i++ {
		_, err := boundedDialer.directTLSHTTPClientForScope(fmt.Sprintf("acct:%d", i+1))
		require.NoError(t, err)
	}
	boundedDialer.directMu.Lock()
	require.LessOrEqual(t, len(boundedDialer.directTLSClients), openAIWSProxyClientCacheMaxEntries)
	boundedDialer.directMu.Unlock()

	// 6. Idle TTL expiry on cache HIT (well below max capacity) must recreate instead of resurrecting.
	ttlDialer, ok := newDefaultOpenAIWSClientDialer().(*coderOpenAIWSClientDialer)
	require.True(t, ok)
	directFirst, err := ttlDialer.directTLSHTTPClientForScope("acct:ttl-direct")
	require.NoError(t, err)
	ttlDialer.directMu.Lock()
	ttlDialer.directTLSClients["acct:ttl-direct"].lastUsedUnixNano = time.Now().Add(-openAIWSProxyClientCacheIdleTTL - time.Minute).UnixNano()
	ttlDialer.directMu.Unlock()
	directAfterExpiry, err := ttlDialer.directTLSHTTPClientForScope("acct:ttl-direct")
	require.NoError(t, err)
	require.NotSame(t, directFirst, directAfterExpiry, "expired direct TLS client must be evicted and recreated on cache hit")

	proxyFirst, err := ttlDialer.proxyHTTPClientForScope(sharedProxy, "acct:ttl-proxy")
	require.NoError(t, err)
	ttlDialer.proxyMu.Lock()
	ttlDialer.proxyClients["acct:ttl-proxy|"+sharedProxy].lastUsedUnixNano = time.Now().Add(-openAIWSProxyClientCacheIdleTTL - time.Minute).UnixNano()
	ttlDialer.proxyMu.Unlock()
	proxyAfterExpiry, err := ttlDialer.proxyHTTPClientForScope(sharedProxy, "acct:ttl-proxy")
	require.NoError(t, err)
	require.NotSame(t, proxyFirst, proxyAfterExpiry, "expired proxied TLS client must be evicted and recreated on cache hit")
}

func TestCoderOpenAIWSClientDialer_StandardTLSBypassesUTLSAndPreservesProxyAndCacheIsolation(t *testing.T) {
	var (
		mu           sync.Mutex
		captured     *tls.ClientHelloInfo
		connectCalls atomic.Int32
	)

	certSrv := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	certs := certSrv.TLS.Certificates
	leafCert := certSrv.Certificate()
	certSrv.Close()

	serverTLS := &tls.Config{
		Certificates: certs,
		MinVersion:   tls.VersionTLS13,
		MaxVersion:   tls.VersionTLS13,
		NextProtos:   []string{"h2", "http/1.1"},
	}

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		wsConn, err := coderws.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = wsConn.CloseNow() }()

		msgType, payload, err := wsConn.Read(r.Context())
		if err != nil {
			return
		}
		_ = wsConn.Write(r.Context(), msgType, payload)
	}))
	srv.EnableHTTP2 = true
	srv.TLS = &tls.Config{
		Certificates: certs,
		NextProtos:   []string{"h2", "http/1.1"},
		GetConfigForClient: func(chi *tls.ClientHelloInfo) (*tls.Config, error) {
			mu.Lock()
			copied := *chi
			copied.CipherSuites = append([]uint16(nil), chi.CipherSuites...)
			copied.SupportedProtos = append([]string(nil), chi.SupportedProtos...)
			captured = &copied
			mu.Unlock()
			return serverTLS, nil
		},
	}
	srv.StartTLS()
	defer srv.Close()

	proxyListener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = proxyListener.Close() }()

	go func() {
		for {
			clientConn, acceptErr := proxyListener.Accept()
			if acceptErr != nil {
				return
			}
			go func(c net.Conn) {
				defer func() { _ = c.Close() }()
				br := bufio.NewReader(c)
				req, readErr := http.ReadRequest(br)
				if readErr != nil || req.Method != http.MethodConnect {
					return
				}
				connectCalls.Add(1)
				upstreamConn, dialErr := net.DialTimeout("tcp", req.Host, 3*time.Second)
				if dialErr != nil {
					_, _ = io.WriteString(c, "HTTP/1.1 502 Bad Gateway\r\n\r\n")
					return
				}
				defer func() { _ = upstreamConn.Close() }()
				_, _ = io.WriteString(c, "HTTP/1.1 200 Connection Established\r\n\r\n")
				done := make(chan struct{}, 2)
				go func() { _, _ = io.Copy(upstreamConn, br); done <- struct{}{} }()
				go func() { _, _ = io.Copy(c, upstreamConn); done <- struct{}{} }()
				<-done
			}(clientConn)
		}
	}()

	certPool := x509.NewCertPool()
	certPool.AddCert(leafCert)

	profile := tlsfingerprint.CodexWSRustlsProfile()
	profile.RootCAs = certPool

	dialer := &coderOpenAIWSClientDialer{
		proxyClients:       make(map[string]*openAIWSProxyClientEntry),
		directTLSClients:   make(map[string]*openAIWSProxyClientEntry),
		tlsProfile:         profile,
		standardTLSRootCAs: certPool,
	}

	wssURL := "wss://" + strings.TrimPrefix(srv.URL, "https://")
	proxyURL := "http://" + proxyListener.Addr().String()
	baseCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	stdCtx := withOpenAIWSDialStandardTLS(withOpenAIWSDialAccountID(baseCtx, 303))

	// 1. Direct WSS with standard TLS must not use rustls uTLS fingerprint.
	connDirect, status, _, err := dialer.Dial(stdCtx, wssURL, nil, "")
	require.NoError(t, err)
	require.Zero(t, status)
	require.NoError(t, connDirect.WriteJSON(stdCtx, map[string]string{"mode": "std-direct"}))
	got, err := connDirect.ReadMessage(stdCtx)
	require.NoError(t, err)
	require.JSONEq(t, `{"mode":"std-direct"}`, string(got))
	_ = connDirect.Close()

	mu.Lock()
	directHello := captured
	captured = nil
	mu.Unlock()
	require.NotNil(t, directHello)
	require.NotContains(t, directHello.SupportedProtos, "h2", "standard TLS WS dial must not advertise h2 ALPN")
	require.NotEqual(t, tlsfingerprint.CodexWSRustlsProfile().CipherSuites, directHello.CipherSuites, "standard TLS direct dial must not use uTLS rustls cipher suites")

	// 2. Proxied WSS with standard TLS must still tunnel through proxy and avoid uTLS.
	connProxied, status, _, err := dialer.Dial(stdCtx, wssURL, nil, proxyURL)
	require.NoError(t, err)
	require.Zero(t, status)
	require.NoError(t, connProxied.WriteJSON(stdCtx, map[string]string{"mode": "std-proxy"}))
	got, err = connProxied.ReadMessage(stdCtx)
	require.NoError(t, err)
	require.JSONEq(t, `{"mode":"std-proxy"}`, string(got))
	_ = connProxied.Close()

	require.Equal(t, int32(1), connectCalls.Load(), "standard TLS proxied wss:// must still tunnel through proxy")
	mu.Lock()
	proxyHello := captured
	mu.Unlock()
	require.NotNil(t, proxyHello)
	require.NotContains(t, proxyHello.SupportedProtos, "h2", "standard TLS proxied WS dial must not advertise h2 ALPN")
	require.NotEqual(t, tlsfingerprint.CodexWSRustlsProfile().CipherSuites, proxyHello.CipherSuites, "standard TLS proxied dial must not use uTLS rustls cipher suites")

	// 3. Cache reuse & isolation: same scope reuses standard client; distinct scopes & uTLS stay isolated.
	uTLSDirect, err := dialer.directTLSHTTPClientForScope("acct:303")
	require.NoError(t, err)
	stdDirect1, err := dialer.standardDirectTLSHTTPClientForScope("acct:303")
	require.NoError(t, err)
	stdDirect2, err := dialer.standardDirectTLSHTTPClientForScope("acct:303")
	require.NoError(t, err)
	stdDirectOther, err := dialer.standardDirectTLSHTTPClientForScope("acct:399")
	require.NoError(t, err)
	require.Same(t, stdDirect1, stdDirect2)
	require.NotSame(t, stdDirect1, stdDirectOther)
	require.NotSame(t, uTLSDirect, stdDirect1)

	uTLSProxy, err := dialer.proxyHTTPClientForScope(proxyURL, "acct:303")
	require.NoError(t, err)
	stdProxy1, err := dialer.standardProxyHTTPClientForScope(proxyURL, "acct:303")
	require.NoError(t, err)
	stdProxy2, err := dialer.standardProxyHTTPClientForScope(proxyURL, "acct:303")
	require.NoError(t, err)
	stdProxyOther, err := dialer.standardProxyHTTPClientForScope(proxyURL, "acct:399")
	require.NoError(t, err)
	require.Same(t, stdProxy1, stdProxy2)
	require.NotSame(t, stdProxy1, stdProxyOther)
	require.NotSame(t, uTLSProxy, stdProxy1)

	// 4. Transport config check for http/https/socks5h standard proxy clients and direct Proxy: nil.
	trDirect, ok := stdDirect1.Transport.(*http.Transport)
	require.True(t, ok)
	require.Nil(t, trDirect.Proxy, "standard direct transport must disable environment proxies")
	require.NotNil(t, trDirect.DialContext, "standard direct transport must configure bounded DialContext")

	for _, rawProxy := range []string{"http://127.0.0.1:38081", "https://127.0.0.1:38443"} {
		stdHTTPProxyClient, proxyErr := dialer.standardProxyHTTPClientForScope(rawProxy, "acct:304")
		require.NoError(t, proxyErr, rawProxy)
		trHTTP, okHTTP := stdHTTPProxyClient.Transport.(*http.Transport)
		require.True(t, okHTTP)
		require.Nil(t, trHTTP.DialTLSContext)
		require.False(t, trHTTP.ForceAttemptHTTP2)
		require.NotNil(t, trHTTP.DialContext)
		require.NotNil(t, trHTTP.Proxy)
		resolved, resolveErr := trHTTP.Proxy(&http.Request{URL: &url.URL{Scheme: "https", Host: "cpr.example.com"}})
		require.NoError(t, resolveErr)
		require.NotNil(t, resolved)
		require.Equal(t, rawProxy, resolved.String())
	}

	stdSocksProxyClient, err := dialer.standardProxyHTTPClientForScope("socks5h://127.0.0.1:38082", "acct:304")
	require.NoError(t, err)
	trSocks, okSocks := stdSocksProxyClient.Transport.(*http.Transport)
	require.True(t, okSocks)
	require.Nil(t, trSocks.DialTLSContext)
	require.False(t, trSocks.ForceAttemptHTTP2)
	require.NotNil(t, trSocks.DialContext)

	// 5. Plain ws:// with standard TLS (CPR direct) must ignore HTTP_PROXY env var.
	plainSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		wsConn, acceptErr := coderws.Accept(w, r, nil)
		if acceptErr != nil {
			return
		}
		defer func() { _ = wsConn.CloseNow() }()
		msgType, payload, readErr := wsConn.Read(r.Context())
		if readErr != nil {
			return
		}
		_ = wsConn.Write(r.Context(), msgType, payload)
	}))
	defer plainSrv.Close()

	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("NO_PROXY", "")
	plainWSURL := "ws://" + strings.TrimPrefix(plainSrv.URL, "http://")
	plainConn, status, _, err := dialer.Dial(stdCtx, plainWSURL, nil, "")
	require.NoError(t, err, "standard TLS direct ws:// must ignore HTTP_PROXY environment variable")
	require.Zero(t, status)
	require.NoError(t, plainConn.WriteJSON(stdCtx, map[string]string{"mode": "std-plain-ws"}))
	got, err = plainConn.ReadMessage(stdCtx)
	require.NoError(t, err)
	require.JSONEq(t, `{"mode":"std-plain-ws"}`, string(got))
	_ = plainConn.Close()
}
