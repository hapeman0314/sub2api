package service

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openaivideo"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

type recordingProxyUpstream struct {
	calls        atomic.Int32
	proxyURLs    []string
	lastProxyURL string
	doFn         func(req *http.Request, proxyURL string) (*http.Response, error)
}

func (u *recordingProxyUpstream) Do(req *http.Request, proxyURL string, _ int64, _ int) (*http.Response, error) {
	u.calls.Add(1)
	u.proxyURLs = append(u.proxyURLs, proxyURL)
	u.lastProxyURL = proxyURL
	if u.doFn != nil {
		return u.doFn(req, proxyURL)
	}
	return nil, errors.New("unexpected upstream call")
}

func (u *recordingProxyUpstream) DoWithTLS(req *http.Request, proxyURL string, accountID int64, concurrency int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return u.Do(req, proxyURL, accountID, concurrency)
}

func TestV0233ReviewP101_RequestFilteredRetryDisablesProxyFailoverLoop(t *testing.T) {
	gin.SetMode(gin.TestMode)

	makeHarness := func() (*OpenAIGatewayService, *Account, *recordingProxyUpstream, *Proxy, *Proxy) {
		primary := makeFailoverTestProxy(10, "primary.proxy.local", FallbackModeProxy, failoverInt64Ptr(11))
		backup := makeFailoverTestProxy(11, "backup.proxy.local", FallbackModeNone, nil)
		repo := newFailoverStubProxyRepo(primary, backup)

		upstream := &recordingProxyUpstream{
			doFn: func(_ *http.Request, proxyURL string) (*http.Response, error) {
				if proxyURL == primary.URL() {
					return nil, errors.New("dial tcp 127.0.0.1:18080: connection refused")
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/json"}, "x-request-id": {"req_backup_ok"}},
					Body:       io.NopCloser(strings.NewReader(`{"id":"resp_ok","object":"response","status":"completed","model":"gpt-5.4","output":[],"usage":{"input_tokens":1,"output_tokens":1}}`)),
				}, nil
			},
		}
		cfg := &config.Config{}
		cfg.Gateway.OpenAIRequestFilteredHosts = []string{"trusted-alt.example"}
		svc := &OpenAIGatewayService{
			cfg:           cfg,
			httpUpstream:  upstream,
			proxyRepo:     repo,
			toolCorrector: NewCodexToolCorrector(),
		}
		account := &Account{
			ID:          101,
			Name:        "alt-pool-apikey",
			Platform:    PlatformOpenAI,
			Type:        AccountTypeAPIKey,
			Status:      StatusActive,
			Schedulable: true,
			Concurrency: 5,
			ProxyID:     failoverInt64Ptr(primary.ID),
			Proxy:       primary,
			Credentials: map[string]any{
				"api_key":   "sk-alt-test",
				"base_url":  "https://trusted-alt.example/v1",
				"pool_mode": true,
			},
		}
		return svc, account, upstream, primary, backup
	}

	t.Run("control: normal request fails over from primary to backup proxy", func(t *testing.T) {
		svc, account, upstream, primary, backup := makeHarness()
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		body := []byte(`{"model":"gpt-5.4","input":"hello","stream":false}`)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(body))
		c.Request.Header.Set("Content-Type", "application/json")

		res, err := svc.Forward(context.Background(), c, account, body)
		require.NoError(t, err)
		require.NotNil(t, res)
		require.Equal(t, []string{primary.URL(), backup.URL()}, upstream.proxyURLs)
	})

	t.Run("filteredRetry=true gets exactly one attempt even with healthy backup proxy", func(t *testing.T) {
		svc, account, upstream, primary, _ := makeHarness()
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		body := []byte(`{"model":"gpt-5.4","input":"hello","stream":false}`)
		ctx := WithOpenAIRequestFilteredFailover(context.Background(), true)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(body)).WithContext(ctx)
		c.Request.Header.Set("Content-Type", "application/json")

		_, err := svc.Forward(ctx, c, account, body)
		require.Error(t, err)
		require.Equal(t, []string{primary.URL()}, upstream.proxyURLs)
	})
}

func TestV0233ReviewP102_RequestFilteredExcludesOpenAIRawRelayAccount(t *testing.T) {
	gin.SetMode(gin.TestMode)

	cfg := &config.Config{}
	cfg.Gateway.OpenAIRequestFilteredHosts = []string{"trusted-relay.example"}
	upstream := &recordingProxyUpstream{}
	svc := &OpenAIGatewayService{
		cfg:           cfg,
		httpUpstream:  upstream,
		toolCorrector: NewCodexToolCorrector(),
	}

	rawRelayAccount := &Account{
		ID:          202,
		Name:        "pool-raw-relay",
		Platform:    PlatformOpenAI,
		Type:        AccountTypeAPIKey,
		Status:      StatusActive,
		Schedulable: true,
		Credentials: map[string]any{
			"api_key":   "sk-relay",
			"base_url":  "https://trusted-relay.example/v1",
			"pool_mode": true,
		},
		Extra: map[string]any{
			"openai_raw_relay": true,
		},
	}

	require.True(t, rawRelayAccount.UsesOpenAIRawRelay())
	require.Empty(t, svc.OpenAIRequestFilteredHost(rawRelayAccount))
	require.Empty(t, svc.requestFilteredCandidateHost(rawRelayAccount))

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	body := []byte(`{"model":"gpt-5.4","input":"hello","stream":false}`)
	ctx := WithOpenAIRequestFilteredFailover(context.Background(), true)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(body)).WithContext(ctx)

	_, err := svc.Forward(ctx, c, rawRelayAccount, body)
	require.Error(t, err)
	var failoverErr *UpstreamFailoverError
	require.ErrorAs(t, err, &failoverErr)
	require.Equal(t, NextAccountStop, failoverErr.NextAccountAction)
	require.Zero(t, upstream.calls.Load())
}

func TestV0233ReviewP103_WriteSIWCErrorAfterCommittedSSEWritesFailedEvent(t *testing.T) {
	gin.SetMode(gin.TestMode)

	runCommitted := func(t *testing.T, status int, payload string) string {
		t.Helper()
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
		c.Header("Content-Type", "text/event-stream")
		c.Writer.WriteHeader(http.StatusOK)
		n, _ := c.Writer.Write([]byte(": keepalive\n\n"))
		RecordOpenAIStreamKeepaliveBytes(c, n)
		require.True(t, isOpenAISSEStreamCommitted(c))

		svc := &OpenAIGatewayService{}
		account := siwcTransportTestAccount()
		err := svc.writeSIWCError(context.Background(), c, account, http.Header{"Retry-After": {"60"}}, status, []byte(payload))
		require.Error(t, err)
		body := rec.Body.String()
		require.Contains(t, body, "event: response.failed\n")
		dataIdx := strings.Index(body, "data: ")
		require.Greater(t, dataIdx, 0)
		return strings.TrimSpace(body[dataIdx+len("data: "):])
	}

	t.Run("rate limit error sanitized and formatted as response.failed", func(t *testing.T) {
		eventJSON := runCommitted(t, http.StatusTooManyRequests, `{"error":{"type":"rate_limit_error","code":"subscription_sharing_usage_limit_exceeded","message":"Limit reached"}}`)
		require.NotContains(t, eventJSON, "subscription_sharing")
		require.Equal(t, "response.failed", gjson.Get(eventJSON, "type").String())
		require.Equal(t, "failed", gjson.Get(eventJSON, "response.status").String())
		require.Equal(t, "rate_limit_exceeded", gjson.Get(eventJSON, "response.error.code").String())
	})

	t.Run("capacity shed codes rewritten to server_error on committed SSE", func(t *testing.T) {
		for _, code := range []string{"server_is_overloaded", "slow_down"} {
			eventJSON := runCommitted(t, http.StatusServiceUnavailable, `{"error":{"type":"server_error","code":"`+code+`","message":"Busy"}}`)
			require.Equal(t, openAICapacityShedRetryableClientCode, gjson.Get(eventJSON, "response.error.code").String(), code)
		}
	})
}

func TestV0233ReviewP104_VideoReadUsesFailClosedProxyWhenRelationMissing(t *testing.T) {
	gin.SetMode(gin.TestMode)

	missingProxyID := int64(777)

	t.Run("oauth video bridge", func(t *testing.T) {
		upstream := &recordingProxyUpstream{
			doFn: func(_ *http.Request, proxyURL string) (*http.Response, error) {
				return nil, errors.New("fail-closed proxy rejected: " + proxyURL)
			},
		}
		cfg := &config.Config{}
		cfg.Gateway.CodexVideoReadBridgeEnabled = true
		svc := &OpenAIGatewayService{cfg: cfg, httpUpstream: upstream}
		account := &Account{
			ID:       301,
			Platform: PlatformOpenAI,
			Type:     AccountTypeOAuth,
			ProxyID:  &missingProxyID,
			Proxy:    nil,
			Credentials: map[string]any{
				"access_token":       "oauth-token",
				"chatgpt_account_id": "acct-video",
			},
		}
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		body := []byte(`{"model":"gpt-5.4","instructions":"Inspect.","tools":[{"type":"video_read","execution":"server"}],"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"What is in the clip?"},{"type":"input_video_reference","execution":"server","file_id":"file_local_1"}]}],"stream":false}`)
		ctx := openaivideo.WithFileWithName(context.Background(), "file_local_1", "clip.mp4", []byte("fake-mp4"))
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(body)).WithContext(ctx)

		_, err := svc.forwardOpenAICodexVideoRead(ctx, c, account, body)
		require.Error(t, err)
		require.Equal(t, FailClosedProxyURL, upstream.lastProxyURL)
	})

	t.Run("apikey video relay", func(t *testing.T) {
		upstream := &recordingProxyUpstream{
			doFn: func(_ *http.Request, proxyURL string) (*http.Response, error) {
				return nil, errors.New("fail-closed proxy rejected: " + proxyURL)
			},
		}
		cfg := &config.Config{}
		svc := &OpenAIGatewayService{cfg: cfg, httpUpstream: upstream}
		account := &Account{
			ID:       302,
			Platform: PlatformOpenAI,
			Type:     AccountTypeAPIKey,
			ProxyID:  &missingProxyID,
			Proxy:    nil,
			Credentials: map[string]any{
				"api_key":  "sk-video",
				"base_url": "https://api.openai.com/v1",
			},
			Extra: map[string]any{
				CodexVideoReadBridgeExtraKey: true,
			},
		}
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		body := []byte(`{"model":"gpt-5.4","instructions":"Inspect.","tools":[{"type":"video_read","execution":"server"}],"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"What is in the clip?"},{"type":"input_video_reference","execution":"server","file_id":"file_local_2"}]}],"stream":false}`)
		ctx := openaivideo.WithFileWithName(context.Background(), "file_local_2", "clip.mp4", []byte("fake-mp4"))
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(body)).WithContext(ctx)

		_, err := svc.forwardOpenAIAPIKeyVideoRead(ctx, c, account, body, time.Now())
		require.Error(t, err)
		require.Equal(t, FailClosedProxyURL, upstream.lastProxyURL)
	})
}

func TestV0233ReviewP201_ClaudeSafeguardNestedResponseFailedAndNonStreaming(t *testing.T) {
	gin.SetMode(gin.TestMode)

	// Use a server_error/api_error envelope that openAIStreamFailedEventShouldFailover
	// WOULD normally failover on, combined with an unambiguous Claude Safeguard message
	// and a nested fallback_credit_token to verify both redaction and failover suppression.
	payload := []byte(`{"type":"response.failed","response":{"status":"failed","stop_details":{"fallback_credit_token":"secret_tok_999"},"error":{"type":"api_error","code":"server_error","message":"Request triggered frontier-llm-related safeguards"}}}`)
	require.True(t, openAIStreamFailedEventShouldFailover(payload, "Request triggered frontier-llm-related safeguards"),
		"control: without Safeguard guard, server_error response.failed must be failover-eligible")

	hit, category, msg := DetectClaudeSafeguardError(http.StatusOK, payload)
	require.True(t, hit)
	require.NotEmpty(t, category)
	require.Contains(t, msg, "frontier-llm-related safeguards")

	// Non-Claude platform + alias model without "claude" in name must still match via unambiguous nested payload.
	compatAccount := &Account{ID: 401, Platform: PlatformOpenAI, Type: AccountTypeAPIKey}
	require.True(t, isClaudeSafeguardForAccount(compatAccount, http.StatusOK, payload, "custom-alias", "custom-alias"))

	sseBody := "event: response.failed\ndata: " + string(payload) + "\n\n"
	svc := &OpenAIGatewayService{}

	t.Run("handleSSEToJSONWithOptions marks safeguard, redacts token, and stops failover", func(t *testing.T) {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
		resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"X-Request-Id": {"rid_sg_1"}}}

		_, err := svc.handleSSEToJSONWithOptions(resp, c, compatAccount, []byte(sseBody), "custom-alias", "custom-alias", openAINonStreamingOptions{})
		require.Error(t, err)
		var failoverErr *UpstreamFailoverError
		require.NotErrorAs(t, err, &failoverErr)
		_, isCompactSignal := asOpenAICompactFallbackSignal(err)
		require.False(t, isCompactSignal)
		mark := GetOpsCyberPolicy(c)
		require.NotNil(t, mark)
		require.NotContains(t, mark.Body, "secret_tok_999")
		require.Contains(t, mark.Body, "[REDACTED]")
	})

	t.Run("handlePassthroughSSEToJSON marks safeguard, redacts token, and stops failover", func(t *testing.T) {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
		resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"X-Request-Id": {"rid_sg_2"}}}

		_, err := svc.handlePassthroughSSEToJSON(resp, c, compatAccount, []byte(sseBody), "custom-alias", "custom-alias")
		require.Error(t, err)
		var failoverErr *UpstreamFailoverError
		require.NotErrorAs(t, err, &failoverErr)
		mark := GetOpsCyberPolicy(c)
		require.NotNil(t, mark)
		require.NotContains(t, mark.Body, "secret_tok_999")
		require.Contains(t, mark.Body, "[REDACTED]")
	})
}

func TestV0233ReviewP202_RawRelayEnforcesPersistentCeilingAfterModelAlias(t *testing.T) {
	gin.SetMode(gin.TestMode)

	svc := &OpenAIGatewayService{}
	apiKeyAccount := &Account{
		ID:       501,
		Platform: PlatformOpenAI,
		Type:     AccountTypeAPIKey,
		Extra:    map[string]any{"openai_raw_relay": true},
	}

	t.Run("HTTP raw relay downgrades persistent after alias maps to gpt-6.3-astra", func(t *testing.T) {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		rawBody := []byte(`{"model":"custom-alias","input":"hi","reasoning":{"effort":"disabled"}}`)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(rawBody))
		c.Set("api_key", &APIKey{
			ID: 1,
			Group: &Group{
				ID:                          10,
				Platform:                    PlatformOpenAI,
				MaxReasoningEffort:          "high",
				MaxReasoningEffortOverLimit: ReasoningEffortOverLimitDowngrade,
			},
		})
		ctx := WithOpenAIForwardModel(context.Background(), "gpt-6.3-astra", false)

		_, plain, _, err := svc.openAIRawRelayOutboundBody(ctx, c, apiKeyAccount, rawBody)
		require.NoError(t, err)
		require.Equal(t, "gpt-6.3-astra", gjson.GetBytes(plain, "model").String())
		require.Equal(t, "high", gjson.GetBytes(plain, "reasoning.effort").String())
	})

	t.Run("HTTP raw relay deny policy returns 403 permission_error and marks not account fault", func(t *testing.T) {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		rawBody := []byte(`{"model":"custom-alias","input":"hi","reasoning":{"experimental":{"persistent":{}}}}`)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(rawBody))
		c.Set("api_key", &APIKey{
			ID: 1,
			Group: &Group{
				ID:                          10,
				Platform:                    PlatformOpenAI,
				MaxReasoningEffort:          "high",
				MaxReasoningEffortOverLimit: ReasoningEffortOverLimitDeny,
			},
		})
		ctx := WithOpenAIForwardModel(context.Background(), "gpt-6.3-astra", false)

		_, err := svc.forwardOpenAIRawRelay(ctx, c, apiKeyAccount, rawBody)
		require.Error(t, err)
		require.True(t, IsReasoningEffortPolicyDenied(err))
		require.ErrorIs(t, err, ErrOpenAIRawRelayNotAccountFault)
		require.Equal(t, http.StatusForbidden, rec.Code)
		require.Equal(t, "permission_error", gjson.Get(rec.Body.String(), "error.type").String())
	})

	t.Run("WS raw relay enforces persistent ceiling and captures effective model reasoning", func(t *testing.T) {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodGet, "/v1/responses", nil)
		frame := []byte(`{"type":"response.create","model":"custom-alias","input":"hi","reasoning":{"effort":"disabled"}}`)
		hooks := &OpenAIWSIngressHooks{
			MaxReasoningEffort:          "high",
			MaxReasoningEffortOverLimit: ReasoningEffortOverLimitDowngrade,
			MapRequestModel: func(_ int, _ string) (string, error) {
				return "gpt-6.3-astra", nil
			},
		}
		meta := newOpenAIWSPassthroughUsageMeta("custom-alias", frame)

		patched, err := svc.patchOpenAIRawRelayWSFrame(context.Background(), c, nil, apiKeyAccount, hooks, meta, 1, frame)
		require.NoError(t, err)
		require.Equal(t, "gpt-6.3-astra", gjson.GetBytes(patched, "model").String())
		require.Equal(t, "high", gjson.GetBytes(patched, "reasoning.effort").String())
		reqEffort := meta.requestedReasoningEffort.Load()
		require.NotNil(t, reqEffort)
		require.Equal(t, "persistent", *reqEffort)
	})
}

func TestV0233ReviewP203_ChatCompletionsCleanEOFBeforeOutputFailsOver(t *testing.T) {
	gin.SetMode(gin.TestMode)

	account := &Account{
		ID:          601,
		Name:        "openai-oauth",
		Platform:    PlatformOpenAI,
		Type:        AccountTypeOAuth,
		Concurrency: 1,
		Credentials: map[string]any{
			"access_token":       "oauth-token",
			"chatgpt_account_id": "chatgpt-acc",
		},
	}

	t.Run("clean EOF before any client chunk fails over", func(t *testing.T) {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		body := []byte(`{"model":"gpt-5.4","messages":[{"role":"user","content":"hello"}],"stream":true}`)
		ctx := context.WithValue(context.Background(), ctxkey.Model, "gpt-5.4")
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body)).WithContext(ctx)
		c.Request.Header.Set("Content-Type", "application/json")

		upstreamBody := ": keepalive\n\ndata: {\"type\":\"response.in_progress\",\"response\":{\"id\":\"resp_1\",\"model\":\"gpt-5.4\",\"status\":\"in_progress\"}}\n\n"
		upstream := &httpUpstreamRecorder{resp: &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "x-request-id": []string{"rid_chat_clean_eof"}},
			Body:       io.NopCloser(strings.NewReader(upstreamBody)),
		}}
		svc := &OpenAIGatewayService{httpUpstream: upstream}

		_, err := svc.ForwardAsChatCompletions(ctx, c, account, body, "", "gpt-5.4")
		require.Error(t, err)
		var failoverErr *UpstreamFailoverError
		require.ErrorAs(t, err, &failoverErr, "clean EOF before semantic output should return UpstreamFailoverError for account failover")
		require.Equal(t, http.StatusBadGateway, failoverErr.StatusCode)
	})

	t.Run("clean EOF after client chunk emitted does not failover", func(t *testing.T) {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		body := []byte(`{"model":"gpt-5.4","messages":[{"role":"user","content":"hello"}],"stream":true}`)
		ctx := context.WithValue(context.Background(), ctxkey.Model, "gpt-5.4")
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body)).WithContext(ctx)
		c.Request.Header.Set("Content-Type", "application/json")

		upstreamBody := "data: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_1\",\"model\":\"gpt-5.4\",\"status\":\"in_progress\",\"output\":[]}}\n\n"
		upstream := &httpUpstreamRecorder{resp: &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "x-request-id": []string{"rid_chat_after_chunk"}},
			Body:       io.NopCloser(strings.NewReader(upstreamBody)),
		}}
		svc := &OpenAIGatewayService{httpUpstream: upstream}

		_, err := svc.ForwardAsChatCompletions(ctx, c, account, body, "", "gpt-5.4")
		require.Error(t, err)
		var failoverErr *UpstreamFailoverError
		require.NotErrorAs(t, err, &failoverErr)
		require.ErrorContains(t, err, "missing terminal event")
	})

	t.Run("client cancel after chunk does not record upstream error or failover", func(t *testing.T) {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		body := []byte(`{"model":"gpt-5.4","messages":[{"role":"user","content":"hello"}],"stream":true}`)
		reqCtx, cancel := context.WithCancel(context.WithValue(context.Background(), ctxkey.Model, "gpt-5.4"))
		cancel()
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body)).WithContext(reqCtx)
		c.Request.Header.Set("Content-Type", "application/json")

		upstreamBody := "data: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_1\",\"model\":\"gpt-5.4\",\"status\":\"in_progress\",\"output\":[]}}\n\n"
		upstream := &httpUpstreamRecorder{resp: &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "x-request-id": []string{"rid_chat_client_cancel"}},
			Body:       io.NopCloser(strings.NewReader(upstreamBody)),
		}}
		svc := &OpenAIGatewayService{httpUpstream: upstream}

		res, err := svc.ForwardAsChatCompletions(context.Background(), c, account, body, "", "gpt-5.4")
		require.Error(t, err)
		require.ErrorIs(t, err, context.Canceled)
		var failoverErr *UpstreamFailoverError
		require.NotErrorAs(t, err, &failoverErr)
		require.NotNil(t, res)
		require.True(t, res.ClientDisconnect)
		_, hasOpsErr := c.Get(OpsUpstreamErrorsKey)
		require.False(t, hasOpsErr)
	})
}
