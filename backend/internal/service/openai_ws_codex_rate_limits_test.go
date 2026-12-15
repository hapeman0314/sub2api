package service

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestParseCodexRateLimitWSEvent_RealSingle7dWindow(t *testing.T) {
	now := time.Date(2026, 12, 15, 2, 49, 17, 0, time.UTC)
	frame := []byte(`{
		"type": "codex.rate_limits",
		"plan_type": "pro",
		"rate_limits": {
			"allowed": true,
			"limit_reached": false,
			"primary": {
				"used_percent": 1,
				"window_minutes": 10080,
				"reset_after_seconds": 599625,
				"reset_at": 1797902562
			},
			"secondary": null
		},
		"credits": {
			"has_credits": false,
			"unlimited": false,
			"balance": "0"
		}
	}`)

	snapshot := ParseCodexRateLimitWSEvent(frame, now)
	require.NotNil(t, snapshot)
	require.NotNil(t, snapshot.PrimaryUsedPercent)
	require.Equal(t, 1.0, *snapshot.PrimaryUsedPercent)
	require.NotNil(t, snapshot.PrimaryWindowMinutes)
	require.Equal(t, 10080, *snapshot.PrimaryWindowMinutes)
	require.NotNil(t, snapshot.PrimaryResetAfterSeconds)
	require.Equal(t, 599625, *snapshot.PrimaryResetAfterSeconds)
	require.Nil(t, snapshot.SecondaryUsedPercent)

	updates := buildCodexUsageExtraUpdates(snapshot, now)
	require.Equal(t, 1.0, updates["codex_7d_used_percent"])
	require.Equal(t, 10080, updates["codex_7d_window_minutes"])
	require.Equal(t, 599625, updates["codex_7d_reset_after_seconds"])
	require.Equal(t, "2026-12-22T01:23:02Z", updates["codex_7d_reset_at"])
}

func TestParseCodexRateLimitWSEvent_DualWindowResetAtFallback(t *testing.T) {
	now := time.Date(2026, 12, 15, 3, 0, 0, 0, time.UTC)
	reset5h := now.Add(2 * time.Hour).Unix()
	reset7d := now.Add(5 * 24 * time.Hour).Unix()
	frame := []byte(`{
		"type": "codex.rate_limits",
		"rate_limits": {
			"primary": {
				"used_percent": 25.5,
				"window_minutes": 300,
				"reset_at": ` + strconv.FormatInt(reset5h, 10) + `
			},
			"secondary": {
				"used_percent": 40,
				"window_minutes": 10080,
				"reset_at": ` + strconv.FormatInt(reset7d, 10) + `
			}
		}
	}`)

	snapshot := ParseCodexRateLimitWSEvent(frame, now)
	require.NotNil(t, snapshot)

	updates := buildCodexUsageExtraUpdates(snapshot, now)
	require.Equal(t, 25.5, updates["codex_5h_used_percent"])
	require.Equal(t, 300, updates["codex_5h_window_minutes"])
	require.Equal(t, 7200, updates["codex_5h_reset_after_seconds"])
	require.Equal(t, "2026-12-15T05:00:00Z", updates["codex_5h_reset_at"])

	require.Equal(t, 40.0, updates["codex_7d_used_percent"])
	require.Equal(t, 10080, updates["codex_7d_window_minutes"])
	require.Equal(t, 5*86400, updates["codex_7d_reset_after_seconds"])
	require.Equal(t, "2026-12-20T03:00:00Z", updates["codex_7d_reset_at"])
}

func TestParseCodexRateLimitWSEvent_IgnoresNonPrimaryBucketsAndOtherEvents(t *testing.T) {
	now := time.Date(2026, 12, 15, 3, 0, 0, 0, time.UTC)
	cases := []string{
		`{"type":"response.output_text.delta","delta":"codex.rate_limits"}`,
		`{"type":"codex.rate_limits","metered_limit_name":"codex_bengalfox","rate_limits":{"primary":{"used_percent":10,"window_minutes":10080,"reset_after_seconds":100}}}`,
		`{"type":"codex.rate_limits","limit_name":"imagegen_premium","rate_limits":{"primary":{"used_percent":10,"window_minutes":1440,"reset_after_seconds":100}}}`,
		`{"type":"codex.rate_limits","rate_limits":{}}`,
	}
	for _, raw := range cases {
		require.Nil(t, ParseCodexRateLimitWSEvent([]byte(raw), now), "payload=%s", raw)
	}
}

func TestOpenAIGatewayService_NoteOpenAICodexRateLimitsFromWSEvent(t *testing.T) {
	frame := []byte(`{
		"type": "codex.rate_limits",
		"rate_limits": {
			"primary": {
				"used_percent": 3,
				"window_minutes": 10080,
				"reset_after_seconds": 600000
			}
		}
	}`)

	t.Run("persists for oauth primary account", func(t *testing.T) {
		repo := &openAICodexSnapshotAsyncRepo{
			updateExtraCh: make(chan map[string]any, 1),
			rateLimitCh:   make(chan time.Time, 1),
		}
		svc := &OpenAIGatewayService{accountRepo: repo}
		acc := &Account{ID: 701, Platform: PlatformOpenAI, Type: AccountTypeOAuth}

		svc.noteOpenAICodexRateLimitsFromWSEvent(context.Background(), acc, frame)

		select {
		case updates := <-repo.updateExtraCh:
			require.Equal(t, 3.0, updates["codex_7d_used_percent"])
			require.Equal(t, 10080, updates["codex_7d_window_minutes"])
			require.Equal(t, 600000, updates["codex_7d_reset_after_seconds"])
			require.NotEmpty(t, updates["codex_7d_reset_at"])
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for WS codex.rate_limits extra update")
		}
	})

	t.Run("skips shadow and apikey accounts", func(t *testing.T) {
		repo := &openAICodexSnapshotAsyncRepo{
			updateExtraCh: make(chan map[string]any, 2),
			rateLimitCh:   make(chan time.Time, 1),
		}
		svc := &OpenAIGatewayService{accountRepo: repo}
		parentID := int64(701)
		shadowAcc := &Account{ID: 702, Platform: PlatformOpenAI, Type: AccountTypeOAuth, ParentAccountID: &parentID}
		apiKeyAcc := &Account{ID: 703, Platform: PlatformOpenAI, Type: AccountTypeAPIKey}

		svc.noteOpenAICodexRateLimitsFromWSEvent(context.Background(), shadowAcc, frame)
		svc.noteOpenAICodexRateLimitsFromWSEvent(context.Background(), apiKeyAcc, frame)

		select {
		case updates := <-repo.updateExtraCh:
			t.Fatalf("unexpected UpdateExtra for shadow/apikey account: %v", updates)
		case <-time.After(150 * time.Millisecond):
		}
	})
}
