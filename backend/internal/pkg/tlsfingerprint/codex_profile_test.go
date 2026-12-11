package tlsfingerprint

import (
	"context"
	"crypto/tls"
	"crypto/x509"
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

	wantCiphers := []uint16{0x1301, 0x1302, 0x1303, 0xc02b, 0xc02c, 0xcca9, 0xc02f, 0xc030, 0xcca8}
	if !reflect.DeepEqual(profile.CipherSuites, wantCiphers) {
		t.Fatalf("cipher suites mismatch:\ngot:  %#x\nwant: %#x", profile.CipherSuites, wantCiphers)
	}

	wantCurves := []uint16{uint16(utls.X25519), uint16(utls.CurveP256), uint16(utls.CurveP384)}
	if !reflect.DeepEqual(profile.Curves, wantCurves) {
		t.Fatalf("curves mismatch: got %v, want %v", profile.Curves, wantCurves)
	}

	wantALPN := []string{"h2", "http/1.1"}
	if !reflect.DeepEqual(profile.ALPNProtocols, wantALPN) {
		t.Fatalf("ALPN mismatch: got %v, want %v", profile.ALPNProtocols, wantALPN)
	}

	wantExtOrder := []uint16{0, 10, 11, 13, 16, 23, 35, 43, 45, 51, 65281}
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

	// Verify exact extension ordering in the constructed ClientHelloSpec.
	extChecks := []func(utls.TLSExtension) bool{
		func(e utls.TLSExtension) bool { _, ok := e.(*utls.SNIExtension); return ok },
		func(e utls.TLSExtension) bool { _, ok := e.(*utls.SupportedCurvesExtension); return ok },
		func(e utls.TLSExtension) bool { _, ok := e.(*utls.SupportedPointsExtension); return ok },
		func(e utls.TLSExtension) bool { _, ok := e.(*utls.SignatureAlgorithmsExtension); return ok },
		func(e utls.TLSExtension) bool {
			alpn, ok := e.(*utls.ALPNExtension)
			return ok && reflect.DeepEqual(alpn.AlpnProtocols, wantALPN)
		},
		func(e utls.TLSExtension) bool { _, ok := e.(*utls.ExtendedMasterSecretExtension); return ok },
		func(e utls.TLSExtension) bool { _, ok := e.(*utls.SessionTicketExtension); return ok },
		func(e utls.TLSExtension) bool {
			sv, ok := e.(*utls.SupportedVersionsExtension)
			return ok && reflect.DeepEqual(sv.Versions, []uint16{utls.VersionTLS13, utls.VersionTLS12})
		},
		func(e utls.TLSExtension) bool { _, ok := e.(*utls.PSKKeyExchangeModesExtension); return ok },
		func(e utls.TLSExtension) bool { _, ok := e.(*utls.KeyShareExtension); return ok },
		func(e utls.TLSExtension) bool { _, ok := e.(*utls.RenegotiationInfoExtension); return ok },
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
	if fresh.CipherSuites[0] != 0x1301 || fresh.ALPNProtocols[0] != "h2" {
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
		"https://127.0.0.1:8443",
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
