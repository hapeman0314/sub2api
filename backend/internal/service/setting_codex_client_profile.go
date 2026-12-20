package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/codexrelease"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/gin-gonic/gin"
)

// Codex 客户端身份预设：Desktop / CLI × macOS / Windows / Linux。
// 优先级：账号 extra.codex_client_profile → 账号自定义 UA → 全局预设 → 全局自定义 UA / 规范 CLI。
// 为保持存量账号与现有部署 100% 向后兼容，未配置全局预设时继续沿用既有规范 CLI 身份链；
// 仅当显式配置了账号级或全局级预设时，才按预设拼出对应客户端/系统指纹（保留 Desktop 尾组应用版本，
// 不被 CLI 版本链改写）。
const (
	CodexClientProfileExtraKey         = "codex_client_profile"
	SettingKeyOpenAICodexClientProfile = "openai_codex_client_profile"
	SettingKeyOpenAICodexReleases      = "openai_codex_releases"

	codexMaxVersionLag         = 10
	codexReleaseHistoryLimit   = codexMaxVersionLag + 1
	codexDesktopOriginator     = "Codex Desktop"
	codexExecOriginator        = "codex_exec"
	codexClientProfileCacheTTL = 60 * time.Second
	codexClientProfileErrorTTL = 5 * time.Second
	codexClientProfileDBTimout = 3 * time.Second
)

var codexReleasePlatforms = []codexrelease.Platform{
	codexrelease.MacOS,
	codexrelease.Windows,
	codexrelease.Linux,
}

// CodexClientProfile 是一份完整的客户端身份预设；可选字段留空时回退到平台默认值。
type CodexClientProfile struct {
	Client         string `json:"client"`
	Platform       string `json:"platform"`
	CLIEntry       string `json:"cliEntry,omitempty"`
	VersionMode    string `json:"versionMode"`
	VersionLag     int    `json:"versionLag,omitempty"`
	OSType         string `json:"osType,omitempty"`
	OSVersion      string `json:"osVersion,omitempty"`
	Arch           string `json:"arch,omitempty"`
	Terminal       string `json:"terminal,omitempty"`
	CodexVersion   string `json:"codexVersion,omitempty"`
	DesktopVersion string `json:"desktopVersion,omitempty"`
}

type codexPlatformDefault struct{ osType, osVersion, arch string }

// codexPlatformDefaults 的系统版本仅在尚未同步成功过时兜底（同步见 codexrelease.CheckOSVersion）；
// Linux 按真机 os_info 报发行版 Ubuntu。
var codexPlatformDefaults = map[string]codexPlatformDefault{
	"macos":   {"Mac OS", "26.7.1", "arm64"},
	"windows": {"Windows", "10.0.26200", "x86_64"},
	"linux":   {"Ubuntu", "26.4.0", "x86_64"},
}

// codexDesktopReleaseSeeds 在尚无官方安装包核验记录时兜底（首次检查前或官方源不可达）；
// 不带制品标识，首次检查必然完整核验一次。
var codexDesktopReleaseSeeds = map[codexrelease.Platform]codexrelease.Release{
	codexrelease.MacOS:   {CoreVersion: "0.163.0-alpha.11.2", DesktopVersion: "26.1016.62342", DesktopBuild: "21477"},
	codexrelease.Windows: {CoreVersion: "0.163.0-alpha.11.2", DesktopVersion: "26.1016.62342", DesktopBuild: "21477"},
	codexrelease.Linux:   {CoreVersion: "0.163.0-alpha.11.1", DesktopVersion: "26.1016.61520", DesktopBuild: "21421"},
}

type codexPlatformReleases struct {
	History   []codexrelease.Release `json:"history,omitempty"`
	CheckedAt *time.Time             `json:"checked_at,omitempty"`
	Error     string                 `json:"error,omitempty"`
}

// codexOSRelease 记录同步到的最新系统版本；失败只记 CheckedAt/Error，保留上次成功的 Version/VerifiedAt。
type codexOSRelease struct {
	Version    string     `json:"version,omitempty"`
	VerifiedAt *time.Time `json:"verified_at,omitempty"`
	CheckedAt  *time.Time `json:"checked_at,omitempty"`
	Error      string     `json:"error,omitempty"`
}

// codexReleaseState 持久化在 settings（各实例各自检查，写回前按 merge 合并）；发布后只读，更新换新值。
type codexReleaseState struct {
	Desktop map[codexrelease.Platform]codexPlatformReleases `json:"desktop"`
	CLI     []string                                        `json:"cli,omitempty"`
	OS      map[codexrelease.Platform]codexOSRelease        `json:"os,omitempty"`
}

// platformDefaults 返回预设未覆盖时的平台默认系统字段：系统版本优先取同步值，未同步过用内置值。
func (s *codexReleaseState) platformDefaults(platform string) codexPlatformDefault {
	defaults := codexPlatformDefaults[platform]
	if s != nil {
		if version := s.OS[codexrelease.Platform(platform)].Version; version != "" {
			defaults.osVersion = version
		}
	}
	return defaults
}

// desktopHistory 返回指定平台的核验发布历史（新的在前）；尚无记录时回退到内置种子。
func (s *codexReleaseState) desktopHistory(platform codexrelease.Platform) []codexrelease.Release {
	if s != nil && len(s.Desktop[platform].History) > 0 {
		return s.Desktop[platform].History
	}
	return []codexrelease.Release{codexDesktopReleaseSeeds[platform]}
}

// cliVersions 返回当前生效的 CLI 版本（面板覆写 → GitHub 同步 → 编译期常量）及观察到的历史版本，
// 供滞后档位使用。
func (s *codexReleaseState) cliVersions() []string {
	versions := []string{codexClientVersionFromUA(codexCanonicalUserAgent())}
	if s != nil {
		for _, version := range s.CLI {
			if normalized := NormalizeCodexClientVersion(version); normalized != "" &&
				CompareVersions(normalized, versions[len(versions)-1]) < 0 {
				versions = append(versions, normalized)
			}
		}
	}
	return versions
}

// merge 合并两份发布状态：Desktop 取构建号更新者、CLI 取版本更新者、OS 取成功时间更晚者，
// 确保多实例并发同步时版本只向前推进，不倒退。
func (s codexReleaseState) merge(other codexReleaseState) codexReleaseState {
	osVersions := maps.Clone(s.OS)
	for platform, entry := range other.OS {
		if current := osVersions[platform]; entry.VerifiedAt != nil &&
			(current.VerifiedAt == nil || entry.VerifiedAt.After(*current.VerifiedAt)) {
			if osVersions == nil {
				osVersions = map[codexrelease.Platform]codexOSRelease{}
			}
			osVersions[platform] = entry
		}
	}
	s.OS = osVersions

	desktop := maps.Clone(s.Desktop)
	if desktop == nil {
		desktop = map[codexrelease.Platform]codexPlatformReleases{}
	}
	for platform, entry := range other.Desktop {
		if entry.latestBuild() > desktop[platform].latestBuild() {
			desktop[platform] = entry
		}
	}
	s.Desktop = desktop

	if len(other.CLI) > 0 && (len(s.CLI) == 0 || CompareVersions(other.CLI[0], s.CLI[0]) > 0) {
		s.CLI = append([]string(nil), other.CLI...)
	}
	return s
}

func (p codexPlatformReleases) latestBuild() uint64 {
	if len(p.History) == 0 {
		return 0
	}
	return codexrelease.BuildSequence(p.History[0].DesktopBuild)
}

// accept 只接受更新的构建；同构建重查只刷新制品标识，版本却变了视为异常并拒绝。
func (p codexPlatformReleases) accept(next codexrelease.Release) (codexPlatformReleases, error) {
	build := codexrelease.BuildSequence(next.DesktopBuild)
	if build == 0 || !codexCoreVersionOK(next.CoreVersion) {
		return p, codexrelease.ErrInvalidArtifact
	}
	older := p.History
	if len(older) > 0 {
		current := older[0]
		switch verified := p.latestBuild(); {
		case build < verified:
			return p, fmt.Errorf("official build %d is older than the verified build %d", build, verified)
		case build == verified && (next.CoreVersion != current.CoreVersion || next.DesktopVersion != current.DesktopVersion):
			return p, fmt.Errorf("official build %d changed versions without a new build", build)
		case build == verified:
			older = older[1:]
		}
	}
	history := make([]codexrelease.Release, 0, min(len(older)+1, codexReleaseHistoryLimit))
	history = append(history, next)
	history = append(history, older...)
	p.History = history[:min(len(history), codexReleaseHistoryLimit)]
	return p, nil
}

// ParseCodexClientProfile 严格解码并校验一份 Codex 客户端身份预设（管理端提交或账号 extra 存量值）。
func ParseCodexClientProfile(raw any) (*CodexClientProfile, error) {
	if raw == nil {
		return nil, errors.New("invalid codex client profile: nil value")
	}
	data, ok := raw.(json.RawMessage)
	if !ok {
		switch v := raw.(type) {
		case []byte:
			data = v
		case string:
			data = []byte(v)
		default:
			var err error
			if data, err = json.Marshal(raw); err != nil {
				return nil, err
			}
		}
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var profile CodexClientProfile
	if err := decoder.Decode(&profile); err != nil {
		return nil, fmt.Errorf("invalid codex client profile: %w", err)
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("invalid codex client profile: trailing data after the object")
	}
	if err := profile.Validate(); err != nil {
		return nil, err
	}
	return &profile, nil
}

// Validate 校验预设字段的取值范围、组合约束与 HTTP 头安全字符集。
func (p *CodexClientProfile) Validate() error {
	if p == nil {
		return errors.New("profile is required")
	}
	if p.Client != "desktop" && p.Client != "cli" {
		return errors.New("client must be desktop or cli")
	}
	if _, ok := codexPlatformDefaults[p.Platform]; !ok {
		return errors.New("platform must be macos, windows or linux")
	}
	if p.CLIEntry != "" && (p.CLIEntry != "exec" || p.Client != "cli") {
		return errors.New("cliEntry is only exec, and only for the cli client")
	}
	for name, value := range map[string]string{
		"osType":    p.OSType,
		"osVersion": p.OSVersion,
		"arch":      p.Arch,
		"terminal":  p.Terminal,
	} {
		if value != "" && !codexProfileTokenOK(value) {
			return fmt.Errorf("%s must be 1-128 printable ASCII characters without ( ) ; \\ or edge spaces", name)
		}
	}
	switch p.VersionMode {
	case "latest":
		if p.CodexVersion != "" || p.DesktopVersion != "" {
			return errors.New("latest mode takes no fixed versions")
		}
		if p.VersionLag < 0 || p.VersionLag > codexMaxVersionLag {
			return fmt.Errorf("versionLag must be 0-%d", codexMaxVersionLag)
		}
	case "fixed":
		if p.VersionLag != 0 {
			return errors.New("versionLag only applies to latest mode")
		}
		if !codexCoreVersionOK(p.CodexVersion) {
			return fmt.Errorf("codexVersion must be a Codex core version not below %s", codexUpstreamMinVersion)
		}
		if p.Client == "desktop" && !codexrelease.IsDesktopVersion(p.DesktopVersion) {
			return errors.New("desktopVersion must look like 26.1016.62342")
		}
		if p.Client == "cli" && p.DesktopVersion != "" {
			return errors.New("the cli client has no desktopVersion")
		}
	default:
		return errors.New("versionMode must be latest or fixed")
	}
	return nil
}

// codexCoreVersionOK 判定 core 版本号是否合法且不低于上游最低门槛；
// 门槛版本自身的预发布（如 0.144.0-alpha.1）按 semver 低于 0.144.0，同样拒绝。
func codexCoreVersionOK(version string) bool {
	if version == "" || NormalizeCodexClientVersion(version) != version {
		return false
	}
	order := CompareVersions(version, codexUpstreamMinVersion)
	return order > 0 || order == 0 && version == codexUpstreamMinVersion
}

func codexProfileTokenOK(value string) bool {
	if len(value) > 128 || strings.TrimSpace(value) != value || strings.ContainsAny(value, "();\\") {
		return false
	}
	for i := 0; i < len(value); i++ {
		if value[i] < 32 || value[i] > 126 {
			return false
		}
	}
	return true
}

// Originator 返回该预设对应的 Codex originator。
func (p *CodexClientProfile) Originator() string {
	switch {
	case p.Client == "desktop":
		return codexDesktopOriginator
	case p.CLIEntry == "exec":
		return codexExecOriginator
	}
	return "codex_cli_rs"
}

// identity 拼出与真实客户端同形的身份三元组：
// UA `{originator}/{core} ({os} {ver}; {arch}) {terminal}`，
// Desktop 追加 `(Codex Desktop; {应用版本})`，exec 追加 `(codex_exec; {core})`；version 头等于 core。
func (p *CodexClientProfile) identity(releases *codexReleaseState) codexOutboundIdentity {
	core, app := p.versions(releases)
	defaults := releases.platformDefaults(p.Platform)
	originator := p.Originator()
	ua := fmt.Sprintf("%s/%s (%s %s; %s) %s", originator, core,
		firstNonEmpty(p.OSType, defaults.osType),
		firstNonEmpty(p.OSVersion, defaults.osVersion),
		firstNonEmpty(p.Arch, defaults.arch),
		firstNonEmpty(p.Terminal, "unknown"))
	switch originator {
	case codexDesktopOriginator:
		ua += " (" + codexDesktopOriginator + "; " + app + ")"
	case codexExecOriginator:
		ua += " (" + codexExecOriginator + "; " + core + ")"
	}
	return codexOutboundIdentity{userAgent: ua, originator: originator, version: core}
}

// versions：fixed 返回配置值；latest 取官方发布历史第 versionLag 项，历史不足时取最旧一项。
func (p *CodexClientProfile) versions(releases *codexReleaseState) (core, app string) {
	if p.VersionMode == "fixed" {
		return p.CodexVersion, p.DesktopVersion
	}
	if p.Client == "desktop" {
		history := releases.desktopHistory(codexrelease.Platform(p.Platform))
		release := history[min(p.VersionLag, len(history)-1)]
		return release.CoreVersion, release.DesktopVersion
	}
	versions := releases.cliVersions()
	return versions[min(p.VersionLag, len(versions)-1)], ""
}

// CodexClientProfile 返回账号自己的客户端身份预设；未配置、非 OpenAI 或存量值非法时返回 nil（安全回退）。
func (a *Account) CodexClientProfile() *CodexClientProfile {
	if a == nil || !a.IsOpenAI() || a.Extra == nil || a.Extra[CodexClientProfileExtraKey] == nil {
		return nil
	}
	profile, err := ParseCodexClientProfile(a.Extra[CodexClientProfileExtraKey])
	if err != nil {
		return nil
	}
	return profile
}

// ValidateCodexClientProfileExtra 校验管理端提交的 extra.codex_client_profile（null 表示清除）。
// 仅 OpenAI OAuth / setup-token 母账号支持预设；Spark 影子行沿用母账号预设。
func ValidateCodexClientProfileExtra(account *Account, extra map[string]any) error {
	if extra == nil {
		return nil
	}
	raw := extra[CodexClientProfileExtraKey]
	if raw == nil {
		return nil
	}
	if account == nil || !account.IsOpenAIOAuthLike() {
		return infraerrors.New(http.StatusBadRequest, "CODEX_CLIENT_PROFILE_INVALID", "Codex client profile requires an OpenAI OAuth or setup-token account")
	}
	if account.IsShadow() {
		return infraerrors.New(http.StatusBadRequest, "CODEX_CLIENT_PROFILE_INVALID", "set the Codex client profile on the parent account; a spark shadow uses the parent's")
	}
	if _, err := ParseCodexClientProfile(raw); err != nil {
		return infraerrors.New(http.StatusBadRequest, "CODEX_CLIENT_PROFILE_INVALID", err.Error())
	}
	return nil
}

// codexProfileRuntime 是发布给热路径的只读快照：全局预设与官方发布状态。
type codexProfileRuntime struct {
	global   *CodexClientProfile
	releases *codexReleaseState
}

var codexProfileRuntimeState atomic.Pointer[codexProfileRuntime]

func codexPublishedReleases() *codexReleaseState {
	if rt := codexProfileRuntimeState.Load(); rt != nil {
		return rt.releases
	}
	return nil
}

// codexGlobalClientProfile 返回显式配置的全局预设及其对应的发布状态；
// 未显式配置全局预设时返回 nil，使默认出站路径 100% 保持既有规范 CLI 身份链。
func codexGlobalClientProfile() (*CodexClientProfile, *codexReleaseState) {
	rt := codexProfileRuntimeState.Load()
	if rt == nil || rt.global == nil {
		return nil, nil
	}
	return rt.global, rt.releases
}

func publishCodexProfileRuntime(global *CodexClientProfile, releases *codexReleaseState) {
	var stateCopy *codexReleaseState
	if releases != nil {
		cp := *releases
		stateCopy = &cp
	}
	codexProfileRuntimeState.Store(&codexProfileRuntime{
		global:   global,
		releases: stateCopy,
	})
}

// codexClientIdentityFor 解析账号的出站身份：凭据行预设 → account 自定义 UA → 全局预设 → 规范 CLI。
// 当 credential 为空时回退到 account；影子行传母账号作为 credential 即可共享母账号预设。
func codexClientIdentityFor(account, credential *Account) codexOutboundIdentity {
	source := credential
	if source == nil {
		source = account
	}
	if profile := source.CodexClientProfile(); profile != nil {
		return profile.identity(codexPublishedReleases())
	}
	var customUA string
	if account != nil {
		customUA = account.GetOpenAIUserAgent()
	}
	return resolveCodexOutboundIdentity(customUA)
}

// CodexClientIdentityForAccount 是 codexClientIdentityFor 的导出版本，供跨包或调用方获取账号的
// 自洽出站身份三元组（userAgent, originator, version）。
func CodexClientIdentityForAccount(account, credential *Account) (userAgent, originator, version string) {
	identity := codexClientIdentityFor(account, credential)
	return identity.userAgent, identity.originator, identity.version
}

// enforceCodexClientIdentityHeaders 按账号预设收口出站身份头；未配置账号预设时沿用
// enforceCodexIdentityHeadersWithUA(h, account.GetOpenAIUserAgent())，保持完全向后兼容。
func enforceCodexClientIdentityHeaders(h http.Header, account, credential *Account) {
	source := credential
	if source == nil {
		source = account
	}
	profile := source.CodexClientProfile()
	if profile == nil {
		var customUA string
		if account != nil {
			customUA = account.GetOpenAIUserAgent()
		}
		enforceCodexIdentityHeadersWithUA(h, customUA)
		return
	}
	if h == nil || h.Get("originator") == "" {
		return
	}
	identity := profile.identity(codexPublishedReleases())
	if !codexIdentityEnforcement.Load() {
		h.Set("user-agent", identity.userAgent)
		pairCodexIdentityHeaders(h)
		return
	}
	enforceResolvedCodexIdentity(h, identity)
}

// enforceCodexClientIdentity 是推理面（HTTP / 透传 / WS / alpha search / count_tokens）的统一身份收口：
// 开启 ForceCodexCLI 时跳过账号预设与自定义 UA，使用全局规范身份；
// 否则优先采用凭据行（影子行回溯到母账号）的 codex_client_profile 预设，
// 未配置时平滑退回 enforceCodexIdentityHeadersWithUA(h, account.GetOpenAIUserAgent())。
func (s *OpenAIGatewayService) enforceCodexClientIdentity(c *gin.Context, h http.Header, account *Account) {
	if s != nil && s.cfg != nil && s.cfg.Gateway.ForceCodexCLI {
		enforceCodexIdentityHeaders(h)
		return
	}
	enforceCodexClientIdentityHeaders(h, account, codexAccountIdentitySource(c, account))
}

// resolveCodexClientIdentity 解析推理面使用的出站身份三元组，遵循与 enforceCodexClientIdentity
// 相同的 ForceCodexCLI 与凭据行预设优先级。
func (s *OpenAIGatewayService) resolveCodexClientIdentity(c *gin.Context, account *Account) codexOutboundIdentity {
	if s != nil && s.cfg != nil && s.cfg.Gateway.ForceCodexCLI {
		return resolveCodexOutboundIdentity("")
	}
	return codexClientIdentityFor(account, codexAccountIdentitySource(c, account))
}

// CodexClientIdentityPreview 是一份身份解析预览结果。
type CodexClientIdentityPreview struct {
	UserAgent  string `json:"user_agent"`
	Originator string `json:"originator"`
	Version    string `json:"version"`
	// Source: profile（全局预设）/ canonical_cli（默认规范 CLI 或全局自定义 UA）。
	Source string `json:"source,omitempty"`
}

// CodexClientProfilePreset 描述一个可选预设及其当前平台默认值。
type CodexClientProfilePreset struct {
	Profile    CodexClientProfile `json:"profile"`
	Originator string             `json:"originator"`
	OSType     string             `json:"os_type"`
	OSVersion  string             `json:"os_version"`
	Arch       string             `json:"arch"`
	Terminal   string             `json:"terminal"`
}

// CodexPlatformReleaseStatus 描述单个平台官方 Desktop 安装包的发现状态。
type CodexPlatformReleaseStatus struct {
	Latest    codexrelease.Release   `json:"latest"`
	Verified  bool                   `json:"verified"`
	History   []codexrelease.Release `json:"history"`
	CheckedAt *time.Time             `json:"checked_at,omitempty"`
	Error     string                 `json:"error,omitempty"`
}

// CodexOSVersionStatus 描述单个平台最新系统版本的同步状态。
type CodexOSVersionStatus struct {
	OSType     string     `json:"os_type"`
	Version    string     `json:"version"`
	Synced     bool       `json:"synced"`
	VerifiedAt *time.Time `json:"verified_at,omitempty"`
	CheckedAt  *time.Time `json:"checked_at,omitempty"`
	Error      string     `json:"error,omitempty"`
}

// CodexClientProfileView 汇总全局预设、生效身份、可选预设列表与官方版本/系统发现状态。
type CodexClientProfileView struct {
	Global        *CodexClientProfile                                  `json:"global"`
	Effective     CodexClientIdentityPreview                           `json:"effective"`
	Fallback      CodexClientIdentityPreview                           `json:"fallback"`
	Presets       []CodexClientProfilePreset                           `json:"presets"`
	MaxVersionLag int                                                  `json:"max_version_lag"`
	Refreshing    bool                                                 `json:"refreshing"`
	Desktop       map[codexrelease.Platform]CodexPlatformReleaseStatus `json:"desktop"`
	CLI           []string                                             `json:"cli"`
	OS            map[codexrelease.Platform]CodexOSVersionStatus       `json:"os"`
}

func previewCodexIdentity(identity codexOutboundIdentity) CodexClientIdentityPreview {
	return CodexClientIdentityPreview{
		UserAgent:  identity.userAgent,
		Originator: identity.originator,
		Version:    identity.version,
	}
}

type cachedOpenAICodexClientProfile struct {
	profile   *CodexClientProfile
	expiresAt int64
}

// GetOpenAICodexClientProfile 读取全局 Codex 客户端身份预设（带进程内 TTL 缓存）；
// 未配置、非法或读取失败时返回 nil（安全回退到规范 CLI 身份链）。
func (s *SettingService) GetOpenAICodexClientProfile(ctx context.Context) *CodexClientProfile {
	if s == nil || s.settingRepo == nil {
		return nil
	}
	if cached, ok := s.openAICodexClientProfileCache.Load().(*cachedOpenAICodexClientProfile); ok && cached != nil {
		if time.Now().UnixNano() < cached.expiresAt {
			return cached.profile
		}
	}
	result, _, _ := s.openAICodexClientProfileSF.Do(SettingKeyOpenAICodexClientProfile, func() (any, error) {
		if cached, ok := s.openAICodexClientProfileCache.Load().(*cachedOpenAICodexClientProfile); ok && cached != nil {
			if time.Now().UnixNano() < cached.expiresAt {
				return cached.profile, nil
			}
		}
		if ctx == nil {
			ctx = context.Background()
		}
		dbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), codexClientProfileDBTimout)
		defer cancel()
		raw, err := s.settingRepo.GetValue(dbCtx, SettingKeyOpenAICodexClientProfile)
		if err != nil {
			if errors.Is(err, ErrSettingNotFound) {
				s.openAICodexClientProfileCache.Store(&cachedOpenAICodexClientProfile{
					profile:   nil,
					expiresAt: time.Now().Add(codexClientProfileCacheTTL).UnixNano(),
				})
				return (*CodexClientProfile)(nil), nil
			}
			slog.Warn("failed to get openai codex client profile setting", "error", err)
			s.openAICodexClientProfileCache.Store(&cachedOpenAICodexClientProfile{
				profile:   nil,
				expiresAt: time.Now().Add(codexClientProfileErrorTTL).UnixNano(),
			})
			return (*CodexClientProfile)(nil), nil
		}
		var profile *CodexClientProfile
		if trimmed := strings.TrimSpace(raw); trimmed != "" {
			if parsed, parseErr := ParseCodexClientProfile(json.RawMessage(trimmed)); parseErr != nil {
				slog.Warn("invalid openai codex client profile setting ignored", "error", parseErr)
			} else {
				profile = parsed
			}
		}
		s.openAICodexClientProfileCache.Store(&cachedOpenAICodexClientProfile{
			profile:   profile,
			expiresAt: time.Now().Add(codexClientProfileCacheTTL).UnixNano(),
		})
		return profile, nil
	})
	if profile, ok := result.(*CodexClientProfile); ok {
		return profile
	}
	return nil
}

// InvalidateOpenAICodexClientProfileCache 清除全局预设缓存，下次读取回源。
func (s *SettingService) InvalidateOpenAICodexClientProfileCache() {
	if s == nil {
		return
	}
	s.openAICodexClientProfileSF.Forget(SettingKeyOpenAICodexClientProfile)
	s.openAICodexClientProfileCache.Store((*cachedOpenAICodexClientProfile)(nil))
}

// SaveOpenAICodexClientProfile 校验并保存全局 Codex 客户端预设（空或 null 清除并回到默认 CLI 链），
// 同时立即刷新进程内缓存与运行时快照。
func (s *SettingService) SaveOpenAICodexClientProfile(ctx context.Context, raw json.RawMessage) error {
	if s == nil || s.settingRepo == nil {
		return infraerrors.New(http.StatusServiceUnavailable, "SETTING_SERVICE_UNAVAILABLE", "setting service is unavailable")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	var (
		profile *CodexClientProfile
		value   string
	)
	if trimmed := strings.TrimSpace(string(raw)); trimmed != "" && trimmed != "null" {
		parsed, err := ParseCodexClientProfile(raw)
		if err != nil {
			return infraerrors.New(http.StatusBadRequest, "CODEX_CLIENT_PROFILE_INVALID", err.Error())
		}
		data, err := json.Marshal(parsed)
		if err != nil {
			return err
		}
		profile = parsed
		value = string(data)
	}
	if err := s.settingRepo.Set(ctx, SettingKeyOpenAICodexClientProfile, value); err != nil {
		return err
	}
	s.InvalidateOpenAICodexClientProfileCache()
	publishCodexProfileRuntime(profile, codexPublishedReleases())
	if syncSvc := activeCodexVersionSyncService.Load(); syncSvc != nil {
		syncSvc.setCachedGlobalProfile(value, profile)
	}
	return nil
}

// SyncOpenAICodexProfileRuntime 从设置仓储加载全局预设与官方发布快照，并发布到进程内运行时。
func (s *SettingService) SyncOpenAICodexProfileRuntime(ctx context.Context) {
	if s == nil || s.settingRepo == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	profile := s.GetOpenAICodexClientProfile(ctx)
	releases := loadStoredCodexReleaseState(ctx, s.settingRepo)
	if releases == nil {
		releases = codexPublishedReleases()
	}
	publishCodexProfileRuntime(profile, releases)
}

// PreviewOpenAICodexClientProfile 按当前已发布的官方版本与系统版本快照解析一份预设。
func (s *SettingService) PreviewOpenAICodexClientProfile(raw json.RawMessage) (CodexClientIdentityPreview, error) {
	profile, err := ParseCodexClientProfile(raw)
	if err != nil {
		return CodexClientIdentityPreview{}, infraerrors.New(http.StatusBadRequest, "CODEX_CLIENT_PROFILE_INVALID", err.Error())
	}
	return previewCodexIdentity(profile.identity(codexPublishedReleases())), nil
}

// TriggerOpenAICodexReleasesRefresh 触发后台立即检查官方 Codex Desktop/OS 发布状态。
func (s *SettingService) TriggerOpenAICodexReleasesRefresh() {
	if syncSvc := activeCodexVersionSyncService.Load(); syncSvc != nil {
		syncSvc.TriggerReleaseRefresh()
	}
}

// GetOpenAICodexClientProfileView 返回当前全局预设、生效身份、6 个平台预设与版本同步状态。
func (s *SettingService) GetOpenAICodexClientProfileView(ctx context.Context) CodexClientProfileView {
	rt := codexProfileRuntimeState.Load()
	var (
		global   *CodexClientProfile
		releases *codexReleaseState
	)
	if rt != nil {
		global, releases = rt.global, rt.releases
	}
	if global == nil && s != nil && s.settingRepo != nil {
		global = s.GetOpenAICodexClientProfile(ctx)
	}
	if releases == nil && s != nil && s.settingRepo != nil {
		releases = loadStoredCodexReleaseState(ctx, s.settingRepo)
	}
	effective := previewCodexIdentity(resolveCodexOutboundIdentity(""))
	if global != nil {
		effective = previewCodexIdentity(global.identity(releases))
		effective.Source = "profile"
	} else {
		effective.Source = "canonical_cli"
	}
	fallback := previewCodexIdentity(resolveCodexUserAgentIdentity(""))
	fallback.Source = "canonical_cli"

	refreshing := false
	if syncSvc := activeCodexVersionSyncService.Load(); syncSvc != nil {
		refreshing = syncSvc.IsRefreshingReleases()
	}

	view := CodexClientProfileView{
		Global:        global,
		Effective:     effective,
		Fallback:      fallback,
		MaxVersionLag: codexMaxVersionLag,
		Refreshing:    refreshing,
		Desktop:       make(map[codexrelease.Platform]CodexPlatformReleaseStatus, len(codexReleasePlatforms)),
		OS:            make(map[codexrelease.Platform]CodexOSVersionStatus, len(codexReleasePlatforms)),
	}
	for _, platform := range []string{"macos", "windows", "linux"} {
		defaults := releases.platformDefaults(platform)
		for _, client := range []string{"desktop", "cli"} {
			profile := CodexClientProfile{Client: client, Platform: platform, VersionMode: "latest"}
			view.Presets = append(view.Presets, CodexClientProfilePreset{
				Profile:    profile,
				Originator: profile.Originator(),
				OSType:     defaults.osType,
				OSVersion:  defaults.osVersion,
				Arch:       defaults.arch,
				Terminal:   "unknown",
			})
		}
	}
	for _, platform := range codexReleasePlatforms {
		var entry codexPlatformReleases
		if releases != nil {
			entry = releases.Desktop[platform]
		}
		view.Desktop[platform] = CodexPlatformReleaseStatus{
			Latest:    releases.desktopHistory(platform)[0],
			Verified:  len(entry.History) > 0,
			History:   entry.History,
			CheckedAt: entry.CheckedAt,
			Error:     entry.Error,
		}
		var osEntry codexOSRelease
		if releases != nil {
			osEntry = releases.OS[platform]
		}
		defaults := releases.platformDefaults(string(platform))
		view.OS[platform] = CodexOSVersionStatus{
			OSType:     defaults.osType,
			Version:    defaults.osVersion,
			Synced:     osEntry.Version != "",
			VerifiedAt: osEntry.VerifiedAt,
			CheckedAt:  osEntry.CheckedAt,
			Error:      osEntry.Error,
		}
	}
	view.CLI = releases.cliVersions()
	return view
}

func loadStoredCodexReleaseState(ctx context.Context, repo SettingRepository) *codexReleaseState {
	if repo == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	dbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), codexClientProfileDBTimout)
	defer cancel()
	raw, err := repo.GetValue(dbCtx, SettingKeyOpenAICodexReleases)
	if err != nil || strings.TrimSpace(raw) == "" {
		return nil
	}
	var state codexReleaseState
	if json.Unmarshal([]byte(raw), &state) != nil {
		return nil
	}
	if state.Desktop == nil {
		state.Desktop = map[codexrelease.Platform]codexPlatformReleases{}
	}
	return &state
}
