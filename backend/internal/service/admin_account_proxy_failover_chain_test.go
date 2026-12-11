//go:build unit

package service

import (
	"context"
	"maps"
	"net/http"
	"testing"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/stretchr/testify/require"
)

type proxyFailoverChainAdminRepoStub struct {
	*duplicateAccountRepoStub
	lastUpdateExtra map[string]any
	lastBulkUpdate  AccountBulkUpdate
}

func newProxyFailoverChainAdminRepoStub() *proxyFailoverChainAdminRepoStub {
	return &proxyFailoverChainAdminRepoStub{
		duplicateAccountRepoStub: newDuplicateAccountRepoStub(),
	}
}

func cloneAccountForProxyFailoverTest(acc *Account) *Account {
	if acc == nil {
		return nil
	}
	cp := *acc
	if acc.ProxyID != nil {
		id := *acc.ProxyID
		cp.ProxyID = &id
	}
	if acc.Extra != nil {
		cp.Extra = maps.Clone(acc.Extra)
	}
	if acc.Credentials != nil {
		cp.Credentials = maps.Clone(acc.Credentials)
	}
	return &cp
}

func (r *proxyFailoverChainAdminRepoStub) GetByID(_ context.Context, id int64) (*Account, error) {
	acc, ok := r.accounts[id]
	if !ok {
		return nil, ErrAccountNotFound
	}
	return cloneAccountForProxyFailoverTest(acc), nil
}

func (r *proxyFailoverChainAdminRepoStub) GetByIDs(_ context.Context, ids []int64) ([]*Account, error) {
	res := make([]*Account, 0, len(ids))
	for _, id := range ids {
		if acc, ok := r.accounts[id]; ok {
			res = append(res, cloneAccountForProxyFailoverTest(acc))
		}
	}
	return res, nil
}

func (r *proxyFailoverChainAdminRepoStub) ListShadowsByParent(_ context.Context, parentID int64) ([]*Account, error) {
	var result []*Account
	for _, acc := range r.accounts {
		if acc.ParentAccountID != nil && *acc.ParentAccountID == parentID && acc.QuotaDimension == QuotaDimensionSpark {
			result = append(result, cloneAccountForProxyFailoverTest(acc))
		}
	}
	return result, nil
}

func (r *proxyFailoverChainAdminRepoStub) UpdateExtra(_ context.Context, id int64, updates map[string]any) error {
	acc, ok := r.accounts[id]
	if !ok {
		return ErrAccountNotFound
	}
	r.lastUpdateExtra = maps.Clone(updates)
	if acc.Extra == nil {
		acc.Extra = make(map[string]any)
	} else {
		acc.Extra = maps.Clone(acc.Extra)
	}
	for k, v := range updates {
		acc.Extra[k] = v
	}
	r.accounts[id] = acc
	r.mockAccountRepoForGemini.accountsByID[id] = acc
	return nil
}

func (r *proxyFailoverChainAdminRepoStub) BulkUpdate(_ context.Context, ids []int64, updates AccountBulkUpdate) (int64, error) {
	r.lastBulkUpdate = updates
	var count int64
	for _, id := range ids {
		acc, ok := r.accounts[id]
		if !ok {
			continue
		}
		if updates.ProxyID != nil {
			if *updates.ProxyID == 0 {
				acc.ProxyID = nil
			} else {
				pid := *updates.ProxyID
				acc.ProxyID = &pid
			}
		}
		if len(updates.Extra) > 0 {
			if acc.Extra == nil {
				acc.Extra = make(map[string]any)
			} else {
				acc.Extra = maps.Clone(acc.Extra)
			}
			for k, v := range updates.Extra {
				acc.Extra[k] = v
			}
		}
		r.accounts[id] = acc
		r.mockAccountRepoForGemini.accountsByID[id] = acc
		count++
	}
	return count, nil
}

func TestValidateProxyFailoverChainExtra(t *testing.T) {
	require.NoError(t, ValidateProxyFailoverChainExtra(nil))
	require.NoError(t, ValidateProxyFailoverChainExtra(map[string]any{}))
	require.NoError(t, ValidateProxyFailoverChainExtra(map[string]any{AccountExtraProxyFailoverChain: nil}))
	require.NoError(t, ValidateProxyFailoverChainExtra(map[string]any{AccountExtraProxyFailoverChain: []any{}}))
	require.NoError(t, ValidateProxyFailoverChainExtra(map[string]any{AccountExtraProxyFailoverChain: []any{float64(2), float64(3), float64(2), float64(4), float64(5)}}))

	invalidCases := []struct {
		name  string
		value any
	}{
		{"string_instead_of_array", "2,3"},
		{"object_instead_of_array", map[string]any{"a": 1}},
		{"number_instead_of_array", 2},
		{"zero_element", []any{float64(0)}},
		{"negative_element", []any{float64(-3)}},
		{"fractional_float", []any{float64(1.5)}},
		{"string_element", []any{"2"}},
		{"bool_element", []any{true}},
		{"null_element", []any{nil}},
		{"more_than_max_hops", []any{float64(1), float64(2), float64(3), float64(4), float64(5)}},
	}

	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateProxyFailoverChainExtra(map[string]any{AccountExtraProxyFailoverChain: tc.value})
			require.Error(t, err)
			require.Equal(t, http.StatusBadRequest, infraerrors.Code(err))
			require.Equal(t, "INVALID_PROXY_FAILOVER_CHAIN", infraerrors.Reason(err))
		})
	}
}

func TestAdminAccountProxyFailoverChainCreateUpdateClearAndSwap(t *testing.T) {
	ctx := context.Background()
	repo := newProxyFailoverChainAdminRepoStub()
	svc := &adminServiceImpl{
		accountRepo:          repo,
		accountDuplicateRepo: repo,
	}

	primary10 := int64(10)
	created, err := svc.CreateAccount(ctx, &CreateAccountInput{
		Name:                 "openai-chain",
		Platform:             PlatformOpenAI,
		Type:                 AccountTypeAPIKey,
		Credentials:          map[string]any{"api_key": "sk-test"},
		ProxyID:              &primary10,
		Extra:                map[string]any{AccountExtraProxyFailoverChain: []any{float64(10), float64(20), float64(30), float64(20)}},
		SkipDefaultGroupBind: true,
	})
	require.NoError(t, err)
	require.Equal(t, []int64{20, 30}, created.GetProxyFailoverChain())
	require.Equal(t, []int64{20, 30}, created.Extra[AccountExtraProxyFailoverChain])

	// Non-OpenAI strips proxy_failover_chain on create.
	anth, err := svc.CreateAccount(ctx, &CreateAccountInput{
		Name:                 "anthropic-no-chain",
		Platform:             PlatformAnthropic,
		Type:                 AccountTypeAPIKey,
		Credentials:          map[string]any{"api_key": "sk-ant"},
		ProxyID:              &primary10,
		Extra:                map[string]any{AccountExtraProxyFailoverChain: []any{float64(20)}},
		SkipDefaultGroupBind: true,
	})
	require.NoError(t, err)
	_, hasKey := anth.Extra[AccountExtraProxyFailoverChain]
	require.False(t, hasKey)

	// Invalid chain rejected on CreateAccount.
	_, err = svc.CreateAccount(ctx, &CreateAccountInput{
		Name:                 "openai-bad-chain",
		Platform:             PlatformOpenAI,
		Type:                 AccountTypeAPIKey,
		Credentials:          map[string]any{"api_key": "sk-test"},
		ProxyID:              &primary10,
		Extra:                map[string]any{AccountExtraProxyFailoverChain: []any{float64(1.5)}},
		SkipDefaultGroupBind: true,
	})
	require.Error(t, err)
	require.Equal(t, "INVALID_PROXY_FAILOVER_CHAIN", infraerrors.Reason(err))

	// Primary swap with input.Extra == nil removes new primary (20) from existing chain [20, 30] -> [30].
	primary20 := int64(20)
	swapped, err := svc.UpdateAccount(ctx, created.ID, &UpdateAccountInput{
		ProxyID: &primary20,
	})
	require.NoError(t, err)
	require.Equal(t, []int64{30}, swapped.GetProxyFailoverChain())

	// Clearing primary proxy (ProxyID=0) with input.Extra == nil deletes proxy_failover_chain.
	zeroProxy := int64(0)
	clearedByProxy, err := svc.UpdateAccount(ctx, created.ID, &UpdateAccountInput{
		ProxyID: &zeroProxy,
	})
	require.NoError(t, err)
	require.Nil(t, clearedByProxy.ProxyID)
	_, hasKey = clearedByProxy.Extra[AccountExtraProxyFailoverChain]
	require.False(t, hasKey)

	// Re-set primary + chain, then clear via [], null, and omitted key in UpdateAccount.
	for _, clearExtra := range []map[string]any{
		{AccountExtraProxyFailoverChain: []any{}},
		{AccountExtraProxyFailoverChain: nil},
		{},
	} {
		setAcc, setErr := svc.UpdateAccount(ctx, created.ID, &UpdateAccountInput{
			ProxyID: &primary10,
			Extra:   map[string]any{AccountExtraProxyFailoverChain: []any{float64(20), float64(30)}},
		})
		require.NoError(t, setErr)
		require.Equal(t, []int64{20, 30}, setAcc.GetProxyFailoverChain())

		clearedAcc, clrErr := svc.UpdateAccount(ctx, created.ID, &UpdateAccountInput{
			Extra: clearExtra,
		})
		require.NoError(t, clrErr)
		_, exists := clearedAcc.Extra[AccountExtraProxyFailoverChain]
		require.False(t, exists, "full-replace UpdateAccount must delete cleared key")
		require.Nil(t, clearedAcc.GetProxyFailoverChain())
	}

	// UpdateAccountExtra partial JSONB merge must send []int64{} to overwrite DB chain.
	_, err = svc.UpdateAccount(ctx, created.ID, &UpdateAccountInput{
		ProxyID: &primary10,
		Extra:   map[string]any{AccountExtraProxyFailoverChain: []any{float64(20), float64(30)}},
	})
	require.NoError(t, err)

	require.NoError(t, svc.UpdateAccountExtra(ctx, created.ID, map[string]any{
		AccountExtraProxyFailoverChain: []any{},
	}))
	require.Equal(t, []int64{}, repo.lastUpdateExtra[AccountExtraProxyFailoverChain])
	afterExtraClear, err := repo.GetByID(ctx, created.ID)
	require.NoError(t, err)
	require.Nil(t, afterExtraClear.GetProxyFailoverChain())

	// UpdateAccountExtra with valid chain filters primary and deduplicates.
	require.NoError(t, svc.UpdateAccountExtra(ctx, created.ID, map[string]any{
		AccountExtraProxyFailoverChain: []any{float64(10), float64(40), float64(40), float64(50)},
	}))
	require.Equal(t, []int64{40, 50}, repo.lastUpdateExtra[AccountExtraProxyFailoverChain])

	// DuplicateAccount preserves normalized chain.
	dup, err := svc.DuplicateAccount(ctx, created.ID, "admin:1", "op-dup-chain")
	require.NoError(t, err)
	require.Equal(t, []int64{40, 50}, dup.GetProxyFailoverChain())
}

func TestAdminAccountProxyFailoverChainSparkShadowInheritanceAndBulkUpdate(t *testing.T) {
	ctx := context.Background()
	repo := newProxyFailoverChainAdminRepoStub()
	svc := &adminServiceImpl{accountRepo: repo}

	primary10 := int64(10)
	parent := &Account{
		Name:     "oauth-parent",
		Platform: PlatformOpenAI,
		Type:     AccountTypeOAuth,
		Status:   StatusActive,
		ProxyID:  &primary10,
		Credentials: map[string]any{
			"refresh_token":      "rt-parent",
			"chatgpt_account_id": "cg-parent",
		},
		Extra: map[string]any{AccountExtraProxyFailoverChain: []int64{20, 30}},
	}
	require.NoError(t, repo.Create(ctx, parent))

	// CreateShadow inherits parent's proxy_failover_chain.
	shadow, err := svc.CreateShadow(ctx, parent.ID, ShadowOptions{Name: "oauth-shadow"})
	require.NoError(t, err)
	require.Equal(t, []int64{20, 30}, shadow.GetProxyFailoverChain())

	// Editing shadow directly cannot override or erase inherited proxy_failover_chain.
	updatedShadow, err := svc.UpdateAccount(ctx, shadow.ID, &UpdateAccountInput{
		Name:  "oauth-shadow-renamed",
		Extra: map[string]any{AccountExtraProxyFailoverChain: []any{float64(99)}},
	})
	require.NoError(t, err)
	require.Equal(t, []int64{20, 30}, updatedShadow.GetProxyFailoverChain())

	// UpdateAccountExtra on shadow ignores proxy_failover_chain changes.
	require.NoError(t, svc.UpdateAccountExtra(ctx, shadow.ID, map[string]any{
		AccountExtraProxyFailoverChain: []any{float64(88)},
	}))
	shadowNow, err := repo.GetByID(ctx, shadow.ID)
	require.NoError(t, err)
	require.Equal(t, []int64{20, 30}, shadowNow.GetProxyFailoverChain())

	// Updating parent's chain propagates to shadow.
	_, err = svc.UpdateAccount(ctx, parent.ID, &UpdateAccountInput{
		Extra: map[string]any{AccountExtraProxyFailoverChain: []any{float64(40), float64(50)}},
	})
	require.NoError(t, err)
	shadowNow, err = repo.GetByID(ctx, shadow.ID)
	require.NoError(t, err)
	require.Equal(t, []int64{40, 50}, shadowNow.GetProxyFailoverChain())

	// Clearing parent's proxy clears shadow's proxy and chain.
	zeroProxy := int64(0)
	_, err = svc.UpdateAccount(ctx, parent.ID, &UpdateAccountInput{ProxyID: &zeroProxy})
	require.NoError(t, err)
	shadowNow, err = repo.GetByID(ctx, shadow.ID)
	require.NoError(t, err)
	require.Nil(t, shadowNow.ProxyID)
	require.Nil(t, shadowNow.GetProxyFailoverChain())

	// BulkUpdateAccounts rejects shadow targets when setting proxy_failover_chain.
	_, err = svc.BulkUpdateAccounts(ctx, &BulkUpdateAccountsInput{
		AccountIDs: []int64{shadow.ID},
		Extra:      map[string]any{AccountExtraProxyFailoverChain: []any{float64(20)}},
	})
	require.Error(t, err)
	require.Equal(t, "SPARK_SHADOW_PROXY_INHERITED", infraerrors.Reason(err))

	// BulkUpdateAccounts sets proxy + chain on parent and propagates to shadow.
	_, err = svc.BulkUpdateAccounts(ctx, &BulkUpdateAccountsInput{
		AccountIDs: []int64{parent.ID},
		ProxyID:    &primary10,
		Extra:      map[string]any{AccountExtraProxyFailoverChain: []any{float64(10), float64(60), float64(70)}},
	})
	require.NoError(t, err)
	require.Equal(t, []int64{60, 70}, repo.lastBulkUpdate.Extra[AccountExtraProxyFailoverChain])
	shadowNow, err = repo.GetByID(ctx, shadow.ID)
	require.NoError(t, err)
	require.NotNil(t, shadowNow.ProxyID)
	require.Equal(t, primary10, *shadowNow.ProxyID)
	require.Equal(t, []int64{60, 70}, shadowNow.GetProxyFailoverChain())

	// BulkUpdateAccounts clears chain using []int64{} for JSONB merge and clears shadow chain.
	_, err = svc.BulkUpdateAccounts(ctx, &BulkUpdateAccountsInput{
		AccountIDs: []int64{parent.ID},
		Extra:      map[string]any{AccountExtraProxyFailoverChain: []any{}},
	})
	require.NoError(t, err)
	require.Equal(t, []int64{}, repo.lastBulkUpdate.Extra[AccountExtraProxyFailoverChain])
	shadowNow, err = repo.GetByID(ctx, shadow.ID)
	require.NoError(t, err)
	require.Nil(t, shadowNow.GetProxyFailoverChain())

	// BulkUpdateAccounts clearing primary proxy (ProxyID=0) without explicit extra clears both parent and shadow chains.
	_, err = svc.BulkUpdateAccounts(ctx, &BulkUpdateAccountsInput{
		AccountIDs: []int64{parent.ID},
		ProxyID:    &primary10,
		Extra:      map[string]any{AccountExtraProxyFailoverChain: []any{float64(60), float64(70)}},
	})
	require.NoError(t, err)
	_, err = svc.BulkUpdateAccounts(ctx, &BulkUpdateAccountsInput{
		AccountIDs: []int64{parent.ID},
		ProxyID:    &zeroProxy,
	})
	require.NoError(t, err)
	parentNow, err := repo.GetByID(ctx, parent.ID)
	require.NoError(t, err)
	require.Nil(t, parentNow.ProxyID)
	require.Equal(t, []int64{}, parentNow.Extra[AccountExtraProxyFailoverChain])
	shadowNow, err = repo.GetByID(ctx, shadow.ID)
	require.NoError(t, err)
	require.Nil(t, shadowNow.ProxyID)
	require.Nil(t, shadowNow.GetProxyFailoverChain())

	// BulkUpdateAccounts rejects non-OpenAI targets when setting proxy_failover_chain.
	anthropicAcc := &Account{
		Name:     "anthropic-acc",
		Platform: PlatformAnthropic,
		Type:     AccountTypeAPIKey,
		Status:   StatusActive,
		ProxyID:  &primary10,
	}
	require.NoError(t, repo.Create(ctx, anthropicAcc))
	_, err = svc.BulkUpdateAccounts(ctx, &BulkUpdateAccountsInput{
		AccountIDs: []int64{anthropicAcc.ID},
		Extra:      map[string]any{AccountExtraProxyFailoverChain: []any{float64(60)}},
	})
	require.Error(t, err)
	require.Equal(t, http.StatusBadRequest, infraerrors.Code(err))
	require.Equal(t, "INVALID_PROXY_FAILOVER_CHAIN", infraerrors.Reason(err))

	// BulkUpdateAccounts rejects direct OpenAI targets (ProxyID == nil) when setting a non-empty chain without ProxyID.
	_, err = svc.BulkUpdateAccounts(ctx, &BulkUpdateAccountsInput{
		AccountIDs: []int64{parent.ID},
		Extra:      map[string]any{AccountExtraProxyFailoverChain: []any{float64(60)}},
	})
	require.Error(t, err)
	require.Equal(t, http.StatusBadRequest, infraerrors.Code(err))
	require.Equal(t, "INVALID_PROXY_FAILOVER_CHAIN", infraerrors.Reason(err))

	// propagateAccountProxyToShadows sanitizes malformed legacy shadow chains instead of leaving them intact.
	malformedShadow, err := repo.GetByID(ctx, shadow.ID)
	require.NoError(t, err)
	malformedShadow.ProxyID = &primary10
	malformedShadow.Extra = map[string]any{AccountExtraProxyFailoverChain: "corrupted"}
	require.NoError(t, repo.Update(ctx, malformedShadow))
	require.NoError(t, propagateAccountProxyToShadows(ctx, repo, parent.ID, &primary10))
	sanitizedShadow, err := repo.GetByID(ctx, shadow.ID)
	require.NoError(t, err)
	_, hasMalformedKey := sanitizedShadow.Extra[AccountExtraProxyFailoverChain]
	require.False(t, hasMalformedKey)
}
