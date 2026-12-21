package service

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func newCompatChatTestOAuthAccount(id int64, chatGPTAccountID string) *Account {
	return &Account{
		ID:          id,
		Name:        "openai-oauth-" + strconv.FormatInt(id, 10),
		Platform:    PlatformOpenAI,
		Type:        AccountTypeOAuth,
		Status:      StatusActive,
		Schedulable: true,
		Concurrency: 1,
		Credentials: map[string]any{
			"access_token":       "oauth-token-" + strconv.FormatInt(id, 10),
			"chatgpt_account_id": chatGPTAccountID,
		},
	}
}

func stopBeforeResponseParsingHTTPResponse() *http.Response {
	return &http.Response{
		StatusCode: http.StatusBadRequest,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(bytes.NewReader([]byte(`{"error":{"type":"invalid_request_error","message":"stop before response parsing"}}`))),
	}
}

func TestCompatChatCodexSessionStore_TTLExpiryAndMaxEntriesCap(t *testing.T) {
	now := time.UnixMilli(1770000000000).UTC()
	store := newCompatChatCodexSessionStore(time.Hour, 3)
	store.now = func() time.Time { return now }

	s1, t1 := store.getOrCreate("k1")
	require.Equal(t, now, t1)
	require.Equal(t, 1, store.len())

	// Hit before TTL keeps the same session and slides expiry forward.
	now = now.Add(30 * time.Minute)
	s1Again, _ := store.getOrCreate("k1")
	require.Equal(t, s1.SessionID, s1Again.SessionID)
	require.Equal(t, s1.ContextWindowID, s1Again.ContextWindowID)

	// Fill up to cap=3 and insert a 4th key -> oldest entry is evicted.
	s2, _ := store.getOrCreate("k2")
	_, _ = store.getOrCreate("k3")
	require.Equal(t, 3, store.len())

	// Touch k2 so k1 becomes the least recently used.
	now = now.Add(time.Minute)
	s2Renewed, _ := store.getOrCreate("k2")
	require.Equal(t, s2.SessionID, s2Renewed.SessionID)

	_, _ = store.getOrCreate("k4")
	require.Equal(t, 3, store.len(), "store must stay bounded at maxEntries")

	// k1 was evicted, so asking for k1 mints a fresh session.
	s1Reminted, _ := store.getOrCreate("k1")
	require.NotEqual(t, s1.SessionID, s1Reminted.SessionID)
	require.Equal(t, 3, store.len())

	// Advance past 1h TTL -> k1 expires and mints a fresh UUIDv7 session.
	now = now.Add(time.Hour + time.Second)
	s1Expired, _ := store.getOrCreate("k1")
	require.NotEqual(t, s1Reminted.SessionID, s1Expired.SessionID)
	ts, ok := codexUUIDv7TimestampMs(s1Expired.SessionID)
	require.True(t, ok)
	require.Equal(t, now.UnixMilli(), ts)
}

func TestCompatChatCodexSessionStore_ConcurrentSameKeySharesOneSession(t *testing.T) {
	store := newCompatChatCodexSessionStore(time.Hour, 100)
	const workers = 16
	results := make([]string, workers)
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := range workers {
		go func(idx int) {
			defer wg.Done()
			session, _ := store.getOrCreate("shared-conversation")
			results[idx] = session.SessionID
		}(i)
	}
	wg.Wait()

	for i := 1; i < workers; i++ {
		require.Equal(t, results[0], results[i])
	}
}

func TestCompatChatUUIDv7TimestampMatchesTurnStartedAtAndNeverFutureDated(t *testing.T) {
	beforeMs := time.Now().UnixMilli()
	store := newCompatChatCodexSessionStore(time.Hour, 100)
	account := newCompatChatTestOAuthAccount(501, "chatgpt-uuidv7-test")
	c := newOutboundUAGinContext(http.MethodPost, "/v1/chat/completions", "curl/8.5.0")
	c.Set("api_key", &APIKey{ID: 77})

	synth := synthesizeCompatChatCodexIdentityWithStore(
		store,
		c,
		account,
		"pck-time-check",
		false,
		nil,
		map[string]any{},
	)
	afterMs := time.Now().UnixMilli()
	require.NotNil(t, synth)

	for _, id := range []string{synth.SessionID, synth.ThreadID, synth.ContextWindowID, synth.TurnID} {
		parsed, err := uuid.Parse(id)
		require.NoError(t, err)
		require.Equal(t, uuid.Version(7), parsed.Version())
		require.Equal(t, uuid.RFC4122, parsed.Variant())
		ts, ok := codexUUIDv7TimestampMs(id)
		require.True(t, ok)
		require.GreaterOrEqual(t, ts, beforeMs)
		require.LessOrEqual(t, ts, afterMs, "UUIDv7 timestamp must never be future-dated")
	}

	turnTs, ok := codexUUIDv7TimestampMs(synth.TurnID)
	require.True(t, ok)
	require.Equal(t, synth.TurnStartedAtUnixMs, turnTs, "turn_id timestamp must exactly match turn_started_at_unix_ms")

	installParsed, err := uuid.Parse(synth.InstallationID)
	require.NoError(t, err)
	require.Equal(t, uuid.Version(4), installParsed.Version(), "installation_id must be stable UUIDv4")
}

func TestForwardAsChatCompletions_SynthesizesCoherentCodexSessionAcrossTurnsAndIsolatesChats(t *testing.T) {
	gin.SetMode(gin.TestMode)

	upstream := &httpUpstreamRecorder{responses: []*http.Response{
		stopBeforeResponseParsingHTTPResponse(),
		stopBeforeResponseParsingHTTPResponse(),
		stopBeforeResponseParsingHTTPResponse(),
		stopBeforeResponseParsingHTTPResponse(),
		stopBeforeResponseParsingHTTPResponse(),
	}}
	svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
	accountA := newCompatChatTestOAuthAccount(601, "chatgpt-compat-acct-a")
	accountB := newCompatChatTestOAuthAccount(602, "chatgpt-compat-acct-b")

	chat1Turn1 := []byte(`{"model":"gpt-5.4","messages":[{"role":"system","content":"be concise"},{"role":"user","content":"topic alpha unique 91a2"}],"stream":false}`)
	chat1Turn2 := []byte(`{"model":"gpt-5.4","messages":[{"role":"system","content":"be concise"},{"role":"user","content":"topic alpha unique 91a2"},{"role":"assistant","content":"sure"},{"role":"user","content":"follow up"}],"stream":false}`)
	chat2Turn1 := []byte(`{"model":"gpt-5.4","messages":[{"role":"system","content":"be concise"},{"role":"user","content":"topic beta unique 91a2"}],"stream":false}`)

	send := func(account *Account, apiKeyID int64, body []byte) http.Header {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
		c.Request.Header.Set("Content-Type", "application/json")
		c.Request.Header.Set("User-Agent", "OpenAI/Python 1.99.0")
		c.Set("api_key", &APIKey{ID: apiKeyID})

		beforeInbound := c.Request.Header.Clone()
		_, err := svc.ForwardAsChatCompletions(context.Background(), c, account, body, "", "gpt-5.4")
		require.Error(t, err)
		// Inbound caller headers must never be mutated.
		require.Equal(t, beforeInbound, c.Request.Header)
		return c.Request.Header
	}

	send(accountA, 11, chat1Turn1) // index 0: acct A, key 11, chat 1 turn 1
	send(accountA, 11, chat1Turn2) // index 1: acct A, key 11, chat 1 turn 2
	send(accountA, 11, chat2Turn1) // index 2: acct A, key 11, chat 2 turn 1
	send(accountA, 12, chat1Turn1) // index 3: acct A, key 12, chat 1 turn 1 (other API key)
	send(accountB, 11, chat1Turn1) // index 4: acct B, key 11, chat 1 turn 1 (failover account)

	require.Len(t, upstream.requests, 5)

	parseMeta := func(idx int) (http.Header, []byte, map[string]any) {
		h := upstream.requests[idx].Header
		b := upstream.bodies[idx]
		rawMeta := h.Get(openAIWSTurnMetadataHeader)
		require.NotEmpty(t, rawMeta)
		meta, err := decodeCodexTurnMetadata(rawMeta)
		require.NoError(t, err)
		return h, b, meta
	}

	h0, b0, m0 := parseMeta(0)
	h1, b1, m1 := parseMeta(1)
	h2, _, _ := parseMeta(2)
	h3, _, _ := parseMeta(3)
	h4, _, _ := parseMeta(4)

	// Verify coherent outbound headers and body client_metadata on Turn 1.
	// Synthesized compat chat identity sends session_id (underscore) only and
	// does not inject redundant session-id / thread-id / conversation_id headers.
	sess0 := h0.Get("session_id")
	require.NotEmpty(t, sess0)
	require.Empty(t, h0.Get("session-id"))
	require.Empty(t, h0.Get("thread-id"))
	require.Empty(t, h0.Get("conversation_id"))
	require.Equal(t, sess0, h0.Get("x-client-request-id"))
	require.Equal(t, sess0+":0", h0.Get("x-codex-window-id"))
	require.Equal(t, sess0, gjson.GetBytes(b0, "prompt_cache_key").String())
	require.Equal(t, sess0, gjson.GetBytes(b0, "client_metadata.session_id").String())
	require.Equal(t, sess0, gjson.GetBytes(b0, "client_metadata.thread_id").String())
	require.Equal(t, sess0+":0", gjson.GetBytes(b0, "client_metadata.x-codex-window-id").String())
	require.Equal(t, h0.Get("x-codex-installation-id"), gjson.GetBytes(b0, "client_metadata.x-codex-installation-id").String())
	require.Equal(t, h0.Get(openAIWSTurnMetadataHeader), gjson.GetBytes(b0, "client_metadata."+openAIWSTurnMetadataHeader).String())
	require.Equal(t, CodexCanonicalUserAgent(), h0.Get("User-Agent"))

	// Minimal turn-metadata: must include required identity/timing fields and NEVER fabricate sandbox/thread_source.
	require.Equal(t, "turn", m0["request_kind"])
	require.Equal(t, h0.Get("x-codex-installation-id"), m0["installation_id"])
	require.Equal(t, sess0, m0["session_id"])
	require.Equal(t, sess0, m0["thread_id"])
	require.Equal(t, sess0+":0", m0["window_id"])
	require.NotEmpty(t, m0["context_window_id"])
	require.NotContains(t, m0, "sandbox")
	require.NotContains(t, m0, "sandbox_mode")
	require.NotContains(t, m0, "thread_source")
	turn0ID, _ := m0["turn_id"].(string)
	turn0Num, ok := m0["turn_started_at_unix_ms"].(json.Number)
	require.True(t, ok)
	turn0Started, err := turn0Num.Int64()
	require.NoError(t, err)
	turn0Ts, ok := codexUUIDv7TimestampMs(turn0ID)
	require.True(t, ok)
	require.Equal(t, turn0Started, turn0Ts)
	require.LessOrEqual(t, turn0Ts, time.Now().UnixMilli())
	require.Equal(t, turn0ID, gjson.GetBytes(b0, "client_metadata.turn_id").String())

	// Multi-turn in the same conversation reuses session/thread/context_window/installation, mints fresh turn_id.
	require.Equal(t, sess0, h1.Get("session_id"))
	require.Equal(t, sess0, h1.Get("x-client-request-id"))
	require.Empty(t, h1.Get("session-id"))
	require.Empty(t, h1.Get("thread-id"))
	require.Empty(t, h1.Get("conversation_id"))
	require.Equal(t, h0.Get("x-codex-installation-id"), h1.Get("x-codex-installation-id"))
	require.Equal(t, m0["context_window_id"], m1["context_window_id"])
	require.Equal(t, sess0, gjson.GetBytes(b1, "prompt_cache_key").String())
	require.NotEqual(t, m0["turn_id"], m1["turn_id"], "each turn must mint a fresh turn_id")

	// Unrelated chat on same account + API key gets a distinct session but shares stable account installation_id.
	require.NotEqual(t, sess0, h2.Get("session_id"), "unrelated chats must never collapse into one session")
	require.Equal(t, h0.Get("x-codex-installation-id"), h2.Get("x-codex-installation-id"))

	// Different API key gets a distinct session.
	require.NotEqual(t, sess0, h3.Get("session_id"))

	// Failover to another OAuth account gets a distinct session and distinct account-level installation_id.
	require.NotEqual(t, sess0, h4.Get("session_id"))
	require.NotEqual(t, h0.Get("x-codex-installation-id"), h4.Get("x-codex-installation-id"))
}

func TestForwardAsChatCompletions_PreservesGenuineCodexSessionHeaders(t *testing.T) {
	gin.SetMode(gin.TestMode)

	const (
		clientSessionID = "01950000-0000-7000-8000-000000000101"
		clientThreadID  = "01950000-0000-7000-8000-000000000101"
		clientTurnID    = "01950000-0000-7000-8000-000000000102"
		clientInstallID = "349d3a26-cdff-471f-a694-f899c11f124a"
		clientWindowID  = clientThreadID + ":0"
		clientTurnMeta  = `{"installation_id":"349d3a26-cdff-471f-a694-f899c11f124a","session_id":"01950000-0000-7000-8000-000000000101","thread_id":"01950000-0000-7000-8000-000000000101","turn_id":"01950000-0000-7000-8000-000000000102","window_id":"01950000-0000-7000-8000-000000000101:0","request_kind":"turn","thread_source":"user","sandbox":"workspace-write"}`
	)

	body := []byte(`{"model":"gpt-5.4","input":[{"role":"user","content":[{"type":"input_text","text":"cursor responses shape"}]}],"prompt_cache_key":"` + clientSessionID + `","client_metadata":{"session_id":"` + clientSessionID + `","thread_id":"` + clientThreadID + `","turn_id":"` + clientTurnID + `","x-codex-window-id":"` + clientWindowID + `","x-codex-installation-id":"` + clientInstallID + `","x-codex-turn-metadata":` + strconv.Quote(clientTurnMeta) + `},"stream":false}`)

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Request.Header.Set("session-id", clientSessionID)
	c.Request.Header.Set("thread-id", clientThreadID)
	c.Request.Header.Set("x-client-request-id", clientThreadID)
	c.Request.Header.Set("x-codex-window-id", clientWindowID)
	c.Request.Header.Set("x-codex-installation-id", clientInstallID)
	c.Request.Header.Set(openAIWSTurnMetadataHeader, clientTurnMeta)
	c.Set("api_key", &APIKey{ID: 88})

	upstream := &httpUpstreamRecorder{resp: stopBeforeResponseParsingHTTPResponse()}
	svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
	account := newCompatChatTestOAuthAccount(603, "chatgpt-genuine-codex")

	_, err := svc.ForwardAsChatCompletions(context.Background(), c, account, body, clientSessionID, "gpt-5.4")
	require.Error(t, err)
	require.NotNil(t, upstream.lastReq)

	// Genuine Codex headers must be preserved (scoped by account namespace, NOT replaced by synthesis).
	expectedSession := scopeCodexAccountIdentityValue(account, 88, "session", clientSessionID)
	expectedThread := scopeCodexAccountIdentityValue(account, 88, "thread", clientThreadID)
	expectedInstall := scopeCodexAccountIdentityValue(account, 88, "installation", clientInstallID)
	require.Equal(t, expectedSession, upstream.lastReq.Header.Get("session-id"))
	require.Equal(t, expectedThread, upstream.lastReq.Header.Get("thread-id"))
	require.Equal(t, expectedInstall, upstream.lastReq.Header.Get("x-codex-installation-id"))
	require.Equal(t, expectedSession, gjson.GetBytes(upstream.lastBody, "prompt_cache_key").String())

	// Client's original non-identity turn-metadata fields (sandbox, thread_source) must remain intact.
	outMeta, err := decodeCodexTurnMetadata(upstream.lastReq.Header.Get(openAIWSTurnMetadataHeader))
	require.NoError(t, err)
	require.Equal(t, "workspace-write", outMeta["sandbox"])
	require.Equal(t, "user", outMeta["thread_source"])
	require.Equal(t, expectedSession, outMeta["session_id"])
}

func TestForwardAsChatCompletions_ResponsesShapeWithoutCodexHeadersGetsSynthesizedIdentity(t *testing.T) {
	gin.SetMode(gin.TestMode)

	body := []byte(`{"model":"gpt-5.4","instructions":"you are helpful","input":[{"role":"user","content":[{"type":"input_text","text":"responses shape no headers 7c31"}]}],"stream":false}`)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set("api_key", &APIKey{ID: 89})

	upstream := &httpUpstreamRecorder{resp: stopBeforeResponseParsingHTTPResponse()}
	svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
	account := newCompatChatTestOAuthAccount(604, "chatgpt-resp-shape-no-hdr")

	_, err := svc.ForwardAsChatCompletions(context.Background(), c, account, body, "", "gpt-5.4")
	require.Error(t, err)
	require.NotNil(t, upstream.lastReq)

	sess := upstream.lastReq.Header.Get("session_id")
	require.NotEmpty(t, sess)
	parsed, err := uuid.Parse(sess)
	require.NoError(t, err)
	require.Equal(t, uuid.Version(7), parsed.Version())
	require.Empty(t, upstream.lastReq.Header.Get("session-id"))
	require.Empty(t, upstream.lastReq.Header.Get("thread-id"))
	require.Empty(t, upstream.lastReq.Header.Get("conversation_id"))
	require.Equal(t, sess, upstream.lastReq.Header.Get("x-client-request-id"))
	require.Equal(t, sess+":0", upstream.lastReq.Header.Get("x-codex-window-id"))
	require.Equal(t, sess, gjson.GetBytes(upstream.lastBody, "prompt_cache_key").String())
	require.NotEmpty(t, upstream.lastReq.Header.Get(openAIWSTurnMetadataHeader))
}

func TestCompatChatCodexSessionStore_HashesHugeClientKeysToFixedLength(t *testing.T) {
	store := newCompatChatCodexSessionStore(time.Hour, 100)
	account := newCompatChatTestOAuthAccount(605, "chatgpt-huge-key-test")
	c := newOutboundUAGinContext(http.MethodPost, "/v1/chat/completions", "curl/8.5.0")
	c.Set("api_key", &APIKey{ID: 91})

	hugeBase := strings.Repeat("a", 1<<20) // 1 MiB
	hugePCK1 := hugeBase + "1"
	hugePCK2 := hugeBase + "2"

	s1 := synthesizeCompatChatCodexIdentityWithStore(store, c, account, hugePCK1, false, nil, map[string]any{})
	s1Repeat := synthesizeCompatChatCodexIdentityWithStore(store, c, account, hugePCK1, false, nil, map[string]any{})
	s2 := synthesizeCompatChatCodexIdentityWithStore(store, c, account, hugePCK2, false, nil, map[string]any{})

	require.NotNil(t, s1)
	require.NotNil(t, s1Repeat)
	require.NotNil(t, s2)
	require.Equal(t, s1.SessionID, s1Repeat.SessionID, "identical huge prompt_cache_key must reuse session")
	require.NotEqual(t, s1.SessionID, s2.SessionID, "distinct huge prompt_cache_key values must not collide")

	// Also exercise huge previous_response_id and huge header values.
	sResp := synthesizeCompatChatCodexIdentityWithStore(store, c, account, "", false, nil, map[string]any{
		"previous_response_id": "resp_" + hugeBase,
	})
	require.NotNil(t, sResp)

	cHdr := newOutboundUAGinContext(http.MethodPost, "/v1/chat/completions", "curl/8.5.0")
	cHdr.Request.Header.Set("session_id", hugeBase)
	cHdr.Set("api_key", &APIKey{ID: 91})
	sHdr := synthesizeCompatChatCodexIdentityWithStore(store, cHdr, account, "", false, nil, map[string]any{})
	require.NotNil(t, sHdr)

	store.mu.Lock()
	defer store.mu.Unlock()
	require.Equal(t, 4, len(store.entries))
	for storedKey, elem := range store.entries {
		node, ok := elem.Value.(*compatChatCodexSessionNode)
		require.True(t, ok)
		require.Len(t, storedKey, 64, "stored map key must be fixed-length SHA-256 hex")
		require.Len(t, node.key, 64, "stored LRU node key must be fixed-length SHA-256 hex")
	}
}
