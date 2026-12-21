package service

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
	"time"
)

type codexAccountIdentityRepoStub struct {
	AccountRepository
	account *Account
}

func (s *codexAccountIdentityRepoStub) GetByID(_ context.Context, _ int64) (*Account, error) {
	return s.account, nil
}

func TestCodexRequestBodyIdentityNamespaceIsStablePerOAuthAccount(t *testing.T) {
	body := []byte(`{"model":"gpt-5.6-codex","prompt_cache_key":"client-session","client_metadata":{"x-codex-installation-id":"client-installation","session_id":"client-session","thread_id":"client-thread","x-codex-window-id":"client-window","x-codex-turn-metadata":"{\"installation_id\":\"client-installation\",\"session_id\":\"client-session\",\"thread_id\":\"client-thread\",\"turn_id\":\"client-turn\",\"window_id\":\"client-window\"}"}}`)
	account11 := &Account{ID: 11, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Credentials: map[string]any{"chatgpt_account_id": "chatgpt-account-11"}}
	account19 := &Account{ID: 19, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Credentials: map[string]any{"chatgpt_account_id": "chatgpt-account-19"}}

	first, changed, err := applyCodexAccountIdentityClientMetadataRaw(body, account11, 77, "")
	require.NoError(t, err)
	require.True(t, changed)
	firstAgain, changed, err := applyCodexAccountIdentityClientMetadataRaw(body, account11, 77, "")
	require.NoError(t, err)
	require.True(t, changed)
	second, changed, err := applyCodexAccountIdentityClientMetadataRaw(body, account19, 77, "")
	require.NoError(t, err)
	require.True(t, changed)
	require.JSONEq(t, string(first), string(firstAgain))

	paths := []string{
		"prompt_cache_key",
		"client_metadata.x-codex-installation-id",
		"client_metadata.session_id",
		"client_metadata.thread_id",
		"client_metadata.x-codex-window-id",
	}
	for _, path := range paths {
		require.NotEqual(t, gjson.GetBytes(body, path).String(), gjson.GetBytes(first, path).String(), path)
		require.NotEqual(t, gjson.GetBytes(first, path).String(), gjson.GetBytes(second, path).String(), path)
	}
	require.Equal(t, gjson.GetBytes(first, "prompt_cache_key").String(), gjson.GetBytes(first, "client_metadata.session_id").String())

	var embeddedFirst map[string]any
	var embeddedSecond map[string]any
	require.NoError(t, json.Unmarshal([]byte(gjson.GetBytes(first, "client_metadata.x-codex-turn-metadata").String()), &embeddedFirst))
	require.NoError(t, json.Unmarshal([]byte(gjson.GetBytes(second, "client_metadata.x-codex-turn-metadata").String()), &embeddedSecond))
	for _, field := range []string{"installation_id", "session_id", "thread_id", "turn_id", "window_id"} {
		require.NotEqual(t, embeddedFirst[field], embeddedSecond[field], field)
	}
}

func TestCodexAccountIdentityNamespaceUsesStableCredentialSource(t *testing.T) {
	firstRow := &Account{ID: 8, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Credentials: map[string]any{"chatgpt_account_id": "shared-upstream-account"}}
	secondRow := &Account{ID: 19, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Credentials: map[string]any{"chatgpt_account_id": "shared-upstream-account"}}
	require.Equal(t, codexAccountIdentityNamespace(firstRow), codexAccountIdentityNamespace(secondRow))

	firstUser := &Account{ID: 20, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Credentials: map[string]any{"chatgpt_account_id": "team-account", "chatgpt_user_id": "user-1"}}
	sameUser := &Account{ID: 21, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Credentials: map[string]any{"chatgpt_account_id": "team-account", "chatgpt_user_id": "user-1"}}
	secondUser := &Account{ID: 22, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Credentials: map[string]any{"chatgpt_account_id": "team-account", "chatgpt_user_id": "user-2"}}
	require.Equal(t, codexAccountIdentityNamespace(firstUser), codexAccountIdentityNamespace(sameUser))
	require.NotEqual(t, codexAccountIdentityNamespace(firstUser), codexAccountIdentityNamespace(secondUser))

	seed := "11111111-1111-4111-8111-111111111111"
	seeded := &Account{ID: 11, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Extra: map[string]any{codexFingerprintSeedExtraKey: seed}}
	require.Equal(t, "seed:"+seed, codexAccountIdentityNamespace(seeded))

	// Local row IDs repeat across independent deployments, so they are not a
	// safe fallback for upstream identity.
	require.Empty(t, codexAccountIdentityNamespace(&Account{ID: 11, Platform: PlatformOpenAI, Type: AccountTypeOAuth}))

	setupTokenA := &Account{ID: 30, Platform: PlatformOpenAI, Type: AccountTypeSetupToken, Credentials: map[string]any{"access_token": "setup-token-a"}}
	setupTokenADuplicate := &Account{ID: 31, Platform: PlatformOpenAI, Type: AccountTypeSetupToken, Credentials: map[string]any{"access_token": "setup-token-a"}}
	setupTokenB := &Account{ID: 32, Platform: PlatformOpenAI, Type: AccountTypeSetupToken, Credentials: map[string]any{"access_token": "setup-token-b"}}
	setupNamespace := codexAccountIdentityNamespace(setupTokenA)
	require.NotEmpty(t, setupNamespace)
	require.NotContains(t, setupNamespace, "setup-token-a")
	require.Equal(t, setupNamespace, codexAccountIdentityNamespace(setupTokenADuplicate))
	require.NotEqual(t, setupNamespace, codexAccountIdentityNamespace(setupTokenB))
}

func TestCodexAccountIdentitySourceResolvesShadowAndOverwritesFailoverContext(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)

	parentID := int64(11)
	parent := &Account{ID: parentID, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Credentials: map[string]any{
		"chatgpt_account_id": "team-account",
		"chatgpt_user_id":    "user-1",
	}}
	shadow := &Account{ID: 111, ParentAccountID: &parentID, Platform: PlatformOpenAI, Type: AccountTypeOAuth}
	service := &OpenAIGatewayService{accountRepo: &codexAccountIdentityRepoStub{account: parent}}

	resolved, err := service.prepareCodexAccountIdentitySource(context.Background(), c, shadow)
	require.NoError(t, err)
	require.Same(t, parent, resolved)
	require.Same(t, parent, codexAccountIdentitySource(c, shadow))

	req, err := service.buildUpstreamRequest(
		context.Background(), c, shadow,
		[]byte(`{"model":"gpt-5.6-codex","stream":true,"prompt_cache_key":"client-session"}`),
		"token", true, "client-session", true,
	)
	require.NoError(t, err)
	require.Equal(t, isolateOpenAIUpstreamSessionID(0, parent, "client-session"), req.Header.Get("session_id"))

	next := &Account{ID: 19, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Credentials: map[string]any{
		"chatgpt_account_id": "other-account",
		"chatgpt_user_id":    "user-2",
	}}
	resolved, err = service.prepareCodexAccountIdentitySource(context.Background(), c, next)
	require.NoError(t, err)
	require.Same(t, next, resolved)
	require.Same(t, next, codexAccountIdentitySource(c, shadow))
}

func TestBuildOpenAIWSHeadersNamespacesCodexIdentityByOAuthAccount(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodGet, "/v1/responses", nil)
	c.Set("api_key_id", int64(77))
	c.Request.Header.Set("x-codex-installation-id", "client-installation")
	c.Request.Header.Set("thread-id", "client-thread")
	c.Request.Header.Set("x-codex-window-id", "client-window")
	c.Request.Header.Set("x-client-request-id", "client-request")

	account11 := &Account{ID: 11, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Credentials: map[string]any{"chatgpt_account_id": "chatgpt-account-11"}}
	account19 := &Account{ID: 19, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Credentials: map[string]any{"chatgpt_account_id": "chatgpt-account-19"}}
	service := &OpenAIGatewayService{}
	build := func(account *Account) http.Header {
		headers, _, err := service.buildOpenAIWSHeaders(
			context.Background(), c, account, "token",
			OpenAIWSProtocolDecision{Transport: OpenAIUpstreamTransportResponsesWebsocketV2},
			true, "", "", "client-session", "", "",
		)
		require.NoError(t, err)
		return headers
	}

	first := build(account11)
	firstAgain := build(account11)
	second := build(account19)
	for _, header := range []string{"session_id", "x-codex-installation-id", "thread-id", "x-codex-window-id", "x-client-request-id"} {
		require.NotEmpty(t, first.Get(header), header)
		require.Equal(t, first.Get(header), firstAgain.Get(header), header)
		require.NotEqual(t, first.Get(header), second.Get(header), header)
	}

	httpRequest, err := service.buildUpstreamRequest(
		context.Background(), c, account11,
		[]byte(`{"model":"gpt-5.6-codex","stream":true,"prompt_cache_key":"client-session"}`),
		"token", true, "client-session", true,
	)
	require.NoError(t, err)
	require.Equal(t, httpRequest.Header.Get("session_id"), first.Get("session_id"), "HTTP and WS must derive the same identity from the raw client key")
}

func TestBuildUpstreamRequestNamespacesCodexIdentityByOAuthAccount(t *testing.T) {
	gin.SetMode(gin.TestMode)
	svc := &OpenAIGatewayService{}
	body := []byte(`{"model":"gpt-5.6-codex","stream":true,"prompt_cache_key":"client-session"}`)

	build := func(accountID int64, chatgptAccountID string) http.Header {
		t.Helper()
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(body))
		c.Set("api_key", &APIKey{ID: 77})
		c.Request.Header.Set("User-Agent", "codex_cli_rs/0.144.0")
		c.Request.Header.Set("x-codex-installation-id", "client-installation")
		c.Request.Header.Set("x-codex-window-id", "client-window")
		c.Request.Header.Set("session-id", "client-session")
		c.Request.Header.Set("thread-id", "client-thread")
		c.Request.Header.Set("x-client-request-id", "client-request")
		c.Request.Header.Set("x-codex-turn-metadata", `{"installation_id":"client-installation","session_id":"client-session","thread_id":"client-thread","turn_id":"client-turn","window_id":"client-window"}`)

		account := &Account{
			ID:       accountID,
			Platform: PlatformOpenAI,
			Type:     AccountTypeOAuth,
			Credentials: map[string]any{
				"chatgpt_account_id": chatgptAccountID,
			},
		}
		req, err := svc.buildUpstreamRequest(
			context.Background(), c, account, body, "oauth-token", true, "client-session", true,
		)
		require.NoError(t, err)
		return req.Header
	}

	first := build(11, "chatgpt-account-11")
	firstAgain := build(11, "chatgpt-account-11")
	second := build(19, "chatgpt-account-19")

	identityHeaders := []string{
		"x-codex-installation-id",
		"x-codex-window-id",
		"session-id",
		"session_id",
		"conversation_id",
		"thread-id",
		"x-client-request-id",
		"x-codex-turn-metadata",
	}
	checked := 0
	for _, header := range identityHeaders {
		if first.Get(header) == "" && second.Get(header) == "" {
			continue
		}
		checked++
		require.NotEmpty(t, first.Get(header), header)
		require.Equal(t, first.Get(header), firstAgain.Get(header), "same account must retain stable identity: %s", header)
		require.NotEqual(t, first.Get(header), second.Get(header), "account failover must rotate upstream identity: %s", header)
	}
	require.GreaterOrEqual(t, checked, 5, "test must exercise the real outbound identity surface")
}

// An ephemeral Codex fork, such as thread/sample, names itself in
// client_metadata.session_id but keeps its parent's session-id header and
// prompt_cache_key. Upstream, the fork must keep the parent's cache key.
func TestCodexForkKeepsParentPromptCacheKeyUpstream(t *testing.T) {
	for _, passthrough := range []bool{false, true} {
		t.Run(map[bool]string{false: "transformed", true: "passthrough"}[passthrough], func(t *testing.T) {
			gin.SetMode(gin.TestMode)
			forward := func(promptCacheKey, bodySessionID string) (http.Header, []byte) {
				t.Helper()
				c, _ := gin.CreateTestContext(httptest.NewRecorder())
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(nil))
				c.Request.Header.Set("User-Agent", "codex_cli_rs/0.167.0")
				c.Request.Header.Set("originator", "codex_cli_rs")
				c.Request.Header.Set("session-id", "parent-session")
				body := []byte(`{"model":"gpt-5.6-sol","stream":false,"input":[{"type":"message","role":"user","content":"hi"}]}`)
				body, err := sjson.SetBytes(body, "prompt_cache_key", promptCacheKey)
				require.NoError(t, err)
				body, err = sjson.SetBytes(body, "client_metadata.session_id", bodySessionID)
				require.NoError(t, err)

				upstream := &httpUpstreamRecorder{resp: &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "x-request-id": []string{"rid"}},
					Body:       io.NopCloser(strings.NewReader("data: [DONE]\n\n")),
				}}
				svc := &OpenAIGatewayService{
					cfg:           &config.Config{},
					httpUpstream:  upstream,
					toolCorrector: NewCodexToolCorrector(),
				}
				account := newTestOAuthAccount(4501, map[string]any{"openai_oauth_passthrough": passthrough})
				account.Status = StatusActive
				account.Schedulable = true
				account.Concurrency = 1
				account.Credentials = map[string]any{"access_token": "oauth-token", "chatgpt_account_id": "chatgpt-acc"}

				_, err = svc.Forward(context.Background(), c, account, body)
				require.NoError(t, err)
				require.NotNil(t, upstream.lastReq)
				return upstream.lastReq.Header, upstream.lastBody
			}

			parentHeader, parentBody := forward("parent-session", "parent-session")
			parentKey := gjson.GetBytes(parentBody, "prompt_cache_key").String()
			require.NotEqual(t, "parent-session", parentKey, "the key is account-scoped")
			require.Equal(t, gjson.GetBytes(parentBody, "client_metadata.session_id").String(), parentKey)

			forkHeader, forkBody := forward("parent-session", "fork-session")
			require.Equal(t, parentKey, gjson.GetBytes(forkBody, "prompt_cache_key").String(),
				"a fork keeps its parent's upstream cache key")
			require.Equal(t, parentHeader.Get("session_id"), forkHeader.Get("session_id"))
			require.NotEqual(t,
				gjson.GetBytes(parentBody, "client_metadata.session_id").String(),
				gjson.GetBytes(forkBody, "client_metadata.session_id").String(),
				"the fork keeps its own session identity",
			)

			_, customBody := forward("caller-cache-key", "parent-session")
			require.NotEqual(t, parentKey, gjson.GetBytes(customBody, "prompt_cache_key").String(),
				"a caller-chosen key keeps its own namespace")
		})
	}
}

func TestStage3Hardening_SessionUUIDv4WindowGenWhitelistAndJitter(t *testing.T) {
	account := &Account{
		ID:          701,
		Platform:    PlatformOpenAI,
		Type:        AccountTypeOAuth,
		Credentials: map[string]any{"chatgpt_account_id": "acct-uuid-test"},
	}

	// 1. isolateOpenAIUpstreamSessionID emits RFC 4122 UUIDv4 shape instead of 16-char hex.
	sess := isolateOpenAIUpstreamSessionID(42, account, "client-session-abc")
	parsed, err := uuid.Parse(sess)
	require.NoError(t, err, "session ID must be valid UUIDv4, got %q", sess)
	require.Equal(t, uuid.Version(4), parsed.Version())
	require.Equal(t, sess, isolateOpenAIUpstreamSessionID(42, account, "client-session-abc"))

	// 2. x-codex-window-id preserves :<generation> suffix when scoped.
	win0 := scopeCodexAccountIdentityValue(account, 42, "window", "11111111-2222-4333-8444-555555555555:0")
	require.True(t, strings.HasSuffix(win0, ":0"), "expected :0 suffix preserved, got %q", win0)
	base0 := strings.TrimSuffix(win0, ":0")
	_, err = uuid.Parse(base0)
	require.NoError(t, err)
	win2 := scopeCodexAccountIdentityValue(account, 42, "window", "11111111-2222-4333-8444-555555555555:2")
	require.Equal(t, base0+":2", win2, "same window base with new generation must keep same scoped UUID prefix")

	// 3. HTTP whitelists preserve session-id, thread-id, and x-client-request-id.
	for _, hdr := range []string{"session-id", "thread-id", "x-client-request-id"} {
		require.True(t, openaiAllowedHeaders[hdr], "openaiAllowedHeaders missing %s", hdr)
		require.True(t, openaiPassthroughAllowedHeaders[hdr], "openaiPassthroughAllowedHeaders missing %s", hdr)
	}

	// 4. jitteredInterval keeps short test intervals exact and jitters long intervals within bounds.
	require.Equal(t, 200*time.Millisecond, jitteredInterval(200*time.Millisecond, 0.15))
	base := 5 * time.Minute
	for i := 0; i < 30; i++ {
		got := jitteredInterval(base, 0.15)
		require.GreaterOrEqual(t, got, time.Duration(float64(base)*0.85))
		require.LessOrEqual(t, got, time.Duration(float64(base)*1.15))
	}
}

func TestO5SessionIDMatchesPromptCacheKeyAndClientMetadataWithoutDoubleHashing(t *testing.T) {
	account := &Account{
		ID:          801,
		Platform:    PlatformOpenAI,
		Type:        AccountTypeOAuth,
		Status:      StatusActive,
		Schedulable: true,
		Concurrency: 1,
		Credentials: map[string]any{
			"access_token":       "oauth-token",
			"chatgpt_account_id": "chatgpt-acct-o5",
		},
	}

	// 1. isolateOpenAIUpstreamSessionID and scopeCodexAccountIdentityValue("session") match identically.
	wantUUID := scopeCodexAccountIdentityValue(account, 42, "session", "raw-session-123")
	require.Equal(t, wantUUID, isolateOpenAIUpstreamSessionID(42, account, "raw-session-123"))
	require.Equal(t, wantUUID, ensureSessionUUID(wantUUID), "ensureSessionUUID must not double-hash UUIDv4s")
	require.Equal(t, wantUUID, ensureSessionUUID(strings.ToUpper(wantUUID)), "ensureSessionUUID must canonicalize uppercase UUIDv4")
	require.Equal(t, generateSessionUUID(uuid.Nil.String()), ensureSessionUUID(uuid.Nil.String()), "ensureSessionUUID must not pass through nil UUID raw")
	uuidV1 := "6ba7b810-9dad-11d1-80b4-00c04fd430c8"
	require.Equal(t, generateSessionUUID(uuidV1), ensureSessionUUID(uuidV1), "ensureSessionUUID must not pass through non-v4 UUID raw")

	// 2. Both transformed and passthrough /v1/responses must emit identical UUID across
	//    Header[session_id], Header[session-id], Body.prompt_cache_key, and Body.client_metadata.session_id,
	//    including when the client omits session headers and/or client_metadata.session_id.
	for _, tc := range []struct {
		name               string
		passthrough        bool
		sendSessionHeader  bool
		includeClientMeta  bool
	}{
		{name: "transformed_with_header", passthrough: false, sendSessionHeader: true, includeClientMeta: true},
		{name: "transformed_body_only", passthrough: false, sendSessionHeader: false, includeClientMeta: true},
		{name: "transformed_prompt_cache_key_only", passthrough: false, sendSessionHeader: false, includeClientMeta: false},
		{name: "passthrough_with_header", passthrough: true, sendSessionHeader: true, includeClientMeta: true},
		{name: "passthrough_body_only", passthrough: true, sendSessionHeader: false, includeClientMeta: true},
		{name: "passthrough_prompt_cache_key_only", passthrough: true, sendSessionHeader: false, includeClientMeta: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gin.SetMode(gin.TestMode)
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(nil))
			c.Set("api_key", &APIKey{ID: 42})
			c.Request.Header.Set("User-Agent", "codex_cli_rs/0.167.0")
			c.Request.Header.Set("originator", "codex_cli_rs")
			if tc.sendSessionHeader {
				c.Request.Header.Set("session-id", "raw-session-123")
			}

			body := []byte(`{"model":"gpt-5.6-sol","stream":false,"prompt_cache_key":"raw-session-123","input":[{"type":"message","role":"user","content":"hi"}]}`)
			if tc.includeClientMeta {
				body = []byte(`{"model":"gpt-5.6-sol","stream":false,"prompt_cache_key":"raw-session-123","client_metadata":{"session_id":"raw-session-123"},"input":[{"type":"message","role":"user","content":"hi"}]}`)
			}
			upstream := &httpUpstreamRecorder{resp: &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "x-request-id": []string{"rid"}},
				Body:       io.NopCloser(strings.NewReader("data: [DONE]\n\n")),
			}}
			svc := &OpenAIGatewayService{
				cfg:           &config.Config{},
				httpUpstream:  upstream,
				toolCorrector: NewCodexToolCorrector(),
			}
			acc := *account
			acc.Extra = map[string]any{"openai_oauth_passthrough": tc.passthrough}

			_, err := svc.Forward(context.Background(), c, &acc, body)
			require.NoError(t, err)
			require.NotNil(t, upstream.lastReq)

			headerSessionID := upstream.lastReq.Header.Get("session_id")
			bodyPromptCacheKey := gjson.GetBytes(upstream.lastBody, "prompt_cache_key").String()

			require.Equal(t, wantUUID, headerSessionID, "Header[session_id] must match unified UUID")
			require.Equal(t, wantUUID, bodyPromptCacheKey, "Body.prompt_cache_key must match Header[session_id]")
			if tc.includeClientMeta {
				bodyClientMetaSessionID := gjson.GetBytes(upstream.lastBody, "client_metadata.session_id").String()
				require.Equal(t, wantUUID, bodyClientMetaSessionID, "Body.client_metadata.session_id must match Header[session_id]")
			}
			if tc.sendSessionHeader {
				require.Equal(t, wantUUID, upstream.lastReq.Header.Get("session-id"), "Header[session-id] must match Header[session_id]")
			}
		})
	}
}
