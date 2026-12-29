package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/google/uuid"
)

const (
	OfficialResetTriggerModeAny = "any"
	OfficialResetTriggerModeAll = "all"

	subscriptionOfficialResetRolloverMinDelta = 6 * time.Hour
	subscriptionOfficialResetCooldown         = 6 * time.Hour
	subscriptionOfficialResetTickInterval     = 3 * time.Minute
	subscriptionOfficialResetProbeCooldown    = 10 * time.Minute
	subscriptionOfficialResetProbeTimeout     = 10 * time.Second
	subscriptionOfficialResetLeaderLockKey    = "jobs:subscription-official-reset-sync"
	subscriptionOfficialResetLeaderLockTTL    = 2 * time.Minute
	subscriptionOfficialResetGroupLockPrefix  = "jobs:subscription-official-reset:group:"
	subscriptionOfficialResetGroupLockTTL     = 30 * time.Second
	subscriptionOfficialResetQueueCapacity    = 256
)

// SubscriptionOfficialResetPolicy defines the persisted per-group sync policy
// stored in the settings table under SettingKeySubGroupOfficialResetPolicies.
type SubscriptionOfficialResetPolicy struct {
	Enabled      bool   `json:"enabled"`
	TriggerMode  string `json:"trigger_mode"`  // "any" (default) | "all"
	ResetDaily   bool   `json:"reset_daily"`   // default false
	ResetWeekly  bool   `json:"reset_weekly"`  // default true
	ResetMonthly bool   `json:"reset_monthly"` // default false
}

// SubscriptionOfficialResetState holds per-group runtime baselines and sync
// metadata stored under SettingKeySubGroupOfficialResetStatePrefix + groupID.
type SubscriptionOfficialResetState struct {
	ObservedResetAt        map[string]string `json:"observed_reset_at,omitempty"`
	PendingResetAccountIDs []int64           `json:"pending_reset_account_ids,omitempty"`
	LastSyncedAt           string            `json:"last_synced_at,omitempty"`
	LastSyncedCount        int               `json:"last_synced_count,omitempty"`
	LastTriggerAccountID   int64             `json:"last_trigger_account_id,omitempty"`
}

// GroupOfficialResetSyncConfig is attached to service.Group and dto.AdminGroup
// ONLY (never user-facing dto.Group).
type GroupOfficialResetSyncConfig struct {
	Enabled         bool   `json:"enabled"`
	TriggerMode     string `json:"trigger_mode"`
	ResetDaily      bool   `json:"reset_daily"`
	ResetWeekly     bool   `json:"reset_weekly"`
	ResetMonthly    bool   `json:"reset_monthly"`
	LastSyncedAt    string `json:"last_synced_at,omitempty"`    // read-only
	LastSyncedCount int    `json:"last_synced_count,omitempty"` // read-only
}

// ValidateGroupOfficialResetSyncConfig validates an incoming official reset sync config.
// Only OpenAI subscription groups may enable this feature; when enabled, trigger_mode
// must be "", "any", or "all", and at least one usage window must be selected.
func ValidateGroupOfficialResetSyncConfig(platform, subscriptionType string, cfg *GroupOfficialResetSyncConfig) error {
	if cfg == nil || !cfg.Enabled {
		return nil
	}
	if platform != PlatformOpenAI || subscriptionType != SubscriptionTypeSubscription {
		return infraerrors.BadRequest(
			"INVALID_OFFICIAL_RESET_SYNC_CONFIG",
			"official reset sync is only supported for OpenAI subscription groups",
		)
	}
	mode := strings.TrimSpace(cfg.TriggerMode)
	if mode != "" && mode != OfficialResetTriggerModeAny && mode != OfficialResetTriggerModeAll {
		return infraerrors.BadRequest(
			"INVALID_OFFICIAL_RESET_SYNC_CONFIG",
			fmt.Sprintf("invalid trigger_mode %q: must be 'any' or 'all'", cfg.TriggerMode),
		)
	}
	if !cfg.ResetDaily && !cfg.ResetWeekly && !cfg.ResetMonthly {
		return infraerrors.BadRequest(
			"INVALID_OFFICIAL_RESET_SYNC_CONFIG",
			"at least one usage window (daily, weekly, or monthly) must be selected when official reset sync is enabled",
		)
	}
	return nil
}

// NormalizeGroupOfficialResetSyncConfig normalizes a config into a persisted policy.
// Unsupported platform/subscription types are silently normalized to disabled.
func NormalizeGroupOfficialResetSyncConfig(platform, subscriptionType string, cfg *GroupOfficialResetSyncConfig) SubscriptionOfficialResetPolicy {
	defaultPolicy := SubscriptionOfficialResetPolicy{
		Enabled:      false,
		TriggerMode:  OfficialResetTriggerModeAny,
		ResetDaily:   false,
		ResetWeekly:  true,
		ResetMonthly: false,
	}
	if platform != PlatformOpenAI || subscriptionType != SubscriptionTypeSubscription || cfg == nil {
		return defaultPolicy
	}
	mode := strings.TrimSpace(cfg.TriggerMode)
	if mode != OfficialResetTriggerModeAny && mode != OfficialResetTriggerModeAll {
		mode = OfficialResetTriggerModeAny
	}
	policy := SubscriptionOfficialResetPolicy{
		Enabled:      cfg.Enabled,
		TriggerMode:  mode,
		ResetDaily:   cfg.ResetDaily,
		ResetWeekly:  cfg.ResetWeekly,
		ResetMonthly: cfg.ResetMonthly,
	}
	if !policy.Enabled && !policy.ResetDaily && !policy.ResetWeekly && !policy.ResetMonthly {
		policy.ResetWeekly = true
	}
	return policy
}

func subscriptionOfficialResetStateKey(groupID int64) string {
	return SettingKeySubGroupOfficialResetStatePrefix + strconv.FormatInt(groupID, 10)
}

func buildGroupOfficialResetSyncConfig(policy SubscriptionOfficialResetPolicy, state *SubscriptionOfficialResetState) *GroupOfficialResetSyncConfig {
	mode := policy.TriggerMode
	if mode != OfficialResetTriggerModeAny && mode != OfficialResetTriggerModeAll {
		mode = OfficialResetTriggerModeAny
	}
	cfg := &GroupOfficialResetSyncConfig{
		Enabled:      policy.Enabled,
		TriggerMode:  mode,
		ResetDaily:   policy.ResetDaily,
		ResetWeekly:  policy.ResetWeekly,
		ResetMonthly: policy.ResetMonthly,
	}
	if state != nil {
		cfg.LastSyncedAt = state.LastSyncedAt
		cfg.LastSyncedCount = state.LastSyncedCount
	}
	return cfg
}

// Package-level mutexes for policy map RMW and per-group state serialization.
var (
	subscriptionOfficialResetPolicyMu sync.Mutex
	subscriptionOfficialResetGroupMus sync.Map // groupID(int64) -> *sync.Mutex
)

func lockSubscriptionOfficialResetGroup(groupID int64) func() {
	muAny, _ := subscriptionOfficialResetGroupMus.LoadOrStore(groupID, &sync.Mutex{})
	mu, ok := muAny.(*sync.Mutex)
	if !ok {
		return func() {}
	}
	mu.Lock()
	return mu.Unlock
}

func loadSubscriptionOfficialResetPolicies(ctx context.Context, settingRepo SettingRepository) (map[string]SubscriptionOfficialResetPolicy, error) {
	if settingRepo == nil {
		return map[string]SubscriptionOfficialResetPolicy{}, nil
	}
	raw, err := settingRepo.GetValue(ctx, SettingKeySubGroupOfficialResetPolicies)
	if err != nil {
		if errors.Is(err, ErrSettingNotFound) {
			return map[string]SubscriptionOfficialResetPolicy{}, nil
		}
		return nil, err
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return map[string]SubscriptionOfficialResetPolicy{}, nil
	}
	policies := make(map[string]SubscriptionOfficialResetPolicy)
	if err := json.Unmarshal([]byte(raw), &policies); err != nil {
		slog.Warn("subscription_official_reset_policies_corrupt", "error", err)
		return map[string]SubscriptionOfficialResetPolicy{}, nil
	}
	return policies, nil
}

func saveSubscriptionOfficialResetPoliciesLocked(ctx context.Context, settingRepo SettingRepository, policies map[string]SubscriptionOfficialResetPolicy) error {
	if settingRepo == nil {
		return nil
	}
	if len(policies) == 0 {
		return settingRepo.Set(ctx, SettingKeySubGroupOfficialResetPolicies, "{}")
	}
	encoded, err := json.Marshal(policies)
	if err != nil {
		return fmt.Errorf("marshal official reset policies: %w", err)
	}
	return settingRepo.Set(ctx, SettingKeySubGroupOfficialResetPolicies, string(encoded))
}

func loadSubscriptionOfficialResetState(ctx context.Context, settingRepo SettingRepository, groupID int64) (*SubscriptionOfficialResetState, error) {
	if settingRepo == nil || groupID <= 0 {
		return &SubscriptionOfficialResetState{}, nil
	}
	raw, err := settingRepo.GetValue(ctx, subscriptionOfficialResetStateKey(groupID))
	if err != nil {
		if errors.Is(err, ErrSettingNotFound) {
			return &SubscriptionOfficialResetState{}, nil
		}
		return nil, err
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return &SubscriptionOfficialResetState{}, nil
	}
	var state SubscriptionOfficialResetState
	if err := json.Unmarshal([]byte(raw), &state); err != nil {
		slog.Warn("subscription_official_reset_state_corrupt", "group_id", groupID, "error", err)
		return &SubscriptionOfficialResetState{}, nil
	}
	return &state, nil
}

func saveSubscriptionOfficialResetState(ctx context.Context, settingRepo SettingRepository, groupID int64, state *SubscriptionOfficialResetState) error {
	if settingRepo == nil || groupID <= 0 || state == nil {
		return nil
	}
	encoded, err := json.Marshal(state)
	if err != nil {
		return fmt.Errorf("marshal official reset state for group %d: %w", groupID, err)
	}
	return settingRepo.Set(ctx, subscriptionOfficialResetStateKey(groupID), string(encoded))
}

func parseSubscriptionOfficialResetState(raw string) *SubscriptionOfficialResetState {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	var state SubscriptionOfficialResetState
	if err := json.Unmarshal([]byte(raw), &state); err != nil {
		return nil
	}
	return &state
}

func hydrateGroupsOfficialResetSync(ctx context.Context, settingRepo SettingRepository, groups []Group) {
	if settingRepo == nil || len(groups) == 0 {
		return
	}
	policies, err := loadSubscriptionOfficialResetPolicies(ctx, settingRepo)
	if err != nil || len(policies) == 0 {
		return
	}

	stateKeys := make([]string, 0, len(groups))
	for i := range groups {
		key := strconv.FormatInt(groups[i].ID, 10)
		if _, ok := policies[key]; ok {
			stateKeys = append(stateKeys, subscriptionOfficialResetStateKey(groups[i].ID))
		}
	}
	if len(stateKeys) == 0 {
		return
	}

	rawStates, err := settingRepo.GetMultiple(ctx, stateKeys)
	if err != nil {
		rawStates = nil
	}

	for i := range groups {
		g := &groups[i]
		key := strconv.FormatInt(g.ID, 10)
		policy, ok := policies[key]
		if !ok {
			continue
		}
		var state *SubscriptionOfficialResetState
		if rawStates != nil {
			if raw, found := rawStates[subscriptionOfficialResetStateKey(g.ID)]; found {
				state = parseSubscriptionOfficialResetState(raw)
			}
		}
		g.OfficialResetSync = buildGroupOfficialResetSyncConfig(policy, state)
	}
}

func hydrateGroupOfficialResetSync(ctx context.Context, settingRepo SettingRepository, group *Group) {
	if settingRepo == nil || group == nil || group.ID <= 0 {
		return
	}
	policies, err := loadSubscriptionOfficialResetPolicies(ctx, settingRepo)
	if err != nil {
		return
	}
	policy, ok := policies[strconv.FormatInt(group.ID, 10)]
	if !ok {
		return
	}
	state, err := loadSubscriptionOfficialResetState(ctx, settingRepo, group.ID)
	if err != nil {
		state = nil
	}
	group.OfficialResetSync = buildGroupOfficialResetSyncConfig(policy, state)
}

func getGroupOfficialResetPolicy(ctx context.Context, settingRepo SettingRepository, groupID int64) (SubscriptionOfficialResetPolicy, bool, error) {
	if settingRepo == nil || groupID <= 0 {
		return SubscriptionOfficialResetPolicy{}, false, nil
	}
	policies, err := loadSubscriptionOfficialResetPolicies(ctx, settingRepo)
	if err != nil {
		return SubscriptionOfficialResetPolicy{}, false, err
	}
	policy, ok := policies[strconv.FormatInt(groupID, 10)]
	return policy, ok, nil
}

// upsertGroupOfficialResetPolicy saves a group's policy and performs state
// transitions:
//   - On disable (enabled == false): clears ObservedResetAt and PendingResetAccountIDs
//     while preserving LastSyncedAt / LastSyncedCount.
//   - On enable transition (false -> true): clears stale baselines/pending entries and
//     seeds ObservedResetAt from currently bound eligible accounts with codex_7d_reset_at > now.
func upsertGroupOfficialResetPolicy(
	ctx context.Context,
	settingRepo SettingRepository,
	accountRepo AccountRepository,
	groupID int64,
	policy SubscriptionOfficialResetPolicy,
	now time.Time,
) (*GroupOfficialResetSyncConfig, error) {
	if settingRepo == nil || groupID <= 0 {
		return buildGroupOfficialResetSyncConfig(policy, nil), nil
	}

	unlockGroup := lockSubscriptionOfficialResetGroup(groupID)
	defer unlockGroup()

	subscriptionOfficialResetPolicyMu.Lock()
	policies, err := loadSubscriptionOfficialResetPolicies(ctx, settingRepo)
	if err != nil {
		subscriptionOfficialResetPolicyMu.Unlock()
		return nil, err
	}
	key := strconv.FormatInt(groupID, 10)
	prevPolicy, hadPrev := policies[key]
	wasEnabled := hadPrev && prevPolicy.Enabled
	policies[key] = policy
	if err := saveSubscriptionOfficialResetPoliciesLocked(ctx, settingRepo, policies); err != nil {
		subscriptionOfficialResetPolicyMu.Unlock()
		return nil, err
	}
	subscriptionOfficialResetPolicyMu.Unlock()

	state, err := loadSubscriptionOfficialResetState(ctx, settingRepo, groupID)
	if err != nil {
		state = &SubscriptionOfficialResetState{}
	}

	switch {
	case !policy.Enabled:
		// Clear baselines and pending reset tracking so re-enabling weeks later
		// cannot falsely fire on a stale baseline; preserve LastSyncedAt/LastSyncedCount.
		if len(state.ObservedResetAt) > 0 || len(state.PendingResetAccountIDs) > 0 {
			state.ObservedResetAt = nil
			state.PendingResetAccountIDs = nil
			if saveErr := saveSubscriptionOfficialResetState(ctx, settingRepo, groupID, state); saveErr != nil {
				slog.Warn("subscription_official_reset_clear_state_failed", "group_id", groupID, "error", saveErr)
			}
		}
	case !wasEnabled && policy.Enabled:
		// Smart baseline seeding on false -> true transition.
		state.ObservedResetAt = seedOfficialResetBaselines(ctx, accountRepo, groupID, now)
		state.PendingResetAccountIDs = nil
		if saveErr := saveSubscriptionOfficialResetState(ctx, settingRepo, groupID, state); saveErr != nil {
			slog.Warn("subscription_official_reset_seed_state_failed", "group_id", groupID, "error", saveErr)
		}
	}

	refreshSubscriptionOfficialResetEnabledGroups(ctx)
	return buildGroupOfficialResetSyncConfig(policy, state), nil
}

func seedOfficialResetBaselines(ctx context.Context, accountRepo AccountRepository, groupID int64, now time.Time) map[string]string {
	if accountRepo == nil || groupID <= 0 {
		return nil
	}
	accounts, err := accountRepo.ListByGroup(ctx, groupID)
	if err != nil {
		slog.Warn("subscription_official_reset_seed_list_failed", "group_id", groupID, "error", err)
		return nil
	}
	var observed map[string]string
	for i := range accounts {
		acc := &accounts[i]
		if !isEligibleOfficialResetAccount(acc) {
			continue
		}
		resetAt, ok := extractAccountOfficial7dResetAt(acc)
		if !ok || !resetAt.After(now) {
			continue
		}
		if observed == nil {
			observed = make(map[string]string)
		}
		observed[strconv.FormatInt(acc.ID, 10)] = resetAt.UTC().Format(time.RFC3339)
	}
	return observed
}

// copyGroupOfficialResetPolicy copies the source group's policy (if any) to the
// target group with clean runtime state (no baselines, no pending IDs, no last sync).
func copyGroupOfficialResetPolicy(ctx context.Context, settingRepo SettingRepository, sourceGroupID, targetGroupID int64) {
	if settingRepo == nil || sourceGroupID <= 0 || targetGroupID <= 0 {
		return
	}
	subscriptionOfficialResetPolicyMu.Lock()
	policies, err := loadSubscriptionOfficialResetPolicies(ctx, settingRepo)
	if err != nil {
		subscriptionOfficialResetPolicyMu.Unlock()
		return
	}
	sourcePolicy, ok := policies[strconv.FormatInt(sourceGroupID, 10)]
	if !ok {
		subscriptionOfficialResetPolicyMu.Unlock()
		return
	}
	policies[strconv.FormatInt(targetGroupID, 10)] = sourcePolicy
	if saveErr := saveSubscriptionOfficialResetPoliciesLocked(ctx, settingRepo, policies); saveErr != nil {
		subscriptionOfficialResetPolicyMu.Unlock()
		slog.Warn("subscription_official_reset_copy_policy_failed", "source_group_id", sourceGroupID, "target_group_id", targetGroupID, "error", saveErr)
		return
	}
	subscriptionOfficialResetPolicyMu.Unlock()
	refreshSubscriptionOfficialResetEnabledGroups(ctx)
}

func deleteGroupOfficialResetConfig(ctx context.Context, settingRepo SettingRepository, groupID int64) {
	if settingRepo == nil || groupID <= 0 {
		return
	}
	unlockGroup := lockSubscriptionOfficialResetGroup(groupID)
	defer unlockGroup()

	subscriptionOfficialResetPolicyMu.Lock()
	policies, err := loadSubscriptionOfficialResetPolicies(ctx, settingRepo)
	if err == nil {
		key := strconv.FormatInt(groupID, 10)
		if _, exists := policies[key]; exists {
			delete(policies, key)
			if saveErr := saveSubscriptionOfficialResetPoliciesLocked(ctx, settingRepo, policies); saveErr != nil {
				slog.Warn("subscription_official_reset_delete_policy_failed", "group_id", groupID, "error", saveErr)
			}
		}
	}
	subscriptionOfficialResetPolicyMu.Unlock()

	if delErr := settingRepo.Delete(ctx, subscriptionOfficialResetStateKey(groupID)); delErr != nil {
		slog.Warn("subscription_official_reset_delete_state_failed", "group_id", groupID, "error", delErr)
	}
	refreshSubscriptionOfficialResetEnabledGroups(ctx)
}

func isEligibleOfficialResetAccount(acc *Account) bool {
	return acc != nil &&
		acc.Platform == PlatformOpenAI &&
		(acc.Type == AccountTypeOAuth || acc.Type == AccountTypeCPR) &&
		!acc.IsOpenAISIWC() &&
		acc.Status == StatusActive &&
		!acc.IsShadow()
}

// extractAccountOfficial7dResetAt extracts the authoritative 7-day official
// reset timestamp for eligible OpenAI accounts.
//   - OAuth accounts store codex_7d_reset_at directly in extra.
//   - CPR accounts store their read-only quota window in extra.cpr_account_snapshot
//     and may also receive codex_7d_reset_at from relay response headers; take
//     whichever valid timestamp is later so a stale cached snapshot never masks
//     a newer rollover observed via live relay headers.
func extractAccountOfficial7dResetAt(acc *Account) (time.Time, bool) {
	if acc == nil {
		return time.Time{}, false
	}
	headerResetAt, hasHeader := extractCodex7dResetAt(acc.Extra)
	if acc.IsCPR() {
		if snap := readCPRAccountSnapshot(acc); snap != nil && snap.SevenDay != nil && snap.SevenDay.ResetsAt != nil && !snap.SevenDay.ResetsAt.IsZero() {
			snapResetAt := snap.SevenDay.ResetsAt.UTC()
			if !hasHeader || !headerResetAt.After(snapResetAt) {
				return snapResetAt, true
			}
			return headerResetAt, true
		}
	}
	return headerResetAt, hasHeader
}

func extractCodex7dResetAt(extra map[string]any) (time.Time, bool) {
	if len(extra) == 0 {
		return time.Time{}, false
	}
	raw, ok := extra["codex_7d_reset_at"]
	if !ok || raw == nil {
		return time.Time{}, false
	}
	str, ok := raw.(string)
	if !ok {
		str = fmt.Sprint(raw)
	}
	str = strings.TrimSpace(str)
	if str == "" {
		return time.Time{}, false
	}
	parsed, err := parseTime(str)
	if err != nil || parsed.IsZero() {
		return time.Time{}, false
	}
	return parsed.UTC(), true
}

func accountBoundGroupIDs(acc *Account) []int64 {
	if acc == nil {
		return nil
	}
	seen := make(map[int64]struct{}, len(acc.GroupIDs)+len(acc.AccountGroups))
	out := make([]int64, 0, len(acc.GroupIDs)+len(acc.AccountGroups))
	for _, gid := range acc.GroupIDs {
		if gid <= 0 {
			continue
		}
		if _, dup := seen[gid]; dup {
			continue
		}
		seen[gid] = struct{}{}
		out = append(out, gid)
	}
	for i := range acc.AccountGroups {
		gid := acc.AccountGroups[i].GroupID
		if gid <= 0 {
			continue
		}
		if _, dup := seen[gid]; dup {
			continue
		}
		seen[gid] = struct{}{}
		out = append(out, gid)
	}
	return out
}

type subscriptionGroupQuotaResetter interface {
	ResetActiveGroupSubscriptions(ctx context.Context, groupID int64, resetDaily, resetWeekly, resetMonthly bool) (int, error)
}

type subscriptionOfficialResetQuotaProber interface {
	QueryUsage(ctx context.Context, accountID int64) (*OpenAIQuotaUsage, error)
}

type subscriptionOfficialResetCPRProber interface {
	FetchAccountState(ctx context.Context, account *Account) (*CPRAccountState, error)
	RefreshQuota(ctx context.Context, account *Account) error
}

var subscriptionOfficialResetTargetRegistry struct {
	sync.RWMutex
	target subscriptionGroupQuotaResetter
}

func setSubscriptionOfficialResetTarget(target subscriptionGroupQuotaResetter) {
	subscriptionOfficialResetTargetRegistry.Lock()
	subscriptionOfficialResetTargetRegistry.target = target
	subscriptionOfficialResetTargetRegistry.Unlock()
}

func clearSubscriptionOfficialResetTarget(target subscriptionGroupQuotaResetter) {
	subscriptionOfficialResetTargetRegistry.Lock()
	if subscriptionOfficialResetTargetRegistry.target == target {
		subscriptionOfficialResetTargetRegistry.target = nil
	}
	subscriptionOfficialResetTargetRegistry.Unlock()
}

func getSubscriptionOfficialResetTarget() subscriptionGroupQuotaResetter {
	subscriptionOfficialResetTargetRegistry.RLock()
	target := subscriptionOfficialResetTargetRegistry.target
	subscriptionOfficialResetTargetRegistry.RUnlock()
	return target
}

var subscriptionOfficialResetSyncerRegistry struct {
	sync.RWMutex
	syncer *SubscriptionOfficialResetSyncer
}

func setSubscriptionOfficialResetSyncer(syncer *SubscriptionOfficialResetSyncer) {
	subscriptionOfficialResetSyncerRegistry.Lock()
	subscriptionOfficialResetSyncerRegistry.syncer = syncer
	subscriptionOfficialResetSyncerRegistry.Unlock()
}

func clearSubscriptionOfficialResetSyncer(syncer *SubscriptionOfficialResetSyncer) {
	subscriptionOfficialResetSyncerRegistry.Lock()
	if subscriptionOfficialResetSyncerRegistry.syncer == syncer {
		subscriptionOfficialResetSyncerRegistry.syncer = nil
	}
	subscriptionOfficialResetSyncerRegistry.Unlock()
}

func notifySubscriptionOfficialReset(accountID int64) {
	subscriptionOfficialResetSyncerRegistry.RLock()
	syncer := subscriptionOfficialResetSyncerRegistry.syncer
	subscriptionOfficialResetSyncerRegistry.RUnlock()
	if syncer != nil {
		syncer.Notify(accountID)
	}
}

func refreshSubscriptionOfficialResetEnabledGroups(ctx context.Context) {
	subscriptionOfficialResetSyncerRegistry.RLock()
	syncer := subscriptionOfficialResetSyncerRegistry.syncer
	subscriptionOfficialResetSyncerRegistry.RUnlock()
	if syncer != nil {
		syncer.RefreshEnabledGroups(ctx)
	}
}

// SubscriptionOfficialResetSyncer watches OpenAI Codex 7d reset timestamps for
// eligible OAuth accounts bound to enabled OpenAI subscription groups and
// synchronizes active user subscriptions when an official rollover is confirmed.
type SubscriptionOfficialResetSyncer struct {
	accountRepo    AccountRepository
	settingRepo    SettingRepository
	groupReader    DefaultSubscriptionGroupReader
	quotaProber    subscriptionOfficialResetQuotaProber
	cprQuotaProber subscriptionOfficialResetCPRProber
	resetter       subscriptionGroupQuotaResetter // optional override for tests; falls back to global registry
	audit          *AuditLogService
	leaderLock     LeaderLockCache

	now           func() time.Time
	tickInterval  time.Duration
	probeCooldown time.Duration
	owner         string

	ctx              context.Context
	cancel           context.CancelFunc
	queue            chan int64
	pending          sync.Map // accountID(int64) -> struct{}
	probeCooldowns   sync.Map // accountID(int64) -> time.Time
	hasEnabledGroups atomic.Bool

	start sync.Once
	stop  sync.Once
	wg    sync.WaitGroup
}

func NewSubscriptionOfficialResetSyncer(
	accountRepo AccountRepository,
	settingRepo SettingRepository,
	groupReader DefaultSubscriptionGroupReader,
	quotaProber subscriptionOfficialResetQuotaProber,
	audit *AuditLogService,
	leaderLock LeaderLockCache,
) *SubscriptionOfficialResetSyncer {
	ctx, cancel := context.WithCancel(context.Background())
	return &SubscriptionOfficialResetSyncer{
		accountRepo:   accountRepo,
		settingRepo:   settingRepo,
		groupReader:   groupReader,
		quotaProber:   quotaProber,
		audit:         audit,
		leaderLock:    leaderLock,
		now:           time.Now,
		tickInterval:  subscriptionOfficialResetTickInterval,
		probeCooldown: subscriptionOfficialResetProbeCooldown,
		owner:         uuid.NewString(),
		ctx:           ctx,
		cancel:        cancel,
		queue:         make(chan int64, subscriptionOfficialResetQueueCapacity),
	}
}

func (s *SubscriptionOfficialResetSyncer) SetCPRQuotaProber(prober subscriptionOfficialResetCPRProber) {
	if s == nil {
		return
	}
	s.cprQuotaProber = prober
}

func (s *SubscriptionOfficialResetSyncer) Start() {
	if s == nil || s.accountRepo == nil || s.settingRepo == nil {
		return
	}
	s.start.Do(func() {
		setSubscriptionOfficialResetSyncer(s)
		s.RefreshEnabledGroups(s.ctx)
		s.wg.Add(2)
		go s.runWorker()
		go s.runTicker()
	})
}

func (s *SubscriptionOfficialResetSyncer) Stop() {
	if s == nil {
		return
	}
	s.stop.Do(func() {
		clearSubscriptionOfficialResetSyncer(s)
		s.cancel()
		s.wg.Wait()
	})
}

// RefreshEnabledGroups reloads the policy map to update the lock-free fast-path flag.
func (s *SubscriptionOfficialResetSyncer) RefreshEnabledGroups(ctx context.Context) {
	if s == nil || s.settingRepo == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	policies, err := loadSubscriptionOfficialResetPolicies(ctx, s.settingRepo)
	if err != nil {
		return
	}
	anyEnabled := false
	for _, policy := range policies {
		if policy.Enabled {
			anyEnabled = true
			break
		}
	}
	s.hasEnabledGroups.Store(anyEnabled)
}

// Notify is the non-blocking hot-path hook invoked after Codex usage snapshots
// are persisted. When no groups have official reset sync enabled it returns in ~1ns.
func (s *SubscriptionOfficialResetSyncer) Notify(accountID int64) {
	if s == nil || accountID <= 0 || !s.hasEnabledGroups.Load() {
		return
	}
	if _, loaded := s.pending.LoadOrStore(accountID, struct{}{}); loaded {
		return
	}
	select {
	case <-s.ctx.Done():
		s.pending.Delete(accountID)
	case s.queue <- accountID:
	default:
		s.pending.Delete(accountID)
		slog.Warn("subscription_official_reset_queue_full", "account_id", accountID)
	}
}

func (s *SubscriptionOfficialResetSyncer) runWorker() {
	defer s.wg.Done()
	for {
		select {
		case <-s.ctx.Done():
			return
		case accountID := <-s.queue:
			workCtx, cancel := context.WithTimeout(s.ctx, 30*time.Second)
			if err := s.handleAccountNotification(workCtx, accountID); err != nil && !errors.Is(err, context.Canceled) {
				slog.Warn("subscription_official_reset_handle_failed", "account_id", accountID, "error", err)
			}
			cancel()
			s.pending.Delete(accountID)
		}
	}
}

func (s *SubscriptionOfficialResetSyncer) runTicker() {
	defer s.wg.Done()
	interval := s.tickInterval
	if interval <= 0 {
		interval = subscriptionOfficialResetTickInterval
	}
	timer := time.NewTimer(jitteredInterval(interval, 0.15))
	defer timer.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-timer.C:
			tickCtx, cancel := context.WithTimeout(s.ctx, 90*time.Second)
			s.runActiveTick(tickCtx)
			cancel()
			timer.Reset(jitteredInterval(interval, 0.15))
		}
	}
}

func (s *SubscriptionOfficialResetSyncer) handleAccountNotification(ctx context.Context, accountID int64) error {
	if s == nil || s.accountRepo == nil || s.settingRepo == nil || accountID <= 0 {
		return nil
	}
	policies, err := loadSubscriptionOfficialResetPolicies(ctx, s.settingRepo)
	if err != nil {
		return err
	}
	anyEnabled := false
	for _, p := range policies {
		if p.Enabled {
			anyEnabled = true
			break
		}
	}
	s.hasEnabledGroups.Store(anyEnabled)
	if !anyEnabled {
		return nil
	}

	account, err := s.accountRepo.GetByID(withOpenAIAutoResetContext(ctx), accountID)
	if err != nil {
		return err
	}
	if !isEligibleOfficialResetAccount(account) {
		return nil
	}
	newResetAt, ok := extractAccountOfficial7dResetAt(account)
	if !ok {
		return nil
	}

	groupIDs := accountBoundGroupIDs(account)
	for _, groupID := range groupIDs {
		policy, exists := policies[strconv.FormatInt(groupID, 10)]
		if !exists || !policy.Enabled {
			continue
		}
		if !s.isActiveOpenAISubscriptionGroup(ctx, groupID) {
			continue
		}
		if evalErr := s.evaluateObservation(ctx, groupID, account.ID, newResetAt, nil); evalErr != nil {
			slog.Warn("subscription_official_reset_eval_failed", "group_id", groupID, "account_id", account.ID, "error", evalErr)
		}
	}
	return nil
}

func (s *SubscriptionOfficialResetSyncer) runActiveTick(ctx context.Context) {
	if s == nil || s.accountRepo == nil || s.settingRepo == nil {
		return
	}
	policies, err := loadSubscriptionOfficialResetPolicies(ctx, s.settingRepo)
	if err != nil {
		slog.Warn("subscription_official_reset_tick_load_policies_failed", "error", err)
		return
	}

	enabledGroupIDs := make([]int64, 0, len(policies))
	for rawID, policy := range policies {
		if !policy.Enabled {
			continue
		}
		gid, parseErr := strconv.ParseInt(rawID, 10, 64)
		if parseErr != nil || gid <= 0 {
			continue
		}
		enabledGroupIDs = append(enabledGroupIDs, gid)
	}
	s.hasEnabledGroups.Store(len(enabledGroupIDs) > 0)
	if len(enabledGroupIDs) == 0 {
		return
	}
	slices.Sort(enabledGroupIDs)

	release, acquired := s.tryAcquireLeaderLock(ctx, subscriptionOfficialResetLeaderLockKey, subscriptionOfficialResetLeaderLockTTL)
	if !acquired {
		return
	}
	if release != nil {
		defer release()
	}

	now := s.now().UTC()

	type accountTickState struct {
		acc        *Account
		binding    string
		resetAt    time.Time
		hasResetAt bool
	}
	type groupTickWork struct {
		groupID       int64
		eligibleIDs   []int64
		accountStates []accountTickState
	}

	// Global Pass 1: reconcile every enabled group and evaluate all already-persisted
	// future timestamps before any network probes run, so slow probes in one group can
	// never starve persisted observations in later groups, and expired timestamps never
	// seed an initial baseline ahead of a pending probe.
	groupsWork := make([]groupTickWork, 0, len(enabledGroupIDs))
	for _, groupID := range enabledGroupIDs {
		if ctx.Err() != nil {
			return
		}
		if !s.isActiveOpenAISubscriptionGroup(ctx, groupID) {
			continue
		}
		accounts, listErr := s.accountRepo.ListByGroup(ctx, groupID)
		if listErr != nil {
			slog.Warn("subscription_official_reset_tick_list_accounts_failed", "group_id", groupID, "error", listErr)
			continue
		}

		eligibleAccounts := make([]*Account, 0, len(accounts))
		eligibleIDs := make([]int64, 0, len(accounts))
		for i := range accounts {
			acc := &accounts[i]
			if !isEligibleOfficialResetAccount(acc) {
				continue
			}
			eligibleAccounts = append(eligibleAccounts, acc)
			eligibleIDs = append(eligibleIDs, acc.ID)
		}

		// Prune stale baselines/pending entries and trigger if remaining pending covers all eligible.
		if recErr := s.reconcileGroupStateOnTick(ctx, groupID, eligibleIDs); recErr != nil {
			slog.Warn("subscription_official_reset_reconcile_failed", "group_id", groupID, "error", recErr)
		}

		accountStates := make([]accountTickState, 0, len(eligibleAccounts))
		for _, acc := range eligibleAccounts {
			if ctx.Err() != nil {
				return
			}
			resetAt, hasResetAt := extractAccountOfficial7dResetAt(acc)
			accountStates = append(accountStates, accountTickState{
				acc:        acc,
				binding:    cprQuotaBinding(acc),
				resetAt:    resetAt,
				hasResetAt: hasResetAt,
			})
			if hasResetAt && resetAt.After(now) {
				if evalErr := s.evaluateObservation(ctx, groupID, acc.ID, resetAt, eligibleIDs); evalErr != nil {
					slog.Warn("subscription_official_reset_tick_eval_failed", "group_id", groupID, "account_id", acc.ID, "error", evalErr)
				}
			}
		}

		groupsWork = append(groupsWork, groupTickWork{
			groupID:       groupID,
			eligibleIDs:   eligibleIDs,
			accountStates: accountStates,
		})
	}

	// Global Pass 2: execute bounded network probes and evaluate newly observed resets.
	type tickCPRObservation struct {
		binding string
		resetAt time.Time
	}
	tickObservedCPR := make(map[int64]tickCPRObservation)
	for _, gw := range groupsWork {
		for _, item := range gw.accountStates {
			if ctx.Err() != nil {
				return
			}
			acc := item.acc
			resetAt := item.resetAt
			hasResetAt := item.hasResetAt
			expiredOrMissing := !hasResetAt || !resetAt.After(now)

			var (
				freshResetAt time.Time
				hasFresh     bool
			)
			if acc.IsCPR() && s.cprQuotaProber != nil {
				if cached, ok := tickObservedCPR[acc.ID]; ok && cached.binding == item.binding {
					if _, valid := s.reloadMatchingCPRAccount(ctx, gw.groupID, acc.ID, cached.binding); valid && cached.resetAt.After(now) {
						if !hasResetAt || !resetAt.After(now) || cached.resetAt.After(resetAt) {
							freshResetAt = cached.resetAt
							hasFresh = true
						}
					}
				} else if s.canProbeAccount(acc.ID, now) {
					// CPR polling is strictly observation-only (never writes cpr_account_snapshot
					// to accounts.extra), eliminating stale-snapshot regression and concurrent
					// ResetCredits clobbering. Pre-expiry polls never call RefreshQuota; active
					// refresh is only permitted when the 7d window is expired or missing.
					s.markAccountProbed(acc.ID, now)
					if observedAt, ok := s.probeCPRAccountForOfficialReset(ctx, gw.groupID, acc, now, expiredOrMissing); ok && observedAt.After(now) {
						tickObservedCPR[acc.ID] = tickCPRObservation{binding: item.binding, resetAt: observedAt}
						if !hasResetAt || !resetAt.After(now) || observedAt.After(resetAt) {
							freshResetAt = observedAt
							hasFresh = true
						}
					}
				}
			} else if !acc.IsCPR() && expiredOrMissing && s.quotaProber != nil && s.canProbeAccount(acc.ID, now) {
				s.markAccountProbed(acc.ID, now)
				probeCtx, cancelProbe := context.WithTimeout(withOpenAIAutoResetContext(ctx), subscriptionOfficialResetProbeTimeout)
				usage, probeErr := s.quotaProber.QueryUsage(probeCtx, acc.ID)
				cancelProbe()
				if probeErr != nil {
					slog.Warn("subscription_official_reset_probe_failed", "group_id", gw.groupID, "account_id", acc.ID, "error", probeErr)
				} else if usage != nil {
					updates := buildOpenAIAutoResetUsageUpdates(usage, now)
					if len(updates) > 0 {
						if updErr := s.accountRepo.UpdateExtra(ctx, acc.ID, updates); updErr != nil {
							slog.Warn("subscription_official_reset_persist_probe_failed", "group_id", gw.groupID, "account_id", acc.ID, "error", updErr)
						} else if observedAt, ok := extractCodex7dResetAt(updates); ok && observedAt.After(now) && (!hasResetAt || !resetAt.After(now) || observedAt.After(resetAt)) {
							freshResetAt = observedAt
							hasFresh = true
						}
					}
				}
			}

			if hasFresh && freshResetAt.After(now) {
				if evalErr := s.evaluateObservation(ctx, gw.groupID, acc.ID, freshResetAt, gw.eligibleIDs); evalErr != nil {
					slog.Warn("subscription_official_reset_tick_eval_failed", "group_id", gw.groupID, "account_id", acc.ID, "error", evalErr)
				}
			}
		}
	}
}

func (s *SubscriptionOfficialResetSyncer) reloadMatchingCPRAccount(ctx context.Context, groupID, accountID int64, expectedBinding string) (*Account, bool) {
	if s.accountRepo == nil {
		return nil, true
	}
	loaded, getErr := s.accountRepo.GetByID(ctx, accountID)
	if getErr != nil {
		slog.Warn("subscription_official_reset_reload_cpr_account_failed", "group_id", groupID, "account_id", accountID, "error", getErr)
		return nil, false
	}
	if loaded == nil || !isEligibleOfficialResetAccount(loaded) || !loaded.IsCPR() || cprQuotaBinding(loaded) != expectedBinding {
		return nil, false
	}
	return loaded, true
}

func (s *SubscriptionOfficialResetSyncer) probeCPRAccountForOfficialReset(
	ctx context.Context,
	groupID int64,
	acc *Account,
	now time.Time,
	allowActiveRefresh bool,
) (time.Time, bool) {
	if s == nil || s.cprQuotaProber == nil || acc == nil {
		return time.Time{}, false
	}
	expectedBinding := cprQuotaBinding(acc)
	expectedCPRAccountID := acc.GetCPRAccountID()
	probeCtx, cancelProbe := context.WithTimeout(ctx, subscriptionOfficialResetProbeTimeout)
	defer cancelProbe()

	state, err := s.cprQuotaProber.FetchAccountState(probeCtx, acc)
	if err != nil || state == nil {
		if err != nil {
			slog.Warn("subscription_official_reset_cpr_probe_failed", "group_id", groupID, "account_id", acc.ID, "error", err)
		}
		return time.Time{}, false
	}
	snap := cprSnapshotFromState(state)

	// If the 7d window has already passed (or is absent) and active refresh is allowed,
	// revalidate the full CPR binding and effective expiry before asking CPR to refresh
	// from upstream. Routine pre-expiry polls pass allowActiveRefresh=false so they stay
	// strictly read-only.
	if allowActiveRefresh && state.Capabilities.QuotaRefresh && (snap.SevenDay == nil || snap.SevenDay.ResetsAt == nil || !snap.SevenDay.ResetsAt.After(now)) {
		freshAcc, ok := s.reloadMatchingCPRAccount(ctx, groupID, acc.ID, expectedBinding)
		if !ok {
			return time.Time{}, false
		}
		if freshAcc != nil {
			if currentResetAt, hasCurrent := extractAccountOfficial7dResetAt(freshAcc); hasCurrent && currentResetAt.After(now) {
				return currentResetAt, true
			}
		}
		if refreshErr := s.cprQuotaProber.RefreshQuota(probeCtx, acc); refreshErr != nil {
			slog.Warn("subscription_official_reset_cpr_refresh_failed", "group_id", groupID, "account_id", acc.ID, "error", refreshErr)
		} else if refreshed, refetchErr := s.cprQuotaProber.FetchAccountState(probeCtx, acc); refetchErr == nil && refreshed != nil {
			state = refreshed
			snap = cprSnapshotFromState(state)
		}
	}

	// Revalidate the full CPR binding (admin base URL + CPR account ID) after network
	// calls so a concurrent rebinding cannot feed a stale observation into the group.
	if _, ok := s.reloadMatchingCPRAccount(ctx, groupID, acc.ID, expectedBinding); !ok {
		return time.Time{}, false
	}
	if state.AccountID != "" && expectedCPRAccountID != "" && state.AccountID != expectedCPRAccountID {
		return time.Time{}, false
	}

	// Strictly observation-only: do not write cpr_account_snapshot back to accounts.extra
	// so concurrent UI refreshes, ResetCredits invalidations, and bindings are never clobbered.
	if snap.SevenDay != nil && snap.SevenDay.ResetsAt != nil && !snap.SevenDay.ResetsAt.IsZero() {
		return snap.SevenDay.ResetsAt.UTC(), true
	}
	return time.Time{}, false
}

func (s *SubscriptionOfficialResetSyncer) isActiveOpenAISubscriptionGroup(ctx context.Context, groupID int64) bool {
	if s.groupReader == nil {
		return true
	}
	group, err := s.groupReader.GetByID(ctx, groupID)
	if err != nil || group == nil {
		return false
	}
	return group.Status == StatusActive &&
		group.Platform == PlatformOpenAI &&
		group.SubscriptionType == SubscriptionTypeSubscription
}

func (s *SubscriptionOfficialResetSyncer) canProbeAccount(accountID int64, now time.Time) bool {
	cooldown := s.probeCooldown
	if cooldown <= 0 {
		cooldown = subscriptionOfficialResetProbeCooldown
	}
	if lastAny, ok := s.probeCooldowns.Load(accountID); ok {
		if lastAt, ok := lastAny.(time.Time); ok {
			elapsed := now.Sub(lastAt)
			if elapsed >= 0 && elapsed < cooldown {
				return false
			}
		}
	}
	return true
}

func (s *SubscriptionOfficialResetSyncer) markAccountProbed(accountID int64, now time.Time) {
	s.probeCooldowns.Store(accountID, now)
}

func (s *SubscriptionOfficialResetSyncer) listEligibleAccountIDs(ctx context.Context, groupID int64) ([]int64, error) {
	accounts, err := s.accountRepo.ListByGroup(ctx, groupID)
	if err != nil {
		return nil, err
	}
	ids := make([]int64, 0, len(accounts))
	for i := range accounts {
		if isEligibleOfficialResetAccount(&accounts[i]) {
			ids = append(ids, accounts[i].ID)
		}
	}
	return ids, nil
}

func (s *SubscriptionOfficialResetSyncer) tryAcquireLeaderLock(ctx context.Context, key string, ttl time.Duration) (func(), bool) {
	if s.leaderLock == nil {
		return func() {}, true
	}
	ok, err := s.leaderLock.TryAcquireLeaderLock(ctx, key, s.owner, ttl)
	if err != nil {
		slog.Warn("subscription_official_reset_leader_lock_unavailable", "key", key, "error", err)
		return func() {}, true
	}
	if !ok {
		return nil, false
	}
	return func() {
		releaseCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = s.leaderLock.ReleaseLeaderLock(releaseCtx, key, s.owner)
	}, true
}

func (s *SubscriptionOfficialResetSyncer) resolveResetter() subscriptionGroupQuotaResetter {
	if s.resetter != nil {
		return s.resetter
	}
	return getSubscriptionOfficialResetTarget()
}

func (s *SubscriptionOfficialResetSyncer) isInSyncCooldown(state *SubscriptionOfficialResetState, now time.Time) bool {
	if state == nil || state.LastSyncedAt == "" {
		return false
	}
	lastSyncedAt, err := parseTime(state.LastSyncedAt)
	if err != nil {
		return false
	}
	elapsed := now.Sub(lastSyncedAt)
	return elapsed >= 0 && elapsed < subscriptionOfficialResetCooldown
}

// reconcileGroupStateOnTick prunes stale ObservedResetAt and PendingResetAccountIDs
// entries for accounts that are no longer bound or eligible. In "all" mode, if pruning
// causes all remaining eligible accounts to be satisfied by PendingResetAccountIDs, it
// triggers the group reset.
func (s *SubscriptionOfficialResetSyncer) reconcileGroupStateOnTick(ctx context.Context, groupID int64, eligibleIDs []int64) error {
	unlockGroup := lockSubscriptionOfficialResetGroup(groupID)
	defer unlockGroup()

	releaseLock, acquired := s.tryAcquireLeaderLock(ctx, subscriptionOfficialResetGroupLockPrefix+strconv.FormatInt(groupID, 10), subscriptionOfficialResetGroupLockTTL)
	if !acquired {
		return nil
	}
	if releaseLock != nil {
		defer releaseLock()
	}

	policy, exists, err := getGroupOfficialResetPolicy(ctx, s.settingRepo, groupID)
	if err != nil || !exists || !policy.Enabled {
		return err
	}

	state, err := loadSubscriptionOfficialResetState(ctx, s.settingRepo, groupID)
	if err != nil {
		return err
	}

	eligibleSet := make(map[int64]struct{}, len(eligibleIDs))
	eligibleKeySet := make(map[string]struct{}, len(eligibleIDs))
	for _, id := range eligibleIDs {
		eligibleSet[id] = struct{}{}
		eligibleKeySet[strconv.FormatInt(id, 10)] = struct{}{}
	}

	changed := false
	for accKey := range state.ObservedResetAt {
		if _, ok := eligibleKeySet[accKey]; !ok {
			delete(state.ObservedResetAt, accKey)
			changed = true
		}
	}

	prunedPending := pruneAndDedupAccountIDs(state.PendingResetAccountIDs, eligibleSet)
	if !slices.Equal(state.PendingResetAccountIDs, prunedPending) {
		state.PendingResetAccountIDs = prunedPending
		changed = true
	}

	if policy.TriggerMode == OfficialResetTriggerModeAll && len(eligibleSet) > 0 && len(state.PendingResetAccountIDs) == len(eligibleSet) {
		now := s.now().UTC()
		if s.isInSyncCooldown(state, now) {
			state.PendingResetAccountIDs = nil
			return saveSubscriptionOfficialResetState(ctx, s.settingRepo, groupID, state)
		}
		triggerID := state.PendingResetAccountIDs[len(state.PendingResetAccountIDs)-1]
		if err := s.executeGroupReset(ctx, groupID, policy, triggerID, state, now); err != nil {
			return err
		}
		return saveSubscriptionOfficialResetState(ctx, s.settingRepo, groupID, state)
	}

	if changed {
		return saveSubscriptionOfficialResetState(ctx, s.settingRepo, groupID, state)
	}
	return nil
}

// evaluateObservation processes a single account's observed codex_7d_reset_at
// against the group's policy and persisted state.
func (s *SubscriptionOfficialResetSyncer) evaluateObservation(
	ctx context.Context,
	groupID int64,
	accountID int64,
	newResetAt time.Time,
	eligibleIDs []int64,
) error {
	if s == nil || s.settingRepo == nil || groupID <= 0 || accountID <= 0 || newResetAt.IsZero() {
		return nil
	}

	unlockGroup := lockSubscriptionOfficialResetGroup(groupID)
	defer unlockGroup()

	releaseLock, acquired := s.tryAcquireLeaderLock(ctx, subscriptionOfficialResetGroupLockPrefix+strconv.FormatInt(groupID, 10), subscriptionOfficialResetGroupLockTTL)
	if !acquired {
		return nil
	}
	if releaseLock != nil {
		defer releaseLock()
	}

	policy, exists, err := getGroupOfficialResetPolicy(ctx, s.settingRepo, groupID)
	if err != nil || !exists || !policy.Enabled {
		return err
	}

	state, err := loadSubscriptionOfficialResetState(ctx, s.settingRepo, groupID)
	if err != nil {
		return err
	}
	if state.ObservedResetAt == nil {
		state.ObservedResetAt = make(map[string]string)
	}

	newResetUTC := newResetAt.UTC()
	accKey := strconv.FormatInt(accountID, 10)
	prevRaw, hasBaseline := state.ObservedResetAt[accKey]
	if !hasBaseline || strings.TrimSpace(prevRaw) == "" {
		// First observation: record baseline only, never trigger a reset.
		state.ObservedResetAt[accKey] = newResetUTC.Format(time.RFC3339)
		return saveSubscriptionOfficialResetState(ctx, s.settingRepo, groupID, state)
	}

	prevResetAt, parseErr := parseTime(prevRaw)
	if parseErr != nil {
		state.ObservedResetAt[accKey] = newResetUTC.Format(time.RFC3339)
		return saveSubscriptionOfficialResetState(ctx, s.settingRepo, groupID, state)
	}

	// Rollover rule: delta must be >= 6h (filters clock/header jitter while
	// supporting daily/early official resets whose 7d window shifts by < 24h).
	if newResetUTC.Sub(prevResetAt) < subscriptionOfficialResetRolloverMinDelta {
		return nil
	}

	now := s.now().UTC()
	mode := policy.TriggerMode
	if mode != OfficialResetTriggerModeAll {
		mode = OfficialResetTriggerModeAny
	}

	if mode == OfficialResetTriggerModeAny {
		state.ObservedResetAt[accKey] = newResetUTC.Format(time.RFC3339)
		if s.isInSyncCooldown(state, now) {
			return saveSubscriptionOfficialResetState(ctx, s.settingRepo, groupID, state)
		}
		if err := s.executeGroupReset(ctx, groupID, policy, accountID, state, now); err != nil {
			return err
		}
		return saveSubscriptionOfficialResetState(ctx, s.settingRepo, groupID, state)
	}

	// trigger_mode == "all"
	if eligibleIDs == nil {
		var listErr error
		eligibleIDs, listErr = s.listEligibleAccountIDs(ctx, groupID)
		if listErr != nil {
			return listErr
		}
	}
	eligibleSet := make(map[int64]struct{}, len(eligibleIDs))
	for _, id := range eligibleIDs {
		eligibleSet[id] = struct{}{}
	}

	pending := append([]int64(nil), state.PendingResetAccountIDs...)
	if _, isEligible := eligibleSet[accountID]; isEligible {
		pending = append(pending, accountID)
	}
	pending = pruneAndDedupAccountIDs(pending, eligibleSet)

	allConfirmed := len(eligibleSet) > 0 && len(pending) == len(eligibleSet)
	if !allConfirmed {
		state.ObservedResetAt[accKey] = newResetUTC.Format(time.RFC3339)
		state.PendingResetAccountIDs = pending
		return saveSubscriptionOfficialResetState(ctx, s.settingRepo, groupID, state)
	}

	state.ObservedResetAt[accKey] = newResetUTC.Format(time.RFC3339)
	if s.isInSyncCooldown(state, now) {
		state.PendingResetAccountIDs = nil
		return saveSubscriptionOfficialResetState(ctx, s.settingRepo, groupID, state)
	}
	if err := s.executeGroupReset(ctx, groupID, policy, accountID, state, now); err != nil {
		return err
	}
	return saveSubscriptionOfficialResetState(ctx, s.settingRepo, groupID, state)
}

func (s *SubscriptionOfficialResetSyncer) executeGroupReset(
	ctx context.Context,
	groupID int64,
	policy SubscriptionOfficialResetPolicy,
	triggerAccountID int64,
	state *SubscriptionOfficialResetState,
	now time.Time,
) error {
	resetter := s.resolveResetter()
	if resetter == nil {
		return errors.New("subscription official reset target is not registered")
	}
	count, err := resetter.ResetActiveGroupSubscriptions(
		ctx,
		groupID,
		policy.ResetDaily,
		policy.ResetWeekly,
		policy.ResetMonthly,
	)
	if err != nil {
		return err
	}
	state.LastSyncedAt = now.UTC().Format(time.RFC3339)
	state.LastSyncedCount = count
	state.LastTriggerAccountID = triggerAccountID
	state.PendingResetAccountIDs = nil
	s.recordAudit(groupID, triggerAccountID, policy, count)
	slog.Info("subscription_official_reset_synced",
		"group_id", groupID,
		"trigger_account_id", triggerAccountID,
		"trigger_mode", policy.TriggerMode,
		"reset_count", count,
	)
	return nil
}

func (s *SubscriptionOfficialResetSyncer) recordAudit(groupID, triggerAccountID int64, policy SubscriptionOfficialResetPolicy, resetCount int) {
	if s.audit == nil {
		return
	}
	s.audit.Record(&AuditLog{
		ActorEmail: "system",
		ActorRole:  "system",
		AuthMethod: "system",
		Action:     "system.subscription.official_reset_sync",
		Method:     "SYSTEM",
		Path:       fmt.Sprintf("/system/groups/%d/official-reset-sync", groupID),
		StatusCode: http.StatusOK,
		Extra: map[string]any{
			"group_id":           groupID,
			"trigger_account_id": triggerAccountID,
			"trigger_mode":       policy.TriggerMode,
			"reset_daily":        policy.ResetDaily,
			"reset_weekly":       policy.ResetWeekly,
			"reset_monthly":      policy.ResetMonthly,
			"reset_count":        resetCount,
		},
	})
}

func pruneAndDedupAccountIDs(ids []int64, eligibleSet map[int64]struct{}) []int64 {
	if len(ids) == 0 || len(eligibleSet) == 0 {
		return nil
	}
	seen := make(map[int64]struct{}, len(ids))
	out := make([]int64, 0, len(ids))
	for _, id := range ids {
		if _, ok := eligibleSet[id]; !ok {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	if len(out) == 0 {
		return nil
	}
	slices.Sort(out)
	return out
}
