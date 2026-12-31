//go:build unit

package service

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestV0234MergeP101_CPRWSPreviousResponseContinuation(t *testing.T) {
	ctx := context.Background()
	groupID := int64(42)

	newCPR := func(id int64, forceHTTP bool) Account {
		extra := map[string]any{}
		if forceHTTP {
			extra["openai_ws_force_http"] = true
		}
		return Account{
			ID:          id,
			Name:        "cpr",
			Platform:    PlatformOpenAI,
			Type:        AccountTypeCPR,
			Status:      StatusActive,
			Schedulable: true,
			Concurrency: 5,
			GroupIDs:    []int64{groupID},
			Credentials: map[string]any{
				"base_url": "https://cpr.example.com",
				"api_key":  "sk-cpr-test",
			},
			Extra: extra,
		}
	}

	for _, advanced := range []bool{false, true} {
		t.Run("advanced="+strconv.FormatBool(advanced), func(t *testing.T) {
			t.Cleanup(resetOpenAIAdvancedSchedulerSettingCacheForTest)

			newSvc := func(accounts []Account, cache *stubGatewayCache, store OpenAIWSStateStore) *OpenAIGatewayService {
				cfg := newOpenAIWSV2TestConfig()
				cfg.Gateway.OpenAIWS.ModeRouterV2Enabled = true
				svc := &OpenAIGatewayService{
					accountRepo:        stubOpenAIAccountRepo{accounts: accounts},
					cache:              cache,
					cfg:                cfg,
					concurrencyService: NewConcurrencyService(stubConcurrencyCache{}),
					rateLimitService:   newOpenAIAdvancedSchedulerRateLimitService(strconv.FormatBool(advanced), "true"),
					openaiWSStateStore: store,
				}
				require.Equal(t, advanced, svc.isOpenAIAdvancedSchedulerEnabled(ctx))
				return svc
			}

			t.Run("hits bound CPR account on WS reconnect", func(t *testing.T) {
				cprOwner := newCPR(9001, false)
				cprOther := newCPR(9002, false)
				cache := &stubGatewayCache{}
				store := NewOpenAIWSStateStore(cache)
				svc := newSvc([]Account{cprOwner, cprOther}, cache, store)
				require.NoError(t, store.BindResponseAccount(ctx, groupID, "resp_cpr_ws_1", cprOwner.ID, time.Hour))

				selection, decision, err := svc.SelectAccountWithSchedulerForCapability(
					ctx,
					&groupID,
					"resp_cpr_ws_1",
					"sess_cpr_1",
					"gpt-6.3-astra",
					nil,
					OpenAIUpstreamTransportResponsesWebsocketV2Ingress,
					OpenAIEndpointCapabilityResponses,
					false,
					false,
					true,
					PlatformOpenAI,
				)
				require.NoError(t, err)
				require.NotNil(t, selection)
				require.NotNil(t, selection.Account)
				require.Equal(t, cprOwner.ID, selection.Account.ID)
				require.True(t, decision.StickyPreviousHit, "scheduler must record StickyPreviousHit for CPR WS continuation")
				if selection.ReleaseFunc != nil {
					selection.ReleaseFunc()
				}
			})

			t.Run("refuses force_http or excluded CPR owner without StickyPreviousHit", func(t *testing.T) {
				cprOwnerForceHTTP := newCPR(9011, true)
				cprOther := newCPR(9012, false)
				cache := &stubGatewayCache{}
				store := NewOpenAIWSStateStore(cache)
				svc := newSvc([]Account{cprOwnerForceHTTP, cprOther}, cache, store)
				require.NoError(t, store.BindResponseAccount(ctx, groupID, "resp_cpr_force_http", cprOwnerForceHTTP.ID, time.Hour))

				sel, decision, err := svc.SelectAccountWithSchedulerForCapability(
					ctx,
					&groupID,
					"resp_cpr_force_http",
					"",
					"gpt-6.3-astra",
					nil,
					OpenAIUpstreamTransportResponsesWebsocketV2Ingress,
					OpenAIEndpointCapabilityResponses,
					false,
					false,
					true,
					PlatformOpenAI,
				)
				require.NoError(t, err)
				require.False(t, decision.StickyPreviousHit, "force_http CPR owner must not pass WS sticky previous check")
				if sel != nil && sel.ReleaseFunc != nil {
					sel.ReleaseFunc()
				}

				cprOwnerHealthy := newCPR(9013, false)
				svc2 := newSvc([]Account{cprOwnerHealthy, cprOther}, cache, store)
				require.NoError(t, store.BindResponseAccount(ctx, groupID, "resp_cpr_excluded", cprOwnerHealthy.ID, time.Hour))
				sel2, decision2, err := svc2.SelectAccountWithSchedulerForCapability(
					ctx,
					&groupID,
					"resp_cpr_excluded",
					"",
					"gpt-6.3-astra",
					map[int64]struct{}{cprOwnerHealthy.ID: {}},
					OpenAIUpstreamTransportResponsesWebsocketV2Ingress,
					OpenAIEndpointCapabilityResponses,
					false,
					false,
					true,
					PlatformOpenAI,
				)
				require.NoError(t, err)
				require.False(t, decision2.StickyPreviousHit, "excluded CPR owner must not silently migrate with StickyPreviousHit=true")
				if sel2 != nil && sel2.ReleaseFunc != nil {
					sel2.ReleaseFunc()
				}
			})
		})
	}
}

func TestV0234MergeP201_ModeRouterV2RespectsAllModelsExcelBPSDisablement(t *testing.T) {
	cfg := newOpenAIWSV2TestConfig()
	cfg.Gateway.OpenAIWS.ModeRouterV2Enabled = true
	cfg.Gateway.OpenAIWS.IngressModeDefault = OpenAIWSIngressModeCtxPool
	resolver := NewOpenAIWSProtocolResolver(cfg)
	svc := &OpenAIGatewayService{cfg: cfg}

	cases := []struct {
		name  string
		extra map[string]any
	}{
		{
			name: "explicit ctx_pool mode",
			extra: map[string]any{
				AccountExtraOpenAIExcelBPS:                  true,
				"openai_oauth_responses_websockets_v2_mode": OpenAIWSIngressModeCtxPool,
			},
		},
		{
			name: "legacy oauth ws enabled bool",
			extra: map[string]any{
				AccountExtraOpenAIExcelBPS:                     true,
				"openai_oauth_responses_websockets_v2_enabled": true,
			},
		},
		{
			name: "default mode inherited",
			extra: map[string]any{
				AccountExtraOpenAIExcelBPS: true,
			},
		},
	}

	for _, tc := range cases {
		t.Run("all-models BPS disables WS under "+tc.name, func(t *testing.T) {
			acc := &Account{
				ID:          9101,
				Platform:    PlatformOpenAI,
				Type:        AccountTypeOAuth,
				Status:      StatusActive,
				Schedulable: true,
				Concurrency: 2,
				Credentials: map[string]any{
					"client_id": openai.ExcelClientID,
					"plan_type": "plus",
				},
				Extra: tc.extra,
			}
			require.Equal(t, OpenAIWSIngressModeOff, acc.ResolveOpenAIResponsesWebSocketV2Mode(OpenAIWSIngressModeCtxPool))
			require.Equal(t, OpenAIUpstreamTransportHTTPSSE, resolver.Resolve(acc).Transport)
			require.False(t, svc.isOpenAIAccountTransportCompatible(acc, OpenAIUpstreamTransportResponsesWebsocketV2Ingress))
		})
	}

	t.Run("scoped BPS preserves WS for non-BPS models", func(t *testing.T) {
		scopedAcc := &Account{
			ID:          9102,
			Platform:    PlatformOpenAI,
			Type:        AccountTypeOAuth,
			Status:      StatusActive,
			Schedulable: true,
			Concurrency: 2,
			Credentials: map[string]any{
				"client_id": openai.ExcelClientID,
				"plan_type": "pro",
			},
			Extra: map[string]any{
				AccountExtraOpenAIExcelBPS:                  true,
				AccountExtraOpenAIExcelBPSModels:            []any{"gpt-6.3-astra"},
				"openai_oauth_responses_websockets_v2_mode": OpenAIWSIngressModeCtxPool,
			},
		}
		require.Equal(t, OpenAIWSIngressModeCtxPool, scopedAcc.ResolveOpenAIResponsesWebSocketV2Mode(OpenAIWSIngressModeOff))
		require.Equal(t, OpenAIUpstreamTransportResponsesWebsocketV2, resolver.Resolve(scopedAcc).Transport)
		require.True(t, svc.isOpenAIAccountTransportCompatible(scopedAcc, OpenAIUpstreamTransportResponsesWebsocketV2Ingress))
	})
}

func TestV0234MergeP202_SIWCHTTPBridgeRejectedByScheduler(t *testing.T) {
	fullRolloutPlugin := &PluginManager{}
	fullRolloutPlugin.route.Store(&pluginRoute{pluginID: 1, rolloutPercent: 100})

	for _, withPlugin := range []bool{false, true} {
		name := "without_plugin"
		if withPlugin {
			name = "with_plugin_rollout_100"
		}
		t.Run(name, func(t *testing.T) {
			var pm *PluginManager
			if withPlugin {
				pm = fullRolloutPlugin
			}

			cfg := newOpenAIWSV2TestConfig()
			cfg.Gateway.OpenAIWS.ModeRouterV2Enabled = true
			svc := &OpenAIGatewayService{cfg: cfg, pluginManager: pm}

			siwcExplicitBridge := &Account{
				ID:          9201,
				Platform:    PlatformOpenAI,
				Type:        AccountTypeOAuth,
				Status:      StatusActive,
				Schedulable: true,
				Concurrency: 2,
				Credentials: map[string]any{"oauth_client": "siwc"},
				Extra: map[string]any{
					"openai_oauth_responses_websockets_v2_mode": OpenAIWSIngressModeHTTPBridge,
				},
			}
			require.True(t, siwcExplicitBridge.IsOpenAISIWC())
			if withPlugin {
				require.True(t, pm.ShouldRouteOpenAIOAuth(siwcExplicitBridge))
			}
			require.False(t, svc.isOpenAIAccountTransportCompatible(siwcExplicitBridge, OpenAIUpstreamTransportResponsesWebsocketV2Ingress),
				"SIWC with explicit http_bridge must be rejected even when plugin rollout matches")

			cfgInheritedBridge := newOpenAIWSV2TestConfig()
			cfgInheritedBridge.Gateway.OpenAIWS.ModeRouterV2Enabled = true
			cfgInheritedBridge.Gateway.OpenAIWS.IngressModeDefault = OpenAIWSIngressModeHTTPBridge
			svcInherited := &OpenAIGatewayService{cfg: cfgInheritedBridge, pluginManager: pm}
			siwcInheritedBridge := &Account{
				ID:          9202,
				Platform:    PlatformOpenAI,
				Type:        AccountTypeOAuth,
				Status:      StatusActive,
				Schedulable: true,
				Concurrency: 2,
				Credentials: map[string]any{"oauth_client": "siwc"},
				Extra:       map[string]any{},
			}
			require.False(t, svcInherited.isOpenAIAccountTransportCompatible(siwcInheritedBridge, OpenAIUpstreamTransportResponsesWebsocketV2Ingress),
				"SIWC inheriting http_bridge default must be rejected even when plugin rollout matches")

			siwcWSV2 := &Account{
				ID:          9203,
				Platform:    PlatformOpenAI,
				Type:        AccountTypeOAuth,
				Status:      StatusActive,
				Schedulable: true,
				Concurrency: 2,
				Credentials: map[string]any{"oauth_client": "siwc"},
				Extra: map[string]any{
					"openai_oauth_responses_websockets_v2_mode": OpenAIWSIngressModePassthrough,
				},
			}
			require.True(t, svc.isOpenAIAccountTransportCompatible(siwcWSV2, OpenAIUpstreamTransportResponsesWebsocketV2Ingress))
		})
	}
}

func TestV0234MergeP203_ThirdParty3PHeadersDoNotPoisonSDKFingerprint(t *testing.T) {
	thirdPartyHeaders := http.Header{}
	thirdPartyHeaders.Set("User-Agent", "claude-cli/2.1.330 (external, claude-desktop-3p, agent-sdk/0.3.330)")
	thirdPartyHeaders.Set("X-Stainless-Lang", "js")
	thirdPartyHeaders.Set("X-Stainless-Package-Version", "9.9.9-3p")
	thirdPartyHeaders.Set("X-Stainless-OS", "Windows")
	thirdPartyHeaders.Set("X-Stainless-Arch", "x64")
	thirdPartyHeaders.Set("X-Stainless-Runtime", "bun")
	thirdPartyHeaders.Set("X-Stainless-Runtime-Version", "v9.9.9")

	t.Run("first create isolates all SDK fields for -3p client", func(t *testing.T) {
		cache := &stubIdentityCache{}
		svc := NewIdentityService(cache)
		const accountID int64 = 77

		fp, err := svc.GetOrCreateFingerprint(context.Background(), accountID, thirdPartyHeaders)
		require.NoError(t, err)
		want := defaultFingerprintForAccount(accountID)
		require.Equal(t, want.UserAgent, fp.UserAgent)
		require.Equal(t, want.StainlessLang, fp.StainlessLang)
		require.Equal(t, want.StainlessPackageVersion, fp.StainlessPackageVersion)
		require.Equal(t, want.StainlessOS, fp.StainlessOS)
		require.Equal(t, want.StainlessArch, fp.StainlessArch)
		require.Equal(t, want.StainlessRuntime, fp.StainlessRuntime)
		require.Equal(t, want.StainlessRuntimeVersion, fp.StainlessRuntimeVersion)
	})

	t.Run("cached poisoned -3p fingerprint heals all SDK fields while preserving ClientID", func(t *testing.T) {
		const accountID int64 = 78
		poisoned := &Fingerprint{
			ClientID:                "stable-client-id-78",
			UserAgent:               "claude-cli/2.1.330 (external, claude-desktop-3p, agent-sdk/0.3.330)",
			StainlessLang:           "js",
			StainlessPackageVersion: "9.9.9-3p",
			StainlessOS:             "Windows",
			StainlessArch:           "x64",
			StainlessRuntime:        "bun",
			StainlessRuntimeVersion: "v9.9.9",
			UpdatedAt:               time.Now().Unix(),
		}
		cache := &stubIdentityCache{fingerprint: poisoned}
		svc := NewIdentityService(cache)

		fp, err := svc.GetOrCreateFingerprint(context.Background(), accountID, thirdPartyHeaders)
		require.NoError(t, err)
		want := defaultFingerprintForAccount(accountID)
		require.Equal(t, "stable-client-id-78", fp.ClientID)
		require.Equal(t, want.UserAgent, fp.UserAgent)
		require.Equal(t, want.StainlessPackageVersion, fp.StainlessPackageVersion)
		require.Equal(t, want.StainlessOS, fp.StainlessOS)
		require.Equal(t, want.StainlessArch, fp.StainlessArch)
		require.Equal(t, want.StainlessRuntime, fp.StainlessRuntime)
		require.Equal(t, want.StainlessRuntimeVersion, fp.StainlessRuntimeVersion)
	})
}

func TestV0234MergeP204_AccountTestExcelBPSRespectsConfigAndAvoidsDoubleMapping(t *testing.T) {
	gin.SetMode(gin.TestMode)

	runTestProbe := func(t *testing.T, account *Account, model string) (string, string) {
		t.Helper()
		var capturedURL string
		var capturedBody string
		upstream := &recordingProxyUpstream{
			doFn: func(req *http.Request, _ string) (*http.Response, error) {
				capturedURL = req.URL.String()
				raw, _ := io.ReadAll(req.Body)
				capturedBody = string(raw)
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
					Body: io.NopCloser(strings.NewReader(
						"data: {\"type\":\"response.output_text.delta\",\"delta\":\"OK\"}\n\n" +
							"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\"}}\n\n",
					)),
				}, nil
			},
		}
		svc := &AccountTestService{httpUpstream: upstream}
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/api/v1/admin/accounts/1/test", nil)
		err := svc.testOpenAIAccountConnection(c, account, model, "hi", "")
		require.NoError(t, err)
		return capturedURL, capturedBody
	}

	t.Run("free Excel OAuth account does not route test to BPS", func(t *testing.T) {
		acc := &Account{
			ID:       9301,
			Platform: PlatformOpenAI,
			Type:     AccountTypeOAuth,
			Credentials: map[string]any{
				"client_id":          openai.ExcelClientID,
				"plan_type":          "free",
				"access_token":       "tok_free",
				"chatgpt_account_id": "acct_free",
			},
			Extra: map[string]any{AccountExtraOpenAIExcelBPS: true},
		}
		gotURL, _ := runTestProbe(t, acc, "gpt-6.3-astra")
		require.NotContains(t, gotURL, "bps.openai.com")
	})

	t.Run("Excel OAuth with BPS disabled does not route test to BPS", func(t *testing.T) {
		acc := &Account{
			ID:       9302,
			Platform: PlatformOpenAI,
			Type:     AccountTypeOAuth,
			Credentials: map[string]any{
				"client_id":          openai.ExcelClientID,
				"plan_type":          "pro",
				"access_token":       "tok_nobps",
				"chatgpt_account_id": "acct_nobps",
			},
			Extra: map[string]any{AccountExtraOpenAIExcelBPS: false},
		}
		gotURL, _ := runTestProbe(t, acc, "gpt-6.3-astra")
		require.NotContains(t, gotURL, "bps.openai.com")
	})

	t.Run("chained model mapping is not applied twice when deciding BPS routing", func(t *testing.T) {
		acc := &Account{
			ID:       9303,
			Platform: PlatformOpenAI,
			Type:     AccountTypeOAuth,
			Credentials: map[string]any{
				"client_id":          openai.ExcelClientID,
				"plan_type":          "pro",
				"access_token":       "tok_chain",
				"chatgpt_account_id": "acct_chain",
				"model_mapping": map[string]any{
					"alias-a": "mid-b",
					"mid-b":   "gpt-6.3-astra",
				},
			},
			Extra: map[string]any{
				AccountExtraOpenAIExcelBPS:       true,
				AccountExtraOpenAIExcelBPSModels: []any{"gpt-6.3-astra"},
			},
		}
		gotURL, _ := runTestProbe(t, acc, "alias-a")
		require.NotContains(t, gotURL, "bps.openai.com")
	})

	t.Run("scoped BPS with passthrough routes mapped allowlisted model to BPS and keeps non-BPS passthrough", func(t *testing.T) {
		acc := &Account{
			ID:       9304,
			Platform: PlatformOpenAI,
			Type:     AccountTypeOAuth,
			Credentials: map[string]any{
				"client_id":          openai.ExcelClientID,
				"plan_type":          "pro",
				"access_token":       "tok_scoped_pt",
				"chatgpt_account_id": "acct_scoped_pt",
				"model_mapping": map[string]any{
					"alias-bps": "gpt-6.3-astra",
					"gpt-5.4":   "gpt-5.6-luna",
				},
			},
			Extra: map[string]any{
				AccountExtraOpenAIExcelBPS:       true,
				AccountExtraOpenAIExcelBPSModels: []any{"gpt-6.3-astra"},
				"openai_passthrough":             true,
			},
		}

		// Mapped alias hits BPS allowlist -> routes to bps.openai.com with mapped model.
		bpsURL, bpsBody := runTestProbe(t, acc, "alias-bps")
		require.Contains(t, bpsURL, "bps.openai.com")
		require.Equal(t, "gpt-6.3-astra", gjson.Get(bpsBody, "model").String())

		// Non-BPS model under passthrough stays on Codex upstream without applying model_mapping.
		codexURL, codexBody := runTestProbe(t, acc, "gpt-5.4")
		require.NotContains(t, codexURL, "bps.openai.com")
		require.Equal(t, "gpt-5.4", gjson.Get(codexBody, "model").String())
	})

	t.Run("OAuth image test applies account mapping at most once on chained image mappings", func(t *testing.T) {
		runImageProbe := func(t *testing.T, acc *Account, model string) (string, string, string) {
			t.Helper()
			var capturedURL string
			var capturedBody string
			upstream := &recordingProxyUpstream{
				doFn: func(req *http.Request, _ string) (*http.Response, error) {
					capturedURL = req.URL.String()
					raw, _ := io.ReadAll(req.Body)
					capturedBody = string(raw)
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"data":[{"b64_json":"aGVsbG8=","revised_prompt":"ok"}]}`)),
					}, nil
				},
			}
			svc := &AccountTestService{httpUpstream: upstream}
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/api/v1/admin/accounts/1/test", nil)
			err := svc.testOpenAIAccountConnection(c, acc, model, "draw a cat", "")
			require.NoError(t, err)
			return capturedURL, capturedBody, rec.Body.String()
		}

		// Non-passthrough OAuth with chained image mapping: maps once to gpt-image-2.5-flare, never twice to sunburst.
		nonPassthrough := &Account{
			ID:       9305,
			Platform: PlatformOpenAI,
			Type:     AccountTypeOAuth,
			Credentials: map[string]any{
				"client_id":          openai.ExcelClientID,
				"plan_type":          "pro",
				"access_token":       "tok_img_1",
				"chatgpt_account_id": "acct_img_1",
				"model_mapping": map[string]any{
					"gpt-image-2":         "gpt-image-2.5-flare",
					"gpt-image-2.5-flare": "gpt-image-2.5-sunburst",
				},
			},
		}
		imgURL, imgBody, sseOut := runImageProbe(t, nonPassthrough, "gpt-image-2")
		require.NotContains(t, imgURL, "bps.openai.com")
		require.Equal(t, "gpt-image-2.5-flare", gjson.Get(imgBody, "model").String())
		require.Contains(t, sseOut, `"model":"gpt-image-2.5-flare"`)
		require.NotContains(t, sseOut, "gpt-image-2.5-sunburst")

		// Scoped BPS + passthrough with image model in BPS allowlist: matches formal OAuth image
		// forwarding (maps once to gpt-image-2.5-flare, never double-maps to sunburst, never routes to BPS).
		passthroughBPS := &Account{
			ID:       9306,
			Platform: PlatformOpenAI,
			Type:     AccountTypeOAuth,
			Credentials: map[string]any{
				"client_id":          openai.ExcelClientID,
				"plan_type":          "pro",
				"access_token":       "tok_img_2",
				"chatgpt_account_id": "acct_img_2",
				"model_mapping": map[string]any{
					"gpt-image-2":         "gpt-image-2.5-flare",
					"gpt-image-2.5-flare": "gpt-image-2.5-sunburst",
				},
			},
			Extra: map[string]any{
				AccountExtraOpenAIExcelBPS:       true,
				AccountExtraOpenAIExcelBPSModels: []any{"gpt-image-2.5-flare"},
				"openai_passthrough":             true,
			},
		}
		imgURL2, imgBody2, sseOut2 := runImageProbe(t, passthroughBPS, "gpt-image-2")
		wantOAuthForwardModel := passthroughBPS.GetMappedModel("gpt-image-2")
		require.Equal(t, "gpt-image-2.5-flare", wantOAuthForwardModel)
		require.NotContains(t, imgURL2, "bps.openai.com")
		require.Equal(t, wantOAuthForwardModel, gjson.Get(imgBody2, "model").String())
		require.Contains(t, sseOut2, `"model":"gpt-image-2.5-flare"`)
		require.NotContains(t, sseOut2, "gpt-image-2.5-sunburst")
	})
}
