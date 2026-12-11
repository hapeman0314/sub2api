package service

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/claude"
	"github.com/Wei-Shaw/sub2api/internal/pkg/dubias"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai_compat"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/Wei-Shaw/sub2api/internal/util/urlvalidator"
	"github.com/tidwall/gjson"
)

var (
	// ErrDubiasProbeBusy is returned when a Dubias probe is already running for the account.
	ErrDubiasProbeBusy = errors.New("a dubias probe is already running for this account")
	// ErrDubiasProbeInvalidRequest indicates invalid probe request parameters or unsupported account type.
	ErrDubiasProbeInvalidRequest = errors.New("invalid dubias probe request")
)

const (
	dubiasProbeDefaultCount         = 3
	dubiasProbeDefaultParallel      = 3
	dubiasProbeRequestTimeout       = 120 * time.Second
	dubiasProbeTokenizerReqTimeout  = 60 * time.Second
	dubiasProbeMaxCandidatesSummary = 5
	dubiasProbeMaxResponseBytes     = 4 << 20 // 4 MiB per challenge reply
	dubiasTokenizerMaxOutputTokens  = 16
)

// DubiasProbeRequest configures an on-demand Dubias fingerprint probe against an account.
type DubiasProbeRequest struct {
	Model          string `json:"model"`
	Protocol       string `json:"protocol"`        // "", "auto", "responses", "chat_completions", "messages"
	Effort         string `json:"effort"`          // optional reasoning effort
	Count          int    `json:"count"`           // 1..3 (default 3)
	Parallel       int    `json:"parallel"`        // 1..3 (default 3)
	Strict         bool   `json:"strict"`          // require 3/3 valid replies for calibrated score
	TokenizerProbe bool   `json:"tokenizer_probe"` // optional Bayesian tokenizer probe (default false)
}

// DubiasProbeSampleSummary reports one challenge reply outcome without leaking credentials.
type DubiasProbeSampleSummary struct {
	ChallengeID   string `json:"challenge_id"`
	ExpectedCount int    `json:"expected_count"`
	ParsedCount   int    `json:"parsed_count"`
	Accepted      bool   `json:"accepted"`
	ResponseModel string `json:"response_model,omitempty"`
	ResponseID    string `json:"response_id,omitempty"`
	FirstByteMs   *int64 `json:"first_byte_ms,omitempty"`
	Error         string `json:"error,omitempty"`
}

// DubiasTokenizerProbeSummary summarizes an optional tokenizer probe verdict.
type DubiasTokenizerProbeSummary struct {
	Verdict        *dubias.TokenizerVerdict     `json:"verdict,omitempty"`
	BaselineDrift  bool                         `json:"baseline_drift"`
	AnsweredProbes int                          `json:"answered_probes"`
	TopLabs        []dubias.TokenizerLabScore   `json:"top_labs,omitempty"`
	TopClasses     []dubias.TokenizerClassScore `json:"top_classes,omitempty"`
	Error          string                       `json:"error,omitempty"`
}

// DubiasProbeResult is returned by POST /api/v1/admin/accounts/:id/dubias-probe.
type DubiasProbeResult struct {
	AccountID         int64                        `json:"account_id"`
	AccountName       string                       `json:"account_name"`
	Platform          string                       `json:"platform"`
	AccountType       string                       `json:"account_type"`
	Protocol          string                       `json:"protocol"`
	RequestedModel    string                       `json:"requested_model"`
	UpstreamModel     string                       `json:"upstream_model"`
	ObservedModel     string                       `json:"observed_model,omitempty"`
	DataBuiltAt       string                       `json:"data_built_at,omitempty"`
	Decision          string                       `json:"decision"`
	Prediction        string                       `json:"prediction,omitempty"`
	PredictionName    string                       `json:"prediction_name,omitempty"`
	FamilyPrediction  string                       `json:"family_prediction,omitempty"`
	Confidence        *float64                     `json:"confidence,omitempty"`
	RankingScore      *float64                     `json:"ranking_score,omitempty"`
	ProbabilityStatus string                       `json:"probability_status,omitempty"`
	ValidChallenges   int                          `json:"valid_challenges"`
	TotalChallenges   int                          `json:"total_challenges"`
	TopCandidates     []dubias.AnalysisResult      `json:"top_candidates"`
	Samples           []DubiasProbeSampleSummary   `json:"samples"`
	Analysis          *dubias.Analysis             `json:"analysis,omitempty"`
	Tokenizer         *DubiasTokenizerProbeSummary `json:"tokenizer,omitempty"`
	DurationMs        int64                        `json:"duration_ms"`
	Error             string                       `json:"error,omitempty"`
}

// DubiasProbeService executes strictly on-demand Dubias fingerprint and optional
// tokenizer probes against a configured Sub2API account using that account's own
// credentials, outbound identity headers, TLS fingerprint profile, and fail-closed proxy.
type DubiasProbeService struct {
	accountRepo         AccountRepository
	proxyRepo           ProxyRepository
	httpUpstream        HTTPUpstream
	openAITokenProvider *OpenAITokenProvider
	claudeTokenProvider *ClaudeTokenProvider
	tlsFPProfileService *TLSFingerprintProfileService
	cfg                 *config.Config

	inFlight sync.Map // map[int64]struct{}

	detectorMu     sync.Mutex
	cachedDetector *dubias.Detector
	detectorLoader func(ctx context.Context) (*dubias.Detector, error)
}

// NewDubiasProbeService constructs DubiasProbeService with on-demand lazy loading.
func NewDubiasProbeService(
	accountRepo AccountRepository,
	proxyRepo ProxyRepository,
	httpUpstream HTTPUpstream,
	openAITokenProvider *OpenAITokenProvider,
	claudeTokenProvider *ClaudeTokenProvider,
	tlsFPProfileService *TLSFingerprintProfileService,
	cfg *config.Config,
) *DubiasProbeService {
	return &DubiasProbeService{
		accountRepo:         accountRepo,
		proxyRepo:           proxyRepo,
		httpUpstream:        httpUpstream,
		openAITokenProvider: openAITokenProvider,
		claudeTokenProvider: claudeTokenProvider,
		tlsFPProfileService: tlsFPProfileService,
		cfg:                 cfg,
	}
}

func (s *DubiasProbeService) loadDetector(ctx context.Context) (*dubias.Detector, error) {
	s.detectorMu.Lock()
	if s.cachedDetector != nil {
		d := s.cachedDetector
		s.detectorMu.Unlock()
		return d, nil
	}
	loader := s.detectorLoader
	s.detectorMu.Unlock()

	var (
		d   *dubias.Detector
		err error
	)
	if loader != nil {
		d, err = loader(ctx)
	} else {
		d, err = dubias.Load(ctx, dubias.LoadOptions{
			Cache: dubias.DefaultCachePath(),
		})
	}
	if err != nil {
		return nil, err
	}
	s.detectorMu.Lock()
	if s.cachedDetector == nil {
		s.cachedDetector = d
	}
	s.detectorMu.Unlock()
	return d, nil
}

// RunProbe runs one on-demand Dubias detection round against accountID.
func (s *DubiasProbeService) RunProbe(ctx context.Context, accountID int64, req DubiasProbeRequest) (*DubiasProbeResult, error) {
	if s == nil || s.accountRepo == nil || s.httpUpstream == nil {
		return nil, errors.New("dubias probe service is not initialized")
	}
	if accountID <= 0 {
		return nil, fmt.Errorf("%w: account id must be positive", ErrDubiasProbeInvalidRequest)
	}

	count := req.Count
	if count == 0 {
		count = dubiasProbeDefaultCount
	}
	if count < 1 || count > 3 {
		return nil, fmt.Errorf("%w: count must be between 1 and 3", ErrDubiasProbeInvalidRequest)
	}
	if req.Strict && count != 3 {
		return nil, fmt.Errorf("%w: strict mode requires count=3", ErrDubiasProbeInvalidRequest)
	}
	parallel := req.Parallel
	if parallel == 0 {
		parallel = dubiasProbeDefaultParallel
	}
	if parallel < 1 {
		parallel = 1
	}
	if parallel > count {
		parallel = count
	}

	if _, loaded := s.inFlight.LoadOrStore(accountID, struct{}{}); loaded {
		return nil, ErrDubiasProbeBusy
	}
	defer s.inFlight.Delete(accountID)

	start := time.Now()
	account, err := s.accountRepo.GetByID(ctx, accountID)
	if err != nil {
		return nil, err
	}
	if account == nil {
		return nil, ErrAccountNotFound
	}

	target, err := s.resolveProbeTarget(ctx, account, req)
	if err != nil {
		return nil, err
	}

	detector, err := s.loadDetector(ctx)
	if err != nil {
		return nil, fmt.Errorf("load dubias reference data: %w", err)
	}

	challenges, err := dubias.GenerateChallenges(count)
	if err != nil {
		return nil, err
	}

	type challengeReply struct {
		text          string
		responseModel string
		responseID    string
		firstByteMs   *int64
		err           error
	}
	replies := make([]challengeReply, len(challenges))
	sem := make(chan struct{}, parallel)
	var wg sync.WaitGroup
	for i, ch := range challenges {
		wg.Add(1)
		go func(idx int, challenge dubias.Challenge) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				replies[idx].err = ctx.Err()
				return
			}
			callCtx, cancel := context.WithTimeout(ctx, dubiasProbeRequestTimeout)
			defer cancel()
			parsed, callErr := s.executeProbeCall(callCtx, target, challenge.Prompt, false)
			if callErr != nil {
				replies[idx].err = callErr
				return
			}
			replies[idx] = challengeReply{
				text:          parsed.text,
				responseModel: parsed.responseModel,
				responseID:    parsed.responseID,
				firstByteMs:   parsed.firstByteMs,
			}
		}(i, ch)
	}
	wg.Wait()

	outputs := make([]dubias.Output, len(challenges))
	samples := make([]DubiasProbeSampleSummary, len(challenges))
	validCount := 0
	observedModel := ""
	for i, ch := range challenges {
		rep := replies[i]
		summary := DubiasProbeSampleSummary{
			ChallengeID:   ch.ID,
			ExpectedCount: ch.ExpectedCount,
			ResponseModel: rep.responseModel,
			ResponseID:    rep.responseID,
			FirstByteMs:   rep.firstByteMs,
		}
		if observedModel == "" && rep.responseModel != "" {
			observedModel = rep.responseModel
		}
		if rep.err != nil {
			summary.Error = redactDubiasSecrets(rep.err.Error(), target.secrets...)
		} else {
			nums := dubias.ParseNumbers(rep.text)
			summary.ParsedCount = len(nums)
			if len(nums) >= dubias.MinimumNumbersFor(ch.ExpectedCount) {
				summary.Accepted = true
				validCount++
				outputs[i] = dubias.Output{Text: rep.text, ExpectedCount: ch.ExpectedCount}
			} else {
				outputs[i] = dubias.Output{Text: "", ExpectedCount: ch.ExpectedCount}
			}
		}
		if outputs[i].ExpectedCount == 0 {
			outputs[i].ExpectedCount = ch.ExpectedCount
		}
		samples[i] = summary
	}

	result := &DubiasProbeResult{
		AccountID:       account.ID,
		AccountName:     account.Name,
		Platform:        account.Platform,
		AccountType:     account.Type,
		Protocol:        string(target.protocol),
		RequestedModel:  target.requestedModel,
		UpstreamModel:   target.upstreamModel,
		ObservedModel:   observedModel,
		DataBuiltAt:     detector.BuiltAt(),
		ValidChallenges: validCount,
		TotalChallenges: len(challenges),
		TopCandidates:   []dubias.AnalysisResult{},
		Samples:         samples,
	}

	if validCount > 0 {
		analysis, analyzeErr := detector.Analyze(outputs, req.Strict)
		if analyzeErr != nil {
			result.Decision = "error"
			result.Error = analyzeErr.Error()
		} else {
			result.Analysis = analysis
			result.Decision = analysis.Decision
			result.Prediction = analysis.Prediction
			result.PredictionName = analysis.PredictionName
			result.FamilyPrediction = analysis.FamilyPrediction
			result.Confidence = analysis.Probability
			result.RankingScore = analysis.RankingScore
			result.ProbabilityStatus = analysis.ProbabilityStatus
			if len(analysis.Results) > 0 {
				limit := min(len(analysis.Results), dubiasProbeMaxCandidatesSummary)
				result.TopCandidates = append(result.TopCandidates, analysis.Results[:limit]...)
			}
			if len(analysis.Results) == 0 && analysis.Evidence.Reason != "" {
				result.Error = analysis.Evidence.Reason
			}
		}
	} else {
		result.Decision = "unscorable"
		result.Error = "no valid fingerprint samples collected"
	}

	if req.TokenizerProbe {
		result.Tokenizer = s.runTokenizerProbe(ctx, target)
	}

	result.DurationMs = time.Since(start).Milliseconds()
	return result, nil
}

func (s *DubiasProbeService) runTokenizerProbe(ctx context.Context, target *dubiasProbeTarget) *DubiasTokenizerProbeSummary {
	bank, err := dubias.DefaultTokenizerBank()
	if err != nil {
		return &DubiasTokenizerProbeSummary{Error: err.Error()}
	}
	probeRes := dubias.RunTokenizerProbe(ctx, bank, target.upstreamModel, 4, 20, func(callCtx context.Context, prompt string) (int, string, error) {
		reqCtx, cancel := context.WithTimeout(callCtx, dubiasProbeTokenizerReqTimeout)
		defer cancel()
		parsed, callErr := s.executeProbeCall(reqCtx, target, prompt, true)
		if callErr != nil {
			return 0, "", errors.New(redactDubiasSecrets(callErr.Error(), target.secrets...))
		}
		if !parsed.hasInputTokens {
			return 0, parsed.responseModel, errors.New("upstream response omitted input token usage required for tokenizer probe")
		}
		return parsed.inputTokens, parsed.responseModel, nil
	})
	summary := &DubiasTokenizerProbeSummary{
		Verdict:       probeRes.Verdict,
		BaselineDrift: probeRes.BaselineDrift,
		Error:         redactDubiasSecrets(probeRes.Error, target.secrets...),
	}
	if probeRes.Posterior != nil {
		summary.AnsweredProbes = probeRes.Posterior.Answered
		if len(probeRes.Posterior.Labs) > 0 {
			summary.TopLabs = probeRes.Posterior.Labs[:min(len(probeRes.Posterior.Labs), 5)]
		}
		if len(probeRes.Posterior.Classes) > 0 {
			summary.TopClasses = probeRes.Posterior.Classes[:min(len(probeRes.Posterior.Classes), 5)]
		}
	}
	return summary
}

type dubiasProbeTarget struct {
	account           *Account
	credentialAccount *Account
	protocol          dubias.API
	apiURL            string
	authToken         string
	requestedModel    string
	upstreamModel     string
	effort            string
	isCodexOAuth      bool
	isClaudeOAuth     bool
	proxyURL          string
	tlsProfile        *tlsfingerprint.Profile
	secrets           []string
}

func (s *DubiasProbeService) resolveProbeTarget(ctx context.Context, account *Account, req DubiasProbeRequest) (*dubiasProbeTarget, error) {
	credentialAccount := account
	if account.IsCredentialShadow() {
		resolved, err := resolveCredentialAccount(ctx, s.accountRepo, account)
		if err != nil {
			return nil, fmt.Errorf("resolve credential account: %w", err)
		}
		credentialAccount = resolved
	}

	protocol, err := normalizeDubiasProbeProtocol(req.Protocol)
	if err != nil {
		return nil, err
	}

	// Fail-closed proxy resolution: never silently fall back to direct IP when ProxyID != nil.
	proxyURL := LoadAccountProxyURLFailClosed(ctx, s.proxyRepo, account)

	var tlsProfile *tlsfingerprint.Profile
	if s.tlsFPProfileService != nil {
		tlsProfile = s.tlsFPProfileService.ResolveTLSProfile(account)
	}

	target := &dubiasProbeTarget{
		account:           account,
		credentialAccount: credentialAccount,
		effort:            strings.TrimSpace(req.Effort),
		proxyURL:          proxyURL,
		tlsProfile:        tlsProfile,
	}
	if proxyURL != "" {
		target.secrets = append(target.secrets, proxyURL)
	}

	switch {
	case account.Platform == PlatformAnthropic:
		if account.IsBedrock() || account.Type == AccountTypeServiceAccount {
			return nil, fmt.Errorf("%w: dubias probe does not support %s accounts", ErrDubiasProbeInvalidRequest, account.Type)
		}
		if protocol != "" && protocol != dubias.APIMessages {
			return nil, fmt.Errorf("%w: anthropic accounts require protocol=messages", ErrDubiasProbeInvalidRequest)
		}
		target.protocol = dubias.APIMessages

		requested := strings.TrimSpace(req.Model)
		if requested == "" {
			requested = claude.DefaultTestModel
		}
		target.requestedModel = requested
		upstream := requested
		if account.Type == AccountTypeAPIKey {
			upstream = account.GetMappedModel(requested)
		}
		target.upstreamModel = upstream

		if credentialAccount.IsOAuth() {
			target.isClaudeOAuth = true
			var token string
			if s.claudeTokenProvider != nil {
				token, err = s.claudeTokenProvider.GetAccessToken(ctx, credentialAccount)
			}
			if token == "" {
				token = credentialAccount.GetCredential("access_token")
			}
			if token == "" {
				if err != nil {
					return nil, fmt.Errorf("obtain claude oauth access token: %w", err)
				}
				return nil, fmt.Errorf("%w: no access token available for account", ErrDubiasProbeInvalidRequest)
			}
			target.authToken = token
			target.apiURL = testClaudeAPIURL
		} else if credentialAccount.Type == AccountTypeAPIKey {
			apiKey := credentialAccount.GetCredential("api_key")
			if apiKey == "" {
				return nil, fmt.Errorf("%w: no api key available for account", ErrDubiasProbeInvalidRequest)
			}
			baseURL := credentialAccount.GetBaseURL()
			if baseURL == "" {
				baseURL = "https://api.anthropic.com"
			}
			validated, valErr := s.validateProbeBaseURL(baseURL)
			if valErr != nil {
				return nil, fmt.Errorf("%w: invalid base url: %v", ErrDubiasProbeInvalidRequest, valErr)
			}
			target.authToken = apiKey
			target.apiURL = buildAnthropicMessagesURL(validated)
		} else {
			return nil, fmt.Errorf("%w: unsupported anthropic account type %q", ErrDubiasProbeInvalidRequest, account.Type)
		}

	case account.UsesOpenAICodexProtocol():
		if protocol != "" && protocol != dubias.APIResponses {
			return nil, fmt.Errorf("%w: openai oauth/codex accounts require protocol=responses", ErrDubiasProbeInvalidRequest)
		}
		if credentialAccount.IsOpenAIAgentIdentity() {
			return nil, fmt.Errorf("%w: agent identity accounts are not supported for dubias probe", ErrDubiasProbeInvalidRequest)
		}
		target.protocol = dubias.APIResponses
		target.isCodexOAuth = true

		requested := strings.TrimSpace(req.Model)
		if requested == "" {
			requested = openai.DefaultTestModel
		}
		target.requestedModel = requested
		mapped := account.GetMappedModel(requested)
		target.upstreamModel = normalizeOpenAIModelForUpstream(credentialAccount, mapped)

		var token string
		if s.openAITokenProvider != nil {
			token, err = s.openAITokenProvider.GetAccessToken(ctx, credentialAccount)
		}
		if token == "" {
			token = credentialAccount.GetOpenAIAccessToken()
		}
		if token == "" {
			if err != nil {
				return nil, fmt.Errorf("obtain openai oauth access token: %w", err)
			}
			return nil, fmt.Errorf("%w: no access token available for account", ErrDubiasProbeInvalidRequest)
		}
		target.authToken = token
		target.apiURL = chatgptCodexURL

	case account.IsOpenAI() || account.Type == AccountTypeAPIKey:
		if credentialAccount.Type != AccountTypeAPIKey {
			return nil, fmt.Errorf("%w: unsupported account platform/type %s/%s", ErrDubiasProbeInvalidRequest, account.Platform, account.Type)
		}
		apiKey := credentialAccount.GetOpenAIProtocolAPIKey()
		if apiKey == "" {
			apiKey = credentialAccount.GetCredential("api_key")
		}
		if apiKey == "" {
			return nil, fmt.Errorf("%w: no api key available for account", ErrDubiasProbeInvalidRequest)
		}
		baseURL := credentialAccount.GetOpenAIBaseURL()
		if baseURL == "" {
			baseURL = credentialAccount.GetBaseURL()
		}
		if baseURL == "" {
			baseURL = "https://api.openai.com"
		}
		validated, valErr := s.validateProbeBaseURL(baseURL)
		if valErr != nil {
			return nil, fmt.Errorf("%w: invalid base url: %v", ErrDubiasProbeInvalidRequest, valErr)
		}
		if protocol == "" {
			if openai_compat.ShouldUseResponsesAPI(account.Extra) {
				protocol = dubias.APIResponses
			} else {
				protocol = dubias.APIChatCompletions
			}
		}
		if protocol != dubias.APIResponses && protocol != dubias.APIChatCompletions {
			return nil, fmt.Errorf("%w: openai api-key accounts require protocol=responses or chat_completions", ErrDubiasProbeInvalidRequest)
		}
		target.protocol = protocol

		requested := strings.TrimSpace(req.Model)
		if requested == "" {
			requested = openai.DefaultTestModel
		}
		target.requestedModel = requested
		target.upstreamModel = account.GetMappedModel(requested)
		target.authToken = apiKey
		if protocol == dubias.APIResponses {
			target.apiURL = buildOpenAIResponsesURLForPlatform(credentialAccount.Platform, validated)
		} else {
			target.apiURL = buildOpenAIEndpointURL(validated, "/v1/chat/completions")
		}

	default:
		return nil, fmt.Errorf("%w: unsupported platform %q for dubias probe", ErrDubiasProbeInvalidRequest, account.Platform)
	}

	if target.authToken != "" {
		target.secrets = append(target.secrets, target.authToken)
	}
	return target, nil
}

func normalizeDubiasProbeProtocol(raw string) (dubias.API, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "auto":
		return "", nil
	case "responses":
		return dubias.APIResponses, nil
	case "chat_completions", "chat", "openai":
		return dubias.APIChatCompletions, nil
	case "messages", "anthropic":
		return dubias.APIMessages, nil
	default:
		return "", fmt.Errorf("%w: unsupported protocol %q (expected auto, responses, chat_completions, or messages)", ErrDubiasProbeInvalidRequest, raw)
	}
}

func (s *DubiasProbeService) validateProbeBaseURL(raw string) (string, error) {
	if s.cfg == nil {
		return urlvalidator.ValidateURLFormat(raw, false)
	}
	if !s.cfg.Security.URLAllowlist.Enabled {
		return urlvalidator.ValidateURLFormat(raw, s.cfg.Security.URLAllowlist.AllowInsecureHTTP)
	}
	return urlvalidator.ValidateHTTPSURL(raw, urlvalidator.ValidationOptions{
		AllowedHosts:     s.cfg.Security.URLAllowlist.UpstreamHosts,
		RequireAllowlist: true,
		AllowPrivate:     s.cfg.Security.URLAllowlist.AllowPrivateHosts,
	})
}

type dubiasParsedCall struct {
	text           string
	responseModel  string
	responseID     string
	firstByteMs    *int64
	inputTokens    int
	hasInputTokens bool
}

func (s *DubiasProbeService) executeProbeCall(ctx context.Context, target *dubiasProbeTarget, prompt string, isTokenizerProbe bool) (*dubiasParsedCall, error) {
	bodyMap := buildDubiasProbePayload(target, prompt, isTokenizerProbe)
	bodyBytes, err := marshalOpenAIUpstreamJSON(bodyMap)
	if err != nil {
		return nil, fmt.Errorf("marshal probe payload: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, target.apiURL, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, fmt.Errorf("create upstream probe request: %w", err)
	}
	if err := s.applyProbeHeaders(ctx, httpReq, target); err != nil {
		return nil, err
	}

	started := time.Now()
	resp, err := s.httpUpstream.DoWithTLS(httpReq, target.proxyURL, target.account.ID, target.account.Concurrency, target.tlsProfile)
	if err != nil {
		return nil, fmt.Errorf("upstream request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		msg := strings.TrimSpace(extractUpstreamErrorMessage(errBody))
		if msg == "" {
			msg = strings.TrimSpace(string(errBody))
		}
		if len(msg) > 300 {
			msg = msg[:300]
		}
		return nil, fmt.Errorf("upstream returned HTTP %d: %s", resp.StatusCode, msg)
	}

	return parseDubiasUpstreamResponse(resp, target.protocol, started)
}

func buildDubiasProbePayload(target *dubiasProbeTarget, prompt string, isTokenizerProbe bool) map[string]any {
	switch target.protocol {
	case dubias.APIMessages:
		maxTokens := 2048
		if isTokenizerProbe {
			maxTokens = dubiasTokenizerMaxOutputTokens
		}
		body := map[string]any{
			"model":      target.upstreamModel,
			"max_tokens": maxTokens,
			"stream":     true,
			"messages": []any{
				map[string]any{"role": "user", "content": prompt},
			},
		}
		if target.isClaudeOAuth {
			body["system"] = []any{
				map[string]any{"type": "text", "text": claudeCodeSystemPrompt},
			}
		}
		return body

	case dubias.APIChatCompletions:
		body := map[string]any{
			"model":  target.upstreamModel,
			"stream": true,
			"messages": []any{
				map[string]any{"role": "user", "content": prompt},
			},
		}
		if isTokenizerProbe {
			body["max_tokens"] = dubiasTokenizerMaxOutputTokens
			body["stream_options"] = map[string]any{"include_usage": true}
		}
		if target.effort != "" {
			body["reasoning_effort"] = target.effort
		}
		return body

	default: // dubias.APIResponses
		body := map[string]any{
			"model":  target.upstreamModel,
			"stream": true,
			"store":  false,
			"input": []any{
				map[string]any{
					"type": "message",
					"role": "user",
					"content": []any{
						map[string]any{"type": "input_text", "text": prompt},
					},
				},
			},
		}
		if target.isCodexOAuth {
			body["instructions"] = defaultCodexSynthInstructions(target.upstreamModel)
		} else if isTokenizerProbe {
			body["max_output_tokens"] = dubiasTokenizerMaxOutputTokens
		}
		if target.effort != "" {
			body["reasoning"] = map[string]any{"effort": target.effort}
		}
		return body
	}
}

func (s *DubiasProbeService) applyProbeHeaders(ctx context.Context, req *http.Request, target *dubiasProbeTarget) error {
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")

	switch {
	case target.protocol == dubias.APIMessages:
		req.Header.Set("anthropic-version", "2023-06-01")
		for k, v := range claude.DefaultHeaders() {
			req.Header.Set(k, v)
		}
		if target.isClaudeOAuth {
			req.Header.Set("anthropic-beta", claude.DefaultBetaHeader)
			req.Header.Set("Authorization", "Bearer "+target.authToken)
		} else {
			req.Header.Set("anthropic-beta", claude.APIKeyBetaHeader)
			setAnthropicAPIKeyAuthHeader(req.Header, target.credentialAccount, target.authToken, target.credentialAccount.GetBaseURL())
		}
		target.credentialAccount.ApplyHeaderOverrides(req.Context(), req.Header)

	case target.isCodexOAuth:
		*req = *req.WithContext(WithHTTPUpstreamProfile(req.Context(), HTTPUpstreamProfileOpenAI))
		req.Host = "chatgpt.com"
		req.Header.Set("Authorization", "Bearer "+target.authToken)
		req.Header.Set("OpenAI-Beta", "responses=experimental")
		canonical := resolveCodexOutboundIdentity("")
		req.Header.Set("Originator", canonical.originator)
		if customUA := strings.TrimSpace(target.credentialAccount.GetOpenAIUserAgent()); customUA != "" {
			req.Header.Set("User-Agent", customUA)
		} else {
			req.Header.Set("User-Agent", canonical.userAgent)
		}
		if err := resolveAndSetOpenAIChatGPTAccountHeaders(ctx, s.accountRepo, req.Header, target.credentialAccount); err != nil {
			return fmt.Errorf("resolve chatgpt account headers: %w", err)
		}
		enforceCodexIdentityHeadersWithUA(req.Header, target.credentialAccount.GetOpenAIUserAgent())
		target.credentialAccount.ApplyHeaderOverrides(req.Context(), req.Header)

	default:
		*req = *req.WithContext(WithHTTPUpstreamProfile(req.Context(), HTTPUpstreamProfileOpenAI))
		applyOpenAICodexProbeHeaders(req.Header)
		req.Header.Set("Authorization", "Bearer "+target.authToken)
		target.credentialAccount.ApplyHeaderOverrides(req.Context(), req.Header)
	}
	return nil
}

func parseDubiasUpstreamResponse(resp *http.Response, protocol dubias.API, started time.Time) (*dubiasParsedCall, error) {
	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if strings.Contains(ct, "text/event-stream") {
		return parseDubiasSSEResponse(resp.Body, protocol, started)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, dubiasProbeMaxResponseBytes))
	if err != nil {
		return nil, err
	}
	ms := time.Since(started).Milliseconds()
	if bodyHasSSEFraming(raw) {
		return parseDubiasSSEResponse(bytes.NewReader(raw), protocol, started)
	}
	out := &dubiasParsedCall{firstByteMs: &ms}
	acceptDubiasJSONPayload(out, raw, protocol)
	return out, nil
}

func parseDubiasSSEResponse(r io.Reader, protocol dubias.API, started time.Time) (*dubiasParsedCall, error) {
	out := &dubiasParsedCall{}
	var textBuf strings.Builder
	var fallbackText string
	scanner := bufio.NewScanner(io.LimitReader(r, dubiasProbeMaxResponseBytes))
	scanner.Buffer(make([]byte, 0, 64*1024), dubiasProbeMaxResponseBytes)
	var streamErr error
	for scanner.Scan() {
		if out.firstByteMs == nil {
			ms := time.Since(started).Milliseconds()
			out.firstByteMs = &ms
		}
		line := scanner.Text()
		data, ok := extractOpenAISSEDataLine(line)
		if !ok {
			continue
		}
		trimmed := strings.TrimSpace(data)
		if trimmed == "" || trimmed == "[DONE]" {
			continue
		}
		payload := []byte(trimmed)
		if !gjson.ValidBytes(payload) {
			continue
		}
		root := gjson.ParseBytes(payload)
		if root.Get("type").String() == "error" || (root.Get("error").Exists() && root.Get("error").Type != gjson.Null) {
			msg := strings.TrimSpace(root.Get("error.message").String())
			if msg == "" {
				msg = strings.TrimSpace(root.Get("message").String())
			}
			if msg == "" {
				msg = "upstream SSE stream returned an error event"
			}
			streamErr = errors.New(msg)
			break
		}
		if root.Get("type").String() == "response.failed" || root.Get("response.status").String() == "failed" {
			msg := strings.TrimSpace(root.Get("response.error.message").String())
			if msg == "" {
				msg = "upstream responses stream failed"
			}
			streamErr = errors.New(msg)
			break
		}

		extractDubiasMetadataAndUsage(out, root, protocol)

		switch protocol {
		case dubias.APIResponses:
			switch root.Get("type").String() {
			case "response.output_text.delta":
				_, _ = textBuf.WriteString(root.Get("delta").String())
			case "response.completed", "response.done", "response.incomplete":
				if ft := extractResponsesFinalText(root.Get("response")); ft != "" {
					fallbackText = ft
				}
			}
		case dubias.APIChatCompletions:
			if delta := root.Get("choices.0.delta.content").String(); delta != "" {
				_, _ = textBuf.WriteString(delta)
			} else if msg := root.Get("choices.0.message.content").String(); msg != "" {
				fallbackText = msg
			}
		case dubias.APIMessages:
			switch root.Get("type").String() {
			case "content_block_delta":
				if root.Get("delta.type").String() == "text_delta" {
					_, _ = textBuf.WriteString(root.Get("delta.text").String())
				}
			}
		}
	}
	if streamErr != nil {
		return nil, streamErr
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if textBuf.Len() > 0 {
		out.text = textBuf.String()
	} else {
		out.text = fallbackText
	}
	return out, nil
}

func acceptDubiasJSONPayload(out *dubiasParsedCall, payload []byte, protocol dubias.API) {
	if !gjson.ValidBytes(payload) {
		return
	}
	root := gjson.ParseBytes(payload)
	extractDubiasMetadataAndUsage(out, root, protocol)
	switch protocol {
	case dubias.APIResponses:
		if ot := root.Get("output_text").String(); ot != "" {
			out.text = ot
		} else {
			out.text = extractResponsesFinalText(root)
		}
	case dubias.APIChatCompletions:
		out.text = root.Get("choices.0.message.content").String()
	case dubias.APIMessages:
		var b strings.Builder
		root.Get("content").ForEach(func(_, block gjson.Result) bool {
			if block.Get("type").String() == "text" {
				_, _ = b.WriteString(block.Get("text").String())
			}
			return true
		})
		out.text = b.String()
	}
}

func extractResponsesFinalText(resp gjson.Result) string {
	var b strings.Builder
	resp.Get("output").ForEach(func(_, item gjson.Result) bool {
		if item.Get("type").String() != "message" {
			return true
		}
		item.Get("content").ForEach(func(_, part gjson.Result) bool {
			if t := part.Get("type").String(); t == "output_text" || t == "text" {
				_, _ = b.WriteString(part.Get("text").String())
			}
			return true
		})
		return true
	})
	return b.String()
}

func extractDubiasMetadataAndUsage(out *dubiasParsedCall, root gjson.Result, protocol dubias.API) {
	if m := strings.TrimSpace(firstNonEmptyGJSON(root, "response.model", "message.model", "model")); m != "" {
		out.responseModel = m
	}
	if id := strings.TrimSpace(firstNonEmptyGJSON(root, "response.id", "message.id", "id")); id != "" {
		out.responseID = id
	}
	switch protocol {
	case dubias.APIChatCompletions:
		if u := root.Get("usage.prompt_tokens"); u.Exists() && u.Type == gjson.Number {
			out.inputTokens = int(u.Int())
			out.hasInputTokens = true
		}
	case dubias.APIResponses:
		for _, path := range []string{"response.usage.input_tokens", "usage.input_tokens"} {
			if u := root.Get(path); u.Exists() && u.Type == gjson.Number {
				out.inputTokens = int(u.Int())
				out.hasInputTokens = true
				break
			}
		}
	case dubias.APIMessages:
		// Anthropic Messages reports cache_creation_input_tokens and cache_read_input_tokens
		// outside input_tokens; sum all three to match Dubias tokenizer-usage semantics.
		for _, base := range []string{"message.usage", "usage"} {
			usage := root.Get(base)
			if !usage.Exists() || !usage.IsObject() {
				continue
			}
			in := usage.Get("input_tokens")
			if in.Exists() && in.Type == gjson.Number {
				total := int(in.Int())
				if cc := usage.Get("cache_creation_input_tokens"); cc.Exists() && cc.Type == gjson.Number {
					total += int(cc.Int())
				}
				if cr := usage.Get("cache_read_input_tokens"); cr.Exists() && cr.Type == gjson.Number {
					total += int(cr.Int())
				}
				out.inputTokens = total
				out.hasInputTokens = true
			}
		}
	}
}

func firstNonEmptyGJSON(root gjson.Result, paths ...string) string {
	for _, p := range paths {
		if v := root.Get(p); v.Exists() && v.Type == gjson.String {
			if s := strings.TrimSpace(v.String()); s != "" {
				return s
			}
		}
	}
	return ""
}

// redactDubiasSecrets scrubs API keys, bearer tokens, and proxy URLs (including
// embedded proxy credentials) before returning diagnostic error strings.
func redactDubiasSecrets(msg string, secrets ...string) string {
	if msg == "" {
		return ""
	}
	out := msg
	for _, sec := range secrets {
		if sec == "" {
			continue
		}
		out = strings.ReplaceAll(out, sec, "[REDACTED]")
		if parsed, err := url.Parse(sec); err == nil && parsed.User != nil {
			if pwd, ok := parsed.User.Password(); ok && pwd != "" {
				out = strings.ReplaceAll(out, pwd, "[REDACTED]")
			}
			if user := parsed.User.Username(); user != "" {
				out = strings.ReplaceAll(out, parsed.User.String()+"@", "[REDACTED]@")
			}
		}
	}
	return out
}
