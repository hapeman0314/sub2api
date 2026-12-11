package service

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/codexrelease"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
)

var (
	// ErrCodexWireUnsupportedAccount indicates the target account does not use
	// the OpenAI Codex OAuth / SetupToken wire protocol.
	ErrCodexWireUnsupportedAccount = errors.New("account does not use OpenAI Codex OAuth or SetupToken protocol")
	// ErrCodexWireGeoRefreshFailed indicates an exit-IP / geo probe failure
	// (e.g. broken or unreachable bound proxy, or upstream lookup failure).
	ErrCodexWireGeoRefreshFailed = errors.New("failed to refresh Codex exit IP and geo")
)

// CodexWireGeoRefreshResult is returned by POST /api/v1/admin/accounts/:id/codex-wire-geo/refresh.
type CodexWireGeoRefreshResult struct {
	AccountID         int64  `json:"account_id"`
	Refreshed         bool   `json:"refreshed"`
	ResolvedTimezone  string `json:"resolved_timezone"`
	ResolvedIP        string `json:"resolved_ip"`
	ResolvedAt        string `json:"resolved_at"`
	LocationCity      string `json:"location_city"`
	LocationRegion    string `json:"location_region"`
	LocationCountry   string `json:"location_country"`
	EffectiveTimezone string `json:"effective_timezone"`
	TimezoneSource    string `json:"timezone_source"`
}

// CodexWirePreviewResult is returned by GET /api/v1/admin/accounts/:id/codex-wire-preview.
type CodexWirePreviewResult struct {
	AccountID                   int64                       `json:"account_id"`
	AccountName                 string                      `json:"account_name"`
	Platform                    string                      `json:"platform"`
	Type                        string                      `json:"type"`
	TLS                         CodexWireTLSPreview         `json:"tls"`
	Identity                    CodexWireIdentityPreview    `json:"identity"`
	Compression                 CodexWireCompressionPreview `json:"compression"`
	Geo                         CodexWireGeoPreview         `json:"geo"`
	FingerprintMode             string                      `json:"fingerprint_mode"`
	ChatCompatIdentitySynthesis bool                        `json:"chat_compat_identity_synthesis"`
}

// CodexWireTLSPreview describes the effective outbound TLS fingerprint configuration.
type CodexWireTLSPreview struct {
	Enabled          bool     `json:"enabled"`
	ProfileName      string   `json:"profile_name"`
	ProfileID        *int64   `json:"profile_id"`
	Source           string   `json:"source"`
	ALPN             []string `json:"alpn"`
	GREASE           bool     `json:"grease"`
	CipherSuiteCount int      `json:"cipher_suite_count"`
	CurveCount       int      `json:"curve_count"`
	WSProfileName    string   `json:"ws_profile_name"`
	HTTP2Enabled     bool     `json:"http2_enabled"`
}

// CodexWireIdentityPreview describes the effective outbound Codex client identity headers.
type CodexWireIdentityPreview struct {
	UserAgent            string              `json:"user_agent"`
	Originator           string              `json:"originator"`
	Version              string              `json:"version"`
	Source               string              `json:"source"`
	ForceCodexCLI        bool                `json:"force_codex_cli"`
	SyncedCLIVersion     string              `json:"synced_cli_version"`
	SyncedDesktopVersion string              `json:"synced_desktop_version"`
	ConfiguredProfile    *CodexClientProfile `json:"configured_profile"`
}

// CodexWireCompressionPreview describes the effective Codex request compression setting.
type CodexWireCompressionPreview struct {
	Enabled     bool   `json:"enabled"`
	Encoding    string `json:"encoding"`
	FrameHeader string `json:"frame_header"`
}

// CodexWireGeoPreview describes the account's exit IP, timezone, user_location, and proxy binding.
// It never exposes proxy hostnames, ports, usernames, or passwords.
type CodexWireGeoPreview struct {
	Mode               string `json:"mode"`
	ManualTimezone     string `json:"manual_timezone"`
	EffectiveTimezone  string `json:"effective_timezone"`
	ResolvedTimezone   string `json:"resolved_timezone"`
	ResolvedIP         string `json:"resolved_ip"`
	ResolvedAt         string `json:"resolved_at"`
	LocationCity       string `json:"location_city"`
	LocationRegion     string `json:"location_region"`
	LocationCountry    string `json:"location_country"`
	UserLocationActive bool   `json:"user_location_active"`
	ProxyBound         bool   `json:"proxy_bound"`
	ProxyScheme        string `json:"proxy_scheme"`
}

// CodexWireDiagService provides admin diagnostics for OpenAI Codex wire alignment:
// on-demand exit-IP geo refresh and strictly read-only outbound fingerprint dry-run preview.
type CodexWireDiagService struct {
	accountRepo         AccountRepository
	proxyRepo           ProxyRepository
	tlsFPProfileService *TLSFingerprintProfileService
	settingService      *SettingService
	cfg                 *config.Config
	nowFunc             func() time.Time
}

// NewCodexWireDiagService constructs CodexWireDiagService.
func NewCodexWireDiagService(
	accountRepo AccountRepository,
	proxyRepo ProxyRepository,
	tlsFPProfileService *TLSFingerprintProfileService,
	settingService *SettingService,
	cfg *config.Config,
) *CodexWireDiagService {
	return &CodexWireDiagService{
		accountRepo:         accountRepo,
		proxyRepo:           proxyRepo,
		tlsFPProfileService: tlsFPProfileService,
		settingService:      settingService,
		cfg:                 cfg,
		nowFunc:             time.Now,
	}
}

func isCodexWireSupportedAccount(account *Account) bool {
	if account == nil || !account.UsesOpenAICodexProtocol() {
		return false
	}
	return account.Platform == "" || account.Platform == PlatformOpenAI
}

func (s *CodexWireDiagService) now() time.Time {
	if s != nil && s.nowFunc != nil {
		return s.nowFunc().UTC()
	}
	return time.Now().UTC()
}

// RefreshGeo force-refreshes exit IP, timezone, and city/region/country metadata for an
// OpenAI Codex OAuth/SetupToken account, bypassing the 24h TTL cache and routing strictly
// through the account's bound proxy fail-closed.
func (s *CodexWireDiagService) RefreshGeo(ctx context.Context, accountID int64) (*CodexWireGeoRefreshResult, error) {
	if s == nil || s.accountRepo == nil {
		return nil, errors.New("codex wire diagnostics service is not initialized")
	}
	if accountID <= 0 {
		return nil, fmt.Errorf("%w: account id must be positive", ErrCodexWireUnsupportedAccount)
	}
	account, err := s.accountRepo.GetByID(ctx, accountID)
	if err != nil {
		return nil, err
	}
	if account == nil {
		return nil, ErrAccountNotFound
	}
	if !isCodexWireSupportedAccount(account) {
		return nil, ErrCodexWireUnsupportedAccount
	}

	now := s.now()
	exit, proxyTag, updates, err := forceResolveCodexWireTimezone(ctx, s.accountRepo, s.proxyRepo, account, now)
	if err != nil {
		return nil, err
	}

	// Build a local snapshot with persisted updates applied so effective timezone
	// and source match the real runtime resolvers without mutating caller state.
	snapshot := *account
	snapshot.Extra = maps.Clone(account.Extra)
	if snapshot.Extra == nil {
		snapshot.Extra = make(map[string]any, len(updates))
	}
	for k, v := range updates {
		snapshot.Extra[k] = v
	}

	_, _, effectiveTZ, tzSource := codexWireTimezoneStateForProxyTag(&snapshot, proxyTag)
	resolvedAt, _ := updates[codexWireTimezoneResolvedAtExtraKey].(string)

	return &CodexWireGeoRefreshResult{
		AccountID:         account.ID,
		Refreshed:         true,
		ResolvedTimezone:  strings.TrimSpace(exit.timezone),
		ResolvedIP:        strings.TrimSpace(exit.ip),
		ResolvedAt:        resolvedAt,
		LocationCity:      strings.TrimSpace(exit.city),
		LocationRegion:    strings.TrimSpace(exit.region),
		LocationCountry:   strings.TrimSpace(exit.country),
		EffectiveTimezone: effectiveTZ,
		TimezoneSource:    tzSource,
	}, nil
}

// Preview computes a strictly read-only dry-run snapshot of the outbound Codex wire
// fingerprint (TLS, identity headers, zstd compression, exit geo/timezone, and
// fingerprint mode) using the real production resolvers with zero outbound network calls.
func (s *CodexWireDiagService) Preview(ctx context.Context, accountID int64) (*CodexWirePreviewResult, error) {
	if s == nil || s.accountRepo == nil {
		return nil, errors.New("codex wire diagnostics service is not initialized")
	}
	if accountID <= 0 {
		return nil, fmt.Errorf("%w: account id must be positive", ErrCodexWireUnsupportedAccount)
	}
	account, err := s.accountRepo.GetByID(ctx, accountID)
	if err != nil {
		return nil, err
	}
	if account == nil {
		return nil, ErrAccountNotFound
	}
	if !isCodexWireSupportedAccount(account) {
		return nil, ErrCodexWireUnsupportedAccount
	}

	credentialAccount := account
	if account.IsCredentialShadow() {
		resolved, err := resolveCredentialAccount(ctx, s.accountRepo, account)
		if err != nil {
			return nil, fmt.Errorf("resolve credential account: %w", err)
		}
		credentialAccount = resolved
	}

	return &CodexWirePreviewResult{
		AccountID:                   account.ID,
		AccountName:                 account.Name,
		Platform:                    account.Platform,
		Type:                        account.Type,
		TLS:                         s.buildTLSPreview(account),
		Identity:                    s.buildIdentityPreview(ctx, account, credentialAccount),
		Compression:                 buildCompressionPreview(account),
		Geo:                         s.buildGeoPreview(ctx, account),
		FingerprintMode:             string(account.GetCodexFingerprintMode()),
		ChatCompatIdentitySynthesis: true,
	}, nil
}

func (s *CodexWireDiagService) buildTLSPreview(account *Account) CodexWireTLSPreview {
	http2Enabled := s.cfg != nil && s.cfg.Gateway.OpenAIHTTP2.Enabled
	wsProfileName := tlsfingerprint.CodexWSRustlsProfile().Name
	profile, profileID, source := s.tlsFPProfileService.ResolveOpenAITLSProfileWithSource(account)
	if profile == nil {
		return CodexWireTLSPreview{
			Enabled:          false,
			ProfileName:      "",
			ProfileID:        nil,
			Source:           "disabled",
			ALPN:             []string{},
			GREASE:           false,
			CipherSuiteCount: 0,
			CurveCount:       0,
			WSProfileName:    wsProfileName,
			HTTP2Enabled:     http2Enabled,
		}
	}
	alpn := profile.EffectiveALPNProtocols()
	if !http2Enabled {
		alpn = []string{"http/1.1"}
	}
	return CodexWireTLSPreview{
		Enabled:          true,
		ProfileName:      profile.Name,
		ProfileID:        profileID,
		Source:           source,
		ALPN:             alpn,
		GREASE:           profile.EnableGREASE,
		CipherSuiteCount: profile.EffectiveCipherSuiteCount(),
		CurveCount:       profile.EffectiveCurveCount(),
		WSProfileName:    wsProfileName,
		HTTP2Enabled:     http2Enabled,
	}
}

func (s *CodexWireDiagService) buildIdentityPreview(ctx context.Context, account, credentialAccount *Account) CodexWireIdentityPreview {
	forceCodexCLI := s.cfg != nil && s.cfg.Gateway.ForceCodexCLI
	sourceAccount := credentialAccount
	if sourceAccount == nil {
		sourceAccount = account
	}
	configuredProfile := sourceAccount.CodexClientProfile()

	var (
		identity codexOutboundIdentity
		source   string
	)
	if forceCodexCLI {
		identity = resolveCodexOutboundIdentity("")
		source = "force_codex_cli"
	} else {
		identity = codexClientIdentityFor(account, credentialAccount)
		switch {
		case configuredProfile != nil:
			source = "account_preset"
		case strings.TrimSpace(account.GetOpenAIUserAgent()) != "":
			source = "account_user_agent"
		case func() bool {
			globalProfile, _ := codexGlobalClientProfile()
			return globalProfile != nil
		}():
			source = "global_preset"
		default:
			source = "default_cli"
		}
	}

	syncedCLIVersion := codexClientVersionFromUA(codexCanonicalUserAgent())
	if s.settingService != nil {
		if v := s.settingService.GetOpenAICodexClientVersion(ctx); v != "" {
			syncedCLIVersion = v
		}
	}

	desktopPlatform := codexrelease.MacOS
	if configuredProfile != nil && configuredProfile.Platform != "" {
		desktopPlatform = codexrelease.Platform(configuredProfile.Platform)
	}
	view := s.settingService.GetOpenAICodexClientProfileView(ctx)
	syncedDesktopVersion := view.Desktop[desktopPlatform].Latest.DesktopVersion

	return CodexWireIdentityPreview{
		UserAgent:            identity.userAgent,
		Originator:           identity.originator,
		Version:              identity.version,
		Source:               source,
		ForceCodexCLI:        forceCodexCLI,
		SyncedCLIVersion:     syncedCLIVersion,
		SyncedDesktopVersion: syncedDesktopVersion,
		ConfiguredProfile:    configuredProfile,
	}
}

func buildCompressionPreview(account *Account) CodexWireCompressionPreview {
	if !account.IsCodexRequestCompressionEnabled() {
		return CodexWireCompressionPreview{
			Enabled:     false,
			Encoding:    "none",
			FrameHeader: "",
		}
	}
	headerBytes := make([]byte, 0, len(codexZstdFrameMagic)+len(codexZstdStreamFrameHeader))
	headerBytes = append(headerBytes, codexZstdFrameMagic...)
	headerBytes = append(headerBytes, codexZstdStreamFrameHeader...)
	parts := make([]string, len(headerBytes))
	for i, b := range headerBytes {
		parts[i] = fmt.Sprintf("%02x", b)
	}
	return CodexWireCompressionPreview{
		Enabled:     true,
		Encoding:    codexRequestContentEncoding,
		FrameHeader: strings.Join(parts, " "),
	}
}

func (s *CodexWireDiagService) buildGeoPreview(ctx context.Context, account *Account) CodexWireGeoPreview {
	proxyBound := account.ProxyID != nil
	proxyScheme := "direct"
	proxyTag := "none"

	if proxyBound {
		proxyScheme = "unknown"
		proxyTag = ""
		proxy := s.loadAccountProxyReadOnly(ctx, account)
		if proxy != nil {
			proxyScheme = extractProxyScheme(proxy)
			proxyTag = codexWireTimezoneProxyTagFor(account.ProxyID, proxy.URL())
		}
	}

	mode, manualTZ, effectiveTZ, _ := codexWireTimezoneStateForProxyTag(account, proxyTag)
	_, _, _, hasGeo := codexWireLocationForProxyTag(account, proxyTag)

	return CodexWireGeoPreview{
		Mode:               mode,
		ManualTimezone:     manualTZ,
		EffectiveTimezone:  effectiveTZ,
		ResolvedTimezone:   strings.TrimSpace(account.GetExtraString(codexWireTimezoneResolvedExtraKey)),
		ResolvedIP:         strings.TrimSpace(account.GetExtraString(codexWireTimezoneResolvedIPExtraKey)),
		ResolvedAt:         strings.TrimSpace(account.GetExtraString(codexWireTimezoneResolvedAtExtraKey)),
		LocationCity:       strings.TrimSpace(account.GetExtraString(codexWireLocationCityExtraKey)),
		LocationRegion:     strings.TrimSpace(account.GetExtraString(codexWireLocationRegionExtraKey)),
		LocationCountry:    strings.TrimSpace(account.GetExtraString(codexWireLocationCountryExtraKey)),
		UserLocationActive: effectiveTZ != "" && hasGeo,
		ProxyBound:         proxyBound,
		ProxyScheme:        proxyScheme,
	}
}

func (s *CodexWireDiagService) loadAccountProxyReadOnly(ctx context.Context, account *Account) *Proxy {
	if account == nil || account.ProxyID == nil {
		return nil
	}
	if account.Proxy != nil && (account.Proxy.ID == 0 || account.Proxy.ID == *account.ProxyID) {
		return account.Proxy
	}
	if s.proxyRepo == nil {
		return nil
	}
	proxy, err := s.proxyRepo.GetByID(ctx, *account.ProxyID)
	if err != nil {
		return nil
	}
	return proxy
}

func extractProxyScheme(proxy *Proxy) string {
	if proxy == nil {
		return "unknown"
	}
	if proto := strings.ToLower(strings.TrimSpace(proxy.Protocol)); proto != "" {
		return proto
	}
	if parsed, err := url.Parse(proxy.URL()); err == nil && parsed != nil {
		if scheme := strings.ToLower(strings.TrimSpace(parsed.Scheme)); scheme != "" {
			return scheme
		}
	}
	return "unknown"
}

// codexWireTimezoneStateForProxyTag computes the timezone mode ("auto" | "off" | "manual"),
// manual override (if valid), effective outbound timezone, and timezone source
// ("auto_resolved" | "manual" | "off" | "unresolved").
func codexWireTimezoneStateForProxyTag(account *Account, proxyTag string) (mode, manualTZ, effectiveTZ, source string) {
	rawOverride := strings.TrimSpace(account.GetExtraString(codexWireTimezoneExtraKey))
	if isCodexWireTimezoneOptedOut(rawOverride) {
		return "off", "", "", "off"
	}
	if rawOverride != "" {
		if _, err := codexWireTimezoneLocation(rawOverride); err == nil {
			return "manual", rawOverride, rawOverride, "manual"
		}
	}
	effectiveTZ = codexWireTimezoneNameForProxyTag(account, proxyTag)
	if effectiveTZ != "" {
		return "auto", "", effectiveTZ, "auto_resolved"
	}
	return "auto", "", "", "unresolved"
}
