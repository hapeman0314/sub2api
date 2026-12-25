package tlsfingerprint

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	utls "github.com/refraction-networking/utls"
)

func TestCodexRustlsProfile_ClientHelloSpec(t *testing.T) {
	profile := CodexRustlsProfile()
	if profile.Name != "Built-in Codex (rustls)" {
		t.Fatalf("unexpected profile name: %q", profile.Name)
	}
	if profile.EnableGREASE {
		t.Fatalf("expected EnableGREASE=false")
	}

	wantCiphers := []uint16{0x1302, 0x1301, 0x1303, 0xc02c, 0xc02b, 0xcca9, 0xc030, 0xc02f, 0xcca8, 0x00ff}
	if !reflect.DeepEqual(profile.CipherSuites, wantCiphers) {
		t.Fatalf("cipher suites mismatch:\ngot:  %#x\nwant: %#x", profile.CipherSuites, wantCiphers)
	}

	wantCurves := []uint16{uint16(utls.X25519MLKEM768), uint16(utls.X25519), uint16(utls.CurveP256), uint16(utls.CurveP384)}
	if !reflect.DeepEqual(profile.Curves, wantCurves) {
		t.Fatalf("curves mismatch: got %v, want %v", profile.Curves, wantCurves)
	}

	wantKeyShares := []uint16{uint16(utls.X25519MLKEM768)}
	if !reflect.DeepEqual(profile.KeyShareGroups, wantKeyShares) {
		t.Fatalf("key share groups mismatch: got %v, want %v", profile.KeyShareGroups, wantKeyShares)
	}

	wantALPN := []string{"h2", "http/1.1"}
	if !reflect.DeepEqual(profile.ALPNProtocols, wantALPN) {
		t.Fatalf("ALPN mismatch: got %v, want %v", profile.ALPNProtocols, wantALPN)
	}

	wantExtOrder := []uint16{43, 0, 11, 10, 13, 23, 16, 45, 35, 51}
	if !reflect.DeepEqual(profile.Extensions, wantExtOrder) {
		t.Fatalf("extensions mismatch: got %v, want %v", profile.Extensions, wantExtOrder)
	}

	var hasEd25519 bool
	for _, alg := range profile.SignatureAlgorithms {
		if alg == 0x0807 {
			hasEd25519 = true
		}
		if alg == 0x0201 || alg == 0x0203 {
			t.Fatalf("rustls signature algorithms must not include SHA-1 (0x%04x)", alg)
		}
	}
	if !hasEd25519 {
		t.Fatalf("rustls signature algorithms must include Ed25519 (0x0807)")
	}

	spec := buildClientHelloSpecFromProfile(profile)
	if !reflect.DeepEqual(spec.CipherSuites, wantCiphers) {
		t.Fatalf("spec cipher suites mismatch: got %#x, want %#x", spec.CipherSuites, wantCiphers)
	}
	if len(spec.Extensions) != len(wantExtOrder) {
		t.Fatalf("spec extension count: got %d, want %d", len(spec.Extensions), len(wantExtOrder))
	}

	// Verify exact rustls 0.23 extension ordering in the constructed ClientHelloSpec.
	extChecks := []func(utls.TLSExtension) bool{
		func(e utls.TLSExtension) bool {
			sv, ok := e.(*utls.SupportedVersionsExtension)
			return ok && reflect.DeepEqual(sv.Versions, []uint16{utls.VersionTLS13, utls.VersionTLS12})
		},
		func(e utls.TLSExtension) bool { _, ok := e.(*utls.SNIExtension); return ok },
		func(e utls.TLSExtension) bool { _, ok := e.(*utls.SupportedPointsExtension); return ok },
		func(e utls.TLSExtension) bool { _, ok := e.(*utls.SupportedCurvesExtension); return ok },
		func(e utls.TLSExtension) bool { _, ok := e.(*utls.SignatureAlgorithmsExtension); return ok },
		func(e utls.TLSExtension) bool { _, ok := e.(*utls.ExtendedMasterSecretExtension); return ok },
		func(e utls.TLSExtension) bool {
			alpn, ok := e.(*utls.ALPNExtension)
			return ok && reflect.DeepEqual(alpn.AlpnProtocols, wantALPN)
		},
		func(e utls.TLSExtension) bool { _, ok := e.(*utls.PSKKeyExchangeModesExtension); return ok },
		func(e utls.TLSExtension) bool { _, ok := e.(*utls.SessionTicketExtension); return ok },
		func(e utls.TLSExtension) bool {
			ks, ok := e.(*utls.KeyShareExtension)
			return ok && len(ks.KeyShares) == 1 && ks.KeyShares[0].Group == utls.X25519MLKEM768
		},
	}
	for i, check := range extChecks {
		if !check(spec.Extensions[i]) {
			t.Fatalf("extension[%d] (want ID %d) has unexpected type/value: %T", i, wantExtOrder[i], spec.Extensions[i])
		}
	}

	// Mutating returned profile slices must not affect future constructor calls.
	profile.CipherSuites[0] = 0x0000
	profile.ALPNProtocols[0] = "mutated"
	fresh := CodexRustlsProfile()
	if fresh.CipherSuites[0] != 0x1302 || fresh.ALPNProtocols[0] != "h2" {
		t.Fatalf("CodexRustlsProfile returned shared mutable slices")
	}
}

func TestCodexWSRustlsProfile_ClientHelloSpec(t *testing.T) {
	ws := CodexWSRustlsProfile()
	h2 := CodexRustlsProfile()

	if ws.Name != "Built-in Codex WS (rustls)" {
		t.Fatalf("unexpected WS profile name: %q", ws.Name)
	}
	if !reflect.DeepEqual(ws.ALPNProtocols, []string{"http/1.1"}) {
		t.Fatalf("unexpected WS ALPN: %v", ws.ALPNProtocols)
	}
	if !reflect.DeepEqual(ws.CipherSuites, h2.CipherSuites) {
		t.Fatalf("WS profile cipher suites differ from CodexRustlsProfile")
	}
	if !reflect.DeepEqual(ws.Curves, h2.Curves) {
		t.Fatalf("WS profile curves differ from CodexRustlsProfile")
	}
	if !reflect.DeepEqual(ws.SignatureAlgorithms, h2.SignatureAlgorithms) {
		t.Fatalf("WS profile signature algorithms differ from CodexRustlsProfile")
	}
	if !reflect.DeepEqual(ws.Extensions, h2.Extensions) {
		t.Fatalf("WS profile extension order differs from CodexRustlsProfile")
	}
}

func TestProfile_CloneWithHTTP1ALPN(t *testing.T) {
	if (*Profile)(nil).CloneWithHTTP1ALPN() != nil {
		t.Fatalf("expected nil clone for nil profile")
	}
	orig := CodexRustlsProfile()
	http1 := orig.CloneWithHTTP1ALPN()
	if !reflect.DeepEqual(http1.ALPNProtocols, []string{"http/1.1"}) {
		t.Fatalf("expected HTTP/1.1-only ALPN, got %v", http1.ALPNProtocols)
	}
	if !reflect.DeepEqual(orig.ALPNProtocols, []string{"h2", "http/1.1"}) {
		t.Fatalf("CloneWithHTTP1ALPN mutated original ALPN: %v", orig.ALPNProtocols)
	}
	http1.CipherSuites[0] = 0x0000
	if orig.CipherSuites[0] == 0x0000 {
		t.Fatalf("CloneWithHTTP1ALPN returned shared CipherSuites slice")
	}
}

func TestNodeJSDefaultProfile(t *testing.T) {
	p := NodeJSDefaultProfile()
	if p.Name != "Built-in Default (Node.js 24.x)" {
		t.Fatalf("unexpected Node.js profile name: %q", p.Name)
	}
	spec := buildClientHelloSpecFromProfile(p)
	if len(spec.CipherSuites) != len(defaultCipherSuites) {
		t.Fatalf("expected %d default cipher suites, got %d", len(defaultCipherSuites), len(spec.CipherSuites))
	}
}

func TestNewDialTLSContext_ProxyRoutingAndValidation(t *testing.T) {
	profile := CodexRustlsProfile()

	if dialer, err := NewDialTLSContext(profile, nil); err != nil || dialer == nil {
		t.Fatalf("direct dialer failed: dialerNil=%v err=%v", dialer == nil, err)
	}

	for _, raw := range []string{
		"http://127.0.0.1:8080",
		"https://127.0.0.1:8443",
		"socks5://127.0.0.1:1080",
		"socks5h://user:pass@127.0.0.1:1080",
	} {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatalf("parse %q: %v", raw, err)
		}
		if dialer, err := NewDialTLSContext(profile, u); err != nil || dialer == nil {
			t.Fatalf("proxy %q failed: dialerNil=%v err=%v", raw, dialer == nil, err)
		}
	}

	for _, raw := range []string{
		"ftp://127.0.0.1:21",
		"http://",
	} {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatalf("parse %q: %v", raw, err)
		}
		if dialer, err := NewDialTLSContext(profile, u); err == nil || dialer != nil {
			t.Fatalf("expected error for unsupported/invalid proxy %q, got dialerNil=%v err=%v", raw, dialer == nil, err)
		}
	}
}

func TestNewDialTLSContext_LocalTLSHandshakeCapturesRustlsClientHello(t *testing.T) {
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

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	srv.EnableHTTP2 = true
	srv.TLS = &tls.Config{
		Certificates: certs,
		NextProtos:   []string{"h2", "http/1.1"},
		GetConfigForClient: func(chi *tls.ClientHelloInfo) (*tls.Config, error) {
			mu.Lock()
			copied := *chi
			copied.CipherSuites = append([]uint16(nil), chi.CipherSuites...)
			copied.SupportedCurves = append([]tls.CurveID(nil), chi.SupportedCurves...)
			copied.SupportedProtos = append([]string(nil), chi.SupportedProtos...)
			copied.SignatureSchemes = append([]tls.SignatureScheme(nil), chi.SignatureSchemes...)
			captured = &copied
			mu.Unlock()
			return serverTLS, nil
		},
	}
	srv.StartTLS()
	defer srv.Close()

	certPool := x509.NewCertPool()
	certPool.AddCert(leafCert)

	parsedServerURL, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse server URL: %v", err)
	}

	// 1. CodexRustlsProfile negotiates h2 with rustls ClientHello.
	h2Profile := CodexRustlsProfile()
	h2Profile.RootCAs = certPool
	dialH2, err := NewDialTLSContext(h2Profile, nil)
	if err != nil {
		t.Fatalf("NewDialTLSContext(h2): %v", err)
	}
	conn, err := dialH2(context.Background(), "tcp", parsedServerURL.Host)
	if err != nil {
		t.Fatalf("dial h2 failed: %v", err)
	}
	if got := NegotiatedProtocol(conn); got != "h2" {
		_ = conn.Close()
		t.Fatalf("expected negotiated ALPN h2, got %q", got)
	}
	type stdTLSConn interface {
		ConnectionState() tls.ConnectionState
		Handshake() error
		HandshakeContext(context.Context) error
	}
	adapted, ok := conn.(stdTLSConn)
	if !ok {
		_ = conn.Close()
		t.Fatalf("expected returned conn %T to implement crypto/tls ConnectionState + Handshake/HandshakeContext", conn)
	}
	state := adapted.ConnectionState()
	//nolint:staticcheck // SA1019: verifies compatibility with x/net/http2 and imroc/req/v3 ALPN checks
	if !state.HandshakeComplete || state.NegotiatedProtocol != "h2" || !state.NegotiatedProtocolIsMutual {
		_ = conn.Close()
		t.Fatalf("unexpected adapted ConnectionState: %+v", state)
	}
	if state.Version == 0 || state.CipherSuite == 0 || len(state.PeerCertificates) == 0 {
		_ = conn.Close()
		t.Fatalf("expected populated TLS metadata in adapted ConnectionState: %+v", state)
	}
	if err := adapted.Handshake(); err != nil {
		_ = conn.Close()
		t.Fatalf("idempotent Handshake() failed: %v", err)
	}
	if err := adapted.HandshakeContext(context.Background()); err != nil {
		_ = conn.Close()
		t.Fatalf("idempotent HandshakeContext() failed: %v", err)
	}
	_ = conn.Close()

	mu.Lock()
	h2Hello := captured
	mu.Unlock()
	if h2Hello == nil {
		t.Fatalf("expected server to capture ClientHelloInfo")
	}
	if !reflect.DeepEqual(h2Hello.CipherSuites, codexRustlsCipherSuites) {
		t.Fatalf("server observed cipher suites %#x, want %#x", h2Hello.CipherSuites, codexRustlsCipherSuites)
	}
	if !reflect.DeepEqual(h2Hello.SupportedProtos, []string{"h2", "http/1.1"}) {
		t.Fatalf("server observed ALPN %v, want [h2 http/1.1]", h2Hello.SupportedProtos)
	}

	// 2. CodexWSRustlsProfile negotiates http/1.1 even against an H2-capable server.
	wsProfile := CodexWSRustlsProfile()
	wsProfile.RootCAs = certPool
	dialWS, err := NewDialTLSContext(wsProfile, nil)
	if err != nil {
		t.Fatalf("NewDialTLSContext(ws): %v", err)
	}
	wsConn, err := dialWS(context.Background(), "tcp", parsedServerURL.Host)
	if err != nil {
		t.Fatalf("dial ws failed: %v", err)
	}
	if got := NegotiatedProtocol(wsConn); got != "http/1.1" {
		_ = wsConn.Close()
		t.Fatalf("expected negotiated ALPN http/1.1, got %q", got)
	}
	_ = wsConn.Close()

	mu.Lock()
	wsHello := captured
	mu.Unlock()
	if !reflect.DeepEqual(wsHello.SupportedProtos, []string{"http/1.1"}) {
		t.Fatalf("server observed WS ALPN %v, want [http/1.1]", wsHello.SupportedProtos)
	}
}

func TestHTTPSProxyDialer_OuterTLSConnectAndInnerUTLS(t *testing.T) {
	// Start target TLS server capturing inner ClientHello.
	var (
		mu       sync.Mutex
		captured *tls.ClientHelloInfo
	)
	targetCertSrv := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	targetCerts := targetCertSrv.TLS.Certificates
	targetLeaf := targetCertSrv.Certificate()
	targetCertSrv.Close()

	targetTLS := &tls.Config{
		Certificates: targetCerts,
		NextProtos:   []string{"h2", "http/1.1"},
	}
	targetSrv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	targetSrv.EnableHTTP2 = true
	targetSrv.TLS = &tls.Config{
		Certificates: targetCerts,
		NextProtos:   []string{"h2", "http/1.1"},
		GetConfigForClient: func(chi *tls.ClientHelloInfo) (*tls.Config, error) {
			mu.Lock()
			copied := *chi
			copied.CipherSuites = append([]uint16(nil), chi.CipherSuites...)
			copied.SupportedCurves = append([]tls.CurveID(nil), chi.SupportedCurves...)
			copied.SupportedProtos = append([]string(nil), chi.SupportedProtos...)
			captured = &copied
			mu.Unlock()
			return targetTLS, nil
		},
	}
	targetSrv.StartTLS()
	defer targetSrv.Close()

	// Start local HTTPS CONNECT proxy server.
	proxyCertSrv := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	proxyCerts := proxyCertSrv.TLS.Certificates
	proxyLeaf := proxyCertSrv.Certificate()
	proxyCertSrv.Close()

	proxyLn, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: proxyCerts})
	if err != nil {
		t.Fatalf("listen https proxy: %v", err)
	}
	defer func() { _ = proxyLn.Close() }()

	go func() {
		for {
			c, acceptErr := proxyLn.Accept()
			if acceptErr != nil {
				return
			}
			go func(clientConn net.Conn) {
				defer func() { _ = clientConn.Close() }()
				br := bufio.NewReader(clientConn)
				req, readErr := http.ReadRequest(br)
				if readErr != nil || req.Method != http.MethodConnect {
					return
				}
				upConn, dialErr := net.Dial("tcp", req.Host)
				if dialErr != nil {
					_, _ = io.WriteString(clientConn, "HTTP/1.1 502 Bad Gateway\r\n\r\n")
					return
				}
				defer func() { _ = upConn.Close() }()
				_, _ = io.WriteString(clientConn, "HTTP/1.1 200 Connection Established\r\n\r\n")
				done := make(chan struct{}, 2)
				go func() { _, _ = io.Copy(upConn, br); done <- struct{}{} }()
				go func() { _, _ = io.Copy(clientConn, upConn); done <- struct{}{} }()
				<-done
			}(c)
		}
	}()

	targetRoots := x509.NewCertPool()
	targetRoots.AddCert(targetLeaf)
	proxyRoots := x509.NewCertPool()
	proxyRoots.AddCert(proxyLeaf)

	profile := CodexRustlsProfile()
	profile.RootCAs = targetRoots

	proxyURL, err := url.Parse("https://" + proxyLn.Addr().String())
	if err != nil {
		t.Fatalf("parse proxy url: %v", err)
	}
	dialer := NewHTTPSProxyDialer(profile, proxyURL)
	dialer.ProxyTLSConfig = &tls.Config{RootCAs: proxyRoots, ServerName: "127.0.0.1"}

	parsedTarget, err := url.Parse(targetSrv.URL)
	if err != nil {
		t.Fatalf("parse target url: %v", err)
	}

	conn, err := dialer.DialTLSContext(context.Background(), "tcp", parsedTarget.Host)
	if err != nil {
		t.Fatalf("HTTPSProxyDialer.DialTLSContext failed: %v", err)
	}
	defer func() { _ = conn.Close() }()

	if got := NegotiatedProtocol(conn); got != "h2" {
		t.Fatalf("expected inner ALPN h2 via HTTPS proxy, got %q", got)
	}
	mu.Lock()
	innerHello := captured
	mu.Unlock()
	if innerHello == nil {
		t.Fatalf("expected target to observe inner uTLS ClientHello")
	}
	if !reflect.DeepEqual(innerHello.CipherSuites, codexRustlsCipherSuites) {
		t.Fatalf("inner cipher suites mismatch: got %#x, want %#x", innerHello.CipherSuites, codexRustlsCipherSuites)
	}
	if len(innerHello.SupportedCurves) == 0 || innerHello.SupportedCurves[0] != tls.CurveID(utls.X25519MLKEM768) {
		t.Fatalf("expected inner TLS ClientHello to advertise X25519MLKEM768 first, got %v", innerHello.SupportedCurves)
	}
}

func TestDialTLSContext_TLS13RepeatedHandshakesWithSessionTicketsNoPanic(t *testing.T) {
	var (
		ticketsIssued      atomic.Int32
		serverResumedCount atomic.Int32
	)

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS != nil && r.TLS.DidResume {
			serverResumedCount.Add(1)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ok")
	}))
	var srvTLS *tls.Config
	srvTLS = &tls.Config{
		MinVersion:             tls.VersionTLS13,
		MaxVersion:             tls.VersionTLS13,
		SessionTicketsDisabled: false,
		NextProtos:             []string{"http/1.1"},
		WrapSession: func(cs tls.ConnectionState, ss *tls.SessionState) ([]byte, error) {
			ticketsIssued.Add(1)
			return srvTLS.EncryptTicket(cs, ss)
		},
	}
	srv.TLS = srvTLS
	srv.StartTLS()
	defer srv.Close()

	certPool := x509.NewCertPool()
	certPool.AddCert(srv.Certificate())

	// Local HTTP CONNECT proxy for testing HTTPProxyDialer repeated handshakes.
	httpProxyLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen http proxy: %v", err)
	}
	defer func() { _ = httpProxyLn.Close() }()
	go serveConnectProxy(httpProxyLn)

	// Local HTTPS CONNECT proxy for testing HTTPSProxyDialer repeated handshakes.
	proxyCertSrv := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	proxyCerts := proxyCertSrv.TLS.Certificates
	proxyLeaf := proxyCertSrv.Certificate()
	proxyCertSrv.Close()
	proxyRoots := x509.NewCertPool()
	proxyRoots.AddCert(proxyLeaf)

	httpsProxyLn, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: proxyCerts})
	if err != nil {
		t.Fatalf("listen https proxy: %v", err)
	}
	defer func() { _ = httpsProxyLn.Close() }()
	go serveConnectProxy(httpsProxyLn)

	// Local SOCKS5 proxy for testing SOCKS5ProxyDialer repeated handshakes.
	socks5ProxyLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen socks5 proxy: %v", err)
	}
	defer func() { _ = socks5ProxyLn.Close() }()
	go serveMinimalSOCKS5Proxy(socks5ProxyLn)

	httpProxyURL, _ := url.Parse("http://" + httpProxyLn.Addr().String())
	httpsProxyURL, _ := url.Parse("https://" + httpsProxyLn.Addr().String())
	socks5ProxyURL, _ := url.Parse("socks5://" + socks5ProxyLn.Addr().String())
	socks5hProxyURL, _ := url.Parse("socks5h://" + socks5ProxyLn.Addr().String())

	cases := []struct {
		name    string
		dialTLS func(ctx context.Context, network, addr string) (net.Conn, error)
	}{
		{
			name: "direct_codex_rustls",
			dialTLS: func() func(context.Context, string, string) (net.Conn, error) {
				p := CodexRustlsProfile()
				p.RootCAs = certPool
				d, dialErr := NewDialTLSContext(p, nil)
				if dialErr != nil {
					t.Fatalf("NewDialTLSContext: %v", dialErr)
				}
				return d
			}(),
		},
		{
			name: "direct_codex_ws_rustls",
			dialTLS: func() func(context.Context, string, string) (net.Conn, error) {
				p := CodexWSRustlsProfile()
				p.RootCAs = certPool
				d, dialErr := NewDialTLSContext(p, nil)
				if dialErr != nil {
					t.Fatalf("NewDialTLSContext: %v", dialErr)
				}
				return d
			}(),
		},
		{
			name: "direct_nodejs_default",
			dialTLS: func() func(context.Context, string, string) (net.Conn, error) {
				p := NodeJSDefaultProfile()
				p.RootCAs = certPool
				d, dialErr := NewDialTLSContext(p, nil)
				if dialErr != nil {
					t.Fatalf("NewDialTLSContext: %v", dialErr)
				}
				return d
			}(),
		},
		{
			name: "http_proxy_codex_ws_rustls",
			dialTLS: func() func(context.Context, string, string) (net.Conn, error) {
				p := CodexWSRustlsProfile()
				p.RootCAs = certPool
				d, dialErr := NewDialTLSContext(p, httpProxyURL)
				if dialErr != nil {
					t.Fatalf("NewDialTLSContext: %v", dialErr)
				}
				return d
			}(),
		},
		{
			name: "https_proxy_codex_ws_rustls",
			dialTLS: func() func(context.Context, string, string) (net.Conn, error) {
				p := CodexWSRustlsProfile()
				p.RootCAs = certPool
				d := NewHTTPSProxyDialer(p, httpsProxyURL)
				d.ProxyTLSConfig = &tls.Config{RootCAs: proxyRoots, ServerName: "127.0.0.1"}
				return d.DialTLSContext
			}(),
		},
		{
			name: "socks5_proxy_codex_ws_rustls",
			dialTLS: func() func(context.Context, string, string) (net.Conn, error) {
				p := CodexWSRustlsProfile()
				p.RootCAs = certPool
				d, dialErr := NewDialTLSContext(p, socks5ProxyURL)
				if dialErr != nil {
					t.Fatalf("NewDialTLSContext: %v", dialErr)
				}
				return d
			}(),
		},
		{
			name: "socks5h_proxy_codex_ws_rustls",
			dialTLS: func() func(context.Context, string, string) (net.Conn, error) {
				p := CodexWSRustlsProfile()
				p.RootCAs = certPool
				d, dialErr := NewDialTLSContext(p, socks5hProxyURL)
				if dialErr != nil {
					t.Fatalf("NewDialTLSContext: %v", dialErr)
				}
				return d
			}(),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			beforeTickets := ticketsIssued.Load()
			client := &http.Client{
				Transport: &http.Transport{
					DialTLSContext:    tc.dialTLS,
					ForceAttemptHTTP2: false,
					DisableKeepAlives: true,
				},
			}
			for i := 0; i < 3; i++ {
				resp, reqErr := client.Get(srv.URL)
				if reqErr != nil {
					t.Fatalf("handshake #%d failed: %v", i+1, reqErr)
				}
				body, readErr := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				if readErr != nil {
					t.Fatalf("handshake #%d read body failed: %v", i+1, readErr)
				}
				if resp.StatusCode != http.StatusOK || string(body) != "ok" {
					t.Fatalf("handshake #%d unexpected response: status=%d body=%q", i+1, resp.StatusCode, string(body))
				}
				if resp.TLS == nil {
					t.Fatalf("handshake #%d missing TLS connection state", i+1)
				}
				if resp.TLS.Version != tls.VersionTLS13 {
					t.Fatalf("handshake #%d expected TLS 1.3, got 0x%x", i+1, resp.TLS.Version)
				}
				if resp.TLS.DidResume {
					t.Fatalf("handshake #%d unexpectedly resumed TLS session", i+1)
				}
			}
			if ticketsIssued.Load() <= beforeTickets {
				t.Fatalf("expected server to actually issue TLS 1.3 session tickets during repeated handshakes")
			}
		})
	}
	if serverResumedCount.Load() != 0 {
		t.Fatalf("server observed %d resumed handshakes, want 0", serverResumedCount.Load())
	}
}

func TestDialTLSContext_TLS12AndHRRRepeatedHandshakes(t *testing.T) {
	t.Run("tls12_repeated_with_tickets", func(t *testing.T) {
		var ticketsIssued atomic.Int32
		srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "tls12")
		}))
		var srvTLS *tls.Config
		srvTLS = &tls.Config{ //nolint:gosec // intentionally pins TLS 1.2 to verify TLS 1.2 session ticket regression
			MinVersion:             tls.VersionTLS12,
			MaxVersion:             tls.VersionTLS12,
			SessionTicketsDisabled: false,
			NextProtos:             []string{"http/1.1"},
			WrapSession: func(cs tls.ConnectionState, ss *tls.SessionState) ([]byte, error) {
				ticketsIssued.Add(1)
				return srvTLS.EncryptTicket(cs, ss)
			},
		}
		srv.TLS = srvTLS
		srv.StartTLS()
		defer srv.Close()

		certPool := x509.NewCertPool()
		certPool.AddCert(srv.Certificate())
		p := CodexWSRustlsProfile()
		p.RootCAs = certPool
		dialTLS, err := NewDialTLSContext(p, nil)
		if err != nil {
			t.Fatalf("NewDialTLSContext: %v", err)
		}
		client := &http.Client{
			Transport: &http.Transport{
				DialTLSContext:    dialTLS,
				ForceAttemptHTTP2: false,
				DisableKeepAlives: true,
			},
		}
		for i := 0; i < 3; i++ {
			resp, reqErr := client.Get(srv.URL)
			if reqErr != nil {
				t.Fatalf("TLS 1.2 handshake #%d failed: %v", i+1, reqErr)
			}
			body, readErr := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if readErr != nil || resp.StatusCode != http.StatusOK || string(body) != "tls12" {
				t.Fatalf("TLS 1.2 handshake #%d unexpected response: err=%v status=%d body=%q", i+1, readErr, resp.StatusCode, string(body))
			}
			if resp.TLS == nil || resp.TLS.Version != tls.VersionTLS12 || resp.TLS.DidResume {
				t.Fatalf("TLS 1.2 handshake #%d unexpected TLS state: %+v", i+1, resp.TLS)
			}
		}
		if ticketsIssued.Load() == 0 {
			t.Fatalf("expected TLS 1.2 server to issue session tickets")
		}
	})

	t.Run("tls13_hello_retry_request_x25519_repeated", func(t *testing.T) {
		// Server only accepts X25519 while CodexRustlsProfile sends only
		// X25519MLKEM768 as its initial key share, forcing a TLS 1.3 HRR.
		srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "hrr")
		}))
		srv.TLS = &tls.Config{
			MinVersion:             tls.VersionTLS13,
			MaxVersion:             tls.VersionTLS13,
			CurvePreferences:       []tls.CurveID{tls.X25519},
			SessionTicketsDisabled: false,
			NextProtos:             []string{"http/1.1"},
		}
		srv.StartTLS()
		defer srv.Close()

		certPool := x509.NewCertPool()
		certPool.AddCert(srv.Certificate())
		p := CodexWSRustlsProfile()
		p.RootCAs = certPool
		dialTLS, err := NewDialTLSContext(p, nil)
		if err != nil {
			t.Fatalf("NewDialTLSContext: %v", err)
		}
		client := &http.Client{
			Transport: &http.Transport{
				DialTLSContext:    dialTLS,
				ForceAttemptHTTP2: false,
				DisableKeepAlives: true,
			},
		}
		for i := 0; i < 3; i++ {
			resp, reqErr := client.Get(srv.URL)
			if reqErr != nil {
				t.Fatalf("HRR handshake #%d failed: %v", i+1, reqErr)
			}
			body, readErr := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if readErr != nil || resp.StatusCode != http.StatusOK || string(body) != "hrr" {
				t.Fatalf("HRR handshake #%d unexpected response: err=%v status=%d body=%q", i+1, readErr, resp.StatusCode, string(body))
			}
			if resp.TLS == nil || resp.TLS.Version != tls.VersionTLS13 || resp.TLS.DidResume {
				t.Fatalf("HRR handshake #%d unexpected TLS state: %+v", i+1, resp.TLS)
			}
		}
	})
}

type panickingWriteConn struct {
	closed atomic.Bool
}

func (c *panickingWriteConn) Read([]byte) (int, error)  { return 0, io.EOF }
func (c *panickingWriteConn) Write([]byte) (int, error) { panic("simulated utls panic") }
func (c *panickingWriteConn) Close() error              { c.closed.Store(true); return nil }
func (c *panickingWriteConn) LocalAddr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1}
}
func (c *panickingWriteConn) RemoteAddr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 443}
}
func (c *panickingWriteConn) SetDeadline(time.Time) error     { return nil }
func (c *panickingWriteConn) SetReadDeadline(time.Time) error { return nil }
func (c *panickingWriteConn) SetWriteDeadline(time.Time) error {
	return nil
}

func TestPerformTLSHandshake_RecoversPanicAndClosesConn(t *testing.T) {
	raw := &panickingWriteConn{}
	conn, err := performTLSHandshake(context.Background(), raw, CodexWSRustlsProfile(), "example.com:443")
	if conn != nil {
		t.Fatalf("expected nil conn on recovered panic, got %T", conn)
	}
	if err == nil || !strings.Contains(err.Error(), "TLS handshake panicked") {
		t.Fatalf("expected recovered panic error, got %v", err)
	}
	if !raw.closed.Load() {
		t.Fatalf("expected underlying net.Conn to be closed on recovered panic")
	}
}

func TestBuildClientHelloSpec_SanitizesSessionExtensions(t *testing.T) {
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ok")
	}))
	srv.TLS = &tls.Config{
		MinVersion:             tls.VersionTLS13,
		MaxVersion:             tls.VersionTLS13,
		SessionTicketsDisabled: false,
		NextProtos:             []string{"http/1.1"},
	}
	srv.StartTLS()
	defer srv.Close()

	certPool := x509.NewCertPool()
	certPool.AddCert(srv.Certificate())

	origExts := []uint16{43, 0, 10, 11, 13, 23, 16, 45, 35, 41, 35, 51, 41}
	origVersions := []uint16{utls.GREASE_PLACEHOLDER, utls.VersionTLS13, utls.VersionTLS12}
	customProfile := &Profile{
		Name:              "Custom With Duplicate 35 and 41 and GREASE Version",
		EnableGREASE:      true,
		SupportedVersions: append([]uint16(nil), origVersions...),
		Extensions:        append([]uint16(nil), origExts...),
		RootCAs:           certPool,
	}

	spec := buildClientHelloSpecFromProfile(customProfile)
	// Expected extensions after dropping both 41s and the duplicate 35: 10 extensions.
	if len(spec.Extensions) != 10 {
		t.Fatalf("expected 10 sanitized extensions, got %d", len(spec.Extensions))
	}
	ticketCount := 0
	ticketIdx := -1
	for i, ext := range spec.Extensions {
		if _, ok := ext.(*utls.SessionTicketExtension); ok {
			ticketCount++
			ticketIdx = i
		}
		if _, ok := ext.(utls.PreSharedKeyExtension); ok {
			t.Fatalf("PSK extension must not be present in sanitized ClientHelloSpec")
		}
		if gen, ok := ext.(*utls.GenericExtension); ok && gen.Id == 41 {
			t.Fatalf("extension 41 must not be emitted as GenericExtension")
		}
	}
	if ticketCount != 1 || ticketIdx != 8 {
		t.Fatalf("expected single extension 35 kept at first position (index 8), got count=%d idx=%d", ticketCount, ticketIdx)
	}
	if !reflect.DeepEqual(customProfile.Extensions, origExts) {
		t.Fatalf("buildClientHelloSpecFromProfile mutated original Extensions slice")
	}

	// Profile without 35 must not auto-insert 35.
	noTicketProfile := &Profile{
		Name:       "No Ticket",
		Extensions: []uint16{43, 0, 10, 13, 16, 51},
	}
	noTicketSpec := buildClientHelloSpecFromProfile(noTicketProfile)
	for _, ext := range noTicketSpec.Extensions {
		if _, ok := ext.(*utls.SessionTicketExtension); ok {
			t.Fatalf("profile without extension 35 must not auto-insert SessionTicketExtension")
		}
	}

	// Shared custom profile with GREASE in SupportedVersions must be safe under concurrent handshakes
	// and never mutate customProfile.SupportedVersions.
	dialTLS, err := NewDialTLSContext(customProfile, nil)
	if err != nil {
		t.Fatalf("NewDialTLSContext: %v", err)
	}
	var wg sync.WaitGroup
	errCh := make(chan error, 12)
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			client := &http.Client{
				Transport: &http.Transport{
					DialTLSContext:    dialTLS,
					ForceAttemptHTTP2: false,
					DisableKeepAlives: true,
				},
			}
			for i := 0; i < 3; i++ {
				resp, reqErr := client.Get(srv.URL)
				if reqErr != nil {
					errCh <- reqErr
					return
				}
				body, readErr := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				if readErr != nil || resp.StatusCode != http.StatusOK || string(body) != "ok" {
					errCh <- io.ErrUnexpectedEOF
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for reqErr := range errCh {
		t.Fatalf("concurrent custom profile handshake failed: %v", reqErr)
	}
	if !reflect.DeepEqual(customProfile.SupportedVersions, origVersions) {
		t.Fatalf("shared customProfile.SupportedVersions was mutated: got %#x, want %#x", customProfile.SupportedVersions, origVersions)
	}
}

func serveMinimalSOCKS5Proxy(ln net.Listener) {
	for {
		c, acceptErr := ln.Accept()
		if acceptErr != nil {
			return
		}
		go func(clientConn net.Conn) {
			defer func() { _ = clientConn.Close() }()
			hdr := make([]byte, 2)
			if _, err := io.ReadFull(clientConn, hdr); err != nil || hdr[0] != 0x05 {
				return
			}
			methods := make([]byte, int(hdr[1]))
			if _, err := io.ReadFull(clientConn, methods); err != nil {
				return
			}
			if _, err := clientConn.Write([]byte{0x05, 0x00}); err != nil {
				return
			}
			reqHdr := make([]byte, 4)
			if _, err := io.ReadFull(clientConn, reqHdr); err != nil || reqHdr[0] != 0x05 || reqHdr[1] != 0x01 {
				return
			}
			var host string
			switch reqHdr[3] {
			case 0x01: // IPv4
				addr := make([]byte, 4)
				if _, err := io.ReadFull(clientConn, addr); err != nil {
					return
				}
				host = net.IP(addr).String()
			case 0x03: // Domain
				lenBuf := make([]byte, 1)
				if _, err := io.ReadFull(clientConn, lenBuf); err != nil {
					return
				}
				domain := make([]byte, int(lenBuf[0]))
				if _, err := io.ReadFull(clientConn, domain); err != nil {
					return
				}
				host = string(domain)
			case 0x04: // IPv6
				addr := make([]byte, 16)
				if _, err := io.ReadFull(clientConn, addr); err != nil {
					return
				}
				host = net.IP(addr).String()
			default:
				return
			}
			portBuf := make([]byte, 2)
			if _, err := io.ReadFull(clientConn, portBuf); err != nil {
				return
			}
			port := int(portBuf[0])<<8 | int(portBuf[1])
			upConn, dialErr := net.Dial("tcp", net.JoinHostPort(host, strings.TrimSpace(time.Duration(0).String()[:0])+itoaPort(port)))
			if dialErr != nil {
				_, _ = clientConn.Write([]byte{0x05, 0x05, 0x00, 0x01, 0, 0, 0, 0, 0, 0})
				return
			}
			defer func() { _ = upConn.Close() }()
			if _, err := clientConn.Write([]byte{0x05, 0x00, 0x00, 0x01, 0, 0, 0, 0, 0, 0}); err != nil {
				return
			}
			done := make(chan struct{}, 2)
			go func() { _, _ = io.Copy(upConn, clientConn); done <- struct{}{} }()
			go func() { _, _ = io.Copy(clientConn, upConn); done <- struct{}{} }()
			<-done
		}(c)
	}
}

func itoaPort(port int) string {
	if port == 0 {
		return "0"
	}
	var buf [6]byte
	i := len(buf)
	for port > 0 {
		i--
		buf[i] = byte('0' + port%10)
		port /= 10
	}
	return string(buf[i:])
}

func serveConnectProxy(ln net.Listener) {
	for {
		c, acceptErr := ln.Accept()
		if acceptErr != nil {
			return
		}
		go func(clientConn net.Conn) {
			defer func() { _ = clientConn.Close() }()
			br := bufio.NewReader(clientConn)
			req, readErr := http.ReadRequest(br)
			if readErr != nil || req.Method != http.MethodConnect {
				return
			}
			upConn, dialErr := net.Dial("tcp", req.Host)
			if dialErr != nil {
				_, _ = io.WriteString(clientConn, "HTTP/1.1 502 Bad Gateway\r\n\r\n")
				return
			}
			defer func() { _ = upConn.Close() }()
			_, _ = io.WriteString(clientConn, "HTTP/1.1 200 Connection Established\r\n\r\n")
			done := make(chan struct{}, 2)
			go func() { _, _ = io.Copy(upConn, br); done <- struct{}{} }()
			go func() { _, _ = io.Copy(clientConn, upConn); done <- struct{}{} }()
			<-done
		}(c)
	}
}
