package service

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestRewriteCodexWebSearchUserLocation(t *testing.T) {
	proxyID := int64(3)
	proxy := &Proxy{ID: proxyID, Protocol: "http", Host: "us-exit.example.com", Port: 8080}
	proxyTag := codexWireTimezoneProxyTagFor(&proxyID, proxy.URL())

	resolvedAccount := func(city, region, country string) *Account {
		return &Account{
			ID:       101,
			Platform: PlatformOpenAI,
			Type:     AccountTypeOAuth,
			ProxyID:  &proxyID,
			Proxy:    proxy,
			Extra: map[string]any{
				codexWireTimezoneResolvedExtraKey:      "America/Los_Angeles",
				codexWireTimezoneResolvedProxyExtraKey: proxyTag,
				codexWireLocationCityExtraKey:          city,
				codexWireLocationRegionExtraKey:        region,
				codexWireLocationCountryExtraKey:       country,
			},
		}
	}

	t.Run("rewrites_present_web_search_user_location_with_exact_shape_and_no_html_escape", func(t *testing.T) {
		acc := resolvedAccount("Brea", "California & West", "US")
		body := []byte(`{"model":"gpt-5.4","tools":[{"type":"web_search","user_location":{"type":"approximate","country":"CN","region":"Shanghai","city":"Shanghai","timezone":"Asia/Shanghai","extra_key":"drop"}},{"type":"web_search_preview","user_location":{"type":"approximate","city":"Beijing"}},{"type":"function","name":"echo","user_location":{"city":"KeepMe"}}]}`)

		out := rewriteCodexWebSearchUserLocation(acc, body)
		require.Equal(t,
			`{"type":"approximate","country":"US","region":"California & West","city":"Brea","timezone":"America/Los_Angeles"}`,
			gjson.GetBytes(out, "tools.0.user_location").Raw,
		)
		require.Equal(t,
			`{"type":"approximate","country":"US","region":"California & West","city":"Brea","timezone":"America/Los_Angeles"}`,
			gjson.GetBytes(out, "tools.1.user_location").Raw,
		)
		// Non-web_search tool must remain untouched.
		require.Equal(t, "KeepMe", gjson.GetBytes(out, "tools.2.user_location.city").String())
	})

	t.Run("never_fabricates_when_absent_or_null", func(t *testing.T) {
		acc := resolvedAccount("Brea", "California", "US")
		absent := []byte(`{"model":"gpt-5.4","tools":[{"type":"web_search"}]}`)
		require.Equal(t, string(absent), string(rewriteCodexWebSearchUserLocation(acc, absent)))

		explicitNull := []byte(`{"model":"gpt-5.4","tools":[{"type":"web_search","user_location":null}]}`)
		require.Equal(t, string(explicitNull), string(rewriteCodexWebSearchUserLocation(acc, explicitNull)))
	})

	t.Run("deletes_user_location_when_timezone_active_but_exit_geo_unavailable", func(t *testing.T) {
		body := []byte(`{"model":"gpt-5.4","tools":[{"type":"web_search","search_context_size":"medium","user_location":{"type":"approximate","country":"CN","city":"Shanghai"}}]}`)

		// Case 1: ipinfo omitted city.
		noCity := resolvedAccount("", "California", "US")
		out1 := rewriteCodexWebSearchUserLocation(noCity, body)
		require.False(t, gjson.GetBytes(out1, "tools.0.user_location").Exists())
		require.Equal(t, "medium", gjson.GetBytes(out1, "tools.0.search_context_size").String())

		// Case 2: manual timezone override has no verified exit geo -> delete rather than mismatch.
		manual := resolvedAccount("Brea", "California", "US")
		manual.Extra[codexWireTimezoneExtraKey] = "Asia/Tokyo"
		out2 := rewriteCodexWebSearchUserLocation(manual, body)
		require.False(t, gjson.GetBytes(out2, "tools.0.user_location").Exists())
	})

	t.Run("invalid_manual_timezone_typo_preserves_matching_resolved_geo", func(t *testing.T) {
		acc := resolvedAccount("Brea", "California", "US")
		acc.Extra[codexWireTimezoneExtraKey] = "America/Los_Angelas"
		body := []byte(`{"tools":[{"type":"web_search","user_location":{"type":"approximate","city":"Shanghai"}}]}`)

		out := rewriteCodexWebSearchUserLocation(acc, body)
		require.Equal(t, "Brea", gjson.GetBytes(out, "tools.0.user_location.city").String())
		require.Equal(t, "America/Los_Angeles", gjson.GetBytes(out, "tools.0.user_location.timezone").String())
	})

	t.Run("handles_duplicate_user_location_and_duplicate_type_keys", func(t *testing.T) {
		acc := resolvedAccount("Brea", "California", "US")
		body := []byte(`{"tools":[{"type":"function","type":"web_search","user_location":{"city":"First"},"user_location":{"city":"Second"}}]}`)

		out := rewriteCodexWebSearchUserLocation(acc, body)
		require.NotContains(t, string(out), "First")
		require.NotContains(t, string(out), "Second")
		require.Equal(t, "Brea", gjson.GetBytes(out, "tools.0.user_location.city").String())
	})

	t.Run("noop_when_unresolved_or_opted_out_or_proxy_mismatch", func(t *testing.T) {
		body := []byte(`{"tools":[{"type":"web_search","user_location":{"type":"approximate","city":"Shanghai"}}]}`)

		unresolved := &Account{ID: 102, Platform: PlatformOpenAI, Type: AccountTypeOAuth}
		require.Equal(t, string(body), string(rewriteCodexWebSearchUserLocation(unresolved, body)))

		optedOut := resolvedAccount("Brea", "California", "US")
		optedOut.Extra[codexWireTimezoneExtraKey] = "off"
		require.Equal(t, string(body), string(rewriteCodexWebSearchUserLocation(optedOut, body)))

		mismatch := resolvedAccount("Brea", "California", "US")
		mismatch.Extra[codexWireTimezoneResolvedProxyExtraKey] = "proxy:999|deadbeef"
		require.Equal(t, string(body), string(rewriteCodexWebSearchUserLocation(mismatch, body)))
	})
}

func TestRewriteCodexAlphaSearchUserLocation(t *testing.T) {
	acc := &Account{
		ID:       201,
		Platform: PlatformOpenAI,
		Type:     AccountTypeOAuth,
		Extra: map[string]any{
			codexWireTimezoneResolvedExtraKey:      "America/Los_Angeles",
			codexWireTimezoneResolvedProxyExtraKey: "none",
			codexWireLocationCityExtraKey:          "Brea",
			codexWireLocationRegionExtraKey:        "California",
			codexWireLocationCountryExtraKey:       "US",
		},
	}

	t.Run("rewrites_settings_user_location", func(t *testing.T) {
		body := []byte(`{"model":"gpt-5.4","settings":{"search_context_size":"high","user_location":{"type":"approximate","country":"CN","city":"Shanghai","timezone":"Asia/Shanghai"}}}`)
		out := rewriteCodexAlphaSearchUserLocation(acc, body)
		require.Equal(t,
			`{"type":"approximate","country":"US","region":"California","city":"Brea","timezone":"America/Los_Angeles"}`,
			gjson.GetBytes(out, "settings.user_location").Raw,
		)
		require.Equal(t, "high", gjson.GetBytes(out, "settings.search_context_size").String())
	})

	t.Run("never_fabricates_when_absent_or_null", func(t *testing.T) {
		absent := []byte(`{"model":"gpt-5.4","settings":{"search_context_size":"high"}}`)
		require.Equal(t, string(absent), string(rewriteCodexAlphaSearchUserLocation(acc, absent)))

		nullLoc := []byte(`{"model":"gpt-5.4","settings":{"user_location":null}}`)
		require.Equal(t, string(nullLoc), string(rewriteCodexAlphaSearchUserLocation(acc, nullLoc)))
	})

	t.Run("deletes_settings_user_location_when_geo_missing", func(t *testing.T) {
		manual := &Account{
			ID:       202,
			Platform: PlatformOpenAI,
			Type:     AccountTypeOAuth,
			Extra: map[string]any{
				codexWireTimezoneExtraKey: "America/New_York",
			},
		}
		body := []byte(`{"model":"gpt-5.4","settings":{"search_context_size":"high","user_location":{"type":"approximate","city":"Shanghai"}}}`)
		out := rewriteCodexAlphaSearchUserLocation(manual, body)
		require.False(t, gjson.GetBytes(out, "settings.user_location").Exists())
		require.Equal(t, "high", gjson.GetBytes(out, "settings.search_context_size").String())
	})
}
