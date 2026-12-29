package service

import (
	"context"
	"maps"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/pkg/pagination"
	"github.com/stretchr/testify/require"
)

// --- Self-contained test doubles (no //go:build unit dependency) ---

type officialResetSettingRepoStub struct {
	mu     sync.Mutex
	values map[string]string
}

func newOfficialResetSettingRepoStub() *officialResetSettingRepoStub {
	return &officialResetSettingRepoStub{values: make(map[string]string)}
}

func (r *officialResetSettingRepoStub) Get(_ context.Context, key string) (*Setting, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	v, ok := r.values[key]
	if !ok {
		return nil, ErrSettingNotFound
	}
	return &Setting{Key: key, Value: v}, nil
}

func (r *officialResetSettingRepoStub) GetValue(ctx context.Context, key string) (string, error) {
	s, err := r.Get(ctx, key)
	if err != nil {
		return "", err
	}
	return s.Value, nil
}

func (r *officialResetSettingRepoStub) Set(_ context.Context, key, value string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.values[key] = value
	return nil
}

func (r *officialResetSettingRepoStub) GetMultiple(_ context.Context, keys []string) (map[string]string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make(map[string]string, len(keys))
	for _, k := range keys {
		if v, ok := r.values[k]; ok {
			out[k] = v
		}
	}
	return out, nil
}

func (r *officialResetSettingRepoStub) SetMultiple(_ context.Context, settings map[string]string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	maps.Copy(r.values, settings)
	return nil
}

func (r *officialResetSettingRepoStub) GetAll(_ context.Context) (map[string]string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make(map[string]string, len(r.values))
	maps.Copy(out, r.values)
	return out, nil
}

func (r *officialResetSettingRepoStub) Delete(_ context.Context, key string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.values, key)
	return nil
}

type officialResetAccountRepoStub struct {
	AccountRepository
	mu            sync.Mutex
	accounts      map[int64]*Account
	byGroup       map[int64][]int64
	extraUpdates  map[int64][]map[string]any
	updateExtraFn func(id int64, updates map[string]any) error
}

func newOfficialResetAccountRepoStub() *officialResetAccountRepoStub {
	return &officialResetAccountRepoStub{
		accounts:     make(map[int64]*Account),
		byGroup:      make(map[int64][]int64),
		extraUpdates: make(map[int64][]map[string]any),
	}
}

func (r *officialResetAccountRepoStub) putAccount(acc *Account, groupIDs ...int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	cp := *acc
	if acc.Credentials != nil {
		cp.Credentials = maps.Clone(acc.Credentials)
	}
	if acc.Extra != nil {
		cp.Extra = maps.Clone(acc.Extra)
	}
	cp.GroupIDs = append([]int64(nil), groupIDs...)
	r.accounts[acc.ID] = &cp
	for _, gid := range groupIDs {
		r.byGroup[gid] = append(r.byGroup[gid], acc.ID)
	}
}

func (r *officialResetAccountRepoStub) setGroupAccounts(groupID int64, ids []int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.byGroup[groupID] = append([]int64(nil), ids...)
}

func (r *officialResetAccountRepoStub) GetByID(_ context.Context, id int64) (*Account, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	acc, ok := r.accounts[id]
	if !ok {
		return nil, ErrAccountNotFound
	}
	cp := *acc
	if acc.Credentials != nil {
		cp.Credentials = maps.Clone(acc.Credentials)
	}
	if acc.Extra != nil {
		cp.Extra = maps.Clone(acc.Extra)
	}
	cp.GroupIDs = append([]int64(nil), acc.GroupIDs...)
	return &cp, nil
}

func (r *officialResetAccountRepoStub) ListByGroup(_ context.Context, groupID int64) ([]Account, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	ids := r.byGroup[groupID]
	out := make([]Account, 0, len(ids))
	for _, id := range ids {
		acc, ok := r.accounts[id]
		if !ok {
			continue
		}
		cp := *acc
		if acc.Extra != nil {
			cp.Extra = maps.Clone(acc.Extra)
		}
		cp.GroupIDs = append([]int64(nil), acc.GroupIDs...)
		out = append(out, cp)
	}
	return out, nil
}

func (r *officialResetAccountRepoStub) UpdateExtra(_ context.Context, id int64, updates map[string]any) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.updateExtraFn != nil {
		if err := r.updateExtraFn(id, updates); err != nil {
			return err
		}
	}
	acc, ok := r.accounts[id]
	if !ok {
		return ErrAccountNotFound
	}
	if acc.Extra == nil {
		acc.Extra = make(map[string]any)
	}
	maps.Copy(acc.Extra, updates)
	r.extraUpdates[id] = append(r.extraUpdates[id], maps.Clone(updates))
	return nil
}

type officialResetGroupReaderStub struct {
	mu     sync.Mutex
	groups map[int64]*Group
}

func (r *officialResetGroupReaderStub) GetByID(_ context.Context, id int64) (*Group, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	g, ok := r.groups[id]
	if !ok {
		return nil, ErrGroupNotFound
	}
	cp := *g
	return &cp, nil
}

type officialResetQuotaProberStub struct {
	mu        sync.Mutex
	usages    map[int64]*OpenAIQuotaUsage
	probeHits map[int64]int
}

func newOfficialResetQuotaProberStub() *officialResetQuotaProberStub {
	return &officialResetQuotaProberStub{
		usages:    make(map[int64]*OpenAIQuotaUsage),
		probeHits: make(map[int64]int),
	}
}

func (p *officialResetQuotaProberStub) QueryUsage(ctx context.Context, accountID int64) (*OpenAIQuotaUsage, error) {
	if !isOpenAIAutoResetContext(ctx) {
		return nil, infraerrors.Forbidden("MISSING_AUTO_RESET_CTX", "missing auto-reset context")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.probeHits[accountID]++
	return p.usages[accountID], nil
}

type officialResetCall struct {
	GroupID      int64
	ResetDaily   bool
	ResetWeekly  bool
	ResetMonthly bool
}

type officialResetTargetStub struct {
	mu        sync.Mutex
	calls     []officialResetCall
	returnCnt int
	returnErr error
}

func (r *officialResetTargetStub) ResetActiveGroupSubscriptions(_ context.Context, groupID int64, resetDaily, resetWeekly, resetMonthly bool) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, officialResetCall{
		GroupID:      groupID,
		ResetDaily:   resetDaily,
		ResetWeekly:  resetWeekly,
		ResetMonthly: resetMonthly,
	})
	if r.returnErr != nil {
		return 0, r.returnErr
	}
	return r.returnCnt, nil
}

type officialResetUserSubRepoStub struct {
	UserSubscriptionRepository
	mu             sync.Mutex
	subs           []UserSubscription
	resetCalls     []int64
	resetWindows   map[int64][3]bool
	getActiveCalls int
}

func (r *officialResetUserSubRepoStub) List(
	_ context.Context,
	params pagination.PaginationParams,
	_ *int64,
	groupID *int64,
	status, _, _, _ string,
) ([]UserSubscription, *pagination.PaginationResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var filtered []UserSubscription
	for _, sub := range r.subs {
		if groupID != nil && sub.GroupID != *groupID {
			continue
		}
		if status != "" && sub.Status != status {
			continue
		}
		filtered = append(filtered, sub)
	}
	total := int64(len(filtered))
	pageSize := params.PageSize
	if pageSize <= 0 {
		pageSize = 200
	}
	start := (params.Page - 1) * pageSize
	if start >= len(filtered) {
		return []UserSubscription{}, &pagination.PaginationResult{Total: total, Page: params.Page, PageSize: pageSize, Pages: 1}, nil
	}
	end := min(start+pageSize, len(filtered))
	pages := int((total + int64(pageSize) - 1) / int64(pageSize))
	return filtered[start:end], &pagination.PaginationResult{Total: total, Page: params.Page, PageSize: pageSize, Pages: pages}, nil
}

func (r *officialResetUserSubRepoStub) GetActiveByUserIDAndGroupID(_ context.Context, userID, groupID int64) (*UserSubscription, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.getActiveCalls++
	for i := range r.subs {
		if r.subs[i].UserID == userID && r.subs[i].GroupID == groupID {
			cp := r.subs[i]
			return &cp, nil
		}
	}
	return nil, ErrSubscriptionNotFound
}

func (r *officialResetUserSubRepoStub) ResetUsageWindows(_ context.Context, id int64, resetDaily, resetWeekly, resetMonthly bool, _, _ time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.resetCalls = append(r.resetCalls, id)
	if r.resetWindows == nil {
		r.resetWindows = make(map[int64][3]bool)
	}
	r.resetWindows[id] = [3]bool{resetDaily, resetWeekly, resetMonthly}
	return nil
}

type officialResetBillingCacheStub struct {
	BillingCache
	mu                 sync.Mutex
	invalidatedPairs   [][2]int64
	publishedCacheKeys []string
}

func (c *officialResetBillingCacheStub) InvalidateSubscriptionCache(_ context.Context, userID, groupID int64) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.invalidatedPairs = append(c.invalidatedPairs, [2]int64{userID, groupID})
	return nil
}

func (c *officialResetBillingCacheStub) PublishSubscriptionCacheInvalidation(_ context.Context, cacheKey string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.publishedCacheKeys = append(c.publishedCacheKeys, cacheKey)
	return nil
}

func (c *officialResetBillingCacheStub) SubscribeSubscriptionCacheInvalidation(_ context.Context, _ func(cacheKey string)) error {
	return nil
}

type officialResetGroupRepoStub struct {
	GroupRepository
	mu            sync.Mutex
	nextID        int64
	groups        map[int64]*Group
	deletedIDs    []int64
	duplicateSrcs map[int64]int64
}

func newOfficialResetGroupRepoStub() *officialResetGroupRepoStub {
	return &officialResetGroupRepoStub{
		nextID:        100,
		groups:        make(map[int64]*Group),
		duplicateSrcs: make(map[int64]int64),
	}
}

func (r *officialResetGroupRepoStub) Create(_ context.Context, g *Group) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.nextID++
	g.ID = r.nextID
	cp := *g
	r.groups[g.ID] = &cp
	return nil
}

func (r *officialResetGroupRepoStub) GetByID(_ context.Context, id int64) (*Group, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	g, ok := r.groups[id]
	if !ok {
		return nil, ErrGroupNotFound
	}
	cp := *g
	return &cp, nil
}

func (r *officialResetGroupRepoStub) GetByIDLite(ctx context.Context, id int64) (*Group, error) {
	return r.GetByID(ctx, id)
}

func (r *officialResetGroupRepoStub) Update(_ context.Context, g *Group) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	cp := *g
	r.groups[g.ID] = &cp
	return nil
}

func (r *officialResetGroupRepoStub) DeleteCascade(_ context.Context, id int64) ([]int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.groups, id)
	r.deletedIDs = append(r.deletedIDs, id)
	return nil, nil
}

func (r *officialResetGroupRepoStub) ListWithFilters(_ context.Context, _ pagination.PaginationParams, _, _, _ string, _ *bool) ([]Group, *pagination.PaginationResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]Group, 0, len(r.groups))
	for _, g := range r.groups {
		out = append(out, *g)
	}
	return out, &pagination.PaginationResult{Total: int64(len(out)), Page: 1, PageSize: 20, Pages: 1}, nil
}

func (r *officialResetGroupRepoStub) ListActive(ctx context.Context) ([]Group, error) {
	groups, _, err := r.ListWithFilters(ctx, pagination.PaginationParams{Page: 1, PageSize: 100}, "", "", "", nil)
	return groups, err
}

func (r *officialResetGroupRepoStub) ListActiveByPlatform(ctx context.Context, _ string) ([]Group, error) {
	return r.ListActive(ctx)
}

func (r *officialResetGroupRepoStub) FindByDuplicateOperationID(_ context.Context, _ string) (*Group, error) {
	return nil, nil
}

func (r *officialResetGroupRepoStub) CreateFromSource(_ context.Context, g *Group, sourceGroupID int64) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.nextID++
	g.ID = r.nextID
	cp := *g
	r.groups[g.ID] = &cp
	r.duplicateSrcs[g.ID] = sourceGroupID
	return nil
}

// --- Test Group 1: First observation, jitter <6h, rollover >=6h ---

func TestOfficialResetSync_FirstObservationJitterAndRollover(t *testing.T) {
	ctx := context.Background()
	settingRepo := newOfficialResetSettingRepoStub()
	accountRepo := newOfficialResetAccountRepoStub()
	target := &officialResetTargetStub{returnCnt: 3}

	now := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
	groupID := int64(5001)
	accountID := int64(11)

	_, err := upsertGroupOfficialResetPolicy(ctx, settingRepo, nil, groupID, SubscriptionOfficialResetPolicy{
		Enabled:     true,
		TriggerMode: OfficialResetTriggerModeAny,
		ResetWeekly: true,
	}, now)
	require.NoError(t, err)

	syncer := NewSubscriptionOfficialResetSyncer(accountRepo, settingRepo, nil, nil, nil, nil)
	syncer.resetter = target
	syncer.now = func() time.Time { return now }

	baseline := now.Add(5 * 24 * time.Hour)

	// 1. First observation: stores baseline only, must NOT trigger reset.
	require.NoError(t, syncer.evaluateObservation(ctx, groupID, accountID, baseline, []int64{accountID}))
	require.Empty(t, target.calls)
	state, err := loadSubscriptionOfficialResetState(ctx, settingRepo, groupID)
	require.NoError(t, err)
	require.Equal(t, baseline.Format(time.RFC3339), state.ObservedResetAt["11"])

	// 2. Small positive jitter (+45m, <6h): ignored AND baseline must NOT drift.
	require.NoError(t, syncer.evaluateObservation(ctx, groupID, accountID, baseline.Add(45*time.Minute), []int64{accountID}))
	require.Empty(t, target.calls)
	state, err = loadSubscriptionOfficialResetState(ctx, settingRepo, groupID)
	require.NoError(t, err)
	require.Equal(t, baseline.Format(time.RFC3339), state.ObservedResetAt["11"], "jitter must not advance baseline")

	// 3. Larger jitter (+5h59m, still <6h): still ignored, no drift.
	require.NoError(t, syncer.evaluateObservation(ctx, groupID, accountID, baseline.Add(5*time.Hour+59*time.Minute), []int64{accountID}))
	require.Empty(t, target.calls)

	// 4. Genuine daily/early rollover (+23h20m >= 6h): triggers group reset and records state.
	rolledOver := baseline.Add(23*time.Hour + 20*time.Minute)
	require.NoError(t, syncer.evaluateObservation(ctx, groupID, accountID, rolledOver, []int64{accountID}))
	require.Len(t, target.calls, 1)
	require.Equal(t, officialResetCall{GroupID: groupID, ResetWeekly: true}, target.calls[0])

	state, err = loadSubscriptionOfficialResetState(ctx, settingRepo, groupID)
	require.NoError(t, err)
	require.Equal(t, rolledOver.Format(time.RFC3339), state.ObservedResetAt["11"])
	require.Equal(t, now.Format(time.RFC3339), state.LastSyncedAt)
	require.Equal(t, 3, state.LastSyncedCount)
	require.Equal(t, accountID, state.LastTriggerAccountID)

	// 5. Next-day reset arriving 21h after last sync (>= 6h cooldown, < 24h) must NOT be swallowed.
	now = now.Add(21 * time.Hour)
	nextDayReset := rolledOver.Add(23*time.Hour + 37*time.Minute)
	require.NoError(t, syncer.evaluateObservation(ctx, groupID, accountID, nextDayReset, []int64{accountID}))
	require.Len(t, target.calls, 2)
}

// --- Test Group 2: trigger_mode="any" with 6h dedupe cooldown ---

func TestOfficialResetSync_AnyModeDedupesSecondAccountWithinCooldown(t *testing.T) {
	ctx := context.Background()
	settingRepo := newOfficialResetSettingRepoStub()
	accountRepo := newOfficialResetAccountRepoStub()
	target := &officialResetTargetStub{returnCnt: 5}

	now := time.Date(2026, 5, 10, 12, 0, 0, 0, time.UTC)
	groupID := int64(5002)

	_, err := upsertGroupOfficialResetPolicy(ctx, settingRepo, nil, groupID, SubscriptionOfficialResetPolicy{
		Enabled:     true,
		TriggerMode: OfficialResetTriggerModeAny,
		ResetDaily:  true,
		ResetWeekly: true,
	}, now)
	require.NoError(t, err)

	syncer := NewSubscriptionOfficialResetSyncer(accountRepo, settingRepo, nil, nil, nil, nil)
	syncer.resetter = target
	syncer.now = func() time.Time { return now }

	t0 := now.Add(2 * 24 * time.Hour)
	// Seed baselines for account 21 and account 22 via first observation.
	require.NoError(t, syncer.evaluateObservation(ctx, groupID, 21, t0, []int64{21, 22}))
	require.NoError(t, syncer.evaluateObservation(ctx, groupID, 22, t0.Add(15*time.Minute), []int64{21, 22}))
	require.Empty(t, target.calls)

	// Account 21 rolls over first -> triggers group reset.
	t1Acc21 := t0.Add(7 * 24 * time.Hour)
	require.NoError(t, syncer.evaluateObservation(ctx, groupID, 21, t1Acc21, []int64{21, 22}))
	require.Len(t, target.calls, 1)
	require.Equal(t, officialResetCall{GroupID: groupID, ResetDaily: true, ResetWeekly: true}, target.calls[0])

	// 5h59m later (still < 6h cooldown), Account 22 rolls over -> advances its baseline, but deduped.
	now = now.Add(5*time.Hour + 59*time.Minute)
	t1Acc22 := t0.Add(15*time.Minute + 7*24*time.Hour)
	require.NoError(t, syncer.evaluateObservation(ctx, groupID, 22, t1Acc22, []int64{21, 22}))
	require.Len(t, target.calls, 1, "2nd account within 6h cooldown must be deduped")

	state, err := loadSubscriptionOfficialResetState(ctx, settingRepo, groupID)
	require.NoError(t, err)
	require.Equal(t, t1Acc22.Format(time.RFC3339), state.ObservedResetAt["22"], "2nd account baseline should still advance")

	// Exactly 6h after initial sync (+1m more) with exact +6h rollover delta -> allowed!
	now = now.Add(1 * time.Minute)
	t2Acc21 := t1Acc21.Add(6 * time.Hour)
	require.NoError(t, syncer.evaluateObservation(ctx, groupID, 21, t2Acc21, []int64{21, 22}))
	require.Len(t, target.calls, 2, "exact 6h cooldown and exact 6h rollover delta must trigger")
}

// --- Test Group 3: trigger_mode="all" persistence across restart & pruning ---

func TestOfficialResetSync_AllModePersistsPendingAndPrunesIneligible(t *testing.T) {
	ctx := context.Background()
	settingRepo := newOfficialResetSettingRepoStub()
	accountRepo := newOfficialResetAccountRepoStub()
	target := &officialResetTargetStub{returnCnt: 4}

	now := time.Date(2026, 5, 15, 8, 0, 0, 0, time.UTC)
	groupID := int64(5003)

	parentID := int64(31)
	accountRepo.putAccount(&Account{ID: 31, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive}, groupID)
	accountRepo.putAccount(&Account{ID: 32, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive}, groupID)
	// Shadow account and inactive account bound to the group must be ignored as ineligible.
	accountRepo.putAccount(&Account{ID: 33, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive, ParentAccountID: &parentID}, groupID)
	accountRepo.putAccount(&Account{ID: 34, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusDisabled}, groupID)

	_, err := upsertGroupOfficialResetPolicy(ctx, settingRepo, nil, groupID, SubscriptionOfficialResetPolicy{
		Enabled:      true,
		TriggerMode:  OfficialResetTriggerModeAll,
		ResetWeekly:  true,
		ResetMonthly: true,
	}, now)
	require.NoError(t, err)

	syncer1 := NewSubscriptionOfficialResetSyncer(accountRepo, settingRepo, nil, nil, nil, nil)
	syncer1.resetter = target
	syncer1.now = func() time.Time { return now }

	t0 := now.Add(24 * time.Hour)
	require.NoError(t, syncer1.evaluateObservation(ctx, groupID, 31, t0, nil))
	require.NoError(t, syncer1.evaluateObservation(ctx, groupID, 32, t0, nil))

	// Account 31 rolls over -> only 1 of 2 eligible confirmed, persisted in PendingResetAccountIDs.
	t1 := t0.Add(7 * 24 * time.Hour)
	require.NoError(t, syncer1.evaluateObservation(ctx, groupID, 31, t1, nil))
	require.Empty(t, target.calls)

	state, err := loadSubscriptionOfficialResetState(ctx, settingRepo, groupID)
	require.NoError(t, err)
	require.Equal(t, []int64{31}, state.PendingResetAccountIDs)

	// Simulate container restart by creating a brand new syncer instance backed by same settingRepo.
	syncer2 := NewSubscriptionOfficialResetSyncer(accountRepo, settingRepo, nil, nil, nil, nil)
	syncer2.resetter = target
	syncer2.now = func() time.Time { return now.Add(10 * time.Minute) }

	// Account 32 rolls over -> both eligible accounts (31 & 32) confirmed (shadow 33 & disabled 34 excluded) -> fires!
	require.NoError(t, syncer2.evaluateObservation(ctx, groupID, 32, t1, nil))
	require.Len(t, target.calls, 1)
	require.Equal(t, officialResetCall{GroupID: groupID, ResetWeekly: true, ResetMonthly: true}, target.calls[0])

	state, err = loadSubscriptionOfficialResetState(ctx, settingRepo, groupID)
	require.NoError(t, err)
	require.Empty(t, state.PendingResetAccountIDs)

	// Second cycle (after 6h cooldown): Acc 31 confirms, then Acc 32 is unbound from the group -> tick prunes & fires!
	now = now.Add(8 * 24 * time.Hour)
	syncer2.now = func() time.Time { return now }
	t2 := t1.Add(7 * 24 * time.Hour)
	require.NoError(t, syncer2.evaluateObservation(ctx, groupID, 31, t2, nil))
	require.Len(t, target.calls, 1)

	accountRepo.setGroupAccounts(groupID, []int64{31, 33, 34})
	require.NoError(t, syncer2.reconcileGroupStateOnTick(ctx, groupID, []int64{31}))
	require.Len(t, target.calls, 2, "removing unconfirmed account in all-mode should trigger once remaining eligible are all confirmed")
}

// --- Test Group 4: Active probing ticker ($500-cap blackout), cooldown, filtering ---

func TestOfficialResetSync_ActiveProbingTickerAndCooldown(t *testing.T) {
	ctx := context.Background()
	settingRepo := newOfficialResetSettingRepoStub()
	accountRepo := newOfficialResetAccountRepoStub()
	prober := newOfficialResetQuotaProberStub()
	target := &officialResetTargetStub{returnCnt: 2}

	now := time.Date(2026, 6, 1, 14, 0, 0, 0, time.UTC)
	groupID := int64(5004)
	groupReader := &officialResetGroupReaderStub{
		groups: map[int64]*Group{
			groupID: {
				ID:               groupID,
				Platform:         PlatformOpenAI,
				SubscriptionType: SubscriptionTypeSubscription,
				Status:           StatusActive,
			},
		},
	}

	pastReset := now.Add(-5 * time.Minute)
	parentID := int64(41)
	// Eligible account with expired codex_7d_reset_at <= now (blackout scenario).
	accountRepo.putAccount(&Account{
		ID:       41,
		Platform: PlatformOpenAI,
		Type:     AccountTypeOAuth,
		Status:   StatusActive,
		Extra:    map[string]any{"codex_7d_reset_at": pastReset.Format(time.RFC3339)},
	}, groupID)
	// Eligible account with nil codex_7d_reset_at (never observed yet).
	accountRepo.putAccount(&Account{
		ID:       42,
		Platform: PlatformOpenAI,
		Type:     AccountTypeOAuth,
		Status:   StatusActive,
		Extra:    map[string]any{},
	}, groupID)
	// Ineligible accounts: shadow, inactive, apikey -> must NEVER be probed.
	accountRepo.putAccount(&Account{ID: 43, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive, ParentAccountID: &parentID}, groupID)
	accountRepo.putAccount(&Account{ID: 44, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusDisabled}, groupID)
	accountRepo.putAccount(&Account{ID: 45, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Status: StatusActive}, groupID)

	// Enable policy and seed historical baseline for account 41 (pastReset).
	_, err := upsertGroupOfficialResetPolicy(ctx, settingRepo, nil, groupID, SubscriptionOfficialResetPolicy{
		Enabled:     true,
		TriggerMode: OfficialResetTriggerModeAny,
		ResetWeekly: true,
	}, now)
	require.NoError(t, err)
	require.NoError(t, saveSubscriptionOfficialResetState(ctx, settingRepo, groupID, &SubscriptionOfficialResetState{
		ObservedResetAt: map[string]string{"41": pastReset.Format(time.RFC3339)},
	}))

	// Upstream returns rolled-over 7d window (+7 days) for acc 41 and initial window for acc 42.
	prober.usages[41] = &OpenAIQuotaUsage{
		FetchedAt: now.Unix(),
		RateLimit: &OpenAIRateLimit{
			SecondaryWindow: &OpenAIRateLimitWindow{
				UsedPercent:        0,
				LimitWindowSeconds: 7 * 24 * 3600,
				ResetAfterSeconds:  7 * 24 * 3600,
			},
		},
	}
	prober.usages[42] = &OpenAIQuotaUsage{
		FetchedAt: now.Unix(),
		RateLimit: &OpenAIRateLimit{
			SecondaryWindow: &OpenAIRateLimitWindow{
				UsedPercent:        12,
				LimitWindowSeconds: 7 * 24 * 3600,
				ResetAfterSeconds:  3 * 24 * 3600,
			},
		},
	}

	syncer := NewSubscriptionOfficialResetSyncer(accountRepo, settingRepo, groupReader, prober, nil, nil)
	syncer.resetter = target
	syncer.now = func() time.Time { return now }

	// Run active tick: should probe 41 & 42, persist updates, skip 43/44/45, and trigger group reset for 41!
	syncer.runActiveTick(ctx)
	require.Equal(t, 1, prober.probeHits[41])
	require.Equal(t, 1, prober.probeHits[42])
	require.Equal(t, 0, prober.probeHits[43], "shadow account must not be probed")
	require.Equal(t, 0, prober.probeHits[44], "inactive account must not be probed")
	require.Equal(t, 0, prober.probeHits[45], "apikey account must not be probed")
	require.NotEmpty(t, accountRepo.extraUpdates[41], "fresh snapshot must be persisted via UpdateExtra")
	require.Len(t, target.calls, 1)

	// Put acc 42 back to expired to verify 10-minute probe cooldown prevents re-probing at +3m.
	require.NoError(t, accountRepo.UpdateExtra(ctx, 42, map[string]any{"codex_7d_reset_at": now.Add(-time.Minute).Format(time.RFC3339)}))
	now = now.Add(3 * time.Minute)
	syncer.runActiveTick(ctx)
	require.Equal(t, 1, prober.probeHits[42], "10m probe cooldown must suppress re-probe at +3m")

	// After 10 minutes pass (+11m total), cooldown expires and acc 42 can be probed again.
	now = now.Add(8 * time.Minute)
	syncer.runActiveTick(ctx)
	require.Equal(t, 2, prober.probeHits[42], "probe should resume after 10m cooldown")

	// Start/Stop lifecycle smoke test: zero leaked goroutines.
	t.Cleanup(syncer.Stop)
	syncer.Start()
	require.True(t, syncer.hasEnabledGroups.Load())
	syncer.Stop()
}

// --- Test Group 5: Disable -> re-enable clears stale baselines; enable seeds future baselines ---

func TestOfficialResetSync_DisableClearsBaselinesAndEnableSeedsFutureBaselines(t *testing.T) {
	ctx := context.Background()
	settingRepo := newOfficialResetSettingRepoStub()
	accountRepo := newOfficialResetAccountRepoStub()

	now := time.Date(2026, 6, 10, 9, 0, 0, 0, time.UTC)
	groupID := int64(5005)
	futureReset := now.Add(4 * 24 * time.Hour)
	pastReset := now.Add(-2 * time.Hour)
	parentID := int64(51)

	accountRepo.putAccount(&Account{
		ID:       51,
		Platform: PlatformOpenAI,
		Type:     AccountTypeOAuth,
		Status:   StatusActive,
		Extra:    map[string]any{"codex_7d_reset_at": futureReset.Format(time.RFC3339)},
	}, groupID)
	accountRepo.putAccount(&Account{
		ID:       52,
		Platform: PlatformOpenAI,
		Type:     AccountTypeOAuth,
		Status:   StatusActive,
		Extra:    map[string]any{"codex_7d_reset_at": pastReset.Format(time.RFC3339)},
	}, groupID)
	accountRepo.putAccount(&Account{
		ID:              53,
		Platform:        PlatformOpenAI,
		Type:            AccountTypeOAuth,
		Status:          StatusActive,
		ParentAccountID: &parentID,
		Extra:           map[string]any{"codex_7d_reset_at": futureReset.Format(time.RFC3339)},
	}, groupID)

	// Pre-populate stale runtime state with a previous sync record.
	require.NoError(t, saveSubscriptionOfficialResetState(ctx, settingRepo, groupID, &SubscriptionOfficialResetState{
		ObservedResetAt:        map[string]string{"999": now.Add(-30 * 24 * time.Hour).Format(time.RFC3339)},
		PendingResetAccountIDs: []int64{999},
		LastSyncedAt:           now.Add(-14 * 24 * time.Hour).Format(time.RFC3339),
		LastSyncedCount:        7,
	}))
	// First enable -> disable -> verify baselines/pending cleared while LastSynced* preserved.
	_, err := upsertGroupOfficialResetPolicy(ctx, settingRepo, accountRepo, groupID, SubscriptionOfficialResetPolicy{
		Enabled:     false,
		TriggerMode: OfficialResetTriggerModeAny,
		ResetWeekly: true,
	}, now)
	require.NoError(t, err)

	disabledState, err := loadSubscriptionOfficialResetState(ctx, settingRepo, groupID)
	require.NoError(t, err)
	require.Empty(t, disabledState.ObservedResetAt)
	require.Empty(t, disabledState.PendingResetAccountIDs)
	require.Equal(t, 7, disabledState.LastSyncedCount)
	require.NotEmpty(t, disabledState.LastSyncedAt)

	// Re-enable (false -> true): should seed acc 51 (future > now) only, skipping acc 52 (past) & acc 53 (shadow).
	cfg, err := upsertGroupOfficialResetPolicy(ctx, settingRepo, accountRepo, groupID, SubscriptionOfficialResetPolicy{
		Enabled:     true,
		TriggerMode: OfficialResetTriggerModeAny,
		ResetWeekly: true,
	}, now)
	require.NoError(t, err)
	require.True(t, cfg.Enabled)
	require.Equal(t, 7, cfg.LastSyncedCount)

	enabledState, err := loadSubscriptionOfficialResetState(ctx, settingRepo, groupID)
	require.NoError(t, err)
	require.Equal(t, map[string]string{"51": futureReset.Format(time.RFC3339)}, enabledState.ObservedResetAt)
	require.Empty(t, enabledState.PendingResetAccountIDs)
}

// --- Test Group 6: ResetActiveGroupSubscriptions & cache invalidation ---

func TestSubscriptionService_ResetActiveGroupSubscriptions(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 6, 15, 10, 0, 0, 0, time.UTC)
	windowStart := now.Add(-48 * time.Hour)
	groupID := int64(5006)

	subRepo := &officialResetUserSubRepoStub{
		subs: []UserSubscription{
			// Active, activated with usage -> MUST reset.
			{
				ID:                101,
				UserID:            1001,
				GroupID:           groupID,
				Status:            SubscriptionStatusActive,
				ExpiresAt:         now.Add(10 * 24 * time.Hour),
				WeeklyWindowStart: &windowStart,
				WeeklyUsageUSD:    45.5,
			},
			// Active, unactivated zero-usage -> MUST skip (lazy-activation guard).
			{
				ID:        102,
				UserID:    1002,
				GroupID:   groupID,
				Status:    SubscriptionStatusActive,
				ExpiresAt: now.Add(10 * 24 * time.Hour),
			},
			// Active, expired timestamp defensively skipped.
			{
				ID:                103,
				UserID:            1003,
				GroupID:           groupID,
				Status:            SubscriptionStatusActive,
				ExpiresAt:         now.Add(-time.Minute),
				WeeklyWindowStart: &windowStart,
				WeeklyUsageUSD:    12.0,
			},
			// Another group -> excluded.
			{
				ID:                104,
				UserID:            1004,
				GroupID:           groupID + 1,
				Status:            SubscriptionStatusActive,
				ExpiresAt:         now.Add(10 * 24 * time.Hour),
				WeeklyWindowStart: &windowStart,
				WeeklyUsageUSD:    8.0,
			},
		},
	}

	billingCacheStub := &officialResetBillingCacheStub{}
	billingCacheSvc := &BillingCacheService{cache: billingCacheStub}
	svc := NewSubscriptionService(nil, subRepo, billingCacheSvc, nil, &config.Config{
		SubscriptionCache: config.SubscriptionCacheConfig{
			L1Size:       32,
			L1TTLSeconds: 60,
		},
	})
	svc.now = func() time.Time { return now }
	t.Cleanup(svc.Stop)

	// Warm L1 cache for user 1001.
	_, err := svc.GetActiveSubscription(ctx, 1001, groupID)
	require.NoError(t, err)
	svc.subCacheL1.Wait()
	require.Equal(t, 1, subRepo.getActiveCalls)

	count, err := svc.ResetActiveGroupSubscriptions(ctx, groupID, false, true, false)
	require.NoError(t, err)
	require.Equal(t, 1, count)
	require.Equal(t, []int64{101}, subRepo.resetCalls)
	require.Equal(t, [3]bool{false, true, false}, subRepo.resetWindows[101])

	// Verify L1 cache invalidated synchronously (next read hits repo again).
	_, err = svc.GetActiveSubscription(ctx, 1001, groupID)
	require.NoError(t, err)
	require.Equal(t, 2, subRepo.getActiveCalls)

	// Verify Redis billing cache + cross-instance Pub/Sub invalidation called.
	require.Equal(t, [][2]int64{{1001, groupID}}, billingCacheStub.invalidatedPairs)
	require.Equal(t, []string{subCacheKey(1001, groupID)}, billingCacheStub.publishedCacheKeys)
}

// --- Test Group 7: Admin CRUD validation, partial PUT, duplicate, delete ---

func TestAdminGroupOfficialResetSync_CRUDValidationAndLifecycle(t *testing.T) {
	ctx := context.Background()
	settingRepo := newOfficialResetSettingRepoStub()
	settingSvc := NewSettingService(settingRepo, &config.Config{})
	groupRepo := newOfficialResetGroupRepoStub()
	accountRepo := newOfficialResetAccountRepoStub()

	adminSvc := &adminServiceImpl{
		groupRepo:          groupRepo,
		groupDuplicateRepo: groupRepo,
		accountRepo:        accountRepo,
		settingService:     settingSvc,
	}

	// 1. Validation rejects non-OpenAI platform when enabled.
	_, err := adminSvc.CreateGroup(ctx, &CreateGroupInput{
		Name:             "anthropic-sub",
		Platform:         PlatformAnthropic,
		RateMultiplier:   1.0,
		SubscriptionType: SubscriptionTypeSubscription,
		OfficialResetSync: &GroupOfficialResetSyncConfig{
			Enabled:     true,
			TriggerMode: OfficialResetTriggerModeAny,
			ResetWeekly: true,
		},
	})
	require.Error(t, err)
	require.Equal(t, http.StatusBadRequest, infraerrors.Code(err))

	// 2. Validation rejects standard group when enabled.
	_, err = adminSvc.CreateGroup(ctx, &CreateGroupInput{
		Name:             "openai-std",
		Platform:         PlatformOpenAI,
		RateMultiplier:   1.0,
		SubscriptionType: SubscriptionTypeStandard,
		OfficialResetSync: &GroupOfficialResetSyncConfig{
			Enabled:     true,
			TriggerMode: OfficialResetTriggerModeAny,
			ResetWeekly: true,
		},
	})
	require.Error(t, err)
	require.Equal(t, http.StatusBadRequest, infraerrors.Code(err))

	// 3. Validation rejects enabled with zero windows selected.
	_, err = adminSvc.CreateGroup(ctx, &CreateGroupInput{
		Name:             "openai-sub-nowindow",
		Platform:         PlatformOpenAI,
		RateMultiplier:   1.0,
		SubscriptionType: SubscriptionTypeSubscription,
		OfficialResetSync: &GroupOfficialResetSyncConfig{
			Enabled:     true,
			TriggerMode: OfficialResetTriggerModeAny,
		},
	})
	require.Error(t, err)
	require.Equal(t, http.StatusBadRequest, infraerrors.Code(err))

	// 4. Valid creation persists policy and hydrates on GetGroup.
	created, err := adminSvc.CreateGroup(ctx, &CreateGroupInput{
		Name:             "openai-sub-sync",
		Platform:         PlatformOpenAI,
		RateMultiplier:   1.0,
		SubscriptionType: SubscriptionTypeSubscription,
		OfficialResetSync: &GroupOfficialResetSyncConfig{
			Enabled:     true,
			TriggerMode: OfficialResetTriggerModeAll,
			ResetWeekly: true,
		},
	})
	require.NoError(t, err)
	require.NotNil(t, created.OfficialResetSync)
	require.True(t, created.OfficialResetSync.Enabled)
	require.Equal(t, OfficialResetTriggerModeAll, created.OfficialResetSync.TriggerMode)

	fetched, err := adminSvc.GetGroup(ctx, created.ID)
	require.NoError(t, err)
	require.NotNil(t, fetched.OfficialResetSync)
	require.True(t, fetched.OfficialResetSync.Enabled)
	require.Equal(t, OfficialResetTriggerModeAll, fetched.OfficialResetSync.TriggerMode)

	// 5. Partial PUT (OfficialResetSync == nil) preserves existing policy.
	updated, err := adminSvc.UpdateGroup(ctx, created.ID, &UpdateGroupInput{
		Name: "openai-sub-sync-renamed",
	})
	require.NoError(t, err)
	require.NotNil(t, updated.OfficialResetSync)
	require.True(t, updated.OfficialResetSync.Enabled)
	require.Equal(t, OfficialResetTriggerModeAll, updated.OfficialResetSync.TriggerMode)

	// 6. DuplicateGroup copies policy with clean state.
	require.NoError(t, saveSubscriptionOfficialResetState(ctx, settingRepo, created.ID, &SubscriptionOfficialResetState{
		ObservedResetAt: map[string]string{"11": time.Now().UTC().Add(48 * time.Hour).Format(time.RFC3339)},
		LastSyncedAt:    time.Now().UTC().Format(time.RFC3339),
		LastSyncedCount: 9,
	}))
	dup, err := adminSvc.DuplicateGroup(ctx, created.ID, "admin:1", "op-dup-1")
	require.NoError(t, err)
	require.NotNil(t, dup.OfficialResetSync)
	require.True(t, dup.OfficialResetSync.Enabled)
	require.Equal(t, OfficialResetTriggerModeAll, dup.OfficialResetSync.TriggerMode)
	require.Empty(t, dup.OfficialResetSync.LastSyncedAt)
	require.Zero(t, dup.OfficialResetSync.LastSyncedCount)

	// 7. Switching subscription_type to standard silently disables policy & clears baselines.
	switched, err := adminSvc.UpdateGroup(ctx, created.ID, &UpdateGroupInput{
		SubscriptionType: SubscriptionTypeStandard,
	})
	require.NoError(t, err)
	require.NotNil(t, switched.OfficialResetSync)
	require.False(t, switched.OfficialResetSync.Enabled)
	switchedState, err := loadSubscriptionOfficialResetState(ctx, settingRepo, created.ID)
	require.NoError(t, err)
	require.Empty(t, switchedState.ObservedResetAt)

	// 8. DeleteGroup removes policy entry and state setting key.
	require.NoError(t, adminSvc.DeleteGroup(ctx, created.ID))
	_, exists, err := getGroupOfficialResetPolicy(ctx, settingRepo, created.ID)
	require.NoError(t, err)
	require.False(t, exists)
	_, err = settingRepo.GetValue(ctx, subscriptionOfficialResetStateKey(created.ID))
	require.ErrorIs(t, err, ErrSettingNotFound)
}

type officialResetCPRProberStub struct {
	mu           sync.Mutex
	states       []*CPRAccountState
	fetchErr     error
	onFetch      func(callIdx int)
	fetchCalls   int
	refreshCalls int
}

func (p *officialResetCPRProberStub) FetchAccountState(_ context.Context, _ *Account) (*CPRAccountState, error) {
	p.mu.Lock()
	idx := p.fetchCalls
	p.fetchCalls++
	onFetch := p.onFetch
	fetchErr := p.fetchErr
	states := p.states
	p.mu.Unlock()

	if onFetch != nil {
		onFetch(idx)
	}
	if fetchErr != nil {
		return nil, fetchErr
	}
	if len(states) == 0 {
		return nil, nil
	}
	if idx >= len(states) {
		idx = len(states) - 1
	}
	return states[idx], nil
}

func (p *officialResetCPRProberStub) RefreshQuota(_ context.Context, _ *Account) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.refreshCalls++
	return nil
}

func TestOfficialResetSync_CPRAccountNotificationAndActiveTickProbe(t *testing.T) {
	ctx := context.Background()
	settingRepo := newOfficialResetSettingRepoStub()
	accountRepo := newOfficialResetAccountRepoStub()
	target := &officialResetTargetStub{returnCnt: 3}

	now := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	groupID := int64(5099)
	t0 := now.Add(2 * time.Hour)
	t1 := t0.Add(7 * 24 * time.Hour)

	cprAccount := &Account{
		ID:       91,
		Platform: PlatformOpenAI,
		Type:     AccountTypeCPR,
		Status:   StatusActive,
		Credentials: map[string]any{
			cprCredentialAccountID: "acct_cpr_91",
		},
		Extra: map[string]any{
			CPRAccountSnapshotExtraKey: &CPRAccountSnapshot{
				AccountID: "acct_cpr_91",
				SevenDay:  &UsageProgress{Utilization: 42, ResetsAt: &t0},
			},
		},
	}
	require.True(t, isEligibleOfficialResetAccount(cprAccount))
	require.False(t, isEligibleOfficialResetAccount(&Account{ID: 92, Platform: PlatformAnthropic, Type: AccountTypeCPR, Status: StatusActive}))
	require.False(t, isEligibleOfficialResetAccount(&Account{ID: 93, Platform: PlatformOpenAI, Type: AccountTypeCPR, Status: StatusDisabled}))

	accountRepo.putAccount(cprAccount, groupID)

	// 1. Enabling policy seeds baseline from CPR snapshot's 7d resets_at.
	_, err := upsertGroupOfficialResetPolicy(ctx, settingRepo, accountRepo, groupID, SubscriptionOfficialResetPolicy{
		Enabled:     true,
		TriggerMode: OfficialResetTriggerModeAny,
		ResetDaily:  true,
		ResetWeekly: true,
	}, now)
	require.NoError(t, err)

	seededState, err := loadSubscriptionOfficialResetState(ctx, settingRepo, groupID)
	require.NoError(t, err)
	require.Equal(t, t0.Format(time.RFC3339), seededState.ObservedResetAt["91"])

	// 2. Active tick after t0 probes CPR, calls RefreshQuota because the first cached
	// snapshot is still stale (<= now), observes the rolled-over window, and resets subscriptions.
	now = t0.Add(5 * time.Minute)
	prober := &officialResetCPRProberStub{
		states: []*CPRAccountState{
			{
				AccountID:    "acct_cpr_91",
				FetchedAt:    now,
				Capabilities: CPRAccountCapabilities{QuotaRefresh: true},
				RateLimit: &OpenAIRateLimit{
					SecondaryWindow: &OpenAIRateLimitWindow{
						UsedPercent:        100,
						LimitWindowSeconds: 7 * 24 * 3600,
						ResetAt:            t0.Unix(),
					},
				},
			},
			{
				AccountID:    "acct_cpr_91",
				FetchedAt:    now,
				Capabilities: CPRAccountCapabilities{QuotaRefresh: true},
				RateLimit: &OpenAIRateLimit{
					SecondaryWindow: &OpenAIRateLimitWindow{
						UsedPercent:        0,
						LimitWindowSeconds: 7 * 24 * 3600,
						ResetAt:            t1.Unix(),
					},
				},
			},
		},
	}

	syncer := NewSubscriptionOfficialResetSyncer(accountRepo, settingRepo, nil, nil, nil, nil)
	syncer.SetCPRQuotaProber(prober)
	syncer.resetter = target
	syncer.now = func() time.Time { return now }

	syncer.runActiveTick(ctx)

	require.Equal(t, 1, prober.refreshCalls, "stale CPR 7d window must trigger RefreshQuota")
	require.Equal(t, 2, prober.fetchCalls, "syncer must re-fetch CPR state after RefreshQuota")
	require.Len(t, target.calls, 1)
	require.Equal(t, officialResetCall{GroupID: groupID, ResetDaily: true, ResetWeekly: true}, target.calls[0])

	// 3. Notification path also triggers when CPR snapshot advances again after cooldown.
	now = now.Add(25 * time.Hour)
	t2 := t1.Add(7 * 24 * time.Hour)
	cprAccount.Extra[CPRAccountSnapshotExtraKey] = &CPRAccountSnapshot{
		AccountID: "acct_cpr_91",
		SevenDay:  &UsageProgress{Utilization: 5, ResetsAt: &t2},
	}
	accountRepo.putAccount(cprAccount, groupID)

	require.NoError(t, syncer.handleAccountNotification(ctx, cprAccount.ID))
	require.Len(t, target.calls, 2)
}

func TestOfficialResetSync_CPRPrefersNewerTimestampAndPollsReadOnlyBeforeExpiry(t *testing.T) {
	ctx := context.Background()
	settingRepo := newOfficialResetSettingRepoStub()
	accountRepo := newOfficialResetAccountRepoStub()
	target := &officialResetTargetStub{returnCnt: 5}

	now := time.Date(2026, 12, 29, 0, 10, 0, 0, time.UTC)
	groupID := int64(5100)
	baseline := time.Date(2027, 1, 4, 0, 2, 43, 0, time.UTC)        // 6 days in the future
	dailyRollover := time.Date(2027, 1, 4, 23, 40, 13, 0, time.UTC) // +23h37m30s

	// 1. extractAccountOfficial7dResetAt picks whichever is later between CPR snapshot and header extra.
	accHeaderNewer := &Account{
		ID:       95,
		Platform: PlatformOpenAI,
		Type:     AccountTypeCPR,
		Status:   StatusActive,
		Credentials: map[string]any{
			cprCredentialAccountID: "acct_cpr_95",
		},
		Extra: map[string]any{
			"codex_7d_reset_at": dailyRollover.Format(time.RFC3339),
			CPRAccountSnapshotExtraKey: &CPRAccountSnapshot{
				AccountID: "acct_cpr_95",
				SevenDay:  &UsageProgress{Utilization: 10, ResetsAt: &baseline},
			},
		},
	}
	got, ok := extractAccountOfficial7dResetAt(accHeaderNewer)
	require.True(t, ok)
	require.Equal(t, dailyRollover, got, "newer relay header reset_at must not be masked by stale CPR snapshot")

	accSnapNewer := &Account{
		ID:       96,
		Platform: PlatformOpenAI,
		Type:     AccountTypeCPR,
		Status:   StatusActive,
		Credentials: map[string]any{
			cprCredentialAccountID: "acct_cpr_96",
		},
		Extra: map[string]any{
			"codex_7d_reset_at": baseline.Format(time.RFC3339),
			CPRAccountSnapshotExtraKey: &CPRAccountSnapshot{
				AccountID: "acct_cpr_96",
				SevenDay:  &UsageProgress{Utilization: 1, ResetsAt: &dailyRollover},
			},
		},
	}
	got, ok = extractAccountOfficial7dResetAt(accSnapNewer)
	require.True(t, ok)
	require.Equal(t, dailyRollover, got, "newer CPR snapshot must be preferred over older header extra")

	// 2. Pre-expiry read-only CPR poll detects early daily rollover without calling RefreshQuota.
	cprAccount := &Account{
		ID:       97,
		Platform: PlatformOpenAI,
		Type:     AccountTypeCPR,
		Status:   StatusActive,
		Credentials: map[string]any{
			cprCredentialAccountID: "acct_cpr_97",
		},
		Extra: map[string]any{
			CPRAccountSnapshotExtraKey: &CPRAccountSnapshot{
				AccountID: "acct_cpr_97",
				SevenDay:  &UsageProgress{Utilization: 55, ResetsAt: &baseline},
			},
		},
	}
	accountRepo.putAccount(cprAccount, groupID)

	_, err := upsertGroupOfficialResetPolicy(ctx, settingRepo, accountRepo, groupID, SubscriptionOfficialResetPolicy{
		Enabled:     true,
		TriggerMode: OfficialResetTriggerModeAny,
		ResetDaily:  true,
		ResetWeekly: true,
	}, now)
	require.NoError(t, err)

	prober := &officialResetCPRProberStub{
		states: []*CPRAccountState{
			{
				AccountID:    "acct_cpr_97",
				FetchedAt:    now,
				Capabilities: CPRAccountCapabilities{QuotaRefresh: true},
				RateLimit: &OpenAIRateLimit{
					SecondaryWindow: &OpenAIRateLimitWindow{
						UsedPercent:        1,
						LimitWindowSeconds: 7 * 24 * 3600,
						ResetAt:            dailyRollover.Unix(),
					},
				},
			},
		},
	}

	syncer := NewSubscriptionOfficialResetSyncer(accountRepo, settingRepo, nil, nil, nil, nil)
	syncer.SetCPRQuotaProber(prober)
	syncer.resetter = target
	syncer.now = func() time.Time { return now }

	syncer.runActiveTick(ctx)
	require.Equal(t, 1, prober.fetchCalls, "pre-expiry tick should read CPR local state")
	require.Equal(t, 0, prober.refreshCalls, "pre-expiry tick must stay read-only and never call RefreshQuota")
	require.Empty(t, accountRepo.extraUpdates[97], "pre-expiry observation-only poll must not overwrite cpr_account_snapshot")
	require.Len(t, target.calls, 1, "23h37m daily rollover must trigger subscription reset")

	// 3. Respects 10m probe cooldown on subsequent ticks before expiry.
	now = now.Add(3 * time.Minute)
	syncer.runActiveTick(ctx)
	require.Equal(t, 1, prober.fetchCalls, "10m probe cooldown must suppress re-fetching CPR state at +3m")

	now = now.Add(8 * time.Minute)
	syncer.runActiveTick(ctx)
	require.Equal(t, 2, prober.fetchCalls, "read-only CPR poll should resume after 10m cooldown")
	require.Equal(t, 0, prober.refreshCalls)
	require.Empty(t, accountRepo.extraUpdates[97])
}

func TestOfficialResetSync_CPRPreExpiryDoesNotOverwriteOrTriggerRefreshOnStaleOrMissingState(t *testing.T) {
	ctx := context.Background()
	settingRepo := newOfficialResetSettingRepoStub()
	accountRepo := newOfficialResetAccountRepoStub()
	target := &officialResetTargetStub{returnCnt: 2}

	now := time.Date(2026, 12, 29, 2, 0, 0, 0, time.UTC)
	groupID := int64(5101)
	futureReset := now.Add(5 * 24 * time.Hour)
	expiredReset := now.Add(-2 * time.Hour)

	// Case A: future persisted snapshot + expired CPR response (with QuotaRefresh enabled)
	// must NEVER call RefreshQuota on this tick OR on subsequent ticks after 10m cooldown.
	accA := &Account{
		ID:       101,
		Platform: PlatformOpenAI,
		Type:     AccountTypeCPR,
		Status:   StatusActive,
		Credentials: map[string]any{
			cprCredentialAccountID: "acct_cpr_101",
		},
		Extra: map[string]any{
			CPRAccountSnapshotExtraKey: &CPRAccountSnapshot{
				AccountID: "acct_cpr_101",
				SevenDay:  &UsageProgress{Utilization: 10, ResetsAt: &futureReset},
			},
		},
	}
	// Case B: future header + expired snapshot + expired CPR response -> still pre-expiry, never calls RefreshQuota.
	accB := &Account{
		ID:       102,
		Platform: PlatformOpenAI,
		Type:     AccountTypeCPR,
		Status:   StatusActive,
		Credentials: map[string]any{
			cprCredentialAccountID: "acct_cpr_102",
		},
		Extra: map[string]any{
			"codex_7d_reset_at": futureReset.Format(time.RFC3339),
			CPRAccountSnapshotExtraKey: &CPRAccountSnapshot{
				AccountID: "acct_cpr_102",
				SevenDay:  &UsageProgress{Utilization: 99, ResetsAt: &expiredReset},
			},
		},
	}
	accountRepo.putAccount(accA, groupID)
	accountRepo.putAccount(accB, groupID)

	_, err := upsertGroupOfficialResetPolicy(ctx, settingRepo, accountRepo, groupID, SubscriptionOfficialResetPolicy{
		Enabled:     true,
		TriggerMode: OfficialResetTriggerModeAny,
		ResetWeekly: true,
	}, now)
	require.NoError(t, err)

	prober := &officialResetCPRProberStub{
		states: []*CPRAccountState{
			// Tick 1: stale expired window on accA, missing window on accB
			{
				AccountID:    "acct_cpr_101",
				FetchedAt:    now,
				Capabilities: CPRAccountCapabilities{QuotaRefresh: true},
				RateLimit: &OpenAIRateLimit{
					SecondaryWindow: &OpenAIRateLimitWindow{
						UsedPercent:        100,
						LimitWindowSeconds: 7 * 24 * 3600,
						ResetAt:            expiredReset.Unix(),
					},
				},
			},
			{
				AccountID:    "acct_cpr_102",
				FetchedAt:    now,
				Capabilities: CPRAccountCapabilities{QuotaRefresh: true},
				RateLimit:    nil,
			},
			// Tick 2 (+11m): stale expired window again on both
			{
				AccountID:    "acct_cpr_101",
				FetchedAt:    now.Add(11 * time.Minute),
				Capabilities: CPRAccountCapabilities{QuotaRefresh: true},
				RateLimit: &OpenAIRateLimit{
					SecondaryWindow: &OpenAIRateLimitWindow{
						UsedPercent:        100,
						LimitWindowSeconds: 7 * 24 * 3600,
						ResetAt:            expiredReset.Unix(),
					},
				},
			},
			{
				AccountID:    "acct_cpr_102",
				FetchedAt:    now.Add(11 * time.Minute),
				Capabilities: CPRAccountCapabilities{QuotaRefresh: true},
				RateLimit: &OpenAIRateLimit{
					SecondaryWindow: &OpenAIRateLimitWindow{
						UsedPercent:        100,
						LimitWindowSeconds: 7 * 24 * 3600,
						ResetAt:            expiredReset.Unix(),
					},
				},
			},
		},
	}

	syncer := NewSubscriptionOfficialResetSyncer(accountRepo, settingRepo, nil, nil, nil, nil)
	syncer.SetCPRQuotaProber(prober)
	syncer.resetter = target
	syncer.now = func() time.Time { return now }

	syncer.runActiveTick(ctx)
	require.Equal(t, 2, prober.fetchCalls)
	require.Equal(t, 0, prober.refreshCalls, "allowActiveRefresh=false must block RefreshQuota even when CPR returns expired/missing window")
	require.Empty(t, accountRepo.extraUpdates[101], "stale CPR response must not overwrite persisted future snapshot")
	require.Empty(t, accountRepo.extraUpdates[102], "missing CPR window must not overwrite persisted snapshot")

	// Next tick after 10m cooldown: persisted future timestamp is intact, so RefreshQuota is STILL never called.
	now = now.Add(11 * time.Minute)
	syncer.runActiveTick(ctx)
	require.Equal(t, 4, prober.fetchCalls)
	require.Equal(t, 0, prober.refreshCalls, "subsequent tick must not trigger premature RefreshQuota")
	require.Empty(t, target.calls)
}

func TestOfficialResetSync_CPRExpiredProbePreservesConcurrentResetCreditsAndRejectsRebinding(t *testing.T) {
	ctx := context.Background()
	settingRepo := newOfficialResetSettingRepoStub()
	accountRepo := newOfficialResetAccountRepoStub()
	target := &officialResetTargetStub{returnCnt: 2}

	now := time.Date(2026, 12, 29, 3, 0, 0, 0, time.UTC)
	groupID := int64(5102)
	pastReset := now.Add(-10 * time.Minute)
	nextReset := now.Add(7 * 24 * time.Hour)

	// 1. Concurrent ResetCredits invalidation during expired probe must NOT restore stale credits.
	acc := &Account{
		ID:       103,
		Platform: PlatformOpenAI,
		Type:     AccountTypeCPR,
		Status:   StatusActive,
		Credentials: map[string]any{
			cprCredentialAccountID: "acct_cpr_103",
		},
		Extra: map[string]any{
			CPRAccountSnapshotExtraKey: &CPRAccountSnapshot{
				AccountID:    "acct_cpr_103",
				SevenDay:     &UsageProgress{Utilization: 100, ResetsAt: &pastReset},
				ResetCredits: &OpenAIRateLimitResetCredits{AvailableCount: 2},
			},
		},
	}
	accountRepo.putAccount(acc, groupID)

	_, err := upsertGroupOfficialResetPolicy(ctx, settingRepo, nil, groupID, SubscriptionOfficialResetPolicy{
		Enabled:     true,
		TriggerMode: OfficialResetTriggerModeAny,
		ResetWeekly: true,
	}, now)
	require.NoError(t, err)
	require.NoError(t, saveSubscriptionOfficialResetState(ctx, settingRepo, groupID, &SubscriptionOfficialResetState{
		ObservedResetAt: map[string]string{"103": pastReset.Format(time.RFC3339)},
	}))

	prober := &officialResetCPRProberStub{
		onFetch: func(callIdx int) {
			if callIdx == 0 {
				// Simulate concurrent admin reset-credit consumption invalidating cached credits in DB.
				_ = accountRepo.UpdateExtra(ctx, 103, map[string]any{
					CPRAccountSnapshotExtraKey: &CPRAccountSnapshot{
						AccountID:    "acct_cpr_103",
						SevenDay:     &UsageProgress{Utilization: 100, ResetsAt: &pastReset},
						ResetCredits: nil,
					},
				})
			}
		},
		states: []*CPRAccountState{
			{
				AccountID:    "acct_cpr_103",
				FetchedAt:    now,
				Capabilities: CPRAccountCapabilities{QuotaRefresh: true, ResetCredits: true},
				RateLimit: &OpenAIRateLimit{
					SecondaryWindow: &OpenAIRateLimitWindow{
						UsedPercent:        0,
						LimitWindowSeconds: 7 * 24 * 3600,
						ResetAt:            nextReset.Unix(),
					},
				},
			},
		},
	}

	syncer := NewSubscriptionOfficialResetSyncer(accountRepo, settingRepo, nil, nil, nil, nil)
	syncer.SetCPRQuotaProber(prober)
	syncer.resetter = target
	syncer.now = func() time.Time { return now }

	syncer.runActiveTick(ctx)
	require.Len(t, target.calls, 1)
	require.Len(t, accountRepo.extraUpdates[103], 1, "only concurrent invalidation should touch accounts.extra; syncer probe is observation-only")

	reloaded, err := accountRepo.GetByID(ctx, 103)
	require.NoError(t, err)
	savedSnap := readCPRAccountSnapshot(reloaded)
	require.NotNil(t, savedSnap)
	require.Nil(t, savedSnap.ResetCredits, "syncer must never overwrite accounts.extra or restore stale ResetCredits")

	// 2. Concurrent CPR admin URL change while account ID stays identical must reject both RefreshQuota and observation.
	settingRepo2 := newOfficialResetSettingRepoStub()
	accountRepo2 := newOfficialResetAccountRepoStub()
	groupID2 := int64(5103)
	accRebind := &Account{
		ID:       104,
		Platform: PlatformOpenAI,
		Type:     AccountTypeCPR,
		Status:   StatusActive,
		Credentials: map[string]any{
			cprCredentialAccountID:    "acct_same_104",
			cprCredentialAdminBaseURL: "https://cpr-a.example.com",
		},
		Extra: map[string]any{
			CPRAccountSnapshotExtraKey: &CPRAccountSnapshot{
				AccountID: "acct_same_104",
				SevenDay:  &UsageProgress{Utilization: 100, ResetsAt: &pastReset},
			},
		},
	}
	accountRepo2.putAccount(accRebind, groupID2)
	_, err = upsertGroupOfficialResetPolicy(ctx, settingRepo2, nil, groupID2, SubscriptionOfficialResetPolicy{
		Enabled:     true,
		TriggerMode: OfficialResetTriggerModeAny,
		ResetWeekly: true,
	}, now)
	require.NoError(t, err)
	require.NoError(t, saveSubscriptionOfficialResetState(ctx, settingRepo2, groupID2, &SubscriptionOfficialResetState{
		ObservedResetAt: map[string]string{"104": pastReset.Format(time.RFC3339)},
	}))

	proberRebind := &officialResetCPRProberStub{
		onFetch: func(callIdx int) {
			if callIdx == 0 {
				// Switch CPR admin_base_url while retaining the exact same CPR account_id.
				accountRepo2.mu.Lock()
				accountRepo2.accounts[104].Credentials[cprCredentialAdminBaseURL] = "https://cpr-b.example.com"
				accountRepo2.mu.Unlock()
			}
		},
		states: []*CPRAccountState{
			{
				AccountID:    "acct_same_104",
				FetchedAt:    now,
				Capabilities: CPRAccountCapabilities{QuotaRefresh: true},
				RateLimit: &OpenAIRateLimit{
					SecondaryWindow: &OpenAIRateLimitWindow{
						UsedPercent:        100,
						LimitWindowSeconds: 7 * 24 * 3600,
						ResetAt:            pastReset.Unix(),
					},
				},
			},
		},
	}
	syncerRebind := NewSubscriptionOfficialResetSyncer(accountRepo2, settingRepo2, nil, nil, nil, nil)
	syncerRebind.SetCPRQuotaProber(proberRebind)
	target2 := &officialResetTargetStub{returnCnt: 1}
	syncerRebind.resetter = target2
	syncerRebind.now = func() time.Time { return now }

	syncerRebind.runActiveTick(ctx)
	require.Equal(t, 0, proberRebind.refreshCalls, "rebound CPR admin URL must block RefreshQuota before upstream refresh")
	require.Empty(t, target2.calls, "stale observation from old CPR binding must not trigger reset")
	require.Empty(t, accountRepo2.extraUpdates[104], "stale snapshot from old CPR binding must not be persisted")
}

func TestOfficialResetSync_ExpiredAccountWithoutBaselineSeedsFreshWindowWithoutFiring(t *testing.T) {
	ctx := context.Background()
	settingRepo := newOfficialResetSettingRepoStub()
	accountRepo := newOfficialResetAccountRepoStub()
	target := &officialResetTargetStub{returnCnt: 3}

	now := time.Date(2026, 12, 29, 4, 0, 0, 0, time.UTC)
	groupID := int64(5104)
	expiredReset := now.Add(-1 * time.Hour)
	freshReset := now.Add(7 * 24 * time.Hour)

	cprAcc := &Account{
		ID:       105,
		Platform: PlatformOpenAI,
		Type:     AccountTypeCPR,
		Status:   StatusActive,
		Credentials: map[string]any{
			cprCredentialAccountID: "acct_cpr_105",
		},
		Extra: map[string]any{
			CPRAccountSnapshotExtraKey: &CPRAccountSnapshot{
				AccountID: "acct_cpr_105",
				SevenDay:  &UsageProgress{Utilization: 100, ResetsAt: &expiredReset},
			},
		},
	}
	oauthAcc := &Account{
		ID:       106,
		Platform: PlatformOpenAI,
		Type:     AccountTypeOAuth,
		Status:   StatusActive,
		Extra: map[string]any{
			"codex_7d_reset_at": expiredReset.Format(time.RFC3339),
		},
	}
	accountRepo.putAccount(cprAcc, groupID)
	accountRepo.putAccount(oauthAcc, groupID)

	// Enable policy while both accounts have expired timestamps -> no baseline seeded.
	_, err := upsertGroupOfficialResetPolicy(ctx, settingRepo, accountRepo, groupID, SubscriptionOfficialResetPolicy{
		Enabled:     true,
		TriggerMode: OfficialResetTriggerModeAny,
		ResetWeekly: true,
	}, now)
	require.NoError(t, err)
	initialState, err := loadSubscriptionOfficialResetState(ctx, settingRepo, groupID)
	require.NoError(t, err)
	require.Empty(t, initialState.ObservedResetAt)

	cprProber := &officialResetCPRProberStub{
		states: []*CPRAccountState{
			{
				AccountID: "acct_cpr_105",
				FetchedAt: now,
				RateLimit: &OpenAIRateLimit{
					SecondaryWindow: &OpenAIRateLimitWindow{
						UsedPercent:        0,
						LimitWindowSeconds: 7 * 24 * 3600,
						ResetAt:            freshReset.Unix(),
					},
				},
			},
		},
	}
	oauthProber := newOfficialResetQuotaProberStub()
	oauthProber.usages[106] = &OpenAIQuotaUsage{
		FetchedAt: now.Unix(),
		RateLimit: &OpenAIRateLimit{
			SecondaryWindow: &OpenAIRateLimitWindow{
				UsedPercent:        0,
				LimitWindowSeconds: 7 * 24 * 3600,
				ResetAfterSeconds:  7 * 24 * 3600,
			},
		},
	}

	syncer := NewSubscriptionOfficialResetSyncer(accountRepo, settingRepo, nil, oauthProber, nil, nil)
	syncer.SetCPRQuotaProber(cprProber)
	syncer.resetter = target
	syncer.now = func() time.Time { return now }

	syncer.runActiveTick(ctx)
	require.Empty(t, target.calls, "first observation after enabling on expired accounts must only seed baselines, never fire")

	stateAfter, err := loadSubscriptionOfficialResetState(ctx, settingRepo, groupID)
	require.NoError(t, err)
	require.Equal(t, freshReset.Format(time.RFC3339), stateAfter.ObservedResetAt["105"])
	require.Equal(t, freshReset.Format(time.RFC3339), stateAfter.ObservedResetAt["106"])

	// 2. Expired probe response must neither seed a missing baseline nor trigger a false reset.
	settingRepoExpired := newOfficialResetSettingRepoStub()
	accountRepoExpired := newOfficialResetAccountRepoStub()
	targetExpired := &officialResetTargetStub{returnCnt: 2}

	groupNoBase := int64(5107)
	groupOldBase := int64(5108)
	olderExpired := now.Add(-36 * time.Hour)
	newerExpired := now.Add(-12 * time.Hour) // +24h after olderExpired, but still expired!

	accNoBase := &Account{
		ID:       108,
		Platform: PlatformOpenAI,
		Type:     AccountTypeCPR,
		Status:   StatusActive,
		Credentials: map[string]any{
			cprCredentialAccountID: "acct_cpr_108",
		},
	}
	accOldBase := &Account{
		ID:       109,
		Platform: PlatformOpenAI,
		Type:     AccountTypeCPR,
		Status:   StatusActive,
		Credentials: map[string]any{
			cprCredentialAccountID: "acct_cpr_109",
		},
		Extra: map[string]any{
			CPRAccountSnapshotExtraKey: &CPRAccountSnapshot{
				AccountID: "acct_cpr_109",
				SevenDay:  &UsageProgress{Utilization: 100, ResetsAt: &olderExpired},
			},
		},
	}
	accountRepoExpired.putAccount(accNoBase, groupNoBase)
	accountRepoExpired.putAccount(accOldBase, groupOldBase)

	for _, gid := range []int64{groupNoBase, groupOldBase} {
		_, err = upsertGroupOfficialResetPolicy(ctx, settingRepoExpired, nil, gid, SubscriptionOfficialResetPolicy{
			Enabled:     true,
			TriggerMode: OfficialResetTriggerModeAny,
			ResetWeekly: true,
		}, now)
		require.NoError(t, err)
	}
	require.NoError(t, saveSubscriptionOfficialResetState(ctx, settingRepoExpired, groupOldBase, &SubscriptionOfficialResetState{
		ObservedResetAt: map[string]string{"109": olderExpired.Format(time.RFC3339)},
	}))

	expiredProber := &officialResetCPRProberStub{
		states: []*CPRAccountState{
			// Tick 1: both return expired windows (QuotaRefresh unsupported)
			{
				AccountID: "acct_cpr_108",
				FetchedAt: now,
				RateLimit: &OpenAIRateLimit{
					SecondaryWindow: &OpenAIRateLimitWindow{UsedPercent: 100, LimitWindowSeconds: 7 * 24 * 3600, ResetAt: newerExpired.Unix()},
				},
			},
			{
				AccountID: "acct_cpr_109",
				FetchedAt: now,
				RateLimit: &OpenAIRateLimit{
					SecondaryWindow: &OpenAIRateLimitWindow{UsedPercent: 100, LimitWindowSeconds: 7 * 24 * 3600, ResetAt: newerExpired.Unix()},
				},
			},
			// Tick 2 (+11m): acc 108 finally returns a fresh future window -> must only seed baseline, 0 resets!
			{
				AccountID: "acct_cpr_108",
				FetchedAt: now.Add(11 * time.Minute),
				RateLimit: &OpenAIRateLimit{
					SecondaryWindow: &OpenAIRateLimitWindow{UsedPercent: 0, LimitWindowSeconds: 7 * 24 * 3600, ResetAt: freshReset.Unix()},
				},
			},
			{
				AccountID: "acct_cpr_109",
				FetchedAt: now.Add(11 * time.Minute),
				RateLimit: &OpenAIRateLimit{
					SecondaryWindow: &OpenAIRateLimitWindow{UsedPercent: 100, LimitWindowSeconds: 7 * 24 * 3600, ResetAt: newerExpired.Unix()},
				},
			},
		},
	}

	syncerExpired := NewSubscriptionOfficialResetSyncer(accountRepoExpired, settingRepoExpired, nil, nil, nil, nil)
	syncerExpired.SetCPRQuotaProber(expiredProber)
	syncerExpired.resetter = targetExpired
	syncerExpired.now = func() time.Time { return now }

	syncerExpired.runActiveTick(ctx)
	require.Empty(t, targetExpired.calls, "expired probe response (+24h but still <= now) must never trigger reset")
	noBaseState, err := loadSubscriptionOfficialResetState(ctx, settingRepoExpired, groupNoBase)
	require.NoError(t, err)
	require.Empty(t, noBaseState.ObservedResetAt, "expired probe response must not seed a missing baseline")

	now = now.Add(11 * time.Minute)
	syncerExpired.runActiveTick(ctx)
	require.Empty(t, targetExpired.calls, "subsequent fresh window after ignored expired probe must only seed baseline")
	noBaseState, err = loadSubscriptionOfficialResetState(ctx, settingRepoExpired, groupNoBase)
	require.NoError(t, err)
	require.Equal(t, freshReset.Format(time.RFC3339), noBaseState.ObservedResetAt["108"])
}

func TestOfficialResetSync_SharedCPRAccountProbedOnceAcrossMultipleGroups(t *testing.T) {
	ctx := context.Background()
	settingRepo := newOfficialResetSettingRepoStub()
	accountRepo := newOfficialResetAccountRepoStub()
	target := &officialResetTargetStub{returnCnt: 2}

	now := time.Date(2026, 12, 29, 5, 0, 0, 0, time.UTC)
	groupA := int64(5105)
	groupB := int64(5106)
	baseline := now.Add(5 * 24 * time.Hour)
	rolledOver := baseline.Add(23*time.Hour + 30*time.Minute)

	sharedAcc := &Account{
		ID:       107,
		Platform: PlatformOpenAI,
		Type:     AccountTypeCPR,
		Status:   StatusActive,
		Credentials: map[string]any{
			cprCredentialAccountID:    "acct_shared_107",
			cprCredentialAdminBaseURL: "https://cpr.example.com",
		},
		Extra: map[string]any{
			CPRAccountSnapshotExtraKey: &CPRAccountSnapshot{
				AccountID: "acct_shared_107",
				SevenDay:  &UsageProgress{Utilization: 40, ResetsAt: &baseline},
			},
		},
	}
	accountRepo.putAccount(sharedAcc, groupA, groupB)

	for _, gid := range []int64{groupA, groupB} {
		_, err := upsertGroupOfficialResetPolicy(ctx, settingRepo, accountRepo, gid, SubscriptionOfficialResetPolicy{
			Enabled:     true,
			TriggerMode: OfficialResetTriggerModeAny,
			ResetDaily:  true,
			ResetWeekly: true,
		}, now)
		require.NoError(t, err)
	}

	prober := &officialResetCPRProberStub{
		states: []*CPRAccountState{
			{
				AccountID: "acct_shared_107",
				FetchedAt: now,
				RateLimit: &OpenAIRateLimit{
					SecondaryWindow: &OpenAIRateLimitWindow{
						UsedPercent:        0,
						LimitWindowSeconds: 7 * 24 * 3600,
						ResetAt:            rolledOver.Unix(),
					},
				},
			},
		},
	}

	syncer := NewSubscriptionOfficialResetSyncer(accountRepo, settingRepo, nil, nil, nil, nil)
	syncer.SetCPRQuotaProber(prober)
	syncer.resetter = target
	syncer.now = func() time.Time { return now }

	syncer.runActiveTick(ctx)
	require.Equal(t, 1, prober.fetchCalls, "shared CPR account must be probed only once per tick across multiple groups")
	require.Equal(t, 0, prober.refreshCalls)
	require.Len(t, target.calls, 2, "both enabled groups sharing the CPR account must reset once")
	require.Equal(t, groupA, target.calls[0].GroupID)
	require.Equal(t, groupB, target.calls[1].GroupID)
}
