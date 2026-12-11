package service

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	gocache "github.com/patrickmn/go-cache"
	"github.com/tidwall/sjson"
	"go.uber.org/zap"

	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
)

// Model downgrade guard for pooled/relay OpenAI API-key upstreams that
// sticky-route by session identity.
//
// When an upstream silently serves a different/downgraded model than requested
// (e.g. sent gpt-6.2-sol, response declares gpt-5.6-luna):
//   - Pre-output (before flushing bytes to the downstream client): abandons the
//     attempt with an UpstreamFailoverError so the request can reroll session
//     identity on the same pool account or fail over to another account.
//   - Terminal event (when the early event echoed the requested model and the
//     real model only appeared at response completion): logs structured
//     openai_model_downgrade_detected and bumps the per-(account, session)
//     reroll generation so the next turn escapes the downgraded sticky binding.
const (
	ModelDowngradeGuardOff      = "off"
	ModelDowngradeGuardReroll   = "reroll"
	ModelDowngradeGuardFailover = "failover"

	modelDowngradeGuardExtraKey     = "model_downgrade_guard"
	modelDowngradeRerollMaxExtraKey = "model_downgrade_reroll_max"
	defaultModelDowngradeRerollMax  = 2
	maxModelDowngradeRerollMax      = 5

	modelDowngradeRerollTTL = 6 * time.Hour

	// defaultModelDowngradeGuardMaxLineBytes bounds how many bytes a single SSE
	// line may buffer while inspecting leading frames before falling back to
	// direct pass-through (preventing OOM on huge or newline-less frames).
	defaultModelDowngradeGuardMaxLineBytes = 256 * 1024
	// defaultModelDowngradeGuardMaxInspectBytes bounds total bytes inspected
	// across leading SSE lines before switching to direct pass-through.
	defaultModelDowngradeGuardMaxInspectBytes = 512 * 1024

	PoolSessionRerollReasonModelDowngrade = "model_downgrade"
	PoolSessionRerollReasonUpstreamError  = "upstream_error"

	// Non-breaking diagnostic headers exposed when sub2api transparently rerolls
	// a pooled session identity. Standard OpenAI/Codex clients ignore unknown headers.
	HeaderSessionRerolled     = "X-Sub2API-Session-Rerolled"
	HeaderSessionRerollReason = "X-Sub2API-Session-Reroll-Reason"

	modelDowngradeSeedContextKey       = "openai_model_downgrade_seed"
	poolSessionRerollBlockedContextKey = "openai_pool_session_reroll_blocked"
)

type poolSessionRerollState struct {
	generation int
	reason     string
}

var (
	modelDowngradeRerollsMu sync.Mutex
	// modelDowngradeRerolls maps accountID|client-session-seed -> poolSessionRerollState.
	modelDowngradeRerolls = gocache.New(modelDowngradeRerollTTL, 10*time.Minute)
)

// modelDowngradeSessionHeaders are the sticky identities a sub2api-compatible
// upstream reads (see explicitOpenAIHeaderSessionNames).
var modelDowngradeSessionHeaders = explicitOpenAIHeaderSessionNames

// GetModelDowngradeGuardMode returns the configured guard mode. Pool-mode
// OpenAI API-key accounts default to reroll; everything else defaults to off.
func (a *Account) GetModelDowngradeGuardMode() string {
	if a == nil || !a.IsOpenAI() || a.Type != AccountTypeAPIKey {
		return ModelDowngradeGuardOff
	}
	if a.Extra != nil {
		if raw, ok := a.Extra[modelDowngradeGuardExtraKey].(string); ok {
			switch mode := strings.ToLower(strings.TrimSpace(raw)); mode {
			case ModelDowngradeGuardOff, ModelDowngradeGuardReroll, ModelDowngradeGuardFailover:
				return mode
			}
		}
	}
	if a.IsPoolMode() {
		return ModelDowngradeGuardReroll
	}
	return ModelDowngradeGuardOff
}

// GetModelDowngradeRerollMax bounds same-account rerolls per request before
// the request fails over to another account.
func (a *Account) GetModelDowngradeRerollMax() int {
	if a == nil || a.Extra == nil {
		return defaultModelDowngradeRerollMax
	}
	raw, ok := a.Extra[modelDowngradeRerollMaxExtraKey]
	if !ok || raw == nil {
		return defaultModelDowngradeRerollMax
	}
	n := parsePoolModeRetryCount(raw)
	if n < 0 {
		return 0
	}
	if n > maxModelDowngradeRerollMax {
		return maxModelDowngradeRerollMax
	}
	return n
}

// openaiModelsMatchForDowngradeGuard compares the model sent upstream against
// the model reported by the upstream response. It tolerates legitimate snapshot
// date suffixes (e.g. gpt-5.4 vs gpt-5.4-2026-04-01), -latest/-chat-latest
// aliases, provider prefixes, and Codex effort suffixes while strictly catching
// family or tier downgrades (e.g. gpt-5.4 vs gpt-5.4-mini, gpt-6.2-sol vs
// gpt-5.6-luna).
func openaiModelsMatchForDowngradeGuard(sentModel, responseModel string) bool {
	sentModel = strings.TrimSpace(sentModel)
	responseModel = strings.TrimSpace(responseModel)
	if sentModel == "" || responseModel == "" {
		return true
	}
	if strings.EqualFold(sentModel, responseModel) {
		return true
	}
	if upstreamModelsMatchForAudit(sentModel, responseModel) {
		return true
	}
	cSent := canonicalModelForDowngradeGuard(sentModel)
	cResp := canonicalModelForDowngradeGuard(responseModel)
	return cSent != "" && cSent == cResp
}

func canonicalModelForDowngradeGuard(model string) string {
	s := strings.ToLower(strings.TrimSpace(model))
	if s == "" {
		return ""
	}
	if idx := strings.LastIndex(s, "/"); idx >= 0 {
		s = s[idx+1:]
	}
	// Strip known non-tier trailing qualifiers iteratively (e.g. effort + snapshot date).
	for {
		next := stripDowngradeGuardModelQualifier(s)
		if next == s || next == "" {
			break
		}
		s = next
	}
	return s
}

func stripDowngradeGuardModelQualifier(s string) string {
	// Strip -YYYY-MM-DD snapshot suffix (e.g. gpt-5.4-2026-04-01 -> gpt-5.4).
	if len(s) > 11 && s[len(s)-11] == '-' && isCodexDateSuffix(s[len(s)-10:]) {
		return s[:len(s)-11]
	}
	// Strip -YYYYMMDD compact date suffix (e.g. claude-sonnet-4-5-20250929 or gpt-5.4-20260401).
	if len(s) > 9 && s[len(s)-9] == '-' && isCompactDateSuffix(s[len(s)-8:]) {
		return s[:len(s)-9]
	}
	// Strip -MMDD legacy OpenAI snapshot suffix (e.g. gpt-3.5-turbo-0125, gpt-4-0613).
	if len(s) > 5 && s[len(s)-5] == '-' && isShortDateSuffix(s[len(s)-4:]) {
		return s[:len(s)-5]
	}
	// Strip -chat-latest / -latest alias suffixes.
	if trimmed, ok := strings.CutSuffix(s, "-chat-latest"); ok && trimmed != "" {
		return trimmed
	}
	if trimmed, ok := strings.CutSuffix(s, "-latest"); ok && trimmed != "" {
		return trimmed
	}
	// Strip Codex reasoning-effort suffixes (gpt-5.4-high -> gpt-5.4), never touching tier names.
	if strings.HasPrefix(s, "gpt-5") || strings.HasPrefix(s, "gpt-6") {
		for _, effort := range []string{"-none", "-minimal", "-low", "-medium", "-high", "-xhigh"} {
			if trimmed, ok := strings.CutSuffix(s, effort); ok && trimmed != "" {
				return trimmed
			}
		}
	}
	return s
}

func isCompactDateSuffix(s string) bool {
	if len(s) != 8 || s[0] != '2' || s[1] != '0' {
		return false
	}
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	month := (s[4]-'0')*10 + (s[5] - '0')
	day := (s[6]-'0')*10 + (s[7] - '0')
	return month >= 1 && month <= 12 && day >= 1 && day <= 31
}

func isShortDateSuffix(s string) bool {
	if len(s) != 4 {
		return false
	}
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	month := (s[0]-'0')*10 + (s[1] - '0')
	day := (s[2]-'0')*10 + (s[3] - '0')
	return month >= 1 && month <= 12 && day >= 1 && day <= 31
}

// modelDowngradeSessionSeed is the client's own sticky identity, computed from
// the inbound request so that rewritten outbound values never feed back in.
func modelDowngradeSessionSeed(c *gin.Context, body []byte) string {
	seed := explicitOpenAIRequestSessionID(c, body)
	if seed == "" {
		seed = deriveOpenAIContentSessionSeed(body)
	}
	return seed
}

func modelDowngradeRerollKey(accountID int64, seed string) string {
	return strconv.FormatInt(accountID, 10) + "|" + seed
}

func loadPoolSessionRerollState(accountID int64, seed string) poolSessionRerollState {
	if seed == "" || accountID <= 0 {
		return poolSessionRerollState{}
	}
	modelDowngradeRerollsMu.Lock()
	defer modelDowngradeRerollsMu.Unlock()
	if v, ok := modelDowngradeRerolls.Get(modelDowngradeRerollKey(accountID, seed)); ok {
		switch st := v.(type) {
		case poolSessionRerollState:
			return st
		case int:
			return poolSessionRerollState{generation: st}
		}
	}
	return poolSessionRerollState{}
}

func modelDowngradeRerollGeneration(accountID int64, seed string) int {
	return loadPoolSessionRerollState(accountID, seed).generation
}

func bumpPoolSessionReroll(accountID int64, seed string, reason string) int {
	return bumpPoolSessionRerollCapped(accountID, seed, reason, 0)
}

func bumpPoolSessionRerollCapped(accountID int64, seed string, reason string, maxGeneration int) int {
	if seed == "" || accountID <= 0 {
		return 0
	}
	key := modelDowngradeRerollKey(accountID, seed)
	modelDowngradeRerollsMu.Lock()
	defer modelDowngradeRerollsMu.Unlock()
	var st poolSessionRerollState
	if v, ok := modelDowngradeRerolls.Get(key); ok {
		switch prev := v.(type) {
		case poolSessionRerollState:
			st = prev
		case int:
			st = poolSessionRerollState{generation: prev}
		}
	}
	if maxGeneration > 0 && st.generation >= maxGeneration {
		return 0
	}
	st.generation++
	st.reason = reason
	modelDowngradeRerolls.Set(key, st, gocache.DefaultExpiration)
	return st.generation
}

func bumpModelDowngradeRerollGeneration(accountID int64, seed string) int {
	return bumpPoolSessionReroll(accountID, seed, PoolSessionRerollReasonModelDowngrade)
}

// rerolledSessionID derives a UUID-shaped identity so upstreams that validate
// the session header format still accept it.
func rerolledSessionID(value string, generation int) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("sub2api-downgrade-reroll:%d:%s", generation, value)))
	h := hex.EncodeToString(sum[:16])
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

// modelDowngradeReroll is the per-attempt rewrite resolved from the inbound request.
type modelDowngradeReroll struct {
	generation int
	reason     string
	seed       string
}

func poolSessionRerollBlockedByStatefulChain(body []byte) bool {
	if len(body) == 0 {
		return false
	}
	return strings.TrimSpace(openAIRequestPayloadView(body).Get("previous_response_id").String()) != ""
}

// resolveModelDowngradeReroll computes the client session seed from the
// outbound-to-be body (before any rewrite), remembers it on the gin context,
// and returns the rewrite for the current reroll generation.
func resolveModelDowngradeReroll(c *gin.Context, account *Account, body []byte) modelDowngradeReroll {
	if account == nil || !account.IsOpenAI() || account.Type != AccountTypeAPIKey {
		return modelDowngradeReroll{}
	}
	mode := account.GetModelDowngradeGuardMode()
	if mode == ModelDowngradeGuardOff {
		return modelDowngradeReroll{}
	}
	seed := modelDowngradeSessionSeed(c, body)
	blocked := poolSessionRerollBlockedByStatefulChain(body)
	if c != nil {
		c.Set(modelDowngradeSeedContextKey, seed)
		c.Set(poolSessionRerollBlockedContextKey, blocked)
	}
	if blocked || mode != ModelDowngradeGuardReroll {
		return modelDowngradeReroll{seed: seed}
	}
	st := loadPoolSessionRerollState(account.ID, seed)
	if st.generation > 0 && c != nil && c.Writer != nil && !c.Writer.Written() {
		c.Writer.Header().Set(HeaderSessionRerolled, "true")
		if st.reason != "" {
			c.Writer.Header().Set(HeaderSessionRerollReason, st.reason)
		}
	}
	return modelDowngradeReroll{generation: st.generation, reason: st.reason, seed: seed}
}

func (r modelDowngradeReroll) active() bool { return r.generation > 0 }

// applyBody rewrites prompt_cache_key. When the client sent no explicit
// identity at all, a fresh prompt_cache_key is injected from seed so the
// upstream re-schedules instead of hashing the identical prompt content.
func (r modelDowngradeReroll) applyBody(body []byte) []byte {
	if !r.active() || len(body) == 0 {
		return body
	}
	current := strings.TrimSpace(openAIRequestPayloadView(body).Get("prompt_cache_key").String())
	if current == "" {
		current = r.seed
	}
	if current == "" {
		return body
	}
	updated, err := sjson.SetBytes(body, "prompt_cache_key", rerolledSessionID(current, r.generation))
	if err != nil {
		return body
	}
	return updated
}

func (r modelDowngradeReroll) applyHeaders(h http.Header) {
	if !r.active() || h == nil {
		return
	}
	for _, name := range modelDowngradeSessionHeaders {
		if v := strings.TrimSpace(h.Get(name)); v != "" {
			h.Set(name, rerolledSessionID(v, r.generation))
		}
	}
}

// checkModelDowngrade returns a failover error when the upstream declared a
// different model than the one sent, the account has the guard enabled, and no
// client-visible output has been written yet.
func (s *OpenAIGatewayService) checkModelDowngrade(
	c *gin.Context,
	account *Account,
	sentModel string,
	observedModel string,
	upstreamRequestID string,
) *UpstreamFailoverError {
	if c == nil || account == nil || strings.TrimSpace(observedModel) == "" || strings.TrimSpace(sentModel) == "" {
		return nil
	}
	mode := account.GetModelDowngradeGuardMode()
	if mode == ModelDowngradeGuardOff {
		return nil
	}
	if openaiModelsMatchForDowngradeGuard(sentModel, observedModel) {
		return nil
	}

	// Reset the observer so the retry's usage log records its own response model.
	beginUpstreamResponseModelObservation(c)

	message := fmt.Sprintf("Upstream served %s instead of requested %s", observedModel, sentModel)
	generation := 0
	maxRerolls := account.GetModelDowngradeRerollMax()
	if mode == ModelDowngradeGuardReroll && maxRerolls > 0 && !c.GetBool(poolSessionRerollBlockedContextKey) {
		generation = bumpModelDowngradeRerollGeneration(account.ID, strings.TrimSpace(c.GetString(modelDowngradeSeedContextKey)))
	}
	appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
		ProxyID:            opsUpstreamProxyID(account),
		ProxyName:          opsUpstreamProxyName(account),
		Platform:           account.Platform,
		AccountID:          account.ID,
		AccountName:        account.Name,
		UpstreamStatusCode: http.StatusBadGateway,
		UpstreamRequestID:  upstreamRequestID,
		Kind:               "model_downgrade",
		Message:            message,
	})
	logger.L().Warn("openai_model_downgrade_detected",
		zap.String("phase", "pre_output"),
		zap.Int64("account_id", account.ID),
		zap.String("mode", mode),
		zap.String("sent_model", sentModel),
		zap.String("response_model", observedModel),
		zap.Int("reroll_generation", generation),
		zap.String("upstream_request_id", upstreamRequestID),
	)

	errBody := []byte(fmt.Sprintf(`{"error":{"type":"upstream_error","code":"model_downgrade","message":%q}}`, message))
	failoverErr := &UpstreamFailoverError{
		StatusCode:             http.StatusBadGateway,
		ResponseBody:           errBody,
		RequestScopedTransient: true,
		Stage:                  GatewayFailureStageInference,
		Scope:                  GatewayFailureScopeRequest,
		Reason:                 "upstream_model_downgrade",
		ClientStatusCode:       http.StatusBadGateway,
		ClientMessage:          message,
	}
	if mode == ModelDowngradeGuardReroll && !c.GetBool(poolSessionRerollBlockedContextKey) {
		if maxRerolls := account.GetModelDowngradeRerollMax(); maxRerolls > 0 {
			failoverErr.RetryableOnSameAccount = true
			failoverErr.SameAccountRetryMax = maxRerolls
		}
	}
	return failoverErr
}

// observeModelDowngradeEvent checks the model declared by one upstream stream
// payload (e.g. response.created / chat chunk).
func (s *OpenAIGatewayService) observeModelDowngradeEvent(
	c *gin.Context,
	account *Account,
	payload []byte,
	sentModel string,
	upstreamRequestID string,
) (checked bool, failoverErr *UpstreamFailoverError) {
	declared := firstValidTrimmedGJSONString(payload, "response.model", "model")
	if declared == "" {
		return false, nil
	}
	return true, s.checkModelDowngrade(c, account, sentModel, declared, upstreamRequestID)
}

// ObservePoolSessionModelDowngrade inspects the final observed upstream model
// after a turn completes. When a relay echoed the requested model in
// response.created and only revealed a downgraded model in the terminal event,
// this logs openai_model_downgrade_detected and bumps the per-(account, session)
// reroll generation so the next turn escapes the downgraded sticky binding.
func ObservePoolSessionModelDowngrade(c *gin.Context, account *Account, result *OpenAIForwardResult) int {
	if c == nil || account == nil || result == nil {
		return 0
	}
	mode := account.GetModelDowngradeGuardMode()
	if mode == ModelDowngradeGuardOff {
		return 0
	}
	responseModel := strings.TrimSpace(result.UpstreamResponseModel)
	sentModel := upstreamSentModel(result.Model, result.UpstreamModel)
	if responseModel == "" || sentModel == "" || openaiModelsMatchForDowngradeGuard(sentModel, responseModel) {
		return 0
	}
	gen := 0
	maxRerolls := account.GetModelDowngradeRerollMax()
	canReroll := account.IsOpenAI() && account.Type == AccountTypeAPIKey &&
		mode == ModelDowngradeGuardReroll &&
		maxRerolls > 0 &&
		!c.GetBool(poolSessionRerollBlockedContextKey)
	if canReroll {
		seed := strings.TrimSpace(c.GetString(modelDowngradeSeedContextKey))
		if seed != "" {
			gen = bumpPoolSessionRerollCapped(account.ID, seed, PoolSessionRerollReasonModelDowngrade, maxRerolls)
		}
	}
	logger.L().Warn("openai_model_downgrade_detected",
		zap.String("phase", "terminal"),
		zap.Int64("account_id", account.ID),
		zap.String("mode", mode),
		zap.String("sent_model", sentModel),
		zap.String("response_model", responseModel),
		zap.Int("reroll_generation", gen),
		zap.String("upstream_request_id", strings.TrimSpace(result.RequestID)),
	)
	return gen
}

// openAIModelDowngradeStreamGuard wraps an upstream SSE response body and
// inspects leading data frames before they are yielded to the response handler.
// Once the first model-declaring event matches (or downstream output begins),
// it switches to direct pass-through with zero extra buffering.
type openAIModelDowngradeStreamGuard struct {
	svc                     *OpenAIGatewayService
	c                       *gin.Context
	account                 *Account
	sentModel               string
	upstreamRequestID       string
	attemptOutputSizeBefore int
	maxLineBytes            int
	maxInspectBytes         int

	raw            io.ReadCloser
	br             *bufio.Reader
	pending        []byte
	inspectedBytes int
	checked        bool
	failoverErr    *UpstreamFailoverError
}

func (s *OpenAIGatewayService) wrapOpenAIStreamForModelDowngradeGuard(
	c *gin.Context,
	account *Account,
	resp *http.Response,
	sentModel string,
	attemptOutputSizeBefore int,
) *openAIModelDowngradeStreamGuard {
	if s == nil || c == nil || account == nil || resp == nil || resp.Body == nil {
		return nil
	}
	if account.GetModelDowngradeGuardMode() == ModelDowngradeGuardOff || strings.TrimSpace(sentModel) == "" {
		return nil
	}
	maxLineBytes := defaultModelDowngradeGuardMaxLineBytes
	if s.cfg != nil && s.cfg.Gateway.MaxLineSize > 0 && s.cfg.Gateway.MaxLineSize < maxLineBytes {
		maxLineBytes = s.cfg.Gateway.MaxLineSize
	}
	maxInspectBytes := defaultModelDowngradeGuardMaxInspectBytes
	if maxInspectBytes < maxLineBytes {
		maxInspectBytes = maxLineBytes
	}
	guard := &openAIModelDowngradeStreamGuard{
		svc:                     s,
		c:                       c,
		account:                 account,
		sentModel:               sentModel,
		upstreamRequestID:       strings.TrimSpace(resp.Header.Get("x-request-id")),
		attemptOutputSizeBefore: attemptOutputSizeBefore,
		maxLineBytes:            maxLineBytes,
		maxInspectBytes:         maxInspectBytes,
		raw:                     resp.Body,
		br:                      bufio.NewReaderSize(resp.Body, 4096),
	}
	resp.Body = guard
	return guard
}

func (g *openAIModelDowngradeStreamGuard) FailoverError() *UpstreamFailoverError {
	if g == nil {
		return nil
	}
	return g.failoverErr
}

func (g *openAIModelDowngradeStreamGuard) readBoundedLine() (line []byte, exceeded bool, err error) {
	maxBytes := g.maxLineBytes
	if maxBytes <= 0 {
		maxBytes = defaultModelDowngradeGuardMaxLineBytes
	}
	var buf []byte
	for {
		frag, readErr := g.br.ReadSlice('\n')
		if len(frag) > 0 {
			buf = append(buf, frag...)
		}
		if errors.Is(readErr, bufio.ErrBufferFull) {
			if len(buf) >= maxBytes {
				return buf, true, nil
			}
			continue
		}
		return buf, false, readErr
	}
}

func (g *openAIModelDowngradeStreamGuard) Read(p []byte) (int, error) {
	if len(g.pending) > 0 {
		n := copy(p, g.pending)
		g.pending = g.pending[n:]
		return n, nil
	}
	if g.failoverErr != nil {
		return 0, g.failoverErr
	}
	if g.checked {
		if g.br != nil && g.br.Buffered() > 0 {
			return g.br.Read(p)
		}
		return g.raw.Read(p)
	}
	if OpenAICompactKeepaliveAdjustedWrittenSize(g.c) > g.attemptOutputSizeBefore {
		g.checked = true
		if g.br != nil && g.br.Buffered() > 0 {
			return g.br.Read(p)
		}
		return g.raw.Read(p)
	}

	line, exceeded, readErr := g.readBoundedLine()
	if len(line) > 0 {
		g.inspectedBytes += len(line)
		maxInspect := g.maxInspectBytes
		if maxInspect <= 0 {
			maxInspect = defaultModelDowngradeGuardMaxInspectBytes
		}
		if exceeded || g.inspectedBytes >= maxInspect {
			g.checked = true
		} else {
			trimmed := strings.TrimRight(string(line), "\r\n")
			if data, ok := extractOpenAISSEDataLine(trimmed); ok {
				checked, failoverErr := g.svc.observeModelDowngradeEvent(g.c, g.account, []byte(data), g.sentModel, g.upstreamRequestID)
				if checked {
					g.checked = true
				}
				if failoverErr != nil {
					g.failoverErr = failoverErr
					return 0, failoverErr
				}
			}
		}
		n := copy(p, line)
		if n < len(line) {
			g.pending = append(g.pending[:0], line[n:]...)
		}
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return n, readErr
		}
		return n, nil
	}
	return 0, readErr
}

func (g *openAIModelDowngradeStreamGuard) Close() error {
	if g == nil || g.raw == nil {
		return nil
	}
	return g.raw.Close()
}

// checkOpenAINonStreamResponseModelDowngrade inspects a non-streaming upstream
// response body before any bytes reach the downstream client, returning an
// UpstreamFailoverError on model downgrade or restoring resp.Body when safe.
func (s *OpenAIGatewayService) checkOpenAINonStreamResponseModelDowngrade(
	c *gin.Context,
	account *Account,
	resp *http.Response,
	sentModel string,
) (*UpstreamFailoverError, error) {
	if s == nil || c == nil || account == nil || resp == nil || resp.Body == nil {
		return nil, nil
	}
	if account.GetModelDowngradeGuardMode() == ModelDowngradeGuardOff || strings.TrimSpace(sentModel) == "" {
		return nil, nil
	}
	body, err := ReadUpstreamResponseBody(resp.Body, s.cfg, c, openAITooLargeError)
	if err != nil {
		return nil, err
	}
	_ = resp.Body.Close()

	observed := ""
	if bodyHasSSEFraming(body) {
		obs := &upstreamResponseModelObserver{}
		observeOpenAISSEBody(obs, string(body))
		observed = obs.Model()
	} else {
		observed = firstValidTrimmedGJSONString(body, "response.model", "model")
	}
	if observed != "" {
		if failoverErr := s.checkModelDowngrade(c, account, sentModel, observed, strings.TrimSpace(resp.Header.Get("x-request-id"))); failoverErr != nil {
			return failoverErr, nil
		}
	}
	resp.Body = io.NopCloser(bytes.NewReader(body))
	return nil, nil
}
