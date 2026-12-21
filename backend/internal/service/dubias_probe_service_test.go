package service

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/dubias"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// buildOfflineDubiasDetector creates an in-memory calibrated Dubias detector
// (model-a prefers low numbers, model-b prefers high numbers) with zero network.
func buildOfflineDubiasDetector(t *testing.T) *dubias.Detector {
	t.Helper()
	const (
		dimHellinger  = 355
		dimOrdered    = 4*16 + 10
		dimFreq       = dimHellinger + dimOrdered
		dimPosKernel  = 34 * 3
		dimSeq        = 8*6 + 64 + 100 + 5 + 3
		dimPositional = dimHellinger + dimOrdered + dimPosKernel + dimSeq
	)
	var floats []float32
	addVec := func(v []float64) map[string]any {
		off := len(floats)
		for _, x := range v {
			floats = append(floats, float32(x))
		}
		return map[string]any{"$f32": off, "n": len(v)}
	}
	zeros := func(n int) []float64 { return make([]float64, n) }
	ones := func(n int) []float64 {
		out := make([]float64, n)
		for i := range out {
			out[i] = 1
		}
		return out
	}
	ms := func(n int) map[string]any {
		return map[string]any{"mean": addVec(zeros(n)), "scale": addVec(ones(n))}
	}
	ldaA, ldaB := zeros(dimFreq), zeros(dimFreq)
	refA, refB := zeros(dimFreq), zeros(dimFreq)
	hA, hB := zeros(dimHellinger), zeros(dimHellinger)
	posA, posB := zeros(dimPositional), zeros(dimPositional)
	for i := 0; i < 60; i++ {
		ldaA[i], ldaB[i] = 1, -1
		refA[i], hA[i] = 0.1, 0.1
		posA[i], posB[i] = 1, -1
	}
	for i := 250; i < dimHellinger; i++ {
		ldaA[i], ldaB[i] = -1, 1
		refB[i], hB[i] = 0.1, 0.1
		posA[i], posB[i] = -1, 1
	}
	oA, oB := zeros(dimOrdered), zeros(dimOrdered)
	oA[0], oB[15] = 1, 1

	modelIDs := []string{"gpt-5.4", "gpt-5.4-mini"}
	const (
		builtAt = "2026-12-11T00:00:00Z"
		baseSHA = "base-sha-offline"
		refSHA  = "ref-sha-offline"
		calSHA  = "cal-sha-offline"
	)
	headerObj := map[string]any{
		"schema":                  "shared-detector-v2",
		"base_sha256":             baseSHA,
		"source_reference_sha256": refSHA,
		"bank_built_at":           builtAt,
		"model_ids":               modelIDs,
		"response_counts":         addVec([]float64{100, 100}),
		"calibration_sha256":      calSHA,
		"calibration": map[string]any{
			"schema":          "shared-confidence-v2",
			"method":          "ranking-temperature",
			"tau":             2.5,
			"calibration_run": "offline-test",
			"binding": map[string]any{
				"base_sha256":      baseSHA,
				"reference_sha256": refSHA,
				"model_ids":        modelIDs,
			},
		},
		"ranker": map[string]any{
			"head_params": []any{ms(dimHellinger), ms(dimOrdered)},
			"full_params": []any{ms(dimHellinger), ms(dimOrdered)},
			"lda_weights": []any{addVec(ldaA), addVec(ldaB)},
			"lda_bias":    addVec([]float64{0, 0}),
			"references":  []any{[]any{addVec(refA)}, []any{addVec(refB)}},
			"bank": map[string]any{
				"hellinger": map[string]any{
					"feature_mean":          addVec(zeros(dimHellinger)),
					"feature_scale":         addVec(ones(dimHellinger)),
					"nuisance_basis":        []any{},
					"centroids":             []any{addVec(hA), addVec(hB)},
					"environment_centroids": []any{},
				},
				"ordered_blocks": map[string]any{
					"feature_mean":          addVec(zeros(dimOrdered)),
					"feature_scale":         addVec(ones(dimOrdered)),
					"nuisance_basis":        []any{},
					"centroids":             []any{addVec(oA), addVec(oB)},
					"environment_centroids": []any{[]any{addVec(oA), addVec(oB)}},
				},
			},
			"blend": map[string]any{"frequency": 0.6, "positional": 0.4},
			"positional": map[string]any{
				"params":  []any{ms(dimHellinger), ms(dimOrdered), ms(dimPosKernel), ms(dimSeq)},
				"weights": []any{addVec(posA), addVec(posB)},
				"bias":    addVec([]float64{0, 0}),
			},
		},
	}
	headerBytes, err := json.Marshal(headerObj)
	require.NoError(t, err)
	paddedLen := (4 + len(headerBytes) + 3) / 4 * 4
	count := len(floats)
	bin := make([]byte, paddedLen+count*4)
	binary.LittleEndian.PutUint32(bin[:4], uint32(len(headerBytes)))
	copy(bin[4:], headerBytes)
	planes := bin[paddedLen:]
	for i, f := range floats {
		bits := math.Float32bits(f)
		planes[i] = byte(bits)
		planes[count+i] = byte(bits >> 8)
		planes[2*count+i] = byte(bits >> 16)
		planes[3*count+i] = byte(bits >> 24)
	}
	bankBytes, err := json.Marshal(map[string]any{
		"built_at": builtAt,
		"models": []map[string]any{
			{"id": "gpt-5.4", "display_name": "GPT-5.4", "family": "openai", "family_name": "OpenAI", "response_count": 100},
			{"id": "gpt-5.4-mini", "display_name": "GPT-5.4 Mini", "family": "openai", "family_name": "OpenAI", "response_count": 100},
		},
	})
	require.NoError(t, err)
	det, err := dubias.NewDetectorFromBytes(bankBytes, bin)
	require.NoError(t, err)
	return det
}

func dubiasTestModelLikeNumbers(lowBias bool, n int) string {
	parts := make([]string, n)
	for i := range n {
		var v int
		if lowBias {
			if i%2 == 0 {
				v = 4 + (i*7)%16
			} else {
				v = 40 + (i*5)%16
			}
		} else {
			if i%2 == 0 {
				v = 258 + (i*7)%20
			} else {
				v = 328 + (i*5)%20
			}
		}
		parts[i] = strconv.Itoa(v)
	}
	return strings.Join(parts, ", ")
}

type dubiasStubAccountRepo struct {
	AccountRepository
	accounts map[int64]*Account
}

func (r *dubiasStubAccountRepo) GetByID(_ context.Context, id int64) (*Account, error) {
	if acc, ok := r.accounts[id]; ok {
		return acc, nil
	}
	return nil, ErrAccountNotFound
}

type dubiasStubHTTPUpstream struct {
	handler func(req *http.Request, proxyURL string, accountID int64, profile *tlsfingerprint.Profile) (*http.Response, error)
}

func (u *dubiasStubHTTPUpstream) Do(req *http.Request, proxyURL string, accountID int64, accountConcurrency int) (*http.Response, error) {
	return u.DoWithTLS(req, proxyURL, accountID, accountConcurrency, nil)
}

func (u *dubiasStubHTTPUpstream) DoWithTLS(req *http.Request, proxyURL string, accountID int64, _ int, profile *tlsfingerprint.Profile) (*http.Response, error) {
	return u.handler(req, proxyURL, accountID, profile)
}

func TestDubiasProbeService_CodexOAuthAndTokenizerProbe(t *testing.T) {
	proxyID := int64(42)
	account := &Account{
		ID:       101,
		Name:     "codex-oauth-1",
		Platform: PlatformOpenAI,
		Type:     AccountTypeOAuth,
		ProxyID:  &proxyID,
		Proxy:    &Proxy{ID: proxyID, Protocol: "socks5h", Host: "127.0.0.1", Port: 1080},
		Credentials: map[string]any{
			"access_token":       "tok-secret-oauth-xyz",
			"chatgpt_account_id": "acct-chatgpt-999",
		},
	}

	bank, err := dubias.DefaultTokenizerBank()
	require.NoError(t, err)
	expectedClasses, _, _, ok := dubias.ExpectedTokenizerClasses(bank, "gpt-5.4")
	require.True(t, ok)
	require.NotEmpty(t, expectedClasses)
	var targetClass dubias.TokenizerClass
	for _, cls := range bank.Classes {
		if cls.ID == expectedClasses[0] {
			targetClass = cls
			break
		}
	}
	tokLookup := map[string]int{bank.WrapProbe(""): 30}
	for j, pr := range bank.Probes {
		tokLookup[bank.WrapProbe(pr.Text)] = 30 + targetClass.Counts[j]
	}

	numbersText := dubiasTestModelLikeNumbers(true, 332)
	var seenProxies []string
	var seenHost, seenAuth, seenAcctHeader, seenUA string
	var mu sync.Mutex

	upstream := &dubiasStubHTTPUpstream{
		handler: func(req *http.Request, proxyURL string, _ int64, _ *tlsfingerprint.Profile) (*http.Response, error) {
			rawBody, err := io.ReadAll(req.Body)
			require.NoError(t, err)
			mu.Lock()
			seenProxies = append(seenProxies, proxyURL)
			seenHost = req.Host
			seenAuth = req.Header.Get("Authorization")
			seenAcctHeader = req.Header.Get("ChatGPT-Account-Id")
			seenUA = req.Header.Get("User-Agent")
			mu.Unlock()

			require.Equal(t, chatgptCodexURL, req.URL.String())
			require.True(t, gjson.GetBytes(rawBody, "stream").Bool())
			require.False(t, gjson.GetBytes(rawBody, "store").Bool())
			require.NotEmpty(t, gjson.GetBytes(rawBody, "instructions").String())

			prompt := gjson.GetBytes(rawBody, "input.0.content.0.text").String()
			if tokCount, isTok := tokLookup[prompt]; isTok {
				sse := "event: response.completed\n" +
					`data: {"type":"response.completed","response":{"id":"resp_tok","model":"gpt-5.4-2026-04-01","usage":{"input_tokens":` + strconv.Itoa(tokCount) + `,"output_tokens":1}}}` + "\n\n"
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
					Body:       io.NopCloser(strings.NewReader(sse)),
				}, nil
			}
			sse := "event: response.created\n" +
				`data: {"type":"response.created","response":{"id":"resp_1","model":"gpt-5.4-2026-04-01"}}` + "\n\n" +
				"event: response.output_text.delta\n" +
				`data: {"type":"response.output_text.delta","delta":` + strconv.Quote(numbersText) + `}` + "\n\n" +
				"event: response.completed\n" +
				`data: {"type":"response.completed","response":{"id":"resp_1","model":"gpt-5.4-2026-04-01","usage":{"input_tokens":120,"output_tokens":350}}}` + "\n\n"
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
	svc.detectorLoader = func(context.Context) (*dubias.Detector, error) { return det, nil }

	res, err := svc.RunProbe(context.Background(), account.ID, DubiasProbeRequest{
		Model:          "gpt-5.4",
		Count:          3,
		Parallel:       3,
		TokenizerProbe: true,
	})
	require.NoError(t, err)
	require.Equal(t, "responses", res.Protocol)
	require.Equal(t, "gpt-5.4", res.Prediction)
	require.Equal(t, "scored", res.Decision)
	require.Equal(t, 3, res.ValidChallenges)
	require.Equal(t, "gpt-5.4-2026-04-01", res.ObservedModel)
	require.NotNil(t, res.Confidence)
	require.Greater(t, *res.Confidence, 0.5)
	require.Len(t, res.TopCandidates, 2)

	require.Equal(t, "chatgpt.com", seenHost)
	require.Equal(t, "Bearer tok-secret-oauth-xyz", seenAuth)
	require.Equal(t, "acct-chatgpt-999", seenAcctHeader)
	require.Equal(t, CodexCanonicalUserAgent(), seenUA)
	for _, p := range seenProxies {
		require.Equal(t, "socks5h://127.0.0.1:1080", p)
	}

	require.NotNil(t, res.Tokenizer)
	require.Empty(t, res.Tokenizer.Error)
	require.NotNil(t, res.Tokenizer.Verdict)
	require.Equal(t, "exact", res.Tokenizer.Verdict.Kind)
	require.NotNil(t, res.Tokenizer.Verdict.Claim)
	require.Equal(t, "consistent", res.Tokenizer.Verdict.Claim.Status)
}

func TestDubiasProbeService_FailClosedProxyAndSecretRedaction(t *testing.T) {
	proxyID := int64(99)
	account := &Account{
		ID:       202,
		Name:     "openai-key-bound-proxy",
		Platform: PlatformOpenAI,
		Type:     AccountTypeAPIKey,
		ProxyID:  &proxyID,
		Proxy:    nil, // Bound proxy missing/unloaded -> MUST fail closed, NEVER dial direct!
		Credentials: map[string]any{
			"api_key":  "sk-super-secret-api-key-999",
			"base_url": "https://api.example.com/v1",
		},
	}

	var capturedProxy string
	upstream := &dubiasStubHTTPUpstream{
		handler: func(_ *http.Request, proxyURL string, _ int64, _ *tlsfingerprint.Profile) (*http.Response, error) {
			capturedProxy = proxyURL
			return nil, errors.New("dial failed via " + proxyURL + " with key sk-super-secret-api-key-999")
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
	svc.detectorLoader = func(context.Context) (*dubias.Detector, error) { return det, nil }

	res, err := svc.RunProbe(context.Background(), account.ID, DubiasProbeRequest{
		Model:    "gpt-5.4",
		Protocol: "chat_completions",
		Count:    1,
	})
	require.NoError(t, err)
	require.Equal(t, FailClosedProxyURL, capturedProxy, "must never fall back to empty/direct proxyURL when ProxyID is set")
	require.Equal(t, "unscorable", res.Decision)
	require.Len(t, res.Samples, 1)
	require.NotContains(t, res.Samples[0].Error, "sk-super-secret-api-key-999")
	require.NotContains(t, res.Samples[0].Error, FailClosedProxyURL)
	require.Contains(t, res.Samples[0].Error, "[REDACTED]")
}

func TestDubiasProbeService_ConcurrentGuardAndClaudeMessages(t *testing.T) {
	account := &Account{
		ID:       303,
		Name:     "claude-apikey-1",
		Platform: PlatformAnthropic,
		Type:     AccountTypeAPIKey,
		Credentials: map[string]any{
			"api_key":  "sk-ant-secret",
			"base_url": "https://api.anthropic.com",
		},
	}

	blockCh := make(chan struct{})
	startedCh := make(chan struct{}, 1)
	numbersText := dubiasTestModelLikeNumbers(false, 332)
	var calls atomic.Int32

	upstream := &dubiasStubHTTPUpstream{
		handler: func(req *http.Request, _ string, _ int64, _ *tlsfingerprint.Profile) (*http.Response, error) {
			if calls.Add(1) == 1 {
				select {
				case startedCh <- struct{}{}:
				default:
				}
				<-blockCh
			}
			require.Equal(t, "2023-06-01", req.Header.Get("anthropic-version"))
			require.Equal(t, "sk-ant-secret", req.Header.Get("x-api-key"))
			sse := "event: message_start\n" +
				`data: {"type":"message_start","message":{"id":"msg_1","model":"claude-sonnet-4-6","usage":{"input_tokens":10,"cache_creation_input_tokens":5,"cache_read_input_tokens":2}}}` + "\n\n" +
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
	svc.detectorLoader = func(context.Context) (*dubias.Detector, error) { return det, nil }

	doneCh := make(chan *DubiasProbeResult, 1)
	go func() {
		r, runErr := svc.RunProbe(context.Background(), account.ID, DubiasProbeRequest{Model: "claude-sonnet-4-6", Count: 1})
		require.NoError(t, runErr)
		doneCh <- r
	}()

	select {
	case <-startedCh:
	case <-time.After(3 * time.Second):
		t.Fatal("first probe did not start in time")
	}

	// Second concurrent probe on the same account must be rejected with ErrDubiasProbeBusy.
	_, busyErr := svc.RunProbe(context.Background(), account.ID, DubiasProbeRequest{Count: 1})
	require.ErrorIs(t, busyErr, ErrDubiasProbeBusy)

	close(blockCh)
	res := <-doneCh
	require.Equal(t, "messages", res.Protocol)
	require.Equal(t, "partial", res.Decision)
	require.Equal(t, "gpt-5.4-mini", res.Prediction)
	require.Equal(t, 1, res.ValidChallenges)
	require.Equal(t, "claude-sonnet-4-6", res.ObservedModel)
}

func TestDubiasProbeService_ValidationErrors(t *testing.T) {
	svc := NewDubiasProbeService(&dubiasStubAccountRepo{accounts: map[int64]*Account{}}, nil, &dubiasStubHTTPUpstream{}, nil, nil, nil, nil)

	_, err := svc.RunProbe(context.Background(), 0, DubiasProbeRequest{})
	require.ErrorIs(t, err, ErrDubiasProbeInvalidRequest)

	_, err = svc.RunProbe(context.Background(), 1, DubiasProbeRequest{Count: 4})
	require.ErrorIs(t, err, ErrDubiasProbeInvalidRequest)

	_, err = svc.RunProbe(context.Background(), 1, DubiasProbeRequest{Count: 2, Strict: true})
	require.ErrorIs(t, err, ErrDubiasProbeInvalidRequest)

	_, err = svc.RunProbe(context.Background(), 999, DubiasProbeRequest{Count: 1})
	require.ErrorIs(t, err, ErrAccountNotFound)
}

func TestDubiasProbeService_URLAllowlistAndTokenizerOutputCaps(t *testing.T) {
	cfg := &config.Config{
		Security: config.SecurityConfig{
			URLAllowlist: config.URLAllowlistConfig{
				Enabled:           true,
				UpstreamHosts:     []string{"api.openai.com"},
				AllowPrivateHosts: false,
			},
		},
	}

	blockedAcc := &Account{
		ID:       401,
		Name:     "blocked-metadata",
		Platform: PlatformOpenAI,
		Type:     AccountTypeAPIKey,
		Credentials: map[string]any{
			"api_key":  "sk-test",
			"base_url": "https://169.254.169.254",
		},
	}
	unlistedAcc := &Account{
		ID:       402,
		Name:     "unlisted-host",
		Platform: PlatformOpenAI,
		Type:     AccountTypeAPIKey,
		Credentials: map[string]any{
			"api_key":  "sk-test",
			"base_url": "https://evil.internal.example",
		},
	}
	svc := NewDubiasProbeService(
		&dubiasStubAccountRepo{accounts: map[int64]*Account{
			blockedAcc.ID:  blockedAcc,
			unlistedAcc.ID: unlistedAcc,
		}},
		nil,
		&dubiasStubHTTPUpstream{},
		nil,
		nil,
		nil,
		cfg,
	)

	_, err := svc.RunProbe(context.Background(), blockedAcc.ID, DubiasProbeRequest{Count: 1})
	require.ErrorIs(t, err, ErrDubiasProbeInvalidRequest)

	_, err = svc.RunProbe(context.Background(), unlistedAcc.ID, DubiasProbeRequest{Count: 1})
	require.ErrorIs(t, err, ErrDubiasProbeInvalidRequest)

	// Verify tokenizer probe caps output tokens on Chat Completions and API-key Responses,
	// while omitting max_output_tokens for Codex OAuth (rejected by chatgpt.com).
	chatBody := buildDubiasProbePayload(&dubiasProbeTarget{protocol: dubias.APIChatCompletions, upstreamModel: "gpt-5.4"}, "hi", true)
	require.Equal(t, dubiasTokenizerMaxOutputTokens, chatBody["max_tokens"])

	respAPIKeyBody := buildDubiasProbePayload(&dubiasProbeTarget{protocol: dubias.APIResponses, upstreamModel: "gpt-5.4", transport: dubiasTransportStandard}, "hi", true)
	require.Equal(t, dubiasTokenizerMaxOutputTokens, respAPIKeyBody["max_output_tokens"])

	respOAuthBody := buildDubiasProbePayload(&dubiasProbeTarget{protocol: dubias.APIResponses, upstreamModel: "gpt-5.4", transport: dubiasTransportCodexOAuth}, "hi", true)
	_, hasMaxOut := respOAuthBody["max_output_tokens"]
	require.False(t, hasMaxOut, "codex oauth responses endpoint rejects max_output_tokens")
}

func TestDubiasProbeService_GeminiAPIKeyAndOAuthCodeAssist(t *testing.T) {
	bank, err := dubias.DefaultTokenizerBank()
	require.NoError(t, err)
	expectedClasses, _, _, ok := dubias.ExpectedTokenizerClasses(bank, "gemini-3.5-flash")
	require.True(t, ok)
	require.NotEmpty(t, expectedClasses)
	var targetClass dubias.TokenizerClass
	for _, cls := range bank.Classes {
		if cls.ID == expectedClasses[0] {
			targetClass = cls
			break
		}
	}
	tokLookup := map[string]int{bank.WrapProbe(""): 12}
	for j, pr := range bank.Probes {
		tokLookup[bank.WrapProbe(pr.Text)] = 12 + targetClass.Counts[j]
	}

	numbersText := dubiasTestModelLikeNumbers(true, 332)

	t.Run("gemini apikey with thinking part skip and tokenizer probe", func(t *testing.T) {
		account := &Account{
			ID:       501,
			Name:     "gemini-apikey-1",
			Platform: PlatformGemini,
			Type:     AccountTypeAPIKey,
			Credentials: map[string]any{
				"api_key":  "AIza-secret-gemini-key",
				"base_url": "https://generativelanguage.googleapis.com",
			},
		}
		var seenURL, seenKey string
		var mu sync.Mutex
		upstream := &dubiasStubHTTPUpstream{
			handler: func(req *http.Request, _ string, _ int64, _ *tlsfingerprint.Profile) (*http.Response, error) {
				rawBody, readErr := io.ReadAll(req.Body)
				require.NoError(t, readErr)
				mu.Lock()
				seenURL = req.URL.String()
				seenKey = req.Header.Get("x-goog-api-key")
				mu.Unlock()

				prompt := gjson.GetBytes(rawBody, "contents.0.parts.0.text").String()
				if tokCount, isTok := tokLookup[prompt]; isTok {
					require.Equal(t, int64(dubiasTokenizerMaxOutputTokens), gjson.GetBytes(rawBody, "generationConfig.maxOutputTokens").Int())
					sse := `data: {"candidates":[{"content":{"parts":[{"text":"ok"}]}}],"modelVersion":"gemini-3.5-flash-001","responseId":"gem_tok","usageMetadata":{"promptTokenCount":` + strconv.Itoa(tokCount) + `}}` + "\n\n"
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
						Body:       io.NopCloser(strings.NewReader(sse)),
					}, nil
				}
				// Include a thought part containing numbers 1, 2, 3 that MUST be skipped.
				sse := `data: {"candidates":[{"content":{"parts":[{"text":"thinking 1 2 3 4 5","thought":true}]}}],"modelVersion":"gemini-3.5-flash-001","responseId":"gem_1"}` + "\n\n" +
					`data: {"candidates":[{"content":{"parts":[{"text":` + strconv.Quote(numbersText) + `}]}}],"usageMetadata":{"promptTokenCount":88}}` + "\n\n"
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
					Body:       io.NopCloser(strings.NewReader(sse)),
				}, nil
			},
		}

		det := buildOfflineDubiasDetector(t)
		svc := NewDubiasProbeService(&dubiasStubAccountRepo{accounts: map[int64]*Account{account.ID: account}}, nil, upstream, nil, nil, nil, &config.Config{})
		svc.detectorLoader = func(context.Context) (*dubias.Detector, error) { return det, nil }

		res, runErr := svc.RunProbe(context.Background(), account.ID, DubiasProbeRequest{
			Count:          3,
			Parallel:       3,
			TokenizerProbe: true,
		})
		require.NoError(t, runErr)
		require.Equal(t, "gemini", res.Protocol)
		require.Equal(t, "gemini-3.5-flash", res.RequestedModel)
		require.Equal(t, "gemini-3.5-flash-001", res.ObservedModel)
		require.Equal(t, "scored", res.Decision)
		require.Equal(t, 3, res.ValidChallenges)
		require.Equal(t, "https://generativelanguage.googleapis.com/v1beta/models/gemini-3.5-flash:streamGenerateContent?alt=sse", seenURL)
		require.Equal(t, "AIza-secret-gemini-key", seenKey)
		require.NotNil(t, res.Tokenizer)
		require.Empty(t, res.Tokenizer.Error)
		require.NotNil(t, res.Tokenizer.Verdict)
		require.Equal(t, "exact", res.Tokenizer.Verdict.Kind)
		require.NotNil(t, res.Tokenizer.Verdict.Claim)
		require.Equal(t, "consistent", res.Tokenizer.Verdict.Claim.Status)
	})

	t.Run("gemini oauth code assist wraps request and parses response envelope", func(t *testing.T) {
		account := &Account{
			ID:       502,
			Name:     "gemini-oauth-codeassist",
			Platform: PlatformGemini,
			Type:     AccountTypeOAuth,
			Credentials: map[string]any{
				"access_token": "ya29.secret-oauth-token",
				"project_id":   "proj-12345",
			},
		}
		var seenURL, seenAuth, seenProject, seenModel string
		upstream := &dubiasStubHTTPUpstream{
			handler: func(req *http.Request, _ string, _ int64, _ *tlsfingerprint.Profile) (*http.Response, error) {
				rawBody, _ := io.ReadAll(req.Body)
				seenURL = req.URL.String()
				seenAuth = req.Header.Get("Authorization")
				seenProject = gjson.GetBytes(rawBody, "project").String()
				seenModel = gjson.GetBytes(rawBody, "model").String()
				require.NotEmpty(t, gjson.GetBytes(rawBody, "request.contents.0.parts.0.text").String())
				sse := `data: {"response":{"candidates":[{"content":{"parts":[{"text":` + strconv.Quote(numbersText) + `}]}}],"modelVersion":"gemini-3.5-flash","usageMetadata":{"promptTokenCount":55}}}` + "\n\n"
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
					Body:       io.NopCloser(strings.NewReader(sse)),
				}, nil
			},
		}
		det := buildOfflineDubiasDetector(t)
		svc := NewDubiasProbeService(&dubiasStubAccountRepo{accounts: map[int64]*Account{account.ID: account}}, nil, upstream, nil, nil, nil, &config.Config{})
		svc.detectorLoader = func(context.Context) (*dubias.Detector, error) { return det, nil }

		res, runErr := svc.RunProbe(context.Background(), account.ID, DubiasProbeRequest{Count: 1})
		require.NoError(t, runErr)
		require.Equal(t, "gemini", res.Protocol)
		require.Equal(t, 1, res.ValidChallenges)
		require.Contains(t, seenURL, "/v1internal:streamGenerateContent?alt=sse")
		require.Equal(t, "Bearer ya29.secret-oauth-token", seenAuth)
		require.Equal(t, "proj-12345", seenProject)
		require.Equal(t, "gemini-3.5-flash", seenModel)
	})

	t.Run("gemini vertex service account with api key", func(t *testing.T) {
		account := &Account{
			ID:       503,
			Name:     "gemini-vertex-key",
			Platform: PlatformGemini,
			Type:     AccountTypeServiceAccount,
			Credentials: map[string]any{
				"auth_mode": "apikey",
				"api_key":   "AQ.secret-vertex-key",
			},
		}
		var seenURL, seenKey string
		upstream := &dubiasStubHTTPUpstream{
			handler: func(req *http.Request, _ string, _ int64, _ *tlsfingerprint.Profile) (*http.Response, error) {
				seenURL = req.URL.String()
				seenKey = req.Header.Get("x-goog-api-key")
				sse := `data: {"candidates":[{"content":{"parts":[{"text":` + strconv.Quote(numbersText) + `}]}}],"usageMetadata":{"promptTokenCount":40}}` + "\n\n"
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
					Body:       io.NopCloser(strings.NewReader(sse)),
				}, nil
			},
		}
		det := buildOfflineDubiasDetector(t)
		svc := NewDubiasProbeService(&dubiasStubAccountRepo{accounts: map[int64]*Account{account.ID: account}}, nil, upstream, nil, nil, nil, &config.Config{})
		svc.detectorLoader = func(context.Context) (*dubias.Detector, error) { return det, nil }

		res, runErr := svc.RunProbe(context.Background(), account.ID, DubiasProbeRequest{Model: "gemini-2.5-flash", Count: 1})
		require.NoError(t, runErr)
		require.Equal(t, "gemini", res.Protocol)
		require.Equal(t, 1, res.ValidChallenges)
		require.Contains(t, seenURL, "aiplatform.googleapis.com")
		require.Equal(t, "AQ.secret-vertex-key", seenKey)
	})
}

func TestDubiasProbeService_GrokOAuthAndAPIKey(t *testing.T) {
	numbersText := dubiasTestModelLikeNumbers(false, 332)

	t.Run("grok oauth uses cli-chat-proxy responses with CLI headers", func(t *testing.T) {
		account := &Account{
			ID:       601,
			Name:     "grok-oauth-1",
			Platform: PlatformGrok,
			Type:     AccountTypeOAuth,
			Credentials: map[string]any{
				"access_token": "xai-oauth-secret-tok",
			},
		}
		var seenURL, seenAuth, seenClientID string
		upstream := &dubiasStubHTTPUpstream{
			handler: func(req *http.Request, _ string, _ int64, _ *tlsfingerprint.Profile) (*http.Response, error) {
				seenURL = req.URL.String()
				seenAuth = req.Header.Get("Authorization")
				seenClientID = req.Header.Get("x-grok-client-identifier")
				sse := "event: response.output_text.delta\n" +
					`data: {"type":"response.output_text.delta","delta":` + strconv.Quote(numbersText) + `}` + "\n\n" +
					"event: response.completed\n" +
					`data: {"type":"response.completed","response":{"id":"resp_grok","model":"grok-4.5","usage":{"input_tokens":50}}}` + "\n\n"
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
					Body:       io.NopCloser(strings.NewReader(sse)),
				}, nil
			},
		}
		det := buildOfflineDubiasDetector(t)
		svc := NewDubiasProbeService(&dubiasStubAccountRepo{accounts: map[int64]*Account{account.ID: account}}, nil, upstream, nil, nil, nil, &config.Config{})
		svc.detectorLoader = func(context.Context) (*dubias.Detector, error) { return det, nil }

		res, err := svc.RunProbe(context.Background(), account.ID, DubiasProbeRequest{Count: 1})
		require.NoError(t, err)
		require.Equal(t, "responses", res.Protocol)
		require.Equal(t, grokDefaultResponsesModel, res.RequestedModel)
		require.Equal(t, 1, res.ValidChallenges)
		require.Equal(t, "https://cli-chat-proxy.grok.com/v1/responses", seenURL)
		require.Equal(t, "Bearer xai-oauth-secret-tok", seenAuth)
		require.NotEmpty(t, seenClientID)
	})

	t.Run("grok apikey supports chat_completions without CLI headers", func(t *testing.T) {
		account := &Account{
			ID:       602,
			Name:     "grok-key-1",
			Platform: PlatformGrok,
			Type:     AccountTypeAPIKey,
			Credentials: map[string]any{
				"api_key": "xai-key-secret",
			},
		}
		var seenURL, seenAuth, seenClientID string
		upstream := &dubiasStubHTTPUpstream{
			handler: func(req *http.Request, _ string, _ int64, _ *tlsfingerprint.Profile) (*http.Response, error) {
				seenURL = req.URL.String()
				seenAuth = req.Header.Get("Authorization")
				seenClientID = req.Header.Get("x-grok-client-identifier")
				sse := `data: {"id":"chatcmpl_1","model":"grok-4.5","choices":[{"delta":{"content":` + strconv.Quote(numbersText) + `}}]}` + "\n\n" +
					`data: {"id":"chatcmpl_1","model":"grok-4.5","choices":[],"usage":{"prompt_tokens":42}}` + "\n\n" +
					"data: [DONE]\n\n"
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
					Body:       io.NopCloser(strings.NewReader(sse)),
				}, nil
			},
		}
		det := buildOfflineDubiasDetector(t)
		svc := NewDubiasProbeService(&dubiasStubAccountRepo{accounts: map[int64]*Account{account.ID: account}}, nil, upstream, nil, nil, nil, &config.Config{})
		svc.detectorLoader = func(context.Context) (*dubias.Detector, error) { return det, nil }

		res, err := svc.RunProbe(context.Background(), account.ID, DubiasProbeRequest{Protocol: "chat_completions", Count: 1})
		require.NoError(t, err)
		require.Equal(t, "chat_completions", res.Protocol)
		require.Equal(t, 1, res.ValidChallenges)
		require.Equal(t, "https://api.x.ai/v1/chat/completions", seenURL)
		require.Equal(t, "Bearer xai-key-secret", seenAuth)
		require.Empty(t, seenClientID)
	})
}

func TestDubiasProbeService_BedrockVertexAndAntigravity(t *testing.T) {
	numbersText := dubiasTestModelLikeNumbers(true, 332)

	t.Run("anthropic bedrock sigv4 invokes non-streaming JSON without anthropic-beta", func(t *testing.T) {
		account := &Account{
			ID:       701,
			Name:     "bedrock-sigv4",
			Platform: PlatformAnthropic,
			Type:     AccountTypeBedrock,
			Credentials: map[string]any{
				"aws_access_key_id":     "AKIA_TEST_KEY",
				"aws_secret_access_key": "secret-aws-key-value",
				"aws_region":            "us-east-1",
			},
		}
		var seenURL, seenAuth, seenBeta string
		upstream := &dubiasStubHTTPUpstream{
			handler: func(req *http.Request, _ string, _ int64, _ *tlsfingerprint.Profile) (*http.Response, error) {
				rawBody, _ := io.ReadAll(req.Body)
				seenURL = req.URL.String()
				seenAuth = req.Header.Get("Authorization")
				seenBeta = req.Header.Get("anthropic-beta")
				require.Equal(t, "bedrock-2023-05-31", gjson.GetBytes(rawBody, "anthropic_version").String())
				require.False(t, gjson.GetBytes(rawBody, "model").Exists())
				respJSON := `{"id":"msg_br","model":"claude-sonnet-4-6","content":[{"type":"text","text":` + strconv.Quote(numbersText) + `}],"usage":{"input_tokens":60,"output_tokens":340}}`
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(respJSON)),
				}, nil
			},
		}
		det := buildOfflineDubiasDetector(t)
		svc := NewDubiasProbeService(&dubiasStubAccountRepo{accounts: map[int64]*Account{account.ID: account}}, nil, upstream, nil, nil, nil, &config.Config{})
		svc.detectorLoader = func(context.Context) (*dubias.Detector, error) { return det, nil }

		res, err := svc.RunProbe(context.Background(), account.ID, DubiasProbeRequest{Model: "claude-sonnet-4-6", Count: 1})
		require.NoError(t, err)
		require.Equal(t, "messages", res.Protocol)
		require.Equal(t, 1, res.ValidChallenges)
		require.Contains(t, seenURL, "bedrock-runtime.us-east-1.amazonaws.com/model/")
		require.Contains(t, seenURL, "/invoke")
		require.Contains(t, seenAuth, "AWS4-HMAC-SHA256")
		require.Empty(t, seenBeta)
	})

	t.Run("anthropic vertex service account", func(t *testing.T) {
		account := &Account{
			ID:       702,
			Name:     "vertex-claude",
			Platform: PlatformAnthropic,
			Type:     AccountTypeServiceAccount,
			Credentials: map[string]any{
				"project_id":   "my-gcp-project",
				"location":     "us-east5",
				"access_token": "ya29.vertex-claude-token",
			},
		}
		var seenURL, seenAuth string
		upstream := &dubiasStubHTTPUpstream{
			handler: func(req *http.Request, _ string, _ int64, _ *tlsfingerprint.Profile) (*http.Response, error) {
				rawBody, _ := io.ReadAll(req.Body)
				seenURL = req.URL.String()
				seenAuth = req.Header.Get("Authorization")
				require.Equal(t, "vertex-2023-10-16", gjson.GetBytes(rawBody, "anthropic_version").String())
				require.False(t, gjson.GetBytes(rawBody, "model").Exists())
				sse := `data: {"type":"message_start","message":{"id":"msg_vtx","model":"claude-sonnet-4-6","usage":{"input_tokens":33}}}` + "\n\n" +
					`data: {"type":"content_block_delta","delta":{"type":"text_delta","text":` + strconv.Quote(numbersText) + `}}` + "\n\n" +
					`data: {"type":"message_stop"}` + "\n\n"
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
					Body:       io.NopCloser(strings.NewReader(sse)),
				}, nil
			},
		}
		det := buildOfflineDubiasDetector(t)
		svc := NewDubiasProbeService(&dubiasStubAccountRepo{accounts: map[int64]*Account{account.ID: account}}, nil, upstream, nil, nil, nil, &config.Config{})
		svc.detectorLoader = func(context.Context) (*dubias.Detector, error) { return det, nil }

		res, err := svc.RunProbe(context.Background(), account.ID, DubiasProbeRequest{Model: "claude-sonnet-4-6", Count: 1})
		require.NoError(t, err)
		require.Equal(t, "messages", res.Protocol)
		require.Equal(t, 1, res.ValidChallenges)
		require.Contains(t, seenURL, "us-east5-aiplatform.googleapis.com")
		require.Contains(t, seenURL, ":streamRawPredict")
		require.Equal(t, "Bearer ya29.vertex-claude-token", seenAuth)
	})

	t.Run("antigravity apikey routes gemini-* to gemini and claude-* to messages", func(t *testing.T) {
		account := &Account{
			ID:       703,
			Name:     "ag-apikey",
			Platform: PlatformAntigravity,
			Type:     AccountTypeAPIKey,
			Credentials: map[string]any{
				"api_key":  "sk-ag-secret",
				"base_url": "https://relay.example.com",
			},
		}
		var seenURLs []string
		upstream := &dubiasStubHTTPUpstream{
			handler: func(req *http.Request, _ string, _ int64, _ *tlsfingerprint.Profile) (*http.Response, error) {
				seenURLs = append(seenURLs, req.URL.String())
				if strings.Contains(req.URL.Path, "streamGenerateContent") {
					sse := `data: {"candidates":[{"content":{"parts":[{"text":` + strconv.Quote(numbersText) + `}]}}],"usageMetadata":{"promptTokenCount":44}}` + "\n\n"
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(sse))}, nil
				}
				sse := `data: {"type":"content_block_delta","delta":{"type":"text_delta","text":` + strconv.Quote(numbersText) + `}}` + "\n\n"
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(sse))}, nil
			},
		}
		det := buildOfflineDubiasDetector(t)
		svc := NewDubiasProbeService(&dubiasStubAccountRepo{accounts: map[int64]*Account{account.ID: account}}, nil, upstream, nil, nil, nil, &config.Config{})
		svc.detectorLoader = func(context.Context) (*dubias.Detector, error) { return det, nil }

		resGem, err := svc.RunProbe(context.Background(), account.ID, DubiasProbeRequest{Model: "gemini-2.5-flash", Count: 1})
		require.NoError(t, err)
		require.Equal(t, "gemini", resGem.Protocol)
		require.Equal(t, 1, resGem.ValidChallenges)

		resClaude, err := svc.RunProbe(context.Background(), account.ID, DubiasProbeRequest{Model: "claude-sonnet-4-6", Count: 1})
		require.NoError(t, err)
		require.Equal(t, "messages", resClaude.Protocol)
		require.Equal(t, 1, resClaude.ValidChallenges)

		require.Len(t, seenURLs, 2)
		require.Equal(t, "https://relay.example.com/antigravity/v1beta/models/gemini-2.5-flash:streamGenerateContent?alt=sse", seenURLs[0])
		require.Equal(t, "https://relay.example.com/antigravity/v1/messages?beta=true", seenURLs[1])

		// Antigravity API-key without base_url must fail closed rather than leaking keys.
		missingBaseAcc := &Account{
			ID:          705,
			Name:        "ag-apikey-no-base",
			Platform:    PlatformAntigravity,
			Type:        AccountTypeAPIKey,
			Credentials: map[string]any{"api_key": "sk-ag-relay-key"},
		}
		svcMissing := NewDubiasProbeService(&dubiasStubAccountRepo{accounts: map[int64]*Account{missingBaseAcc.ID: missingBaseAcc}}, nil, upstream, nil, nil, nil, &config.Config{})
		_, missingErr := svcMissing.RunProbe(context.Background(), missingBaseAcc.ID, DubiasProbeRequest{Model: "gemini-2.5-flash", Count: 1})
		require.ErrorIs(t, missingErr, ErrDubiasProbeInvalidRequest)
		_, missingClaudeErr := svcMissing.RunProbe(context.Background(), missingBaseAcc.ID, DubiasProbeRequest{Model: "claude-sonnet-4-6", Count: 1})
		require.ErrorIs(t, missingClaudeErr, ErrDubiasProbeInvalidRequest)
		require.Len(t, seenURLs, 2, "must not dial upstream when antigravity apikey base_url is empty")
	})

	t.Run("antigravity oauth via gateway service", func(t *testing.T) {
		account := &Account{
			ID:       704,
			Name:     "ag-oauth",
			Platform: PlatformAntigravity,
			Type:     AccountTypeOAuth,
			Credentials: map[string]any{
				"access_token": "ya29.ag-secret",
				"project_id":   "ag-proj-1",
			},
		}
		var seenAuth string
		upstream := &dubiasStubHTTPUpstream{
			handler: func(req *http.Request, _ string, _ int64, _ *tlsfingerprint.Profile) (*http.Response, error) {
				seenAuth = req.Header.Get("Authorization")
				sse := `data: {"response":{"candidates":[{"content":{"parts":[{"text":` + strconv.Quote(numbersText) + `}]}}],"modelVersion":"claude-sonnet-4-6","usageMetadata":{"promptTokenCount":66}}}` + "\n\n"
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
					Body:       io.NopCloser(strings.NewReader(sse)),
				}, nil
			},
		}
		agGateway := NewAntigravityGatewayService(nil, nil, nil, nil, nil, upstream, nil, nil)
		det := buildOfflineDubiasDetector(t)
		svc := NewDubiasProbeService(&dubiasStubAccountRepo{accounts: map[int64]*Account{account.ID: account}}, nil, upstream, nil, nil, nil, &config.Config{})
		svc.SetAntigravityGatewayService(agGateway)
		svc.detectorLoader = func(context.Context) (*dubias.Detector, error) { return det, nil }

		res, err := svc.RunProbe(context.Background(), account.ID, DubiasProbeRequest{Model: "claude-sonnet-4-6", Count: 1})
		require.NoError(t, err)
		require.Equal(t, "gemini", res.Protocol)
		require.Equal(t, 1, res.ValidChallenges)
		require.Equal(t, "Bearer ya29.ag-secret", seenAuth)
	})
}

func TestDubiasProbeService_MultiProtocolProvidersAndUnsupportedFailClosed(t *testing.T) {
	numbersText := dubiasTestModelLikeNumbers(true, 332)

	t.Run("deepseek responses uses /responses without /v1 and default deepseek-flash", func(t *testing.T) {
		account := &Account{
			ID:       801,
			Name:     "deepseek-1",
			Platform: PlatformDeepseek,
			Type:     AccountTypeAPIKey,
			Credentials: map[string]any{
				"api_key":      "sk-ds-secret",
				"api_protocol": APIProtocolResponses,
			},
		}
		var seenURL string
		upstream := &dubiasStubHTTPUpstream{
			handler: func(req *http.Request, _ string, _ int64, _ *tlsfingerprint.Profile) (*http.Response, error) {
				seenURL = req.URL.String()
				sse := `data: {"type":"response.output_text.delta","delta":` + strconv.Quote(numbersText) + `}` + "\n\n"
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(sse))}, nil
			},
		}
		det := buildOfflineDubiasDetector(t)
		svc := NewDubiasProbeService(&dubiasStubAccountRepo{accounts: map[int64]*Account{account.ID: account}}, nil, upstream, nil, nil, nil, &config.Config{})
		svc.detectorLoader = func(context.Context) (*dubias.Detector, error) { return det, nil }

		res, err := svc.RunProbe(context.Background(), account.ID, DubiasProbeRequest{Count: 1})
		require.NoError(t, err)
		require.Equal(t, "responses", res.Protocol)
		require.Equal(t, "deepseek-flash", res.RequestedModel)
		require.Equal(t, "https://api.deepseek.com/responses", seenURL)
	})

	t.Run("zhipu rejects responses and ollama_cloud anthropic uses bearer", func(t *testing.T) {
		zhipuAcc := &Account{
			ID:          802,
			Name:        "zhipu-1",
			Platform:    PlatformZhipu,
			Type:        AccountTypeAPIKey,
			Credentials: map[string]any{"api_key": "sk-zhipu"},
		}
		ollamaAcc := &Account{
			ID:          803,
			Name:        "ollama-1",
			Platform:    PlatformOllamaCloud,
			Type:        AccountTypeAPIKey,
			Credentials: map[string]any{"api_key": "sk-ollama-tok"},
			Extra:       map[string]any{OllamaCloudAllowedModelsExtraKey: []any{"qwen3.5:397b"}},
		}
		cmdCodeAcc := &Account{
			ID:          804,
			Name:        "cmdcode-1",
			Platform:    PlatformCommandCode,
			Type:        AccountTypeAPIKey,
			Credentials: map[string]any{"api_key": "sk-cmd"},
		}
		var seenURL, seenAuth string
		upstream := &dubiasStubHTTPUpstream{
			handler: func(req *http.Request, _ string, _ int64, _ *tlsfingerprint.Profile) (*http.Response, error) {
				seenURL = req.URL.String()
				seenAuth = req.Header.Get("Authorization")
				sse := `data: {"type":"content_block_delta","delta":{"type":"text_delta","text":` + strconv.Quote(numbersText) + `}}` + "\n\n"
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(sse))}, nil
			},
		}
		det := buildOfflineDubiasDetector(t)
		svc := NewDubiasProbeService(&dubiasStubAccountRepo{accounts: map[int64]*Account{
			zhipuAcc.ID:   zhipuAcc,
			ollamaAcc.ID:  ollamaAcc,
			cmdCodeAcc.ID: cmdCodeAcc,
		}}, nil, upstream, nil, nil, nil, &config.Config{})
		svc.detectorLoader = func(context.Context) (*dubias.Detector, error) { return det, nil }

		_, err := svc.RunProbe(context.Background(), zhipuAcc.ID, DubiasProbeRequest{Protocol: "responses", Count: 1})
		require.ErrorIs(t, err, ErrDubiasProbeInvalidRequest)

		resOllama, err := svc.RunProbe(context.Background(), ollamaAcc.ID, DubiasProbeRequest{Protocol: "messages", Count: 1})
		require.NoError(t, err)
		require.Equal(t, "messages", resOllama.Protocol)
		require.Equal(t, "qwen3.5:397b", resOllama.RequestedModel)
		require.Equal(t, "https://ollama.com/v1/messages", seenURL)
		require.Equal(t, "Bearer sk-ollama-tok", seenAuth)

		resCmd, err := svc.RunProbe(context.Background(), cmdCodeAcc.ID, DubiasProbeRequest{Model: "claude-sonnet-4-6", Count: 1})
		require.NoError(t, err)
		require.Equal(t, "messages", resCmd.Protocol)
		require.Equal(t, "https://api.commandcode.ai/provider/v1/messages", seenURL)
	})

	t.Run("unsupported and unknown apikey platforms fail closed with zero upstream calls", func(t *testing.T) {
		var calls atomic.Int32
		upstream := &dubiasStubHTTPUpstream{
			handler: func(_ *http.Request, _ string, _ int64, _ *tlsfingerprint.Profile) (*http.Response, error) {
				calls.Add(1)
				return nil, errors.New("must never dial upstream for unsupported platform")
			},
		}
		accounts := map[int64]*Account{
			901: {ID: 901, Name: "typesafe", Platform: PlatformTypeSafe, Type: AccountTypeAPIKey, Credentials: map[string]any{"api_key": "sk-ts"}},
			902: {ID: 902, Name: "composite", Platform: PlatformComposite, Type: AccountTypeAPIKey, Credentials: map[string]any{"api_key": "sk-comp"}},
			903: {ID: 903, Name: "unknown", Platform: "some_unknown_vendor", Type: AccountTypeAPIKey, Credentials: map[string]any{"api_key": "sk-unknown"}},
			904: {ID: 904, Name: "cline-bad-proto", Platform: PlatformCline, Type: AccountTypeAPIKey, Credentials: map[string]any{"api_key": "sk-cline"}},
		}
		svc := NewDubiasProbeService(&dubiasStubAccountRepo{accounts: accounts}, nil, upstream, nil, nil, nil, &config.Config{})

		for _, id := range []int64{901, 902, 903} {
			_, err := svc.RunProbe(context.Background(), id, DubiasProbeRequest{Count: 1})
			require.ErrorIs(t, err, ErrDubiasProbeInvalidRequest, "account %d must be rejected fail-closed", id)
		}
		_, err := svc.RunProbe(context.Background(), 904, DubiasProbeRequest{Protocol: "responses", Count: 1})
		require.ErrorIs(t, err, ErrDubiasProbeInvalidRequest)
		require.Zero(t, calls.Load(), "no upstream request may be sent for rejected accounts")
	})
}

func TestDubiasProbeService_CodexTLSProfileClientIdentityAndShadowGuard(t *testing.T) {
	numbersText := dubiasTestModelLikeNumbers(true, 332)
	makeResp := func() (*http.Response, error) {
		sse := "event: response.output_text.delta\n" +
			`data: {"type":"response.output_text.delta","delta":` + strconv.Quote(numbersText) + `}` + "\n\n" +
			"event: response.completed\n" +
			`data: {"type":"response.completed","response":{"id":"resp_1","model":"gpt-5.4","usage":{"input_tokens":40}}}` + "\n\n"
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader(sse)),
		}, nil
	}

	t.Run("codex oauth uses CodexRustlsProfile by default and nil when enable_tls_fingerprint=false", func(t *testing.T) {
		defaultAcc := &Account{
			ID:       911,
			Name:     "codex-default-tls",
			Platform: PlatformOpenAI,
			Type:     AccountTypeOAuth,
			Credentials: map[string]any{
				"access_token":       "tok-default-tls",
				"chatgpt_account_id": "acct-1",
			},
		}
		optOutAcc := &Account{
			ID:       912,
			Name:     "codex-optout-tls",
			Platform: PlatformOpenAI,
			Type:     AccountTypeOAuth,
			Credentials: map[string]any{
				"access_token":       "tok-optout-tls",
				"chatgpt_account_id": "acct-2",
			},
			Extra: map[string]any{
				"enable_tls_fingerprint": false,
			},
		}

		var seenProfiles []*tlsfingerprint.Profile
		upstream := &dubiasStubHTTPUpstream{
			handler: func(_ *http.Request, _ string, _ int64, profile *tlsfingerprint.Profile) (*http.Response, error) {
				seenProfiles = append(seenProfiles, profile)
				return makeResp()
			},
		}
		det := buildOfflineDubiasDetector(t)
		svc := NewDubiasProbeService(&dubiasStubAccountRepo{accounts: map[int64]*Account{
			defaultAcc.ID: defaultAcc,
			optOutAcc.ID:  optOutAcc,
		}}, nil, upstream, nil, nil, nil, &config.Config{})
		svc.detectorLoader = func(context.Context) (*dubias.Detector, error) { return det, nil }

		_, err := svc.RunProbe(context.Background(), defaultAcc.ID, DubiasProbeRequest{Count: 1})
		require.NoError(t, err)
		_, err = svc.RunProbe(context.Background(), optOutAcc.ID, DubiasProbeRequest{Count: 1})
		require.NoError(t, err)

		require.Len(t, seenProfiles, 2)
		require.NotNil(t, seenProfiles[0], "codex oauth probe must default to built-in CodexRustlsProfile")
		require.Equal(t, tlsfingerprint.CodexRustlsProfile().Name, seenProfiles[0].Name)
		require.Nil(t, seenProfiles[1], "enable_tls_fingerprint=false must disable TLS fingerprint profile")
	})

	t.Run("codex oauth respects codex_client_profile and ForceCodexCLI override", func(t *testing.T) {
		desktopAcc := &Account{
			ID:       913,
			Name:     "codex-desktop-macos",
			Platform: PlatformOpenAI,
			Type:     AccountTypeOAuth,
			Credentials: map[string]any{
				"access_token":       "tok-desktop",
				"chatgpt_account_id": "acct-desk",
			},
			Extra: map[string]any{
				"codex_client_profile": map[string]any{
					"client":      "desktop",
					"platform":    "macos",
					"versionMode": "latest",
				},
			},
		}

		var seenOriginator, seenUA string
		upstream := &dubiasStubHTTPUpstream{
			handler: func(req *http.Request, _ string, _ int64, _ *tlsfingerprint.Profile) (*http.Response, error) {
				seenOriginator = req.Header.Get("Originator")
				seenUA = req.Header.Get("User-Agent")
				return makeResp()
			},
		}
		det := buildOfflineDubiasDetector(t)
		repo := &dubiasStubAccountRepo{accounts: map[int64]*Account{desktopAcc.ID: desktopAcc}}

		// Without ForceCodexCLI: uses desktop/macos client profile identity.
		svcDesktop := NewDubiasProbeService(repo, nil, upstream, nil, nil, nil, &config.Config{})
		svcDesktop.detectorLoader = func(context.Context) (*dubias.Detector, error) { return det, nil }
		_, err := svcDesktop.RunProbe(context.Background(), desktopAcc.ID, DubiasProbeRequest{Count: 1})
		require.NoError(t, err)
		require.Equal(t, "Codex Desktop", seenOriginator)
		require.Contains(t, seenUA, "Codex Desktop/")

		// With ForceCodexCLI: overrides desktop profile back to canonical CLI identity.
		forceCfg := &config.Config{}
		forceCfg.Gateway.ForceCodexCLI = true
		svcForceCLI := NewDubiasProbeService(repo, nil, upstream, nil, nil, nil, forceCfg)
		svcForceCLI.detectorLoader = func(context.Context) (*dubias.Detector, error) { return det, nil }
		_, err = svcForceCLI.RunProbe(context.Background(), desktopAcc.ID, DubiasProbeRequest{Count: 1})
		require.NoError(t, err)
		require.Equal(t, "codex_cli_rs", seenOriginator)
		require.Equal(t, CodexCanonicalUserAgent(), seenUA)
	})

	t.Run("spark shadow defaults to supported model and rejects unsupported parent-only model", func(t *testing.T) {
		parentID := int64(920)
		parent := &Account{
			ID:       parentID,
			Name:     "codex-parent",
			Platform: PlatformOpenAI,
			Type:     AccountTypeOAuth,
			Credentials: map[string]any{
				"access_token":       "tok-parent-secret",
				"chatgpt_account_id": "acct-parent",
			},
		}
		shadow := &Account{
			ID:              921,
			Name:            "codex-spark-shadow",
			Platform:        PlatformOpenAI,
			Type:            AccountTypeOAuth,
			ParentAccountID: &parentID,
			QuotaDimension:  QuotaDimensionSpark,
			Credentials: map[string]any{
				"model_mapping": map[string]any{
					"gpt-5.3-codex-spark": "gpt-5.3-codex-spark",
				},
			},
		}
		var seenModel string
		upstream := &dubiasStubHTTPUpstream{
			handler: func(req *http.Request, _ string, _ int64, _ *tlsfingerprint.Profile) (*http.Response, error) {
				rawBody, _ := io.ReadAll(req.Body)
				seenModel = gjson.GetBytes(rawBody, "model").String()
				return makeResp()
			},
		}
		det := buildOfflineDubiasDetector(t)
		svc := NewDubiasProbeService(&dubiasStubAccountRepo{accounts: map[int64]*Account{
			parent.ID: parent,
			shadow.ID: shadow,
		}}, nil, upstream, nil, nil, nil, &config.Config{})
		svc.detectorLoader = func(context.Context) (*dubias.Detector, error) { return det, nil }

		// Explicitly requesting parent-only model must be rejected.
		_, err := svc.RunProbe(context.Background(), shadow.ID, DubiasProbeRequest{Model: "gpt-5.4", Count: 1})
		require.ErrorIs(t, err, ErrDubiasProbeInvalidRequest)

		// Empty model defaults to the shadow's supported mapped model.
		res, err := svc.RunProbe(context.Background(), shadow.ID, DubiasProbeRequest{Count: 1})
		require.NoError(t, err)
		require.Equal(t, "gpt-5.3-codex-spark", res.RequestedModel)
		require.Equal(t, "gpt-5.3-codex-spark", seenModel)
	})

	t.Run("validateProbeBaseURL redacts embedded credentials in error", func(t *testing.T) {
		cfg := &config.Config{
			Security: config.SecurityConfig{
				URLAllowlist: config.URLAllowlistConfig{
					Enabled:       true,
					UpstreamHosts: []string{"api.openai.com"},
				},
			},
		}
		svc := NewDubiasProbeService(nil, nil, nil, nil, nil, nil, cfg)
		_, err := svc.validateProbeBaseURL("https://admin:topsecretpass@169.254.169.254/v1")
		require.Error(t, err)
		require.NotContains(t, err.Error(), "topsecretpass")
	})

	t.Run("openai cpr account resolves responses target without codex spoof headers", func(t *testing.T) {
		account := &Account{
			ID:       950,
			Name:     "openai-cpr-1",
			Platform: PlatformOpenAI,
			Type:     AccountTypeCPR,
			Credentials: map[string]any{
				"api_key":  "cpr-secret-key-1",
				"base_url": "https://cpr.example.com",
			},
		}
		var (
			seenURL        string
			seenAuth       string
			seenBeta       string
			seenOriginator string
			seenProfile    *tlsfingerprint.Profile
			seenBody       []byte
		)
		upstream := &dubiasStubHTTPUpstream{
			handler: func(req *http.Request, _ string, _ int64, profile *tlsfingerprint.Profile) (*http.Response, error) {
				seenURL = req.URL.String()
				seenAuth = req.Header.Get("Authorization")
				seenBeta = req.Header.Get("OpenAI-Beta")
				seenOriginator = req.Header.Get("Originator")
				seenProfile = profile
				seenBody, _ = io.ReadAll(req.Body)
				return makeResp()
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
		svc.detectorLoader = func(context.Context) (*dubias.Detector, error) { return det, nil }

		// Reject non-responses protocol on CPR.
		_, err := svc.RunProbe(context.Background(), account.ID, DubiasProbeRequest{
			Model:    "gpt-5.4",
			Protocol: "chat_completions",
			Count:    1,
		})
		require.ErrorIs(t, err, ErrDubiasProbeInvalidRequest)

		// Default/auto protocol resolves to responses and posts to CPR gateway.
		res, err := svc.RunProbe(context.Background(), account.ID, DubiasProbeRequest{
			Model: "gpt-5.4",
			Count: 1,
		})
		require.NoError(t, err)
		require.Equal(t, "responses", res.Protocol)
		require.Equal(t, "https://cpr.example.com/v1/responses", seenURL)
		require.Equal(t, "Bearer cpr-secret-key-1", seenAuth)
		require.Empty(t, seenBeta, "CPR probe should not inject legacy OpenAI-Beta header")
		require.Empty(t, seenOriginator, "CPR probe should not inject Codex originator header")
		require.Nil(t, seenProfile, "CPR probe should not apply OpenAI rustls TLS profile to CPR relay")
		require.True(t, gjson.GetBytes(seenBody, "instructions").Exists(), "CPR responses payload should include instructions")
		require.False(t, gjson.GetBytes(seenBody, "max_output_tokens").Exists(), "CPR responses payload should omit max_output_tokens")
	})
}
