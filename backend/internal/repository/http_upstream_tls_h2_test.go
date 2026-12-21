package repository

import (
	"bufio"
	"bytes"
	"compress/flate"
	"compress/zlib"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"
)

func TestTLSUpstream_H2OverUTLS(t *testing.T) {
	var (
		mu             sync.Mutex
		observedProtos []string
		serverProtoMaj atomic.Int32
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
		serverProtoMaj.Store(int32(r.ProtoMajor))
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	}))
	srv.EnableHTTP2 = true
	srv.TLS = &tls.Config{
		Certificates: certs,
		NextProtos:   []string{"h2", "http/1.1"},
		GetConfigForClient: func(chi *tls.ClientHelloInfo) (*tls.Config, error) {
			mu.Lock()
			observedProtos = append([]string(nil), chi.SupportedProtos...)
			mu.Unlock()
			return serverTLS, nil
		},
	}
	srv.StartTLS()
	defer srv.Close()

	certPool := x509.NewCertPool()
	certPool.AddCert(leafCert)

	profile := tlsfingerprint.CodexRustlsProfile()
	profile.RootCAs = certPool

	upstream := NewHTTPUpstream(nil)
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, srv.URL+"/v1/responses", strings.NewReader(`{"ok":true}`))
	require.NoError(t, err)

	resp, err := upstream.DoWithTLS(req, "", 101, 2, profile)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, `{"ok":true}`, string(body))
	require.Equal(t, 2, resp.ProtoMajor, "CodexRustlsProfile should negotiate HTTP/2 over uTLS")
	require.Equal(t, int32(2), serverProtoMaj.Load(), "server should observe HTTP/2")

	mu.Lock()
	protos := observedProtos
	mu.Unlock()
	require.Equal(t, []string{"h2", "http/1.1"}, protos)
}

func TestTLSUpstream_H2FallsBackToHTTP1OnNonH2Server(t *testing.T) {
	var (
		serverProtoMaj atomic.Int32
		requestCount   atomic.Int32
		tlsHandshakes  atomic.Int32
	)

	certSrv := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	certs := certSrv.TLS.Certificates
	leafCert := certSrv.Certificate()
	certSrv.Close()

	serverTLS := &tls.Config{
		Certificates: certs,
		NextProtos:   []string{"http/1.1"},
	}

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestCount.Add(1)
		serverProtoMaj.Store(int32(r.ProtoMajor))
		body, _ := io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
	}))
	srv.EnableHTTP2 = false
	srv.TLS = &tls.Config{
		Certificates: certs,
		NextProtos:   []string{"http/1.1"},
		GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) {
			tlsHandshakes.Add(1)
			return serverTLS, nil
		},
	}
	srv.StartTLS()
	defer srv.Close()

	certPool := x509.NewCertPool()
	certPool.AddCert(leafCert)

	profile := tlsfingerprint.CodexRustlsProfile()
	profile.RootCAs = certPool

	upstream := NewHTTPUpstream(nil)
	svc, ok := upstream.(*httpUpstreamService)
	require.True(t, ok)

	// Use a non-rewindable body (GetBody == nil) to verify fallback preserves unread body bytes.
	payload1 := `{"step":1,"streaming_body":true}`
	req1, err := http.NewRequestWithContext(context.Background(), http.MethodPost, srv.URL+"/fallback", io.NopCloser(strings.NewReader(payload1)))
	require.NoError(t, err)
	req1.ContentLength = int64(len(payload1))
	req1.GetBody = nil

	resp1, err := upstream.DoWithTLS(req1, "", 202, 2, profile)
	require.NoError(t, err)
	body1, err := io.ReadAll(resp1.Body)
	require.NoError(t, err)
	require.NoError(t, resp1.Body.Close())

	require.Equal(t, http.StatusOK, resp1.StatusCode)
	require.Equal(t, 1, resp1.ProtoMajor, "non-h2 server should fall back cleanly to HTTP/1.1")
	require.Equal(t, int32(1), serverProtoMaj.Load())
	require.Equal(t, payload1, string(body1))

	// First request did 1 rejected H2 handshake + 1 H1 handshake = 2 handshakes.
	handshakesAfterFirst := tlsHandshakes.Load()
	require.Equal(t, int32(2), handshakesAfterFirst)

	// Second request should hit the cached H1 fallback host and reuse the H1 keep-alive connection.
	payload2 := `{"step":2}`
	req2, err := http.NewRequestWithContext(context.Background(), http.MethodPost, srv.URL+"/fallback", strings.NewReader(payload2))
	require.NoError(t, err)
	resp2, err := upstream.DoWithTLS(req2, "", 202, 2, profile)
	require.NoError(t, err)
	body2, err := io.ReadAll(resp2.Body)
	require.NoError(t, err)
	require.NoError(t, resp2.Body.Close())

	require.Equal(t, payload2, string(body2))
	require.Equal(t, int32(2), requestCount.Load())
	require.Equal(t, handshakesAfterFirst, tlsHandshakes.Load(), "cached H1 fallback host should not repeat rejected H2 dials")

	// Evicting the cached client should invoke CloseIdleConnections on the H2/H1 wrapper cleanly.
	svc.mu.Lock()
	for key, entry := range svc.clients {
		_, isWrapper := entry.client.Transport.(*tlsFingerprintH2RoundTripper)
		require.True(t, isWrapper)
		svc.removeClientLocked(key, entry)
	}
	svc.mu.Unlock()
}

func TestTLSUpstream_ProfileCacheKeyIsolation(t *testing.T) {
	svc, ok := NewHTTPUpstream(nil).(*httpUpstreamService)
	require.True(t, ok)

	codexH2 := tlsfingerprint.CodexRustlsProfile()
	codexWS := tlsfingerprint.CodexWSRustlsProfile()
	nodeJS := tlsfingerprint.NodeJSDefaultProfile()

	entryH2, err := svc.getClientEntryWithTLS("", 77, 2, codexH2, service.HTTPUpstreamProfileOpenAI, false, false)
	require.NoError(t, err)
	entryWS, err := svc.getClientEntryWithTLS("", 77, 2, codexWS, service.HTTPUpstreamProfileOpenAI, false, false)
	require.NoError(t, err)
	entryNode, err := svc.getClientEntryWithTLS("", 77, 2, nodeJS, service.HTTPUpstreamProfileOpenAI, false, false)
	require.NoError(t, err)

	require.NotSame(t, entryH2, entryWS, "different TLS profiles must not collide in client cache")
	require.NotSame(t, entryH2, entryNode, "different TLS profiles must not collide in client cache")
	require.NotSame(t, entryWS, entryNode, "different TLS profiles must not collide in client cache")

	_, isH2Wrapper := entryH2.client.Transport.(*tlsFingerprintH2RoundTripper)
	require.True(t, isH2Wrapper, "H2-capable profile should use tlsFingerprintH2RoundTripper")
	_, isWSHTTP1 := entryWS.client.Transport.(*http.Transport)
	require.True(t, isWSHTTP1, "HTTP/1.1-only WS profile should keep *http.Transport")
	_, isNodeHTTP1 := entryNode.client.Transport.(*http.Transport)
	require.True(t, isNodeHTTP1, "HTTP/1.1-only Node.js profile should keep *http.Transport")

	// Same profile should hit cache and return the same entry.
	entryH2Again, err := svc.getClientEntryWithTLS("", 77, 2, tlsfingerprint.CodexRustlsProfile(), service.HTTPUpstreamProfileOpenAI, false, false)
	require.NoError(t, err)
	require.Same(t, entryH2, entryH2Again)

	// Editing profile spec fields (e.g. CipherSuites) without renaming must invalidate the cache key.
	edited := tlsfingerprint.CodexRustlsProfile()
	edited.CipherSuites = []uint16{0x1301, 0x1302}
	require.NotEqual(t, buildTLSProfileCacheKey(codexH2), buildTLSProfileCacheKey(edited))
	entryEdited, err := svc.getClientEntryWithTLS("", 77, 2, edited, service.HTTPUpstreamProfileOpenAI, false, false)
	require.NoError(t, err)
	require.NotSame(t, entryH2, entryEdited)

	// Proxy credential redaction helper must never leak passwords.
	redacted := redactProxyURLForLog("http://user:supersecret@127.0.0.1:8080")
	require.NotContains(t, redacted, "supersecret")
	require.Contains(t, redacted, "127.0.0.1:8080")
}

func TestTLSUpstream_H2ResponseHeaderTimeoutAndStreamingBody(t *testing.T) {
	certSrv := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	certs := certSrv.TLS.Certificates
	leafCert := certSrv.Certificate()
	certSrv.Close()

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/stall-headers":
			select {
			case <-r.Context().Done():
			case <-time.After(2 * time.Second):
			}
		case "/stream-body":
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "chunk1-")
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			time.Sleep(150 * time.Millisecond)
			_, _ = io.WriteString(w, "chunk2")
		}
	}))
	srv.EnableHTTP2 = true
	srv.TLS = &tls.Config{
		Certificates: certs,
		NextProtos:   []string{"h2", "http/1.1"},
	}
	srv.StartTLS()
	defer srv.Close()

	certPool := x509.NewCertPool()
	certPool.AddCert(leafCert)
	profile := tlsfingerprint.CodexRustlsProfile()
	profile.RootCAs = certPool

	rt, err := buildUpstreamTransportWithTLSFingerprint(poolSettings{
		maxIdleConns:          4,
		maxIdleConnsPerHost:   4,
		idleConnTimeout:       45 * time.Second,
		responseHeaderTimeout: 80 * time.Millisecond,
	}, nil, profile)
	require.NoError(t, err)
	h2rt, ok := rt.(*tlsFingerprintH2RoundTripper)
	require.True(t, ok)
	//nolint:staticcheck // SA1019: verifies IdleConnTimeout on custom uTLS x/net/http2.Transport
	require.Equal(t, 45*time.Second, h2rt.h2.IdleConnTimeout)
	defer h2rt.CloseIdleConnections()

	// Stalled headers must time out promptly with DeadlineExceeded.
	stallReq, err := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL+"/stall-headers", nil)
	require.NoError(t, err)
	_, err = h2rt.RoundTrip(stallReq)
	require.Error(t, err)
	require.True(t, errors.Is(err, context.DeadlineExceeded), "expected DeadlineExceeded, got %v", err)

	// Streaming body after headers arrive must NOT be aborted by responseHeaderTimeout.
	streamReq, err := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL+"/stream-body", nil)
	require.NoError(t, err)
	resp, err := h2rt.RoundTrip(streamReq)
	require.NoError(t, err)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, 2, resp.ProtoMajor)
	require.Equal(t, "chunk1-chunk2", string(body))
}

func TestTLSUpstream_OpenAIHTTP2KillSwitchAndProxyFallback(t *testing.T) {
	// 1. Kill switch: OpenAIHTTP2.Enabled=false forces HTTP/1.1 even for H2 profile.
	disabledCfg := &config.Config{
		Gateway: config.GatewayConfig{
			OpenAIHTTP2: config.GatewayOpenAIHTTP2Config{Enabled: false},
		},
	}
	disabledSvc, ok := NewHTTPUpstream(disabledCfg).(*httpUpstreamService)
	require.True(t, ok)
	entryDisabled, err := disabledSvc.getClientEntryWithTLS("", 1, 1, tlsfingerprint.CodexRustlsProfile(), service.HTTPUpstreamProfileOpenAI, false, false)
	require.NoError(t, err)
	require.Equal(t, upstreamProtocolModeOpenAIH1, entryDisabled.protocolMode)
	_, isH1 := entryDisabled.client.Transport.(*http.Transport)
	require.True(t, isH1, "OpenAI HTTP/2 kill switch must downgrade TLS profile to HTTP/1.1 transport")

	// 2. Proxy H2 -> H1 fallback activates after compatibility errors reach threshold.
	enabledCfg := &config.Config{
		Gateway: config.GatewayConfig{
			OpenAIHTTP2: config.GatewayOpenAIHTTP2Config{
				Enabled:                   true,
				AllowProxyFallbackToHTTP1: true,
				FallbackErrorThreshold:    2,
				FallbackWindowSeconds:     60,
				FallbackTTLSeconds:        600,
			},
		},
	}
	enabledSvc, ok := NewHTTPUpstream(enabledCfg).(*httpUpstreamService)
	require.True(t, ok)
	proxyRaw := "http://127.0.0.1:18888"

	entryH2, err := enabledSvc.getClientEntryWithTLS(proxyRaw, 1, 1, tlsfingerprint.CodexRustlsProfile(), service.HTTPUpstreamProfileOpenAI, false, false)
	require.NoError(t, err)
	require.Equal(t, upstreamProtocolModeOpenAIH2, entryH2.protocolMode)
	_, isH2 := entryH2.client.Transport.(*tlsFingerprintH2RoundTripper)
	require.True(t, isH2)

	enabledSvc.recordOpenAIHTTP2Failure(service.HTTPUpstreamProfileOpenAI, entryH2.protocolMode, entryH2.proxyKey, errors.New("http2: server sent GOAWAY"))
	enabledSvc.recordOpenAIHTTP2Failure(service.HTTPUpstreamProfileOpenAI, entryH2.protocolMode, entryH2.proxyKey, errors.New("http2: stream error: REFUSED_STREAM"))

	entryFallback, err := enabledSvc.getClientEntryWithTLS(proxyRaw, 1, 1, tlsfingerprint.CodexRustlsProfile(), service.HTTPUpstreamProfileOpenAI, false, false)
	require.NoError(t, err)
	require.Equal(t, upstreamProtocolModeOpenAIH1Fallback, entryFallback.protocolMode)
	require.NotSame(t, entryH2, entryFallback)
	_, isFallbackH1 := entryFallback.client.Transport.(*http.Transport)
	require.True(t, isFallbackH1, "active OpenAI H2 proxy fallback must downgrade TLS transport to HTTP/1.1")
}

func TestTLSUpstream_ProxiedTransportPreservesProxyForPlainHTTPRedirect(t *testing.T) {
	for _, rawProxy := range []string{"http://127.0.0.1:8080", "socks5h://127.0.0.1:1080"} {
		parsed, err := url.Parse(rawProxy)
		require.NoError(t, err)
		tr, err := buildHTTP1TLSFingerprintTransport(poolSettings{}, parsed, tlsfingerprint.NodeJSDefaultProfile())
		require.NoError(t, err)
		require.NotNil(t, tr.DialTLSContext)
		require.NotNil(t, tr.Proxy)

		httpsResolved, err := tr.Proxy(&http.Request{URL: &url.URL{Scheme: "https", Host: "chatgpt.com"}})
		require.NoError(t, err)
		require.Nil(t, httpsResolved, "https must return nil proxy so DialTLSContext runs")

		httpResolved, err := tr.Proxy(&http.Request{URL: &url.URL{Scheme: "http", Host: "redirect.example"}})
		require.NoError(t, err)
		require.NotNil(t, httpResolved, "https->http redirect must still route through configured proxy")
		require.Equal(t, rawProxy, httpResolved.String())
	}
}

func TestTLSUpstream_H2WireFingerprintMatchesCodexAndNotGoDefault(t *testing.T) {
	certSrv := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	certs := certSrv.TLS.Certificates
	leafCert := certSrv.Certificate()
	certSrv.Close()

	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
		Certificates: certs,
		NextProtos:   []string{"h2"},
	})
	require.NoError(t, err)
	defer func() { _ = ln.Close() }()

	type h2WireCapture struct {
		settings     []http2.Setting
		connFlow     uint32
		pseudoOrders []string
		headerNames  []string
	}
	captureCh := make(chan h2WireCapture, 1)
	doneCh := make(chan struct{})
	defer close(doneCh)

	go func() {
		conn, acceptErr := ln.Accept()
		if acceptErr != nil {
			return
		}
		defer func() { _ = conn.Close() }()

		br := bufio.NewReader(conn)
		preface := make([]byte, len(http2.ClientPreface))
		if _, readErr := io.ReadFull(br, preface); readErr != nil || string(preface) != http2.ClientPreface {
			return
		}

		fr := http2.NewFramer(conn, br)
		dec := hpack.NewDecoder(4096, nil)
		var capData h2WireCapture
		// Send server SETTINGS immediately so client proceeds smoothly.
		_ = fr.WriteSettings()

		for {
			f, fErr := fr.ReadFrame()
			if fErr != nil {
				break
			}
			switch frame := f.(type) {
			case *http2.SettingsFrame:
				if !frame.IsAck() {
					_ = frame.ForeachSetting(func(s http2.Setting) error {
						capData.settings = append(capData.settings, s)
						return nil
					})
					_ = fr.WriteSettingsAck()
				}
			case *http2.WindowUpdateFrame:
				if frame.StreamID == 0 && capData.connFlow == 0 {
					capData.connFlow = frame.Increment
				}
			case *http2.HeadersFrame:
				fields, decErr := dec.DecodeFull(frame.HeaderBlockFragment())
				if decErr == nil {
					for _, hf := range fields {
						if strings.HasPrefix(hf.Name, ":") {
							capData.pseudoOrders = append(capData.pseudoOrders, hf.Name)
						} else {
							capData.headerNames = append(capData.headerNames, hf.Name)
						}
					}
				}
				var hbuf bytes.Buffer
				enc := hpack.NewEncoder(&hbuf)
				_ = enc.WriteField(hpack.HeaderField{Name: ":status", Value: "200"})
				_ = fr.WriteHeaders(http2.HeadersFrameParam{
					StreamID:      frame.StreamID,
					BlockFragment: hbuf.Bytes(),
					EndHeaders:    true,
					EndStream:     true,
				})
				captureCh <- capData
				<-doneCh
				return
			}
		}
	}()

	certPool := x509.NewCertPool()
	certPool.AddCert(leafCert)
	profile := tlsfingerprint.CodexRustlsProfile()
	profile.RootCAs = certPool

	upstream := NewHTTPUpstream(nil)
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "https://"+ln.Addr().String()+"/v1/responses", strings.NewReader(`{"ok":true}`))
	require.NoError(t, err)
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Accept-Encoding", "gzip, br, zstd")
	req.Header.Set("Authorization", "Bearer test-token")
	req.Header.Set("ChatGPT-Account-ID", "acct-123")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Originator", "codex_cli_rs")
	req.Header.Set("Session_Id", "sess-123")
	req.Header.Set("User-Agent", "codex_cli_rs/0.177.3 (Linux)")
	req.Header.Set("Version", "0.177.3")
	req.Header.Set("X-Codex-Installation-Id", "inst-123")

	resp, err := upstream.DoWithTLS(req, "", 808, 2, profile)
	require.NoError(t, err)
	_ = resp.Body.Close()

	select {
	case got := <-captureCh:
		require.Equal(t, []http2.Setting{
			{ID: http2.SettingEnablePush, Val: 0},
			{ID: http2.SettingInitialWindowSize, Val: 2097152},
			{ID: http2.SettingMaxFrameSize, Val: 16384},
		}, got.settings, "HTTP/2 SETTINGS must match Codex/hyper profile rather than Go default")
		require.Equal(t, codexHTTP2ConnectionFlow, got.connFlow, "HTTP/2 stream-0 WINDOW_UPDATE must match Codex/hyper rather than Go default 1073741824")
		require.Equal(t, []string{":method", ":scheme", ":authority", ":path"}, got.pseudoOrders, "HTTP/2 pseudo-header order must match hyper/reqwest (m,s,a,p) rather than Go default (a,m,p,s)")
		require.Equal(t, []string{
			"originator",
			"version",
			"user-agent",
			"session_id",
			"chatgpt-account-id",
			"authorization",
			"accept",
			"content-type",
			"x-codex-installation-id",
			"accept-encoding",
			"content-length",
		}, got.headerNames, "HTTP/2 header order must match Codex/reqwest order rather than Go alphabetical order")
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for HTTP/2 wire frame capture")
	}
}

func TestTLSUpstream_CodexH2DisablesAggressiveIdlePing(t *testing.T) {
	codexRT, err := buildUpstreamTransportWithTLSFingerprint(poolSettings{
		idleConnTimeout: 90 * time.Second,
	}, nil, tlsfingerprint.CodexRustlsProfile())
	require.NoError(t, err)
	h2rt, ok := codexRT.(*tlsFingerprintH2RoundTripper)
	require.True(t, ok)
	defer h2rt.CloseIdleConnections()

	require.Equal(t, codexHTTP2HeaderOrder, h2rt.headerOrder)
	require.Equal(t, time.Duration(0), h2rt.h2ReadIdleTimeout, "Codex uTLS H2 must not emit periodic idle PING frames")
	require.GreaterOrEqual(t, openAIHTTP2ReadIdleTimeout, 60*time.Second, "plain OpenAI H2 idle PING cadence must be relaxed from 15s")

	// Non-Codex H2 profiles (e.g., Node.js/Claude) must retain their 15s keepalive cadence.
	nonCodexProfile := tlsfingerprint.NodeJSDefaultProfile()
	nonCodexProfile.ALPNProtocols = []string{"h2", "http/1.1"}
	nonCodexRT, err := buildUpstreamTransportWithTLSFingerprint(poolSettings{
		idleConnTimeout: 90 * time.Second,
	}, nil, nonCodexProfile)
	require.NoError(t, err)
	nonCodexH2, ok := nonCodexRT.(*tlsFingerprintH2RoundTripper)
	require.True(t, ok)
	defer nonCodexH2.CloseIdleConnections()

	require.Nil(t, nonCodexH2.headerOrder)
	require.Equal(t, 15*time.Second, nonCodexH2.h2ReadIdleTimeout, "non-Codex TLS H2 profiles must keep 15s ReadIdleTimeout unchanged")
}

func TestDecompressResponseBody_SupportsStandardZlibAndRawDeflate(t *testing.T) {
	payload := `{"id":"msg_deflate","content":[{"type":"text","text":"hello deflate world"}]}`

	t.Run("RFC 9110 zlib-wrapped deflate", func(t *testing.T) {
		var buf bytes.Buffer
		zw := zlib.NewWriter(&buf)
		_, err := zw.Write([]byte(payload))
		require.NoError(t, err)
		require.NoError(t, zw.Close())

		resp := &http.Response{
			Header: http.Header{
				"Content-Encoding": []string{"deflate"},
				"Content-Length":   []string{"123"},
			},
			Body: io.NopCloser(bytes.NewReader(buf.Bytes())),
		}
		decompressResponseBody(resp)
		got, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		require.Equal(t, payload, string(got))
		require.Empty(t, resp.Header.Get("Content-Encoding"))
	})

	t.Run("legacy raw RFC 1951 deflate", func(t *testing.T) {
		var buf bytes.Buffer
		fw, err := flate.NewWriter(&buf, flate.DefaultCompression)
		require.NoError(t, err)
		_, err = fw.Write([]byte(payload))
		require.NoError(t, err)
		require.NoError(t, fw.Close())

		resp := &http.Response{
			Header: http.Header{
				"Content-Encoding": []string{"deflate"},
			},
			Body: io.NopCloser(bytes.NewReader(buf.Bytes())),
		}
		decompressResponseBody(resp)
		got, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		require.Equal(t, payload, string(got))
		require.Empty(t, resp.Header.Get("Content-Encoding"))
	})

	t.Run("lazy non-blocking on streaming pipe", func(t *testing.T) {
		pr, pw := io.Pipe()
		resp := &http.Response{
			Header: http.Header{"Content-Encoding": []string{"deflate"}},
			Body:   pr,
		}
		done := make(chan struct{})
		go func() {
			decompressResponseBody(resp)
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(200 * time.Millisecond):
			t.Fatal("decompressResponseBody must not block reading deflate bytes before caller reads body")
		}

		go func() {
			zw := zlib.NewWriter(pw)
			_, _ = zw.Write([]byte(payload))
			_ = zw.Close()
			_ = pw.Close()
		}()
		got, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		require.Equal(t, payload, string(got))
	})

	t.Run("propagates initial transport error instead of EOF", func(t *testing.T) {
		wantErr := errors.New("connection reset by peer")
		pr, pw := io.Pipe()
		_ = pw.CloseWithError(wantErr)
		resp := &http.Response{
			Header: http.Header{"Content-Encoding": []string{"deflate"}},
			Body:   pr,
		}
		decompressResponseBody(resp)
		_, err := io.ReadAll(resp.Body)
		require.ErrorIs(t, err, wantErr)
		_ = resp.Body.Close()
	})
}
