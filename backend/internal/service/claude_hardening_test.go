package service

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/claude"
	"github.com/Wei-Shaw/sub2api/internal/pkg/dubias"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestClaudeOAuthMimicHeaders_PreservesPerAccountPersonaAndMatchesBilling(t *testing.T) {
	gin.SetMode(gin.TestMode)

	for _, endpoint := range []string{"messages", "count_tokens"} {
		t.Run(endpoint, func(t *testing.T) {
			resetGatewayForwardingSettingsCacheForTest(t)

			cachedFP := &Fingerprint{
				ClientID:                "a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2",
				UserAgent:               "claude-cli/2.1.330 (external, cli)",
				StainlessLang:           "js",
				StainlessPackageVersion: "0.95.1",
				StainlessOS:             "MacOS",
				StainlessArch:           "arm64",
				StainlessRuntime:        "node",
				StainlessRuntimeVersion: "v24.4.0",
				UpdatedAt:               time.Now().Unix(),
			}
			svc := &GatewayService{
				cfg:             &config.Config{},
				identityService: NewIdentityService(&stubIdentityCache{fingerprint: cachedFP}),
			}
			account := &Account{
				ID:       701,
				Platform: PlatformAnthropic,
				Type:     AccountTypeOAuth,
				Extra:    map[string]any{"account_uuid": "acc-uuid-701"},
			}

			body := []byte(`{"model":"claude-sonnet-4-6","system":[{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1.81.000; cc_entrypoint=cli;"},{"type":"text","text":"You are Claude Code."}],"messages":[{"role":"user","content":"Analyze concurrency bottlenecks in worker pool"}]}`)
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
			c.Request.Header.Set("User-Agent", "third-party-agent/1.0")

			var (
				req      *http.Request
				wireBody []byte
				err      error
			)
			if endpoint == "messages" {
				req, wireBody, err = svc.buildUpstreamRequest(context.Background(), c, account, body, "oauth-tok", "oauth", "claude-sonnet-4-6", true, true)
			} else {
				req, wireBody, err = svc.buildCountTokensRequest(context.Background(), c, account, body, "oauth-tok", "oauth", "claude-sonnet-4-6", true)
			}
			require.NoError(t, err)
			defer func() { _ = req.Body.Close() }()

			// C-1: per-account cached X-Stainless-* persona headers must be preserved, NOT overwritten to Linux/arm64/0.94.0/v24.3.0.
			require.Equal(t, "MacOS", getHeaderRaw(req.Header, "X-Stainless-OS"))
			require.Equal(t, []string{"MacOS"}, req.Header["X-Stainless-OS"])
			require.Equal(t, "arm64", getHeaderRaw(req.Header, "X-Stainless-Arch"))
			require.Equal(t, "0.95.1", getHeaderRaw(req.Header, "X-Stainless-Package-Version"))
			require.Equal(t, "v24.4.0", getHeaderRaw(req.Header, "X-Stainless-Runtime-Version"))
			require.Equal(t, "js", getHeaderRaw(req.Header, "X-Stainless-Lang"))
			require.Equal(t, "node", getHeaderRaw(req.Header, "X-Stainless-Runtime"))

			// Forced mimicry headers remain intact.
			require.Equal(t, "cli", getHeaderRaw(req.Header, "x-app"))
			require.Equal(t, "application/json", getHeaderRaw(req.Header, "Accept"))
			require.Equal(t, "true", getHeaderRaw(req.Header, "anthropic-dangerous-direct-browser-access"))
			require.NotEmpty(t, getHeaderRaw(req.Header, "x-client-request-id"))
			if endpoint == "messages" {
				require.Equal(t, "stream", getHeaderRaw(req.Header, "x-stainless-helper-method"))
			}

			// C-5: Node/undici fetch wire headers present.
			require.Equal(t, "*", getHeaderRaw(req.Header, "accept-language"))
			require.Equal(t, "cors", getHeaderRaw(req.Header, "sec-fetch-mode"))
			require.Equal(t, "br, gzip, deflate", getHeaderRaw(req.Header, "accept-encoding"))

			// Billing cc_version must match outbound User-Agent 100%.
			wireUA := getHeaderRaw(req.Header, "User-Agent")
			require.Equal(t, claude.DefaultUserAgent(), wireUA)
			ver := ExtractCLIVersion(wireUA)
			expectedFP := computeClaudeCodeFingerprint(wireBody, ver)
			require.Contains(t, gjson.GetBytes(wireBody, "system.0.text").String(), "cc_version="+ver+"."+expectedFP+";")
		})
	}
}

func TestClaudeOAuthMimic_DistinctFingerprintAndSessionIDForSameSystemPrompt(t *testing.T) {
	gin.SetMode(gin.TestMode)

	sharedSystem := "You are a strict Go code reviewer focusing on concurrency safety and error handling."
	promptA := "Please inspect our connection pool leak under high HTTP/2 stream churn."
	promptB := "Write a deterministic backoff scheduler for rate-limited webhook workers."

	ccFPRe := regexp.MustCompile(`cc_version=\d+\.\d+\.\d+\.([0-9a-fA-F]{3});`)

	t.Run("Forward messages path", func(t *testing.T) {
		resetGatewayForwardingSettingsCacheForTest(t)

		cache := &stubIdentityCache{fingerprint: &Fingerprint{
			ClientID:  "1111111111111111111111111111111111111111111111111111111111111111",
			UserAgent: claude.DefaultUserAgent(),
			UpdatedAt: time.Now().Unix(),
		}}
		account := &Account{
			ID:          702,
			Name:        "oauth-c2-test",
			Platform:    PlatformAnthropic,
			Type:        AccountTypeOAuth,
			Concurrency: 1,
			Credentials: map[string]any{"access_token": "oauth-token"},
			Extra:       map[string]any{"account_uuid": "acc-uuid-702"},
			Status:      StatusActive,
			Schedulable: true,
		}

		runOne := func(userPrompt string) (*http.Request, []byte) {
			upstream := &anthropicHTTPUpstreamRecorder{resp: &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"id":"msg_c2","type":"message","role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":10,"output_tokens":5}}`)),
			}}
			svc := &GatewayService{
				cfg:              &config.Config{Gateway: config.GatewayConfig{MaxLineSize: defaultMaxLineSize}},
				httpUpstream:     upstream,
				identityService:  NewIdentityService(cache),
				rateLimitService: &RateLimitService{},
			}
			rawBody, err := json.Marshal(map[string]any{
				"model":      "claude-sonnet-4-6",
				"max_tokens": 128,
				"system":     sharedSystem,
				"messages":   []map[string]any{{"role": "user", "content": userPrompt}},
			})
			require.NoError(t, err)
			parsed, err := ParseGatewayRequest(NewRequestBodyRef(rawBody), PlatformAnthropic)
			require.NoError(t, err)

			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
			c.Request.Header.Set("User-Agent", "custom-client/1.0")

			_, err = svc.Forward(context.Background(), c, account, parsed)
			require.NoError(t, err)
			return upstream.lastReq, upstream.lastBody
		}

		reqA, bodyA := runOne(promptA)
		reqB, bodyB := runOne(promptB)

		for _, tc := range []struct {
			prompt string
			req    *http.Request
			body   []byte
		}{
			{promptA, reqA, bodyA},
			{promptB, reqB, bodyB},
		} {
			require.NotContains(t, string(tc.body), "[System Instructions]")
			require.NotContains(t, string(tc.body), "Understood. I will follow these instructions.")
			require.Equal(t, tc.prompt, gjson.GetBytes(tc.body, "messages.0.content.0.text").String())
			require.Equal(t, sharedSystem, gjson.GetBytes(tc.body, "messages.0.content.1.text").String())

			billingText := gjson.GetBytes(tc.body, "system.0.text").String()
			ver := ExtractCLIVersion(getHeaderRaw(tc.req.Header, "User-Agent"))
			expectedFP := computeClaudeCodeFingerprint(tc.body, ver)
			require.Contains(t, billingText, "cc_version="+ver+"."+expectedFP+";")
		}

		matchA := ccFPRe.FindStringSubmatch(gjson.GetBytes(bodyA, "system.0.text").String())
		matchB := ccFPRe.FindStringSubmatch(gjson.GetBytes(bodyB, "system.0.text").String())
		require.Len(t, matchA, 2)
		require.Len(t, matchB, 2)
		require.NotEqual(t, matchA[1], matchB[1], "distinct user prompts with identical system prompt must produce distinct cc_version.{fp}")

		uidA := ParseMetadataUserID(gjson.GetBytes(bodyA, "metadata.user_id").String())
		uidB := ParseMetadataUserID(gjson.GetBytes(bodyB, "metadata.user_id").String())
		require.NotNil(t, uidA)
		require.NotNil(t, uidB)
		require.NotEqual(t, uidA.SessionID, uidB.SessionID, "distinct user prompts with identical system prompt must produce distinct session_id")
		require.Equal(t, uidA.SessionID, getHeaderRaw(reqA.Header, "X-Claude-Code-Session-Id"))
		require.Equal(t, uidB.SessionID, getHeaderRaw(reqB.Header, "X-Claude-Code-Session-Id"))
		require.NotEqual(t, getHeaderRaw(reqA.Header, "X-Claude-Code-Session-Id"), getHeaderRaw(reqB.Header, "X-Claude-Code-Session-Id"))
	})

	t.Run("applyClaudeCodeOAuthMimicryToBody path", func(t *testing.T) {
		cache := &stubIdentityCache{fingerprint: &Fingerprint{
			ClientID:  "2222222222222222222222222222222222222222222222222222222222222222",
			UserAgent: claude.DefaultUserAgent(),
			UpdatedAt: time.Now().Unix(),
		}}
		svc := &GatewayService{
			cfg:             &config.Config{},
			identityService: NewIdentityService(cache),
		}
		account := &Account{
			ID:       703,
			Platform: PlatformAnthropic,
			Type:     AccountTypeOAuth,
			Extra:    map[string]any{"account_uuid": "acc-uuid-703"},
		}
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

		rawA, _ := json.Marshal(map[string]any{
			"model":    "claude-sonnet-4-6",
			"system":   sharedSystem,
			"messages": []map[string]any{{"role": "user", "content": promptA}},
		})
		rawB, _ := json.Marshal(map[string]any{
			"model":    "claude-sonnet-4-6",
			"system":   sharedSystem,
			"messages": []map[string]any{{"role": "user", "content": promptB}},
		})

		outA := svc.applyClaudeCodeOAuthMimicryToBody(context.Background(), c, account, rawA, sharedSystem, "claude-sonnet-4-6")
		outB := svc.applyClaudeCodeOAuthMimicryToBody(context.Background(), c, account, rawB, sharedSystem, "claude-sonnet-4-6")

		matchA := ccFPRe.FindStringSubmatch(gjson.GetBytes(outA, "system.0.text").String())
		matchB := ccFPRe.FindStringSubmatch(gjson.GetBytes(outB, "system.0.text").String())
		require.Len(t, matchA, 2)
		require.Len(t, matchB, 2)
		require.NotEqual(t, matchA[1], matchB[1])

		uidA := ParseMetadataUserID(gjson.GetBytes(outA, "metadata.user_id").String())
		uidB := ParseMetadataUserID(gjson.GetBytes(outB, "metadata.user_id").String())
		require.NotNil(t, uidA)
		require.NotNil(t, uidB)
		require.NotEqual(t, uidA.SessionID, uidB.SessionID)
	})
}

func TestForwardCountTokens_OAuthMimic_CompleteMimicryAndBetaFiltering(t *testing.T) {
	gin.SetMode(gin.TestMode)
	resetGatewayForwardingSettingsCacheForTest(t)

	cache := &stubIdentityCache{fingerprint: &Fingerprint{
		ClientID:                "3333333333333333333333333333333333333333333333333333333333333333",
		UserAgent:               claude.DefaultUserAgent(),
		StainlessLang:           "js",
		StainlessPackageVersion: "0.94.0",
		StainlessOS:             "Windows",
		StainlessArch:           "x64",
		StainlessRuntime:        "node",
		StainlessRuntimeVersion: "v24.3.0",
		UpdatedAt:               time.Now().Unix(),
	}}
	upstream := &anthropicHTTPUpstreamRecorder{
		resp: &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"input_tokens":88}`)),
		},
	}
	svc := &GatewayService{
		cfg:              &config.Config{Gateway: config.GatewayConfig{MaxLineSize: defaultMaxLineSize}},
		httpUpstream:     upstream,
		identityService:  NewIdentityService(cache),
		rateLimitService: &RateLimitService{},
	}
	account := &Account{
		ID:          704,
		Name:        "count-tokens-c4-test",
		Platform:    PlatformAnthropic,
		Type:        AccountTypeOAuth,
		Concurrency: 1,
		Credentials: map[string]any{"access_token": "oauth-ct-token"},
		Extra:       map[string]any{"account_uuid": "acc-uuid-704"},
		Status:      StatusActive,
		Schedulable: true,
	}

	rawBody := []byte(`{"model":"claude-sonnet-4-6","max_tokens":128,"temperature":0.7,"system":"Custom count_tokens system prompt","messages":[{"role":"user","content":"Count tokens for this message please"}]}`)
	parsed, err := ParseGatewayRequest(NewRequestBodyRef(rawBody), PlatformAnthropic)
	require.NoError(t, err)

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages/count_tokens", nil)
	c.Request.Header.Set("User-Agent", "third-party-sdk/2.0")
	c.Request.Header.Set("anthropic-beta", "arbitrary-3p-beta,"+claude.BetaStructuredOutputs)

	require.NoError(t, svc.ForwardCountTokens(context.Background(), c, account, parsed))
	require.Equal(t, http.StatusOK, rec.Code)
	require.NotNil(t, upstream.lastReq)

	// System rewritten with billing block + Claude Code prompt, real user prompt preserved first.
	sys := gjson.GetBytes(upstream.lastBody, "system").Array()
	require.Len(t, sys, 3)
	ver := ExtractCLIVersion(getHeaderRaw(upstream.lastReq.Header, "User-Agent"))
	expectedFP := computeClaudeCodeFingerprint(upstream.lastBody, ver)
	require.Contains(t, sys[0].Get("text").String(), "cc_version="+ver+"."+expectedFP+";")
	require.Equal(t, claudeCodeSystemPrompt, sys[1].Get("text").String())
	require.Equal(t, "Count tokens for this message please", gjson.GetBytes(upstream.lastBody, "messages.0.content.0.text").String())
	require.Equal(t, "Custom count_tokens system prompt", gjson.GetBytes(upstream.lastBody, "messages.0.content.1.text").String())

	// metadata.user_id injected and X-Claude-Code-Session-Id synthesized to match.
	uid := ParseMetadataUserID(gjson.GetBytes(upstream.lastBody, "metadata.user_id").String())
	require.NotNil(t, uid)
	require.Equal(t, "acc-uuid-704", uid.AccountUUID)
	require.Equal(t, cache.fingerprint.ClientID, uid.DeviceID)
	require.NotEmpty(t, uid.SessionID)
	require.Equal(t, uid.SessionID, getHeaderRaw(upstream.lastReq.Header, "X-Claude-Code-Session-Id"))

	// Generation params stripped for count_tokens endpoint.
	require.False(t, gjson.GetBytes(upstream.lastBody, "max_tokens").Exists())
	require.False(t, gjson.GetBytes(upstream.lastBody, "temperature").Exists())

	// Persona preserved & beta filtered.
	require.Equal(t, "Windows", getHeaderRaw(upstream.lastReq.Header, "X-Stainless-OS"))
	require.Equal(t, "x64", getHeaderRaw(upstream.lastReq.Header, "X-Stainless-Arch"))
	finalBeta := getHeaderRaw(upstream.lastReq.Header, "anthropic-beta")
	require.False(t, anthropicBetaTokensContains(finalBeta, "arbitrary-3p-beta"))
	require.True(t, anthropicBetaTokensContains(finalBeta, claude.BetaStructuredOutputs))
	require.True(t, anthropicBetaTokensContains(finalBeta, claude.BetaTokenCounting))
	for _, b := range claude.FullClaudeCodeMimicryBetas() {
		require.Truef(t, anthropicBetaTokensContains(finalBeta, b), "missing beta %s", b)
	}
}

func TestAccountTestService_ClaudeOAuth_ReusesCachedFingerprintAndBilling(t *testing.T) {
	gin.SetMode(gin.TestMode)

	cachedFP := &Fingerprint{
		ClientID:                "4444444444444444444444444444444444444444444444444444444444444444",
		UserAgent:               "claude-cli/2.1.335 (external, cli)",
		StainlessLang:           "js",
		StainlessPackageVersion: "0.96.0",
		StainlessOS:             "MacOS",
		StainlessArch:           "arm64",
		StainlessRuntime:        "node",
		StainlessRuntimeVersion: "v24.5.0",
		UpdatedAt:               time.Now().Unix(),
	}
	account := &Account{
		ID:          705,
		Platform:    PlatformAnthropic,
		Type:        AccountTypeOAuth,
		Concurrency: 1,
		Credentials: map[string]any{"access_token": "oauth-test-token"},
		Extra:       map[string]any{"account_uuid": "acc-uuid-705"},
	}

	upstream := &anthropicHTTPUpstreamRecorder{
		resp: &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body: io.NopCloser(strings.NewReader("data: {\"type\":\"content_block_delta\",\"delta\":{\"text\":\"anthropic ok\"}}\n\ndata: {\"type\":\"message_stop\"}\n\n")),
		},
	}
	svc := &AccountTestService{cfg: &config.Config{}, httpUpstream: upstream}
	svc.SetIdentityService(NewIdentityService(&stubIdentityCache{fingerprint: cachedFP}))

	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/api/v1/admin/accounts/705/test", nil)
	require.NoError(t, svc.applyClaudeAccountTestHeaders(nil, account, "oauth-test-token", "claude-sonnet-4-6"))
	require.NoError(t, svc.testClaudeAccountConnection(c, account, "claude-sonnet-4-6"))
	require.Contains(t, rec.Body.String(), `"success":true`)
	require.NotNil(t, upstream.lastReq)

	// Cached fingerprint & wire casing preserved.
	require.Equal(t, []string{cachedFP.UserAgent}, upstream.lastReq.Header["User-Agent"])
	require.Equal(t, []string{"MacOS"}, upstream.lastReq.Header["X-Stainless-OS"])
	require.Equal(t, []string{"arm64"}, upstream.lastReq.Header["X-Stainless-Arch"])
	require.Equal(t, []string{"0.96.0"}, upstream.lastReq.Header["X-Stainless-Package-Version"])
	require.Equal(t, []string{"v24.5.0"}, upstream.lastReq.Header["X-Stainless-Runtime-Version"])
	require.Equal(t, []string{"application/json"}, upstream.lastReq.Header["Accept"])
	require.Equal(t, []string{"stream"}, upstream.lastReq.Header["x-stainless-helper-method"])
	require.Equal(t, []string{"cli"}, upstream.lastReq.Header["x-app"])
	require.Equal(t, []string{"Bearer oauth-test-token"}, upstream.lastReq.Header["authorization"])
	require.Equal(t, []string{strings.Join(claude.FullClaudeCodeMimicryBetas(), ",")}, upstream.lastReq.Header["anthropic-beta"])
	require.NotEmpty(t, getHeaderRaw(upstream.lastReq.Header, "x-client-request-id"))

	// metadata.user_id reuses cached ClientID + account_uuid and matches X-Claude-Code-Session-Id.
	uid := ParseMetadataUserID(gjson.GetBytes(upstream.lastBody, "metadata.user_id").String())
	require.NotNil(t, uid)
	require.Equal(t, cachedFP.ClientID, uid.DeviceID)
	require.Equal(t, "acc-uuid-705", uid.AccountUUID)
	require.Equal(t, uid.SessionID, getHeaderRaw(upstream.lastReq.Header, "X-Claude-Code-Session-Id"))

	// Billing header matches wire messages[0] and cached UA version.
	ver := ExtractCLIVersion(cachedFP.UserAgent)
	expectedFP := computeClaudeCodeFingerprint(upstream.lastBody, ver)
	require.Equal(t, "x-anthropic-billing-header: cc_version="+ver+"."+expectedFP+"; cc_entrypoint=cli;", gjson.GetBytes(upstream.lastBody, "system.0.text").String())
}

func TestDubiasProbeService_ClaudeOAuth_ReusesCachedFingerprintAndBilling(t *testing.T) {
	cachedFP := &Fingerprint{
		ClientID:                "5555555555555555555555555555555555555555555555555555555555555555",
		UserAgent:               "claude-cli/2.1.340 (external, cli)",
		StainlessLang:           "js",
		StainlessPackageVersion: "0.97.0",
		StainlessOS:             "Windows",
		StainlessArch:           "x64",
		StainlessRuntime:        "node",
		StainlessRuntimeVersion: "v24.6.0",
		UpdatedAt:               time.Now().Unix(),
	}
	account := &Account{
		ID:          706,
		Name:        "claude-oauth-dubias",
		Platform:    PlatformAnthropic,
		Type:        AccountTypeOAuth,
		Concurrency: 1,
		Credentials: map[string]any{"access_token": "oauth-dubias-token"},
		Extra:       map[string]any{"account_uuid": "acc-uuid-706"},
	}

	numbersText := dubiasTestModelLikeNumbers(false, 332)
	var (
		capturedReq  *http.Request
		capturedBody []byte
	)
	upstream := &dubiasStubHTTPUpstream{
		handler: func(req *http.Request, _ string, _ int64, _ *tlsfingerprint.Profile) (*http.Response, error) {
			capturedReq = req.Clone(req.Context())
			capturedReq.Header = req.Header.Clone()
			capturedBody, _ = io.ReadAll(req.Body)
			sse := "event: message_start\n" +
				`data: {"type":"message_start","message":{"id":"msg_dubias","model":"claude-sonnet-4-6","usage":{"input_tokens":15}}}` + "\n\n" +
				"event: content_block_delta\n" +
				`data: {"type":"content_block_delta","delta":{"type":"text_delta","text":` + strconv.Quote(numbersText) + `}}` + "\n\n" +
				"event: message_stop\n" +
				`data: {"type":"message_stop"}` + "\n\n"
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader(sse)),
			}, nil
		},
	}

	det := buildOfflineDubiasDetector(t)
	svc := NewDubiasProbeService(
		&dubiasStubAccountRepo{accounts: map[int64]*Account{account.ID: account}},
		nil,
		upstream,
		nil,
		nil,
		nil,
		&config.Config{},
	)
	svc.SetIdentityService(NewIdentityService(&stubIdentityCache{fingerprint: cachedFP}))
	svc.detectorLoader = func(context.Context) (*dubias.Detector, error) { return det, nil }

	res, err := svc.RunProbe(context.Background(), account.ID, DubiasProbeRequest{Model: "claude-sonnet-4-6", Count: 1})
	require.NoError(t, err)
	require.Equal(t, 1, res.ValidChallenges)
	require.NotNil(t, capturedReq)

	// Wire casing & cached fingerprint headers.
	require.Equal(t, []string{cachedFP.UserAgent}, capturedReq.Header["User-Agent"])
	require.Equal(t, []string{"Windows"}, capturedReq.Header["X-Stainless-OS"])
	require.Equal(t, []string{"x64"}, capturedReq.Header["X-Stainless-Arch"])
	require.Equal(t, []string{"0.97.0"}, capturedReq.Header["X-Stainless-Package-Version"])
	require.Equal(t, []string{"v24.6.0"}, capturedReq.Header["X-Stainless-Runtime-Version"])
	require.Equal(t, []string{"application/json"}, capturedReq.Header["Accept"])
	require.Equal(t, []string{"application/json"}, capturedReq.Header["content-type"])
	require.Equal(t, []string{"Bearer oauth-dubias-token"}, capturedReq.Header["authorization"])
	require.Equal(t, []string{"stream"}, capturedReq.Header["x-stainless-helper-method"])
	require.Equal(t, []string{"cli"}, capturedReq.Header["x-app"])
	require.Equal(t, []string{strings.Join(claude.FullClaudeCodeMimicryBetas(), ",")}, capturedReq.Header["anthropic-beta"])
	require.NotEmpty(t, getHeaderRaw(capturedReq.Header, "x-client-request-id"))

	// metadata.user_id and billing header match wire body.
	uid := ParseMetadataUserID(gjson.GetBytes(capturedBody, "metadata.user_id").String())
	require.NotNil(t, uid)
	require.Equal(t, cachedFP.ClientID, uid.DeviceID)
	require.Equal(t, "acc-uuid-706", uid.AccountUUID)
	require.Equal(t, uid.SessionID, getHeaderRaw(capturedReq.Header, "X-Claude-Code-Session-Id"))

	ver := ExtractCLIVersion(cachedFP.UserAgent)
	expectedFP := computeClaudeCodeFingerprint(capturedBody, ver)
	require.Equal(t, "x-anthropic-billing-header: cc_version="+ver+"."+expectedFP+"; cc_entrypoint=cli;", gjson.GetBytes(capturedBody, "system.0.text").String())
	require.Equal(t, claudeCodeSystemPrompt, gjson.GetBytes(capturedBody, "system.1.text").String())
}

func TestClaudeResetCreditService_CachedFingerprintUAAndKeepAlive(t *testing.T) {
	t.Run("prefers cached fingerprint UserAgent", func(t *testing.T) {
		cachedUA := "claude-cli/2.1.350 (external, cli)"
		s := &ClaudeResetCreditService{
			accounts: resetAccountStub{&Account{
				ID:          707,
				Platform:    PlatformAnthropic,
				Type:        AccountTypeOAuth,
				Credentials: map[string]any{"scope": "user:profile"},
			}},
			tokens:        resetTokenStub{},
			identityCache: &stubIdentityCache{fingerprint: &Fingerprint{UserAgent: cachedUA}},
			now:           time.Now,
		}
		var gotReq *http.Request
		s.do = func(r *http.Request, _ string) (*http.Response, error) {
			gotReq = r
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(`{"cedar_ember":null}`)),
			}, nil
		}
		_, err := s.Query(context.Background(), 707)
		require.NoError(t, err)
		require.NotNil(t, gotReq)
		require.Equal(t, []string{cachedUA}, gotReq.Header["User-Agent"])
		for k := range gotReq.Header {
			require.False(t, strings.EqualFold(k, "content-type"), "GET request must not carry %q header", k)
		}
	})

	t.Run("default transport does not send Connection close", func(t *testing.T) {
		var connectionHeader string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			connectionHeader = r.Header.Get("Connection")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
		}))
		defer srv.Close()

		svc := NewClaudeResetCreditService(nil, nil, nil, nil)
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL, nil)
		require.NoError(t, err)
		resp, err := svc.do(req, "")
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		require.NotEqual(t, "close", strings.ToLower(connectionHeader), "reset credits client must keep-alive instead of sending Connection: close")
	})
}

func TestClaudeOAuthMimic_SystemCacheControlPreservesTTLOrder(t *testing.T) {
	body := []byte(`{
		"model":"claude-sonnet-4-6",
		"system":[{"type":"text","text":"Large static system prompt","cache_control":{"type":"ephemeral","ttl":"1h"}}],
		"messages":[{"role":"user","content":[{"type":"text","text":"Hello user prompt","cache_control":{"type":"ephemeral","ttl":"5m"}}]}]
	}`)
	parsed, err := ParseGatewayRequest(NewRequestBodyRef(body), PlatformAnthropic)
	require.NoError(t, err)
	systemVal, _ := parsed.SystemValue()

	rewritten := rewriteSystemForNonClaudeCodeWithPromptBlocks(body, systemVal, claudeCodeSystemPrompt, "")
	normalized := enforceCacheControlLimit(rewritten)

	// No fixed synthetic prefix leaked.
	require.NotContains(t, string(normalized), "[System Instructions]")
	// Migrated 1h system block stays BEFORE the 5m user block so TTL order (1h -> 5m) is preserved
	// and normalizeCacheControlTTLOrder does NOT silently promote the user 5m block to 1h.
	require.Equal(t, "Large static system prompt", gjson.GetBytes(normalized, "messages.0.content.0.text").String())
	require.Equal(t, "1h", gjson.GetBytes(normalized, "messages.0.content.0.cache_control.ttl").String())
	require.Equal(t, "Hello user prompt", gjson.GetBytes(normalized, "messages.0.content.1.text").String())
	require.Equal(t, "5m", gjson.GetBytes(normalized, "messages.0.content.1.cache_control.ttl").String())
}

func TestClaudeOAuthMimic_PreservesSecondBlockAfterCCBannerAndMultipleBreakpoints(t *testing.T) {
	t.Run("keeps second system block when first block is Claude Code banner", func(t *testing.T) {
		body := []byte(`{
			"model":"claude-sonnet-4-6",
			"system":[
				{"type":"text","text":"You are Claude Code, Anthropic's official CLI for Claude."},
				{"type":"text","text":"Strict project rule: always return JSON."}
			],
			"messages":[{"role":"user","content":"Review this diff"}]
		}`)
		parsed, err := ParseGatewayRequest(NewRequestBodyRef(body), PlatformAnthropic)
		require.NoError(t, err)
		systemVal, _ := parsed.SystemValue()

		rewritten := rewriteSystemForNonClaudeCodeWithPromptBlocks(body, systemVal, claudeCodeSystemPrompt, "")
		require.Equal(t, "Review this diff", gjson.GetBytes(rewritten, "messages.0.content.0.text").String())
		require.Equal(t, "Strict project rule: always return JSON.", gjson.GetBytes(rewritten, "messages.0.content.1.text").String())
	})

	t.Run("preserves multiple system cache_control breakpoints and uncached tail block separately", func(t *testing.T) {
		body := []byte(`{
			"model":"claude-sonnet-4-6",
			"system":[
				{"type":"text","text":"Static prefix 1h","cache_control":{"type":"ephemeral","ttl":"1h"}},
				{"type":"text","text":"Dynamic uncached instructions"},
				{"type":"text","text":"Project context 5m","cache_control":{"type":"ephemeral","ttl":"5m"}}
			],
			"messages":[{"role":"user","content":[{"type":"text","text":"User turn","cache_control":{"type":"ephemeral","ttl":"5m"}}]}]
		}`)
		parsed, err := ParseGatewayRequest(NewRequestBodyRef(body), PlatformAnthropic)
		require.NoError(t, err)
		systemVal, _ := parsed.SystemValue()

		rewritten := rewriteSystemForNonClaudeCodeWithPromptBlocks(body, systemVal, claudeCodeSystemPrompt, "")
		normalized := enforceCacheControlLimit(rewritten)

		require.Equal(t, "Static prefix 1h", gjson.GetBytes(normalized, "messages.0.content.0.text").String())
		require.Equal(t, "1h", gjson.GetBytes(normalized, "messages.0.content.0.cache_control.ttl").String())
		require.Equal(t, "Dynamic uncached instructions", gjson.GetBytes(normalized, "messages.0.content.1.text").String())
		require.False(t, gjson.GetBytes(normalized, "messages.0.content.1.cache_control").Exists(), "uncached block after breakpoint must NOT be merged into cached block")
		require.Equal(t, "Project context 5m", gjson.GetBytes(normalized, "messages.0.content.2.text").String())
		require.Equal(t, "5m", gjson.GetBytes(normalized, "messages.0.content.2.cache_control.ttl").String())
		require.Equal(t, "User turn", gjson.GetBytes(normalized, "messages.0.content.3.text").String())
		require.Equal(t, "5m", gjson.GetBytes(normalized, "messages.0.content.3.cache_control.ttl").String())
	})
}

func TestCountTokensBetaHeader_EmptyClientBetaRespectsDropSet(t *testing.T) {
	svc := &GatewayService{cfg: &config.Config{}}
	dropSet := map[string]struct{}{
		claude.BetaFastMode:     {},
		claude.BetaTokenCounting: {},
	}
	beta, shouldSet := svc.computeFinalCountTokensAnthropicBeta(
		"oauth",
		false,
		"claude-sonnet-4-6",
		http.Header{},
		[]byte(`{"model":"claude-sonnet-4-6","messages":[{"role":"user","content":"hi"}]}`),
		dropSet,
	)
	require.True(t, shouldSet)
	require.False(t, anthropicBetaTokensContains(beta, claude.BetaTokenCounting), "empty clientBeta passthrough must still strip dropped betas")
	require.True(t, anthropicBetaTokensContains(beta, claude.BetaOAuth), "non-dropped betas should remain")
}

func TestClaudeOAuthMimic_MessagesAndCountTokensParity_EmptyLeadingTextAndFablePrompt(t *testing.T) {
	gin.SetMode(gin.TestMode)
	resetGatewayForwardingSettingsCacheForTest(t)

	cache := &stubIdentityCache{fingerprint: &Fingerprint{
		ClientID:  "6666666666666666666666666666666666666666666666666666666666666666",
		UserAgent: claude.DefaultUserAgent(),
		UpdatedAt: time.Now().Unix(),
	}}
	account := &Account{
		ID:          708,
		Name:        "parity-test",
		Platform:    PlatformAnthropic,
		Type:        AccountTypeOAuth,
		Concurrency: 1,
		Credentials: map[string]any{"access_token": "oauth-parity-token"},
		Extra:       map[string]any{"account_uuid": "acc-uuid-708"},
		Status:      StatusActive,
		Schedulable: true,
	}

	rawBody := []byte(`{
		"model":"claude-fable-5",
		"max_tokens":128,
		"system":"Custom parity system prompt",
		"messages":[{"role":"user","content":[{"type":"text","text":""},{"type":"text","text":"Real user question after empty leading block"}]}]
	}`)

	msgUpstream := &anthropicHTTPUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{"id":"msg_parity","type":"message","role":"assistant","model":"claude-fable-5","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":10,"output_tokens":5}}`)),
	}}
	msgSvc := &GatewayService{
		cfg:              &config.Config{Gateway: config.GatewayConfig{MaxLineSize: defaultMaxLineSize}},
		httpUpstream:     msgUpstream,
		identityService:  NewIdentityService(cache),
		rateLimitService: &RateLimitService{},
	}
	parsedMsg, err := ParseGatewayRequest(NewRequestBodyRef(rawBody), PlatformAnthropic)
	require.NoError(t, err)
	cMsg, _ := gin.CreateTestContext(httptest.NewRecorder())
	cMsg.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	cMsg.Request.Header.Set("User-Agent", "third-party-sdk/1.0")
	_, err = msgSvc.Forward(context.Background(), cMsg, account, parsedMsg)
	require.NoError(t, err)

	ctUpstream := &anthropicHTTPUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{"input_tokens":42}`)),
	}}
	ctSvc := &GatewayService{
		cfg:              &config.Config{Gateway: config.GatewayConfig{MaxLineSize: defaultMaxLineSize}},
		httpUpstream:     ctUpstream,
		identityService:  NewIdentityService(cache),
		rateLimitService: &RateLimitService{},
	}
	parsedCT, err := ParseGatewayRequest(NewRequestBodyRef(rawBody), PlatformAnthropic)
	require.NoError(t, err)
	cCT, _ := gin.CreateTestContext(httptest.NewRecorder())
	cCT.Request = httptest.NewRequest(http.MethodPost, "/v1/messages/count_tokens", nil)
	cCT.Request.Header.Set("User-Agent", "third-party-sdk/1.0")
	require.NoError(t, ctSvc.ForwardCountTokens(context.Background(), cCT, account, parsedCT))

	// Both paths must derive the exact same session_id (because StripEmptyTextBlocks ran before extractFirstUserText).
	msgUID := ParseMetadataUserID(gjson.GetBytes(msgUpstream.lastBody, "metadata.user_id").String())
	ctUID := ParseMetadataUserID(gjson.GetBytes(ctUpstream.lastBody, "metadata.user_id").String())
	require.NotNil(t, msgUID)
	require.NotNil(t, ctUID)
	require.Equal(t, ctUID.SessionID, msgUID.SessionID, "/v1/messages and /v1/messages/count_tokens must derive identical session_id when leading user text block is empty")

	// Both paths must emit the exact same Fable system blocks (confirming isAnthropicFableModel was exercised).
	require.True(t, isAnthropicFableModel("claude-fable-5"))
	msgSys := gjson.GetBytes(msgUpstream.lastBody, "system").Array()
	ctSys := gjson.GetBytes(ctUpstream.lastBody, "system").Array()
	require.Equal(t, len(ctSys), len(msgSys), "/v1/messages and /v1/messages/count_tokens must emit matching system prompt block counts")
	for i := range msgSys {
		require.Equal(t, ctSys[i].Get("text").String(), msgSys[i].Get("text").String(), "system[%d] mismatch between messages and count_tokens", i)
	}
}
