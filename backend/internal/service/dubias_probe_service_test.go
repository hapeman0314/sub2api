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
	mu      sync.Mutex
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

	respAPIKeyBody := buildDubiasProbePayload(&dubiasProbeTarget{protocol: dubias.APIResponses, upstreamModel: "gpt-5.4", isCodexOAuth: false}, "hi", true)
	require.Equal(t, dubiasTokenizerMaxOutputTokens, respAPIKeyBody["max_output_tokens"])

	respOAuthBody := buildDubiasProbePayload(&dubiasProbeTarget{protocol: dubias.APIResponses, upstreamModel: "gpt-5.4", isCodexOAuth: true}, "hi", true)
	_, hasMaxOut := respOAuthBody["max_output_tokens"]
	require.False(t, hasMaxOut, "codex oauth responses endpoint rejects max_output_tokens")
}
