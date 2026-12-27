package service

import (
	"context"
	"crypto/subtle"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"strings"
	"sync"
	"time"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
)

type openAIOAuthAccountIDContextKey struct{}

// WithOpenAIOAuthAccountID attaches an OpenAI account ID to ctx so the
// repository OAuth client can isolate its req.Client connection pool and TLS
// session cache per account.
func WithOpenAIOAuthAccountID(ctx context.Context, accountID int64) context.Context {
	if ctx == nil || accountID <= 0 {
		return ctx
	}
	return context.WithValue(ctx, openAIOAuthAccountIDContextKey{}, accountID)
}

// OpenAIOAuthAccountIDFromContext extracts the OpenAI account ID attached by
// WithOpenAIOAuthAccountID, returning 0 when absent.
func OpenAIOAuthAccountIDFromContext(ctx context.Context) int64 {
	if ctx == nil {
		return 0
	}
	id, _ := ctx.Value(openAIOAuthAccountIDContextKey{}).(int64)
	if id <= 0 {
		return 0
	}
	return id
}

// OpenAIOAuthService handles OpenAI OAuth authentication flows
type OpenAIOAuthService struct {
	siwcTokenRequest               siwcTokenRequest
	siwcRefreshAPI                 *OAuthRefreshAPI
	sessionStore                   *openai.SessionStore
	proxyRepo                      ProxyRepository
	oauthClient                    OpenAIOAuthClient
	privacyClientFactory           PrivacyClientFactory        // 用于调用 chatgpt.com/backend-api（Firefox 伪装）
	privacyAccountClientFactory    PrivacyAccountClientFactory // 按账号隔离的 Firefox 伪装客户端工厂
	subscriptionRefreshMu          sync.Mutex                  // 保护 subscriptionRefreshNextAllowed 的原子占位与释放
	subscriptionRefreshNextAllowed map[int64]time.Time         // 下次允许自动补查订阅的时间（含随机冷却抖动）
	subscriptionLookupDelay        func(context.Context) error // 可注入的调用间隔随机延迟（默认 1~3s）
}

const (
	openAISubscriptionExpiryRefreshWindow         = 24 * time.Hour
	openAISubscriptionExpiryRefreshWindowJitter   = 0.25 // 18h ~ 30h
	openAISubscriptionExpiryRefreshCooldown       = 24 * time.Hour
	openAISubscriptionExpiryRefreshCooldownJitter = 0.17 // ~20h ~ 28h
	openAISubscriptionLookupDelayMin              = 1 * time.Second
	openAISubscriptionLookupDelayMax              = 3 * time.Second
)

func defaultOpenAISubscriptionLookupDelay(ctx context.Context) error {
	span := openAISubscriptionLookupDelayMax - openAISubscriptionLookupDelayMin
	wait := openAISubscriptionLookupDelayMin
	if span > 0 {
		wait += time.Duration(rand.Int64N(int64(span) + 1))
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// NewOpenAIOAuthService creates a new OpenAI OAuth service
func NewOpenAIOAuthService(proxyRepo ProxyRepository, oauthClient OpenAIOAuthClient) *OpenAIOAuthService {
	return &OpenAIOAuthService{
		sessionStore:     openai.NewSessionStore(),
		siwcTokenRequest: openai.SIWCTokenRequest,
		proxyRepo:        proxyRepo,
		oauthClient:      oauthClient,
	}
}

// SetPrivacyClientFactory 注入浏览器指纹伪装客户端工厂，
// 用于调用 chatgpt.com/backend-api 获取账号信息（plan_type 等）。
func (s *OpenAIOAuthService) SetPrivacyClientFactory(factory PrivacyClientFactory) {
	s.privacyClientFactory = factory
}

// SetPrivacyAccountClientFactory 注入按账号隔离的浏览器指纹伪装客户端工厂。
func (s *OpenAIOAuthService) SetPrivacyAccountClientFactory(factory PrivacyAccountClientFactory) {
	s.privacyAccountClientFactory = factory
}

// OpenAIAuthURLResult contains the authorization URL and session info
type OpenAIAuthURLResult struct {
	AuthURL   string `json:"auth_url"`
	SessionID string `json:"session_id"`
}

// GenerateAuthURL generates an OpenAI OAuth authorization URL
func (s *OpenAIOAuthService) GenerateAuthURL(ctx context.Context, proxyID *int64, redirectURI, platform string, oauthClient ...string) (*OpenAIAuthURLResult, error) {
	// Get proxy URL if specified
	var proxyURL string
	if proxyID != nil {
		proxy, err := s.proxyRepo.GetByID(ctx, *proxyID)
		if err != nil || proxy == nil {
			return nil, infraerrors.Newf(http.StatusBadRequest, "OPENAI_OAUTH_PROXY_NOT_FOUND", "proxy not found: %v", err)
		}
		proxyURL = proxy.URL()
	}
	return s.GenerateAuthURLWithProxyURL(ctx, proxyURL, redirectURI, platform, oauthClient...)
}

// GenerateAuthURLWithProxyURL creates a session with an already resolved egress URL.
func (s *OpenAIOAuthService) GenerateAuthURLWithProxyURL(ctx context.Context, proxyURL, redirectURI, platform string, oauthClient ...string) (*OpenAIAuthURLResult, error) {
	profile := "codex"
	if len(oauthClient) > 0 && strings.TrimSpace(oauthClient[0]) != "" {
		profile = strings.TrimSpace(oauthClient[0])
	}
	if profile != "codex" && profile != "excel" {
		return nil, infraerrors.New(http.StatusBadRequest, "OPENAI_OAUTH_INVALID_CLIENT", "unsupported OAuth client")
	}
	if profile == "excel" && redirectURI != "" && redirectURI != openai.ExcelRedirectURI {
		return nil, infraerrors.New(http.StatusBadRequest, "OPENAI_OAUTH_INVALID_REDIRECT", "Excel OAuth requires the official callback URI")
	}

	// Generate PKCE values
	state, err := openai.GenerateState()
	if err != nil {
		return nil, infraerrors.Newf(http.StatusInternalServerError, "OPENAI_OAUTH_STATE_FAILED", "failed to generate state: %v", err)
	}

	codeVerifier, err := openai.GenerateCodeVerifier()
	if err != nil {
		return nil, infraerrors.Newf(http.StatusInternalServerError, "OPENAI_OAUTH_VERIFIER_FAILED", "failed to generate code verifier: %v", err)
	}

	codeChallenge := openai.GenerateCodeChallenge(codeVerifier)

	// Generate session ID
	sessionID, err := openai.GenerateSessionID()
	if err != nil {
		return nil, infraerrors.Newf(http.StatusInternalServerError, "OPENAI_OAUTH_SESSION_FAILED", "failed to generate session ID: %v", err)
	}

	// Use default redirect URI if not specified
	if redirectURI == "" {
		redirectURI = openai.DefaultRedirectURI
	}
	normalizedPlatform := normalizeOpenAIOAuthPlatform(platform)
	clientID, _ := openai.OAuthClientConfigByPlatform(normalizedPlatform)
	if profile == "excel" {
		clientID = openai.ExcelClientID
		redirectURI = openai.ExcelRedirectURI
		state = "bps." + state + ".PC"
	}

	// Store session
	session := &openai.OAuthSession{
		State:        state,
		CodeVerifier: codeVerifier,
		ClientID:     clientID,
		RedirectURI:  redirectURI,
		ProxyURL:     strings.TrimSpace(proxyURL),
		CreatedAt:    time.Now(),
	}
	s.sessionStore.Set(sessionID, session)

	// Build authorization URL
	authURL := openai.BuildAuthorizationURLForPlatform(state, codeChallenge, redirectURI, normalizedPlatform)
	if profile == "excel" {
		authURL = openai.BuildExcelAuthorizationURL(state, codeChallenge)
	}

	return &OpenAIAuthURLResult{
		AuthURL:   authURL,
		SessionID: sessionID,
	}, nil
}

// OpenAIExchangeCodeInput represents the input for code exchange
type OpenAIExchangeCodeInput struct {
	OwnerID     int64
	ClientID    string
	SessionID   string
	Code        string
	State       string
	RedirectURI string
	ProxyID     *int64
}

// OpenAITokenInfo represents the token information for OpenAI
type OpenAITokenInfo struct {
	OAuthClient           string `json:"oauth_client,omitempty"`
	SIWCGrant             string `json:"siwc_grant,omitempty"`
	siwcCredentials       map[string]any
	AccessToken           string `json:"access_token"`
	RefreshToken          string `json:"refresh_token"`
	IDToken               string `json:"id_token,omitempty"`
	ExpiresIn             int64  `json:"expires_in"`
	ExpiresAt             int64  `json:"expires_at"`
	ClientID              string `json:"client_id,omitempty"`
	AuthMode              string `json:"auth_mode,omitempty"`
	Email                 string `json:"email,omitempty"`
	ChatGPTAccountID      string `json:"chatgpt_account_id,omitempty"`
	ChatGPTUserID         string `json:"chatgpt_user_id,omitempty"`
	ChatGPTAccountFedRAMP bool   `json:"chatgpt_account_is_fedramp,omitempty"`
	OrganizationID        string `json:"organization_id,omitempty"`
	PlanType              string `json:"plan_type,omitempty"`
	SubscriptionExpiresAt string `json:"subscription_expires_at,omitempty"`
	PrivacyMode           string `json:"privacy_mode,omitempty"`
}

// ExchangeCode exchanges authorization code for tokens
func (s *OpenAIOAuthService) ExchangeCode(ctx context.Context, input *OpenAIExchangeCodeInput) (*OpenAITokenInfo, error) {
	// Get session
	session, ok := s.sessionStore.Get(input.SessionID)
	if !ok {
		return nil, infraerrors.New(http.StatusBadRequest, "OPENAI_OAUTH_SESSION_NOT_FOUND", "session not found or expired")
	}
	if input.State == "" {
		return nil, infraerrors.New(http.StatusBadRequest, "OPENAI_OAUTH_STATE_REQUIRED", "oauth state is required")
	}
	if subtle.ConstantTimeCompare([]byte(input.State), []byte(session.State)) != 1 {
		return nil, infraerrors.New(http.StatusBadRequest, "OPENAI_OAUTH_INVALID_STATE", "invalid oauth state")
	}

	if session.SIWC != nil {
		return s.exchangeSIWC(ctx, input, session)
	}

	// Get proxy URL: prefer input.ProxyID, fallback to session.ProxyURL
	proxyURL := session.ProxyURL
	if input.ProxyID != nil {
		proxy, err := s.proxyRepo.GetByID(ctx, *input.ProxyID)
		if err != nil || proxy == nil {
			return nil, infraerrors.Newf(http.StatusBadRequest, "OPENAI_OAUTH_PROXY_NOT_FOUND", "proxy not found: %v", err)
		}
		proxyURL = proxy.URL()
	}

	// Use redirect URI from session or input
	redirectURI := session.RedirectURI
	if input.RedirectURI != "" {
		if session.ClientID == openai.ExcelClientID && input.RedirectURI != session.RedirectURI {
			return nil, infraerrors.New(http.StatusBadRequest, "OPENAI_OAUTH_INVALID_REDIRECT", "callback URI does not match the OAuth session")
		}
		redirectURI = input.RedirectURI
	}
	clientID := strings.TrimSpace(session.ClientID)
	if clientID == "" {
		clientID = openai.ClientID
	}

	// Exchange code for token
	tokenResp, err := s.oauthClient.ExchangeCode(ctx, input.Code, session.CodeVerifier, redirectURI, proxyURL, clientID)
	if err != nil {
		return nil, err
	}

	// Parse ID token (or fallback to access token claims) to get user info
	var userInfo *openai.UserInfo
	if tokenResp.IDToken != "" {
		claims, parseErr := openai.ParseIDToken(tokenResp.IDToken)
		if parseErr != nil {
			slog.Warn("openai_oauth_id_token_parse_failed", "error", parseErr)
		} else {
			userInfo = claims.GetUserInfo()
		}
	}
	if userInfo == nil && tokenResp.AccessToken != "" {
		if atClaims, parseErr := openai.DecodeIDToken(tokenResp.AccessToken); parseErr == nil {
			userInfo = atClaims.GetUserInfo()
		}
	}

	// Delete session after successful exchange
	s.sessionStore.Delete(input.SessionID)

	tokenInfo := &OpenAITokenInfo{
		AccessToken:  tokenResp.AccessToken,
		RefreshToken: tokenResp.RefreshToken,
		IDToken:      tokenResp.IDToken,
		ExpiresIn:    int64(tokenResp.ExpiresIn),
		ExpiresAt:    time.Now().Unix() + int64(tokenResp.ExpiresIn),
		ClientID:     clientID,
	}
	if clientID == openai.ExcelClientID {
		tokenInfo.OAuthClient = "excel"
	}

	if userInfo != nil {
		tokenInfo.Email = userInfo.Email
		tokenInfo.ChatGPTAccountID = userInfo.ChatGPTAccountID
		tokenInfo.ChatGPTUserID = userInfo.ChatGPTUserID
		tokenInfo.OrganizationID = userInfo.OrganizationID
		tokenInfo.PlanType = userInfo.PlanType
	}

	s.enrichTokenInfo(ctx, tokenInfo, proxyURL)

	return tokenInfo, nil
}

// RefreshToken refreshes an OpenAI OAuth token
func (s *OpenAIOAuthService) RefreshToken(ctx context.Context, refreshToken string, proxyURL string) (*OpenAITokenInfo, error) {
	return s.RefreshTokenWithClientID(ctx, refreshToken, proxyURL, "")
}

// RefreshTokenWithClientID refreshes an OpenAI OAuth token with optional client_id.
func (s *OpenAIOAuthService) RefreshTokenWithClientID(ctx context.Context, refreshToken string, proxyURL string, clientID string) (*OpenAITokenInfo, error) {
	tokenResp, err := s.oauthClient.RefreshTokenWithClientID(ctx, refreshToken, proxyURL, clientID)
	if err != nil {
		return nil, err
	}

	// Parse ID token to get user info
	var userInfo *openai.UserInfo
	if tokenResp.IDToken != "" {
		claims, parseErr := openai.ParseIDToken(tokenResp.IDToken)
		if parseErr != nil {
			slog.Warn("openai_oauth_id_token_parse_failed", "error", parseErr)
		} else {
			userInfo = claims.GetUserInfo()
		}
	}

	effectiveRefreshToken := strings.TrimSpace(tokenResp.RefreshToken)
	if effectiveRefreshToken == "" {
		effectiveRefreshToken = refreshToken
	}
	tokenInfo := &OpenAITokenInfo{
		AccessToken:  tokenResp.AccessToken,
		RefreshToken: effectiveRefreshToken,
		IDToken:      tokenResp.IDToken,
		ExpiresIn:    int64(tokenResp.ExpiresIn),
		ExpiresAt:    time.Now().Unix() + int64(tokenResp.ExpiresIn),
	}
	if trimmed := strings.TrimSpace(clientID); trimmed != "" {
		tokenInfo.ClientID = trimmed
		if trimmed == openai.ExcelClientID {
			tokenInfo.OAuthClient = "excel"
		}
	}

	if userInfo != nil {
		tokenInfo.Email = userInfo.Email
		tokenInfo.ChatGPTAccountID = userInfo.ChatGPTAccountID
		tokenInfo.ChatGPTUserID = userInfo.ChatGPTUserID
		tokenInfo.OrganizationID = userInfo.OrganizationID
		tokenInfo.PlanType = userInfo.PlanType
	}

	// Do not trigger Firefox-impersonated ChatGPT web calls (accounts/check,
	// subscriptions, account_user_setting) on routine rustls token refreshes;
	// enrichment stays on initial OAuth ExchangeCode / RT import onboarding.
	return tokenInfo, nil
}

// ImportRefreshTokenWithClientID exchanges a refresh token during initial
// operator RT import and enriches subscription/privacy metadata once.
func (s *OpenAIOAuthService) ImportRefreshTokenWithClientID(ctx context.Context, refreshToken, proxyURL, clientID string) (*OpenAITokenInfo, error) {
	tokenInfo, err := s.RefreshTokenWithClientID(ctx, refreshToken, proxyURL, clientID)
	if err != nil {
		return nil, err
	}
	s.enrichTokenInfo(ctx, tokenInfo, proxyURL)
	return tokenInfo, nil
}

// enrichTokenInfo 通过 ChatGPT backend-api 补全 tokenInfo 并设置隐私（best-effort）。
// 从 accounts/check 获取最新 plan_type、subscription_expires_at、email，
// 然后尝试关闭训练数据共享。仅在首次 OAuth 换码或显式补齐缺失元数据时调用。
func (s *OpenAIOAuthService) enrichTokenInfo(ctx context.Context, tokenInfo *OpenAITokenInfo, proxyURL string, accountID ...int64) {
	s.enrichTokenInfoWithOptions(ctx, tokenInfo, proxyURL, true, accountID...)
}

func (s *OpenAIOAuthService) enrichTokenInfoWithOptions(ctx context.Context, tokenInfo *OpenAITokenInfo, proxyURL string, includePrivacyDisable bool, accountID ...int64) {
	var acctID int64
	if len(accountID) > 0 && accountID[0] > 0 {
		acctID = accountID[0]
	}
	clientFactory := bindPrivacyAccountClientFactory(s.privacyAccountClientFactory, s.privacyClientFactory, acctID)
	if tokenInfo.AccessToken == "" || clientFactory == nil {
		return
	}

	// 从 access_token JWT 中提取 orgID（poid），用于匹配正确的账号
	orgID := tokenInfo.OrganizationID
	if orgID == "" {
		if atClaims, err := openai.DecodeIDToken(tokenInfo.AccessToken); err == nil && atClaims.OpenAIAuth != nil {
			orgID = atClaims.OpenAIAuth.POID
		}
	}
	// accounts/check 命中的记录不属于个人账号时，必须改用个人订阅端点拿到期时间，
	// 否则会把 workspace 权益的 expires_at 当成个人订阅到期日展示。
	forcePersonalSubscriptionLookup := false
	if info := fetchChatGPTAccountInfo(ctx, clientFactory, tokenInfo.AccessToken, proxyURL, orgID); info != nil {
		// chatgpt_plan_type from the ID token is the canonical personal-plan value.
		// accounts/check is a multi-account/workspace endpoint; inactive team or
		// business workspaces can otherwise overwrite Pro/Free with internal
		// workspace billing plan names such as self_serve_business_usage_based.
		appliedAccountInfoPlanType := shouldApplyChatGPTAccountInfoPlanType(tokenInfo.PlanType, info.PlanType)
		if appliedAccountInfoPlanType {
			tokenInfo.PlanType = info.PlanType
		}
		// plan_type 与 subscription_expires_at 必须描述同一份订阅。套餐取自
		// accounts/check 时，到期时间跟着取同一条记录；套餐保留了 JWT 里的个人值时，
		// 只有该记录确实就是个人账号才能用它的 entitlement.expires_at——poid 指向的
		// 默认 Personal workspace 与 chatgpt_account_id 可以是两个不同的标识，
		// 混用会显示成「个人 Pro + workspace 到期时间」。
		if info.SubscriptionExpiresAt != "" {
			if appliedAccountInfoPlanType || chatGPTAccountInfoBelongsToTokenAccount(tokenInfo, info) {
				tokenInfo.SubscriptionExpiresAt = info.SubscriptionExpiresAt
			} else {
				forcePersonalSubscriptionLookup = true
			}
		}
		if tokenInfo.Email == "" && info.Email != "" {
			tokenInfo.Email = info.Email
		}
	}
	if forcePersonalSubscriptionLookup || strings.TrimSpace(tokenInfo.SubscriptionExpiresAt) == "" {
		if expiresAt := fetchChatGPTSubscriptionExpiresAt(ctx, clientFactory, tokenInfo.AccessToken, proxyURL, resolveChatGPTSubscriptionAccountID(tokenInfo, orgID)); expiresAt != "" {
			tokenInfo.SubscriptionExpiresAt = expiresAt
		}
	}

	if includePrivacyDisable {
		// 尝试设置隐私（关闭训练数据共享），best-effort
		tokenInfo.PrivacyMode = disableOpenAITraining(ctx, clientFactory, tokenInfo.AccessToken, proxyURL)
	}
}

func (s *OpenAIOAuthService) nextSubscriptionRefreshCooldownDeadline(now time.Time) time.Time {
	return now.Add(jitteredInterval(openAISubscriptionExpiryRefreshCooldown, openAISubscriptionExpiryRefreshCooldownJitter))
}

func (s *OpenAIOAuthService) tryClaimSubscriptionRefreshCooldown(accountID int64, now time.Time) (time.Time, bool) {
	if accountID <= 0 {
		return time.Time{}, true
	}
	s.subscriptionRefreshMu.Lock()
	defer s.subscriptionRefreshMu.Unlock()
	if s.subscriptionRefreshNextAllowed == nil {
		s.subscriptionRefreshNextAllowed = make(map[int64]time.Time)
	}
	if nextAllowed, ok := s.subscriptionRefreshNextAllowed[accountID]; ok && now.Before(nextAllowed) {
		return time.Time{}, false
	}
	deadline := s.nextSubscriptionRefreshCooldownDeadline(now)
	s.subscriptionRefreshNextAllowed[accountID] = deadline
	return deadline, true
}

func (s *OpenAIOAuthService) releaseSubscriptionRefreshCooldown(accountID int64, claimedDeadline time.Time) {
	if accountID <= 0 || claimedDeadline.IsZero() {
		return
	}
	s.subscriptionRefreshMu.Lock()
	defer s.subscriptionRefreshMu.Unlock()
	if current, ok := s.subscriptionRefreshNextAllowed[accountID]; ok && current.Equal(claimedDeadline) {
		delete(s.subscriptionRefreshNextAllowed, accountID)
	}
}

func (s *OpenAIOAuthService) setSubscriptionRefreshCooldown(accountID int64, deadline time.Time) {
	if accountID <= 0 {
		return
	}
	s.subscriptionRefreshMu.Lock()
	defer s.subscriptionRefreshMu.Unlock()
	if s.subscriptionRefreshNextAllowed == nil {
		s.subscriptionRefreshNextAllowed = make(map[int64]time.Time)
	}
	s.subscriptionRefreshNextAllowed[accountID] = deadline
}

func (s *OpenAIOAuthService) waitSubscriptionLookupDelay(ctx context.Context) error {
	if s != nil && s.subscriptionLookupDelay != nil {
		return s.subscriptionLookupDelay(ctx)
	}
	return defaultOpenAISubscriptionLookupDelay(ctx)
}

// refreshSubscriptionExpiryIfNearOrPast refreshes subscription_expires_at on a
// routine token refresh ONLY when the recorded expiry is within a jittered
// 18h~30h window or already past (monthly auto-renewal window), throttled with
// an atomic jittered ~20h~28h per-account cooldown, separated from the preceding
// oauth/token refresh by a 1~3s random delay, and without re-calling
// disableOpenAITraining.
func (s *OpenAIOAuthService) refreshSubscriptionExpiryIfNearOrPast(ctx context.Context, account *Account, tokenInfo *OpenAITokenInfo, proxyURL string) {
	if s == nil || account == nil || account.ID <= 0 || tokenInfo == nil || account.IsOpenAIPersonalAccessToken() {
		return
	}
	rawExpiry := strings.TrimSpace(account.GetCredential("subscription_expires_at"))
	if rawExpiry == "" {
		return
	}
	expiresAt, err := time.Parse(time.RFC3339, rawExpiry)
	if err != nil {
		return
	}
	now := time.Now().UTC()
	window := jitteredInterval(openAISubscriptionExpiryRefreshWindow, openAISubscriptionExpiryRefreshWindowJitter)
	if now.Before(expiresAt.Add(-window)) {
		return
	}
	claimedDeadline, claimed := s.tryClaimSubscriptionRefreshCooldown(account.ID, now)
	if !claimed {
		return
	}
	if err := s.waitSubscriptionLookupDelay(ctx); err != nil {
		s.releaseSubscriptionRefreshCooldown(account.ID, claimedDeadline)
		return
	}
	prevExpiry := tokenInfo.SubscriptionExpiresAt
	tokenInfo.SubscriptionExpiresAt = ""
	s.enrichTokenInfoWithOptions(ctx, tokenInfo, proxyURL, false, account.ID)
	if strings.TrimSpace(tokenInfo.SubscriptionExpiresAt) == "" {
		tokenInfo.SubscriptionExpiresAt = prevExpiry
	}
}

func shouldApplyChatGPTAccountInfoPlanType(current, candidate string) bool {
	return strings.TrimSpace(candidate) != "" && strings.TrimSpace(current) == ""
}

// chatGPTAccountInfoBelongsToTokenAccount 判断 accounts/check 命中的那条记录是不是
// token 自己的个人 ChatGPT 账号。两侧任一缺 ID 时无法区分，返回 true 保持既有行为。
func chatGPTAccountInfoBelongsToTokenAccount(tokenInfo *OpenAITokenInfo, info *ChatGPTAccountInfo) bool {
	personalID := strings.TrimSpace(tokenInfo.ChatGPTAccountID)
	sourceID := strings.TrimSpace(info.AccountID)
	if personalID == "" || sourceID == "" {
		return true
	}
	return strings.EqualFold(personalID, sourceID)
}

func resolveChatGPTSubscriptionAccountID(tokenInfo *OpenAITokenInfo, orgID string) string {
	for _, candidate := range []string{
		tokenInfo.ChatGPTAccountID,
		tokenInfo.OrganizationID,
		orgID,
	} {
		if trimmed := strings.TrimSpace(candidate); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func (s *OpenAIOAuthService) refreshAccountTokenCore(ctx context.Context, account *Account) (tokenInfo *OpenAITokenInfo, proxyURL string, usedNoRT bool, err error) {
	if account.Platform != PlatformOpenAI {
		return nil, "", false, infraerrors.New(http.StatusBadRequest, "OPENAI_OAUTH_INVALID_ACCOUNT", "account is not an OpenAI account")
	}
	if account.Type != AccountTypeOAuth {
		return nil, "", false, infraerrors.New(http.StatusBadRequest, "OPENAI_OAUTH_INVALID_ACCOUNT_TYPE", "account is not an OAuth account")
	}

	if account.ProxyID != nil {
		proxyURL = ResolveProxyIDURLFailClosed(ctx, s.proxyRepo, account.ID, account.ProxyID)
	}

	if account.IsOpenAISIWC() {
		info, siwcErr := s.refreshSIWC(ctx, account, proxyURL)
		return info, proxyURL, false, siwcErr
	}

	accessToken := account.GetCredential("access_token")
	if account.IsOpenAIPersonalAccessToken() {
		if accessToken == "" {
			return nil, proxyURL, false, infraerrors.New(http.StatusBadRequest, "OPENAI_CODEX_PAT_REQUIRED", "access token is required")
		}
		info, patErr := s.ValidateCodexPersonalAccessToken(ctx, accessToken, proxyURL)
		return info, proxyURL, false, patErr
	}

	if account.ID > 0 {
		ctx = WithOpenAIOAuthAccountID(ctx, account.ID)
	}

	refreshToken := account.GetCredential("refresh_token")
	if refreshToken == "" {
		if accessToken != "" {
			info := &OpenAITokenInfo{
				AccessToken:           accessToken,
				RefreshToken:          "",
				IDToken:               account.GetCredential("id_token"),
				ClientID:              account.GetCredential("client_id"),
				Email:                 account.GetCredential("email"),
				ChatGPTAccountID:      account.GetCredential("chatgpt_account_id"),
				ChatGPTUserID:         account.GetCredential("chatgpt_user_id"),
				OrganizationID:        account.GetCredential("organization_id"),
				PlanType:              account.GetCredential("plan_type"),
				SubscriptionExpiresAt: account.GetCredential("subscription_expires_at"),
			}
			if expiresAt := account.GetCredentialAsTime("expires_at"); expiresAt != nil {
				info.ExpiresAt = expiresAt.Unix()
				info.ExpiresIn = int64(time.Until(*expiresAt).Seconds())
			}
			return info, proxyURL, true, nil
		}
		return nil, proxyURL, false, infraerrors.New(http.StatusBadRequest, "OPENAI_OAUTH_NO_REFRESH_TOKEN", "no refresh token available")
	}

	clientID := account.GetCredential("client_id")
	info, refreshErr := s.RefreshTokenWithClientID(ctx, refreshToken, proxyURL, clientID)
	return info, proxyURL, false, refreshErr
}

// RefreshAccountToken refreshes token for an OpenAI OAuth account (routine
// background scheduler / sync update path). Routine refreshes skip Firefox
// enrichment unless the recorded subscription_expires_at is within 24h or past.
func (s *OpenAIOAuthService) RefreshAccountToken(ctx context.Context, account *Account) (*OpenAITokenInfo, error) {
	tokenInfo, proxyURL, usedNoRT, err := s.refreshAccountTokenCore(ctx, account)
	if err != nil {
		return nil, err
	}
	if tokenInfo == nil || account == nil || account.IsOpenAIPersonalAccessToken() || account.IsOpenAISIWC() {
		return tokenInfo, nil
	}
	if usedNoRT && (strings.TrimSpace(tokenInfo.PlanType) == "" || strings.TrimSpace(tokenInfo.SubscriptionExpiresAt) == "") {
		if _, claimed := s.tryClaimSubscriptionRefreshCooldown(account.ID, time.Now().UTC()); claimed {
			s.enrichTokenInfoWithOptions(ctx, tokenInfo, proxyURL, false, account.ID)
		}
		return tokenInfo, nil
	}
	s.refreshSubscriptionExpiryIfNearOrPast(ctx, account, tokenInfo, proxyURL)
	return tokenInfo, nil
}

// ManualRefreshAccountToken handles explicit admin "Refresh Credentials" clicks:
// refreshes the OAuth token and forcibly refreshes subscription_expires_at
// (bypassing the 24h expiry window/cooldown, without re-toggling privacy).
func (s *OpenAIOAuthService) ManualRefreshAccountToken(ctx context.Context, account *Account) (*OpenAITokenInfo, error) {
	tokenInfo, proxyURL, _, err := s.refreshAccountTokenCore(ctx, account)
	if err != nil {
		return nil, err
	}
	if tokenInfo == nil || account == nil || account.IsOpenAIPersonalAccessToken() || account.IsOpenAISIWC() {
		return tokenInfo, nil
	}
	prevExpiry := tokenInfo.SubscriptionExpiresAt
	tokenInfo.SubscriptionExpiresAt = ""
	s.setSubscriptionRefreshCooldown(account.ID, s.nextSubscriptionRefreshCooldownDeadline(time.Now().UTC()))
	s.enrichTokenInfoWithOptions(ctx, tokenInfo, proxyURL, false, account.ID)
	if strings.TrimSpace(tokenInfo.SubscriptionExpiresAt) == "" {
		tokenInfo.SubscriptionExpiresAt = prevExpiry
	}
	return tokenInfo, nil
}

// ImportAccountToken refreshes a newly imported OpenAI OAuth account (such as
// CRS initial sync) and enriches missing subscription/privacy metadata once.
func (s *OpenAIOAuthService) ImportAccountToken(ctx context.Context, account *Account) (*OpenAITokenInfo, error) {
	tokenInfo, proxyURL, _, err := s.refreshAccountTokenCore(ctx, account)
	if err != nil {
		return nil, err
	}
	if tokenInfo == nil || account == nil || account.IsOpenAIPersonalAccessToken() || account.IsOpenAISIWC() {
		return tokenInfo, nil
	}
	if strings.TrimSpace(tokenInfo.PlanType) == "" || strings.TrimSpace(tokenInfo.SubscriptionExpiresAt) == "" {
		s.enrichTokenInfo(ctx, tokenInfo, proxyURL, account.ID)
	}
	return tokenInfo, nil
}

// resolveOpenAIAccountProxyURL resolves the outbound proxy URL for an OpenAI
// account, failing closed when a bound proxy cannot be loaded.
func resolveOpenAIAccountProxyURL(ctx context.Context, repo ProxyRepository, account *Account) (string, error) {
	if account == nil || account.ProxyID == nil {
		return "", nil
	}
	if account.Proxy != nil && (account.Proxy.ID == 0 || account.Proxy.ID == *account.ProxyID) {
		if u := strings.TrimSpace(account.Proxy.URL()); u != "" && strings.TrimSpace(account.Proxy.Host) != "" {
			return u, nil
		}
	}
	if repo == nil {
		return "", infraerrors.New(http.StatusBadRequest, "OPENAI_OAUTH_PROXY_NOT_FOUND", "proxy repository unavailable")
	}
	proxy, err := repo.GetByID(ctx, *account.ProxyID)
	if err != nil || proxy == nil || (proxy.ID != 0 && proxy.ID != *account.ProxyID) || strings.TrimSpace(proxy.Host) == "" {
		return "", infraerrors.Newf(http.StatusBadRequest, "OPENAI_OAUTH_PROXY_NOT_FOUND", "proxy not found: %v", err)
	}
	return strings.TrimSpace(proxy.URL()), nil
}

// BuildAccountCredentials builds credentials map from token info
func (s *OpenAIOAuthService) BuildAccountCredentials(tokenInfo *OpenAITokenInfo) map[string]any {
	creds := map[string]any{
		"access_token": tokenInfo.AccessToken,
	}
	for k, v := range tokenInfo.siwcCredentials {
		creds[k] = v
	}
	if tokenInfo.ExpiresAt > 0 {
		creds["expires_at"] = time.Unix(tokenInfo.ExpiresAt, 0).Format(time.RFC3339)
	}
	// 仅在刷新响应返回了新的 refresh_token 时才更新，防止用空值覆盖已有令牌
	if strings.TrimSpace(tokenInfo.RefreshToken) != "" {
		creds["refresh_token"] = tokenInfo.RefreshToken
	}

	if tokenInfo.IDToken != "" {
		creds["id_token"] = tokenInfo.IDToken
	}
	if tokenInfo.Email != "" {
		creds["email"] = tokenInfo.Email
	}
	if tokenInfo.ChatGPTAccountID != "" {
		creds["chatgpt_account_id"] = tokenInfo.ChatGPTAccountID
	}
	if tokenInfo.ChatGPTUserID != "" {
		creds["chatgpt_user_id"] = tokenInfo.ChatGPTUserID
	}
	if tokenInfo.OrganizationID != "" {
		creds["organization_id"] = tokenInfo.OrganizationID
	}
	if tokenInfo.PlanType != "" {
		creds["plan_type"] = tokenInfo.PlanType
	}
	if tokenInfo.SubscriptionExpiresAt != "" {
		creds["subscription_expires_at"] = tokenInfo.SubscriptionExpiresAt
	}
	if strings.TrimSpace(tokenInfo.ClientID) != "" {
		creds["client_id"] = strings.TrimSpace(tokenInfo.ClientID)
	}
	if tokenInfo.AuthMode == OpenAIAuthModePersonalAccessToken {
		creds[openAIAuthModeCredentialKey] = OpenAIAuthModePersonalAccessToken
		creds[openAIAuthModeLegacyCredentialKey] = "personal_access_token"
		creds["token_type"] = "Bearer"
		creds["chatgpt_account_is_fedramp"] = tokenInfo.ChatGPTAccountFedRAMP
	} else if tokenInfo.ChatGPTAccountFedRAMP {
		creds["chatgpt_account_is_fedramp"] = true
	}

	return NormalizeOpenAIPersonalAccessTokenCredentials(nil, tokenInfo, creds)
}

// Stop stops the session store cleanup goroutine
func (s *OpenAIOAuthService) Stop() {
	s.sessionStore.Stop()
}

func normalizeOpenAIOAuthPlatform(platform string) string {
	return openai.OAuthPlatformOpenAI
}
