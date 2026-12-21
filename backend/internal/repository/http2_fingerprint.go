package repository

import (
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/imroc/req/v3"
	reqhttp2 "github.com/imroc/req/v3/http2"
)

const (
	http2PseudoHeaderOrderKey = req.PseudoHeaderOderKey
	http2HeaderOrderKey       = req.HeaderOderKey
)

// Akamai HTTP/2 fingerprint presets aligned with upstream TLS profiles.
// Replacing Go's default x/net/http2 settings (SETTINGS 2:0;4:4194304;5:16384;6:10485760,
// stream-0 WINDOW_UPDATE 1073741824, pseudo-header order a,m,p,s) prevents instant
// TLS-vs-H2 stack mismatch detection by Cloudflare and API gateways.
var (
	// codexHTTP2Settings mirrors Rust reqwest / hyper + h2 default client settings.
	codexHTTP2Settings = []reqhttp2.Setting{
		{ID: reqhttp2.SettingEnablePush, Val: 0},
		{ID: reqhttp2.SettingInitialWindowSize, Val: 2097152}, // 2 MiB stream window
		{ID: reqhttp2.SettingMaxFrameSize, Val: 16384},
	}
	// codexHTTP2ConnectionFlow sets initial stream-0 WINDOW_UPDATE increment to reach 5 MiB (5242880 - 65535).
	codexHTTP2ConnectionFlow    uint32 = 5177345
	codexHTTP2PseudoHeaderOrder        = []string{":method", ":scheme", ":authority", ":path"}
	// codexHTTP2HeaderOrder emits Codex/reqwest-aligned non-alphabetical HTTP/2 header order
	// so wire frames do not expose Go net/http's deterministic lexicographical header sort.
	codexHTTP2HeaderOrder = []string{
		"originator",
		"version",
		"user-agent",
		"openai-beta",
		"session_id",
		"chatgpt-account-id",
		"authorization",
		"accept",
		"content-type",
		"content-encoding",
		"x-codex-turn-state",
		"x-codex-turn-metadata",
		"x-codex-window-id",
		"x-codex-installation-id",
		"x-codex-beta-features",
		"x-client-request-id",
		"accept-language",
		"accept-encoding",
		"content-length",
	}

	// nodeJSHTTP2Settings mirrors Node.js (undici/nghttp2) client defaults:
	// 4 KiB HPACK table, 65535 initial stream window, 16 KiB max frame size,
	// avoiding Chrome's 6 MiB stream window (6291456) and 15 MiB flow update (15663105).
	nodeJSHTTP2Settings = []reqhttp2.Setting{
		{ID: reqhttp2.SettingHeaderTableSize, Val: 4096},
		{ID: reqhttp2.SettingEnablePush, Val: 0},
		{ID: reqhttp2.SettingMaxConcurrentStreams, Val: 100},
		{ID: reqhttp2.SettingInitialWindowSize, Val: 65535},
		{ID: reqhttp2.SettingMaxFrameSize, Val: 16384},
	}
	// imroc/req/v3 falls back to Go's 1 GiB (1073741824) initial WINDOW_UPDATE when
	// ConnectionFlow < 1, so use a modest non-zero increment matching nghttp2's 64 KiB
	// baseline window rather than Chrome's 15663105 or Go's 1073741824.
	nodeJSHTTP2ConnectionFlow    uint32 = 65535
	nodeJSHTTP2PseudoHeaderOrder        = []string{":method", ":path", ":scheme", ":authority"}
)

func isCodexRustlsTLSProfile(profile *tlsfingerprint.Profile) bool {
	if profile == nil {
		return false
	}
	lower := strings.ToLower(strings.TrimSpace(profile.Name))
	return strings.Contains(lower, "codex") || strings.Contains(lower, "rustls")
}

func applyCodexHTTP2Fingerprint(t *req.Transport) []string {
	if t == nil {
		return nil
	}
	t.SetHTTP2SettingsFrame(codexHTTP2Settings...).
		SetHTTP2ConnectionFlow(codexHTTP2ConnectionFlow)
	return append([]string(nil), codexHTTP2PseudoHeaderOrder...)
}

func codexHTTP2HeaderOrderForProfile(profile *tlsfingerprint.Profile) []string {
	if !isCodexRustlsTLSProfile(profile) {
		return nil
	}
	return append([]string(nil), codexHTTP2HeaderOrder...)
}

func applyHTTP2FingerprintForProfile(t *req.Transport, profile *tlsfingerprint.Profile) []string {
	if t == nil {
		return nil
	}
	if isCodexRustlsTLSProfile(profile) {
		return applyCodexHTTP2Fingerprint(t)
	}
	t.SetHTTP2SettingsFrame(nodeJSHTTP2Settings...).
		SetHTTP2ConnectionFlow(nodeJSHTTP2ConnectionFlow)
	return append([]string(nil), nodeJSHTTP2PseudoHeaderOrder...)
}
