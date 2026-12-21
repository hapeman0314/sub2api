package service

import (
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/model"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/stretchr/testify/require"
)

func TestTLSFingerprintProfileService_ResolveOpenAITLSProfile(t *testing.T) {
	svc := &TLSFingerprintProfileService{
		localCache: map[int64]*model.TLSFingerprintProfile{
			7: {
				ID:            7,
				Name:          "Custom Codex Profile",
				ALPNProtocols: []string{"h2", "http/1.1"},
			},
		},
	}

	t.Run("nil_account_returns_nil", func(t *testing.T) {
		require.Nil(t, svc.ResolveOpenAITLSProfile(nil))
	})

	t.Run("openai_oauth_defaults_to_codex_rustls", func(t *testing.T) {
		acc := &Account{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeOAuth}
		profile := svc.ResolveOpenAITLSProfile(acc)
		require.NotNil(t, profile)
		require.Equal(t, tlsfingerprint.CodexRustlsProfile().Name, profile.Name)
		require.Equal(t, []string{"h2", "http/1.1"}, profile.ALPNProtocols)
	})

	t.Run("openai_setup_token_defaults_to_codex_rustls", func(t *testing.T) {
		acc := &Account{ID: 2, Platform: PlatformOpenAI, Type: AccountTypeSetupToken}
		profile := svc.ResolveOpenAITLSProfile(acc)
		require.NotNil(t, profile)
		require.Equal(t, tlsfingerprint.CodexRustlsProfile().Name, profile.Name)
	})

	t.Run("openai_oauth_explicit_opt_out_returns_nil", func(t *testing.T) {
		acc := &Account{
			ID:       3,
			Platform: PlatformOpenAI,
			Type:     AccountTypeOAuth,
			Extra: map[string]any{
				"enable_tls_fingerprint": false,
			},
		}
		require.Nil(t, svc.ResolveOpenAITLSProfile(acc))
	})

	t.Run("openai_oauth_bound_profile_id_uses_cached_profile", func(t *testing.T) {
		acc := &Account{
			ID:       4,
			Platform: PlatformOpenAI,
			Type:     AccountTypeOAuth,
			Extra: map[string]any{
				"tls_fingerprint_profile_id": int64(7),
			},
		}
		profile := svc.ResolveOpenAITLSProfile(acc)
		require.NotNil(t, profile)
		require.Equal(t, "Custom Codex Profile", profile.Name)
	})

	t.Run("openai_oauth_random_profile_id_uses_cached_profile", func(t *testing.T) {
		acc := &Account{
			ID:       5,
			Platform: PlatformOpenAI,
			Type:     AccountTypeOAuth,
			Extra: map[string]any{
				"tls_fingerprint_profile_id": int64(-1),
			},
		}
		profile := svc.ResolveOpenAITLSProfile(acc)
		require.NotNil(t, profile)
		require.Equal(t, "Custom Codex Profile", profile.Name)
	})

	t.Run("openai_oauth_missing_bound_profile_falls_back_to_codex_rustls", func(t *testing.T) {
		acc := &Account{
			ID:       6,
			Platform: PlatformOpenAI,
			Type:     AccountTypeOAuth,
			Extra: map[string]any{
				"tls_fingerprint_profile_id": int64(999),
			},
		}
		profile := svc.ResolveOpenAITLSProfile(acc)
		require.NotNil(t, profile)
		require.Equal(t, tlsfingerprint.CodexRustlsProfile().Name, profile.Name)
	})

	t.Run("openai_api_key_falls_back_to_resolve_tls_profile", func(t *testing.T) {
		acc := &Account{ID: 7, Platform: PlatformOpenAI, Type: AccountTypeAPIKey}
		require.Nil(t, svc.ResolveOpenAITLSProfile(acc))
	})

	t.Run("non_openai_platform_oauth_does_not_get_codex_rustls", func(t *testing.T) {
		grok := &Account{ID: 8, Platform: PlatformGrok, Type: AccountTypeOAuth}
		require.Nil(t, svc.ResolveOpenAITLSProfile(grok))

		anthropic := &Account{
			ID:       9,
			Platform: PlatformAnthropic,
			Type:     AccountTypeOAuth,
		}
		profile := svc.ResolveOpenAITLSProfile(anthropic)
		require.NotNil(t, profile, "anthropic oauth must enable TLS fingerprint by default")
		require.Equal(t, tlsfingerprint.NodeJSDefaultProfile().Name, profile.Name)

		anthropicOptOut := &Account{
			ID:       90,
			Platform: PlatformAnthropic,
			Type:     AccountTypeOAuth,
			Extra:    map[string]any{"enable_tls_fingerprint": false},
		}
		require.Nil(t, svc.ResolveOpenAITLSProfile(anthropicOptOut), "anthropic oauth explicit opt-out must disable TLS fingerprint")
	})

	t.Run("nil_receiver_safe_for_codex_default_and_opt_out", func(t *testing.T) {
		var nilSvc *TLSFingerprintProfileService

		acc := &Account{ID: 10, Platform: PlatformOpenAI, Type: AccountTypeOAuth}
		profile := nilSvc.ResolveOpenAITLSProfile(acc)
		require.NotNil(t, profile)
		require.Equal(t, tlsfingerprint.CodexRustlsProfile().Name, profile.Name)

		optOut := &Account{
			ID:       11,
			Platform: PlatformOpenAI,
			Type:     AccountTypeOAuth,
			Extra:    map[string]any{"enable_tls_fingerprint": false},
		}
		require.Nil(t, nilSvc.ResolveOpenAITLSProfile(optOut))

		apiKey := &Account{ID: 12, Platform: PlatformOpenAI, Type: AccountTypeAPIKey}
		require.Nil(t, nilSvc.ResolveOpenAITLSProfile(apiKey))
	})

	t.Run("random_profile_id_pins_deterministically_per_account", func(t *testing.T) {
		multiSvc := &TLSFingerprintProfileService{
			localCache: map[int64]*model.TLSFingerprintProfile{
				11: {ID: 11, Name: "Profile-A"},
				22: {ID: 22, Name: "Profile-B"},
				33: {ID: 33, Name: "Profile-C"},
				44: {ID: 44, Name: "Profile-D"},
			},
		}
		acc := &Account{
			ID:       505,
			Platform: PlatformOpenAI,
			Type:     AccountTypeOAuth,
			Extra: map[string]any{
				"tls_fingerprint_profile_id": int64(-1),
			},
		}
		first, firstID, source := multiSvc.ResolveOpenAITLSProfileWithSource(acc)
		require.NotNil(t, first)
		require.NotNil(t, firstID)
		require.Equal(t, "custom_profile", source)
		for i := 0; i < 20; i++ {
			got, gotID, gotSrc := multiSvc.ResolveOpenAITLSProfileWithSource(acc)
			require.Equal(t, "custom_profile", gotSrc)
			require.NotNil(t, gotID)
			require.Equal(t, *firstID, *gotID, "account must stay pinned to the same TLS profile across requests")
			require.Equal(t, first.Name, got.Name)
		}
	})
}
