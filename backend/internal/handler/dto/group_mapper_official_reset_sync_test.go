package dto

import (
	"encoding/json"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestGroupMapperOfficialResetSyncVisibility(t *testing.T) {
	group := &service.Group{
		ID:               88,
		Name:             "openai-sub-official-reset",
		Platform:         service.PlatformOpenAI,
		SubscriptionType: service.SubscriptionTypeSubscription,
		Status:           service.StatusActive,
		OfficialResetSync: &service.GroupOfficialResetSyncConfig{
			Enabled:         true,
			TriggerMode:     service.OfficialResetTriggerModeAll,
			ResetDaily:      true,
			ResetWeekly:     true,
			ResetMonthly:    false,
			LastSyncedAt:    "2026-06-10T09:00:00Z",
			LastSyncedCount: 14,
		},
	}

	adminJSON, err := json.Marshal(GroupFromServiceAdmin(group))
	require.NoError(t, err)
	var adminEnvelope struct {
		OfficialResetSync *service.GroupOfficialResetSyncConfig `json:"official_reset_sync"`
	}
	require.NoError(t, json.Unmarshal(adminJSON, &adminEnvelope))
	require.NotNil(t, adminEnvelope.OfficialResetSync)
	require.True(t, adminEnvelope.OfficialResetSync.Enabled)
	require.Equal(t, service.OfficialResetTriggerModeAll, adminEnvelope.OfficialResetSync.TriggerMode)
	require.True(t, adminEnvelope.OfficialResetSync.ResetDaily)
	require.True(t, adminEnvelope.OfficialResetSync.ResetWeekly)
	require.False(t, adminEnvelope.OfficialResetSync.ResetMonthly)
	require.Equal(t, "2026-06-10T09:00:00Z", adminEnvelope.OfficialResetSync.LastSyncedAt)
	require.Equal(t, 14, adminEnvelope.OfficialResetSync.LastSyncedCount)

	userJSON, err := json.Marshal(GroupFromService(group))
	require.NoError(t, err)
	require.NotContains(t, string(userJSON), "official_reset_sync", "user-facing dto.Group must never expose official_reset_sync")
}
