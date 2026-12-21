package service

import (
	"container/list"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

const (
	compatChatCodexSessionTTL        = time.Hour
	compatChatCodexSessionMaxEntries = 10000
)

type compatChatCodexSession struct {
	SessionID       string
	ContextWindowID string
	ExpiresAt       time.Time
}

type compatChatCodexSessionNode struct {
	key     string
	session compatChatCodexSession
}

// compatChatCodexSessionStore maintains bounded, sliding-TTL Codex session
// identities for /chat/completions clients hitting OpenAI OAuth / Codex
// accounts. It uses an LRU list ordered by recency so expired and oldest
// entries are evicted in O(1) without background goroutines.
type compatChatCodexSessionStore struct {
	mu         sync.Mutex
	ttl        time.Duration
	maxEntries int
	now        func() time.Time
	entries    map[string]*list.Element
	order      *list.List
}

func newCompatChatCodexSessionStore(ttl time.Duration, maxEntries int) *compatChatCodexSessionStore {
	if ttl <= 0 {
		ttl = compatChatCodexSessionTTL
	}
	if maxEntries <= 0 {
		maxEntries = compatChatCodexSessionMaxEntries
	}
	return &compatChatCodexSessionStore{
		ttl:        ttl,
		maxEntries: maxEntries,
		now:        time.Now,
		entries:    make(map[string]*list.Element),
		order:      list.New(),
	}
}

var defaultCompatChatCodexSessionStore = newCompatChatCodexSessionStore(
	compatChatCodexSessionTTL,
	compatChatCodexSessionMaxEntries,
)

func (s *compatChatCodexSessionStore) currentTime() time.Time {
	if s != nil && s.now != nil {
		return s.now()
	}
	return time.Now()
}

func (s *compatChatCodexSessionStore) len() int {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.entries)
}

func (s *compatChatCodexSessionStore) getOrCreate(key string) (compatChatCodexSession, time.Time) {
	now := s.currentTime()
	nowMs := now.UnixMilli()
	if s == nil || key == "" {
		return compatChatCodexSession{
			SessionID:       newCodexUUIDv7At(nowMs),
			ContextWindowID: newCodexUUIDv7At(nowMs),
			ExpiresAt:       now.Add(compatChatCodexSessionTTL),
		}, now
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if elem, ok := s.entries[key]; ok {
		node, ok := elem.Value.(*compatChatCodexSessionNode)
		if !ok || (!node.session.ExpiresAt.IsZero() && now.After(node.session.ExpiresAt)) {
			s.order.Remove(elem)
			delete(s.entries, key)
		} else {
			node.session.ExpiresAt = now.Add(s.ttl)
			s.order.MoveToFront(elem)
			return node.session, now
		}
	}

	s.evictExpiredLocked(now)
	for s.maxEntries > 0 && len(s.entries) >= s.maxEntries {
		oldest := s.order.Back()
		if oldest == nil {
			break
		}
		s.order.Remove(oldest)
		if node, ok := oldest.Value.(*compatChatCodexSessionNode); ok {
			delete(s.entries, node.key)
		}
	}

	session := compatChatCodexSession{
		SessionID:       newCodexUUIDv7At(nowMs),
		ContextWindowID: newCodexUUIDv7At(nowMs),
		ExpiresAt:       now.Add(s.ttl),
	}
	elem := s.order.PushFront(&compatChatCodexSessionNode{
		key:     key,
		session: session,
	})
	s.entries[key] = elem
	return session, now
}

func (s *compatChatCodexSessionStore) evictExpiredLocked(now time.Time) {
	for {
		back := s.order.Back()
		if back == nil {
			return
		}
		node, ok := back.Value.(*compatChatCodexSessionNode)
		if !ok {
			s.order.Remove(back)
			continue
		}
		if node.session.ExpiresAt.IsZero() || !now.After(node.session.ExpiresAt) {
			return
		}
		s.order.Remove(back)
		delete(s.entries, node.key)
	}
}

// newCodexUUIDv7At mints an RFC 9562 UUIDv7 whose 48-bit big-endian millisecond
// timestamp equals unixMs exactly, guaranteeing turn_id aligns with
// turn_started_at_unix_ms and is never future-dated.
func newCodexUUIDv7At(unixMs int64) string {
	if unixMs < 0 {
		unixMs = 0
	}
	var b [16]byte
	if _, err := rand.Read(b[6:]); err != nil {
		fallback := uuid.New()
		copy(b[6:], fallback[6:])
	}
	ms := uint64(unixMs)
	b[0] = byte(ms >> 40)
	b[1] = byte(ms >> 32)
	b[2] = byte(ms >> 24)
	b[3] = byte(ms >> 16)
	b[4] = byte(ms >> 8)
	b[5] = byte(ms)
	b[6] = (b[6] & 0x0f) | 0x70 // version 7
	b[8] = (b[8] & 0x3f) | 0x80 // RFC 4122/9562 variant
	u, _ := uuid.FromBytes(b[:])
	return u.String()
}

// codexUUIDv7TimestampMs extracts the 48-bit millisecond timestamp from a UUIDv7 string.
func codexUUIDv7TimestampMs(raw string) (int64, bool) {
	parsed, err := uuid.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.Version() != 7 {
		return 0, false
	}
	ms := int64(binary.BigEndian.Uint16(parsed[0:2]))<<32 | int64(binary.BigEndian.Uint32(parsed[2:6]))
	return ms, true
}

type compatChatCodexIdentity struct {
	InstallationID      string
	SessionID           string
	ThreadID            string
	TurnID              string
	WindowID            string
	ContextWindowID     string
	TurnStartedAtUnixMs int64
	TurnMetadata        string
}

func inboundRequestHeaders(c *gin.Context) http.Header {
	if c == nil || c.Request == nil {
		return nil
	}
	return c.Request.Header
}

// hasGenuineCodexSessionIdentity reports whether the incoming request already
// carries genuine Codex client session headers or client_metadata (for example
// Cursor sending a Responses-shaped request with real Codex headers). When true,
// /chat/completions preserves that identity instead of overwriting it.
func hasGenuineCodexSessionIdentity(headers http.Header, reqBody map[string]any) bool {
	if headers != nil {
		for _, key := range []string{
			"session-id",
			"thread-id",
			"x-codex-window-id",
			openAIWSTurnMetadataHeader,
			"x-codex-installation-id",
		} {
			if strings.TrimSpace(headers.Get(key)) != "" {
				return true
			}
		}
	}
	if reqBody != nil {
		if cm, ok := reqBody["client_metadata"].(map[string]any); ok && len(cm) > 0 {
			for _, key := range []string{
				"session_id",
				"thread_id",
				"x-codex-window-id",
				openAIWSTurnMetadataHeader,
			} {
				if v, ok := cm[key].(string); ok && strings.TrimSpace(v) != "" {
					return true
				}
			}
		}
	}
	return false
}

// preserveGenuineCodexSessionHeaders carries forward hyphenated Codex session
// headers that openaiAllowedHeaders does not copy in buildUpstreamRequest,
// scoped with the same account namespace used for x-codex-turn-metadata and
// body client_metadata.
func preserveGenuineCodexSessionHeaders(outbound http.Header, inbound http.Header, account *Account, apiKeyID int64) {
	if outbound == nil || inbound == nil {
		return
	}
	for _, field := range []struct {
		header string
		kind   string
	}{
		{header: "session-id", kind: "session"},
		{header: "thread-id", kind: "thread"},
		{header: "x-client-request-id", kind: "request"},
	} {
		if strings.TrimSpace(outbound.Get(field.header)) != "" {
			continue
		}
		if raw := strings.TrimSpace(inbound.Get(field.header)); raw != "" {
			outbound.Set(field.header, scopeCodexAccountIdentityValue(account, apiKeyID, field.kind, raw))
		}
	}
}

func resolveCompatChatInstallationID(c *gin.Context, account *Account) string {
	source := codexAccountIdentitySource(c, account)
	if source == nil {
		source = account
	}
	if source == nil {
		return ""
	}
	seed, _ := codexFingerprintSeed(source.Extra)
	if seed == "" {
		seed = codexAccountIdentityNamespace(source)
	}
	if seed == "" {
		seed = "id:" + strconv.FormatInt(source.ID, 10)
	}
	return resolveConvergedInstallationID(source, seed)
}

func chatReqHasConversationAnchor(chatReq *apicompat.ChatCompletionsRequest) bool {
	if chatReq == nil {
		return false
	}
	for _, msg := range chatReq.Messages {
		role := strings.ToLower(strings.TrimSpace(msg.Role))
		if (role == "user" || role == "system" || role == "developer") && len(msg.Content) > 0 {
			return true
		}
	}
	return false
}

func deriveChatMessagesConversationDiscriminator(messages []apicompat.ChatMessage) string {
	if len(messages) == 0 {
		return ""
	}
	var parts []string
	firstUserCaptured := false
	for _, msg := range messages {
		role := strings.ToLower(strings.TrimSpace(msg.Role))
		switch role {
		case "system", "developer":
			if norm := strings.TrimSpace(normalizeCompatSeedJSON(msg.Content)); norm != "" {
				parts = append(parts, role+"="+norm)
			}
		case "user":
			if !firstUserCaptured {
				if norm := strings.TrimSpace(normalizeCompatSeedJSON(msg.Content)); norm != "" {
					parts = append(parts, "first_user="+norm)
					firstUserCaptured = true
				}
			}
		}
	}
	if len(parts) == 0 {
		return ""
	}
	sum := sha256.Sum256([]byte("compat-chat-conv:v1:" + strings.Join(parts, "\x00")))
	return "chat:" + hex.EncodeToString(sum[:16])
}

func deriveResponsesBodyConversationDiscriminator(reqBody map[string]any) string {
	if reqBody == nil {
		return ""
	}
	var parts []string
	if instructions, ok := reqBody["instructions"].(string); ok {
		if trimmed := strings.TrimSpace(instructions); trimmed != "" {
			parts = append(parts, "instructions="+trimmed)
		}
	}
	switch input := reqBody["input"].(type) {
	case string:
		if trimmed := strings.TrimSpace(input); trimmed != "" {
			parts = append(parts, "first_user="+trimmed)
		}
	case []any:
		firstUserCaptured := false
		for _, item := range input {
			obj, ok := item.(map[string]any)
			if !ok {
				continue
			}
			role := strings.ToLower(strings.TrimSpace(compatChatStringValue(obj["role"])))
			switch role {
			case "system", "developer":
				if raw, err := json.Marshal(obj["content"]); err == nil {
					if norm := strings.TrimSpace(normalizeCompatSeedJSON(raw)); norm != "" {
						parts = append(parts, role+"="+norm)
					}
				}
			case "user":
				if !firstUserCaptured {
					if raw, err := json.Marshal(obj["content"]); err == nil {
						if norm := strings.TrimSpace(normalizeCompatSeedJSON(raw)); norm != "" {
							parts = append(parts, "first_user="+norm)
							firstUserCaptured = true
						}
					}
				}
			}
		}
	}
	if len(parts) == 0 {
		return ""
	}
	sum := sha256.Sum256([]byte("compat-resp-conv:v1:" + strings.Join(parts, "\x00")))
	return "resp_input:" + hex.EncodeToString(sum[:16])
}

func compatChatStringValue(v any) string {
	s, _ := v.(string)
	return s
}

func hashCompatChatDiscriminator(prefix string, parts ...string) string {
	h := sha256.New()
	_, _ = h.Write([]byte("compat-chat-disc:v1:"))
	_, _ = h.Write([]byte(prefix))
	for _, part := range parts {
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(part))
	}
	return prefix + ":" + hex.EncodeToString(h.Sum(nil)[:16])
}

func deriveCompatChatConversationDiscriminator(
	promptCacheKey string,
	promptCacheAutoInjected bool,
	chatReq *apicompat.ChatCompletionsRequest,
	reqBody map[string]any,
	inbound http.Header,
) string {
	trimmedPCK := strings.TrimSpace(promptCacheKey)
	if trimmedPCK != "" && (!promptCacheAutoInjected || chatReqHasConversationAnchor(chatReq)) {
		return hashCompatChatDiscriminator("pck", trimmedPCK)
	}
	if reqBody != nil {
		if respID := strings.TrimSpace(compatChatStringValue(reqBody["previous_response_id"])); strings.HasPrefix(respID, "resp_") {
			return hashCompatChatDiscriminator("resp", respID)
		}
	}
	if chatReq != nil {
		if disc := deriveChatMessagesConversationDiscriminator(chatReq.Messages); disc != "" {
			return disc
		}
	}
	if disc := deriveResponsesBodyConversationDiscriminator(reqBody); disc != "" {
		return disc
	}
	if inbound != nil {
		for _, key := range []string{"session_id", "conversation_id"} {
			if val := strings.TrimSpace(inbound.Get(key)); val != "" {
				return hashCompatChatDiscriminator("hdr", key, val)
			}
		}
	}
	return ""
}

func compatChatConversationStoreKey(c *gin.Context, account *Account, discriminator string) string {
	discriminator = strings.TrimSpace(discriminator)
	if account == nil || discriminator == "" {
		return ""
	}
	source := codexAccountIdentitySource(c, account)
	namespace := codexAccountIdentityNamespace(source)
	if namespace == "" {
		namespace = "id:" + strconv.FormatInt(account.ID, 10)
	}
	apiKeyID := int64(0)
	if c != nil {
		apiKeyID = getAPIKeyIDFromContext(c)
	}
	// Hash the full tuple to a fixed-size 64-byte hex key so arbitrarily large
	// client-supplied prompt_cache_key / header values can never pin unbounded
	// memory inside the bounded-count LRU map.
	h := sha256.New()
	_, _ = h.Write([]byte("compat-chat-session-key:v1:"))
	_, _ = h.Write([]byte(namespace))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(strconv.FormatInt(apiKeyID, 10)))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(discriminator))
	return hex.EncodeToString(h.Sum(nil))
}

func synthesizeCompatChatCodexIdentity(
	c *gin.Context,
	account *Account,
	promptCacheKey string,
	promptCacheAutoInjected bool,
	chatReq *apicompat.ChatCompletionsRequest,
	reqBody map[string]any,
) *compatChatCodexIdentity {
	return synthesizeCompatChatCodexIdentityWithStore(
		defaultCompatChatCodexSessionStore,
		c,
		account,
		promptCacheKey,
		promptCacheAutoInjected,
		chatReq,
		reqBody,
	)
}

func synthesizeCompatChatCodexIdentityWithStore(
	store *compatChatCodexSessionStore,
	c *gin.Context,
	account *Account,
	promptCacheKey string,
	promptCacheAutoInjected bool,
	chatReq *apicompat.ChatCompletionsRequest,
	reqBody map[string]any,
) *compatChatCodexIdentity {
	if account == nil || !account.UsesOpenAICodexProtocol() {
		return nil
	}
	if store == nil {
		store = defaultCompatChatCodexSessionStore
	}
	discriminator := deriveCompatChatConversationDiscriminator(
		promptCacheKey,
		promptCacheAutoInjected,
		chatReq,
		reqBody,
		inboundRequestHeaders(c),
	)
	storeKey := compatChatConversationStoreKey(c, account, discriminator)
	session, now := store.getOrCreate(storeKey)

	turnStartedAtUnixMs := now.UnixMilli()
	turnID := newCodexUUIDv7At(turnStartedAtUnixMs)
	windowID := session.SessionID + ":0"
	installationID := resolveCompatChatInstallationID(c, account)

	// Only emit minimal identity and turn timing fields. Never fabricate
	// environment facts such as sandbox, sandbox_mode, or thread_source.
	turnMetaMap := map[string]any{
		"session_id":              session.SessionID,
		"thread_id":               session.SessionID,
		"turn_id":                 turnID,
		"window_id":               windowID,
		"window_number":           0,
		"context_window_id":       session.ContextWindowID,
		"request_kind":            "turn",
		"turn_started_at_unix_ms": turnStartedAtUnixMs,
	}
	if installationID != "" {
		turnMetaMap["installation_id"] = installationID
	}
	rawTurnMeta, err := marshalCodexTurnMetadata(turnMetaMap)
	if err != nil {
		return nil
	}

	return &compatChatCodexIdentity{
		InstallationID:      installationID,
		SessionID:           session.SessionID,
		ThreadID:            session.SessionID,
		TurnID:              turnID,
		WindowID:            windowID,
		ContextWindowID:     session.ContextWindowID,
		TurnStartedAtUnixMs: turnStartedAtUnixMs,
		TurnMetadata:        string(rawTurnMeta),
	}
}

func applyCompatChatCodexBodyIdentity(reqBody map[string]any, identity *compatChatCodexIdentity) {
	if reqBody == nil || identity == nil {
		return
	}
	reqBody["prompt_cache_key"] = identity.SessionID
	clientMetadata, _ := reqBody["client_metadata"].(map[string]any)
	if clientMetadata == nil {
		clientMetadata = make(map[string]any, 6)
	}
	if identity.InstallationID != "" {
		clientMetadata["x-codex-installation-id"] = identity.InstallationID
	}
	clientMetadata["session_id"] = identity.SessionID
	clientMetadata["thread_id"] = identity.ThreadID
	clientMetadata["turn_id"] = identity.TurnID
	clientMetadata["x-codex-window-id"] = identity.WindowID
	if identity.TurnMetadata != "" {
		clientMetadata[openAIWSTurnMetadataHeader] = identity.TurnMetadata
	}
	reqBody["client_metadata"] = clientMetadata
}

func applyCompatChatCodexOutboundHeaders(headers http.Header, identity *compatChatCodexIdentity) {
	if headers == nil || identity == nil {
		return
	}
	// Real codex-rs sends session_id (underscore) alongside x-client-request-id /
	// x-codex-window-id; avoid injecting redundant duplicate session headers.
	headers.Set("session_id", identity.SessionID)
	headers.Del("conversation_id")
	headers.Del("session-id")
	headers.Del("thread-id")
	headers.Set("x-client-request-id", identity.ThreadID)
	headers.Set("x-codex-window-id", identity.WindowID)
	if identity.InstallationID != "" {
		headers.Set("x-codex-installation-id", identity.InstallationID)
	}
	if identity.TurnMetadata != "" {
		headers.Set(openAIWSTurnMetadataHeader, identity.TurnMetadata)
	}
}
