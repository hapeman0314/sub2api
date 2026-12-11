package service

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestCodexTurnMetadataRewritePreservesHeaderSafeJSON(t *testing.T) {
	account := newTestOAuthAccount(1, map[string]any{codexFingerprintModeExtraKey: "session"})
	account.Credentials = map[string]any{"chatgpt_account_id": "test-account"}
	ids := resolveCodexFingerprintIDsFromRequest(account, http.Header{})
	require.NotNil(t, ids)

	rewriters := map[string]func(*testing.T, string) string{
		"account_header": func(t *testing.T, raw string) string {
			h := make(http.Header)
			h.Set(openAIWSTurnMetadataHeader, raw)
			applyCodexAccountIdentityHeaders(h, account, 77)
			return h.Get(openAIWSTurnMetadataHeader)
		},
		"account_body_map": func(t *testing.T, raw string) string {
			cm := map[string]any{openAIWSTurnMetadataHeader: raw}
			require.True(t, applyCodexAccountIdentityClientMetadataMap(map[string]any{"client_metadata": cm}, account, 77, ""))
			value, ok := cm[openAIWSTurnMetadataHeader].(string)
			require.True(t, ok)
			return value
		},
		"account_body_raw": func(t *testing.T, raw string) string {
			body, err := json.Marshal(map[string]any{"client_metadata": map[string]any{openAIWSTurnMetadataHeader: raw}})
			require.NoError(t, err)
			updated, changed, err := applyCodexAccountIdentityClientMetadataRaw(body, account, 77, "")
			require.NoError(t, err)
			require.True(t, changed)
			return gjson.GetBytes(updated, "client_metadata."+openAIWSTurnMetadataHeader).String()
		},
		"fingerprint_header": func(t *testing.T, raw string) string {
			h := make(http.Header)
			h.Set(openAIWSTurnMetadataHeader, raw)
			applyCodexFingerprintHeaders(h, ids)
			return h.Get(openAIWSTurnMetadataHeader)
		},
		"fingerprint_body_map": func(t *testing.T, raw string) string {
			cm := map[string]any{openAIWSTurnMetadataHeader: raw}
			require.True(t, applyCodexFingerprintClientMetadata(map[string]any{"client_metadata": cm}, ids))
			value, ok := cm[openAIWSTurnMetadataHeader].(string)
			require.True(t, ok)
			return value
		},
		"fingerprint_body_raw": func(t *testing.T, raw string) string {
			body, err := json.Marshal(map[string]any{"client_metadata": map[string]any{openAIWSTurnMetadataHeader: raw}})
			require.NoError(t, err)
			updated, changed, err := applyCodexFingerprintClientMetadataRaw(body, ids)
			require.NoError(t, err)
			require.True(t, changed)
			return gjson.GetBytes(updated, "client_metadata."+openAIWSTurnMetadataHeader).String()
		},
	}

	for _, raw := range []string{
		`{"installation_id":"client-install","workspaces":{"C:\\work\\中文🚀":{}}}`,
		`{"installation_id":"client-install","workspaces":{"C:\\work\\中文🚀":{"label":"café"}},"literal":"\\u4e2d","quote":"\"\\","controls":"\b\f\n\r\t\u0000\u007f","timestamp":1789302780858,"enabled":true}`,
		`{"installation_id":"client-install","workspaces":{"C:\\work\\\u4e2d\u6587\ud83d\ude80":{"label":"caf\u00e9"}},"literal":"\\u4e2d","quote":"\"\\","controls":"\b\f\n\r\t\u0000\u007f","timestamp":1789302780858,"enabled":true}`,
		`{"installation_id":"client-install","workspaces":{"C:\\work\\ascii":{}},"literal":"\\u4e2d"}`,
	} {
		var original map[string]any
		require.NoError(t, json.Unmarshal([]byte(raw), &original))
		for name, rewrite := range rewriters {
			t.Run(name, func(t *testing.T) {
				updated := rewrite(t, raw)
				var decoded map[string]any
				require.NoError(t, json.Unmarshal([]byte(updated), &decoded))
				for key, value := range original {
					if key != "installation_id" {
						require.Equal(t, value, decoded[key], key)
					}
				}
				require.NotEqual(t, original["installation_id"], decoded["installation_id"])
				for _, b := range []byte(updated) {
					require.True(t, b >= 0x20 && b < 0x7f, "non-printable ASCII header byte: 0x%02x", b)
				}
			})
		}
	}
}

func TestCodexTurnMetadataMarshalUsesOfficialFieldOrder(t *testing.T) {
	raw, err := marshalCodexTurnMetadata(map[string]any{
		"turn_id":         "t-1",
		"window_id":       "w-1",
		"installation_id": "i-1",
		"session_id":      "s-1",
		"thread_id":       "th-1",
		"request_kind":    "turn",
		"zzz_extra":       "extra-key-sorted-last",
		"aaa_extra":       "another-extra",
	})
	require.NoError(t, err)
	want := `{"installation_id":"i-1","session_id":"s-1","thread_id":"th-1","turn_id":"t-1","window_id":"w-1","request_kind":"turn","aaa_extra":"another-extra","zzz_extra":"extra-key-sorted-last"}`
	require.Equal(t, want, string(raw))
}

func TestCodexTurnMetadataHistoryInitializationRoundTrips(t *testing.T) {
	official := `{"installation_id":"349d3a26-cdff-471f-a694-f899c11f124a","session_id":"019e8f71-1dc8-7f72-9fbc-c3bc6bf549f8","thread_id":"019e8f71-1dc8-7f72-9fbc-c3bc6bf549f8","turn_id":"f628d5d5-7d58-43b9-b74d-5eb13cec76b4","window_id":"019e8f71-1dc8-7f72-9fbc-c3bc6bf549f8:1","window_number":1,"context_window_id":"019e8f71-1dc8-7f72-9fbc-c3bc6bf549f8","request_kind":"turn","history_initialization":"cold_resume","thread_source":"user","sandbox":"workspace-write","turn_started_at_unix_ms":1791837233164}`

	decoded, err := decodeCodexTurnMetadata(official)
	require.NoError(t, err)
	remarshaled, err := marshalCodexTurnMetadata(decoded)
	require.NoError(t, err)
	require.Equal(t, official, string(remarshaled),
		"history_initialization must stay between request_kind and subsequent fields")

	out, err := marshalCodexTurnMetadata(map[string]any{
		"history_initialization": "new",
		"request_kind":           "turn",
		"context_window_id":      "019e8f71-1dc8-7f72-9fbc-c3bc6bf549f8",
		"forked_from_thread_id":  "019e8f71-1dc8-7f72-9fbc-c3bc6bf549f7",
		"turn_id":                "f628d5d5-7d58-43b9-b74d-5eb13cec76b4",
	})
	require.NoError(t, err)
	require.Equal(t,
		`{"turn_id":"f628d5d5-7d58-43b9-b74d-5eb13cec76b4","context_window_id":"019e8f71-1dc8-7f72-9fbc-c3bc6bf549f8","request_kind":"turn","history_initialization":"new","forked_from_thread_id":"019e8f71-1dc8-7f72-9fbc-c3bc6bf549f7"}`,
		string(out),
	)
}

func TestCodexTurnMetadataMarshalDoesNotEscapeHTMLEntities(t *testing.T) {
	raw, err := marshalCodexTurnMetadata(map[string]any{
		"turn_trigger": `a&b<c>d`,
		"workspaces": map[string]any{
			"/repo": map[string]any{
				"associated_remote_urls": map[string]any{
					"origin": "https://host/repo?a=1&b=2",
				},
				"latest_git_commit_hash": "abc123",
				"has_changes":            true,
			},
		},
	})
	require.NoError(t, err)
	require.NotContains(t, string(raw), `\u0026`)
	require.NotContains(t, string(raw), `\u003c`)
	require.NotContains(t, string(raw), `\u003e`)
	require.Contains(t, string(raw), `a&b<c>d`)
	require.Contains(t, string(raw), `https://host/repo?a=1&b=2`)

	nonASCII, err := marshalCodexTurnMetadata(map[string]any{"agent_name": "中"})
	require.NoError(t, err)
	require.Contains(t, string(nonASCII), `\u4e2d`)
}

func TestCodexTurnMetadataNestedObjectUsesDeclarationOrder(t *testing.T) {
	raw, err := marshalCodexTurnMetadata(map[string]any{
		"workspaces": map[string]any{
			"/repo": map[string]any{
				"has_changes":            true,
				"latest_git_commit_hash": "abc123",
				"associated_remote_urls": map[string]any{"origin": "https://x"},
			},
		},
	})
	require.NoError(t, err)
	require.Equal(t,
		`{"workspaces":{"/repo":{"associated_remote_urls":{"origin":"https://x"},"latest_git_commit_hash":"abc123","has_changes":true}}}`,
		string(raw),
	)
}

func TestCodexTurnMetadataRealisticBlobRoundTripsByteIdentically(t *testing.T) {
	official := `{"installation_id":"349d3a26-cdff-471f-a694-f899c11f124a","session_id":"c27f122b-7f1b-49f4-a218-d8770439fef4","thread_id":"c27f122b-7f1b-49f4-a218-d8770439fef4","agent_name":"codex","turn_id":"f628d5d5-7d58-43b9-b74d-5eb13cec76b4","window_id":"c27f122b-7f1b-49f4-a218-d8770439fef4:0","window_number":0,"context_window_id":"019e8f71-1dc8-7f72-9fbc-c3bc6bf549f8","request_kind":"turn","thread_source":"user","sandbox":"workspace-write","sandbox_mode":"workspace-write","auto_review_enabled":false,"node_repl_auto_review_required":false,"node_repl_disabled":false,"workspaces":{"/home/u/repo":{"associated_remote_urls":{"origin":"https://host/repo?a=1&b=2"},"latest_git_commit_hash":"abc123","has_changes":true}},"turn_started_at_unix_ms":1791837233164,"analytics_enabled":true,"custom_flatten_key":"custom_value"}`

	decoded, err := decodeCodexTurnMetadata(official)
	require.NoError(t, err)
	require.NotNil(t, decoded)

	remarshaled, err := marshalCodexTurnMetadata(decoded)
	require.NoError(t, err)
	require.Equal(t, official, string(remarshaled))
}
