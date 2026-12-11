package service

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
	"unicode/utf16"
)

// codexTurnMetadataKeyOrder mirrors official CodexTurnMetadataPayload serde
// declaration order (codex-rs/core/src/responses_metadata.rs, with all optional
// fields using skip_serializing_if = Option::is_none). Unknown keys live in
// #[serde(flatten)] BTreeMap<String, String> and are emitted last in
// lexicographic order.
var codexTurnMetadataKeyOrder = [...]string{
	"installation_id",
	"session_id",
	"thread_id",
	"agent_name",
	"turn_id",
	"window_id",
	"window_number",
	"context_window_id",
	"request_kind",
	"history_initialization",
	"forked_from_thread_id",
	"forked_from_ordinal_exclusive",
	"parent_thread_id",
	"parent_turn_id",
	"root_turn_id",
	"subagent_kind",
	"thread_source",
	"turn_trigger",
	"sandbox",
	"sandbox_mode",
	"auto_review_enabled",
	"node_repl_auto_review_required",
	"node_repl_disabled",
	"workspaces",
	"tool_namespaces_info",
	"turn_started_at_unix_ms",
	"history_ingest_requested",
	"analytics_enabled",
	"compaction",
}

// codexJSONShape describes the canonical JSON key layout for an object kind:
//   - non-empty order: serde struct declaration order, followed by unknown
//     flatten keys in lexicographic order.
//   - empty order: BTreeMap in lexicographic key order.
//   - fields: child shape kind by field name.
//   - values: child shape kind for all map values.
type codexJSONShape struct {
	order  []string
	fields map[string]string
	values string
}

var codexJSONShapes = map[string]codexJSONShape{
	"": { // CodexTurnMetadataPayload top-level
		order: codexTurnMetadataKeyOrder[:],
		fields: map[string]string{
			"workspaces":           "workspaces",
			"tool_namespaces_info": "tool_namespaces_info",
			"compaction":           "compaction",
		},
	},
	"workspaces": {values: "workspace"},
	"workspace": {
		order:  []string{"associated_remote_urls", "latest_git_commit_hash", "has_changes"},
		fields: map[string]string{"associated_remote_urls": "remote_urls"},
	},
	"remote_urls":          {},
	"tool_namespaces_info": {values: "namespace"},
	"namespace": {
		order:  []string{"name", "functions"},
		fields: map[string]string{"functions": "functions"},
	},
	"functions": {values: "function"},
	"function":  {order: []string{"name", "direct", "code_mode_name", "deferred", "source"}},
	"compaction": {
		order: []string{"trigger", "reason", "implementation", "phase", "strategy"},
	},
}

func orderedCodexJSONKeys(object map[string]any, order []string) []string {
	keys := make([]string, 0, len(object))
	seen := make(map[string]struct{}, len(order))
	for _, key := range order {
		if _, exists := object[key]; exists {
			keys = append(keys, key)
			seen[key] = struct{}{}
		}
	}
	rest := make([]string, 0, len(object)-len(seen))
	for key := range object {
		if _, ok := seen[key]; !ok {
			rest = append(rest, key)
		}
	}
	sort.Strings(rest)
	return append(keys, rest...)
}

// writeCodexJSONString writes a JSON string without escaping HTML characters
// (<, >, &). Non-ASCII runes and 0x7f are escaped in escapeCodexNonASCII.
func writeCodexJSONString(buf *bytes.Buffer, value string) {
	_ = buf.WriteByte('"')
	start := 0
	for i := range len(value) {
		switch b := value[i]; b {
		case '"', '\\':
			_, _ = buf.WriteString(value[start:i])
			_ = buf.WriteByte('\\')
			_ = buf.WriteByte(b)
			start = i + 1
		case '\n':
			_, _ = buf.WriteString(value[start:i])
			_, _ = buf.WriteString(`\n`)
			start = i + 1
		case '\r':
			_, _ = buf.WriteString(value[start:i])
			_, _ = buf.WriteString(`\r`)
			start = i + 1
		case '\t':
			_, _ = buf.WriteString(value[start:i])
			_, _ = buf.WriteString(`\t`)
			start = i + 1
		default:
			if b < 0x20 {
				_, _ = buf.WriteString(value[start:i])
				_, _ = fmt.Fprintf(buf, `\u%04x`, b)
				start = i + 1
			}
		}
	}
	_, _ = buf.WriteString(value[start:])
	_ = buf.WriteByte('"')
}

func writeCodexJSONLeaf(buf *bytes.Buffer, value any) error {
	var encoded bytes.Buffer
	encoder := json.NewEncoder(&encoded)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return err
	}
	out := encoded.Bytes()
	if len(out) > 0 && out[len(out)-1] == '\n' {
		out = out[:len(out)-1]
	}
	_, _ = buf.Write(out)
	return nil
}

func writeCodexJSONObject(buf *bytes.Buffer, object map[string]any, kind string) error {
	shape := codexJSONShapes[kind]
	keys := orderedCodexJSONKeys(object, shape.order)
	_ = buf.WriteByte('{')
	for i, key := range keys {
		if i > 0 {
			_ = buf.WriteByte(',')
		}
		writeCodexJSONString(buf, key)
		_ = buf.WriteByte(':')
		child, ok := object[key].(map[string]any)
		if !ok {
			if err := writeCodexJSONLeaf(buf, object[key]); err != nil {
				return err
			}
			continue
		}
		childKind := shape.fields[key]
		if childKind == "" {
			childKind = shape.values
		}
		if err := writeCodexJSONObject(buf, child, childKind); err != nil {
			return err
		}
	}
	_ = buf.WriteByte('}')
	return nil
}

// escapeCodexNonASCII escapes non-ASCII runes and DEL (0x7f) as lowercase
// \uXXXX sequences (using UTF-16 surrogate pairs above U+FFFF) so the JSON
// payload stays strictly printable ASCII for HTTP header transport while
// leaving ASCII characters (<, >, &) untouched.
func escapeCodexNonASCII(raw []byte) []byte {
	for i, b := range raw {
		if b < 0x7f {
			continue
		}
		out := make([]byte, 0, len(raw)+16)
		out = append(out, raw[:i]...)
		appendEscape := func(r rune) {
			const hex = "0123456789abcdef"
			out = append(out, '\\', 'u', hex[r>>12&15], hex[r>>8&15], hex[r>>4&15], hex[r&15])
		}
		for _, r := range string(raw[i:]) {
			switch {
			case r < 0x7f:
				out = append(out, byte(r))
			case r <= 0xffff:
				appendEscape(r)
			default:
				high, low := utf16.EncodeRune(r)
				appendEscape(high)
				appendEscape(low)
			}
		}
		return out
	}
	return raw
}

// decodeCodexTurnMetadata decodes a Codex turn-metadata JSON object while
// preserving numeric precision (json.Number) for lossless re-marshaling.
func decodeCodexTurnMetadata(raw string) (map[string]any, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, fmt.Errorf("empty turn metadata")
	}
	dec := json.NewDecoder(strings.NewReader(trimmed))
	dec.UseNumber()
	var metadata map[string]any
	if err := dec.Decode(&metadata); err != nil {
		return nil, err
	}
	if metadata == nil {
		return nil, fmt.Errorf("turn metadata must be a JSON object")
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return nil, fmt.Errorf("unexpected trailing data in turn metadata")
	}
	return metadata, nil
}

// marshalCodexTurnMetadata serializes Codex turn metadata in official serde
// field declaration order with header-safe ASCII JSON escaping and without
// HTML-escaping <, >, or &.
// Turn metadata is also used as an HTTP header, including when carried in WS JSON.
func marshalCodexTurnMetadata(metadata map[string]any) ([]byte, error) {
	if metadata == nil {
		return []byte("{}"), nil
	}
	var buf bytes.Buffer
	if err := writeCodexJSONObject(&buf, metadata, ""); err != nil {
		return nil, err
	}
	return escapeCodexNonASCII(buf.Bytes()), nil
}
