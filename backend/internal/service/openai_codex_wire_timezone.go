package service

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"

	// Embed the IANA timezone database so time.LoadLocation works in minimal/scratch
	// containers that do not ship /usr/share/zoneinfo.
	_ "time/tzdata"

	"github.com/Wei-Shaw/sub2api/internal/pkg/proxyurl"
	"github.com/tidwall/gjson"
)

// Codex CLI injects the local machine's IANA timezone and current date into
// <environment_context> (<timezone> and <current_date>). When a client runs in
// one region while the upstream OAuth account exits through a proxy in another,
// projecting those two fields to the account's exit timezone aligns the wire
// payload with the exit IP without mutating arbitrary user text.
const (
	// codexWireTimezoneExtraKey holds an explicit manual IANA override, or
	// "off"/"disabled" to opt out of exit-IP timezone/location alignment.
	codexWireTimezoneExtraKey = "codex_wire_timezone"
	// codexWireTimezoneResolvedExtraKey holds the auto-resolved exit IANA timezone.
	codexWireTimezoneResolvedExtraKey = "codex_wire_timezone_resolved"
	// codexWireTimezoneResolvedAtExtraKey holds the RFC3339 resolution timestamp.
	codexWireTimezoneResolvedAtExtraKey = "codex_wire_timezone_resolved_at"
	// codexWireTimezoneResolvedIPExtraKey holds the observed exit IP for diagnostics.
	codexWireTimezoneResolvedIPExtraKey = "codex_wire_timezone_resolved_ip"
	// codexWireTimezoneResolvedProxyExtraKey holds a stable SHA-256 proxy tag
	// (never plaintext credentials); changing the account proxy invalidates the
	// cached timezone and location immediately.
	codexWireTimezoneResolvedProxyExtraKey = "codex_wire_timezone_resolved_proxy"
)

// codexWireResolvedGeoExtraKeys lists all backend-managed exit-IP timezone and
// geo keys stored in account.Extra. Ordinary account edit forms must never
// overwrite or clear these keys.
var codexWireResolvedGeoExtraKeys = []string{
	codexWireTimezoneResolvedExtraKey,
	codexWireTimezoneResolvedAtExtraKey,
	codexWireTimezoneResolvedIPExtraKey,
	codexWireTimezoneResolvedProxyExtraKey,
	codexWireLocationCityExtraKey,
	codexWireLocationRegionExtraKey,
	codexWireLocationCountryExtraKey,
}

// codexWireTimezoneResolveTTL bounds how long an auto-resolved exit timezone
// remains fresh before background re-resolution (proxy changes invalidate sooner).
const codexWireTimezoneResolveTTL = 24 * time.Hour

// codexWireTimezoneNamePattern restricts accepted IANA timezone names before
// passing them to time.LoadLocation and splicing them back into raw JSON strings.
var codexWireTimezoneNamePattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_+/-]{0,63}$`)

const (
	codexWireTimezoneDateLayout    = "2006-01-02"
	codexEnvironmentContentKind    = "environments.environment_context"
	codexEnvironmentMaxUnixSeconds = 253402300800 // 10000-01-01T00:00:00Z
)

var (
	codexEnvContextOpen        = []byte("<environment_context>")
	codexEnvContextClose       = []byte("</environment_context>")
	codexEnvTimezonePattern    = regexp.MustCompile(`<timezone>([^<]*)</timezone>`)
	codexEnvCurrentDatePattern = regexp.MustCompile(`<current_date>([^<]*)</current_date>`)
)

// errInvalidCodexWireTimezone is returned when a timezone name fails character
// validation or time.LoadLocation.
var errInvalidCodexWireTimezone = errors.New("invalid codex wire timezone name")

// isCodexWireTimezoneOptedOut reports whether extra["codex_wire_timezone"]
// explicitly disables exit-IP timezone and user_location alignment.
func isCodexWireTimezoneOptedOut(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "off", "disabled":
		return true
	default:
		return false
	}
}

// codexWireTimezoneEnabled reports whether exit-IP timezone/location alignment
// is active for the account: enabled for all OpenAI OAuth-like accounts
// (UsesOpenAICodexProtocol on OpenAI platform) unless explicitly opted out via
// "off"/"disabled". Non-OpenAI OAuth accounts (e.g. Grok) are excluded.
func codexWireTimezoneEnabled(account *Account) bool {
	if account == nil || !account.UsesOpenAICodexProtocol() {
		return false
	}
	if account.Platform != "" && account.Platform != PlatformOpenAI {
		return false
	}
	return !isCodexWireTimezoneOptedOut(account.GetExtraString(codexWireTimezoneExtraKey))
}

// codexWireTimezoneName returns the effective outbound IANA timezone for the
// account: a valid manual override takes precedence over the auto-resolved exit
// timezone. Returns "" when disabled, unresolved, invalid, or invalidated by a
// proxy change.
func codexWireTimezoneName(account *Account) string {
	return codexWireTimezoneNameForProxyTag(account, codexWireTimezoneProxyTag(account))
}

func codexWireRouteProxyTag(route openAIProxyRoute) string {
	if route.EffectiveID <= 0 {
		return ""
	}
	id := route.EffectiveID
	return codexWireTimezoneProxyTagFor(&id, route.ProxyURL)
}

// codexWireTimezoneNameForRoute returns the effective outbound IANA timezone
// for the active proxy route. A valid manual override on account.Extra still
// wins; on backup failover, auto-resolved timezone comes strictly from the
// in-memory per-proxy geo cache (never leaking stale primary timezone).
func codexWireTimezoneNameForRoute(account *Account, route openAIProxyRoute) string {
	if !codexWireTimezoneEnabled(account) {
		return ""
	}
	if manual := strings.TrimSpace(account.GetExtraString(codexWireTimezoneExtraKey)); manual != "" {
		if _, err := codexWireTimezoneLocation(manual); err == nil {
			return manual
		}
	}
	if !route.IsFailover {
		return codexWireTimezoneName(account)
	}
	exit, ok := getCodexWireProxyGeoCache(codexWireRouteProxyTag(route))
	if !ok {
		return ""
	}
	name := strings.TrimSpace(exit.timezone)
	if name == "" {
		return ""
	}
	if _, err := codexWireTimezoneLocation(name); err != nil {
		return ""
	}
	return name
}

func codexWireTimezoneNameForProxyTag(account *Account, proxyTag string) string {
	if !codexWireTimezoneEnabled(account) {
		return ""
	}
	for _, key := range []string{codexWireTimezoneExtraKey, codexWireTimezoneResolvedExtraKey} {
		if key == codexWireTimezoneResolvedExtraKey {
			if proxyTag == "" || account.GetExtraString(codexWireTimezoneResolvedProxyExtraKey) != proxyTag {
				continue
			}
		}
		name := strings.TrimSpace(account.GetExtraString(key))
		if name == "" {
			continue
		}
		if _, err := codexWireTimezoneLocation(name); err != nil {
			continue
		}
		return name
	}
	return ""
}

// codexWireTimezoneLocation validates and loads an IANA timezone name.
func codexWireTimezoneLocation(name string) (*time.Location, error) {
	name = strings.TrimSpace(name)
	if !codexWireTimezoneNamePattern.MatchString(name) {
		return nil, errInvalidCodexWireTimezone
	}
	return time.LoadLocation(name)
}

// rewriteCodexEnvironmentTimezone projects <timezone> and <current_date> inside
// explicitly classified environments.environment_context items. Must be called
// before internal_chat_message_metadata_passthrough is stripped.
func rewriteCodexEnvironmentTimezone(account *Account, body []byte) []byte {
	if len(body) == 0 || !codexWireTimezoneEnabled(account) {
		return body
	}
	return rewriteCodexEnvironmentTimezoneWithName(codexWireTimezoneName(account), body)
}

func rewriteCodexEnvironmentTimezoneForRoute(account *Account, route openAIProxyRoute, body []byte) []byte {
	if len(body) == 0 || !codexWireTimezoneEnabled(account) {
		return body
	}
	return rewriteCodexEnvironmentTimezoneWithName(codexWireTimezoneNameForRoute(account, route), body)
}

// rewriteCodexEnvironmentTimezoneWithName performs zero-remarshal projection on
// verified environment_context items, computing <current_date> from each
// message's own create_time in the target timezone.
func rewriteCodexEnvironmentTimezoneWithName(name string, body []byte) []byte {
	name = strings.TrimSpace(name)
	if name == "" || len(body) == 0 || !gjson.ValidBytes(body) {
		return body
	}
	loc, err := codexWireTimezoneLocation(name)
	if err != nil {
		return body
	}
	input := codexEnvironmentField(gjson.ParseBytes(body), "input")
	if !input.IsArray() {
		return body
	}
	var rewritten []byte
	offset := 0
	input.ForEach(func(_, item gjson.Result) bool {
		if codexEnvironmentField(item, "type").Str != "message" || codexEnvironmentField(item, "role").Str != "user" {
			return true
		}
		metadata := codexEnvironmentField(item, "internal_chat_message_metadata_passthrough")
		stamp := codexEnvironmentField(metadata, "create_time")
		if stamp.Type != gjson.Number || math.IsNaN(stamp.Num) || math.IsInf(stamp.Num, 0) ||
			stamp.Num < 0 || stamp.Num >= codexEnvironmentMaxUnixSeconds {
			return true
		}
		content := codexEnvironmentField(item, "content")
		kinds := codexEnvironmentField(metadata, "content_item_kinds")
		if !content.IsArray() || !kinds.IsArray() {
			return true
		}
		entries, classifications := content.Array(), kinds.Array()
		if len(entries) != len(classifications) {
			return true
		}
		createdAt := time.Unix(int64(stamp.Num), 0)
		for i, entry := range entries {
			if classifications[i].Type != gjson.String || classifications[i].Str != codexEnvironmentContentKind ||
				codexEnvironmentField(entry, "type").Str != "input_text" {
				continue
			}
			text := codexEnvironmentField(entry, "text")
			if text.Type != gjson.String {
				continue
			}
			if text.Index < offset || text.Index+len(text.Raw) > len(body) {
				continue
			}
			next := rewriteCodexEnvironmentText(text, name, loc, createdAt)
			if next == text.Raw {
				continue
			}
			rewritten = append(rewritten, body[offset:text.Index]...)
			rewritten = append(rewritten, next...)
			offset = text.Index + len(text.Raw)
		}
		return true
	})
	if offset == 0 {
		return body
	}
	return append(rewritten, body[offset:]...)
}

type codexEnvironmentTarget struct {
	Text      string
	CreatedAt time.Time
}

// extractCodexEnvironmentTargets captures the verified (<environment_context>
// text, createdAt) pairs while internal_chat_message_metadata_passthrough is
// still present. Matching by verified text content (rather than raw input array
// index) stays accurate even if WS history replay prepends earlier turns before
// the current input items.
func extractCodexEnvironmentTargets(body []byte) []codexEnvironmentTarget {
	if len(body) == 0 || !gjson.ValidBytes(body) {
		return nil
	}
	input := codexEnvironmentField(gjson.ParseBytes(body), "input")
	if !input.IsArray() {
		return nil
	}
	var targets []codexEnvironmentTarget
	input.ForEach(func(_, item gjson.Result) bool {
		if codexEnvironmentField(item, "type").Str != "message" || codexEnvironmentField(item, "role").Str != "user" {
			return true
		}
		metadata := codexEnvironmentField(item, "internal_chat_message_metadata_passthrough")
		stamp := codexEnvironmentField(metadata, "create_time")
		if stamp.Type != gjson.Number || math.IsNaN(stamp.Num) || math.IsInf(stamp.Num, 0) ||
			stamp.Num < 0 || stamp.Num >= codexEnvironmentMaxUnixSeconds {
			return true
		}
		content := codexEnvironmentField(item, "content")
		kinds := codexEnvironmentField(metadata, "content_item_kinds")
		if !content.IsArray() || !kinds.IsArray() {
			return true
		}
		entries, classifications := content.Array(), kinds.Array()
		if len(entries) != len(classifications) {
			return true
		}
		createdAt := time.Unix(int64(stamp.Num), 0)
		for j, entry := range entries {
			if classifications[j].Type != gjson.String || classifications[j].Str != codexEnvironmentContentKind ||
				codexEnvironmentField(entry, "type").Str != "input_text" {
				continue
			}
			text := codexEnvironmentField(entry, "text")
			if text.Type != gjson.String || text.Str == "" {
				continue
			}
			targets = append(targets, codexEnvironmentTarget{
				Text:      text.Str,
				CreatedAt: createdAt,
			})
		}
		return true
	})
	return targets
}

// rewriteCodexEnvironmentTargetsForRoute re-projects previously verified
// <environment_context> blocks to the settled route's timezone even after
// internal_chat_message_metadata_passthrough has been stripped or history
// replay has shifted input[] indices.
func rewriteCodexEnvironmentTargetsForRoute(account *Account, route openAIProxyRoute, body []byte, targets []codexEnvironmentTarget) []byte {
	if len(body) == 0 || len(targets) == 0 || !codexWireTimezoneEnabled(account) || !gjson.ValidBytes(body) {
		return body
	}
	name := strings.TrimSpace(codexWireTimezoneNameForRoute(account, route))
	if name == "" {
		return body
	}
	loc, err := codexWireTimezoneLocation(name)
	if err != nil {
		return body
	}
	input := codexEnvironmentField(gjson.ParseBytes(body), "input")
	if !input.IsArray() {
		return body
	}
	byText := make(map[string]time.Time, len(targets))
	for _, target := range targets {
		if target.Text != "" {
			byText[target.Text] = target.CreatedAt
		}
	}
	if len(byText) == 0 {
		return body
	}
	var rewritten []byte
	offset := 0
	input.ForEach(func(_, item gjson.Result) bool {
		if codexEnvironmentField(item, "type").Str != "message" || codexEnvironmentField(item, "role").Str != "user" {
			return true
		}
		content := codexEnvironmentField(item, "content")
		if !content.IsArray() {
			return true
		}
		for _, entry := range content.Array() {
			if codexEnvironmentField(entry, "type").Str != "input_text" {
				continue
			}
			text := codexEnvironmentField(entry, "text")
			if text.Type != gjson.String || text.Index < offset || text.Index+len(text.Raw) > len(body) {
				continue
			}
			createdAt, matched := byText[text.Str]
			if !matched {
				continue
			}
			next := rewriteCodexEnvironmentText(text, name, loc, createdAt)
			if next == text.Raw {
				continue
			}
			rewritten = append(rewritten, body[offset:text.Index]...)
			rewritten = append(rewritten, next...)
			offset = text.Index + len(text.Raw)
		}
		return true
	})
	if offset == 0 {
		return body
	}
	return append(rewritten, body[offset:]...)
}

// codexEnvironmentField looks up a field in a JSON object and rejects duplicate
// keys so gjson/serde ambiguities are never treated as rewrite evidence.
func codexEnvironmentField(object gjson.Result, name string) gjson.Result {
	if !object.IsObject() {
		return gjson.Result{}
	}
	var result gjson.Result
	found := false
	object.ForEach(func(key, value gjson.Result) bool {
		if key.Str == name {
			if found {
				result = gjson.Result{}
				return false
			}
			result, found = value, true
		}
		return true
	})
	return result
}

// rewriteCodexEnvironmentText rewrites only a single complete
// <environment_context>...</environment_context> block whose original
// <timezone> and optional <current_date> match createdAt. Operates on unescaped
// text.Str so both literal "<...>" and json.Marshal HTML-escaped "\u003c...\u003e"
// JSON strings (e.g. from WS history replay) are handled identically.
func rewriteCodexEnvironmentText(text gjson.Result, name string, loc *time.Location, createdAt time.Time) string {
	block := strings.TrimSpace(text.Str)
	if !strings.HasPrefix(block, string(codexEnvContextOpen)) ||
		!strings.HasSuffix(block, string(codexEnvContextClose)) ||
		strings.Count(block, string(codexEnvContextOpen)) != 1 ||
		strings.Count(block, string(codexEnvContextClose)) != 1 {
		return text.Raw
	}
	zones := codexEnvTimezonePattern.FindAllStringSubmatch(text.Str, 2)
	dates := codexEnvCurrentDatePattern.FindAllStringSubmatch(text.Str, 2)
	if len(zones) != 1 || len(dates) > 1 ||
		strings.Count(block, "<timezone>") != 1 || strings.Count(block, "</timezone>") != 1 ||
		strings.Count(block, "<current_date>") != len(dates) || strings.Count(block, "</current_date>") != len(dates) {
		return text.Raw
	}
	source, err := codexWireTimezoneLocation(zones[0][1])
	if err != nil {
		return text.Raw
	}
	if len(dates) == 1 && strings.TrimSpace(dates[0][1]) != createdAt.In(source).Format(codexWireTimezoneDateLayout) {
		return text.Raw
	}
	updated := text.Str
	if len(dates) == 1 {
		date := createdAt.In(loc).Format(codexWireTimezoneDateLayout)
		if len(date) != len(codexWireTimezoneDateLayout) {
			return text.Raw
		}
		updated = codexEnvCurrentDatePattern.ReplaceAllString(updated, "<current_date>"+date+"</current_date>")
	}
	updated = codexEnvTimezonePattern.ReplaceAllString(updated, "<timezone>"+name+"</timezone>")
	if updated == text.Str {
		return text.Raw
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(updated); err != nil {
		return text.Raw
	}
	return strings.TrimSuffix(buf.String(), "\n")
}

// codexWireTimezoneProxyTagFor returns a stable SHA-256 proxy tag for the given
// proxyID and proxy URL (never storing plaintext credentials). Returns "" when
// proxyID is set but proxyURL is missing or invalid (fail-closed).
func codexWireTimezoneProxyTagFor(proxyID *int64, rawProxyURL string) string {
	if proxyID == nil {
		return "none"
	}
	trimmed, _, err := proxyurl.Parse(rawProxyURL)
	if err != nil || trimmed == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(trimmed))
	return "proxy:" + strconv.FormatInt(*proxyID, 10) + "|" + hex.EncodeToString(sum[:])
}

// codexWireTimezoneProxyTag computes the proxy identity tag from an account's
// bound proxy. Returns "" if account has ProxyID != nil without a valid loaded
// Proxy URL so stale cached tags can never falsely match.
func codexWireTimezoneProxyTag(account *Account) string {
	if account == nil || account.ProxyID == nil {
		return "none"
	}
	if account.Proxy == nil {
		return ""
	}
	return codexWireTimezoneProxyTagFor(account.ProxyID, account.Proxy.URL())
}

// shouldResolveCodexWireTimezone reports whether the account needs a background
// exit-IP timezone/geo lookup.
func shouldResolveCodexWireTimezone(account *Account, now time.Time) bool {
	if !codexWireTimezoneEnabled(account) {
		return false
	}
	return shouldResolveCodexWireTimezoneForProxyTag(account, codexWireTimezoneProxyTag(account), now)
}

func shouldResolveCodexWireTimezoneForProxyTag(account *Account, proxyTag string, now time.Time) bool {
	if !codexWireTimezoneEnabled(account) {
		return false
	}
	if strings.TrimSpace(account.GetExtraString(codexWireTimezoneExtraKey)) != "" {
		return false
	}
	if strings.TrimSpace(account.GetExtraString(codexWireTimezoneResolvedExtraKey)) == "" {
		return true
	}
	if account.Extra == nil {
		return true
	}
	if _, ok := account.Extra[codexWireLocationCountryExtraKey]; !ok {
		return true
	}
	if proxyTag == "" || account.GetExtraString(codexWireTimezoneResolvedProxyExtraKey) != proxyTag {
		return true
	}
	resolvedAt, err := time.Parse(time.RFC3339, strings.TrimSpace(account.GetExtraString(codexWireTimezoneResolvedAtExtraKey)))
	if err != nil {
		return true
	}
	return now.Sub(resolvedAt) >= codexWireTimezoneResolveTTL
}

// codexWireTimezoneExtraUpdates builds the extra map persisted after a
// successful exit lookup. Location keys are written unconditionally (including
// empty strings when omitted upstream) so all fields stay atomic with the
// resolved timezone and proxy tag.
func codexWireTimezoneExtraUpdates(proxyTag string, exit codexWireExit, now time.Time) map[string]any {
	if proxyTag == "" {
		return nil
	}
	timezone := strings.TrimSpace(exit.timezone)
	if _, err := codexWireTimezoneLocation(timezone); err != nil {
		return nil
	}
	return map[string]any{
		codexWireTimezoneResolvedExtraKey:      timezone,
		codexWireTimezoneResolvedAtExtraKey:    now.UTC().Format(time.RFC3339),
		codexWireTimezoneResolvedIPExtraKey:    strings.TrimSpace(exit.ip),
		codexWireTimezoneResolvedProxyExtraKey: proxyTag,
		codexWireLocationCityExtraKey:          strings.TrimSpace(exit.city),
		codexWireLocationRegionExtraKey:        strings.TrimSpace(exit.region),
		codexWireLocationCountryExtraKey:       strings.TrimSpace(exit.country),
	}
}
