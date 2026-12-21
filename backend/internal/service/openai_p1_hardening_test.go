package service

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	coderws "github.com/coder/websocket"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

type wsPassthroughRecordingDialer struct {
	mu          sync.Mutex
	lastCtx     context.Context
	lastHeaders http.Header
	conn        openAIWSClientConn
}

func (d *wsPassthroughRecordingDialer) Dial(ctx context.Context, _ string, headers http.Header, _ string) (openAIWSClientConn, int, http.Header, error) {
	d.mu.Lock()
	d.lastCtx = ctx
	d.lastHeaders = cloneHeader(headers)
	d.mu.Unlock()
	return d.conn, http.StatusSwitchingProtocols, http.Header{"x-request-id": {"req_ws_pt"}}, nil
}

type wsPassthroughRecordingConn struct {
	mu      sync.Mutex
	written [][]byte
	events  [][]byte
	readIdx int
	gate    chan struct{}
}

func (c *wsPassthroughRecordingConn) WriteJSON(_ context.Context, value any) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return c.WriteFrame(context.Background(), coderws.MessageText, raw)
}

func (c *wsPassthroughRecordingConn) ReadMessage(ctx context.Context) ([]byte, error) {
	_, payload, err := c.ReadFrame(ctx)
	return payload, err
}

func (c *wsPassthroughRecordingConn) Ping(context.Context) error { return nil }
func (c *wsPassthroughRecordingConn) Close() error               { return nil }

func (c *wsPassthroughRecordingConn) WriteFrame(_ context.Context, _ coderws.MessageType, payload []byte) error {
	copied := append([]byte(nil), payload...)
	c.mu.Lock()
	c.written = append(c.written, copied)
	c.mu.Unlock()
	select {
	case c.gate <- struct{}{}:
	default:
	}
	return nil
}

func (c *wsPassthroughRecordingConn) ReadFrame(ctx context.Context) (coderws.MessageType, []byte, error) {
	c.mu.Lock()
	idx := c.readIdx
	if idx >= len(c.events) {
		c.mu.Unlock()
		<-ctx.Done()
		return coderws.MessageText, nil, ctx.Err()
	}
	// Gate each turn's terminal event behind its corresponding client write so multi-turn
	// frames are written cleanly in order.
	needGate := idx == 0 || gjson.GetBytes(c.events[idx-1], "type").String() == "response.completed"
	c.mu.Unlock()
	if needGate {
		select {
		case <-c.gate:
		case <-ctx.Done():
			return coderws.MessageText, nil, ctx.Err()
		}
	}
	c.mu.Lock()
	payload := c.events[c.readIdx]
	c.readIdx++
	c.mu.Unlock()
	return coderws.MessageText, payload, nil
}

func runWSPassthroughFingerprintTest(
	t *testing.T,
	account *Account,
	staleIDs *codexFingerprintIDs,
	frames [][]byte,
) (http.Header, context.Context, [][]byte) {
	t.Helper()
	gin.SetMode(gin.TestMode)

	events := make([][]byte, 0, len(frames))
	for i := range frames {
		events = append(events, []byte(`{"type":"response.completed","response":{"id":"resp_pt_`+string(rune('1'+i))+`","model":"gpt-5.4","usage":{"input_tokens":10,"output_tokens":5}}}`))
	}
	upstreamConn := &wsPassthroughRecordingConn{
		events: events,
		gate:   make(chan struct{}, len(frames)+1),
	}
	dialer := &wsPassthroughRecordingDialer{conn: upstreamConn}

	cfg := &config.Config{}
	cfg.Gateway.OpenAIWS.Enabled = true
	cfg.Gateway.OpenAIWS.OAuthEnabled = true
	cfg.Gateway.OpenAIWS.ResponsesWebsocketsV2 = true
	cfg.Gateway.OpenAIWS.ModeRouterV2Enabled = true
	cfg.Gateway.OpenAIWS.IngressModeDefault = OpenAIWSIngressModePassthrough
	cfg.Gateway.OpenAIWS.DialTimeoutSeconds = 3
	cfg.Gateway.OpenAIWS.ReadTimeoutSeconds = 3
	cfg.Gateway.OpenAIWS.WriteTimeoutSeconds = 3

	svc := &OpenAIGatewayService{
		cfg:                       cfg,
		httpUpstream:              &httpUpstreamRecorder{},
		cache:                     &stubGatewayCache{},
		openaiWSResolver:          NewOpenAIWSProtocolResolver(cfg),
		toolCorrector:             NewCodexToolCorrector(),
		openaiWSPassthroughDialer: dialer,
	}

	wsServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := coderws.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()

		ginCtx, _ := gin.CreateTestContext(httptest.NewRecorder())
		ginCtx.Request = r.Clone(r.Context())
		if staleIDs != nil {
			stageCodexFingerprintIDs(ginCtx, staleIDs)
		}
		readCtx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		_, firstMsg, readErr := conn.Read(readCtx)
		cancel()
		if readErr != nil {
			return
		}
		_ = svc.ProxyResponsesWebSocketFromClient(r.Context(), ginCtx, conn, account, "oauth-token", firstMsg, nil)
	}))
	defer wsServer.Close()

	reqHeaders := http.Header{}
	reqHeaders.Set("User-Agent", "codex_cli_rs/0.177.3 (Linux)")
	reqHeaders.Set("originator", "codex_cli_rs")
	reqHeaders.Set("session-id", "client-ws-session-1")
	reqHeaders.Set("x-codex-turn-metadata", `{"installation_id":"client-inst","session_id":"client-ws-session-1","thread_id":"client-thread","turn_id":"client-turn","window_id":"client-thread:0","sandbox":"seatbelt"}`)

	dialCtx, cancelDial := context.WithTimeout(context.Background(), 3*time.Second)
	clientConn, _, err := coderws.Dial(dialCtx, "ws"+strings.TrimPrefix(wsServer.URL, "http"), &coderws.DialOptions{
		HTTPHeader: reqHeaders,
	})
	cancelDial()
	require.NoError(t, err)
	defer func() { _ = clientConn.CloseNow() }()

	for _, frame := range frames {
		writeCtx, cancelWrite := context.WithTimeout(context.Background(), 3*time.Second)
		require.NoError(t, clientConn.Write(writeCtx, coderws.MessageText, frame))
		cancelWrite()

		readCtx, cancelRead := context.WithTimeout(context.Background(), 3*time.Second)
		_, msg, readErr := clientConn.Read(readCtx)
		cancelRead()
		require.NoError(t, readErr)
		require.Equal(t, "response.completed", gjson.GetBytes(msg, "type").String())
	}
	_ = clientConn.Close(coderws.StatusNormalClosure, "done")

	dialer.mu.Lock()
	gotHeaders := cloneHeader(dialer.lastHeaders)
	gotCtx := dialer.lastCtx
	dialer.mu.Unlock()

	upstreamConn.mu.Lock()
	written := append([][]byte(nil), upstreamConn.written...)
	upstreamConn.mu.Unlock()
	return gotHeaders, gotCtx, written
}

func TestOpenAIWSV2Passthrough_AppliesCodexFingerprintModeAcrossTurnsAndDialAccountID(t *testing.T) {
	account := newTestOAuthAccount(4501, map[string]any{
		codexFingerprintModeExtraKey:                "session",
		"openai_oauth_responses_websockets_v2_mode": OpenAIWSIngressModePassthrough,
	})
	account.Name = "oauth-ws-pt-fp"
	account.Status = StatusActive
	account.Schedulable = true
	account.Concurrency = 1
	account.Credentials = map[string]any{
		"access_token":       "oauth-token",
		"chatgpt_account_id": "chatgpt-ws-pt",
	}

	frame1 := []byte(`{"type":"response.create","model":"gpt-5.4","prompt_cache_key":"body-sess-1","client_metadata":{"session_id":"body-sess-1","x-codex-turn-metadata":"{\"installation_id\":\"body-inst\",\"session_id\":\"body-sess-1\",\"thread_id\":\"body-thread\",\"turn_id\":\"body-turn-1\",\"window_id\":\"body-thread:0\",\"sandbox\":\"seatbelt\"}"},"input":"turn 1"}`)
	frame2 := []byte(`{"type":"response.create","model":"gpt-5.4","prompt_cache_key":"body-sess-1","client_metadata":{"session_id":"body-sess-1","x-codex-turn-metadata":"{\"installation_id\":\"body-inst\",\"session_id\":\"body-sess-1\",\"thread_id\":\"body-thread\",\"turn_id\":\"body-turn-2\",\"window_id\":\"body-thread:0\",\"sandbox\":\"seatbelt\"}"},"input":"turn 2"}`)

	gotHeaders, gotDialCtx, written := runWSPassthroughFingerprintTest(t, account, nil, [][]byte{frame1, frame2})
	require.Equal(t, account.ID, openAIWSDialAccountIDFromContext(gotDialCtx), "WS v2 passthrough dial ctx must carry accountID for TLS session isolation")
	require.Len(t, written, 2)

	seed, ok := codexFingerprintSeed(account.Extra)
	require.True(t, ok)
	wantInstall := resolveConvergedInstallationID(account, seed)
	wantSession := resolveConvergedSessionID(seed)
	wantThread := resolveConvergedThreadID(seed, "client-ws-session-1")

	// Handshake headers converged.
	require.Equal(t, wantInstall, gotHeaders.Get("x-codex-installation-id"))
	require.Equal(t, wantSession, gotHeaders.Get("session_id"))
	require.Equal(t, wantSession, gotHeaders.Get("session-id"))
	require.Empty(t, gotHeaders.Get("thread-id"), "must not inject thread-id when client did not send it")
	require.Equal(t, wantThread, gotHeaders.Get("x-client-request-id"))
	require.Equal(t, wantThread+":0", gotHeaders.Get("x-codex-window-id"))

	// Turn 1 body matches handshake headers (including exact turn_id & timestamp).
	require.Equal(t, wantSession, gjson.GetBytes(written[0], "prompt_cache_key").String())
	require.Equal(t, wantInstall, gjson.GetBytes(written[0], "client_metadata.x-codex-installation-id").String())
	require.Equal(t, wantSession, gjson.GetBytes(written[0], "client_metadata.session_id").String())
	require.Equal(t, wantThread, gjson.GetBytes(written[0], "client_metadata.thread_id").String())
	require.Equal(t, wantThread+":0", gjson.GetBytes(written[0], "client_metadata.x-codex-window-id").String())

	headerTurnMeta := gotHeaders.Get("x-codex-turn-metadata")
	turn1BodyMeta := gjson.GetBytes(written[0], "client_metadata.x-codex-turn-metadata").String()
	headerTurnID := gjson.Get(headerTurnMeta, "turn_id").String()
	turn1TurnID := gjson.Get(turn1BodyMeta, "turn_id").String()
	headerTurnStarted := gjson.Get(headerTurnMeta, "turn_started_at_unix_ms").Int()
	turn1TurnStarted := gjson.Get(turn1BodyMeta, "turn_started_at_unix_ms").Int()
	require.NotEmpty(t, headerTurnID)
	require.Greater(t, headerTurnStarted, int64(0))
	require.Equal(t, headerTurnID, turn1TurnID)
	require.Equal(t, headerTurnStarted, turn1TurnStarted)
	require.Equal(t, "seatbelt", gjson.Get(turn1BodyMeta, "sandbox").String())

	// Turn 2 body converges to same install/session/thread with a fresh turn_id.
	require.Equal(t, wantInstall, gjson.GetBytes(written[1], "client_metadata.x-codex-installation-id").String())
	require.Equal(t, wantSession, gjson.GetBytes(written[1], "client_metadata.session_id").String())
	require.Equal(t, wantThread, gjson.GetBytes(written[1], "client_metadata.thread_id").String())
	turn2BodyMeta := gjson.GetBytes(written[1], "client_metadata.x-codex-turn-metadata").String()
	turn2TurnID := gjson.Get(turn2BodyMeta, "turn_id").String()
	require.NotEmpty(t, turn2TurnID)
	require.NotEqual(t, turn1TurnID, turn2TurnID)
}

func TestOpenAIWSV2Passthrough_OffModeClearsStaleFingerprintAndPreservesPassthrough(t *testing.T) {
	staleAccount := newTestOAuthAccount(4502, map[string]any{codexFingerprintModeExtraKey: "session"})
	staleIDs := resolveCodexFingerprintIDs(staleAccount, "client-ws-session-1", codexFingerprintSession)
	require.NotNil(t, staleIDs)

	account := &Account{
		ID:          4503,
		Name:        "oauth-ws-pt-off",
		Platform:    PlatformOpenAI,
		Type:        AccountTypeOAuth,
		Status:      StatusActive,
		Schedulable: true,
		Concurrency: 1,
		Credentials: map[string]any{
			"access_token":       "oauth-token",
			"chatgpt_account_id": "chatgpt-ws-pt-off",
		},
		Extra: map[string]any{
			codexFingerprintModeExtraKey:                "off",
			"openai_oauth_responses_websockets_v2_mode": OpenAIWSIngressModePassthrough,
		},
	}

	frame1 := []byte(`{"type":"response.create","model":"gpt-5.4","prompt_cache_key":"body-sess-off","client_metadata":{"session_id":"body-sess-off"},"input":"hi"}`)
	gotHeaders, _, written := runWSPassthroughFingerprintTest(t, account, staleIDs, [][]byte{frame1})
	require.Len(t, written, 1)

	// In off mode, stale fingerprint IDs from a prior account are cleared, no
	// fingerprint convergence IDs are injected, and normal account-scoped
	// passthrough values for prompt_cache_key / client_metadata.session_id /
	// session-id remain intact.
	expectedBodySession := scopeCodexAccountIdentityValue(account, 0, "session", "body-sess-off")
	expectedHeaderSession := scopeCodexAccountIdentityValue(account, 0, "session", "client-ws-session-1")
	require.Empty(t, gotHeaders.Get("x-codex-installation-id"), "off mode must clear stale staged fingerprint IDs")
	require.Empty(t, gotHeaders.Get("x-codex-window-id"))
	require.NotEqual(t, staleIDs.sessionID, gotHeaders.Get("session_id"))
	require.Equal(t, expectedHeaderSession, gotHeaders.Get("session-id"))
	require.Equal(t, expectedBodySession, gjson.GetBytes(written[0], "prompt_cache_key").String())
	require.Equal(t, expectedBodySession, gjson.GetBytes(written[0], "client_metadata.session_id").String())
	require.False(t, gjson.GetBytes(written[0], "client_metadata.x-codex-installation-id").Exists())
}

func TestForwardAsAnthropic_HonorsAccountCodexClientProfileAndGeoRewrites(t *testing.T) {
	gin.SetMode(gin.TestMode)

	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusBadRequest,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{"error":{"type":"invalid_request_error","message":"stop"}}`)),
	}}
	svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
	account := &Account{
		ID:          4601,
		Name:        "oauth-msg-profile",
		Platform:    PlatformOpenAI,
		Type:        AccountTypeOAuth,
		Status:      StatusActive,
		Schedulable: true,
		Concurrency: 1,
		Credentials: map[string]any{
			"access_token":       "oauth-token",
			"chatgpt_account_id": "chatgpt-msg-profile",
		},
		Extra: map[string]any{
			CodexClientProfileExtraKey: map[string]any{
				"client":         "desktop",
				"platform":       "macos",
				"versionMode":    "fixed",
				"codexVersion":   "0.165.0",
				"desktopVersion": "26.101.2000",
			},
			codexWireTimezoneResolvedExtraKey:   "America/Los_Angeles",
			codexWireTimezoneResolvedAtExtraKey: time.Now().UTC().Format(time.RFC3339),
			codexWireLocationCityExtraKey:       "San Jose",
			codexWireLocationRegionExtraKey:     "California",
			codexWireLocationCountryExtraKey:    "US",
		},
	}
	account.Extra[codexWireTimezoneResolvedProxyExtraKey] = codexWireTimezoneProxyTag(account)

	body := []byte(`{
		"model":"claude-sonnet-4-5",
		"max_tokens":1024,
		"stream":true,
		"tools":[{"type":"web_search_20250305","name":"web_search","user_location":{"type":"approximate","city":"Shanghai","region":"Shanghai","country":"CN","timezone":"Asia/Shanghai"}}],
		"messages":[{"role":"user","content":"hello"}]
	}`)

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Request.Header.Set("User-Agent", "claude-cli/2.1.0 (external, cli)")

	_, err := svc.ForwardAsAnthropic(context.Background(), c, account, body, "sess-msg-1", "gpt-5.4")
	require.Error(t, err)
	require.NotNil(t, upstream.lastReq)

	wantUA, wantOriginator, wantVersion := CodexClientIdentityForAccount(account, account)
	require.Equal(t, wantUA, upstream.lastReq.Header.Get("User-Agent"), "/v1/messages -> Codex OAuth must honor per-account codex_client_profile")
	require.Equal(t, wantOriginator, upstream.lastReq.Header.Get("Originator"))
	require.Equal(t, wantVersion, upstream.lastReq.Header.Get("Version"))
	require.NotContains(t, upstream.lastReq.Header.Get("User-Agent"), "claude-cli")

	// Verify upstream.lastBody directly from ForwardAsAnthropic: AnthropicToResponses
	// preserves web_search user_location and rewriteCodexWebSearchUserLocationForRoute
	// rewrites it to the active proxy exit geo/timezone without leaking client geo.
	require.Equal(t, "web_search", gjson.GetBytes(upstream.lastBody, "tools.0.type").String())
	require.Equal(t, "America/Los_Angeles", gjson.GetBytes(upstream.lastBody, "tools.0.user_location.timezone").String())
	require.Equal(t, "San Jose", gjson.GetBytes(upstream.lastBody, "tools.0.user_location.city").String())
	require.Equal(t, "California", gjson.GetBytes(upstream.lastBody, "tools.0.user_location.region").String())
	require.Equal(t, "US", gjson.GetBytes(upstream.lastBody, "tools.0.user_location.country").String())
	require.NotContains(t, string(upstream.lastBody), "Asia/Shanghai")
	require.NotContains(t, string(upstream.lastBody), "Shanghai")
}

func TestBuildUpstreamRequest_CompatMessagesBridgeEnforcesIdentityWithoutLeakingCallerUA(t *testing.T) {
	gin.SetMode(gin.TestMode)

	body := []byte(`{"model":"gpt-5.5","prompt_cache_key":"anthropic-metadata-session-1","input":[{"type":"message","role":"developer","content":[{"type":"input_text","text":"` + openAICompatClaudeCodeTodoGuardMarker + `"}]},{"type":"message","role":"user","content":"hello"}]}`)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(body))
	c.Request.Header.Set("User-Agent", "claude-cli/2.1.0 (external, cli)")
	c.Request.Header.Set("OpenAI-Beta", "responses=experimental")

	svc := &OpenAIGatewayService{}
	account := &Account{
		ID:          4602,
		Platform:    PlatformOpenAI,
		Type:        AccountTypeOAuth,
		Credentials: map[string]any{"chatgpt_account_id": "chatgpt-acc"},
		Extra: map[string]any{
			CodexClientProfileExtraKey: map[string]any{
				"client":       "cli",
				"platform":     "linux",
				"versionMode":  "fixed",
				"codexVersion": "0.168.0",
			},
		},
	}

	req, err := svc.buildUpstreamRequest(c.Request.Context(), c, account, body, "token", true, "anthropic-metadata-session-1", false)
	require.NoError(t, err)

	wantUA, wantOriginator, wantVersion := CodexClientIdentityForAccount(account, account)
	require.Equal(t, wantOriginator, req.Header.Get("originator"), "compatMessagesBridge must keep originator set for Codex OAuth")
	require.Equal(t, wantUA, req.Header.Get("User-Agent"), "compatMessagesBridge must never leak raw caller User-Agent")
	require.Equal(t, wantVersion, req.Header.Get("Version"))
	require.Empty(t, req.Header.Get("OpenAI-Beta"))
	require.Empty(t, req.Header.Get("Conversation_Id"))
}

func TestFetchCodexModelsManifest_OAuthAlignsVersionAndQueryWithAccountProfileUA(t *testing.T) {
	var gotUA, gotVersion, gotOriginator, gotClientVersion string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotUA = r.Header.Get("User-Agent")
		gotVersion = r.Header.Get("Version")
		gotOriginator = r.Header.Get("Originator")
		gotClientVersion = r.URL.Query().Get("client_version")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"models":[]}`))
	}))
	defer server.Close()

	original := chatgptCodexModelsURL
	chatgptCodexModelsURL = server.URL
	t.Cleanup(func() { chatgptCodexModelsURL = original })

	account := &Account{
		ID:       4603,
		Platform: PlatformOpenAI,
		Type:     AccountTypeOAuth,
		Credentials: map[string]any{
			"access_token":       "test-access-token",
			"chatgpt_account_id": "acc-profile-ver",
		},
		Extra: map[string]any{
			CodexClientProfileExtraKey: map[string]any{
				"client":       "cli",
				"platform":     "linux",
				"versionMode":  "fixed",
				"codexVersion": "0.165.0-alpha.2",
			},
		},
	}

	s := &OpenAIGatewayService{}
	_, err := s.FetchCodexModelsManifest(context.Background(), account, "0.144.0", "")
	require.NoError(t, err)

	wantUA, wantOriginator, wantVersion := CodexClientIdentityForAccount(account, account)
	require.Equal(t, wantUA, gotUA)
	require.Equal(t, wantOriginator, gotOriginator)
	require.Equal(t, wantVersion, gotVersion)
	require.Equal(t, "0.165.0-alpha.2", gotVersion)
	require.Equal(t, "0.165.0", gotClientVersion, "query client_version must align with outbound User-Agent whole version")
}

func TestChatCompletionsAndProxyFailoverRoute_PreservesAndRewritesUserLocation(t *testing.T) {
	t.Run("ChatCompletionsToResponses preserves tools and web_search_options user_location", func(t *testing.T) {
		req1 := &apicompat.ChatCompletionsRequest{
			Model: "gpt-5.4",
			Messages: []apicompat.ChatMessage{
				{Role: "user", Content: json.RawMessage(`"latest news"`)},
			},
			Tools: []apicompat.ChatTool{
				{
					Type:         "web_search",
					UserLocation: json.RawMessage(`{"type":"approximate","city":"Shanghai","country":"CN","timezone":"Asia/Shanghai"}`),
				},
			},
		}
		resp1, err := apicompat.ChatCompletionsToResponses(req1)
		require.NoError(t, err)
		require.Len(t, resp1.Tools, 1)
		require.Equal(t, "web_search", resp1.Tools[0].Type)
		require.JSONEq(t, `{"type":"approximate","city":"Shanghai","country":"CN","timezone":"Asia/Shanghai"}`, string(resp1.Tools[0].UserLocation))

		req2 := &apicompat.ChatCompletionsRequest{
			Model: "gpt-5.4",
			Messages: []apicompat.ChatMessage{
				{Role: "user", Content: json.RawMessage(`"latest weather"`)},
			},
			WebSearchOptions: json.RawMessage(`{"search_context_size":"medium","user_location":{"type":"approximate","approximate":{"city":"Beijing","region":"Beijing","country":"CN","timezone":"Asia/Shanghai"}}}`),
		}
		resp2, err := apicompat.ChatCompletionsToResponses(req2)
		require.NoError(t, err)
		require.Len(t, resp2.Tools, 1)
		require.Equal(t, "web_search", resp2.Tools[0].Type)
		require.JSONEq(t, `{"type":"approximate","city":"Beijing","region":"Beijing","country":"CN","timezone":"Asia/Shanghai"}`, string(resp2.Tools[0].UserLocation))
	})

	t.Run("rewriteOpenAICodexRequestBodyForRoute re-aligns user_location on backup proxy route even after zstd compression", func(t *testing.T) {
		primaryID := int64(46041)
		primary := &Proxy{ID: primaryID, Protocol: "socks5h", Host: "sanjose-primary-4604.internal", Port: 1080}
		backup := &Proxy{ID: 46042, Protocol: "socks5h", Host: "tokyo-backup-4604.internal", Port: 1080}
		account := &Account{
			ID:       4604,
			Platform: PlatformOpenAI,
			Type:     AccountTypeOAuth,
			ProxyID:  &primaryID,
			Proxy:    primary,
			Extra: map[string]any{
				codexWireTimezoneResolvedExtraKey:   "America/Los_Angeles",
				codexWireTimezoneResolvedAtExtraKey: time.Now().UTC().Format(time.RFC3339),
				codexWireLocationCityExtraKey:       "San Jose",
				codexWireLocationRegionExtraKey:     "California",
				codexWireLocationCountryExtraKey:    "US",
			},
		}
		account.Extra[codexWireTimezoneResolvedProxyExtraKey] = codexWireTimezoneProxyTag(account)
		backupRoute := openAIProxyRoute{
			PrimaryProxyID: primary.ID,
			EffectiveID:    backup.ID,
			EffectiveProxy: backup,
			ProxyURL:       backup.URL(),
			IsFailover:     true,
		}
		backupTag := codexWireTimezoneProxyTag(backupRoute.accountView(account))
		setCodexWireProxyGeoCache(backupTag, codexWireExit{
			ip:       "203.0.113.88",
			timezone: "Asia/Tokyo",
			city:     "Tokyo",
			region:   "Tokyo",
			country:  "JP",
		})
		raw := []byte(`{"model":"gpt-5.4","tools":[{"type":"web_search","user_location":{"type":"approximate","city":"San Jose","region":"California","country":"US","timezone":"America/Los_Angeles"}}],"input":[]}`)
		req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "https://chatgpt.com/backend-api/codex/responses", bytes.NewReader(raw))
		require.NoError(t, err)

		// Snapshot uncompressed body before attempt 0, then simulate zstd mutation in place.
		snapshot := snapshotUncompressedOpenAICodexBody(req, account)
		require.Equal(t, raw, snapshot)
		req.Header.Set("Content-Encoding", "zstd")
		req.Body = io.NopCloser(bytes.NewReader([]byte("not-valid-json-zstd-bytes")))

		rewrittenReq := rewriteOpenAICodexRequestBodyForRoute(req, account, backupRoute, snapshot)
		gotBody, err := io.ReadAll(rewrittenReq.Body)
		require.NoError(t, err)
		require.Empty(t, rewrittenReq.Header.Get("Content-Encoding"), "rebuilt retry request must clear stale Content-Encoding")
		require.Equal(t, int64(len(gotBody)), rewrittenReq.ContentLength)
		require.Equal(t, "Asia/Tokyo", gjson.GetBytes(gotBody, "tools.0.user_location.timezone").String())
		require.Equal(t, "Tokyo", gjson.GetBytes(gotBody, "tools.0.user_location.city").String())
		require.Equal(t, "JP", gjson.GetBytes(gotBody, "tools.0.user_location.country").String())

		// Verify WS ingress env target re-projection works even after metadata strip AND
		// real json.Marshal history replay (which HTML-escapes "<" / ">" as \u003c / \u003e
		// and shifts input[] indices while keeping prepended messages untouched).
		wsRaw := []byte(`{"type":"response.create","input":[{"type":"message","role":"user","internal_chat_message_metadata_passthrough":{"create_time":1735689600,"content_item_kinds":["environments.environment_context"]},"content":[{"type":"input_text","text":"<environment_context>\n  <timezone>America/Los_Angeles</timezone>\n  <current_date>2024-12-31</current_date>\n</environment_context>"}]}]}`)
		targets := extractCodexEnvironmentTargets(wsRaw)
		require.Len(t, targets, 1)
		stripped, err := sjson.DeleteBytes(wsRaw, "input.0.internal_chat_message_metadata_passthrough")
		require.NoError(t, err)
		var strippedItem map[string]any
		require.NoError(t, json.Unmarshal([]byte(gjson.GetBytes(stripped, "input.0").Raw), &strippedItem))
		replayedWithHistory, err := json.Marshal(map[string]any{
			"type": "response.create",
			"input": []any{
				map[string]any{
					"type": "message",
					"role": "user",
					"content": []any{
						map[string]any{"type": "input_text", "text": "<environment_context>\n  <timezone>UTC</timezone>\n  <current_date>2020-01-01</current_date>\n</environment_context>"},
					},
				},
				map[string]any{
					"type": "message",
					"role": "assistant",
					"content": []any{
						map[string]any{"type": "output_text", "text": "ack"},
					},
				},
				strippedItem,
			},
		})
		require.NoError(t, err)
		require.Contains(t, string(replayedWithHistory), `\u003ctimezone\u003e`, "test must exercise real json.Marshal HTML escaping")
		reprojected := rewriteCodexEnvironmentTargetsForRoute(account, backupRoute, replayedWithHistory, targets)
		require.Contains(t, gjson.GetBytes(reprojected, "input.0.content.0.text").String(), "<timezone>UTC</timezone>", "unverified prepended history item must remain untouched")
		require.Contains(t, gjson.GetBytes(reprojected, "input.2.content.0.text").String(), "<timezone>Asia/Tokyo</timezone>")
		require.Contains(t, gjson.GetBytes(reprojected, "input.2.content.0.text").String(), "<current_date>2025-01-01</current_date>")
	})
}
