package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/codexrelease"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func withCodexProfileRuntime(t *testing.T, rt *codexProfileRuntime) {
	t.Helper()
	previous := codexProfileRuntimeState.Load()
	codexProfileRuntimeState.Store(rt)
	t.Cleanup(func() { codexProfileRuntimeState.Store(previous) })
}

func withCodexCanonicalVersion(t *testing.T, version string) {
	t.Helper()
	codexCanonicalUAMu.RLock()
	previous := codexCanonicalUAResolver
	codexCanonicalUAMu.RUnlock()
	SetCodexCanonicalUserAgentResolver(func() string { return buildCodexCLIUserAgent(version) })
	t.Cleanup(func() { SetCodexCanonicalUserAgentResolver(previous) })
}

func testCodexReleases() *codexReleaseState {
	verifiedAt := time.Date(2026, 10, 24, 12, 0, 0, 0, time.UTC)
	return &codexReleaseState{
		Desktop: map[codexrelease.Platform]codexPlatformReleases{
			codexrelease.MacOS: {History: []codexrelease.Release{
				{CoreVersion: "0.164.0-alpha.2", DesktopVersion: "26.1020.10000", DesktopBuild: "21600"},
				{CoreVersion: "0.163.0-alpha.11.2", DesktopVersion: "26.1016.62342", DesktopBuild: "21477"},
			}},
		},
		CLI: []string{"0.163.0", "0.162.0"},
		OS: map[codexrelease.Platform]codexOSRelease{
			codexrelease.MacOS: {Version: "26.8.0", VerifiedAt: &verifiedAt},
		},
	}
}

func newTestOpenAIOAuthAccount(id int64) *Account {
	return &Account{
		ID:       id,
		Platform: PlatformOpenAI,
		Type:     AccountTypeOAuth,
		Extra:    map[string]any{},
	}
}

func TestCodexClientProfileIdentityShapes(t *testing.T) {
	withCodexCanonicalVersion(t, "0.164.0")
	releases := testCodexReleases()
	cases := []struct {
		name    string
		profile CodexClientProfile
		want    codexOutboundIdentity
	}{
		{
			name:    "desktop_latest_uses_synced_os_version",
			profile: CodexClientProfile{Client: "desktop", Platform: "macos", VersionMode: "latest"},
			want: codexOutboundIdentity{
				userAgent:  "Codex Desktop/0.164.0-alpha.2 (Mac OS 26.8.0; arm64) unknown (Codex Desktop; 26.1020.10000)",
				originator: "Codex Desktop",
				version:    "0.164.0-alpha.2",
			},
		},
		{
			name:    "desktop_lag_beyond_history_takes_oldest",
			profile: CodexClientProfile{Client: "desktop", Platform: "macos", VersionMode: "latest", VersionLag: 5},
			want: codexOutboundIdentity{
				userAgent:  "Codex Desktop/0.163.0-alpha.11.2 (Mac OS 26.8.0; arm64) unknown (Codex Desktop; 26.1016.62342)",
				originator: "Codex Desktop",
				version:    "0.163.0-alpha.11.2",
			},
		},
		{
			name:    "desktop_without_verified_history_uses_seed_and_default_os",
			profile: CodexClientProfile{Client: "desktop", Platform: "linux", VersionMode: "latest"},
			want: codexOutboundIdentity{
				userAgent:  "Codex Desktop/0.163.0-alpha.11.1 (Ubuntu 26.4.0; x86_64) unknown (Codex Desktop; 26.1016.61520)",
				originator: "Codex Desktop",
				version:    "0.163.0-alpha.11.1",
			},
		},
		{
			name:    "cli_core_follows_live_cli_version",
			profile: CodexClientProfile{Client: "cli", Platform: "windows", VersionMode: "latest"},
			want: codexOutboundIdentity{
				userAgent:  "codex_cli_rs/0.164.0 (Windows 10.0.26200; x86_64) unknown",
				originator: "codex_cli_rs",
				version:    "0.164.0",
			},
		},
		{
			name:    "cli_lag_walks_observed_history",
			profile: CodexClientProfile{Client: "cli", Platform: "windows", VersionMode: "latest", VersionLag: 2},
			want: codexOutboundIdentity{
				userAgent:  "codex_cli_rs/0.162.0 (Windows 10.0.26200; x86_64) unknown",
				originator: "codex_cli_rs",
				version:    "0.162.0",
			},
		},
		{
			name: "cli_exec_fixed_with_overrides",
			profile: CodexClientProfile{
				Client:       "cli",
				Platform:     "linux",
				CLIEntry:     "exec",
				VersionMode:  "fixed",
				CodexVersion: "0.160.0",
				OSType:       "Ubuntu",
				OSVersion:    "24.4.0",
				Terminal:     "xterm-256color",
			},
			want: codexOutboundIdentity{
				userAgent:  "codex_exec/0.160.0 (Ubuntu 24.4.0; x86_64) xterm-256color (codex_exec; 0.160.0)",
				originator: "codex_exec",
				version:    "0.160.0",
			},
		},
		{
			name: "desktop_fixed",
			profile: CodexClientProfile{
				Client:         "desktop",
				Platform:       "windows",
				VersionMode:    "fixed",
				CodexVersion:   "0.163.0-alpha.11",
				DesktopVersion: "26.1016.51333",
				OSVersion:      "10.0.26200",
			},
			want: codexOutboundIdentity{
				userAgent:  "Codex Desktop/0.163.0-alpha.11 (Windows 10.0.26200; x86_64) unknown (Codex Desktop; 26.1016.51333)",
				originator: "Codex Desktop",
				version:    "0.163.0-alpha.11",
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, tc.profile.Validate())
			require.Equal(t, tc.want, tc.profile.identity(releases))
		})
	}
}

func TestParseCodexClientProfileRejectsInvalidSelections(t *testing.T) {
	valid := `{"client":"desktop","platform":"macos","versionMode":"latest"}`
	_, err := ParseCodexClientProfile(json.RawMessage(valid))
	require.NoError(t, err)

	_, err = ParseCodexClientProfile(nil)
	require.Error(t, err)

	for _, raw := range []string{
		`{"client":"desktop","platform":"macos","versionMode":"latest"} {}`,
		`{"client":"desktop","platform":"macos","versionMode":"latest","originator":"x"}`,
		`{"client":"desktop","platform":"macos","versionMode":"latest","cliEntry":"exec"}`,
		`{"client":"cli","platform":"macos","versionMode":"latest","cliEntry":"tui"}`,
		`{"client":"cli","platform":"android","versionMode":"latest"}`,
		`{"client":"tui","platform":"macos","versionMode":"latest"}`,
		`{"client":"cli","platform":"macos","versionMode":"latest","codexVersion":"0.160.0"}`,
		`{"client":"cli","platform":"macos","versionMode":"latest","versionLag":11}`,
		`{"client":"cli","platform":"macos","versionMode":"fixed"}`,
		`{"client":"cli","platform":"macos","versionMode":"fixed","codexVersion":"0.140.0"}`,
		`{"client":"cli","platform":"macos","versionMode":"fixed","codexVersion":"0.144.0-alpha.1"}`,
		`{"client":"cli","platform":"macos","versionMode":"fixed","codexVersion":"0.160.0","versionLag":1}`,
		`{"client":"cli","platform":"macos","versionMode":"fixed","codexVersion":"0.160.0","desktopVersion":"26.1.1"}`,
		`{"client":"desktop","platform":"macos","versionMode":"fixed","codexVersion":"0.160.0"}`,
		`{"client":"desktop","platform":"macos","versionMode":"fixed","codexVersion":"0.160.0","desktopVersion":"26.x"}`,
		`{"client":"desktop","platform":"macos","versionMode":"latest","osType":"Mac OS (x)"}`,
		`{"client":"desktop","platform":"macos","versionMode":"latest","terminal":" unknown"}`,
		`{"client":"desktop","platform":"macos","versionMode":"latest","terminal":"bad\r\nheader"}`,
		`{"client":"desktop","platform":"macos","versionMode":"sometimes"}`,
	} {
		_, err := ParseCodexClientProfile(json.RawMessage(raw))
		require.Error(t, err, raw)
	}
}

func TestCodexGlobalIdentityBackwardCompatibilityAndOverride(t *testing.T) {
	withCodexCanonicalVersion(t, "0.164.0")
	withCodexProfileRuntime(t, nil)

	cliCanonical := resolveCodexOutboundIdentity("")
	require.Equal(t, openai.CodexDefaultOriginator, cliCanonical.originator)
	require.Equal(t, "0.164.0", cliCanonical.version)

	// Publishing releases WITHOUT an explicit global profile keeps existing deployments
	// 100% backward-compatible with canonical CLI identity.
	releases := testCodexReleases()
	withCodexProfileRuntime(t, &codexProfileRuntime{releases: releases})
	require.Equal(t, cliCanonical, resolveCodexOutboundIdentity(""),
		"without an explicit global profile, outbound identity stays canonical CLI")
	require.Equal(t, cliCanonical.userAgent, CodexCanonicalUserAgent())

	// Setting an explicit global profile takes effect on canonical resolution & auth plane.
	global := &CodexClientProfile{Client: "desktop", Platform: "macos", VersionMode: "latest"}
	withCodexProfileRuntime(t, &codexProfileRuntime{global: global, releases: releases})
	require.Equal(t, global.identity(releases), resolveCodexOutboundIdentity(""))
	ua, orig := CodexCanonicalAuthIdentity()
	require.Equal(t, "Codex Desktop", orig)
	require.Contains(t, ua, "(Codex Desktop; 26.1020.10000)")

	// Explicit candidate UA (e.g. account custom UA) still uses the CLI version chain,
	// not the global Desktop profile's version.
	const accountUA = "codex-tui/0.153.4 (Mac OS 26.2.0; arm64) Apple_Terminal/466 (codex-tui; 0.153.4)"
	legacy := resolveCodexOutboundIdentity(accountUA)
	require.Equal(t, "0.164.0", legacy.version)
	require.Equal(t, openai.CodexCLIOriginator, legacy.originator)
}

func TestCodexAccountProfileResolutionAndFallback(t *testing.T) {
	withCodexCanonicalVersion(t, "0.164.0")
	withCodexProfileRuntime(t, &codexProfileRuntime{releases: testCodexReleases()})

	parent := newTestOpenAIOAuthAccount(10)
	parent.Extra["user_agent"] = "codex-tui/0.153.4 (Mac OS 26.2.0; arm64) Apple_Terminal/466 (codex-tui; 0.153.4)"
	parent.Extra[CodexClientProfileExtraKey] = map[string]any{
		"client":      "desktop",
		"platform":    "macos",
		"versionMode": "latest",
		"versionLag":  1,
	}

	// Per-account preset overrides custom UA and preserves Desktop app version trailer.
	h := http.Header{}
	h.Set("user-agent", "curl/8")
	h.Set("originator", "whatever")
	enforceCodexClientIdentityHeaders(h, parent, parent)
	require.Equal(t, "Codex Desktop/0.163.0-alpha.11.2 (Mac OS 26.8.0; arm64) unknown (Codex Desktop; 26.1016.62342)", h.Get("user-agent"))
	require.Equal(t, "Codex Desktop", h.Get("originator"))
	require.Equal(t, "0.163.0-alpha.11.2", h.Get("version"))

	// Exported helper returns identical tuple, and shadow inherits parent's preset.
	parentID := parent.ID
	shadow := newTestOpenAIOAuthAccount(11)
	shadow.ParentAccountID = &parentID
	ua, orig, ver := CodexClientIdentityForAccount(shadow, parent)
	require.Equal(t, h.Get("user-agent"), ua)
	require.Equal(t, "Codex Desktop", orig)
	require.Equal(t, "0.163.0-alpha.11.2", ver)

	// No-originator header (compat bridge path) stays strict no-op even when account has a profile.
	noOrig := http.Header{}
	noOrig.Set("user-agent", "third-party/1.0")
	enforceCodexClientIdentityHeaders(noOrig, parent, parent)
	require.Empty(t, noOrig.Get("originator"))
	require.Equal(t, "third-party/1.0", noOrig.Get("user-agent"))

	// Unset preset falls back seamlessly to canonical CLI identity.
	plain := newTestOpenAIOAuthAccount(12)
	ua, orig, ver = CodexClientIdentityForAccount(plain, plain)
	require.Equal(t, buildCodexCLIUserAgent("0.164.0"), ua)
	require.Equal(t, openai.CodexDefaultOriginator, orig)
	require.Equal(t, "0.164.0", ver)

	// Invalid stored profile falls back safely to custom UA rather than breaking requests.
	parent.Extra[CodexClientProfileExtraKey] = map[string]any{"client": "desktop", "platform": "macos", "versionMode": "broken"}
	require.Equal(t, resolveCodexOutboundIdentity(parent.GetOpenAIUserAgent()), codexClientIdentityFor(parent, parent))
}

func TestValidateCodexClientProfileExtra(t *testing.T) {
	oauth := newTestOpenAIOAuthAccount(1)
	require.NoError(t, ValidateCodexClientProfileExtra(oauth, map[string]any{
		CodexClientProfileExtraKey: map[string]any{"client": "cli", "platform": "linux", "versionMode": "latest"},
	}))
	require.NoError(t, ValidateCodexClientProfileExtra(oauth, map[string]any{CodexClientProfileExtraKey: nil}), "nil clears")
	require.Error(t, ValidateCodexClientProfileExtra(oauth, map[string]any{
		CodexClientProfileExtraKey: map[string]any{"client": "cli", "platform": "linux"},
	}))

	apiKey := newTestOpenAIOAuthAccount(2)
	apiKey.Type = AccountTypeAPIKey
	require.Error(t, ValidateCodexClientProfileExtra(apiKey, map[string]any{
		CodexClientProfileExtraKey: map[string]any{"client": "cli", "platform": "linux", "versionMode": "latest"},
	}))

	parentID := int64(1)
	shadow := newTestOpenAIOAuthAccount(3)
	shadow.ParentAccountID = &parentID
	require.Error(t, ValidateCodexClientProfileExtra(shadow, map[string]any{
		CodexClientProfileExtraKey: map[string]any{"client": "cli", "platform": "linux", "versionMode": "latest"},
	}))
}

func TestCodexDesktopReleaseHistoryAndMerge(t *testing.T) {
	release := func(build, core, app string) codexrelease.Release {
		return codexrelease.Release{
			CoreVersion:    core,
			DesktopVersion: app,
			DesktopBuild:   build,
			Artifact:       codexrelease.Identity{ETag: build},
		}
	}
	var entry codexPlatformReleases
	entry, err := entry.accept(release("100", "0.160.0-alpha.1", "26.1.1"))
	require.NoError(t, err)

	refreshed := release("100", "0.160.0-alpha.1", "26.1.1")
	refreshed.Artifact.ETag = "moved"
	entry, err = entry.accept(refreshed)
	require.NoError(t, err)
	require.Len(t, entry.History, 1, "re-verifying the same build only refreshes artifact identity")
	require.Equal(t, "moved", entry.History[0].Artifact.ETag)

	_, err = entry.accept(release("100", "0.160.0-alpha.2", "26.1.1"))
	require.Error(t, err, "same build with different versions must be rejected")
	_, err = entry.accept(release("99", "0.159.0", "26.1.0"))
	require.Error(t, err, "older build must be rejected")

	for build := 101; build <= 120; build++ {
		entry, err = entry.accept(release(strconv.Itoa(build), "0.161.0", "26.2.1"))
		require.NoError(t, err)
	}
	require.Len(t, entry.History, codexReleaseHistoryLimit)
	require.Equal(t, "120", entry.History[0].DesktopBuild)

	// Merge keeps newer builds, newer CLI versions, and later verified OS versions.
	t1 := time.Date(2026, 10, 20, 0, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 10, 24, 0, 0, 0, 0, time.UTC)
	left := codexReleaseState{
		Desktop: map[codexrelease.Platform]codexPlatformReleases{
			codexrelease.MacOS: {History: []codexrelease.Release{release("110", "0.162.0", "26.1.0")}},
		},
		CLI: []string{"0.162.0"},
		OS: map[codexrelease.Platform]codexOSRelease{
			codexrelease.MacOS: {Version: "26.7.1", VerifiedAt: &t1},
		},
	}
	right := codexReleaseState{
		Desktop: map[codexrelease.Platform]codexPlatformReleases{
			codexrelease.MacOS: {History: []codexrelease.Release{release("115", "0.163.0", "26.2.0")}},
		},
		CLI: []string{"0.164.0", "0.163.0"},
		OS: map[codexrelease.Platform]codexOSRelease{
			codexrelease.MacOS: {Version: "26.8.0", VerifiedAt: &t2},
		},
	}
	merged := left.merge(right)
	require.Equal(t, "115", merged.Desktop[codexrelease.MacOS].History[0].DesktopBuild)
	require.Equal(t, []string{"0.164.0", "0.163.0"}, merged.CLI)
	require.Equal(t, "26.8.0", merged.OS[codexrelease.MacOS].Version)
}

type codexProfileSettingRepoStub struct {
	SettingRepository
	mu     sync.Mutex
	values map[string]string
}

func newCodexProfileSettingRepoStub() *codexProfileSettingRepoStub {
	return &codexProfileSettingRepoStub{values: map[string]string{}}
}

func (r *codexProfileSettingRepoStub) GetValue(_ context.Context, key string) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if value, ok := r.values[key]; ok {
		return value, nil
	}
	return "", ErrSettingNotFound
}

func (r *codexProfileSettingRepoStub) Set(_ context.Context, key, value string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.values[key] = value
	return nil
}

func (r *codexProfileSettingRepoStub) Get(_ context.Context, key string) (*Setting, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	value, ok := r.values[key]
	if !ok {
		return nil, ErrSettingNotFound
	}
	return &Setting{Key: key, Value: value, UpdatedAt: time.Now()}, nil
}

func TestSettingServiceSavesPreviewsAndClearsCodexClientProfile(t *testing.T) {
	withCodexCanonicalVersion(t, "0.164.0")
	withCodexProfileRuntime(t, nil)

	repo := newCodexProfileSettingRepoStub()
	svc := NewSettingService(repo, nil)

	// Unconfigured default stays canonical CLI.
	view := svc.GetOpenAICodexClientProfileView(context.Background())
	require.Nil(t, view.Global)
	require.Equal(t, "canonical_cli", view.Effective.Source)
	require.Equal(t, openai.CodexDefaultOriginator, view.Effective.Originator)
	require.Len(t, view.Presets, 6)
	require.False(t, view.Desktop[codexrelease.MacOS].Verified)

	// Invalid profile is rejected without mutating stored state.
	require.Error(t, svc.SaveOpenAICodexClientProfile(context.Background(), json.RawMessage(`{"client":"cli"}`)))

	// Valid profile persists and updates process runtime immediately.
	require.NoError(t, svc.SaveOpenAICodexClientProfile(
		context.Background(),
		json.RawMessage(`{"client":"desktop","platform":"macos","versionMode":"latest"}`),
	))
	view = svc.GetOpenAICodexClientProfileView(context.Background())
	require.NotNil(t, view.Global)
	require.Equal(t, "profile", view.Effective.Source)
	require.Equal(t, "Codex Desktop", view.Effective.Originator)
	require.Equal(t, "Codex Desktop", resolveCodexOutboundIdentity("").originator)

	// Preview works offline with seed fallback.
	preview, err := svc.PreviewOpenAICodexClientProfile(json.RawMessage(`{"client":"cli","platform":"linux","cliEntry":"exec","versionMode":"latest"}`))
	require.NoError(t, err)
	require.Equal(t, "codex_exec", preview.Originator)
	require.Equal(t, "0.164.0", preview.Version)

	// Saving null clears global profile and restores canonical CLI default.
	require.NoError(t, svc.SaveOpenAICodexClientProfile(context.Background(), json.RawMessage(`null`)))
	require.Empty(t, repo.values[SettingKeyOpenAICodexClientProfile])
	require.Equal(t, openai.CodexDefaultOriginator, resolveCodexOutboundIdentity("").originator)
}

func TestOpenAICodexVersionSyncOfficialReleasesDiscoveryAndFallback(t *testing.T) {
	withCodexCanonicalVersion(t, "0.165.0")
	withCodexProfileRuntime(t, nil)

	repo := newCodexProfileSettingRepoStub()
	settingSvc := NewSettingService(repo, nil)
	syncSvc := NewOpenAICodexVersionSyncService(repo, settingSvc, &codexVersionSyncGitHubStub{}, openAICodexVersionSyncInterval)
	syncSvc.nowFunc = func() time.Time { return time.Date(2026, 10, 24, 15, 0, 0, 0, time.UTC) }

	// First sync: macOS succeeds, Windows panics (must be recovered), Linux returns upstream error.
	syncSvc.checkRelease = func(_ context.Context, _ *http.Client, platform codexrelease.Platform, _ codexrelease.Release) (codexrelease.Release, error) {
		switch platform {
		case codexrelease.MacOS:
			return codexrelease.Release{
				CoreVersion:    "0.165.0-alpha.1",
				DesktopVersion: "26.1024.12345",
				DesktopBuild:   "22000",
				Artifact:       codexrelease.Identity{ETag: `"mac-1"`, Size: 100},
			}, nil
		case codexrelease.Windows:
			panic("simulated parser panic")
		default:
			return codexrelease.Release{}, errors.New("upstream 503")
		}
	}
	syncSvc.checkOSVersion = func(_ context.Context, _ *http.Client, platform codexrelease.Platform, _ time.Time) (string, error) {
		if platform == codexrelease.MacOS {
			return "26.8.1", nil
		}
		return "", errors.New("feed unreachable")
	}

	require.NotPanics(t, func() {
		syncSvc.SyncOfficialReleases(context.Background())
	})

	// Persisted state contains verified macOS + errors for failed platforms.
	stored := loadStoredCodexReleaseState(context.Background(), repo)
	require.NotNil(t, stored)
	require.Len(t, stored.Desktop[codexrelease.MacOS].History, 1)
	require.Equal(t, "26.1024.12345", stored.Desktop[codexrelease.MacOS].History[0].DesktopVersion)
	require.Equal(t, "26.8.1", stored.OS[codexrelease.MacOS].Version)
	require.Contains(t, stored.Desktop[codexrelease.Windows].Error, "panicked")
	require.Contains(t, stored.Desktop[codexrelease.Linux].Error, "upstream 503")

	// Account using macOS Desktop preset picks up synced Desktop + OS versions;
	// account using Linux Desktop preset falls back gracefully to verified seed + default OS.
	macAccount := newTestOpenAIOAuthAccount(20)
	macAccount.Extra[CodexClientProfileExtraKey] = map[string]any{
		"client":      "desktop",
		"platform":    "macos",
		"versionMode": "latest",
	}
	macUA, macOrig, macVer := CodexClientIdentityForAccount(macAccount, macAccount)
	require.Equal(t, "Codex Desktop/0.165.0-alpha.1 (Mac OS 26.8.1; arm64) unknown (Codex Desktop; 26.1024.12345)", macUA)
	require.Equal(t, "Codex Desktop", macOrig)
	require.Equal(t, "0.165.0-alpha.1", macVer)

	linuxAccount := newTestOpenAIOAuthAccount(21)
	linuxAccount.Extra[CodexClientProfileExtraKey] = map[string]any{
		"client":      "desktop",
		"platform":    "linux",
		"versionMode": "latest",
	}
	linuxUA, _, _ := CodexClientIdentityForAccount(linuxAccount, linuxAccount)
	require.Equal(t, "Codex Desktop/0.163.0-alpha.11.1 (Ubuntu 26.4.0; x86_64) unknown (Codex Desktop; 26.1016.61520)", linuxUA)

	// Subsequent failure on macOS preserves previously verified Desktop & OS versions.
	syncSvc.checkRelease = func(_ context.Context, _ *http.Client, _ codexrelease.Platform, _ codexrelease.Release) (codexrelease.Release, error) {
		return codexrelease.Release{}, errors.New("cdn timeout")
	}
	syncSvc.checkOSVersion = func(_ context.Context, _ *http.Client, _ codexrelease.Platform, _ time.Time) (string, error) {
		return "", errors.New("os feed timeout")
	}
	syncSvc.SyncOfficialReleases(context.Background())

	macUA2, _, _ := CodexClientIdentityForAccount(macAccount, macAccount)
	require.Equal(t, macUA, macUA2, "transient upstream outage must preserve last verified Desktop and OS versions")

	// Disabling auto-sync skips all upstream calls.
	called := 0
	repo.values[SettingKeyOpenAICodexVersionAutoSyncEnabled] = "false"
	syncSvc.checkRelease = func(_ context.Context, _ *http.Client, _ codexrelease.Platform, _ codexrelease.Release) (codexrelease.Release, error) {
		called++
		return codexrelease.Release{}, nil
	}
	syncSvc.SyncOfficialReleases(context.Background())
	require.Zero(t, called)
}

func TestCodexWholeVersion(t *testing.T) {
	require.Equal(t, "0.163.0", codexWholeVersion("0.163.0-alpha.11.2"))
	require.Equal(t, "0.164.0", codexWholeVersion("0.164.0+build.1"))
	require.Equal(t, "0.164.0", codexWholeVersion("0.164.0"))
}

type codexProfileTestAccountRepo struct {
	AccountRepository
	accounts map[int64]*Account
}

func (r *codexProfileTestAccountRepo) GetByID(_ context.Context, id int64) (*Account, error) {
	acc, ok := r.accounts[id]
	if !ok {
		return nil, ErrAccountNotFound
	}
	cp := *acc
	return &cp, nil
}

func (r *codexProfileTestAccountRepo) Create(_ context.Context, account *Account) error {
	if r.accounts == nil {
		r.accounts = map[int64]*Account{}
	}
	if account.ID == 0 {
		account.ID = int64(len(r.accounts) + 1)
	}
	cp := *account
	r.accounts[account.ID] = &cp
	return nil
}

func (r *codexProfileTestAccountRepo) Update(_ context.Context, account *Account) error {
	cp := *account
	r.accounts[account.ID] = &cp
	return nil
}

func (r *codexProfileTestAccountRepo) ListShadowsByParent(_ context.Context, _ int64) ([]*Account, error) {
	return nil, nil
}

func TestCodexClientProfileWiredAcrossOutboundAndQuotaPaths(t *testing.T) {
	withCodexCanonicalVersion(t, "0.164.0")
	withCodexProfileRuntime(t, &codexProfileRuntime{releases: testCodexReleases()})

	parent := &Account{
		ID:          501,
		Platform:    PlatformOpenAI,
		Type:        AccountTypeOAuth,
		Status:      StatusActive,
		Schedulable: true,
		Concurrency: 1,
		Credentials: map[string]any{
			"access_token":       "tok",
			"chatgpt_account_id": "acct-501",
		},
		Extra: map[string]any{
			CodexClientProfileExtraKey: map[string]any{
				"client":      "desktop",
				"platform":    "macos",
				"versionMode": "latest",
			},
		},
	}
	wantUA := "Codex Desktop/0.164.0-alpha.2 (Mac OS 26.8.0; arm64) unknown (Codex Desktop; 26.1020.10000)"
	wantOrig := "Codex Desktop"
	wantVer := "0.164.0-alpha.2"

	gw := &OpenAIGatewayService{cfg: &config.Config{}}

	// 1. Alpha search request enforces account preset.
	c := newOutboundUAGinContext(http.MethodPost, "/v1/alpha/search", "curl/8.5.0")
	alphaReq, err := gw.buildOpenAIAlphaSearchRequest(
		context.Background(),
		c,
		parent,
		[]byte(`{"model":"gpt-5.4","commands":{"search_query":[{"q":"go"}]}}`),
		"tok",
	)
	require.NoError(t, err)
	require.Equal(t, wantUA, alphaReq.Header.Get("User-Agent"))
	require.Equal(t, wantOrig, alphaReq.Header.Get("Originator"))
	require.Equal(t, wantVer, alphaReq.Header.Get("Version"))

	// 2. Count tokens request applies preset UA/Version while keeping originator absent.
	cCount := newOutboundUAGinContext(http.MethodPost, "/v1/responses/input_tokens", "curl/8.5.0")
	countReq, err := gw.buildInputTokensUpstreamRequest(
		context.Background(),
		cCount,
		parent,
		[]byte(`{"model":"gpt-5.4","input":"hi"}`),
		"tok",
	)
	require.NoError(t, err)
	require.Equal(t, wantUA, countReq.Header.Get("User-Agent"))
	require.Equal(t, wantVer, countReq.Header.Get("Version"))
	require.Empty(t, countReq.Header.Get("Originator"), "count_tokens must keep originator absent")

	// 3. ForceCodexCLI overrides account preset back to canonical gateway identity.
	forcedGW := &OpenAIGatewayService{cfg: &config.Config{}}
	forcedGW.cfg.Gateway.ForceCodexCLI = true
	h := http.Header{"Originator": []string{"codex_cli_rs"}}
	forcedGW.enforceCodexClientIdentity(c, h, parent)
	require.Equal(t, CodexCanonicalUserAgent(), h.Get("User-Agent"))
	require.Equal(t, openai.CodexDefaultOriginator, h.Get("Originator"))

	// 4. Quota headers match gateway UA for both parent and shadow accounts.
	parentID := parent.ID
	shadow := &Account{
		ID:              502,
		Platform:        PlatformOpenAI,
		Type:            AccountTypeOAuth,
		ParentAccountID: &parentID,
		Extra:           map[string]any{},
	}
	quotaSvc := &OpenAIQuotaService{
		accountRepo: &codexProfileTestAccountRepo{
			accounts: map[int64]*Account{
				parent.ID: parent,
				shadow.ID: shadow,
			},
		},
	}
	parentQuotaHeaders, _, err := quotaSvc.buildCodexQuotaHeaders(context.Background(), parent.ID, "tok", "acct-501", false)
	require.NoError(t, err)
	require.Equal(t, wantUA, parentQuotaHeaders["user-agent"])

	shadowQuotaHeaders, _, err := quotaSvc.buildCodexQuotaHeaders(context.Background(), shadow.ID, "tok", "acct-501", false)
	require.NoError(t, err)
	require.Equal(t, wantUA, shadowQuotaHeaders["user-agent"])

	// 5. Shadow forwarding context inherits parent's preset via codexAccountIdentitySource.
	gin.SetMode(gin.TestMode)
	cShadow, _ := gin.CreateTestContext(nil)
	cShadow.Set(codexAccountIdentitySourceContextKey, parent)
	hShadow := http.Header{"Originator": []string{"codex_cli_rs"}}
	gw.enforceCodexClientIdentity(cShadow, hShadow, shadow)
	require.Equal(t, wantUA, hShadow.Get("User-Agent"))
	require.Equal(t, wantOrig, hShadow.Get("Originator"))
	require.Equal(t, wantVer, hShadow.Get("Version"))
}

func TestAdminAccountCreateAndUpdateValidateCodexClientProfileExtra(t *testing.T) {
	repo := &codexProfileTestAccountRepo{accounts: map[int64]*Account{}}
	adminSvc := &adminServiceImpl{accountRepo: repo}

	// Reject invalid preset on create.
	_, err := adminSvc.CreateAccount(context.Background(), &CreateAccountInput{
		Name:                 "invalid-preset",
		Platform:             PlatformOpenAI,
		Type:                 AccountTypeOAuth,
		SkipDefaultGroupBind: true,
		Extra: map[string]any{
			CodexClientProfileExtraKey: map[string]any{"client": "desktop", "platform": "macos"},
		},
	})
	require.Error(t, err)

	// Reject preset on API-key account on create.
	_, err = adminSvc.CreateAccount(context.Background(), &CreateAccountInput{
		Name:                 "apikey-preset",
		Platform:             PlatformOpenAI,
		Type:                 AccountTypeAPIKey,
		SkipDefaultGroupBind: true,
		Extra: map[string]any{
			CodexClientProfileExtraKey: map[string]any{"client": "cli", "platform": "linux", "versionMode": "latest"},
		},
	})
	require.Error(t, err)

	// Accept valid preset on OpenAI OAuth create.
	created, err := adminSvc.CreateAccount(context.Background(), &CreateAccountInput{
		Name:                 "valid-preset",
		Platform:             PlatformOpenAI,
		Type:                 AccountTypeOAuth,
		SkipDefaultGroupBind: true,
		Extra: map[string]any{
			CodexClientProfileExtraKey: map[string]any{"client": "desktop", "platform": "macos", "versionMode": "latest"},
		},
	})
	require.NoError(t, err)
	require.NotNil(t, created.CodexClientProfile())

	// Reject invalid preset on update.
	_, err = adminSvc.UpdateAccount(context.Background(), created.ID, &UpdateAccountInput{
		Extra: map[string]any{
			CodexClientProfileExtraKey: map[string]any{"client": "cli", "platform": "macos", "versionMode": "fixed", "codexVersion": "0.100.0"},
		},
	})
	require.Error(t, err)

	// Accept clearing preset via nil on update.
	updated, err := adminSvc.UpdateAccount(context.Background(), created.ID, &UpdateAccountInput{
		Extra: map[string]any{
			CodexClientProfileExtraKey: nil,
		},
	})
	require.NoError(t, err)
	require.Nil(t, updated.CodexClientProfile())
}

func TestOpenAICodexVersionSyncReleaseClientRetriesAfterInitError(t *testing.T) {
	cfg := &config.Config{}
	cfg.Update.ProxyURL = "://invalid-proxy-url"
	settingSvc := NewSettingService(nil, cfg)
	syncSvc := NewOpenAICodexVersionSyncService(newCodexProfileSettingRepoStub(), settingSvc, &codexVersionSyncGitHubStub{}, openAICodexVersionSyncInterval)

	// First attempt fails due to invalid proxy URL, and error must NOT be permanently cached.
	client, err := syncSvc.getReleaseHTTPClient()
	require.Error(t, err)
	require.Nil(t, client)

	// Once proxy config is fixed, subsequent call succeeds and caches the client.
	cfg.Update.ProxyURL = ""
	client, err = syncSvc.getReleaseHTTPClient()
	require.NoError(t, err)
	require.NotNil(t, client)
	require.Equal(t, codexReleaseHTTPTimeout, client.Timeout)

	client2, err := syncSvc.getReleaseHTTPClient()
	require.NoError(t, err)
	require.Same(t, client, client2)
}
