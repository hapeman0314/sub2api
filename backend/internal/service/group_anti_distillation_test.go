package service

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type antiDistillSettingRepoStub struct {
	SettingRepository
	values map[string]string
}

func (r *antiDistillSettingRepoStub) GetValue(_ context.Context, key string) (string, error) {
	if v, ok := r.values[key]; ok {
		return v, nil
	}
	return "", ErrSettingNotFound
}

func (r *antiDistillSettingRepoStub) Set(_ context.Context, key, value string) error {
	if r.values == nil {
		r.values = make(map[string]string)
	}
	r.values[key] = value
	return nil
}

type antiDistillGroupRepoStub struct {
	GroupRepository
	groups map[int64]*Group
}

func (r *antiDistillGroupRepoStub) GetByIDLite(_ context.Context, id int64) (*Group, error) {
	if g, ok := r.groups[id]; ok {
		return g, nil
	}
	return nil, ErrGroupNotFound
}

type antiDistillCacheStub struct {
	samples   map[GroupAntiDistillationScope][]bool
	paused    map[GroupAntiDistillationScope]time.Duration
	lastCalls int
}

func (c *antiDistillCacheStub) PauseRemaining(_ context.Context, scope GroupAntiDistillationScope) (time.Duration, error) {
	return c.paused[scope], nil
}

func (c *antiDistillCacheStub) Observe(_ context.Context, scope GroupAntiDistillationScope, _ string, zero bool, pause time.Duration, _ time.Time) (bool, time.Time, error) {
	c.lastCalls++
	if c.samples == nil {
		c.samples = make(map[GroupAntiDistillationScope][]bool)
	}
	if c.paused == nil {
		c.paused = make(map[GroupAntiDistillationScope]time.Duration)
	}
	c.samples[scope] = append(c.samples[scope], zero)
	if len(c.samples[scope]) < 20 {
		return false, time.Time{}, nil
	}
	window := c.samples[scope][len(c.samples[scope])-20:]
	zeros := 0
	for _, z := range window {
		if z {
			zeros++
		}
	}
	if zeros >= 18 {
		c.paused[scope] = pause
		return true, time.Now().Add(pause), nil
	}
	return false, time.Time{}, nil
}

func TestGroupAntiDistillation_ConfigAndObserve(t *testing.T) {
	ctx := context.Background()
	settings := &antiDistillSettingRepoStub{values: map[string]string{}}
	groups := &antiDistillGroupRepoStub{groups: map[int64]*Group{
		10: {ID: 10, Platform: PlatformOpenAI},
		11: {ID: 11, Platform: PlatformGemini},
	}}
	cache := &antiDistillCacheStub{}
	svc := NewGroupAntiDistillationService(settings, groups, cache, nil, nil)

	// Default disabled.
	cfg, err := svc.GetConfig(ctx, 10)
	require.NoError(t, err)
	require.False(t, cfg.Enabled)
	require.Equal(t, 5, cfg.PauseMinutes)

	// Unsupported platform rejected.
	require.Error(t, svc.SaveConfig(ctx, 11, GroupAntiDistillationConfig{Enabled: true, PauseMinutes: 10}))
	// Out of range rejected.
	require.Error(t, svc.SaveConfig(ctx, 10, GroupAntiDistillationConfig{Enabled: true, PauseMinutes: 0}))
	require.Error(t, svc.SaveConfig(ctx, 10, GroupAntiDistillationConfig{Enabled: true, PauseMinutes: 1441}))

	// Enable with 10m pause.
	require.NoError(t, svc.SaveConfig(ctx, 10, GroupAntiDistillationConfig{Enabled: true, PauseMinutes: 10}))
	cfg, err = svc.GetConfig(ctx, 10)
	require.NoError(t, err)
	require.True(t, cfg.Enabled)
	require.Equal(t, 10, cfg.PauseMinutes)

	// Verify JSON persistence.
	var stored GroupAntiDistillationConfig
	require.NoError(t, json.Unmarshal([]byte(settings.values[groupAntiDistillationSettingKey(10)]), &stored))
	require.True(t, stored.Enabled)

	// OpenAI observation ignores streaming and unknown cache reads, triggers on 20 zero-cache samples.
	gw := &OpenAIGatewayService{groupAntiDistillation: svc}
	key := &APIKey{ID: 1, UserID: 7, Group: groups.groups[10]}
	acc := &Account{ID: 2, Platform: PlatformOpenAI}
	body := []byte(`{"model":"gpt-5.4","input":"hello"}`)

	// Streaming result skipped.
	gw.ObserveGroupAntiDistillationUsage(ctx, key, acc, &OpenAIForwardResult{
		Model: "gpt-5.4", Stream: true,
		Usage: OpenAIUsage{InputTokens: 100, CacheReadInputTokens: 0, CacheReadKnown: true},
	}, time.Now(), body)
	require.Zero(t, cache.lastCalls)

	// Unknown cache read skipped.
	gw.ObserveGroupAntiDistillationUsage(ctx, key, acc, &OpenAIForwardResult{
		Model: "gpt-5.4",
		Usage: OpenAIUsage{InputTokens: 100, CacheReadInputTokens: 0, CacheReadKnown: false},
	}, time.Now(), body)
	require.Zero(t, cache.lastCalls)

	// 20 valid non-streaming zero-cache requests trigger 10m pause.
	for i := 0; i < 20; i++ {
		gw.ObserveGroupAntiDistillationUsage(ctx, key, acc, &OpenAIForwardResult{
			Model: "gpt-5.4",
			Usage: OpenAIUsage{InputTokens: 100, CacheReadInputTokens: 0, CacheReadKnown: true},
		}, time.Now(), body)
	}
	remaining, err := svc.Check(ctx, GroupAntiDistillationScope{UserID: 7, GroupID: 10, Model: "gpt-5.4"})
	require.NoError(t, err)
	require.Equal(t, 10*time.Minute, remaining)

	// Different model is isolated.
	otherRem, err := svc.Check(ctx, GroupAntiDistillationScope{UserID: 7, GroupID: 10, Model: "gpt-5.6-luna"})
	require.NoError(t, err)
	require.Zero(t, otherRem)
}
