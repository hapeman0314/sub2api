package repository

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/proxyurl"
	"github.com/Wei-Shaw/sub2api/internal/pkg/servertiming"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"

	"github.com/imroc/req/v3"
)

// reqClientOptions 定义 req 客户端的构建参数
type reqClientOptions struct {
	ProxyURL          string        // 代理 URL（支持 http/https/socks5）
	Timeout           time.Duration // 请求超时时间
	Impersonate       bool          // 是否模拟浏览器指纹（当前为 Firefox，Chrome 伪装会被 chatgpt.com 的 Cloudflare 质询）
	ImpersonateChrome bool          // 是否模拟 Chromium/Edge 浏览器 TLS+H2 指纹（不含过时 Chrome 120 公共头，由调用方提供 Edge UA）
	ForceHTTP2        bool          // 是否强制使用 HTTP/2
	CodexTLS          bool          // 是否使用 Codex rustls TLS 指纹（不注入浏览器 UA/sec-fetch 头）
	AccountID         int64         // 可选：按账号隔离客户端连接池与 TLS 会话，0 表示沿用共享池
}

const maxSharedReqClients = 1024

// sharedReqClients 存储按配置参数缓存的 req 客户端实例
//
// 性能优化说明：
// 原实现在每次 OAuth 刷新时都创建新的 req.Client：
// 1. claude_oauth_service.go: 每次刷新创建新客户端
// 2. openai_oauth_service.go: 每次刷新创建新客户端
// 3. gemini_oauth_client.go: 每次刷新创建新客户端
//
// 新实现使用 sync.Map 缓存客户端：
// 1. 相同配置（代理+超时+模拟设置）复用同一客户端
// 2. 复用底层连接池，减少 TLS 握手开销
// 3. LoadOrStore 保证并发安全，避免重复创建
var sharedReqClients sync.Map

// getSharedReqClient 获取共享的 req 客户端实例
// 性能优化：相同配置复用同一客户端，避免重复创建
func getSharedReqClient(opts reqClientOptions) (*req.Client, error) {
	key := buildReqClientKey(opts)
	if cached, ok := sharedReqClients.Load(key); ok {
		if c, ok := cached.(*req.Client); ok {
			return c, nil
		}
	}

	client, err := newReqClient(opts)
	if err != nil {
		return nil, err
	}

	evictSharedReqClientsIfOversized()
	actual, _ := sharedReqClients.LoadOrStore(key, client)
	if c, ok := actual.(*req.Client); ok {
		return c, nil
	}
	return client, nil
}

// newReqClient constructs an uncached req.Client with the requested options.
func newReqClient(opts reqClientOptions) (*req.Client, error) {
	client := req.C().SetTimeout(opts.Timeout).SetCookieJar(nil)
	if opts.ForceHTTP2 {
		client = client.EnableForceHTTP2()
	}
	if opts.Impersonate {
		// chatgpt.com 的 Cloudflare 会对 req 内置的 Chrome 伪装（UA 固定为 Chrome/120，
		// 与 sec-ch-ua 等 Client Hints 一起已明显过时）直接返回 403 cf-mitigated=challenge，
		// 导致 accounts/check、subscriptions、隐私设置等 backend-api 调用全部失败，
		// 订阅到期时间因此长期不更新（见 issue #4825）。Firefox 伪装的 UA/头部组合
		// 在同一出口 IP 下稳定通过，故改用 Firefox 指纹。
		client = client.ImpersonateFirefox().SetCookieJar(nil)
	} else if opts.ImpersonateChrome {
		// Edge 134 shares Chromium's BoringSSL TLS + HTTP/2 stack. ImpersonateChrome
		// installs Chromium H2 settings, connection flow, header priority, and ordering;
		// upgrade TLS to HelloChrome_Auto (Chrome 133+) and clear Chrome 120 / macOS /
		// navigate default headers so callers supply their own Edge User-Agent cleanly.
		client = client.ImpersonateChrome().SetTLSFingerprintChrome().SetCookieJar(nil)
		client.Headers = make(http.Header)
	}
	trimmed, parsed, err := proxyurl.Parse(opts.ProxyURL)
	if err != nil {
		return nil, err
	}
	if opts.CodexTLS {
		pseudoOrder := applyCodexHTTP2Fingerprint(client.GetTransport())
		if len(pseudoOrder) > 0 {
			client = client.SetCommonPseudoHeaderOder(pseudoOrder...)
		}
		if len(codexHTTP2HeaderOrder) > 0 {
			client = client.SetCommonHeaderOrder(codexHTTP2HeaderOrder...)
		}
		scheme := ""
		if parsed != nil {
			scheme = strings.ToLower(parsed.Scheme)
		}
		switch scheme {
		case "", "http", "https", "socks5", "socks5h":
			dialTLS, dialErr := tlsfingerprint.NewDialTLSContext(tlsfingerprint.CodexRustlsProfile(), parsed)
			if dialErr != nil {
				return nil, dialErr
			}
			client.GetTransport().DialTLSContext = dialTLS
			if parsed != nil {
				// HTTPS requests tunnel through DialTLSContext (CONNECT/SOCKS5 + utls).
				// Preserve proxy routing for non-HTTPS requests so plain HTTP never dials direct.
				proxyCopy := *parsed
				client.SetProxy(func(r *http.Request) (*url.URL, error) {
					if r != nil && r.URL != nil && strings.EqualFold(r.URL.Scheme, "https") {
						return nil, nil
					}
					return &proxyCopy, nil
				})
			} else {
				// Clear default http.ProxyFromEnvironment so HTTPS_PROXY env vars never
				// bypass DialTLSContext and leak Go stdlib crypto/tls.
				client.SetProxy(nil)
			}
		default:
			if trimmed != "" {
				client.SetProxyURL(trimmed)
			}
		}
	} else if trimmed != "" {
		client.SetProxyURL(trimmed)
	}
	return instrumentReqClient(client), nil
}

func evictSharedReqClientsIfOversized() {
	count := 0
	sharedReqClients.Range(func(_, _ any) bool {
		count++
		return count <= maxSharedReqClients
	})
	if count <= maxSharedReqClients {
		return
	}
	// 仅在超出上限时回收按账号隔离的条目，保留通用共享池条目。
	removed := 0
	target := maxSharedReqClients / 4
	sharedReqClients.Range(func(k, _ any) bool {
		if ks, ok := k.(string); ok && strings.Contains(ks, "|acct:") {
			sharedReqClients.Delete(k)
			removed++
		}
		return removed < target
	})
}

func instrumentReqClient(client *req.Client) *req.Client {
	if client == nil {
		return nil
	}
	client.GetTransport().WrapRoundTripFunc(func(rt http.RoundTripper) req.HttpRoundTripFunc {
		timed := servertiming.WrapRoundTripper(rt)
		return timed.RoundTrip
	})
	return client
}

func buildReqClientKey(opts reqClientOptions) string {
	base := fmt.Sprintf("%s|%s|%t|%t",
		strings.TrimSpace(opts.ProxyURL),
		opts.Timeout.String(),
		opts.Impersonate,
		opts.ForceHTTP2,
	)
	if opts.ImpersonateChrome {
		base += "|impersonate_chrome"
	}
	if opts.CodexTLS {
		base += "|codex_tls"
	}
	if opts.AccountID > 0 {
		base += fmt.Sprintf("|acct:%d", opts.AccountID)
	}
	return base
}

// CreatePrivacyReqClient creates an HTTP client for OpenAI privacy settings API
// This is exported for use by OpenAIPrivacyService
// Uses browser TLS fingerprint impersonation to bypass Cloudflare checks on ChatGPT web endpoints
func CreatePrivacyReqClient(proxyURL string) (*req.Client, error) {
	return CreatePrivacyReqClientForAccount(0, proxyURL)
}

// CreatePrivacyReqClientForAccount creates a cookie-less, account-isolated
// browser-impersonated client for ChatGPT web endpoints.
func CreatePrivacyReqClientForAccount(accountID int64, proxyURL string) (*req.Client, error) {
	return getSharedReqClient(reqClientOptions{
		ProxyURL:    proxyURL,
		Timeout:     30 * time.Second,
		Impersonate: true, // Enable browser TLS fingerprint impersonation (Firefox, see getSharedReqClient)
		AccountID:   accountID,
	})
}

// CreateCodexBackendReqClient creates a shared non-browser HTTP/2 client for
// ChatGPT Codex backend endpoints (e.g. /backend-api/wham/*) using the Codex
// rustls TLS fingerprint without browser UA or sec-fetch/sec-ch-ua headers.
func CreateCodexBackendReqClient(proxyURL string) (*req.Client, error) {
	return CreateCodexBackendReqClientForAccount(0, proxyURL)
}

// CreateCodexBackendReqClientForAccount creates a cookie-less, account-isolated
// Codex backend HTTP/2 client so distinct accounts never share H2 connections or cookies.
func CreateCodexBackendReqClientForAccount(accountID int64, proxyURL string) (*req.Client, error) {
	return getSharedReqClient(reqClientOptions{
		ProxyURL:   proxyURL,
		Timeout:    30 * time.Second,
		ForceHTTP2: true,
		CodexTLS:   true,
		AccountID:  accountID,
	})
}
