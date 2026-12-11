package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/httpclient"
	"github.com/Wei-Shaw/sub2api/internal/pkg/proxyurl"
	gocache "github.com/patrickmn/go-cache"
)

const (
	codexWireTimezoneLookupTimeout  = 10 * time.Second
	codexWireTimezoneRefreshTimeout = 45 * time.Second
	codexWireTimezoneMaxResponseLen = 64 * 1024
)

// codexWireTimezoneLookupURLs are tried in order; the first endpoint returning
// a valid timezone wins. v6.ipinfo.io provides IPv6-only fallback when the exit
// proxy has no IPv4 connectivity to ipinfo.io.
var codexWireTimezoneLookupURLs = []string{
	"https://ipinfo.io/json",
	"https://v6.ipinfo.io/json",
}

// codexWireTimezoneInFlight deduplicates background lookups per account (and
// proxy tag) across concurrent requests for 5 minutes.
var codexWireTimezoneInFlight = gocache.New(5*time.Minute, time.Minute)

// codexWireTimezoneHTTPClientFactory creates a fail-closed HTTP client routed
// through proxyURL. Overridden in unit tests.
var codexWireTimezoneHTTPClientFactory = func(proxyURL string) (*http.Client, error) {
	return httpclient.GetClient(httpclient.Options{
		ProxyURL: proxyURL,
		Timeout:  codexWireTimezoneLookupTimeout,
	})
}

// codexWireExit holds the exit IP metadata returned by a single ipinfo lookup.
type codexWireExit struct {
	ip       string
	timezone string
	city     string
	region   string
	country  string
}

type codexWireLookupStatusError struct {
	statusCode int
}

func (e codexWireLookupStatusError) Error() string {
	return fmt.Sprintf("exit timezone lookup returned %d", e.statusCode)
}

var errCodexWireEmptyTimezone = errors.New("exit timezone lookup returned no timezone")

func (s *OpenAIGatewayService) codexWireTimezoneProxyRepo() ProxyRepository {
	if s == nil {
		return nil
	}
	if s.openAITokenProvider != nil && s.openAITokenProvider.openAIOAuthService != nil && s.openAITokenProvider.openAIOAuthService.proxyRepo != nil {
		return s.openAITokenProvider.openAIOAuthService.proxyRepo
	}
	if s.settingService != nil && s.settingService.proxyRepo != nil {
		return s.settingService.proxyRepo
	}
	return nil
}

func codexWireTimezoneInFlightKey(account *Account) string {
	if account == nil {
		return ""
	}
	prefix := strconv.FormatInt(account.ID, 10)
	tag := codexWireTimezoneProxyTag(account)
	if tag != "" {
		return prefix + "|" + tag
	}
	if account.ProxyID != nil {
		return prefix + "|proxy_id:" + strconv.FormatInt(*account.ProxyID, 10)
	}
	return prefix
}

// maybeRefreshCodexWireTimezone triggers a non-blocking background exit-IP
// timezone and geo lookup for OpenAI OAuth-like accounts when the cached entry
// is missing, stale (24h TTL), or invalidated by a proxy change.
func (s *OpenAIGatewayService) maybeRefreshCodexWireTimezone(ctx context.Context, account *Account) {
	if s == nil || s.accountRepo == nil || account == nil || account.ID <= 0 {
		return
	}
	if !shouldResolveCodexWireTimezone(account, time.Now()) {
		return
	}
	proxyRepo := s.codexWireTimezoneProxyRepo()
	if proxyRepo == nil {
		// In production Wire always injects proxyRepo via openAITokenProvider
		// and settingService. Skipping when proxyRepo is absent avoids spawning
		// external network lookups in isolated unit tests that build minimal
		// OpenAIGatewayService stubs.
		return
	}
	dedupKey := codexWireTimezoneInFlightKey(account)
	if err := codexWireTimezoneInFlight.Add(dedupKey, true, gocache.DefaultExpiration); err != nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	accountID := account.ID
	bgCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), codexWireTimezoneRefreshTimeout)
	go func() {
		defer cancel()
		defer func() { _ = recover() }()
		resolveCodexWireTimezoneOnce(bgCtx, s.accountRepo, proxyRepo, accountID)
	}()
}

// resolveCodexWireTimezoneOnce reloads the account, resolves its bound proxy
// fail-closed, queries ipinfo, and persists the exit timezone and geo fields.
func resolveCodexWireTimezoneOnce(ctx context.Context, accountRepo AccountRepository, proxyRepo ProxyRepository, accountID int64) {
	if accountRepo == nil || accountID <= 0 {
		return
	}
	account, err := accountRepo.GetByID(ctx, accountID)
	if err != nil || account == nil {
		return
	}
	if !codexWireTimezoneEnabled(account) {
		return
	}
	if strings.TrimSpace(account.GetExtraString(codexWireTimezoneExtraKey)) != "" {
		return
	}
	proxyURL, err := resolveCodexWireProxyURL(ctx, proxyRepo, account.ProxyID, account.Proxy)
	if err != nil {
		slog.Warn("codex_wire_timezone_proxy_failed", "account_id", accountID, "error", redactCodexWireProxyError(err, ""))
		return
	}
	proxyTag := codexWireTimezoneProxyTagFor(account.ProxyID, proxyURL)
	now := time.Now()
	if !shouldResolveCodexWireTimezoneForProxyTag(account, proxyTag, now) {
		return
	}
	exit, err := lookupCodexWireTimezone(ctx, proxyURL)
	if err != nil {
		slog.Warn("codex_wire_timezone_lookup_failed", "account_id", accountID, "error", redactCodexWireProxyError(err, proxyURL))
		return
	}
	updates := codexWireTimezoneExtraUpdates(proxyTag, exit, now)
	if updates == nil {
		slog.Warn("codex_wire_timezone_lookup_invalid", "account_id", accountID, "timezone", exit.timezone)
		return
	}
	if err := accountRepo.UpdateExtra(ctx, accountID, updates); err != nil {
		slog.Warn("codex_wire_timezone_persist_failed", "account_id", accountID, "error", err)
		return
	}
	slog.Info("codex_wire_timezone_resolved",
		"account_id", accountID, "timezone", exit.timezone, "exit_ip", exit.ip,
		"city", exit.city, "region", exit.region, "country", exit.country)
}

// forceResolveCodexWireTimezone bypasses the 24h TTL cache, in-flight dedup,
// and manual/off timezone overrides to re-probe the account's exit IP via its
// bound proxy fail-closed and atomically persist the resolved exit metadata.
// Returned client-facing errors never include proxy hostnames, ports, or credentials.
func forceResolveCodexWireTimezone(
	ctx context.Context,
	accountRepo AccountRepository,
	proxyRepo ProxyRepository,
	account *Account,
	now time.Time,
) (codexWireExit, string, map[string]any, error) {
	if accountRepo == nil || account == nil || account.ID <= 0 {
		return codexWireExit{}, "", nil, errors.New("codex wire geo refresh requires valid account and repository")
	}
	proxyURL, err := resolveCodexWireProxyURL(ctx, proxyRepo, account.ProxyID, account.Proxy)
	if err != nil {
		rawHint := ""
		if account.Proxy != nil {
			rawHint = account.Proxy.URL()
		}
		slog.Warn("codex_wire_timezone_force_refresh_proxy_failed",
			"account_id", account.ID, "error", redactCodexWireProxyError(err, rawHint))
		return codexWireExit{}, "", nil, fmt.Errorf("%w: bound proxy is unavailable or invalid", ErrCodexWireGeoRefreshFailed)
	}
	proxyTag := codexWireTimezoneProxyTagFor(account.ProxyID, proxyURL)
	if proxyTag == "" {
		slog.Warn("codex_wire_timezone_force_refresh_proxy_tag_failed", "account_id", account.ID)
		return codexWireExit{}, "", nil, fmt.Errorf("%w: bound proxy configuration is invalid", ErrCodexWireGeoRefreshFailed)
	}
	exit, err := lookupCodexWireTimezone(ctx, proxyURL)
	if err != nil {
		slog.Warn("codex_wire_timezone_force_refresh_lookup_failed",
			"account_id", account.ID, "error", redactCodexWireProxyError(err, proxyURL))
		return codexWireExit{}, "", nil, fmt.Errorf("%w: %s", ErrCodexWireGeoRefreshFailed, safeCodexWireGeoLookupReason(err, account.ProxyID != nil))
	}
	updates := codexWireTimezoneExtraUpdates(proxyTag, exit, now)
	if updates == nil {
		slog.Warn("codex_wire_timezone_force_refresh_invalid_timezone",
			"account_id", account.ID, "timezone", exit.timezone)
		return codexWireExit{}, "", nil, fmt.Errorf("%w: exit IP lookup returned an invalid timezone", ErrCodexWireGeoRefreshFailed)
	}
	if err := accountRepo.UpdateExtra(ctx, account.ID, updates); err != nil {
		slog.Error("codex_wire_timezone_force_refresh_persist_failed",
			"account_id", account.ID, "error", err)
		return codexWireExit{}, "", nil, fmt.Errorf("persist codex wire geo: %w", err)
	}
	slog.Info("codex_wire_timezone_force_refreshed",
		"account_id", account.ID, "timezone", exit.timezone, "exit_ip", exit.ip,
		"city", exit.city, "region", exit.region, "country", exit.country)
	return exit, proxyTag, updates, nil
}

// safeCodexWireGeoLookupReason maps transport/lookup errors to safe user-facing
// reasons without leaking proxy hostnames, ports, IPs, or credentials.
func safeCodexWireGeoLookupReason(err error, hasProxy bool) string {
	if errors.Is(err, context.Canceled) {
		return "exit IP lookup canceled"
	}
	var netErr net.Error
	if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout()) {
		if hasProxy {
			return "exit IP lookup timed out via bound proxy"
		}
		return "exit IP lookup timed out"
	}
	var statusErr codexWireLookupStatusError
	if errors.As(err, &statusErr) {
		return fmt.Sprintf("exit IP lookup returned HTTP %d", statusErr.statusCode)
	}
	if errors.Is(err, errCodexWireEmptyTimezone) {
		return "exit IP lookup returned no timezone"
	}
	if hasProxy {
		return "bound proxy connection or exit IP lookup failed"
	}
	return "exit IP lookup request failed"
}

// resolveCodexWireProxyURL resolves and validates an account's bound proxy URL.
// Fail-closed: if proxyID != nil and the proxy cannot be loaded or its URL is
// empty/invalid, an error is returned and callers MUST NOT dial direct.
func resolveCodexWireProxyURL(ctx context.Context, proxyRepo ProxyRepository, proxyID *int64, preloaded *Proxy) (string, error) {
	if proxyID == nil {
		return "", nil
	}
	var rawURL string
	switch {
	case preloaded != nil && (preloaded.ID == 0 || preloaded.ID == *proxyID):
		rawURL = preloaded.URL()
	case proxyRepo != nil:
		proxy, err := proxyRepo.GetByID(ctx, *proxyID)
		if err != nil {
			return "", fmt.Errorf("load proxy %d: %w", *proxyID, err)
		}
		if proxy == nil {
			return "", fmt.Errorf("proxy %d not found", *proxyID)
		}
		rawURL = proxy.URL()
	default:
		return "", fmt.Errorf("proxy %d unavailable: proxy repository not configured", *proxyID)
	}
	trimmed, _, err := proxyurl.Parse(rawURL)
	if err != nil {
		return "", fmt.Errorf("invalid proxy %d URL: %s", *proxyID, redactCodexWireProxyError(err, rawURL))
	}
	if trimmed == "" {
		return "", fmt.Errorf("proxy %d resolved to empty URL", *proxyID)
	}
	return trimmed, nil
}

// lookupCodexWireTimezone queries ipinfo endpoints in order via proxyURL.
func lookupCodexWireTimezone(ctx context.Context, proxyURL string) (codexWireExit, error) {
	if strings.TrimSpace(proxyURL) != "" {
		trimmed, _, err := proxyurl.Parse(proxyURL)
		if err != nil {
			return codexWireExit{}, errors.New(redactCodexWireProxyError(err, proxyURL))
		}
		proxyURL = trimmed
	}
	client, err := codexWireTimezoneHTTPClientFactory(proxyURL)
	if err != nil {
		return codexWireExit{}, err
	}
	if client == nil {
		return codexWireExit{}, errors.New("exit timezone HTTP client is nil")
	}
	var errs []error
	for _, endpoint := range codexWireTimezoneLookupURLs {
		exit, err := lookupCodexWireTimezoneAt(ctx, client, endpoint)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		return exit, nil
	}
	if len(errs) == 0 {
		return codexWireExit{}, errors.New("no exit timezone lookup endpoint configured")
	}
	return codexWireExit{}, errors.Join(errs...)
}

func lookupCodexWireTimezoneAt(ctx context.Context, client *http.Client, endpoint string) (codexWireExit, error) {
	lookupCtx, cancel := context.WithTimeout(ctx, codexWireTimezoneLookupTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(lookupCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return codexWireExit{}, err
	}
	req.Header.Set("Accept", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return codexWireExit{}, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return codexWireExit{}, codexWireLookupStatusError{statusCode: resp.StatusCode}
	}

	rawBody, err := io.ReadAll(io.LimitReader(resp.Body, codexWireTimezoneMaxResponseLen))
	if err != nil {
		return codexWireExit{}, err
	}
	var payload struct {
		IP       string `json:"ip"`
		Timezone string `json:"timezone"`
		City     string `json:"city"`
		Region   string `json:"region"`
		Country  string `json:"country"`
	}
	if err := json.Unmarshal(rawBody, &payload); err != nil {
		return codexWireExit{}, err
	}
	timezone := strings.TrimSpace(payload.Timezone)
	if timezone == "" {
		return codexWireExit{}, errCodexWireEmptyTimezone
	}
	return codexWireExit{
		ip:       strings.TrimSpace(payload.IP),
		timezone: timezone,
		city:     strings.TrimSpace(payload.City),
		region:   strings.TrimSpace(payload.Region),
		country:  strings.TrimSpace(payload.Country),
	}, nil
}

var codexWireProxyUserInfoPattern = regexp.MustCompile(`://[^\s/'"@]+@`)

// redactCodexWireProxyError strips any embedded proxy credentials before
// returning or logging a proxy parse or transport error.
func redactCodexWireProxyError(err error, proxyURL string) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	if proxyURL != "" {
		trimmedRaw := strings.TrimSpace(proxyURL)
		trimmed, parsed, parseErr := proxyurl.Parse(proxyURL)
		if parseErr == nil && parsed != nil {
			redacted := parsed.Redacted()
			msg = strings.ReplaceAll(msg, proxyURL, redacted)
			msg = strings.ReplaceAll(msg, trimmed, redacted)
			if parsed.User != nil {
				if userInfo := parsed.User.String(); userInfo != "" {
					msg = strings.ReplaceAll(msg, userInfo+"@", "***@")
				}
				if pass, hasPass := parsed.User.Password(); hasPass && pass != "" {
					msg = strings.ReplaceAll(msg, pass, "***")
				}
			}
		} else {
			// Unparseable raw proxy URL: strip the full raw URL and any userinfo
			// segment before @ so url.Parse errors can never leak credentials.
			msg = strings.ReplaceAll(msg, proxyURL, "[redacted-proxy-url]")
			if trimmedRaw != "" {
				msg = strings.ReplaceAll(msg, trimmedRaw, "[redacted-proxy-url]")
			}
			if idx := strings.Index(trimmedRaw, "://"); idx >= 0 {
				rest := trimmedRaw[idx+3:]
				if at := strings.LastIndex(rest, "@"); at >= 0 {
					userInfo := rest[:at]
					if userInfo != "" {
						msg = strings.ReplaceAll(msg, userInfo+"@", "***@")
						if user, pass, ok := strings.Cut(userInfo, ":"); ok {
							if pass != "" {
								msg = strings.ReplaceAll(msg, pass, "***")
							}
							if user != "" {
								msg = strings.ReplaceAll(msg, user+":", "***:")
							}
						}
					}
				}
			}
		}
	}
	return codexWireProxyUserInfoPattern.ReplaceAllString(msg, "://***@")
}
