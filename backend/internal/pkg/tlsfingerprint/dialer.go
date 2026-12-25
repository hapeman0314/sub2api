// Package tlsfingerprint provides TLS fingerprint simulation for HTTP clients.
// It uses the utls library to create TLS connections that mimic Node.js/Claude Code clients.
package tlsfingerprint

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"runtime/debug"
	"strings"
	"time"

	utls "github.com/refraction-networking/utls"
	"golang.org/x/net/proxy"
)

const (
	defaultDialTimeout         = 10 * time.Second
	defaultDialKeepAlive       = 30 * time.Second
	defaultTLSHandshakeTimeout = 10 * time.Second
)

// Profile contains TLS fingerprint configuration.
// All slice fields use built-in defaults when empty.
type Profile struct {
	Name                string // Profile name for identification
	CipherSuites        []uint16
	Curves              []uint16
	PointFormats        []uint16
	EnableGREASE        bool
	SignatureAlgorithms []uint16       // Empty uses defaultSignatureAlgorithms
	ALPNProtocols       []string       // Empty uses ["http/1.1"]
	SupportedVersions   []uint16       // Empty uses [TLS1.3, TLS1.2]
	KeyShareGroups      []uint16       // Empty uses [X25519]
	PSKModes            []uint16       // Empty uses [psk_dhe_ke]
	Extensions          []uint16       // Extension type IDs in order; empty uses default Node.js 24.x order
	RootCAs             *x509.CertPool // Optional custom root CAs; nil uses system roots
}

// Dialer creates TLS connections with custom fingerprints.
type Dialer struct {
	profile    *Profile
	baseDialer func(ctx context.Context, network, addr string) (net.Conn, error)
}

// HTTPProxyDialer creates TLS connections through HTTP proxies with custom fingerprints.
// It handles the CONNECT tunnel establishment before performing TLS handshake.
type HTTPProxyDialer struct {
	profile  *Profile
	proxyURL *url.URL
}

// HTTPSProxyDialer creates TLS connections through HTTPS proxies with custom fingerprints.
// It establishes a TLS connection to the proxy, issues CONNECT, and then performs an inner uTLS handshake.
type HTTPSProxyDialer struct {
	profile        *Profile
	proxyURL       *url.URL
	ProxyTLSConfig *tls.Config // Optional outer TLS config for proxy connection (used in tests/custom CAs)
}

// SOCKS5ProxyDialer creates TLS connections through SOCKS5 proxies with custom fingerprints.
// It uses golang.org/x/net/proxy to establish the SOCKS5 tunnel.
type SOCKS5ProxyDialer struct {
	profile  *Profile
	proxyURL *url.URL
}

// Default TLS fingerprint values captured from Claude Code (Node.js 24.x)
// Captured via tls-fingerprint-web capture server
// JA3 Hash: 44f88fca027f27bab4bb08d4af15f23e
// JA4:      t13d1714h1_5b57614c22b0_7baf387fc6ff
var (
	// defaultCipherSuites contains the 17 cipher suites from Node.js 24.x
	// Order is critical for JA3 fingerprint matching
	defaultCipherSuites = []uint16{
		// TLS 1.3 cipher suites
		0x1301, // TLS_AES_128_GCM_SHA256
		0x1302, // TLS_AES_256_GCM_SHA384
		0x1303, // TLS_CHACHA20_POLY1305_SHA256

		// ECDHE + AES-GCM
		0xc02b, // TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256
		0xc02f, // TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256
		0xc02c, // TLS_ECDHE_ECDSA_WITH_AES_256_GCM_SHA384
		0xc030, // TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384

		// ECDHE + ChaCha20-Poly1305
		0xcca9, // TLS_ECDHE_ECDSA_WITH_CHACHA20_POLY1305_SHA256
		0xcca8, // TLS_ECDHE_RSA_WITH_CHACHA20_POLY1305_SHA256

		// ECDHE + AES-CBC-SHA (legacy fallback)
		0xc009, // TLS_ECDHE_ECDSA_WITH_AES_128_CBC_SHA
		0xc013, // TLS_ECDHE_RSA_WITH_AES_128_CBC_SHA
		0xc00a, // TLS_ECDHE_ECDSA_WITH_AES_256_CBC_SHA
		0xc014, // TLS_ECDHE_RSA_WITH_AES_256_CBC_SHA

		// RSA + AES-GCM (non-PFS)
		0x009c, // TLS_RSA_WITH_AES_128_GCM_SHA256
		0x009d, // TLS_RSA_WITH_AES_256_GCM_SHA384

		// RSA + AES-CBC-SHA (non-PFS, legacy)
		0x002f, // TLS_RSA_WITH_AES_128_CBC_SHA
		0x0035, // TLS_RSA_WITH_AES_256_CBC_SHA
	}

	// defaultCurves contains the supported groups from Node.js 24.x (OpenSSL 3.5+ with MLKEM768)
	defaultCurves = []utls.CurveID{
		utls.X25519MLKEM768, // 0x11ec
		utls.X25519,         // 0x001d
		utls.CurveP256,      // 0x0017 (secp256r1)
		utls.CurveP384,      // 0x0018 (secp384r1)
	}

	defaultKeyShareGroups = []utls.CurveID{
		utls.X25519MLKEM768,
		utls.X25519,
	}

	// defaultPointFormats contains point formats from Node.js 24.x
	defaultPointFormats = []uint16{
		0, // uncompressed
	}

	// defaultSignatureAlgorithms contains the 9 signature algorithms from Node.js 24.x
	defaultSignatureAlgorithms = []utls.SignatureScheme{
		0x0403, // ecdsa_secp256r1_sha256
		0x0804, // rsa_pss_rsae_sha256
		0x0401, // rsa_pkcs1_sha256
		0x0503, // ecdsa_secp384r1_sha384
		0x0805, // rsa_pss_rsae_sha384
		0x0501, // rsa_pkcs1_sha384
		0x0806, // rsa_pss_rsae_sha512
		0x0601, // rsa_pkcs1_sha512
		0x0201, // rsa_pkcs1_sha1
	}

	// codexRustlsCipherSuites matches rustls 0.23+ default cipher suite ordering
	// used by codex-rs (reqwest + rustls/aws-lc-rs): AES-256-GCM precedes AES-128-GCM,
	// with TLS_EMPTY_RENEGOTIATION_INFO_SCSV (0x00ff) appended.
	codexRustlsCipherSuites = []uint16{
		0x1302, // TLS_AES_256_GCM_SHA384
		0x1301, // TLS_AES_128_GCM_SHA256
		0x1303, // TLS_CHACHA20_POLY1305_SHA256
		0xc02c, // TLS_ECDHE_ECDSA_WITH_AES_256_GCM_SHA384
		0xc02b, // TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256
		0xcca9, // TLS_ECDHE_ECDSA_WITH_CHACHA20_POLY1305_SHA256
		0xc030, // TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384
		0xc02f, // TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256
		0xcca8, // TLS_ECDHE_RSA_WITH_CHACHA20_POLY1305_SHA256
		0x00ff, // TLS_EMPTY_RENEGOTIATION_INFO_SCSV
	}

	codexRustlsCurves = []uint16{
		uint16(utls.X25519MLKEM768),
		uint16(utls.X25519),
		uint16(utls.CurveP256),
		uint16(utls.CurveP384),
	}

	// rustls 0.23 sends a single initial key share for the highest-preference group.
	codexRustlsKeyShareGroups = []uint16{
		uint16(utls.X25519MLKEM768),
	}

	// codexRustlsSignatureAlgorithms matches rustls default signature schemes
	// (no SHA-1, includes Ed25519).
	codexRustlsSignatureAlgorithms = []uint16{
		0x0403, // ecdsa_secp256r1_sha256
		0x0503, // ecdsa_secp384r1_sha384
		0x0603, // ecdsa_secp521r1_sha512
		0x0807, // ed25519
		0x0804, // rsa_pss_rsae_sha256
		0x0805, // rsa_pss_rsae_sha384
		0x0806, // rsa_pss_rsae_sha512
		0x0401, // rsa_pkcs1_sha256
		0x0501, // rsa_pkcs1_sha384
		0x0601, // rsa_pkcs1_sha512
	}

	// codexRustlsExtensions matches rustls 0.23 ClientHello extension emission order.
	codexRustlsExtensions = []uint16{
		43, // supported_versions
		0,  // server_name
		11, // ec_point_formats
		10, // supported_groups
		13, // signature_algorithms
		23, // extended_master_secret
		16, // alpn
		45, // psk_key_exchange_modes
		35, // session_ticket
		51, // key_share
	}
)

// CodexRustlsProfile returns a built-in TLS profile mimicking codex-rs (reqwest + rustls)
// with HTTP/2 and HTTP/1.1 ALPN advertisement.
func CodexRustlsProfile() *Profile {
	return &Profile{
		Name:                "Built-in Codex (rustls)",
		CipherSuites:        append([]uint16(nil), codexRustlsCipherSuites...),
		Curves:              append([]uint16(nil), codexRustlsCurves...),
		PointFormats:        []uint16{0},
		EnableGREASE:        false,
		SignatureAlgorithms: append([]uint16(nil), codexRustlsSignatureAlgorithms...),
		ALPNProtocols:       []string{"h2", "http/1.1"},
		SupportedVersions:   []uint16{utls.VersionTLS13, utls.VersionTLS12},
		KeyShareGroups:      append([]uint16(nil), codexRustlsKeyShareGroups...),
		PSKModes:            []uint16{uint16(utls.PskModeDHE)},
		Extensions:          append([]uint16(nil), codexRustlsExtensions...),
	}
}

// CodexWSRustlsProfile returns a built-in TLS profile mimicking codex-rs (reqwest + rustls)
// restricted to HTTP/1.1 ALPN for WebSocket Upgrade handshakes.
func CodexWSRustlsProfile() *Profile {
	p := CodexRustlsProfile()
	p.Name = "Built-in Codex WS (rustls)"
	p.ALPNProtocols = []string{"http/1.1"}
	return p
}

// CloneWithHTTP1ALPN returns a copy of p with ALPNProtocols restricted to
// ["http/1.1"] so transports with ForceAttemptHTTP2=false never advertise h2
// ALPN while speaking HTTP/1.1 on the wire.
func (p *Profile) CloneWithHTTP1ALPN() *Profile {
	if p == nil {
		return nil
	}
	clone := *p
	clone.CipherSuites = append([]uint16(nil), p.CipherSuites...)
	clone.Curves = append([]uint16(nil), p.Curves...)
	clone.PointFormats = append([]uint16(nil), p.PointFormats...)
	clone.SignatureAlgorithms = append([]uint16(nil), p.SignatureAlgorithms...)
	clone.ALPNProtocols = []string{"http/1.1"}
	clone.SupportedVersions = append([]uint16(nil), p.SupportedVersions...)
	clone.KeyShareGroups = append([]uint16(nil), p.KeyShareGroups...)
	clone.PSKModes = append([]uint16(nil), p.PSKModes...)
	clone.Extensions = append([]uint16(nil), p.Extensions...)
	return &clone
}

// NodeJSDefaultProfile returns the built-in Node.js 24.x TLS profile.
func NodeJSDefaultProfile() *Profile {
	return &Profile{Name: "Built-in Default (Node.js 24.x)"}
}

// EffectiveALPNProtocols returns the ALPN protocols this profile advertises on
// the wire, falling back to the dialer default when unset.
func (p *Profile) EffectiveALPNProtocols() []string {
	if p != nil && len(p.ALPNProtocols) > 0 {
		out := make([]string, len(p.ALPNProtocols))
		copy(out, p.ALPNProtocols)
		return out
	}
	return []string{"http/1.1"}
}

// EffectiveCipherSuiteCount returns the number of cipher suites this profile
// advertises on the wire, falling back to the dialer default when unset.
func (p *Profile) EffectiveCipherSuiteCount() int {
	if p != nil && len(p.CipherSuites) > 0 {
		return len(p.CipherSuites)
	}
	return len(defaultCipherSuites)
}

// EffectiveCurveCount returns the number of supported curves this profile
// advertises on the wire, falling back to the dialer default when unset.
func (p *Profile) EffectiveCurveCount() int {
	if p != nil && len(p.Curves) > 0 {
		return len(p.Curves)
	}
	return len(defaultCurves)
}

// NewDialTLSContext builds a DialTLSContext function for the given TLS profile and optional proxy URL.
// Supports direct connections (proxyURL == nil), HTTP/HTTPS CONNECT proxies ("http", "https"),
// and SOCKS5 proxies ("socks5", "socks5h").
func NewDialTLSContext(profile *Profile, proxyURL *url.URL) (func(ctx context.Context, network, addr string) (net.Conn, error), error) {
	if proxyURL == nil {
		return NewDialer(profile, nil).DialTLSContext, nil
	}
	if proxyURL.Host == "" || proxyURL.Hostname() == "" {
		return nil, errors.New("proxy URL missing host")
	}
	switch strings.ToLower(strings.TrimSpace(proxyURL.Scheme)) {
	case "http":
		return NewHTTPProxyDialer(profile, proxyURL).DialTLSContext, nil
	case "https":
		return NewHTTPSProxyDialer(profile, proxyURL).DialTLSContext, nil
	case "socks5", "socks5h":
		return NewSOCKS5ProxyDialer(profile, proxyURL).DialTLSContext, nil
	default:
		return nil, fmt.Errorf("unsupported proxy scheme %q for TLS fingerprint dialer", proxyURL.Scheme)
	}
}

// utlsConnAdapter adapts *utls.UConn to standard crypto/tls.ConnectionState
// consumers (such as imroc/req/v3 and golang.org/x/net/http2).
type utlsConnAdapter struct {
	*utls.UConn
}

// ConnectionState returns the TLS connection state mapped to crypto/tls.ConnectionState.
func (c *utlsConnAdapter) ConnectionState() tls.ConnectionState {
	s := c.UConn.ConnectionState()
	return tls.ConnectionState{
		Version:            s.Version,
		HandshakeComplete:  s.HandshakeComplete,
		DidResume:          s.DidResume,
		CipherSuite:        s.CipherSuite,
		NegotiatedProtocol: s.NegotiatedProtocol,
		//nolint:staticcheck // SA1019: required by x/net/http2 and imroc/req/v3 ALPN checks
		NegotiatedProtocolIsMutual:  s.NegotiatedProtocolIsMutual || s.NegotiatedProtocol != "",
		ServerName:                  s.ServerName,
		PeerCertificates:            s.PeerCertificates,
		VerifiedChains:              s.VerifiedChains,
		SignedCertificateTimestamps: s.SignedCertificateTimestamps,
		OCSPResponse:                s.OCSPResponse,
		TLSUnique:                   s.TLSUnique,
	}
}

// Handshake is idempotent once the uTLS handshake has completed.
func (c *utlsConnAdapter) Handshake() error {
	if c.UConn.ConnectionState().HandshakeComplete {
		return nil
	}
	return c.UConn.Handshake()
}

// HandshakeContext is idempotent once the uTLS handshake has completed.
func (c *utlsConnAdapter) HandshakeContext(ctx context.Context) error {
	if c.UConn.ConnectionState().HandshakeComplete {
		return nil
	}
	return c.UConn.HandshakeContext(ctx)
}

// NegotiatedProtocol returns the ALPN protocol negotiated on conn, if available.
func NegotiatedProtocol(conn net.Conn) string {
	switch c := conn.(type) {
	case interface{ ConnectionState() tls.ConnectionState }:
		return c.ConnectionState().NegotiatedProtocol
	case *utls.UConn:
		return c.ConnectionState().NegotiatedProtocol
	default:
		return ""
	}
}

// NewDialer creates a new TLS fingerprint dialer.
// baseDialer is used for TCP connection establishment (supports proxy scenarios).
// If baseDialer is nil, direct TCP dial is used.
func NewDialer(profile *Profile, baseDialer func(ctx context.Context, network, addr string) (net.Conn, error)) *Dialer {
	if baseDialer == nil {
		baseDialer = (&net.Dialer{
			Timeout:   defaultDialTimeout,
			KeepAlive: defaultDialKeepAlive,
		}).DialContext
	}
	return &Dialer{
		profile:    profile,
		baseDialer: baseDialer,
	}
}

// NewHTTPProxyDialer creates a new TLS fingerprint dialer that works through HTTP proxies.
// It establishes a CONNECT tunnel before performing TLS handshake with custom fingerprint.
func NewHTTPProxyDialer(profile *Profile, proxyURL *url.URL) *HTTPProxyDialer {
	return &HTTPProxyDialer{
		profile:  profile,
		proxyURL: proxyURL,
	}
}

// NewHTTPSProxyDialer creates a new TLS fingerprint dialer that works through HTTPS proxies.
// It performs an outer TLS handshake to the proxy, establishes a CONNECT tunnel, and then
// performs an inner uTLS handshake with the target using the configured fingerprint.
func NewHTTPSProxyDialer(profile *Profile, proxyURL *url.URL) *HTTPSProxyDialer {
	return &HTTPSProxyDialer{
		profile:  profile,
		proxyURL: proxyURL,
	}
}

// NewSOCKS5ProxyDialer creates a new TLS fingerprint dialer that works through SOCKS5 proxies.
// It establishes a SOCKS5 tunnel before performing TLS handshake with custom fingerprint.
func NewSOCKS5ProxyDialer(profile *Profile, proxyURL *url.URL) *SOCKS5ProxyDialer {
	return &SOCKS5ProxyDialer{
		profile:  profile,
		proxyURL: proxyURL,
	}
}

// DialTLSContext establishes a TLS connection through SOCKS5 proxy with the configured fingerprint.
// Flow: SOCKS5 CONNECT to target -> TLS handshake with utls on the tunnel
func (d *SOCKS5ProxyDialer) DialTLSContext(ctx context.Context, network, addr string) (net.Conn, error) {
	slog.Debug("tls_fingerprint_socks5_connecting", "proxy", d.proxyURL.Host, "target", addr)

	// Step 1: Create SOCKS5 dialer
	var auth *proxy.Auth
	if d.proxyURL.User != nil {
		username := d.proxyURL.User.Username()
		password, _ := d.proxyURL.User.Password()
		auth = &proxy.Auth{
			User:     username,
			Password: password,
		}
	}

	// Determine proxy address
	proxyAddr := d.proxyURL.Host
	if d.proxyURL.Port() == "" {
		proxyAddr = net.JoinHostPort(d.proxyURL.Hostname(), "1080") // Default SOCKS5 port
	}

	forwardDialer := &net.Dialer{
		Timeout:   defaultDialTimeout,
		KeepAlive: defaultDialKeepAlive,
	}
	socksDialer, err := proxy.SOCKS5("tcp", proxyAddr, auth, forwardDialer)
	if err != nil {
		slog.Debug("tls_fingerprint_socks5_dialer_failed", "error", err)
		return nil, fmt.Errorf("create SOCKS5 dialer: %w", err)
	}

	// Step 2: Establish SOCKS5 tunnel to target
	slog.Debug("tls_fingerprint_socks5_establishing_tunnel", "target", addr)
	var conn net.Conn
	if ctxDialer, ok := socksDialer.(proxy.ContextDialer); ok {
		conn, err = ctxDialer.DialContext(ctx, "tcp", addr)
	} else {
		conn, err = socksDialer.Dial("tcp", addr)
	}
	if err != nil {
		slog.Debug("tls_fingerprint_socks5_connect_failed", "error", err)
		return nil, fmt.Errorf("SOCKS5 connect: %w", err)
	}
	slog.Debug("tls_fingerprint_socks5_tunnel_established")

	// Step 3: Perform TLS handshake on the tunnel with utls fingerprint
	return performTLSHandshake(ctx, conn, d.profile, addr)
}

// establishHTTPConnectTunnel writes an HTTP CONNECT request over conn (plain TCP or TLS-to-proxy)
// and validates a 200 response before clearing the deadline.
func establishHTTPConnectTunnel(ctx context.Context, conn net.Conn, proxyURL *url.URL, addr string) error {
	connectDeadline := time.Now().Add(defaultDialTimeout)
	if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(connectDeadline) {
		connectDeadline = ctxDeadline
	}
	_ = conn.SetDeadline(connectDeadline)

	req := &http.Request{
		Method: "CONNECT",
		URL:    &url.URL{Opaque: addr},
		Host:   addr,
		Header: make(http.Header),
	}
	if proxyURL != nil && proxyURL.User != nil {
		username := proxyURL.User.Username()
		password, _ := proxyURL.User.Password()
		auth := base64.StdEncoding.EncodeToString([]byte(username + ":" + password))
		req.Header.Set("Proxy-Authorization", "Basic "+auth)
	}

	slog.Debug("tls_fingerprint_http_proxy_sending_connect", "target", addr)
	if err := req.Write(conn); err != nil {
		slog.Debug("tls_fingerprint_http_proxy_write_failed", "error", err)
		return fmt.Errorf("write CONNECT request: %w", err)
	}

	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		slog.Debug("tls_fingerprint_http_proxy_read_response_failed", "error", err)
		return fmt.Errorf("read CONNECT response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		slog.Debug("tls_fingerprint_http_proxy_connect_failed_status", "status_code", resp.StatusCode, "status", resp.Status)
		return fmt.Errorf("proxy CONNECT failed: %s", resp.Status)
	}
	_ = conn.SetDeadline(time.Time{})
	slog.Debug("tls_fingerprint_http_proxy_tunnel_established")
	return nil
}

// DialTLSContext establishes a TLS connection through an HTTPS proxy with the configured fingerprint.
// Flow: TCP connect to proxy -> outer TLS to proxy -> CONNECT tunnel -> inner uTLS handshake
func (d *HTTPSProxyDialer) DialTLSContext(ctx context.Context, network, addr string) (net.Conn, error) {
	slog.Debug("tls_fingerprint_https_proxy_connecting", "proxy", d.proxyURL.Host, "target", addr)

	proxyAddr := d.proxyURL.Host
	if d.proxyURL.Port() == "" {
		proxyAddr = net.JoinHostPort(d.proxyURL.Hostname(), "443")
	}

	dialer := &net.Dialer{
		Timeout:   defaultDialTimeout,
		KeepAlive: defaultDialKeepAlive,
	}
	rawConn, err := dialer.DialContext(ctx, "tcp", proxyAddr)
	if err != nil {
		return nil, fmt.Errorf("connect to https proxy: %w", err)
	}

	outerCfg := &tls.Config{
		ServerName: d.proxyURL.Hostname(),
		MinVersion: tls.VersionTLS12,
	}
	if d.ProxyTLSConfig != nil {
		outerCfg = d.ProxyTLSConfig.Clone()
		if outerCfg.ServerName == "" {
			outerCfg.ServerName = d.proxyURL.Hostname()
		}
	}
	outerTLSConn := tls.Client(rawConn, outerCfg)
	hsCtx, cancel := context.WithTimeout(ctx, defaultTLSHandshakeTimeout)
	defer cancel()
	if err := outerTLSConn.HandshakeContext(hsCtx); err != nil {
		_ = rawConn.Close()
		return nil, fmt.Errorf("https proxy outer TLS handshake failed: %w", err)
	}

	if err := establishHTTPConnectTunnel(ctx, outerTLSConn, d.proxyURL, addr); err != nil {
		_ = outerTLSConn.Close()
		return nil, err
	}

	return performTLSHandshake(ctx, outerTLSConn, d.profile, addr)
}

// DialTLSContext establishes a TLS connection through HTTP proxy with the configured fingerprint.
// Flow: TCP connect to proxy -> CONNECT tunnel -> TLS handshake with utls
func (d *HTTPProxyDialer) DialTLSContext(ctx context.Context, network, addr string) (net.Conn, error) {
	slog.Debug("tls_fingerprint_http_proxy_connecting", "proxy", d.proxyURL.Host, "target", addr)

	var proxyAddr string
	if d.proxyURL.Port() != "" {
		proxyAddr = d.proxyURL.Host
	} else {
		if d.proxyURL.Scheme == "https" {
			proxyAddr = net.JoinHostPort(d.proxyURL.Hostname(), "443")
		} else {
			proxyAddr = net.JoinHostPort(d.proxyURL.Hostname(), "80")
		}
	}

	dialer := &net.Dialer{
		Timeout:   defaultDialTimeout,
		KeepAlive: defaultDialKeepAlive,
	}
	conn, err := dialer.DialContext(ctx, "tcp", proxyAddr)
	if err != nil {
		slog.Debug("tls_fingerprint_http_proxy_connect_failed", "error", err)
		return nil, fmt.Errorf("connect to proxy: %w", err)
	}
	slog.Debug("tls_fingerprint_http_proxy_connected", "proxy_addr", proxyAddr)

	if err := establishHTTPConnectTunnel(ctx, conn, d.proxyURL, addr); err != nil {
		_ = conn.Close()
		return nil, err
	}

	// Step 4: Perform TLS handshake on the tunnel with utls fingerprint
	return performTLSHandshake(ctx, conn, d.profile, addr)
}

// DialTLSContext establishes a TLS connection with the configured fingerprint.
// This method is designed to be used as http.Transport.DialTLSContext.
func (d *Dialer) DialTLSContext(ctx context.Context, network, addr string) (net.Conn, error) {
	// Establish TCP connection using base dialer (supports proxy)
	slog.Debug("tls_fingerprint_dialing_tcp", "addr", addr)
	conn, err := d.baseDialer(ctx, network, addr)
	if err != nil {
		slog.Debug("tls_fingerprint_tcp_dial_failed", "error", err)
		return nil, err
	}
	slog.Debug("tls_fingerprint_tcp_connected", "addr", addr)

	// Perform TLS handshake with utls fingerprint
	return performTLSHandshake(ctx, conn, d.profile, addr)
}

// performTLSHandshake performs the uTLS handshake on an established connection.
// It builds a ClientHello spec from the profile, applies it, and completes the handshake.
// On failure, conn is closed and an error is returned.
func performTLSHandshake(ctx context.Context, conn net.Conn, profile *Profile, addr string) (retConn net.Conn, retErr error) {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}

	defer func() {
		if r := recover(); r != nil {
			_ = conn.Close()
			slog.Error("tls_fingerprint_handshake_panic_recovered",
				"host", host,
				"panic", fmt.Sprint(r),
				"stack", string(debug.Stack()))
			retConn = nil
			retErr = fmt.Errorf("TLS handshake panicked: %v", r)
		}
	}()

	spec := buildClientHelloSpecFromProfile(profile)
	// Disable TLS session resumption explicitly: custom ClientHelloSpec templates
	// do not include a trailing UtlsPreSharedKeyExtension (and uTLS v1.8.2 does not
	// support PSK reprocessing on HelloRetryRequest), so enabling a ClientSessionCache
	// would panic in initPskExt on subsequent handshakes.
	tlsCfg := &utls.Config{
		ServerName:                         host,
		SessionTicketsDisabled:             true,
		PreferSkipResumptionOnNilExtension: true,
	}
	if profile != nil && profile.RootCAs != nil {
		tlsCfg.RootCAs = profile.RootCAs
	}
	tlsConn := utls.UClient(conn, tlsCfg, utls.HelloCustom)

	if err := tlsConn.ApplyPreset(spec); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("apply TLS preset: %w", err)
	}
	// Work around uTLS v1.8.2: when KeyShareExtension sends only a single PQ hybrid
	// share (e.g. X25519MLKEM768, matching rustls 0.23), ApplyPreset sets MlkemEcdhe
	// but leaves KeyShareKeys.Ecdhe nil, causing TLS 1.3 handshake to fail with
	// alertInternalError. Populate Ecdhe from MlkemEcdhe without altering the wire hello.
	if keys := tlsConn.HandshakeState.State13.KeyShareKeys; keys != nil && keys.Ecdhe == nil && keys.MlkemEcdhe != nil {
		keys.Ecdhe = keys.MlkemEcdhe
	}

	handshakeCtx, cancel := context.WithTimeout(ctx, defaultTLSHandshakeTimeout)
	defer cancel()
	if err := tlsConn.HandshakeContext(handshakeCtx); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("TLS handshake failed: %w", err)
	}

	state := tlsConn.ConnectionState()
	slog.Debug("tls_fingerprint_handshake_success",
		"host", host,
		"version", state.Version,
		"cipher_suite", state.CipherSuite,
		"alpn", state.NegotiatedProtocol)

	return &utlsConnAdapter{UConn: tlsConn}, nil
}

// toUTLSCurves converts uint16 slice to utls.CurveID slice.
func toUTLSCurves(curves []uint16) []utls.CurveID {
	result := make([]utls.CurveID, len(curves))
	for i, c := range curves {
		result[i] = utls.CurveID(c)
	}
	return result
}

// defaultExtensionOrder is the Node.js 24.x extension order.
// Used when Profile.Extensions is empty.
var defaultExtensionOrder = []uint16{
	0,     // server_name
	65037, // encrypted_client_hello
	23,    // extended_master_secret
	65281, // renegotiation_info
	10,    // supported_groups
	11,    // ec_point_formats
	35,    // session_ticket
	16,    // alpn
	5,     // status_request
	13,    // signature_algorithms
	18,    // signed_certificate_timestamp
	51,    // key_share
	45,    // psk_key_exchange_modes
	43,    // supported_versions
}

// isGREASEValue checks if a uint16 value matches the TLS GREASE pattern (0x?a?a).
func isGREASEValue(v uint16) bool {
	return v&0x0f0f == 0x0a0a && v>>8 == v&0xff
}

// buildClientHelloSpecFromProfile constructs ClientHelloSpec from a Profile.
// This is a standalone function that can be used by both Dialer and HTTPProxyDialer.
func buildClientHelloSpecFromProfile(profile *Profile) *utls.ClientHelloSpec {
	// Resolve effective values (profile overrides or built-in defaults)
	cipherSuites := defaultCipherSuites
	if profile != nil && len(profile.CipherSuites) > 0 {
		cipherSuites = profile.CipherSuites
	}

	curves := defaultCurves
	if profile != nil && len(profile.Curves) > 0 {
		curves = toUTLSCurves(profile.Curves)
	}

	pointFormats := defaultPointFormats
	if profile != nil && len(profile.PointFormats) > 0 {
		pointFormats = profile.PointFormats
	}

	signatureAlgorithms := defaultSignatureAlgorithms
	if profile != nil && len(profile.SignatureAlgorithms) > 0 {
		signatureAlgorithms = make([]utls.SignatureScheme, len(profile.SignatureAlgorithms))
		for i, s := range profile.SignatureAlgorithms {
			signatureAlgorithms[i] = utls.SignatureScheme(s)
		}
	}

	alpnProtocols := []string{"http/1.1"}
	if profile != nil && len(profile.ALPNProtocols) > 0 {
		alpnProtocols = profile.ALPNProtocols
	}

	supportedVersions := []uint16{utls.VersionTLS13, utls.VersionTLS12}
	if profile != nil && len(profile.SupportedVersions) > 0 {
		// Copy to avoid mutating the shared Profile slice when uTLS replaces
		// GREASE placeholders in place during ApplyPreset.
		supportedVersions = append([]uint16(nil), profile.SupportedVersions...)
	}

	keyShareGroups := defaultKeyShareGroups
	if profile != nil && len(profile.KeyShareGroups) > 0 {
		keyShareGroups = toUTLSCurves(profile.KeyShareGroups)
	}

	pskModes := []uint16{uint16(utls.PskModeDHE)}
	if profile != nil && len(profile.PSKModes) > 0 {
		pskModes = profile.PSKModes
	}

	enableGREASE := profile != nil && profile.EnableGREASE

	// Build key shares
	keyShares := make([]utls.KeyShare, len(keyShareGroups))
	for i, g := range keyShareGroups {
		keyShares[i] = utls.KeyShare{Group: g}
	}

	// Determine extension order
	extOrder := defaultExtensionOrder
	if profile != nil && len(profile.Extensions) > 0 {
		extOrder = profile.Extensions
	}

	// Build extensions list from the ordered IDs.
	// Parametric extensions (curves, sigalgs, etc.) are populated with resolved profile values.
	// Unknown IDs use GenericExtension (sends type ID with empty data).
	extensions := make([]utls.TLSExtension, 0, len(extOrder)+2)
	seenSessionTicket := false
	for _, id := range extOrder {
		if isGREASEValue(id) {
			extensions = append(extensions, &utls.UtlsGREASEExtension{})
			continue
		}
		switch id {
		case 0: // server_name
			extensions = append(extensions, &utls.SNIExtension{})
		case 5: // status_request (OCSP)
			extensions = append(extensions, &utls.StatusRequestExtension{})
		case 10: // supported_groups
			extensions = append(extensions, &utls.SupportedCurvesExtension{Curves: curves})
		case 11: // ec_point_formats
			extensions = append(extensions, &utls.SupportedPointsExtension{SupportedPoints: toUint8s(pointFormats)})
		case 13: // signature_algorithms
			extensions = append(extensions, &utls.SignatureAlgorithmsExtension{SupportedSignatureAlgorithms: signatureAlgorithms})
		case 16: // alpn
			extensions = append(extensions, &utls.ALPNExtension{AlpnProtocols: alpnProtocols})
		case 18: // signed_certificate_timestamp
			extensions = append(extensions, &utls.SCTExtension{})
		case 23: // extended_master_secret
			extensions = append(extensions, &utls.ExtendedMasterSecretExtension{})
		case 35: // session_ticket
			if seenSessionTicket {
				continue
			}
			seenSessionTicket = true
			extensions = append(extensions, &utls.SessionTicketExtension{})
		case 41: // pre_shared_key (session resumption is disabled; never emit empty GenericExtension)
			continue
		case 43: // supported_versions
			extensions = append(extensions, &utls.SupportedVersionsExtension{Versions: supportedVersions})
		case 45: // psk_key_exchange_modes
			extensions = append(extensions, &utls.PSKKeyExchangeModesExtension{Modes: toUint8s(pskModes)})
		case 50: // signature_algorithms_cert
			extensions = append(extensions, &utls.SignatureAlgorithmsCertExtension{SupportedSignatureAlgorithms: signatureAlgorithms})
		case 51: // key_share
			extensions = append(extensions, &utls.KeyShareExtension{KeyShares: keyShares})
		case 0xfe0d: // encrypted_client_hello (ECH, 65037)
			// Send GREASE ECH with random payload — mimics Node.js behavior when no real ECHConfig is available.
			// An empty GenericExtension causes "error decoding message" from servers that validate ECH format.
			extensions = append(extensions, &utls.GREASEEncryptedClientHelloExtension{})
		case 0xff01: // renegotiation_info
			extensions = append(extensions, &utls.RenegotiationInfoExtension{})
		default:
			// Unknown extension — send as GenericExtension (type ID + empty data).
			// This covers encrypt_then_mac(22) and any future extensions.
			extensions = append(extensions, &utls.GenericExtension{Id: id})
		}
	}

	// For default extension order with EnableGREASE, wrap with GREASE bookends
	if enableGREASE && (profile == nil || len(profile.Extensions) == 0) {
		extensions = append([]utls.TLSExtension{&utls.UtlsGREASEExtension{}}, extensions...)
		extensions = append(extensions, &utls.UtlsGREASEExtension{})
	}

	return &utls.ClientHelloSpec{
		CipherSuites:       cipherSuites,
		CompressionMethods: []uint8{0}, // null compression only (standard)
		Extensions:         extensions,
		TLSVersMax:         utls.VersionTLS13,
		TLSVersMin:         utls.VersionTLS10,
	}
}

// toUint8s converts []uint16 to []uint8 (for utls fields that require []uint8).
func toUint8s(vals []uint16) []uint8 {
	out := make([]uint8, len(vals))
	for i, v := range vals {
		out[i] = uint8(v)
	}
	return out
}
