//go:build unit

package service

import (
	"bytes"
	"context"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/claude"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/gin-gonic/gin"
	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/require"
)

func TestCPRDelegationIgnoresSub2RequestPolicies(t *testing.T) {
	seen := &rawRelaySeen{}
	svc, account := rawRelayTestSetup(t, func(w http.ResponseWriter, r *http.Request) {
		seen.record(r)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"resp_cpr","model":"gpt-5.5","service_tier":"default","usage":{"input_tokens":2,"output_tokens":1}}`)
	})
	body := []byte(`{ "model":"gpt-5.5","reasoning":{"effort":"xhigh"},"service_tier":"priority","input":"hi" }`)
	ctx := WithOpenAIForwardModel(context.Background(), "mapped-by-sub2", false)
	c, _, _ := rawRelayTestContext(t, ctx, "/v1/responses", body, "", &Group{
		MaxReasoningEffort: "low", MaxReasoningEffortOverLimit: "downgrade",
	})

	result, err := svc.Forward(ctx, c, account, body)

	require.NoError(t, err)
	require.Equal(t, body, seen.rawBody, "CPR owns model, effort and tier transformations")
	require.NotNil(t, result)
	require.Equal(t, "gpt-5.5", result.Model)
	require.NotNil(t, result.ServiceTier)
	require.Equal(t, "priority", *result.ServiceTier)
	require.Equal(t, "default", result.UpstreamResponseServiceTier)
}

func TestCPRDelegationEndpointsKeepWireBodyAndQuery(t *testing.T) {
	for _, endpoint := range []string{"/v1/responses", "/v1/responses/compact", "/backend-api/codex/responses/input_tokens", "/v1/chat/completions", "/v1/messages", "/v1/messages/count_tokens", "/v1/images/generations", "/v1/alpha/search"} {
		t.Run(endpoint, func(t *testing.T) {
			seen := &rawRelaySeen{}
			seenQuery := ""
			svc, account := rawRelayTestSetup(t, func(w http.ResponseWriter, r *http.Request) {
				seen.record(r)
				seenQuery = r.URL.RawQuery
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"id":"resp_cpr","data":[{"b64_json":"abc"}],"usage":{"input_tokens":2,"output_tokens":1}}`)
			})
			plain := []byte(`{ "model":"gpt-image-1","prompt":"cat","input":"hi", "messages":[] }`)
			enc, err := zstd.NewWriter(nil)
			require.NoError(t, err)
			wire := enc.EncodeAll(plain, nil)
			enc.Close()
			c, rec, body := rawRelayTestContext(t, context.Background(), endpoint+"?a=1&a=2", wire, "zstd", &Group{MaxReasoningEffort: "low"})
			var result *OpenAIForwardResult
			switch endpoint {
			case "/v1/chat/completions":
				result, err = svc.ForwardAsChatCompletions(context.Background(), c, account, body, "", "mapped")
			case "/v1/messages":
				result, err = svc.ForwardAsAnthropic(context.Background(), c, account, body, "", "mapped")
			case "/v1/messages/count_tokens":
				err = svc.ForwardCountTokensAsAnthropic(context.Background(), c, account, body, "mapped")
			case "/backend-api/codex/responses/input_tokens":
				err = svc.ForwardResponsesInputTokens(context.Background(), c, account, body)
			case "/v1/images/generations":
				parsed, parseErr := svc.ParseOpenAIImagesRequest(c, body)
				require.NoError(t, parseErr)
				result, err = svc.ForwardImages(context.Background(), c, account, body, parsed, "mapped")
				require.NotNil(t, result)
				require.Equal(t, 1, result.ImageCount)
			case "/v1/alpha/search":
				result, err = svc.ForwardAlphaSearch(context.Background(), c, account, body)
			default:
				result, err = svc.Forward(context.Background(), c, account, body)
			}
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, rec.Code)
			require.Equal(t, wire, seen.rawBody)
			require.Equal(t, "zstd", seen.header.Get("Content-Encoding"))
			require.Equal(t, "a=1&a=2", seenQuery)
			want := endpoint
			if endpoint == "/backend-api/codex/responses/input_tokens" {
				want = "/v1/responses/input_tokens"
			}
			require.Equal(t, want, seen.path)
		})
	}
}

func TestCPRDelegationMultipartEditsStayMultipart(t *testing.T) {
	var wire bytes.Buffer
	writer := multipart.NewWriter(&wire)
	require.NoError(t, writer.WriteField("model", "gpt-image-1"))
	require.NoError(t, writer.WriteField("prompt", "draw"))
	part, err := writer.CreateFormFile("image", "a.png")
	require.NoError(t, err)
	_, err = part.Write([]byte("fake-image-bytes"))
	require.NoError(t, err)
	require.NoError(t, writer.Close())
	seen := &rawRelaySeen{}
	svc, account := rawRelayTestSetup(t, func(w http.ResponseWriter, r *http.Request) {
		seen.record(r)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":[{"b64_json":"abc"}]}`)
	})
	c, _, body := rawRelayTestContext(t, context.Background(), "/v1/images/edits", wire.Bytes(), "", nil)
	c.Request.Header.Set("Content-Type", writer.FormDataContentType())
	parsed, err := svc.ParseOpenAIImagesRequest(c, body)
	require.NoError(t, err)
	result, err := svc.ForwardImages(context.Background(), c, account, body, parsed, "mapped")
	require.NoError(t, err)
	require.Equal(t, wire.Bytes(), seen.rawBody)
	require.Equal(t, writer.FormDataContentType(), seen.header.Get("Content-Type"))
	require.Equal(t, "gpt-image-1", result.Model)
	require.Equal(t, 1, result.ImageCount)
}

func TestCPRDelegationConnectionRefusedDoesNotFailOver(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	server.Close()
	account := newCPRTestAccount()
	account.Credentials["base_url"] = server.URL
	svc := &OpenAIGatewayService{cfg: cprTestConfig(), httpUpstream: rawRelayTransport{}}
	c, rec, body := rawRelayTestContext(t, context.Background(), "/v1/responses", []byte(`{"model":"gpt-5.5"}`), "", nil)
	_, err := svc.Forward(context.Background(), c, account, body)
	require.ErrorIs(t, err, ErrOpenAIRawRelayNotAccountFault)
	var failover *UpstreamFailoverError
	require.False(t, errors.As(err, &failover))
	require.Equal(t, http.StatusBadGateway, rec.Code)
}

func TestCPRDelegationTargetCannotReachAdmin(t *testing.T) {
	for _, path := range []string{"/api/admin/accounts", "/v1/admin/accounts", "/v1/responses/../admin/accounts"} {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, path, nil)
		_, err := cprRelayTargetURL(cprTestGatewayBase, c)
		require.Error(t, err, path)
	}
}

func TestCPRDelegationModelManifestAndBillingUseUpstream(t *testing.T) {
	account := newCPRTestAccount()
	body := []byte(`{"models":[{"slug":"gpt-6-sol","use_responses_lite":true}]}`)
	got, err := adjustAPIKeyCodexModelsManifest(body, account)
	require.NoError(t, err)
	require.Equal(t, body, got)
	for _, tc := range []struct {
		requested  string
		observed   string
		bill       string
		downgraded bool
	}{
		{requested: "priority", observed: "default", bill: "priority", downgraded: false},
		{requested: "ultrafast", observed: "default", bill: "ultrafast", downgraded: false},
		{requested: "priority", observed: "priority", bill: "priority", downgraded: false},
		{requested: "priority", observed: "", bill: "priority", downgraded: false},
		{requested: "priority", observed: "unknown", bill: "priority", downgraded: false},
		{requested: "priority", observed: "flex", bill: "flex", downgraded: true},
		{requested: "priority", observed: "standard", bill: "standard", downgraded: true},
		{requested: "ultrafast", observed: "priority", bill: "priority", downgraded: true},
	} {
		requested := tc.requested
		result := &OpenAIForwardResult{ServiceTier: &requested, UpstreamResponseServiceTier: tc.observed}
		res := ApplyOpenAIServiceTierBillingResolution(account, result)
		require.Equal(t, tc.downgraded, res.Downgraded, tc)
		require.NotNil(t, result.ServiceTier, tc)
		require.Equal(t, tc.bill, *result.ServiceTier, tc)
	}
	for _, observed := range []string{"default", "priority", ""} {
		result := &OpenAIForwardResult{UpstreamResponseServiceTier: observed}
		res := ApplyOpenAIServiceTierBillingResolution(account, result)
		require.False(t, res.Downgraded, observed)
		require.Empty(t, res.Billing, observed)
		require.Nil(t, result.ServiceTier, observed)
	}
}

func TestCPRDelegationDoesNotFailOverOnUpstreamErrors(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusTooManyRequests, http.StatusBadGateway, http.StatusServiceUnavailable} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			const body = `{"error":{"code":"no_available_provider","message":"CPR owns retries"}}`
			svc, account := rawRelayTestSetup(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Retry-After", "7")
				w.WriteHeader(status)
				_, _ = io.WriteString(w, body)
			})
			c, rec, request := rawRelayTestContext(t, context.Background(), "/v1/responses", []byte(`{"model":"gpt-5.5"}`), "", nil)

			_, err := svc.Forward(context.Background(), c, account, request)

			require.Error(t, err)
			var failover *UpstreamFailoverError
			require.False(t, errors.As(err, &failover))
			require.Equal(t, status, rec.Code)
			require.Equal(t, body, rec.Body.String())
			require.Equal(t, "7", rec.Header().Get("Retry-After"))
		})
	}
}


func TestCPRDelegationHTTPServiceTierEndToEnd(t *testing.T) {
	tests := []struct {
		name         string
		stream       bool
		reqModel     string
		reqTier      string
		responseBody string
		wantTier     string
		wantHigher   bool
	}{
		{
			name:         "json priority with default echo bills priority",
			stream:       false,
			reqModel:     "gpt-6.3-astra",
			reqTier:      "priority",
			responseBody: `{"id":"resp_json_1","object":"response","model":"gpt-6.3-astra","service_tier":"default","usage":{"input_tokens":1000,"output_tokens":500}}`,
			wantTier:     "priority",
			wantHigher:   true,
		},
		{
			name:         "sse priority with default echo bills priority",
			stream:       true,
			reqModel:     "gpt-6.3-astra",
			reqTier:      "priority",
			responseBody: "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_sse_1\",\"model\":\"gpt-6.3-astra\",\"service_tier\":\"default\",\"usage\":{\"input_tokens\":1000,\"output_tokens\":500}}}\n\n",
			wantTier:     "priority",
			wantHigher:   true,
		},
		{
			name:         "json priority with explicit standard downgrade bills standard",
			stream:       false,
			reqModel:     "gpt-6.3-astra",
			reqTier:      "priority",
			responseBody: `{"id":"resp_json_std","object":"response","model":"gpt-6.3-astra","service_tier":"standard","usage":{"input_tokens":1000,"output_tokens":500}}`,
			wantTier:     "standard",
			wantHigher:   false,
		},
		{
			name:         "sse priority with explicit standard downgrade bills standard",
			stream:       true,
			reqModel:     "gpt-6.3-astra",
			reqTier:      "priority",
			responseBody: "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_sse_std\",\"model\":\"gpt-6.3-astra\",\"service_tier\":\"standard\",\"usage\":{\"input_tokens\":1000,\"output_tokens\":500}}}\n\n",
			wantTier:     "standard",
			wantHigher:   false,
		},
		{
			name:         "sse terminal without model still honors flex downgrade",
			stream:       true,
			reqModel:     "gpt-5.4",
			reqTier:      "priority",
			responseBody: "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_sse_flex\",\"service_tier\":\"flex\",\"usage\":{\"input_tokens\":1000,\"output_tokens\":500}}}\n\n",
			wantTier:     "flex",
			wantHigher:   false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			svc, account := rawRelayTestSetup(t, func(w http.ResponseWriter, _ *http.Request) {
				if tt.stream {
					w.Header().Set("Content-Type", "text/event-stream")
				} else {
					w.Header().Set("Content-Type", "application/json")
				}
				_, _ = io.WriteString(w, tt.responseBody)
			})
			streamStr := "false"
			if tt.stream {
				streamStr = "true"
			}
			reqBody := []byte(`{"model":"` + tt.reqModel + `","service_tier":"` + tt.reqTier + `","stream":` + streamStr + `,"input":"hi"}`)
			c, _, body := rawRelayTestContext(t, context.Background(), "/v1/responses", reqBody, "", nil)

			result, err := svc.Forward(context.Background(), c, account, body)
			require.NoError(t, err)
			require.NotNil(t, result)

			usageRepo := &openAIRecordUsageLogRepoStub{inserted: true}
			billingSvc := newOpenAIRecordUsageServiceForTest(
				usageRepo,
				&openAIRecordUsageUserRepoStub{},
				&openAIRecordUsageSubRepoStub{},
				nil,
			)
			err = billingSvc.RecordUsage(context.Background(), &OpenAIRecordUsageInput{
				Result:  result,
				APIKey:  &APIKey{ID: 1040},
				User:    &User{ID: 2040},
				Account: account,
			})
			require.NoError(t, err)
			require.NotNil(t, usageRepo.lastLog)
			require.NotNil(t, usageRepo.lastLog.ServiceTier)
			require.Equal(t, tt.wantTier, *usageRepo.lastLog.ServiceTier)

			tokens := UsageTokens{InputTokens: 1000, OutputTokens: 500}
			expectedCost, calcErr := billingSvc.billingService.CalculateCostWithServiceTier(tt.reqModel, tokens, 1.0, tt.wantTier)
			require.NoError(t, calcErr)
			require.InDelta(t, expectedCost.TotalCost, usageRepo.lastLog.TotalCost, 1e-10)

			baseCost, baseErr := billingSvc.billingService.CalculateCost(tt.reqModel, tokens, 1.0)
			require.NoError(t, baseErr)
			if tt.wantHigher {
				require.Greater(t, usageRepo.lastLog.TotalCost, baseCost.TotalCost)
			} else {
				require.LessOrEqual(t, usageRepo.lastLog.TotalCost, baseCost.TotalCost)
			}
		})
	}
}

func TestCPRDelegationAnthropicMessagesUsageAndTier(t *testing.T) {
	t.Run("sse preserves message_start input/cache tokens and honors speed standard downgrade", func(t *testing.T) {
		sse := "" +
			"event: message_start\n" +
			"data: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_cpr_1\",\"model\":\"gpt-6.3-astra\",\"usage\":{\"input_tokens\":100,\"cache_creation_input_tokens\":20,\"cache_read_input_tokens\":800,\"output_tokens\":1,\"speed\":\"standard\"}}}\n\n" +
			"event: message_delta\n" +
			"data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":50}}\n\n" +
			"event: message_stop\n" +
			"data: {\"type\":\"message_stop\"}\n\n"
		svc, account := rawRelayTestSetup(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, sse)
		})
		reqBody := []byte(`{"model":"gpt-6.3-astra","max_tokens":128,"stream":true,"speed":"fast","messages":[{"role":"user","content":"hi"}]}`)
		c, _, body := rawRelayTestContext(t, context.Background(), "/v1/messages", reqBody, "", nil)

		result, err := svc.ForwardAsAnthropic(context.Background(), c, account, body, "", "gpt-6.3-astra")
		require.NoError(t, err)
		require.NotNil(t, result)
		require.Equal(t, "msg_cpr_1", result.ResponseID)
		require.Equal(t, 920, result.Usage.InputTokens)
		require.Equal(t, 20, result.Usage.CacheCreationInputTokens)
		require.Equal(t, 800, result.Usage.CacheReadInputTokens)
		require.Equal(t, 50, result.Usage.OutputTokens)
		require.NotNil(t, result.ServiceTier)
		require.Equal(t, "priority", *result.ServiceTier)
		require.Equal(t, "standard", result.UpstreamResponseServiceTier)

		usageRepo := &openAIRecordUsageLogRepoStub{inserted: true}
		billingSvc := newOpenAIRecordUsageServiceForTest(
			usageRepo,
			&openAIRecordUsageUserRepoStub{},
			&openAIRecordUsageSubRepoStub{},
			nil,
		)
		err = billingSvc.RecordUsage(context.Background(), &OpenAIRecordUsageInput{
			Result:  result,
			APIKey:  &APIKey{ID: 1041},
			User:    &User{ID: 2041},
			Account: account,
		})
		require.NoError(t, err)
		require.NotNil(t, usageRepo.lastLog)
		require.NotNil(t, usageRepo.lastLog.ServiceTier)
		require.Equal(t, "standard", *usageRepo.lastLog.ServiceTier)
		require.Equal(t, 100, usageRepo.lastLog.InputTokens)
		require.Equal(t, 20, usageRepo.lastLog.CacheCreationTokens)
		require.Equal(t, 800, usageRepo.lastLog.CacheReadTokens)
		require.Equal(t, 50, usageRepo.lastLog.OutputTokens)
		tokens := UsageTokens{
			InputTokens:         100,
			CacheCreationTokens: 20,
			CacheReadTokens:     800,
			OutputTokens:        50,
		}
		standardCost, err := billingSvc.billingService.CalculateCostWithServiceTier("gpt-6.3-astra", tokens, 1.0, "standard")
		require.NoError(t, err)
		priorityCost, err := billingSvc.billingService.CalculateCostWithServiceTier("gpt-6.3-astra", tokens, 1.0, "priority")
		require.NoError(t, err)
		require.InDelta(t, standardCost.TotalCost, usageRepo.lastLog.TotalCost, 1e-10)
		require.Less(t, usageRepo.lastLog.TotalCost, priorityCost.TotalCost)
	})

	t.Run("non-stream beta fast mode without speed downgrade bills priority", func(t *testing.T) {
		jsonResp := `{"id":"msg_cpr_2","type":"message","model":"gpt-6.3-astra","usage":{"input_tokens":100,"cache_read_input_tokens":400,"output_tokens":50,"speed":"fast"}}`
		svc, account := rawRelayTestSetup(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, jsonResp)
		})
		reqBody := []byte(`{"model":"gpt-6.3-astra","max_tokens":128,"messages":[{"role":"user","content":"hi"}]}`)
		c, _, body := rawRelayTestContext(t, context.Background(), "/v1/messages", reqBody, "", nil)
		c.Request.Header.Set("anthropic-beta", claude.BetaFastMode)

		result, err := svc.ForwardAsAnthropic(context.Background(), c, account, body, "", "gpt-6.3-astra")
		require.NoError(t, err)
		require.NotNil(t, result)
		require.Equal(t, 500, result.Usage.InputTokens)
		require.Equal(t, 400, result.Usage.CacheReadInputTokens)
		require.Equal(t, 50, result.Usage.OutputTokens)
		require.NotNil(t, result.ServiceTier)
		require.Equal(t, "priority", *result.ServiceTier)
		require.Equal(t, "fast", result.UpstreamResponseServiceTier)

		usageRepo := &openAIRecordUsageLogRepoStub{inserted: true}
		billingSvc := newOpenAIRecordUsageServiceForTest(
			usageRepo,
			&openAIRecordUsageUserRepoStub{},
			&openAIRecordUsageSubRepoStub{},
			nil,
		)
		err = billingSvc.RecordUsage(context.Background(), &OpenAIRecordUsageInput{
			Result:  result,
			APIKey:  &APIKey{ID: 1042},
			User:    &User{ID: 2042},
			Account: account,
		})
		require.NoError(t, err)
		require.NotNil(t, usageRepo.lastLog)
		require.NotNil(t, usageRepo.lastLog.ServiceTier)
		require.Equal(t, "priority", *usageRepo.lastLog.ServiceTier)
		tokens := UsageTokens{InputTokens: 100, CacheReadTokens: 400, OutputTokens: 50}
		baseCost, err := billingSvc.billingService.CalculateCost("gpt-6.3-astra", tokens, 1.0)
		require.NoError(t, err)
		priorityCost, err := billingSvc.billingService.CalculateCostWithServiceTier("gpt-6.3-astra", tokens, 1.0, "priority")
		require.NoError(t, err)
		require.InDelta(t, priorityCost.TotalCost, usageRepo.lastLog.TotalCost, 1e-10)
		require.Greater(t, usageRepo.lastLog.TotalCost, baseCost.TotalCost)
	})

	t.Run("non-stream speed standard downgrade with cache creation bills standard cost", func(t *testing.T) {
		jsonResp := `{"id":"msg_cpr_std_json","type":"message","model":"gpt-6.3-astra","usage":{"input_tokens":100,"cache_creation_input_tokens":20,"cache_read_input_tokens":800,"output_tokens":50,"speed":"standard"}}`
		svc, account := rawRelayTestSetup(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, jsonResp)
		})
		reqBody := []byte(`{"model":"gpt-6.3-astra","max_tokens":128,"speed":"fast","messages":[{"role":"user","content":"hi"}]}`)
		c, _, body := rawRelayTestContext(t, context.Background(), "/v1/messages", reqBody, "", nil)

		result, err := svc.ForwardAsAnthropic(context.Background(), c, account, body, "", "gpt-6.3-astra")
		require.NoError(t, err)
		require.NotNil(t, result)
		require.Equal(t, 920, result.Usage.InputTokens)
		require.Equal(t, 20, result.Usage.CacheCreationInputTokens)
		require.Equal(t, 800, result.Usage.CacheReadInputTokens)
		require.Equal(t, 50, result.Usage.OutputTokens)
		require.Equal(t, "standard", result.UpstreamResponseServiceTier)

		usageRepo := &openAIRecordUsageLogRepoStub{inserted: true}
		billingSvc := newOpenAIRecordUsageServiceForTest(
			usageRepo,
			&openAIRecordUsageUserRepoStub{},
			&openAIRecordUsageSubRepoStub{},
			nil,
		)
		err = billingSvc.RecordUsage(context.Background(), &OpenAIRecordUsageInput{
			Result:  result,
			APIKey:  &APIKey{ID: 1043},
			User:    &User{ID: 2043},
			Account: account,
		})
		require.NoError(t, err)
		require.NotNil(t, usageRepo.lastLog)
		require.NotNil(t, usageRepo.lastLog.ServiceTier)
		require.Equal(t, "standard", *usageRepo.lastLog.ServiceTier)
		require.Equal(t, 100, usageRepo.lastLog.InputTokens)
		require.Equal(t, 20, usageRepo.lastLog.CacheCreationTokens)
		require.Equal(t, 800, usageRepo.lastLog.CacheReadTokens)
		require.Equal(t, 50, usageRepo.lastLog.OutputTokens)
		tokens := UsageTokens{
			InputTokens:         100,
			CacheCreationTokens: 20,
			CacheReadTokens:     800,
			OutputTokens:        50,
		}
		standardCost, err := billingSvc.billingService.CalculateCostWithServiceTier("gpt-6.3-astra", tokens, 1.0, "standard")
		require.NoError(t, err)
		priorityCost, err := billingSvc.billingService.CalculateCostWithServiceTier("gpt-6.3-astra", tokens, 1.0, "priority")
		require.NoError(t, err)
		require.InDelta(t, standardCost.TotalCost, usageRepo.lastLog.TotalCost, 1e-10)
		require.Less(t, usageRepo.lastLog.TotalCost, priorityCost.TotalCost)
	})

	t.Run("sse multi-line data frame parses full event and relays bytes verbatim", func(t *testing.T) {
		sse := "" +
			"event: message_start\n" +
			"data: {\"type\":\"message_start\",\n" +
			"data: \"message\":{\"id\":\"msg_cpr_ml\",\"model\":\"gpt-6.3-astra\",\n" +
			"data: \"usage\":{\"input_tokens\":100,\"cache_creation_input_tokens\":20,\"cache_read_input_tokens\":800,\"output_tokens\":1,\"speed\":\"standard\"}}}\n\n" +
			"event: message_delta\n" +
			"data: {\"type\":\"message_delta\",\n" +
			"data: \"usage\":{\"output_tokens\":50}}\n\n" +
			"event: message_stop\n" +
			"data: {\"type\":\"message_stop\"}\n\n"
		svc, account := rawRelayTestSetup(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, sse)
		})
		reqBody := []byte(`{"model":"gpt-6.3-astra","max_tokens":128,"stream":true,"speed":"fast","messages":[{"role":"user","content":"hi"}]}`)
		c, rec, body := rawRelayTestContext(t, context.Background(), "/v1/messages", reqBody, "", nil)

		result, err := svc.ForwardAsAnthropic(context.Background(), c, account, body, "", "gpt-6.3-astra")
		require.NoError(t, err)
		require.NotNil(t, result)
		require.Equal(t, sse, rec.Body.String(), "raw SSE wire bytes must be relayed untouched")
		require.Equal(t, "msg_cpr_ml", result.ResponseID)
		require.Equal(t, "gpt-6.3-astra", result.UpstreamResponseModel)
		require.Equal(t, "standard", result.UpstreamResponseServiceTier)
		require.Equal(t, 920, result.Usage.InputTokens)
		require.Equal(t, 20, result.Usage.CacheCreationInputTokens)
		require.Equal(t, 800, result.Usage.CacheReadInputTokens)
		require.Equal(t, 50, result.Usage.OutputTokens)
	})

	t.Run("sse event-only type without json type extracts usage and relays bytes verbatim", func(t *testing.T) {
		sse := "" +
			"event: message_start\n" +
			"data: {\"message\":{\"id\":\"msg_cpr_ev\",\"model\":\"gpt-6.3-astra\",\"usage\":{\"input_tokens\":100,\"cache_read_input_tokens\":400,\"speed\":\"fast\"}}}\n\n" +
			"event: message_delta\n" +
			"data: {\"usage\":{\"output_tokens\":50}}\n\n" +
			"event: message_stop\n" +
			"data: {}\n\n"
		svc, account := rawRelayTestSetup(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, sse)
		})
		reqBody := []byte(`{"model":"gpt-6.3-astra","max_tokens":128,"stream":true,"speed":"fast","messages":[{"role":"user","content":"hi"}]}`)
		c, rec, body := rawRelayTestContext(t, context.Background(), "/v1/messages", reqBody, "", nil)

		result, err := svc.ForwardAsAnthropic(context.Background(), c, account, body, "", "gpt-6.3-astra")
		require.NoError(t, err)
		require.NotNil(t, result)
		require.Equal(t, sse, rec.Body.String(), "synthetic event type must only affect sideband parsing, never downstream bytes")
		require.Equal(t, "msg_cpr_ev", result.ResponseID)
		require.Equal(t, "gpt-6.3-astra", result.UpstreamResponseModel)
		require.Equal(t, "fast", result.UpstreamResponseServiceTier)
		require.Equal(t, 500, result.Usage.InputTokens)
		require.Equal(t, 400, result.Usage.CacheReadInputTokens)
		require.Equal(t, 50, result.Usage.OutputTokens)
	})

	t.Run("sse message_start followed by error event preserves partial usage and returns non-account-fault error", func(t *testing.T) {
		sse := "" +
			"event: message_start\n" +
			"data: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_cpr_err\",\"model\":\"gpt-6.3-astra\",\"usage\":{\"input_tokens\":100,\"cache_read_input_tokens\":400,\"output_tokens\":1}}}\n\n" +
			"event: error\n" +
			"data: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"upstream overloaded\"}}\n\n"
		svc, account := rawRelayTestSetup(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, sse)
		})
		reqBody := []byte(`{"model":"gpt-6.3-astra","max_tokens":128,"stream":true,"messages":[{"role":"user","content":"hi"}]}`)
		c, rec, body := rawRelayTestContext(t, context.Background(), "/v1/messages", reqBody, "", nil)

		result, err := svc.ForwardAsAnthropic(context.Background(), c, account, body, "", "gpt-6.3-astra")
		require.Error(t, err)
		require.True(t, errors.Is(err, ErrOpenAIRawRelayNotAccountFault), "CPR stream error must not trigger account fault")
		var failoverErr *UpstreamFailoverError
		require.False(t, errors.As(err, &failoverErr), "CPR stream error must not trigger failover")
		require.True(t, IsResponseCommitted(c), "committed stream error must prevent handler fallback write")
		require.Equal(t, sse, rec.Body.String())
		require.NotNil(t, result)
		require.Equal(t, "msg_cpr_err", result.ResponseID)
		require.Equal(t, 500, result.Usage.InputTokens)
		require.Equal(t, 400, result.Usage.CacheReadInputTokens)
		require.Equal(t, 1, result.Usage.OutputTokens)
		require.NotNil(t, result.FirstTokenMs)
	})

	t.Run("sse json-only error frame without event line skips first frame and returns error", func(t *testing.T) {
		sse := "data: {\"type\":\"error\",\"error\":{\"type\":\"api_error\",\"message\":\"boom\"}}\n\n"
		svc, account := rawRelayTestSetup(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, sse)
		})
		reqBody := []byte(`{"model":"gpt-6.3-astra","max_tokens":128,"stream":true,"messages":[{"role":"user","content":"hi"}]}`)
		c, rec, body := rawRelayTestContext(t, context.Background(), "/v1/messages", reqBody, "", nil)

		result, err := svc.ForwardAsAnthropic(context.Background(), c, account, body, "", "gpt-6.3-astra")
		require.Error(t, err)
		require.True(t, errors.Is(err, ErrOpenAIRawRelayNotAccountFault))
		require.True(t, IsResponseCommitted(c))
		require.Equal(t, sse, rec.Body.String())
		require.NotNil(t, result)
		require.Nil(t, result.FirstTokenMs, "JSON-only error event must not be counted as first token")
	})

	t.Run("sse event error with non-error top-level json type still fails without first frame", func(t *testing.T) {
		sse := "event: error\ndata: {\"type\":\"overloaded_error\",\"message\":\"Overloaded\"}\n\n"
		svc, account := rawRelayTestSetup(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, sse)
		})
		reqBody := []byte(`{"model":"gpt-6.3-astra","max_tokens":128,"stream":true,"messages":[{"role":"user","content":"hi"}]}`)
		c, rec, body := rawRelayTestContext(t, context.Background(), "/v1/messages", reqBody, "", nil)

		result, err := svc.ForwardAsAnthropic(context.Background(), c, account, body, "", "gpt-6.3-astra")
		require.Error(t, err)
		require.True(t, errors.Is(err, ErrOpenAIRawRelayNotAccountFault))
		require.True(t, IsResponseCommitted(c))
		require.Equal(t, sse, rec.Body.String())
		require.NotNil(t, result)
		require.Nil(t, result.FirstTokenMs, "explicit event: error must not be counted as first token even when payload type != error")
	})

	t.Run("sse buffered error event without trailing blank line on unexpected EOF preserves cyber policy and non-account-fault", func(t *testing.T) {
		sse := "" +
			"event: message_start\n" +
			"data: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_cpr_ueof\",\"model\":\"gpt-6.3-astra\",\"usage\":{\"input_tokens\":100,\"cache_creation_input_tokens\":20,\"cache_read_input_tokens\":800,\"output_tokens\":7}}}\n\n" +
			"event: error\n" +
			"data: {\"type\":\"error\",\"error\":{\"code\":\"cyber_policy\",\"message\":\"policy blocked\"}}"

		account := newCPRTestAccount()
		account.Credentials["base_url"] = "https://cpr.example.com"
		svc := &OpenAIGatewayService{
			cfg: cprTestConfig(),
			httpUpstream: cprUnexpectedEOFUpstreamStub{
				body: sse,
				err:  io.ErrUnexpectedEOF,
			},
		}
		reqBody := []byte(`{"model":"gpt-6.3-astra","max_tokens":128,"stream":true,"messages":[{"role":"user","content":"hi"}]}`)
		c, rec, body := rawRelayTestContext(t, context.Background(), "/v1/messages", reqBody, "", nil)

		result, err := svc.ForwardAsAnthropic(context.Background(), c, account, body, "", "gpt-6.3-astra")
		require.Error(t, err)
		require.True(t, errors.Is(err, ErrOpenAIRawRelayNotAccountFault), "buffered error before unexpected EOF must keep CPR non-account-fault semantics")
		var failoverErr *UpstreamFailoverError
		require.False(t, errors.As(err, &failoverErr))
		require.True(t, IsResponseCommitted(c))
		require.Equal(t, sse, rec.Body.String())
		require.NotNil(t, result)
		require.Equal(t, "msg_cpr_ueof", result.ResponseID)
		require.Equal(t, 920, result.Usage.InputTokens)
		require.Equal(t, 20, result.Usage.CacheCreationInputTokens)
		require.Equal(t, 800, result.Usage.CacheReadInputTokens)
		require.Equal(t, 7, result.Usage.OutputTokens)

		mark := GetOpsCyberPolicy(c)
		require.NotNil(t, mark, "buffered cyber_policy error event must be marked even on unexpected EOF")
		require.Equal(t, "cyber_policy", mark.Code)
		require.Equal(t, "policy blocked", mark.Message)
		require.Equal(t, 920, mark.UpstreamInTok)
		require.Equal(t, 7, mark.UpstreamOutTok)
	})

	t.Run("sse normal EOF without trailing blank line flushes final usage frame", func(t *testing.T) {
		sse := "" +
			"event: message_start\n" +
			"data: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_cpr_eof\",\"model\":\"gpt-6.3-astra\",\"usage\":{\"input_tokens\":100,\"cache_read_input_tokens\":400,\"speed\":\"fast\"}}}\n\n" +
			"event: message_delta\n" +
			"data: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":55}}"
		svc, account := rawRelayTestSetup(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, sse)
		})
		reqBody := []byte(`{"model":"gpt-6.3-astra","max_tokens":128,"stream":true,"speed":"fast","messages":[{"role":"user","content":"hi"}]}`)
		c, rec, body := rawRelayTestContext(t, context.Background(), "/v1/messages", reqBody, "", nil)

		result, err := svc.ForwardAsAnthropic(context.Background(), c, account, body, "", "gpt-6.3-astra")
		require.NoError(t, err)
		require.NotNil(t, result)
		require.Equal(t, sse, rec.Body.String())
		require.Equal(t, "msg_cpr_eof", result.ResponseID)
		require.Equal(t, 500, result.Usage.InputTokens)
		require.Equal(t, 400, result.Usage.CacheReadInputTokens)
		require.Equal(t, 55, result.Usage.OutputTokens)
	})

	t.Run("sse explicit event error with empty data on unexpected EOF still returns non-account-fault error", func(t *testing.T) {
		sse := "event: error\ndata:"
		account := newCPRTestAccount()
		account.Credentials["base_url"] = "https://cpr.example.com"
		svc := &OpenAIGatewayService{
			cfg: cprTestConfig(),
			httpUpstream: cprUnexpectedEOFUpstreamStub{
				body: sse,
				err:  io.ErrUnexpectedEOF,
			},
		}
		reqBody := []byte(`{"model":"gpt-6.3-astra","max_tokens":128,"stream":true,"messages":[{"role":"user","content":"hi"}]}`)
		c, rec, body := rawRelayTestContext(t, context.Background(), "/v1/messages", reqBody, "", nil)

		result, err := svc.ForwardAsAnthropic(context.Background(), c, account, body, "", "gpt-6.3-astra")
		require.Error(t, err)
		require.True(t, errors.Is(err, ErrOpenAIRawRelayNotAccountFault))
		require.True(t, IsResponseCommitted(c))
		require.Equal(t, sse, rec.Body.String())
		require.NotNil(t, result)
		require.Nil(t, result.FirstTokenMs)
	})

	t.Run("sse truncated non-error json at normal EOF does not pollute usage", func(t *testing.T) {
		sse := "" +
			"event: message_start\n" +
			"data: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_cpr_trunc\",\"model\":\"gpt-6.3-astra\",\"usage\":{\"input_tokens\":100,\"cache_read_input_tokens\":400,\"output_tokens\":7}}}\n\n" +
			"event: message_delta\n" +
			"data: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":55},\"delta\":"
		svc, account := rawRelayTestSetup(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, sse)
		})
		reqBody := []byte(`{"model":"gpt-6.3-astra","max_tokens":128,"stream":true,"messages":[{"role":"user","content":"hi"}]}`)
		c, rec, body := rawRelayTestContext(t, context.Background(), "/v1/messages", reqBody, "", nil)

		result, err := svc.ForwardAsAnthropic(context.Background(), c, account, body, "", "gpt-6.3-astra")
		require.NoError(t, err)
		require.NotNil(t, result)
		require.Equal(t, sse, rec.Body.String())
		require.Equal(t, 500, result.Usage.InputTokens)
		require.Equal(t, 400, result.Usage.CacheReadInputTokens)
		require.Equal(t, 7, result.Usage.OutputTokens, "truncated JSON frame must not overwrite valid usage")
	})

	t.Run("sse unexpected EOF without error preserves transport error and clientGone classification", func(t *testing.T) {
		sse := "" +
			"event: message_start\n" +
			"data: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_cpr_drop\",\"model\":\"gpt-6.3-astra\",\"usage\":{\"input_tokens\":100,\"output_tokens\":3}}}\n\n" +
			"event: message_delta\n" +
			"data: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":99},\"delta\":"

		t.Run("client online reports transport error", func(t *testing.T) {
			account := newCPRTestAccount()
			account.Credentials["base_url"] = "https://cpr.example.com"
			svc := &OpenAIGatewayService{
				cfg: cprTestConfig(),
				httpUpstream: cprUnexpectedEOFUpstreamStub{
					body: sse,
					err:  io.ErrUnexpectedEOF,
				},
			}
			reqBody := []byte(`{"model":"gpt-6.3-astra","max_tokens":128,"stream":true,"messages":[{"role":"user","content":"hi"}]}`)
			c, _, body := rawRelayTestContext(t, context.Background(), "/v1/messages", reqBody, "", nil)

			result, err := svc.ForwardAsAnthropic(context.Background(), c, account, body, "", "gpt-6.3-astra")
			require.Error(t, err)
			require.ErrorIs(t, err, io.ErrUnexpectedEOF)
			require.False(t, errors.Is(err, ErrOpenAIRawRelayNotAccountFault))
			require.NotNil(t, result)
			require.False(t, result.ClientDisconnect)
			require.Equal(t, 100, result.Usage.InputTokens)
			require.Equal(t, 3, result.Usage.OutputTokens)
		})

		t.Run("client canceled marks ClientDisconnect", func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			account := newCPRTestAccount()
			account.Credentials["base_url"] = "https://cpr.example.com"
			svc := &OpenAIGatewayService{
				cfg: cprTestConfig(),
				httpUpstream: cprUnexpectedEOFUpstreamStub{
					body:       sse,
					err:        context.Canceled,
					onAfterBuf: cancel,
				},
			}
			reqBody := []byte(`{"model":"gpt-6.3-astra","max_tokens":128,"stream":true,"messages":[{"role":"user","content":"hi"}]}`)
			c, _, body := rawRelayTestContext(t, ctx, "/v1/messages", reqBody, "", nil)

			result, err := svc.ForwardAsAnthropic(ctx, c, account, body, "", "gpt-6.3-astra")
			require.Error(t, err)
			require.NotNil(t, result)
			require.True(t, result.ClientDisconnect)
			require.Equal(t, 100, result.Usage.InputTokens)
			require.Equal(t, 3, result.Usage.OutputTokens)
		})
	})

	t.Run("request tier priority and multi-value anthropic-beta header", func(t *testing.T) {
		tests := []struct {
			name       string
			model      string
			reqBody    string
			betaValues []string
			respBody   string
			wantTier   string
		}{
			{
				name:     "service_tier auto does not shadow speed fast",
				model:    "gpt-6.3-astra",
				reqBody:  `{"model":"gpt-6.3-astra","max_tokens":128,"service_tier":"auto","speed":"fast","messages":[{"role":"user","content":"hi"}]}`,
				respBody: `{"id":"msg_auto_fast","type":"message","model":"gpt-6.3-astra","usage":{"input_tokens":1000,"output_tokens":500,"speed":"fast"}}`,
				wantTier: "priority",
			},
			{
				name:       "service_tier auto does not shadow BetaFastMode header",
				model:      "gpt-6.3-astra",
				reqBody:    `{"model":"gpt-6.3-astra","max_tokens":128,"service_tier":"auto","messages":[{"role":"user","content":"hi"}]}`,
				betaValues: []string{claude.BetaFastMode},
				respBody:   `{"id":"msg_auto_beta","type":"message","model":"gpt-6.3-astra","usage":{"input_tokens":1000,"output_tokens":500,"speed":"fast"}}`,
				wantTier:   "priority",
			},
			{
				name:       "multi-value anthropic-beta recognizes BetaFastMode in second header",
				model:      "gpt-6.3-astra",
				reqBody:    `{"model":"gpt-6.3-astra","max_tokens":128,"messages":[{"role":"user","content":"hi"}]}`,
				betaValues: []string{"prompt-caching-2024-07-31", "interleaved-thinking-2025-05-14, " + claude.BetaFastMode},
				respBody:   `{"id":"msg_multi_beta","type":"message","model":"gpt-6.3-astra","usage":{"input_tokens":1000,"output_tokens":500,"speed":"fast"}}`,
				wantTier:   "priority",
			},
			{
				name:       "explicit speed standard overrides BetaFastMode gate header",
				model:      "gpt-6.3-astra",
				reqBody:    `{"model":"gpt-6.3-astra","max_tokens":128,"speed":"standard","messages":[{"role":"user","content":"hi"}]}`,
				betaValues: []string{claude.BetaFastMode},
				respBody:   `{"id":"msg_std_beta","type":"message","model":"gpt-6.3-astra","usage":{"input_tokens":1000,"output_tokens":500}}`,
				wantTier:   "",
			},
			{
				name:     "explicit service_tier ultrafast keeps precedence over speed fast",
				model:    "gpt-6.2-sol",
				reqBody:  `{"model":"gpt-6.2-sol","max_tokens":128,"service_tier":"ultrafast","speed":"fast","messages":[{"role":"user","content":"hi"}]}`,
				respBody: `{"id":"msg_ultra_fast","type":"message","model":"gpt-6.2-sol","usage":{"input_tokens":1000,"output_tokens":500}}`,
				wantTier: "ultrafast",
			},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				svc, account := rawRelayTestSetup(t, func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, tt.respBody)
				})
				c, _, body := rawRelayTestContext(t, context.Background(), "/v1/messages", []byte(tt.reqBody), "", nil)
				for _, beta := range tt.betaValues {
					c.Request.Header.Add("anthropic-beta", beta)
				}

				result, err := svc.ForwardAsAnthropic(context.Background(), c, account, body, "", tt.model)
				require.NoError(t, err)
				require.NotNil(t, result)

				usageRepo := &openAIRecordUsageLogRepoStub{inserted: true}
				billingSvc := newOpenAIRecordUsageServiceForTest(
					usageRepo,
					&openAIRecordUsageUserRepoStub{},
					&openAIRecordUsageSubRepoStub{},
					nil,
				)
				err = billingSvc.RecordUsage(context.Background(), &OpenAIRecordUsageInput{
					Result:  result,
					APIKey:  &APIKey{ID: 1044},
					User:    &User{ID: 2044},
					Account: account,
				})
				require.NoError(t, err)
				require.NotNil(t, usageRepo.lastLog)

				tokens := UsageTokens{InputTokens: 1000, OutputTokens: 500}
				if tt.wantTier == "" {
					require.Nil(t, usageRepo.lastLog.ServiceTier)
					baseCost, err := billingSvc.billingService.CalculateCost(tt.model, tokens, 1.0)
					require.NoError(t, err)
					require.InDelta(t, baseCost.TotalCost, usageRepo.lastLog.TotalCost, 1e-10)
				} else {
					require.NotNil(t, usageRepo.lastLog.ServiceTier)
					require.Equal(t, tt.wantTier, *usageRepo.lastLog.ServiceTier)
					wantCost, err := billingSvc.billingService.CalculateCostWithServiceTier(tt.model, tokens, 1.0, tt.wantTier)
					require.NoError(t, err)
					require.InDelta(t, wantCost.TotalCost, usageRepo.lastLog.TotalCost, 1e-10)
				}
			})
		}
	})
}

func TestRawRelayResponsesMessagesSubpathStaysOpenAIProtocol(t *testing.T) {
	paths := []string{"/v1/responses/messages", "/v1/responses/abc/messages"}
	modes := []struct {
		name      string
		isAPIKey  bool
		isStream  bool
		mediaType string
		respBody  string
	}{
		{
			name:      "cpr json",
			isAPIKey:  false,
			isStream:  false,
			mediaType: "application/json",
			respBody:  `{"id":"resp_sub_cpr_json","model":"gpt-6.3-astra","service_tier":"default","usage":{"input_tokens":1000,"input_tokens_details":{"cached_tokens":400},"output_tokens":500}}`,
		},
		{
			name:      "cpr sse",
			isAPIKey:  false,
			isStream:  true,
			mediaType: "text/event-stream",
			respBody:  "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_sub_cpr_sse\",\"model\":\"gpt-6.3-astra\",\"service_tier\":\"default\",\"usage\":{\"input_tokens\":1000,\"input_tokens_details\":{\"cached_tokens\":400}," + `"output_tokens":500}}}` + "\n\n",
		},
		{
			name:      "apikey raw relay json",
			isAPIKey:  true,
			isStream:  false,
			mediaType: "application/json",
			respBody:  `{"id":"resp_sub_key_json","model":"gpt-6.3-astra","service_tier":"default","usage":{"input_tokens":1000,"input_tokens_details":{"cached_tokens":400},"output_tokens":500}}`,
		},
		{
			name:      "apikey raw relay sse",
			isAPIKey:  true,
			isStream:  true,
			mediaType: "text/event-stream",
			respBody:  "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_sub_key_sse\",\"model\":\"gpt-6.3-astra\",\"service_tier\":\"default\",\"usage\":{\"input_tokens\":1000,\"input_tokens_details\":{\"cached_tokens\":400}," + `"output_tokens":500}}}` + "\n\n",
		},
	}

	for _, path := range paths {
		for _, m := range modes {
			t.Run(path+"/"+m.name, func(t *testing.T) {
				svc, account := rawRelayTestSetup(t, func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", m.mediaType)
					_, _ = io.WriteString(w, m.respBody)
				})
				if m.isAPIKey {
					account.Type = AccountTypeAPIKey
					account.Extra = map[string]any{openAIRawRelayExtraKey: true}
				}
				reqBody := []byte(`{"model":"gpt-6.3-astra","service_tier":"priority","input":"hi"}`)
				c, _, body := rawRelayTestContext(t, context.Background(), path, reqBody, "", nil)

				result, err := svc.Forward(context.Background(), c, account, body)
				require.NoError(t, err)
				require.NotNil(t, result)
				require.Equal(t, 1000, result.Usage.InputTokens, "must parse OpenAI usage, not Anthropic usage")
				require.Equal(t, 400, result.Usage.CacheReadInputTokens, "must parse OpenAI input_tokens_details.cached_tokens")
				require.Equal(t, 500, result.Usage.OutputTokens)
				require.Equal(t, "default", result.UpstreamResponseServiceTier, "must parse OpenAI service_tier")
				require.NotEmpty(t, result.ResponseID)
			})
		}
	}
}

func TestCPRDelegationWSMultiTurnServiceTierBilling(t *testing.T) {
	type wsTurnBillingOutcome struct {
		turn int
		log  *UsageLog
		err  error
	}
	outcomeCh := make(chan wsTurnBillingOutcome, 4)

	accountForBilling := newCPRTestAccount()
	billingSvc := newOpenAIRecordUsageServiceForTest(
		&openAIRecordUsageLogRepoStub{inserted: true},
		&openAIRecordUsageUserRepoStub{},
		&openAIRecordUsageSubRepoStub{},
		nil,
	)

	firstFrame := `{"type":"response.create","model":"gpt-6.3-astra","service_tier":"priority","input":"turn1"}`
	h := startRawRelayWS(t, nil, http.Header{}, firstFrame, func(_ *rawRelayWSHookLog, _ *gin.Context) *OpenAIWSIngressHooks {
		return &OpenAIWSIngressHooks{
			InitialRequestModel: "gpt-6.3-astra",
			AfterTurn: func(turn int, result *OpenAIForwardResult, _ error) {
				repo := &openAIRecordUsageLogRepoStub{inserted: true}
				svc := newOpenAIRecordUsageServiceForTest(
					repo,
					&openAIRecordUsageUserRepoStub{},
					&openAIRecordUsageSubRepoStub{},
					nil,
				)
				err := svc.RecordUsage(context.Background(), &OpenAIRecordUsageInput{
					Result:  result,
					APIKey:  &APIKey{ID: 1050},
					User:    &User{ID: 2050},
					Account: accountForBilling,
				})
				outcomeCh <- wsTurnBillingOutcome{turn: turn, log: repo.lastLog, err: err}
			},
		}
	})

	upConn := rawRelayRecv(t, h.upstream.conns)
	turns := []struct {
		sendFrame    string
		upstreamResp string
		model        string
		wantTier     string
	}{
		{
			sendFrame:    "",
			upstreamResp: `{"type":"response.completed","response":{"id":"resp_ws_1","model":"gpt-6.3-astra","service_tier":"default","usage":{"input_tokens":1000,"output_tokens":500}}}`,
			model:        "gpt-6.3-astra",
			wantTier:     "priority",
		},
		{
			sendFrame:    `{"type":"response.create","model":"gpt-6.3-astra","input":"turn2"}`,
			upstreamResp: `{"type":"response.completed","response":{"id":"resp_ws_2","model":"gpt-6.3-astra","service_tier":"default","usage":{"input_tokens":1000,"output_tokens":500}}}`,
			model:        "gpt-6.3-astra",
			wantTier:     "",
		},
		{
			sendFrame:    `{"type":"response.create","model":"gpt-6.2-sol","service_tier":"ultrafast","input":"turn3"}`,
			upstreamResp: `{"type":"response.completed","response":{"id":"resp_ws_3","model":"gpt-6.2-sol","service_tier":"default","usage":{"input_tokens":1000,"output_tokens":500}}}`,
			model:        "gpt-6.2-sol",
			wantTier:     "ultrafast",
		},
		{
			sendFrame:    `{"type":"response.create","model":"gpt-6.3-astra","service_tier":"priority","input":"turn4"}`,
			upstreamResp: `{"type":"response.completed","response":{"id":"resp_ws_4","model":"gpt-6.3-astra","service_tier":"standard","usage":{"input_tokens":1000,"output_tokens":500}}}`,
			model:        "gpt-6.3-astra",
			wantTier:     "standard",
		},
	}

	recorded := make([]*UsageLog, 0, len(turns))
	for i, tc := range turns {
		if tc.sendFrame != "" {
			h.send(t, h.client, tc.sendFrame)
		}
		_ = rawRelayRecv(t, h.upstream.frames)
		h.send(t, upConn, tc.upstreamResp)
		_ = h.clientReads(t)
		select {
		case outcome := <-outcomeCh:
			require.Equal(t, i+1, outcome.turn)
			require.NoError(t, outcome.err)
			recorded = append(recorded, outcome.log)
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for turn %d billing", i+1)
		}
	}

	_ = h.client.CloseNow()
	require.Len(t, recorded, 4)

	tokens := UsageTokens{InputTokens: 1000, OutputTokens: 500}
	for i, tc := range turns {
		log := recorded[i]
		require.NotNil(t, log)
		if tc.wantTier == "" {
			require.Nil(t, log.ServiceTier, "turn %d should not leak prior turn tier", i+1)
			baseCost, err := billingSvc.billingService.CalculateCost(tc.model, tokens, 1.0)
			require.NoError(t, err)
			require.InDelta(t, baseCost.TotalCost, log.TotalCost, 1e-10, "turn %d", i+1)
		} else {
			require.NotNil(t, log.ServiceTier, "turn %d", i+1)
			require.Equal(t, tc.wantTier, *log.ServiceTier, "turn %d", i+1)
			wantCost, err := billingSvc.billingService.CalculateCostWithServiceTier(tc.model, tokens, 1.0, tc.wantTier)
			require.NoError(t, err)
			require.InDelta(t, wantCost.TotalCost, log.TotalCost, 1e-10, "turn %d", i+1)
		}
	}
}

type cprUnexpectedEOFUpstreamStub struct {
	body       string
	err        error
	onAfterBuf func()
}

func (s cprUnexpectedEOFUpstreamStub) Do(_ *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       &cprErrAfterBodyReadCloser{buf: bytes.NewBufferString(s.body), err: s.err, onAfterBuf: s.onAfterBuf},
	}, nil
}

func (s cprUnexpectedEOFUpstreamStub) DoWithTLS(req *http.Request, proxyURL string, accountID int64, concurrency int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return s.Do(req, proxyURL, accountID, concurrency)
}

type cprErrAfterBodyReadCloser struct {
	buf        *bytes.Buffer
	err        error
	onAfterBuf func()
}

func (r *cprErrAfterBodyReadCloser) Read(p []byte) (int, error) {
	if r.buf.Len() > 0 {
		return r.buf.Read(p)
	}
	if r.onAfterBuf != nil {
		r.onAfterBuf()
		r.onAfterBuf = nil
	}
	return 0, r.err
}

func (r *cprErrAfterBodyReadCloser) Close() error { return nil }
