package service

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestCodexWireTimezoneEnabledAndName(t *testing.T) {
	proxyID := int64(7)
	proxy := &Proxy{ID: proxyID, Protocol: "http", Host: "proxy.example.com", Port: 8080, Username: "alice", Password: "secret"}
	proxyTag := codexWireTimezoneProxyTagFor(&proxyID, proxy.URL())

	t.Run("oauth_enabled_by_default_even_with_fp_mode_off", func(t *testing.T) {
		acc := &Account{
			ID:       1,
			Platform: PlatformOpenAI,
			Type:     AccountTypeOAuth,
			ProxyID:  &proxyID,
			Proxy:    proxy,
			Extra: map[string]any{
				"fp_mode":                              "off",
				codexWireTimezoneResolvedExtraKey:      "America/Los_Angeles",
				codexWireTimezoneResolvedProxyExtraKey: proxyTag,
				codexWireLocationCountryExtraKey:       "US",
				codexWireTimezoneResolvedAtExtraKey:    time.Now().UTC().Format(time.RFC3339),
			},
		}
		require.True(t, codexWireTimezoneEnabled(acc))
		require.Equal(t, "America/Los_Angeles", codexWireTimezoneName(acc))
	})

	t.Run("setup_token_enabled", func(t *testing.T) {
		acc := &Account{
			ID:       2,
			Platform: PlatformOpenAI,
			Type:     AccountTypeSetupToken,
			Extra: map[string]any{
				codexWireTimezoneResolvedExtraKey:      "Europe/Berlin",
				codexWireTimezoneResolvedProxyExtraKey: "none",
			},
		}
		require.True(t, codexWireTimezoneEnabled(acc))
		require.Equal(t, "Europe/Berlin", codexWireTimezoneName(acc))
	})

	t.Run("apikey_disabled", func(t *testing.T) {
		acc := &Account{
			ID:       3,
			Platform: PlatformOpenAI,
			Type:     AccountTypeAPIKey,
			Extra: map[string]any{
				codexWireTimezoneExtraKey: "America/New_York",
			},
		}
		require.False(t, codexWireTimezoneEnabled(acc))
		require.Empty(t, codexWireTimezoneName(acc))
	})

	t.Run("grok_oauth_excluded", func(t *testing.T) {
		grokAcc := &Account{
			ID:       31,
			Platform: PlatformGrok,
			Type:     AccountTypeOAuth,
			Extra: map[string]any{
				codexWireTimezoneResolvedExtraKey:      "America/Los_Angeles",
				codexWireTimezoneResolvedProxyExtraKey: "none",
				codexWireLocationCityExtraKey:          "Brea",
				codexWireLocationRegionExtraKey:        "California",
				codexWireLocationCountryExtraKey:       "US",
			},
		}
		require.False(t, codexWireTimezoneEnabled(grokAcc))
		require.Empty(t, codexWireTimezoneName(grokAcc))
		require.False(t, shouldResolveCodexWireTimezone(grokAcc, time.Now()))
		_, _, _, ok := codexWireLocation(grokAcc)
		require.False(t, ok)

		wsBody := []byte(`{"tools":[{"type":"web_search","user_location":{"type":"approximate","city":"Shanghai"}}]}`)
		require.Equal(t, string(wsBody), string(rewriteCodexWebSearchUserLocation(grokAcc, wsBody)))
	})

	t.Run("opted_out_off_and_disabled", func(t *testing.T) {
		for _, optOut := range []string{"off", "OFF", " disabled ", "Disabled"} {
			acc := &Account{
				ID:       4,
				Platform: PlatformOpenAI,
				Type:     AccountTypeOAuth,
				Extra: map[string]any{
					codexWireTimezoneExtraKey:              optOut,
					codexWireTimezoneResolvedExtraKey:      "America/Los_Angeles",
					codexWireTimezoneResolvedProxyExtraKey: "none",
				},
			}
			require.False(t, codexWireTimezoneEnabled(acc), "optOut=%q", optOut)
			require.Empty(t, codexWireTimezoneName(acc), "optOut=%q", optOut)
			require.False(t, shouldResolveCodexWireTimezone(acc, time.Now()), "optOut=%q", optOut)
		}
	})

	t.Run("manual_override_wins_over_resolved", func(t *testing.T) {
		acc := &Account{
			ID:       5,
			Platform: PlatformOpenAI,
			Type:     AccountTypeOAuth,
			ProxyID:  &proxyID,
			Proxy:    proxy,
			Extra: map[string]any{
				codexWireTimezoneExtraKey:              "Asia/Tokyo",
				codexWireTimezoneResolvedExtraKey:      "America/Los_Angeles",
				codexWireTimezoneResolvedProxyExtraKey: proxyTag,
			},
		}
		require.Equal(t, "Asia/Tokyo", codexWireTimezoneName(acc))
		require.False(t, shouldResolveCodexWireTimezone(acc, time.Now()))
	})

	t.Run("invalid_manual_override_falls_back_to_resolved", func(t *testing.T) {
		acc := &Account{
			ID:       6,
			Platform: PlatformOpenAI,
			Type:     AccountTypeOAuth,
			ProxyID:  &proxyID,
			Proxy:    proxy,
			Extra: map[string]any{
				codexWireTimezoneExtraKey:              "America/Los_Angelas",
				codexWireTimezoneResolvedExtraKey:      "America/Los_Angeles",
				codexWireTimezoneResolvedProxyExtraKey: proxyTag,
			},
		}
		require.Equal(t, "America/Los_Angeles", codexWireTimezoneName(acc))
	})

	t.Run("proxy_change_invalidates_resolved_immediately", func(t *testing.T) {
		otherProxyID := int64(8)
		otherProxy := &Proxy{ID: otherProxyID, Protocol: "http", Host: "proxy2.example.com", Port: 8080}
		acc := &Account{
			ID:       7,
			Platform: PlatformOpenAI,
			Type:     AccountTypeOAuth,
			ProxyID:  &otherProxyID,
			Proxy:    otherProxy,
			Extra: map[string]any{
				codexWireTimezoneResolvedExtraKey:      "America/Los_Angeles",
				codexWireTimezoneResolvedProxyExtraKey: proxyTag,
				codexWireLocationCountryExtraKey:       "US",
				codexWireTimezoneResolvedAtExtraKey:    time.Now().UTC().Format(time.RFC3339),
			},
		}
		require.Empty(t, codexWireTimezoneName(acc))
		require.True(t, shouldResolveCodexWireTimezone(acc, time.Now()))
	})

	t.Run("proxy_id_without_loaded_proxy_is_fail_closed", func(t *testing.T) {
		acc := &Account{
			ID:       8,
			Platform: PlatformOpenAI,
			Type:     AccountTypeOAuth,
			ProxyID:  &proxyID,
			Proxy:    nil,
			Extra: map[string]any{
				codexWireTimezoneResolvedExtraKey:      "America/Los_Angeles",
				codexWireTimezoneResolvedProxyExtraKey: proxyTag,
			},
		}
		require.Empty(t, codexWireTimezoneProxyTag(acc))
		require.Empty(t, codexWireTimezoneName(acc))
	})

	t.Run("proxy_tag_hashes_credentials_never_plaintext", func(t *testing.T) {
		require.True(t, strings.HasPrefix(proxyTag, "proxy:7|"))
		require.NotContains(t, proxyTag, "alice")
		require.NotContains(t, proxyTag, "secret")
		require.NotContains(t, proxyTag, "proxy.example.com")
	})
}

func TestShouldResolveCodexWireTimezone_TTLAndMigration(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	base := func(extra map[string]any) *Account {
		return &Account{
			ID:       10,
			Platform: PlatformOpenAI,
			Type:     AccountTypeOAuth,
			Extra:    extra,
		}
	}

	require.True(t, shouldResolveCodexWireTimezone(base(nil), now), "unresolved triggers lookup")

	// Missing codex_wire_location_country key (upgrade from timezone-only extra) triggers lookup once.
	require.True(t, shouldResolveCodexWireTimezone(base(map[string]any{
		codexWireTimezoneResolvedExtraKey:      "America/Los_Angeles",
		codexWireTimezoneResolvedProxyExtraKey: "none",
		codexWireTimezoneResolvedAtExtraKey:    now.Add(-time.Hour).Format(time.RFC3339),
	}), now))

	// Empty codex_wire_location_country key present (upstream omitted geo) does NOT loop.
	require.False(t, shouldResolveCodexWireTimezone(base(map[string]any{
		codexWireTimezoneResolvedExtraKey:      "America/Los_Angeles",
		codexWireTimezoneResolvedProxyExtraKey: "none",
		codexWireTimezoneResolvedAtExtraKey:    now.Add(-time.Hour).Format(time.RFC3339),
		codexWireLocationCountryExtraKey:       "",
	}), now))

	// Expired after 24h TTL triggers re-resolution.
	require.True(t, shouldResolveCodexWireTimezone(base(map[string]any{
		codexWireTimezoneResolvedExtraKey:      "America/Los_Angeles",
		codexWireTimezoneResolvedProxyExtraKey: "none",
		codexWireTimezoneResolvedAtExtraKey:    now.Add(-24 * time.Hour).Format(time.RFC3339),
		codexWireLocationCountryExtraKey:       "US",
	}), now))
}

func TestRewriteCodexEnvironmentTimezone_ProjectionAndGuards(t *testing.T) {
	// 2026-12-10T02:00:00Z -> 2026-12-10 in Asia/Shanghai, 2026-12-09 in America/Los_Angeles!
	createdAt := time.Date(2026, 12, 10, 2, 0, 0, 0, time.UTC).Unix()
	// Earlier turn: 2026-12-08T16:00:00Z -> 2026-12-09 in Asia/Shanghai, 2026-12-08 in America/Los_Angeles.
	earlierAt := time.Date(2026, 12, 8, 16, 0, 0, 0, time.UTC).Unix()

	account := &Account{
		ID:       20,
		Platform: PlatformOpenAI,
		Type:     AccountTypeOAuth,
		Extra: map[string]any{
			codexWireTimezoneResolvedExtraKey:      "America/Los_Angeles",
			codexWireTimezoneResolvedProxyExtraKey: "none",
		},
	}

	t.Run("rewrites_classified_environment_context_and_cross_midnight_date", func(t *testing.T) {
		body := []byte(fmt.Sprintf(`{
			"model":"gpt-5.4",
			"input":[
				{
					"type":"message",
					"role":"user",
					"internal_chat_message_metadata_passthrough":{
						"create_time":%d,
						"content_item_kinds":["environments.environment_context","user_input"]
					},
					"content":[
						{"type":"input_text","text":"<environment_context>\n  <cwd>/workspace</cwd>\n  <current_date>2026-12-09</current_date>\n  <timezone>Asia/Shanghai</timezone>\n</environment_context>"},
						{"type":"input_text","text":"<environment_context><current_date>2026-12-09</current_date><timezone>Asia/Shanghai</timezone></environment_context>"}
					]
				},
				{
					"type":"message",
					"role":"user",
					"internal_chat_message_metadata_passthrough":{
						"create_time":%d,
						"content_item_kinds":["environments.environment_context"]
					},
					"content":[
						{"type":"input_text","text":"<environment_context>\n  <current_date>2026-12-10</current_date>\n  <timezone>Asia/Shanghai</timezone>\n</environment_context>"}
					]
				}
			]
		}`, earlierAt, createdAt))

		out := rewriteCodexEnvironmentTimezone(account, body)
		require.Equal(t,
			"<environment_context>\n  <cwd>/workspace</cwd>\n  <current_date>2026-12-08</current_date>\n  <timezone>America/Los_Angeles</timezone>\n</environment_context>",
			gjson.GetBytes(out, "input.0.content.0.text").String(),
		)
		// Arbitrary user_input item containing XML must NEVER be rewritten.
		require.Equal(t,
			"<environment_context><current_date>2026-12-09</current_date><timezone>Asia/Shanghai</timezone></environment_context>",
			gjson.GetBytes(out, "input.0.content.1.text").String(),
		)
		// Second message uses its own create_time.
		require.Equal(t,
			"<environment_context>\n  <current_date>2026-12-09</current_date>\n  <timezone>America/Los_Angeles</timezone>\n</environment_context>",
			gjson.GetBytes(out, "input.1.content.0.text").String(),
		)

		// Running upstream metadata stripping afterwards preserves the projected timezone/date
		// while removing internal_chat_message_metadata_passthrough.
		stripped, changed, err := normalizeOpenAIOAuthResponsesCompatibilityBody(out)
		require.NoError(t, err)
		require.True(t, changed)
		require.False(t, gjson.GetBytes(stripped, "input.0.internal_chat_message_metadata_passthrough").Exists())
		require.Contains(t, gjson.GetBytes(stripped, "input.0.content.0.text").String(), "<timezone>America/Los_Angeles</timezone>")
		require.Contains(t, gjson.GetBytes(stripped, "input.1.content.0.text").String(), "<current_date>2026-12-09</current_date>")
	})

	t.Run("mismatched_date_or_missing_metadata_is_noop", func(t *testing.T) {
		mismatched := []byte(fmt.Sprintf(`{
			"input":[{
				"type":"message","role":"user",
				"internal_chat_message_metadata_passthrough":{"create_time":%d,"content_item_kinds":["environments.environment_context"]},
				"content":[{"type":"input_text","text":"<environment_context><current_date>2020-01-01</current_date><timezone>Asia/Shanghai</timezone></environment_context>"}]
			}]
		}`, createdAt))
		require.Equal(t, string(mismatched), string(rewriteCodexEnvironmentTimezone(account, mismatched)))

		noMetadata := []byte(`{
			"input":[{
				"type":"message","role":"user",
				"content":[{"type":"input_text","text":"<environment_context><current_date>2026-12-10</current_date><timezone>Asia/Shanghai</timezone></environment_context>"}]
			}]
		}`)
		require.Equal(t, string(noMetadata), string(rewriteCodexEnvironmentTimezone(account, noMetadata)))
	})

	t.Run("duplicate_keys_are_rejected_safely", func(t *testing.T) {
		dup := []byte(fmt.Sprintf(`{
			"input":[{
				"type":"message","role":"user",
				"internal_chat_message_metadata_passthrough":{"create_time":%d,"create_time":%d,"content_item_kinds":["environments.environment_context"]},
				"content":[{"type":"input_text","text":"<environment_context><current_date>2026-12-10</current_date><timezone>Asia/Shanghai</timezone></environment_context>"}]
			}]
		}`, createdAt, createdAt))
		require.Equal(t, string(dup), string(rewriteCodexEnvironmentTimezone(account, dup)))
	})

	t.Run("unresolved_or_opted_out_is_noop", func(t *testing.T) {
		body := []byte(fmt.Sprintf(`{
			"input":[{
				"type":"message","role":"user",
				"internal_chat_message_metadata_passthrough":{"create_time":%d,"content_item_kinds":["environments.environment_context"]},
				"content":[{"type":"input_text","text":"<environment_context><current_date>2026-12-10</current_date><timezone>Asia/Shanghai</timezone></environment_context>"}]
			}]
		}`, createdAt))

		unresolved := &Account{ID: 21, Platform: PlatformOpenAI, Type: AccountTypeOAuth}
		require.Equal(t, string(body), string(rewriteCodexEnvironmentTimezone(unresolved, body)))

		optedOut := &Account{
			ID:       22,
			Platform: PlatformOpenAI,
			Type:     AccountTypeOAuth,
			Extra: map[string]any{
				codexWireTimezoneExtraKey:              "off",
				codexWireTimezoneResolvedExtraKey:      "America/Los_Angeles",
				codexWireTimezoneResolvedProxyExtraKey: "none",
			},
		}
		require.Equal(t, string(body), string(rewriteCodexEnvironmentTimezone(optedOut, body)))
	})
}
