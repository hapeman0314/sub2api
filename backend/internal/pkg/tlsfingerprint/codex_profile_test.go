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
	"sync"
	"testing"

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
