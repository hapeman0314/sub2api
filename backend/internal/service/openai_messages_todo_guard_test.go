package service

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/stretchr/testify/require"
)

func TestOpenAIMessagesTodoGuard_NoClaudeCodeVerbatimAndLegacyDedup(t *testing.T) {
	require.NotContains(t, strings.ToLower(openAICompatClaudeCodeTodoGuardText), "claude code")
	require.NotContains(t, strings.ToLower(openAICompatClaudeCodeTodoGuardMarker), "claude code")
	require.Contains(t, openAICompatClaudeCodeTodoGuardText, openAICompatClaudeCodeTodoGuardMarker)

	// Fresh request body receives neutral todo guard.
	reqBody := map[string]any{
		"input": []any{
			map[string]any{"type": "message", "role": "user", "content": "hi"},
		},
	}
	require.True(t, appendOpenAICompatClaudeCodeTodoGuardToRequestBody(reqBody))
	raw, err := json.Marshal(reqBody)
	require.NoError(t, err)
	require.Contains(t, string(raw), openAICompatClaudeCodeTodoGuardMarker)
	require.NotContains(t, strings.ToLower(string(raw)), "claude code")
	// Second append is a no-op.
	require.False(t, appendOpenAICompatClaudeCodeTodoGuardToRequestBody(reqBody))

	// Legacy markers remain recognized for deduplication on in-flight conversations.
	for _, legacy := range []string{
		openAICompatClaudeCodeTodoGuardLegacyText,
		openAICompatClaudeCodeTodoGuardLegacyMarker,
	} {
		items := []apicompat.ResponsesInputItem{{
			Type:    "message",
			Role:    "developer",
			Content: json.RawMessage(`[{"type":"input_text","text":"` + legacy + `"}]`),
		}}
		require.True(t, hasOpenAICompatClaudeCodeTodoGuardInItems(items), "must deduplicate legacy marker %q", legacy)

		bodyBytes := []byte(`{"input":[{"type":"message","role":"developer","content":"` + legacy + `"}]}`)
		require.True(t, hasOpenAICompatClaudeCodeTodoGuardInBytes(bodyBytes))
	}
}
