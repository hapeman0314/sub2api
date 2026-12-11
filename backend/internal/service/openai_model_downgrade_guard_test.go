package service

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/Wei-Shaw/sub2api/internal/config"
)

func newModelDowngradePoolAccount(id int64) *Account {
	return &Account{
		ID:          id,
		Platform:    PlatformOpenAI,
		Type:        AccountTypeAPIKey,
		Credentials: map[string]any{"pool_mode": true},
	}
}

func TestOpenAIModelsMatchForDowngradeGuard(t *testing.T) {
	cases := []struct {
		name     string
		sent     string
		response string
		want     bool
	}{
		{"exact match", "gpt-5.4", "gpt-5.4", true},
		{"case insensitive", "GPT-5.4", "gpt-5.4", true},
		{"date snapshot suffix on response", "gpt-5.4", "gpt-5.4-2026-04-01", true},
		{"date snapshot suffix on sent", "gpt-5.4-2026-04-01", "gpt-5.4", true},
		{"compact date snapshot suffix", "gpt-5.4", "gpt-5.4-20260401", true},
		{"legacy 4-digit snapshot gpt-3.5-turbo", "gpt-3.5-turbo", "gpt-3.5-turbo-0125", true},
		{"legacy 4-digit snapshot gpt-4", "gpt-4", "gpt-4-0613", true},
		{"legacy 4-digit snapshot gpt-4-32k", "gpt-4-32k", "gpt-4-32k-0613", true},
		{"legacy 4-digit different tier still caught", "gpt-4", "gpt-4-32k-0613", false},
		{"codex snapshot suffix", "gpt-5.3-codex", "gpt-5.3-codex-2026-02-15", true},
		{"mini snapshot suffix", "gpt-5.4-mini", "gpt-5.4-mini-2026-04-01", true},
		{"chat-latest alias", "gpt-5.4-chat-latest", "gpt-5.4-2026-03-01", true},
		{"effort suffix on sent", "gpt-5.4-high", "gpt-5.4-2026-03-01", true},
		{"provider prefix stripped", "openai/gpt-5.4", "gpt-5.4-2026-04-01", true},
		{"absent response model is no-op", "gpt-5.4", "", true},
		{"downgrade to mini", "gpt-5.4", "gpt-5.4-mini", false},
		{"downgrade to mini snapshot", "gpt-5.4", "gpt-5.4-mini-2026-04-01", false},
		{"downgrade to nano", "gpt-5.4", "gpt-5.4-nano", false},
		{"downgrade codex to spark", "gpt-5.3-codex", "gpt-5.3-codex-spark", false},
		{"downgrade sol to luna", "gpt-6.2-sol", "gpt-5.6-luna", false},
		{"downgrade gpt-5.4 to gpt-4o-mini", "gpt-5.4", "gpt-4o-mini", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, openaiModelsMatchForDowngradeGuard(tc.sent, tc.response))
		})
	}
}

func TestModelDowngradeGuardModeDefaults(t *testing.T) {
	require.Equal(t, ModelDowngradeGuardReroll, newModelDowngradePoolAccount(1).GetModelDowngradeGuardMode())

	plain := &Account{Platform: PlatformOpenAI, Type: AccountTypeAPIKey}
	require.Equal(t, ModelDowngradeGuardOff, plain.GetModelDowngradeGuardMode())
	plain.Extra = map[string]any{modelDowngradeGuardExtraKey: "failover"}
	require.Equal(t, ModelDowngradeGuardFailover, plain.GetModelDowngradeGuardMode())

	pool := newModelDowngradePoolAccount(2)
	pool.Extra = map[string]any{modelDowngradeGuardExtraKey: "off"}
	require.Equal(t, ModelDowngradeGuardOff, pool.GetModelDowngradeGuardMode())
	pool.Extra = map[string]any{modelDowngradeGuardExtraKey: "bogus"}
	require.Equal(t, ModelDowngradeGuardReroll, pool.GetModelDowngradeGuardMode())

	oauth := &Account{Platform: PlatformOpenAI, Type: AccountTypeOAuth, Extra: map[string]any{modelDowngradeGuardExtraKey: "reroll"}}
	require.Equal(t, ModelDowngradeGuardOff, oauth.GetModelDowngradeGuardMode())

	require.Equal(t, defaultModelDowngradeRerollMax, pool.GetModelDowngradeRerollMax())
	pool.Extra = map[string]any{modelDowngradeRerollMaxExtraKey: float64(99)}
	require.Equal(t, maxModelDowngradeRerollMax, pool.GetModelDowngradeRerollMax())
}

func TestModelDowngradeRerollRewritesSessionIdentity(t *testing.T) {
	gin.SetMode(gin.TestMode)
	account := newModelDowngradePoolAccount(7101)
	body := []byte(`{"model":"gpt-6.1-sol","prompt_cache_key":"pck-1","input":"hi"}`)
	newCtx := func() *gin.Context {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
		c.Request.Header.Set("session_id", "client-session")
		return c
	}

	reroll := resolveModelDowngradeReroll(newCtx(), account, body)
	require.False(t, reroll.active())
	require.Equal(t, body, reroll.applyBody(body))

	seed := modelDowngradeSessionSeed(newCtx(), body)
	require.Equal(t, "client-session", seed)
	require.Equal(t, 1, bumpModelDowngradeRerollGeneration(account.ID, seed))

	reroll = resolveModelDowngradeReroll(newCtx(), account, body)
	require.True(t, reroll.active())
	rewritten := reroll.applyBody(body)
	newKey := gjson.GetBytes(rewritten, "prompt_cache_key").String()
	require.NotEqual(t, "pck-1", newKey)
	require.Equal(t, rerolledSessionID("pck-1", 1), newKey)

	h := http.Header{}
	h.Set("session_id", "client-session")
	h.Set("conversation_id", "conv-1")
	reroll.applyHeaders(h)
	require.Equal(t, rerolledSessionID("client-session", 1), h.Get("session_id"))
	require.Equal(t, rerolledSessionID("conv-1", 1), h.Get("conversation_id"))
	require.Empty(t, h.Get("x-session-id"), "absent headers must not be invented")

	// A body without prompt_cache_key gets one injected from the session seed.
	bare := []byte(`{"model":"gpt-6.1-sol","input":"hi"}`)
	injected := resolveModelDowngradeReroll(newCtx(), account, bare).applyBody(bare)
	require.Equal(t, rerolledSessionID("client-session", 1), gjson.GetBytes(injected, "prompt_cache_key").String())
}

const modelDowngradeStream = "event: response.created\n" +
	`data: {"type":"response.created","response":{"id":"resp_1","model":"gpt-5.6-luna"}}` + "\n\n" +
	"event: response.output_text.delta\n" +
	`data: {"type":"response.output_text.delta","delta":"hello"}` + "\n\n" +
	"event: response.completed\n" +
	`data: {"type":"response.completed","response":{"id":"resp_1","model":"gpt-5.6-luna","usage":{"input_tokens":1,"output_tokens":1}}}` + "\n\n"

func newModelDowngradeStreamContext() (*gin.Context, *httptest.ResponseRecorder) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	c.Request.Header.Set("session_id", "stream-session")
	return c, recorder
}

func newModelDowngradeStreamResponse(stream string) *http.Response {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader(stream)),
	}
}

func TestModelDowngradeStreamGuard_AbandonsBeforeClientOutput(t *testing.T) {
	account := newModelDowngradePoolAccount(7201)
	svc := &OpenAIGatewayService{
		cfg:           &config.Config{Gateway: config.GatewayConfig{MaxLineSize: defaultMaxLineSize}},
		toolCorrector: NewCodexToolCorrector(),
	}
	c, recorder := newModelDowngradeStreamContext()
	resolveModelDowngradeReroll(c, account, []byte(`{"model":"gpt-6.1-sol"}`))

	resp := newModelDowngradeStreamResponse(modelDowngradeStream)
	guard := svc.wrapOpenAIStreamForModelDowngradeGuard(c, account, resp, "gpt-6.1-sol", 0)
	require.NotNil(t, guard)

	_, err := svc.handleStreamingResponse(context.Background(), resp, c, account, time.Now(), "gpt-6.1-sol", "gpt-6.1-sol")
	require.Error(t, err)
	failoverErr := guard.FailoverError()
	require.NotNil(t, failoverErr)
	require.True(t, failoverErr.RetryableOnSameAccount)
	require.Equal(t, defaultModelDowngradeRerollMax, failoverErr.SameAccountRetryMax)
	require.True(t, failoverErr.RequestScopedTransient)
	require.Equal(t, GatewayFailureReason("upstream_model_downgrade"), failoverErr.Reason)
	require.NotContains(t, recorder.Body.String(), "hello", "no client output may be flushed before failover")
	require.Equal(t, 1, modelDowngradeRerollGeneration(account.ID, "stream-session"))
	require.Empty(t, observedUpstreamResponseModel(c), "observer must be reset for retry")
}

func TestModelDowngradeStreamGuard_PassesMatchingSnapshotModel(t *testing.T) {
	account := newModelDowngradePoolAccount(7202)
	svc := &OpenAIGatewayService{
		cfg:           &config.Config{Gateway: config.GatewayConfig{MaxLineSize: defaultMaxLineSize}},
		toolCorrector: NewCodexToolCorrector(),
	}
	c, recorder := newModelDowngradeStreamContext()
	stream := strings.ReplaceAll(modelDowngradeStream, "gpt-5.6-luna", "gpt-5.4-2026-04-01")
	resp := newModelDowngradeStreamResponse(stream)
	guard := svc.wrapOpenAIStreamForModelDowngradeGuard(c, account, resp, "gpt-5.4", 0)
	require.NotNil(t, guard)

	_, err := svc.handleStreamingResponse(context.Background(), resp, c, account, time.Now(), "gpt-5.4", "gpt-5.4")
	require.NoError(t, err)
	require.Nil(t, guard.FailoverError())
	require.Contains(t, recorder.Body.String(), "hello")
	require.Equal(t, 0, modelDowngradeRerollGeneration(account.ID, "stream-session"))
}

func TestModelDowngradeStreamGuard_OffForNonPoolAccount(t *testing.T) {
	account := &Account{ID: 7203, Platform: PlatformOpenAI, Type: AccountTypeAPIKey}
	svc := &OpenAIGatewayService{
		cfg:           &config.Config{Gateway: config.GatewayConfig{MaxLineSize: defaultMaxLineSize}},
		toolCorrector: NewCodexToolCorrector(),
	}
	c, _ := newModelDowngradeStreamContext()
	resp := newModelDowngradeStreamResponse(modelDowngradeStream)
	require.Nil(t, svc.wrapOpenAIStreamForModelDowngradeGuard(c, account, resp, "gpt-6.1-sol", 0))
}

func TestModelDowngradeNonStreamCheck(t *testing.T) {
	account := newModelDowngradePoolAccount(7204)
	account.Extra = map[string]any{modelDowngradeGuardExtraKey: ModelDowngradeGuardFailover}
	svc := &OpenAIGatewayService{cfg: &config.Config{Gateway: config.GatewayConfig{MaxLineSize: defaultMaxLineSize}}}
	c, _ := newModelDowngradeStreamContext()

	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{"id":"resp_1","model":"gpt-5.4-mini","output":[]}`)),
	}
	failoverErr, err := svc.checkOpenAINonStreamResponseModelDowngrade(c, account, resp, "gpt-5.4")
	require.NoError(t, err)
	require.NotNil(t, failoverErr)
	require.False(t, failoverErr.RetryableOnSameAccount)
	require.True(t, failoverErr.ShouldRetryNextAccount())

	// Matching snapshot passes and preserves body.
	respOK := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{"id":"resp_2","model":"gpt-5.4-2026-04-01","output":[]}`)),
	}
	failoverErr, err = svc.checkOpenAINonStreamResponseModelDowngrade(c, account, respOK, "gpt-5.4")
	require.NoError(t, err)
	require.Nil(t, failoverErr)
	raw, readErr := io.ReadAll(respOK.Body)
	require.NoError(t, readErr)
	require.Contains(t, string(raw), "resp_2")
}

func TestObservePoolSessionModelDowngradeRerollsNextTurn(t *testing.T) {
	gin.SetMode(gin.TestMode)
	account := newModelDowngradePoolAccount(7311)
	body := []byte(`{"model":"gpt-6.2-sol","prompt_cache_key":"pck-terminal","input":"hi"}`)
	newCtx := func() (*gin.Context, *httptest.ResponseRecorder) {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
		c.Request.Header.Set("session_id", "terminal-sess-1")
		return c, rec
	}

	c1, _ := newCtx()
	resolveModelDowngradeReroll(c1, account, body)
	// Exact or snapshot match -> no reroll.
	require.Equal(t, 0, ObservePoolSessionModelDowngrade(c1, account, &OpenAIForwardResult{Model: "gpt-6.2-sol", UpstreamResponseModel: "gpt-6.2-sol-2026-05-01"}))
	// Absent response model -> no reroll.
	require.Equal(t, 0, ObservePoolSessionModelDowngrade(c1, account, &OpenAIForwardResult{Model: "gpt-6.2-sol"}))

	// Terminal event reveals a downgrade after output started -> next turn rerolls up to reroll_max cap.
	require.Equal(t, 1, ObservePoolSessionModelDowngrade(c1, account, &OpenAIForwardResult{Model: "gpt-6.2-sol", UpstreamResponseModel: "gpt-5.6-luna"}))
	require.Equal(t, 2, ObservePoolSessionModelDowngrade(c1, account, &OpenAIForwardResult{Model: "gpt-6.2-sol", UpstreamResponseModel: "gpt-5.6-luna"}))
	// Third terminal downgrade hits defaultModelDowngradeRerollMax (2) and does not bump unboundedly.
	require.Equal(t, 0, ObservePoolSessionModelDowngrade(c1, account, &OpenAIForwardResult{Model: "gpt-6.2-sol", UpstreamResponseModel: "gpt-5.6-luna"}))

	c2, rec2 := newCtx()
	reroll := resolveModelDowngradeReroll(c2, account, body)
	require.True(t, reroll.active())
	require.Equal(t, 2, reroll.generation)
	require.Equal(t, PoolSessionRerollReasonModelDowngrade, rec2.Header().Get(HeaderSessionRerollReason))
	require.NotContains(t, string(reroll.applyBody(body)), "pck-terminal")

	// Explicit model_downgrade_guard: "off" on a pool-mode account must strictly disable reroll resolution and terminal bumps.
	offPool := newModelDowngradePoolAccount(7312)
	offPool.Extra = map[string]any{modelDowngradeGuardExtraKey: ModelDowngradeGuardOff}
	bumpModelDowngradeRerollGeneration(offPool.ID, "terminal-sess-1")
	cOff, recOff := newCtx()
	offReroll := resolveModelDowngradeReroll(cOff, offPool, body)
	require.False(t, offReroll.active())
	require.Empty(t, recOff.Header().Get(HeaderSessionRerolled))
	require.Equal(t, body, offReroll.applyBody(body))
	require.Equal(t, 0, ObservePoolSessionModelDowngrade(cOff, offPool, &OpenAIForwardResult{Model: "gpt-6.2-sol", UpstreamResponseModel: "gpt-5.6-luna"}))
	require.Equal(t, 1, modelDowngradeRerollGeneration(offPool.ID, "terminal-sess-1"), "off mode must not bump generation")

	// Stateful chains (previous_response_id) must not be rerolled.
	c3, _ := newCtx()
	resolveModelDowngradeReroll(c3, account, []byte(`{"model":"gpt-6.2-sol","previous_response_id":"resp_1","input":"hi"}`))
	require.Equal(t, 0, ObservePoolSessionModelDowngrade(c3, account, &OpenAIForwardResult{Model: "gpt-6.2-sol", UpstreamResponseModel: "gpt-5.6-luna"}))

	// Ensure UpstreamFailoverError wraps cleanly with errors.As.
	var asFailover *UpstreamFailoverError
	svc := &OpenAIGatewayService{}
	err := svc.checkModelDowngrade(c1, account, "gpt-6.2-sol", "gpt-5.6-luna", "req_1")
	require.True(t, errors.As(err, &asFailover))
}

func TestModelDowngradeStreamGuard_BoundsHugeLineAndFallsBackToPassThrough(t *testing.T) {
	account := newModelDowngradePoolAccount(7313)
	svc := &OpenAIGatewayService{
		cfg:           &config.Config{Gateway: config.GatewayConfig{MaxLineSize: defaultMaxLineSize}},
		toolCorrector: NewCodexToolCorrector(),
	}
	c, _ := newModelDowngradeStreamContext()
	// Construct a newline-less payload much larger than the guard's maxLineBytes.
	huge := strings.Repeat("x", 32*1024) + "\n" + "tail-data"
	resp := newModelDowngradeStreamResponse(huge)
	guard := svc.wrapOpenAIStreamForModelDowngradeGuard(c, account, resp, "gpt-6.1-sol", 0)
	require.NotNil(t, guard)
	guard.maxLineBytes = 8 * 1024
	guard.maxInspectBytes = 16 * 1024

	// First read triggers bounded prefix inspection and immediately switches to pass-through.
	buf := make([]byte, 1024)
	n, err := resp.Body.Read(buf)
	require.NoError(t, err)
	require.Equal(t, 1024, n)
	require.True(t, guard.checked, "oversized line must switch stream guard to pass-through")
	require.LessOrEqual(t, guard.inspectedBytes, guard.maxLineBytes+4096)

	rest, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, huge, string(buf[:n])+string(rest), "all stream bytes must be preserved intact")
}
