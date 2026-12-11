package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/codexrelease"
	"github.com/Wei-Shaw/sub2api/internal/pkg/httpclient"
)

const (
	// openAICodexVersionSyncInterval 自动同步间隔。上游客户端发版频率是天级，
	// 6 小时足够及时跟上，同时把对 GitHub API 的调用压到每天 4 次。
	openAICodexVersionSyncInterval = 6 * time.Hour
	// openAICodexVersionSyncTimeout 单次同步的整体超时。
	openAICodexVersionSyncTimeout = 30 * time.Second
	// openAICodexVersionSyncRepo 官方 Codex 客户端仓库。
	openAICodexVersionSyncRepo = "openai/codex"
	// openAICodexVersionSyncPerPage 回退路径单次拉取的 release 数量（主路径见
	// fetchLatestStableVersion）。该仓库预发布极密集——0.145.0 与 0.146.0 之间隔着 20 多个
	// alpha，实测 30 条里只有 2 条稳定版，第二条已排在第 26 位，因此这个页大小不能再往下调，
	// 否则整页扫不到稳定版、同步会静默停更。
	openAICodexVersionSyncPerPage = 30
	// openAICodexVersionTagPrefix 客户端 release 的 tag 前缀（如 rust-v0.146.0）。
	// 同仓库还有其他组件的 tag（如 rusty-v8-*），必须按前缀过滤，否则会同步到无关版本号。
	openAICodexVersionTagPrefix = "rust-v"

	// codexReleaseCheckInterval 官方 Desktop 安装包与三平台 OS 版本的周期检查间隔。
	codexReleaseCheckInterval = 24 * time.Hour
	// codexReleasePlatformTimeout 单平台官方安装包按需检查的严格超时上限。
	codexReleasePlatformTimeout = 2 * time.Minute
	// codexOSVersionCheckTimeout 单平台系统版本发布表请求的严格超时上限。
	codexOSVersionCheckTimeout = 15 * time.Second
	// codexReleaseHTTPTimeout 单次 HTTP 请求的超时上限。
	codexReleaseHTTPTimeout = 30 * time.Second
	// codexGlobalProfileReload 多实例间同步全局预设与发布快照的轮询间隔。
	codexGlobalProfileReload = time.Minute
)

var activeCodexVersionSyncService atomic.Pointer[OpenAICodexVersionSyncService]

type codexDesktopReleaseCheckFunc func(ctx context.Context, client *http.Client, platform codexrelease.Platform, previous codexrelease.Release) (codexrelease.Release, error)
type codexOSVersionCheckFunc func(ctx context.Context, client *http.Client, platform codexrelease.Platform, now time.Time) (string, error)

// OpenAICodexVersionSyncService 周期性把官方 Codex 客户端的最新稳定版版本号同步到设置，
// 并按需从官方 Desktop 安装包与 OS 发布表发现最新 Desktop 版本和 OS 版本，
// 供规范身份与账号级客户端身份预设使用，避免为了跟上游版本而发新版本。
//
// 同步值写入 SettingKeyOpenAICodexClientVersionSynced（本服务独占写入）；管理员在面板填写的
// SettingKeyOpenAICodexClientVersion 优先级更高，因此手工固定版本不会被同步覆盖。
type OpenAICodexVersionSyncService struct {
	settingRepo    SettingRepository
	settingService *SettingService
	githubClient   GitHubReleaseClient
	interval       time.Duration

	releaseClientMu  sync.Mutex
	releaseClient    *http.Client
	releaseClientErr error

	checkRelease   codexDesktopReleaseCheckFunc
	checkOSVersion codexOSVersionCheckFunc
	nowFunc        func() time.Time

	releaseMu        sync.Mutex
	releaseState     codexReleaseState
	globalProfile    *CodexClientProfile
	globalProfileRaw string
	runtimeLoaded    bool
	refreshing       atomic.Bool
	refreshTrigger   chan struct{}

	ctx      context.Context
	cancel   context.CancelFunc
	stopCh   chan struct{}
	stopOnce sync.Once
	wg       sync.WaitGroup
}

func NewOpenAICodexVersionSyncService(
	settingRepo SettingRepository,
	settingService *SettingService,
	githubClient GitHubReleaseClient,
	interval time.Duration,
) *OpenAICodexVersionSyncService {
	ctx, cancel := context.WithCancel(context.Background())
	return &OpenAICodexVersionSyncService{
		settingRepo:    settingRepo,
		settingService: settingService,
		githubClient:   githubClient,
		interval:       interval,
		checkRelease:   codexrelease.Check,
		checkOSVersion: codexrelease.CheckOSVersion,
		nowFunc:        time.Now,
		releaseState:   codexReleaseState{Desktop: map[codexrelease.Platform]codexPlatformReleases{}},
		refreshTrigger: make(chan struct{}, 1),
		ctx:            ctx,
		cancel:         cancel,
		stopCh:         make(chan struct{}),
	}
}

func (s *OpenAICodexVersionSyncService) Start() {
	if s == nil || s.settingRepo == nil || s.githubClient == nil || s.interval <= 0 {
		return
	}
	s.reloadProfileRuntime()
	activeCodexVersionSyncService.Store(s)

	s.wg.Add(2)
	go func() {
		defer s.wg.Done()
		ticker := time.NewTicker(s.interval)
		defer ticker.Stop()

		s.runInitial()
		for {
			select {
			case <-ticker.C:
				s.runOnce()
			case <-s.stopCh:
				return
			}
		}
	}()

	go func() {
		defer s.wg.Done()
		if !s.releasesSyncedWithinInterval() {
			s.startReleaseRefresh()
		}
		checkTicker := time.NewTicker(codexReleaseCheckInterval)
		reloadTicker := time.NewTicker(codexGlobalProfileReload)
		defer checkTicker.Stop()
		defer reloadTicker.Stop()

		for {
			select {
			case <-s.stopCh:
				return
			case <-checkTicker.C:
				s.startReleaseRefresh()
			case <-s.refreshTrigger:
				s.runReleaseRefresh()
			case <-reloadTicker.C:
				s.reloadProfileRuntime()
			}
		}
	}()
}

func (s *OpenAICodexVersionSyncService) Stop() {
	if s == nil {
		return
	}
	s.stopOnce.Do(func() {
		if s.cancel != nil {
			s.cancel()
		}
		close(s.stopCh)
	})
	s.wg.Wait()
	activeCodexVersionSyncService.CompareAndSwap(s, nil)
}

// TriggerReleaseRefresh 请求立即执行一次官方 Desktop 安装包与 OS 版本发现（并发请求自动合并）。
func (s *OpenAICodexVersionSyncService) TriggerReleaseRefresh() {
	if s == nil || s.settingRepo == nil {
		return
	}
	if s.refreshing.CompareAndSwap(false, true) {
		select {
		case s.refreshTrigger <- struct{}{}:
		default:
			s.refreshing.Store(false)
		}
	}
}

// IsRefreshingReleases 报告官方安装包/OS 版本发现任务是否正在运行。
func (s *OpenAICodexVersionSyncService) IsRefreshingReleases() bool {
	return s != nil && s.refreshing.Load()
}

func (s *OpenAICodexVersionSyncService) startReleaseRefresh() {
	if s.refreshing.CompareAndSwap(false, true) {
		s.runReleaseRefresh()
	}
}

func (s *OpenAICodexVersionSyncService) runReleaseRefresh() {
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer s.refreshing.Store(false)
		s.SyncOfficialReleases(s.ctx)
	}()
}

// runInitial 执行启动时的首次同步。若同步值在一个同步周期内已被刷新过则跳过：
// 频繁重启、滚动发布或崩溃重启会让「启动即同步」放大成对 GitHub 的连续请求，
// 而版本号是天级变化的，重启后没有立刻重新拉取的必要。
func (s *OpenAICodexVersionSyncService) runInitial() {
	if s.syncedWithinInterval() {
		return
	}
	s.runOnce()
}

// syncedWithinInterval 判断已同步值是否仍在一个同步周期内。
// 借设置行自身的 UpdatedAt 判断，无需额外记录时间戳的设置项。
// 读取失败或尚无有效同步值时返回 false，让启动同步照常执行。
func (s *OpenAICodexVersionSyncService) syncedWithinInterval() bool {
	if s.interval <= 0 {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), openAICodexVersionSyncTimeout)
	defer cancel()

	setting, err := s.settingRepo.Get(ctx, SettingKeyOpenAICodexClientVersionSynced)
	if err != nil || setting == nil || setting.UpdatedAt.IsZero() {
		return false
	}
	if NormalizeCodexClientVersion(setting.Value) == "" {
		return false
	}
	return time.Since(setting.UpdatedAt) < s.interval
}

// releasesSyncedWithinInterval 判断官方 Desktop/OS 发现记录是否仍在 24 小时周期内，
// 避免频繁重启放大对官方 CDN 和 OS 发布表的请求。
func (s *OpenAICodexVersionSyncService) releasesSyncedWithinInterval() bool {
	ctx, cancel := context.WithTimeout(s.ctx, codexClientProfileDBTimout)
	defer cancel()

	setting, err := s.settingRepo.Get(ctx, SettingKeyOpenAICodexReleases)
	if err != nil || setting == nil || setting.UpdatedAt.IsZero() || strings.TrimSpace(setting.Value) == "" {
		return false
	}
	var state codexReleaseState
	if json.Unmarshal([]byte(setting.Value), &state) != nil {
		return false
	}
	hasVerified := false
	for _, platform := range codexReleasePlatforms {
		if len(state.Desktop[platform].History) > 0 {
			hasVerified = true
			break
		}
	}
	if !hasVerified {
		return false
	}
	return s.now().Sub(setting.UpdatedAt) < codexReleaseCheckInterval
}

func (s *OpenAICodexVersionSyncService) runOnce() {
	ctx, cancel := context.WithTimeout(context.Background(), openAICodexVersionSyncTimeout)
	defer cancel()

	if !s.autoSyncEnabled(ctx) {
		return
	}

	latest := s.fetchLatestStableVersion(ctx)
	if latest == "" {
		return
	}

	current := NormalizeCodexClientVersion(s.currentSyncedVersion(ctx))
	// 只向前推进：上游偶发返回旧数据或重新发布历史 tag 时不把已同步的版本号降级。
	if current != "" && CompareVersions(latest, current) <= 0 {
		return
	}
	if err := s.settingRepo.Set(ctx, SettingKeyOpenAICodexClientVersionSynced, latest); err != nil {
		slog.Warn("openai_codex_version_sync_persist_failed", "version", latest, "error", err)
		return
	}
	s.settingService.InvalidateOpenAICodexClientVersionCache()
	s.recordObservedCLIVersion(latest)
	slog.Info("openai_codex_version_synced", "previous", current, "version", latest)
}

func (s *OpenAICodexVersionSyncService) recordObservedCLIVersion(version string) {
	version = NormalizeCodexClientVersion(version)
	if version == "" {
		return
	}
	s.releaseMu.Lock()
	defer s.releaseMu.Unlock()
	if len(s.releaseState.CLI) == 0 || CompareVersions(version, s.releaseState.CLI[0]) > 0 {
		cli := append([]string{version}, s.releaseState.CLI...)
		s.releaseState.CLI = cli[:min(len(cli), codexReleaseHistoryLimit)]
		if s.runtimeLoaded {
			s.publishRuntimeLocked()
		}
	}
}

// SyncOfficialReleases 执行一轮有界超时的官方 Desktop 安装包与三平台 OS 版本自动发现，
// 将新结果合并写入 SettingKeyOpenAICodexReleases 并发布到进程内运行时。
// 任意平台或网络失败均只记录错误并保留既有核验值 / 内置种子，不影响既有 GitHub CLI 同步。
func (s *OpenAICodexVersionSyncService) SyncOfficialReleases(ctx context.Context) {
	if s == nil || s.settingRepo == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if !s.autoSyncEnabled(ctx) {
		s.reloadProfileRuntime()
		return
	}

	for _, platform := range codexReleasePlatforms {
		if ctx.Err() != nil {
			return
		}
		s.releaseMu.Lock()
		entry := s.releaseState.Desktop[platform]
		s.releaseMu.Unlock()

		var previous codexrelease.Release
		if len(entry.History) > 0 {
			previous = entry.History[0]
		}
		release, err := s.safeCheckRelease(ctx, platform, previous)
		if err == nil {
			entry, err = entry.accept(release)
		}
		checkedAt := s.now().UTC()
		entry.CheckedAt, entry.Error = &checkedAt, ""
		if err != nil {
			entry.Error = err.Error()
			slog.Warn("openai_codex_desktop_release_check_failed", "platform", platform, "error", err)
		}

		s.releaseMu.Lock()
		desktop := maps.Clone(s.releaseState.Desktop)
		if desktop == nil {
			desktop = map[codexrelease.Platform]codexPlatformReleases{}
		}
		desktop[platform] = entry
		s.releaseState.Desktop = desktop
		s.releaseMu.Unlock()

		if ctx.Err() != nil {
			return
		}
		s.refreshOSVersion(ctx, platform)
	}

	stored := loadStoredCodexReleaseState(ctx, s.settingRepo)
	s.releaseMu.Lock()
	if live := codexClientVersionFromUA(codexCanonicalUserAgent()); live != "" &&
		(len(s.releaseState.CLI) == 0 || CompareVersions(live, s.releaseState.CLI[0]) > 0) {
		cli := append([]string{live}, s.releaseState.CLI...)
		s.releaseState.CLI = cli[:min(len(cli), codexReleaseHistoryLimit)]
	}
	if stored != nil {
		s.releaseState = s.releaseState.merge(*stored)
	}
	data, err := json.Marshal(s.releaseState)
	s.runtimeLoaded = true
	s.publishRuntimeLocked()
	s.releaseMu.Unlock()

	if err == nil {
		persistCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), codexClientProfileDBTimout)
		err = s.settingRepo.Set(persistCtx, SettingKeyOpenAICodexReleases, string(data))
		cancel()
	}
	if err != nil {
		slog.Warn("openai_codex_release_state_persist_failed", "error", err)
	}
}

// safeCheckRelease 为外部官方安装包解析加注严格超时和 panic 恢复，避免上游异常拖垮网关。
func (s *OpenAICodexVersionSyncService) safeCheckRelease(
	ctx context.Context,
	platform codexrelease.Platform,
	previous codexrelease.Release,
) (release codexrelease.Release, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			release, err = codexrelease.Release{}, fmt.Errorf("codex release check panicked: %v", recovered)
		}
	}()
	client, clientErr := s.getReleaseHTTPClient()
	if clientErr != nil {
		return codexrelease.Release{}, clientErr
	}
	checkFn := s.checkRelease
	if checkFn == nil {
		checkFn = codexrelease.Check
	}
	reqCtx, cancel := context.WithTimeout(ctx, codexReleasePlatformTimeout)
	defer cancel()
	return checkFn(reqCtx, client, platform, previous)
}

func (s *OpenAICodexVersionSyncService) refreshOSVersion(ctx context.Context, platform codexrelease.Platform) {
	s.releaseMu.Lock()
	entry := s.releaseState.OS[platform]
	s.releaseMu.Unlock()

	version, err := s.safeCheckOSVersion(ctx, platform)
	now := s.now().UTC()
	entry.CheckedAt, entry.Error = &now, ""
	if err != nil {
		entry.Error = err.Error()
		slog.Warn("openai_codex_os_version_check_failed", "platform", platform, "error", err)
	} else {
		entry.Version, entry.VerifiedAt = version, &now
	}

	s.releaseMu.Lock()
	osVersions := maps.Clone(s.releaseState.OS)
	if osVersions == nil {
		osVersions = map[codexrelease.Platform]codexOSRelease{}
	}
	osVersions[platform] = entry
	s.releaseState.OS = osVersions
	s.releaseMu.Unlock()
}

func (s *OpenAICodexVersionSyncService) safeCheckOSVersion(ctx context.Context, platform codexrelease.Platform) (version string, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			version, err = "", fmt.Errorf("codex os version check panicked: %v", recovered)
		}
	}()
	client, clientErr := s.getReleaseHTTPClient()
	if clientErr != nil {
		return "", clientErr
	}
	checkFn := s.checkOSVersion
	if checkFn == nil {
		checkFn = codexrelease.CheckOSVersion
	}
	reqCtx, cancel := context.WithTimeout(ctx, codexOSVersionCheckTimeout)
	defer cancel()
	return checkFn(reqCtx, client, platform, s.now())
}

// reloadProfileRuntime 从设置仓储读取全局预设与持久化发布记录并刷新运行时快照；
// 读库失败的项保留旧值，不因瞬时错误抖动出站身份。
func (s *OpenAICodexVersionSyncService) reloadProfileRuntime() {
	if s == nil || s.settingRepo == nil {
		return
	}
	dbCtx, cancel := context.WithTimeout(s.ctx, codexClientProfileDBTimout)
	defer cancel()

	raw, err := s.settingRepo.GetValue(dbCtx, SettingKeyOpenAICodexClientProfile)
	profileOK := err == nil || errors.Is(err, ErrSettingNotFound)
	if !profileOK {
		slog.Warn("openai_codex_client_profile_unreadable", "error", err)
	}
	stored := loadStoredCodexReleaseState(dbCtx, s.settingRepo)

	s.releaseMu.Lock()
	defer s.releaseMu.Unlock()
	if profileOK && raw != s.globalProfileRaw {
		s.globalProfileRaw, s.globalProfile = raw, nil
		if trimmed := strings.TrimSpace(raw); trimmed != "" {
			if parsed, parseErr := ParseCodexClientProfile(json.RawMessage(trimmed)); parseErr != nil {
				slog.Warn("openai_codex_client_profile_invalid_ignored", "error", parseErr)
			} else {
				s.globalProfile = parsed
			}
		}
	}
	if stored != nil {
		s.releaseState = s.releaseState.merge(*stored)
	}
	s.runtimeLoaded = true
	s.publishRuntimeLocked()
}

func (s *OpenAICodexVersionSyncService) setCachedGlobalProfile(raw string, profile *CodexClientProfile) {
	if s == nil {
		return
	}
	s.releaseMu.Lock()
	defer s.releaseMu.Unlock()
	s.globalProfileRaw = raw
	s.globalProfile = profile
	s.runtimeLoaded = true
	s.publishRuntimeLocked()
}

func (s *OpenAICodexVersionSyncService) publishRuntimeLocked() {
	state := s.releaseState
	publishCodexProfileRuntime(s.globalProfile, &state)
}

func (s *OpenAICodexVersionSyncService) getReleaseHTTPClient() (*http.Client, error) {
	s.releaseClientMu.Lock()
	defer s.releaseClientMu.Unlock()
	if s.releaseClient != nil {
		return s.releaseClient, nil
	}
	if s.releaseClientErr != nil {
		return nil, s.releaseClientErr
	}
	var (
		proxyURL           string
		allowDirectOnError bool
	)
	if s.settingService != nil && s.settingService.cfg != nil {
		proxyURL = strings.TrimSpace(s.settingService.cfg.Update.ProxyURL)
		allowDirectOnError = s.settingService.cfg.Security.ProxyFallback.AllowDirectOnError
	}
	if proxyURL != "" {
		client, err := httpclient.GetClient(httpclient.Options{
			ProxyURL: proxyURL,
			Timeout:  codexReleaseHTTPTimeout,
		})
		if err != nil {
			if !allowDirectOnError {
				// 瞬时代理/客户端初始化失败不永久缓存，下次同步自动重试。
				return nil, err
			}
			client = &http.Client{Timeout: codexReleaseHTTPTimeout}
		}
		s.releaseClient = client
		return s.releaseClient, nil
	}
	s.releaseClient = &http.Client{Timeout: codexReleaseHTTPTimeout}
	return s.releaseClient, nil
}

func (s *OpenAICodexVersionSyncService) now() time.Time {
	if s != nil && s.nowFunc != nil {
		return s.nowFunc()
	}
	return time.Now()
}

// fetchLatestStableVersion 取官方最新稳定版客户端版本号；取不到时返回空串，
// 由调用方保持既有值（不清空、不降级），各失败分支自行落日志。
//
// 主路径 /releases/latest：该端点本身就排除 draft 与 prerelease，直接给出最新正式发布，
// 因此不受该仓库预发布密度的影响，也不需要为了「窗口里得有一条稳定版」而多拉数据——
// 实测单条 release 约 0.3MB，而 per_page=30 的列表页约 10MB。
//
// 回退列表扫描：latest 是跨 tag 家族按 published_at 取的，若同仓库其他组件
// （如 rusty-v8-*）某天发了正式 release 而成为 latest，主路径会被 rust-v 前缀过滤挡掉；
// 此时必须扫一页 release 才能继续跟随官方版本，否则版本号会静默停更。
// 两条路径共用同一套过滤（前缀 / draft / prerelease / 版本号形态），语义不会分叉。
func (s *OpenAICodexVersionSyncService) fetchLatestStableVersion(ctx context.Context) string {
	release, err := s.githubClient.FetchLatestRelease(ctx, openAICodexVersionSyncRepo)
	if err != nil {
		slog.Warn("openai_codex_version_sync_latest_fetch_failed", "error", err)
	} else if version := latestCodexStableReleaseVersion([]*GitHubRelease{release}); version != "" {
		return version
	}

	// 主路径没拿到可用版本（抓取失败，或 latest 不是客户端 tag 家族的稳定版）。
	releases, err := s.githubClient.FetchRecentReleases(ctx, openAICodexVersionSyncRepo, openAICodexVersionSyncPerPage)
	if err != nil {
		slog.Warn("openai_codex_version_sync_fetch_failed", "error", err)
		return ""
	}
	version := latestCodexStableReleaseVersion(releases)
	if version == "" {
		slog.Warn("openai_codex_version_sync_no_stable_release", "repo", openAICodexVersionSyncRepo)
	}
	return version
}

// autoSyncEnabled 读取面板开关。缺失或空值视为开启，与设置默认值一致；
// 读取失败时保持开启，避免一次数据库抖动就静默停掉版本跟随。
func (s *OpenAICodexVersionSyncService) autoSyncEnabled(ctx context.Context) bool {
	value, err := s.settingRepo.GetValue(ctx, SettingKeyOpenAICodexVersionAutoSyncEnabled)
	if err != nil {
		return true
	}
	if strings.TrimSpace(value) == "" {
		return true
	}
	return strings.TrimSpace(value) == "true"
}

func (s *OpenAICodexVersionSyncService) currentSyncedVersion(ctx context.Context) string {
	value, err := s.settingRepo.GetValue(ctx, SettingKeyOpenAICodexClientVersionSynced)
	if err != nil {
		return ""
	}
	return value
}

// latestCodexStableReleaseVersion 从 release 列表里挑出最大的稳定版客户端版本号。
// 过滤条件：tag 前缀为 rust-v（排除同仓库其他组件的 tag）、非草稿、非预发布、
// 版本号不带 -alpha/-beta 之类后缀。取最大值而非最新发布，避免重新发布历史 tag 造成回退。
// 主路径的单条 /releases/latest 结果也走本函数（单元素切片），保证两条取数路径的过滤语义一致。
func latestCodexStableReleaseVersion(releases []*GitHubRelease) string {
	best := ""
	for _, release := range releases {
		if release == nil || release.Draft || release.Prerelease {
			continue
		}
		tag := strings.TrimSpace(release.TagName)
		if !strings.HasPrefix(tag, openAICodexVersionTagPrefix) {
			continue
		}
		version := NormalizeCodexClientVersion(strings.TrimPrefix(tag, openAICodexVersionTagPrefix))
		if version == "" || strings.Contains(version, "-") {
			continue
		}
		if best == "" || CompareVersions(version, best) > 0 {
			best = version
		}
	}
	return best
}
