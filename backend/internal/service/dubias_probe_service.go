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
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/claude"
	"github.com/Wei-Shaw/sub2api/internal/pkg/dubias"
	"github.com/Wei-Shaw/sub2api/internal/pkg/geminicli"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai_compat"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/Wei-Shaw/sub2api/internal/util/urlvalidator"
	"github.com/google/uuid"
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
	Protocol       string `json:"protocol"`        // "", "auto", "responses", "chat_completions", "messages", "gemini"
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
	accountRepo               AccountRepository
	proxyRepo                 ProxyRepository
	httpUpstream              HTTPUpstream
	openAITokenProvider       *OpenAITokenProvider
	claudeTokenProvider       *ClaudeTokenProvider
	geminiTokenProvider       *GeminiTokenProvider
	grokTokenProvider         *GrokTokenProvider
	antigravityGatewayService *AntigravityGatewayService
	settingService            *SettingService
	identityService           *IdentityService
	tlsFPProfileService       *TLSFingerprintProfileService
	cfg                       *config.Config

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

// SetGeminiTokenProvider wires Gemini OAuth / Vertex token refresh for Gemini probes.
func (s *DubiasProbeService) SetGeminiTokenProvider(p *GeminiTokenProvider) {
	if s != nil {
		s.geminiTokenProvider = p
	}
}

// SetGrokTokenProvider wires Grok OAuth token refresh for Grok probes.
func (s *DubiasProbeService) SetGrokTokenProvider(p *GrokTokenProvider) {
	if s != nil {
		s.grokTokenProvider = p
	}
}

// SetAntigravityGatewayService wires the Antigravity gateway for Antigravity OAuth probes.
func (s *DubiasProbeService) SetAntigravityGatewayService(g *AntigravityGatewayService) {
	if s != nil {
		s.antigravityGatewayService = g
	}
}

// SetSettingService wires SettingService for platform base URL resolution (e.g. Grok settings).
func (s *DubiasProbeService) SetSettingService(svc *SettingService) {
	if s != nil {
		s.settingService = svc
	}
}

// SetIdentityService wires IdentityService so Claude OAuth probes reuse each account's cached fingerprint.
func (s *DubiasProbeService) SetIdentityService(svc *IdentityService) {
	if s != nil {
		s.identityService = svc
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

type dubiasProbeTransportKind int

const (
	dubiasTransportStandard dubiasProbeTransportKind = iota
	dubiasTransportCodexOAuth
	dubiasTransportCPR
	dubiasTransportClaudeOAuth
	dubiasTransportBedrock
	dubiasTransportVertexAnthropic
	dubiasTransportGeminiAPIKey
	dubiasTransportGeminiOAuthAIStudio
	dubiasTransportGeminiCodeAssist
	dubiasTransportGeminiVertex
	dubiasTransportGrok
	dubiasTransportAntigravityOAuth
	dubiasTransportAntigravityUpstream
	dubiasTransportMultiProtocolAPIKey
)

type dubiasProbeTarget struct {
	account           *Account
	credentialAccount *Account
	protocol          dubias.API
	transport         dubiasProbeTransportKind
	apiURL            string
	rawBaseURL        string
	authToken         string
	projectID         string
	bedrockSigner     *BedrockSigner
	requestedModel    string
	upstreamModel     string
	effort            string
	proxyURL          string
	tlsProfile        *tlsfingerprint.Profile
	claudeFingerprint *Fingerprint
	claudeSessionID   string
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

	// Resolve TLS fingerprint profile: OpenAI Codex defaults to built-in Codex rustls
	// unless explicitly opted out via extra.enable_tls_fingerprint=false; non-OpenAI
	// accounts delegate to ResolveTLSProfile. Nil-receiver safe.
	tlsProfile := s.tlsFPProfileService.ResolveOpenAITLSProfile(account)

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
		if err := s.resolveAnthropicProbeTarget(ctx, account, credentialAccount, req, protocol, target); err != nil {
			return nil, err
		}

	case account.Platform == PlatformOpenAI:
		if err := s.resolveOpenAIProbeTarget(ctx, account, credentialAccount, req, protocol, target); err != nil {
			return nil, err
		}

	case account.Platform == PlatformGemini:
		if err := s.resolveGeminiProbeTarget(ctx, account, credentialAccount, req, protocol, target); err != nil {
			return nil, err
		}

	case account.Platform == PlatformGrok:
		if err := s.resolveGrokProbeTarget(ctx, account, credentialAccount, req, protocol, target); err != nil {
			return nil, err
		}

	case account.Platform == PlatformAntigravity:
		if err := s.resolveAntigravityProbeTarget(ctx, account, credentialAccount, req, protocol, target); err != nil {
			return nil, err
		}

	case account.IsMultiProtocolAPIKey():
		if err := s.resolveMultiProtocolProbeTarget(account, credentialAccount, req, protocol, target); err != nil {
			return nil, err
		}

	default:
		return nil, fmt.Errorf("%w: unsupported platform %q for dubias probe", ErrDubiasProbeInvalidRequest, account.Platform)
	}

	if target.authToken != "" {
		target.secrets = append(target.secrets, target.authToken)
	}
	return target, nil
}

func (s *DubiasProbeService) resolveAnthropicProbeTarget(
	ctx context.Context,
	account, credentialAccount *Account,
	req DubiasProbeRequest,
	protocol dubias.API,
	target *dubiasProbeTarget,
) error {
	if protocol != "" && protocol != dubias.APIMessages {
		return fmt.Errorf("%w: anthropic accounts require protocol=messages", ErrDubiasProbeInvalidRequest)
	}
	target.protocol = dubias.APIMessages

	requested := strings.TrimSpace(req.Model)
	if requested == "" {
		requested = claude.DefaultTestModel
	}
	target.requestedModel = requested

	switch {
	case credentialAccount.IsBedrock():
		region := bedrockRuntimeRegion(credentialAccount)
		resolvedModelID, ok := ResolveBedrockModelID(account, requested)
		if !ok {
			return fmt.Errorf("%w: unsupported bedrock model %q", ErrDubiasProbeInvalidRequest, requested)
		}
		target.upstreamModel = resolvedModelID
		target.apiURL = BuildBedrockURL(region, resolvedModelID, false)
		target.transport = dubiasTransportBedrock
		if credentialAccount.IsBedrockAPIKey() {
			apiKey := strings.TrimSpace(credentialAccount.GetCredential("api_key"))
			if apiKey == "" {
				return fmt.Errorf("%w: no api key available for bedrock account", ErrDubiasProbeInvalidRequest)
			}
			target.authToken = apiKey
		} else {
			signer, err := NewBedrockSignerFromAccount(credentialAccount)
			if err != nil {
				return fmt.Errorf("%w: %v", ErrDubiasProbeInvalidRequest, err)
			}
			target.bedrockSigner = signer
			for _, key := range []string{"aws_access_key_id", "aws_secret_access_key", "aws_session_token"} {
				if v := strings.TrimSpace(credentialAccount.GetCredential(key)); v != "" {
					target.secrets = append(target.secrets, v)
				}
			}
		}
		return nil

	case credentialAccount.Type == AccountTypeServiceAccount:
		var upstream string
		if mappedModel, matched := account.ResolveMappedModel(requested); matched {
			upstream = mappedModel
		} else {
			upstream = normalizeVertexAnthropicModelID(claude.NormalizeModelID(requested))
		}
		fullURL, err := buildVertexAnthropicURL(credentialAccount.VertexProjectID(), credentialAccount.VertexLocation(upstream), upstream, true)
		if err != nil {
			return fmt.Errorf("%w: invalid vertex anthropic configuration: %v", ErrDubiasProbeInvalidRequest, err)
		}
		var token string
		if s.claudeTokenProvider != nil {
			token, err = s.claudeTokenProvider.GetAccessToken(ctx, credentialAccount)
		}
		if token == "" {
			token = strings.TrimSpace(credentialAccount.GetCredential("access_token"))
		}
		if token == "" {
			if err != nil {
				return fmt.Errorf("obtain vertex claude access token: %w", err)
			}
			return fmt.Errorf("%w: no service account access token available", ErrDubiasProbeInvalidRequest)
		}
		target.upstreamModel = upstream
		target.authToken = token
		target.apiURL = fullURL
		target.transport = dubiasTransportVertexAnthropic
		return nil

	case credentialAccount.IsOAuth():
		target.upstreamModel = requested
		target.transport = dubiasTransportClaudeOAuth
		var (
			token string
			err   error
		)
		if s.claudeTokenProvider != nil {
			token, err = s.claudeTokenProvider.GetAccessToken(ctx, credentialAccount)
		}
		if token == "" {
			token = credentialAccount.GetCredential("access_token")
		}
		if token == "" {
			if err != nil {
				return fmt.Errorf("obtain claude oauth access token: %w", err)
			}
			return fmt.Errorf("%w: no access token available for account", ErrDubiasProbeInvalidRequest)
		}
		target.authToken = token
		target.apiURL = testClaudeAPIURL
		var fp *Fingerprint
		if s.identityService != nil {
			if loaded, fpErr := s.identityService.GetOrCreateFingerprint(ctx, credentialAccount.ID, http.Header{}); fpErr == nil && loaded != nil {
				fp = loaded
			}
		}
		if fp == nil {
			df := defaultFingerprintForAccount(credentialAccount.ID)
			fp = &df
		}
		target.claudeFingerprint = fp
		target.claudeSessionID = uuid.NewString()
		return nil

	case credentialAccount.Type == AccountTypeAPIKey:
		target.upstreamModel = account.GetMappedModel(requested)
		apiKey := strings.TrimSpace(credentialAccount.GetCredential("api_key"))
		if apiKey == "" {
			return fmt.Errorf("%w: no api key available for account", ErrDubiasProbeInvalidRequest)
		}
		baseURL := strings.TrimSpace(credentialAccount.GetBaseURL())
		if baseURL == "" {
			baseURL = "https://api.anthropic.com"
		}
		validated, valErr := s.validateProbeBaseURL(baseURL)
		if valErr != nil {
			return fmt.Errorf("%w: invalid base url: %v", ErrDubiasProbeInvalidRequest, valErr)
		}
		target.authToken = apiKey
		target.rawBaseURL = baseURL
		target.apiURL = buildAnthropicMessagesURL(validated)
		target.transport = dubiasTransportStandard
		return nil

	default:
		return fmt.Errorf("%w: unsupported anthropic account type %q", ErrDubiasProbeInvalidRequest, account.Type)
	}
}

func (s *DubiasProbeService) resolveOpenAIProbeTarget(
	ctx context.Context,
	account, credentialAccount *Account,
	req DubiasProbeRequest,
	protocol dubias.API,
	target *dubiasProbeTarget,
) error {
	if account.UsesOpenAICodexProtocol() {
		if protocol != "" && protocol != dubias.APIResponses {
			return fmt.Errorf("%w: openai oauth/codex accounts require protocol=responses", ErrDubiasProbeInvalidRequest)
		}
		if credentialAccount.IsOpenAIAgentIdentity() {
			return fmt.Errorf("%w: agent identity accounts are not supported for dubias probe", ErrDubiasProbeInvalidRequest)
		}
		target.protocol = dubias.APIResponses
		target.transport = dubiasTransportCodexOAuth

		requested := strings.TrimSpace(req.Model)
		if requested == "" {
			requested = openai.DefaultTestModel
			if account.IsCredentialShadow() && !account.IsModelSupported(requested) {
				if fallback := firstExplicitMappedModel(account); fallback != "" {
					requested = fallback
				}
			}
		}
		if account.IsCredentialShadow() && !account.IsModelSupported(requested) {
			return fmt.Errorf("%w: model %q is not supported by shadow account", ErrDubiasProbeInvalidRequest, requested)
		}
		target.requestedModel = requested
		mapped := account.GetMappedModel(requested)
		target.upstreamModel = normalizeOpenAIModelForUpstream(credentialAccount, mapped)

		var (
			token string
			err   error
		)
		if s.openAITokenProvider != nil {
			token, err = s.openAITokenProvider.GetAccessToken(ctx, credentialAccount)
		}
		if token == "" {
			token = credentialAccount.GetOpenAIAccessToken()
		}
		if token == "" {
			if err != nil {
				return fmt.Errorf("obtain openai oauth access token: %w", err)
			}
			return fmt.Errorf("%w: no access token available for account", ErrDubiasProbeInvalidRequest)
		}
		target.authToken = token
		target.apiURL = chatgptCodexURL
		return nil
	}

	if credentialAccount.IsCPR() {
		if protocol == "" {
			protocol = dubias.APIResponses
		}
		if protocol != dubias.APIResponses {
			return fmt.Errorf("%w: openai cpr accounts require protocol=responses", ErrDubiasProbeInvalidRequest)
		}
		apiKey := strings.TrimSpace(credentialAccount.GetCPRClientKey())
		if apiKey == "" {
			return fmt.Errorf("%w: no cpr client key available for account", ErrDubiasProbeInvalidRequest)
		}
		baseURL := strings.TrimSpace(credentialAccount.GetCPRGatewayBaseURL())
		if baseURL == "" {
			return fmt.Errorf("%w: cpr account requires credentials.base_url", ErrDubiasProbeInvalidRequest)
		}
		validated, valErr := s.validateProbeBaseURL(baseURL)
		if valErr != nil {
			return fmt.Errorf("%w: invalid base url: %v", ErrDubiasProbeInvalidRequest, valErr)
		}
		target.protocol = dubias.APIResponses
		target.transport = dubiasTransportCPR
		target.tlsProfile = nil

		requested := strings.TrimSpace(req.Model)
		if requested == "" {
			requested = openai.DefaultTestModel
		}
		target.requestedModel = requested
		target.upstreamModel = account.GetMappedModel(requested)
		target.authToken = apiKey
		target.apiURL = buildOpenAIResponsesURL(validated)
		return nil
	}

	if credentialAccount.Type != AccountTypeAPIKey {
		return fmt.Errorf("%w: unsupported openai account type %q", ErrDubiasProbeInvalidRequest, account.Type)
	}
	apiKey := strings.TrimSpace(credentialAccount.GetOpenAIProtocolAPIKey())
	if apiKey == "" {
		apiKey = strings.TrimSpace(credentialAccount.GetCredential("api_key"))
	}
	if apiKey == "" {
		return fmt.Errorf("%w: no api key available for account", ErrDubiasProbeInvalidRequest)
	}
	baseURL := strings.TrimSpace(credentialAccount.GetOpenAIBaseURL())
	if baseURL == "" {
		baseURL = "https://api.openai.com"
	}
	validated, valErr := s.validateProbeBaseURL(baseURL)
	if valErr != nil {
		return fmt.Errorf("%w: invalid base url: %v", ErrDubiasProbeInvalidRequest, valErr)
	}
	if protocol == "" {
		if openai_compat.ShouldUseResponsesAPI(account.Extra) {
			protocol = dubias.APIResponses
		} else {
			protocol = dubias.APIChatCompletions
		}
	}
	if protocol != dubias.APIResponses && protocol != dubias.APIChatCompletions {
		return fmt.Errorf("%w: openai api-key accounts require protocol=responses or chat_completions", ErrDubiasProbeInvalidRequest)
	}
	target.protocol = protocol
	target.transport = dubiasTransportStandard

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
	return nil
}

func (s *DubiasProbeService) resolveGeminiProbeTarget(
	ctx context.Context,
	account, credentialAccount *Account,
	req DubiasProbeRequest,
	protocol dubias.API,
	target *dubiasProbeTarget,
) error {
	if protocol != "" && protocol != dubias.APIGemini {
		return fmt.Errorf("%w: gemini accounts require protocol=gemini", ErrDubiasProbeInvalidRequest)
	}
	target.protocol = dubias.APIGemini

	requested := strings.TrimSpace(req.Model)
	if requested == "" {
		requested = geminiDefaultTestModel(account)
	}
	target.requestedModel = requested
	upstream := requested
	if account.Type == AccountTypeAPIKey || account.Type == AccountTypeServiceAccount {
		upstream = account.GetMappedModel(requested)
	}
	target.upstreamModel = upstream

	switch credentialAccount.Type {
	case AccountTypeAPIKey:
		apiKey := strings.TrimSpace(credentialAccount.GetCredential("api_key"))
		if apiKey == "" {
			return fmt.Errorf("%w: no api key available for gemini account", ErrDubiasProbeInvalidRequest)
		}
		baseURL := strings.TrimSpace(credentialAccount.GetCredential("base_url"))
		if baseURL == "" {
			baseURL = geminicli.AIStudioBaseURL
		}
		validated, valErr := s.validateProbeBaseURL(baseURL)
		if valErr != nil {
			return fmt.Errorf("%w: invalid base url: %v", ErrDubiasProbeInvalidRequest, valErr)
		}
		fullURL, urlErr := buildGeminiAIStudioModelActionURL(validated, upstream, "streamGenerateContent", true)
		if urlErr != nil {
			return fmt.Errorf("%w: invalid gemini model/url: %v", ErrDubiasProbeInvalidRequest, urlErr)
		}
		target.authToken = apiKey
		target.apiURL = fullURL
		target.transport = dubiasTransportGeminiAPIKey
		return nil

	case AccountTypeOAuth:
		var (
			token string
			err   error
		)
		if s.geminiTokenProvider != nil {
			token, err = s.geminiTokenProvider.GetAccessToken(ctx, credentialAccount)
		}
		if token == "" {
			token = strings.TrimSpace(credentialAccount.GetCredential("access_token"))
		}
		if token == "" {
			if err != nil {
				return fmt.Errorf("obtain gemini oauth access token: %w", err)
			}
			return fmt.Errorf("%w: no access token available for gemini oauth account", ErrDubiasProbeInvalidRequest)
		}
		target.authToken = token
		projectID := strings.TrimSpace(credentialAccount.GetCredential("project_id"))
		if projectID == "" {
			baseURL := strings.TrimSpace(credentialAccount.GetCredential("base_url"))
			if baseURL == "" {
				baseURL = geminicli.AIStudioBaseURL
			}
			validated, valErr := s.validateProbeBaseURL(baseURL)
			if valErr != nil {
				return fmt.Errorf("%w: invalid base url: %v", ErrDubiasProbeInvalidRequest, valErr)
			}
			fullURL, urlErr := buildGeminiAIStudioModelActionURL(validated, upstream, "streamGenerateContent", true)
			if urlErr != nil {
				return fmt.Errorf("%w: invalid gemini model/url: %v", ErrDubiasProbeInvalidRequest, urlErr)
			}
			target.apiURL = fullURL
			target.transport = dubiasTransportGeminiOAuthAIStudio
		} else {
			validated, valErr := s.validateProbeBaseURL(geminicli.GeminiCliBaseURL)
			if valErr != nil {
				return fmt.Errorf("%w: invalid gemini code assist base url: %v", ErrDubiasProbeInvalidRequest, valErr)
			}
			target.apiURL = fmt.Sprintf("%s/v1internal:streamGenerateContent?alt=sse", strings.TrimRight(validated, "/"))
			target.projectID = projectID
			target.transport = dubiasTransportGeminiCodeAssist
		}
		return nil

	case AccountTypeServiceAccount:
		fullURL, urlErr := buildVertexGeminiAccountURL(credentialAccount, upstream, "streamGenerateContent", true, "")
		if urlErr != nil {
			return fmt.Errorf("%w: invalid vertex gemini configuration: %v", ErrDubiasProbeInvalidRequest, urlErr)
		}
		if credentialAccount.IsVertexAPIKey() {
			apiKey := strings.TrimSpace(credentialAccount.GetCredential("api_key"))
			if apiKey == "" {
				return fmt.Errorf("%w: vertex api_key not configured", ErrDubiasProbeInvalidRequest)
			}
			target.authToken = apiKey
		} else {
			var (
				token string
				err   error
			)
			if s.geminiTokenProvider != nil {
				token, err = s.geminiTokenProvider.GetAccessToken(ctx, credentialAccount)
			}
			if token == "" {
				token = strings.TrimSpace(credentialAccount.GetCredential("access_token"))
			}
			if token == "" {
				if err != nil {
					return fmt.Errorf("obtain vertex gemini access token: %w", err)
				}
				return fmt.Errorf("%w: no vertex service account access token available", ErrDubiasProbeInvalidRequest)
			}
			target.authToken = token
		}
		target.apiURL = fullURL
		target.transport = dubiasTransportGeminiVertex
		return nil

	default:
		return fmt.Errorf("%w: unsupported gemini account type %q", ErrDubiasProbeInvalidRequest, account.Type)
	}
}

func (s *DubiasProbeService) resolveGrokProbeTarget(
	ctx context.Context,
	account, credentialAccount *Account,
	req DubiasProbeRequest,
	protocol dubias.API,
	target *dubiasProbeTarget,
) error {
	if protocol == "" {
		protocol = dubias.APIResponses
	}
	if protocol != dubias.APIResponses && protocol != dubias.APIChatCompletions {
		return fmt.Errorf("%w: grok accounts require protocol=responses or chat_completions", ErrDubiasProbeInvalidRequest)
	}
	target.protocol = protocol
	target.transport = dubiasTransportGrok

	requested := strings.TrimSpace(req.Model)
	if requested == "" {
		requested = grokDefaultResponsesModel
	}
	target.requestedModel = requested
	upstream := requested
	if mapped := strings.TrimSpace(account.GetMappedModel(requested)); mapped != "" {
		upstream = mapped
	}
	target.upstreamModel = upstream

	switch credentialAccount.Type {
	case AccountTypeOAuth:
		var (
			token string
			err   error
		)
		if s.grokTokenProvider != nil {
			token, err = s.grokTokenProvider.GetAccessTokenForManualTest(ctx, credentialAccount)
		}
		if token == "" {
			token = strings.TrimSpace(credentialAccount.GetCredential("access_token"))
		}
		if token == "" {
			if err != nil {
				return fmt.Errorf("obtain grok oauth access token: %w", err)
			}
			return fmt.Errorf("%w: no access token available for grok oauth account", ErrDubiasProbeInvalidRequest)
		}
		target.authToken = token

	case AccountTypeAPIKey:
		apiKey := strings.TrimSpace(credentialAccount.GetCredential("api_key"))
		if apiKey == "" {
			return fmt.Errorf("%w: no api key available for grok account", ErrDubiasProbeInvalidRequest)
		}
		target.authToken = apiKey

	default:
		return fmt.Errorf("%w: unsupported grok account type %q", ErrDubiasProbeInvalidRequest, account.Type)
	}

	var (
		apiURL string
		urlErr error
	)
	if protocol == dubias.APIResponses {
		apiURL, urlErr = buildGrokResponsesURL(credentialAccount, s.cfg, s.settingService)
	} else {
		apiURL, urlErr = buildGrokChatCompletionsURL(credentialAccount, s.cfg, s.settingService)
	}
	if urlErr != nil {
		return fmt.Errorf("%w: invalid grok base url: %v", ErrDubiasProbeInvalidRequest, urlErr)
	}
	target.apiURL = apiURL
	return nil
}

func (s *DubiasProbeService) resolveAntigravityProbeTarget(
	_ context.Context,
	account, credentialAccount *Account,
	req DubiasProbeRequest,
	protocol dubias.API,
	target *dubiasProbeTarget,
) error {
	requested := strings.TrimSpace(req.Model)
	if requested == "" {
		requested = defaultAntigravityTestModel
	}
	target.requestedModel = requested

	switch credentialAccount.Type {
	case AccountTypeOAuth:
		if protocol != "" && protocol != dubias.APIGemini {
			return fmt.Errorf("%w: antigravity oauth accounts require protocol=gemini", ErrDubiasProbeInvalidRequest)
		}
		if s.antigravityGatewayService == nil {
			return fmt.Errorf("%w: antigravity gateway service is not configured", ErrDubiasProbeInvalidRequest)
		}
		mapped := s.antigravityGatewayService.getMappedModel(account, requested)
		if mapped == "" {
			return fmt.Errorf("%w: model %q is not in antigravity whitelist", ErrDubiasProbeInvalidRequest, requested)
		}
		target.protocol = dubias.APIGemini
		target.upstreamModel = mapped
		target.transport = dubiasTransportAntigravityOAuth
		if tok := strings.TrimSpace(credentialAccount.GetCredential("access_token")); tok != "" {
			target.secrets = append(target.secrets, tok)
		}
		return nil

	case AccountTypeAPIKey:
		if protocol == "" {
			if strings.HasPrefix(strings.ToLower(requested), "gemini-") {
				protocol = dubias.APIGemini
			} else {
				protocol = dubias.APIMessages
			}
		}
		if protocol != dubias.APIGemini && protocol != dubias.APIMessages {
			return fmt.Errorf("%w: antigravity api-key accounts require protocol=messages or gemini", ErrDubiasProbeInvalidRequest)
		}
		apiKey := strings.TrimSpace(credentialAccount.GetCredential("api_key"))
		if apiKey == "" {
			return fmt.Errorf("%w: no api key available for antigravity account", ErrDubiasProbeInvalidRequest)
		}
		// Antigravity API-key accounts are relay accounts; require an explicit base_url
		// so relay keys can never fall back and leak to api.anthropic.com or AI Studio.
		if strings.TrimSpace(credentialAccount.GetCredential("base_url")) == "" {
			return fmt.Errorf("%w: antigravity api-key account requires base_url", ErrDubiasProbeInvalidRequest)
		}
		upstream := account.GetMappedModel(requested)
		target.protocol = protocol
		target.upstreamModel = upstream
		target.authToken = apiKey

		if protocol == dubias.APIGemini {
			// Use GetGeminiBaseURL so /antigravity relay prefix is appended consistently
			// with GetBaseURL() on the Messages path.
			baseURL := strings.TrimSpace(credentialAccount.GetGeminiBaseURL(""))
			validated, valErr := s.validateProbeBaseURL(baseURL)
			if valErr != nil {
				return fmt.Errorf("%w: invalid base url: %v", ErrDubiasProbeInvalidRequest, valErr)
			}
			fullURL, urlErr := buildGeminiAIStudioModelActionURL(validated, upstream, "streamGenerateContent", true)
			if urlErr != nil {
				return fmt.Errorf("%w: invalid gemini model/url: %v", ErrDubiasProbeInvalidRequest, urlErr)
			}
			target.apiURL = fullURL
			target.transport = dubiasTransportGeminiAPIKey
		} else {
			baseURL := strings.TrimSpace(credentialAccount.GetBaseURL())
			validated, valErr := s.validateProbeBaseURL(baseURL)
			if valErr != nil {
				return fmt.Errorf("%w: invalid base url: %v", ErrDubiasProbeInvalidRequest, valErr)
			}
			target.rawBaseURL = baseURL
			target.apiURL = buildAnthropicMessagesURL(validated)
			target.transport = dubiasTransportStandard
		}
		return nil

	case AccountTypeUpstream:
		if protocol != "" && protocol != dubias.APIMessages {
			return fmt.Errorf("%w: antigravity upstream accounts require protocol=messages", ErrDubiasProbeInvalidRequest)
		}
		baseURL := strings.TrimSpace(credentialAccount.GetCredential("base_url"))
		apiKey := strings.TrimSpace(credentialAccount.GetCredential("api_key"))
		if baseURL == "" || apiKey == "" {
			return fmt.Errorf("%w: antigravity upstream account requires base_url and api_key", ErrDubiasProbeInvalidRequest)
		}
		validated, valErr := s.validateProbeBaseURL(baseURL)
		if valErr != nil {
			return fmt.Errorf("%w: invalid base url: %v", ErrDubiasProbeInvalidRequest, valErr)
		}
		target.protocol = dubias.APIMessages
		target.upstreamModel = account.GetMappedModel(requested)
		target.authToken = apiKey
		target.apiURL = strings.TrimRight(validated, "/") + "/v1/messages"
		target.transport = dubiasTransportAntigravityUpstream
		return nil

	default:
		return fmt.Errorf("%w: unsupported antigravity account type %q", ErrDubiasProbeInvalidRequest, account.Type)
	}
}

func dubiasDefaultMultiProtocolModel(account *Account) string {
	if m := strings.TrimSpace(account.providerDefaultTestModel()); m != "" {
		return m
	}
	if account.IsOllamaCloud() {
		if models := ollamaCloudOutboundModelNames(account); len(models) > 0 {
			return models[0]
		}
		return "glm-5.3"
	}
	switch account.Platform {
	case PlatformDeepseek:
		return "deepseek-flash"
	case PlatformZhipu:
		return "glm-4.7"
	case PlatformKimi:
		if account.IsCodingPlan() {
			return "kimi-for-coding"
		}
		return "kimi-k2"
	case PlatformMiniMax:
		return "MiniMax-M2.5"
	default:
		return openai.DefaultTestModel
	}
}

func (s *DubiasProbeService) resolveMultiProtocolProbeTarget(
	account, credentialAccount *Account,
	req DubiasProbeRequest,
	protocol dubias.API,
	target *dubiasProbeTarget,
) error {
	if credentialAccount.Type != AccountTypeAPIKey {
		return fmt.Errorf("%w: unsupported account platform/type %s/%s", ErrDubiasProbeInvalidRequest, account.Platform, account.Type)
	}
	apiKey := strings.TrimSpace(credentialAccount.GetOpenAIProtocolAPIKey())
	if apiKey == "" {
		return fmt.Errorf("%w: no api key available for account", ErrDubiasProbeInvalidRequest)
	}

	requested := strings.TrimSpace(req.Model)
	if requested == "" {
		requested = dubiasDefaultMultiProtocolModel(account)
	}
	upstream := account.GetMappedModel(requested)
	if account.IsOpenCodeGo() && IsOpenCodeUnsupportedModel(upstream) {
		return fmt.Errorf("%w: model %q is not supported on OpenCode standard gateway", ErrDubiasProbeInvalidRequest, upstream)
	}

	if protocol == "" {
		var resolvedProto string
		if account.routesByModel() {
			resolvedProto = account.resolveModelRoutedProtocol(upstream)
		} else {
			resolvedProto = account.GetAPIProtocol()
		}
		switch resolvedProto {
		case APIProtocolAnthropic:
			protocol = dubias.APIMessages
		case APIProtocolResponses:
			protocol = dubias.APIResponses
		default:
			protocol = dubias.APIChatCompletions
		}
	}

	switch protocol {
	case dubias.APIMessages:
		if !account.providerSupportsProtocol(APIProtocolAnthropic) {
			return fmt.Errorf("%w: platform %q does not support protocol=messages", ErrDubiasProbeInvalidRequest, account.Platform)
		}
		rawBase := ""
		if credentialAccount.IsAnthropicProtocol() || credentialAccount.IsAdaptiveAPIProtocol() {
			rawBase = strings.TrimSpace(credentialAccount.GetAnthropicProtocolBaseURL())
		}
		if rawBase == "" {
			rawBase = strings.TrimSpace(credentialAccount.defaultProviderBaseURL(APIProtocolAnthropic))
		}
		if rawBase == "" {
			return fmt.Errorf("%w: no anthropic base url configured for platform %q", ErrDubiasProbeInvalidRequest, account.Platform)
		}
		validated, valErr := s.validateProbeBaseURL(rawBase)
		if valErr != nil {
			return fmt.Errorf("%w: invalid anthropic base url: %v", ErrDubiasProbeInvalidRequest, valErr)
		}
		if hint := cnAnthropicBaseURLMisconfigHint(validated, account.routesByModel() || account.IsOllamaCloud()); hint != "" {
			return fmt.Errorf("%w: %s", ErrDubiasProbeInvalidRequest, hint)
		}
		target.rawBaseURL = rawBase
		target.apiURL = nativeAnthropicMessagesURL(credentialAccount, validated)

	case dubias.APIResponses:
		if !account.providerSupportsProtocol(APIProtocolResponses) {
			return fmt.Errorf("%w: platform %q does not support protocol=responses", ErrDubiasProbeInvalidRequest, account.Platform)
		}
		rawBase := ""
		if credentialAccount.IsAdaptiveAPIProtocol() {
			rawBase = strings.TrimSpace(credentialAccount.GetCNProtocolBaseURL(APIProtocolResponses))
		} else if credentialAccount.IsAnthropicProtocol() {
			rawBase = strings.TrimSpace(credentialAccount.defaultProviderBaseURL(APIProtocolResponses))
		} else {
			rawBase = strings.TrimSpace(credentialAccount.GetOpenAIBaseURL())
		}
		if rawBase == "" {
			return fmt.Errorf("%w: no responses base url configured for platform %q", ErrDubiasProbeInvalidRequest, account.Platform)
		}
		validated, valErr := s.validateProbeBaseURL(rawBase)
		if valErr != nil {
			return fmt.Errorf("%w: invalid responses base url: %v", ErrDubiasProbeInvalidRequest, valErr)
		}
		target.apiURL = buildOpenAIResponsesURLForPlatform(credentialAccount.Platform, validated)

	case dubias.APIChatCompletions:
		if !account.providerSupportsProtocol(APIProtocolChatCompletions) {
			return fmt.Errorf("%w: platform %q does not support protocol=chat_completions", ErrDubiasProbeInvalidRequest, account.Platform)
		}
		rawBase := strings.TrimSpace(credentialAccount.GetOpenAIFormatBaseURL())
		if rawBase == "" {
			return fmt.Errorf("%w: no chat_completions base url configured for platform %q", ErrDubiasProbeInvalidRequest, account.Platform)
		}
		validated, valErr := s.validateProbeBaseURL(rawBase)
		if valErr != nil {
			return fmt.Errorf("%w: invalid base url: %v", ErrDubiasProbeInvalidRequest, valErr)
		}
		target.apiURL = buildOpenAIEndpointURL(validated, "/v1/chat/completions")

	default:
		return fmt.Errorf("%w: platform %q does not support protocol=%s", ErrDubiasProbeInvalidRequest, account.Platform, protocol)
	}

	target.protocol = protocol
	target.requestedModel = requested
	target.upstreamModel = upstream
	target.authToken = apiKey
	target.transport = dubiasTransportMultiProtocolAPIKey
	return nil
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
	case "gemini", "generate_content":
		return dubias.APIGemini, nil
	default:
		return "", fmt.Errorf("%w: unsupported protocol %q (expected auto, responses, chat_completions, messages, or gemini)", ErrDubiasProbeInvalidRequest, raw)
	}
}

func firstExplicitMappedModel(account *Account) string {
	mapping := account.GetModelMapping()
	if len(mapping) == 0 {
		return ""
	}
	keys := make([]string, 0, len(mapping))
	for k := range mapping {
		trimmed := strings.TrimSpace(k)
		if trimmed != "" && !strings.Contains(trimmed, "*") {
			keys = append(keys, trimmed)
		}
	}
	if len(keys) == 0 {
		return ""
	}
	sort.Strings(keys)
	return keys[0]
}

func (s *DubiasProbeService) validateProbeBaseURL(raw string) (string, error) {
	var (
		validated string
		err       error
	)
	if s.cfg == nil {
		validated, err = urlvalidator.ValidateURLFormat(raw, false)
	} else if !s.cfg.Security.URLAllowlist.Enabled {
		validated, err = urlvalidator.ValidateURLFormat(raw, s.cfg.Security.URLAllowlist.AllowInsecureHTTP)
	} else {
		validated, err = urlvalidator.ValidateHTTPSURL(raw, urlvalidator.ValidationOptions{
			AllowedHosts:     s.cfg.Security.URLAllowlist.UpstreamHosts,
			RequireAllowlist: true,
			AllowPrivate:     s.cfg.Security.URLAllowlist.AllowPrivateHosts,
		})
	}
	if err != nil {
		return "", errors.New(redactDubiasSecrets(err.Error(), raw))
	}
	return validated, nil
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
	if target.transport == dubiasTransportAntigravityOAuth {
		started := time.Now()
		maxOut := 0
		if isTokenizerProbe {
			maxOut = dubiasTokenizerMaxOutputTokens
		}
		probeResp, err := s.antigravityGatewayService.ProbeDubiasPrompt(ctx, target.account, target.requestedModel, prompt, maxOut, target.proxyURL)
		if err != nil {
			return nil, fmt.Errorf("antigravity probe failed: %w", err)
		}
		if probeResp.StatusCode < 200 || probeResp.StatusCode >= 300 {
			msg := strings.TrimSpace(extractUpstreamErrorMessage(probeResp.Body))
			if msg == "" {
				msg = strings.TrimSpace(string(probeResp.Body))
			}
			if len(msg) > 300 {
				msg = msg[:300]
			}
			return nil, fmt.Errorf("upstream returned HTTP %d: %s", probeResp.StatusCode, msg)
		}
		httpResp := &http.Response{
			StatusCode: probeResp.StatusCode,
			Header:     probeResp.Header,
			Body:       io.NopCloser(bytes.NewReader(probeResp.Body)),
		}
		parsed, parseErr := parseDubiasUpstreamResponse(httpResp, dubias.APIGemini, started)
		if parseErr != nil {
			return nil, parseErr
		}
		if parsed.firstByteMs == nil {
			ms := probeResp.FirstByteMs
			parsed.firstByteMs = &ms
		}
		return parsed, nil
	}

	bodyMap := buildDubiasProbePayload(target, prompt, isTokenizerProbe)
	bodyBytes, err := marshalOpenAIUpstreamJSON(bodyMap)
	if err != nil {
		return nil, fmt.Errorf("marshal probe payload: %w", err)
	}
	if target.transport == dubiasTransportVertexAnthropic {
		bodyBytes, err = buildVertexAnthropicRequestBody(bodyBytes)
		if err != nil {
			return nil, fmt.Errorf("build vertex anthropic payload: %w", err)
		}
	} else if target.transport == dubiasTransportMultiProtocolAPIKey && target.protocol == dubias.APIResponses {
		bodyBytes, err = normalizeDeepSeekResponsesRequestBody(target.credentialAccount, bodyBytes)
		if err != nil {
			return nil, fmt.Errorf("normalize responses payload: %w", err)
		}
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, target.apiURL, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, fmt.Errorf("create upstream probe request: %w", err)
	}
	if err := s.applyProbeHeaders(ctx, httpReq, target, bodyBytes); err != nil {
		return nil, err
	}

	started := time.Now()
	tlsProfile := target.tlsProfile
	if target.transport == dubiasTransportBedrock {
		tlsProfile = nil
	}
	resp, err := s.httpUpstream.DoWithTLS(httpReq, target.proxyURL, target.account.ID, target.account.Concurrency, tlsProfile)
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
	case dubias.APIGemini:
		inner := map[string]any{
			"contents": []any{
				map[string]any{
					"role": "user",
					"parts": []any{
						map[string]any{"text": prompt},
					},
				},
			},
		}
		if isTokenizerProbe {
			inner["generationConfig"] = map[string]any{
				"maxOutputTokens": dubiasTokenizerMaxOutputTokens,
			}
		}
		if target.transport == dubiasTransportGeminiCodeAssist {
			return map[string]any{
				"model":   target.upstreamModel,
				"project": target.projectID,
				"request": inner,
			}
		}
		return inner

	case dubias.APIMessages:
		maxTokens := 2048
		if isTokenizerProbe {
			maxTokens = dubiasTokenizerMaxOutputTokens
		}
		if target.transport == dubiasTransportBedrock {
			return map[string]any{
				"anthropic_version": "bedrock-2023-05-31",
				"max_tokens":        maxTokens,
				"messages": []any{
					map[string]any{
						"role": "user",
						"content": []any{
							map[string]any{"type": "text", "text": prompt},
						},
					},
				},
			}
		}
		body := map[string]any{
			"model":      target.upstreamModel,
			"max_tokens": maxTokens,
			"stream":     true,
			"messages": []any{
				map[string]any{"role": "user", "content": prompt},
			},
		}
		if target.transport == dubiasTransportClaudeOAuth {
			metadataUserID, _, userAgent := buildClaudeOAuthProbeIdentity(target.credentialAccount, target.claudeFingerprint, target.claudeSessionID)
			systemBlocks := make([]any, 0, 2)
			if msgBody, err := marshalOpenAIUpstreamJSON(map[string]any{"messages": body["messages"]}); err == nil {
				cliVersion := ExtractCLIVersion(userAgent)
				if cliVersion == "" {
					cliVersion = claude.EffectiveCLIVersion()
				}
				if billingText, err := buildBillingAttributionText(msgBody, cliVersion); err == nil && billingText != "" {
					systemBlocks = append(systemBlocks, map[string]any{"type": "text", "text": billingText})
				}
			}
			systemBlocks = append(systemBlocks, map[string]any{"type": "text", "text": claudeCodeSystemPrompt})
			body["system"] = systemBlocks
			body["metadata"] = map[string]any{"user_id": metadataUserID}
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
		if target.transport == dubiasTransportCodexOAuth || target.transport == dubiasTransportCPR {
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

func (s *DubiasProbeService) applyProbeHeaders(ctx context.Context, req *http.Request, target *dubiasProbeTarget, bodyBytes []byte) error {
	req.Header.Set("Content-Type", "application/json")

	switch target.transport {
	case dubiasTransportBedrock:
		req.Header.Set("Accept", "application/json")
		if target.bedrockSigner != nil {
			if err := target.bedrockSigner.SignRequest(ctx, req, bodyBytes); err != nil {
				return fmt.Errorf("sign bedrock probe request: %w", err)
			}
		} else {
			req.Header.Set("Authorization", "Bearer "+target.authToken)
		}
		return nil

	case dubiasTransportVertexAnthropic:
		req.Header.Set("Accept", "text/event-stream")
		req.Header.Set("Authorization", "Bearer "+target.authToken)
		return nil

	case dubiasTransportGeminiAPIKey:
		req.Header.Set("Accept", "text/event-stream")
		req.Header.Set("x-goog-api-key", target.authToken)
		target.credentialAccount.ApplyHeaderOverrides(req.Context(), req.Header)
		return nil

	case dubiasTransportGeminiOAuthAIStudio:
		req.Header.Set("Accept", "text/event-stream")
		req.Header.Set("Authorization", "Bearer "+target.authToken)
		target.credentialAccount.ApplyHeaderOverrides(req.Context(), req.Header)
		return nil

	case dubiasTransportGeminiCodeAssist:
		req.Header.Set("Accept", "text/event-stream")
		req.Header.Set("Authorization", "Bearer "+target.authToken)
		req.Header.Set("User-Agent", geminicli.GeminiCLIUserAgent)
		target.credentialAccount.ApplyHeaderOverrides(req.Context(), req.Header)
		return nil

	case dubiasTransportGeminiVertex:
		req.Header.Set("Accept", "text/event-stream")
		if target.credentialAccount.IsVertexAPIKey() {
			req.Header.Set("x-goog-api-key", target.authToken)
		} else {
			req.Header.Set("Authorization", "Bearer "+target.authToken)
		}
		target.credentialAccount.ApplyHeaderOverrides(req.Context(), req.Header)
		return nil

	case dubiasTransportGrok:
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("Authorization", "Bearer "+target.authToken)
		if target.credentialAccount.IsGrokOAuth() && isGrokCLIProxyTarget(target.apiURL) {
			applyGrokCLIHeaders(req.Header)
		}
		target.credentialAccount.ApplyHeaderOverrides(req.Context(), req.Header)
		return nil

	case dubiasTransportAntigravityUpstream:
		req.Header.Set("Accept", "text/event-stream")
		req.Header.Set("anthropic-version", "2023-06-01")
		req.Header.Set("Authorization", "Bearer "+target.authToken)
		req.Header.Set("x-api-key", target.authToken)
		target.credentialAccount.ApplyHeaderOverrides(req.Context(), req.Header)
		return nil

	case dubiasTransportCodexOAuth:
		req.Header.Set("Accept", "text/event-stream")
		*req = *req.WithContext(WithHTTPUpstreamProfile(req.Context(), HTTPUpstreamProfileOpenAI))
		req.Host = "chatgpt.com"
		req.Header.Set("Authorization", "Bearer "+target.authToken)
		var identity codexOutboundIdentity
		if s.cfg != nil && s.cfg.Gateway.ForceCodexCLI {
			identity = resolveCodexOutboundIdentity("")
		} else {
			identity = codexClientIdentityFor(target.account, target.credentialAccount)
		}
		req.Header.Set("Originator", identity.originator)
		req.Header.Set("User-Agent", identity.userAgent)
		if err := resolveAndSetOpenAIChatGPTAccountHeaders(ctx, s.accountRepo, req.Header, target.credentialAccount); err != nil {
			return fmt.Errorf("resolve chatgpt account headers: %w", err)
		}
		if s.cfg != nil && s.cfg.Gateway.ForceCodexCLI {
			enforceCodexIdentityHeaders(req.Header)
		} else {
			enforceCodexClientIdentityHeaders(req.Header, target.account, target.credentialAccount)
		}
		target.credentialAccount.ApplyHeaderOverrides(req.Context(), req.Header)
		return nil

	case dubiasTransportCPR:
		req.Header.Set("Accept", "text/event-stream")
		req.Header.Set("Authorization", "Bearer "+target.authToken)
		target.credentialAccount.ApplyHeaderOverrides(req.Context(), req.Header)
		return nil

	case dubiasTransportClaudeOAuth:
		fp := target.claudeFingerprint
		if fp == nil {
			df := defaultFingerprintForAccount(target.credentialAccount.ID)
			fp = &df
		}
		setHeaderRaw(req.Header, "content-type", "application/json")
		setHeaderRaw(req.Header, "Accept", "application/json")
		setHeaderRaw(req.Header, "anthropic-version", "2023-06-01")
		setHeaderRaw(req.Header, "authorization", "Bearer "+target.authToken)
		setHeaderRaw(req.Header, "accept-language", "*")
		setHeaderRaw(req.Header, "sec-fetch-mode", "cors")
		setHeaderRaw(req.Header, resolveWireCasing("accept-encoding"), "br, gzip, deflate")
		applyClaudeFingerprintHeaders(req, fp)
		for k, v := range claude.DefaultHeaders() {
			if v == "" {
				continue
			}
			if (isStainlessPersonaHeader(k) || k == "User-Agent") && getHeaderRaw(req.Header, k) != "" {
				continue
			}
			setHeaderRaw(req.Header, resolveWireCasing(k), v)
		}
		setHeaderRaw(req.Header, "x-stainless-helper-method", "stream")
		setHeaderRaw(req.Header, "x-client-request-id", uuid.NewString())
		sessionID := target.claudeSessionID
		if sessionID == "" {
			if uid := gjson.GetBytes(bodyBytes, "metadata.user_id").String(); uid != "" {
				if parsed := ParseMetadataUserID(uid); parsed != nil {
					sessionID = parsed.SessionID
				}
			}
		}
		if sessionID == "" {
			sessionID = uuid.NewString()
		}
		setHeaderRaw(req.Header, "X-Claude-Code-Session-Id", sessionID)
		setHeaderRaw(req.Header, "anthropic-beta", mergeAnthropicBetaDropping(claude.FullClaudeCodeMimicryBetas(), "", defaultDroppedBetasSet))
		target.credentialAccount.ApplyHeaderOverrides(req.Context(), req.Header)
		return nil

	case dubiasTransportMultiProtocolAPIKey:
		req.Header.Set("Accept", "text/event-stream")
		if target.protocol == dubias.APIMessages {
			req.Header.Set("anthropic-version", "2023-06-01")
			for k, v := range claude.DefaultHeaders() {
				req.Header.Set(k, v)
			}
			req.Header.Set("anthropic-beta", claude.APIKeyBetaHeader)
			setAnthropicAPIKeyAuthHeader(req.Header, target.credentialAccount, target.authToken, target.rawBaseURL)
			applyOpenCodeUpstreamUserAgent(target.credentialAccount, target.apiURL, req.Header)
			target.credentialAccount.ApplyHeaderOverrides(req.Context(), req.Header)
			return nil
		}
		*req = *req.WithContext(WithHTTPUpstreamProfile(req.Context(), HTTPUpstreamProfileOpenAI))
		applyOpenAICodexProbeHeaders(req.Header)
		req.Header.Set("Authorization", "Bearer "+target.authToken)
		applyOpenCodeUpstreamUserAgent(target.credentialAccount, target.apiURL, req.Header)
		target.credentialAccount.ApplyHeaderOverrides(req.Context(), req.Header)
		return nil

	default:
		req.Header.Set("Accept", "text/event-stream")
		if target.protocol == dubias.APIMessages {
			req.Header.Set("anthropic-version", "2023-06-01")
			for k, v := range claude.DefaultHeaders() {
				req.Header.Set(k, v)
			}
			req.Header.Set("anthropic-beta", claude.APIKeyBetaHeader)
			baseForAuth := target.rawBaseURL
			if baseForAuth == "" {
				baseForAuth = target.credentialAccount.GetBaseURL()
			}
			setAnthropicAPIKeyAuthHeader(req.Header, target.credentialAccount, target.authToken, baseForAuth)
			target.credentialAccount.ApplyHeaderOverrides(req.Context(), req.Header)
			return nil
		}
		*req = *req.WithContext(WithHTTPUpstreamProfile(req.Context(), HTTPUpstreamProfileOpenAI))
		applyOpenAICodexProbeHeaders(req.Header)
		req.Header.Set("Authorization", "Bearer "+target.authToken)
		target.credentialAccount.ApplyHeaderOverrides(req.Context(), req.Header)
		return nil
	}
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
		if root.Get("response.error").Exists() && root.Get("response.error").Type != gjson.Null {
			msg := strings.TrimSpace(root.Get("response.error.message").String())
			if msg == "" {
				msg = "upstream SSE stream returned a response error"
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
		case dubias.APIGemini:
			if chunk := extractGeminiPartsText(root); chunk != "" {
				_, _ = textBuf.WriteString(chunk)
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
	case dubias.APIGemini:
		out.text = extractGeminiPartsText(root)
	}
}

func extractGeminiPartsText(root gjson.Result) string {
	parts := root.Get("response.candidates.0.content.parts")
	if !parts.Exists() || !parts.IsArray() {
		parts = root.Get("candidates.0.content.parts")
	}
	if !parts.Exists() || !parts.IsArray() {
		return ""
	}
	var b strings.Builder
	parts.ForEach(func(_, part gjson.Result) bool {
		// Skip thinking/reasoning parts emitted by Gemini 2.5/3 thinking models.
		if part.Get("thought").Bool() {
			return true
		}
		if t := part.Get("text").String(); t != "" {
			_, _ = b.WriteString(t)
		}
		return true
	})
	return b.String()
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
	if m := strings.TrimSpace(firstNonEmptyGJSON(root, "response.modelVersion", "modelVersion", "response.model", "message.model", "model")); m != "" {
		out.responseModel = m
	}
	if id := strings.TrimSpace(firstNonEmptyGJSON(root, "response.responseId", "responseId", "response.id", "message.id", "id")); id != "" {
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
	case dubias.APIGemini:
		for _, path := range []string{"response.usageMetadata.promptTokenCount", "usageMetadata.promptTokenCount"} {
			if u := root.Get(path); u.Exists() && u.Type == gjson.Number {
				out.inputTokens = int(u.Int())
				out.hasInputTokens = true
				break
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
