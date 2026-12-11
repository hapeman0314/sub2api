package service

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type stubWireTimezoneAccountRepo struct {
	AccountRepository
	mu        sync.Mutex
	accounts  map[int64]*Account
	updates   map[int64]map[string]any
	updatedCh chan int64
}

func (r *stubWireTimezoneAccountRepo) GetByID(_ context.Context, id int64) (*Account, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	acc, ok := r.accounts[id]
	if !ok {
		return nil, errors.New("not found")
	}
	return acc, nil
}

func (r *stubWireTimezoneAccountRepo) UpdateExtra(_ context.Context, id int64, updates map[string]any) error {
	r.mu.Lock()
	if r.updates == nil {
		r.updates = make(map[int64]map[string]any)
	}
	copied := make(map[string]any, len(updates))
	for k, v := range updates {
		copied[k] = v
	}
	r.updates[id] = copied
	if acc, ok := r.accounts[id]; ok {
		if acc.Extra == nil {
			acc.Extra = make(map[string]any)
		}
		for k, v := range updates {
			acc.Extra[k] = v
		}
	}
	ch := r.updatedCh
	r.mu.Unlock()
	if ch != nil {
		select {
		case ch <- id:
		default:
		}
	}
	return nil
}

type stubWireTimezoneProxyRepo struct {
	ProxyRepository
	proxies map[int64]*Proxy
	err     error
}

func (r *stubWireTimezoneProxyRepo) GetByID(_ context.Context, id int64) (*Proxy, error) {
	if r.err != nil {
		return nil, r.err
	}
	p, ok := r.proxies[id]
	if !ok {
		return nil, ErrProxyNotFound
	}
	return p, nil
}

func TestResolveCodexWireTimezoneOnce_PrimaryAndV6Fallback(t *testing.T) {
	origURLs := codexWireTimezoneLookupURLs
	origFactory := codexWireTimezoneHTTPClientFactory
	t.Cleanup(func() {
		codexWireTimezoneLookupURLs = origURLs
		codexWireTimezoneHTTPClientFactory = origFactory
	})

	var primaryHits, v6Hits atomic.Int32
	primarySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		primaryHits.Add(1)
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer primarySrv.Close()

	v6Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		v6Hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ip":"2606:4700::1","timezone":"America/Los_Angeles","city":"Brea","region":"California","country":"US"}`))
	}))
	defer v6Srv.Close()

	var capturedProxyURL string
	codexWireTimezoneLookupURLs = []string{primarySrv.URL, v6Srv.URL}
	codexWireTimezoneHTTPClientFactory = func(proxyURL string) (*http.Client, error) {
		capturedProxyURL = proxyURL
		return v6Srv.Client(), nil
	}

	proxyID := int64(42)
	proxy := &Proxy{ID: proxyID, Protocol: "socks5", Host: "127.0.0.1", Port: 1080, Username: "u1", Password: "secret-password"}
	account := &Account{
		ID:       301,
		Platform: PlatformOpenAI,
		Type:     AccountTypeOAuth,
		ProxyID:  &proxyID,
		Extra:    map[string]any{"fp_mode": "off"},
	}
	accountRepo := &stubWireTimezoneAccountRepo{accounts: map[int64]*Account{account.ID: account}}
	proxyRepo := &stubWireTimezoneProxyRepo{proxies: map[int64]*Proxy{proxyID: proxy}}

	resolveCodexWireTimezoneOnce(context.Background(), accountRepo, proxyRepo, account.ID)

	require.Equal(t, int32(1), primaryHits.Load())
	require.Equal(t, int32(1), v6Hits.Load())
	require.Equal(t, "socks5h://u1:secret-password@127.0.0.1:1080", capturedProxyURL, "socks5 must upgrade to socks5h")

	updates := accountRepo.updates[account.ID]
	require.NotNil(t, updates)
	require.Equal(t, "America/Los_Angeles", updates[codexWireTimezoneResolvedExtraKey])
	require.Equal(t, "2606:4700::1", updates[codexWireTimezoneResolvedIPExtraKey])
	require.Equal(t, "Brea", updates[codexWireLocationCityExtraKey])
	require.Equal(t, "California", updates[codexWireLocationRegionExtraKey])
	require.Equal(t, "US", updates[codexWireLocationCountryExtraKey])
	resolvedAt, ok := updates[codexWireTimezoneResolvedAtExtraKey].(string)
	require.True(t, ok)
	_, parseErr := time.Parse(time.RFC3339, resolvedAt)
	require.NoError(t, parseErr)

	storedProxyTag, ok := updates[codexWireTimezoneResolvedProxyExtraKey].(string)
	require.True(t, ok)
	require.Equal(t, codexWireTimezoneProxyTagFor(&proxyID, proxy.URL()), storedProxyTag)
	require.NotContains(t, storedProxyTag, "secret-password")
	require.NotContains(t, storedProxyTag, "u1")
}

func TestResolveCodexWireTimezoneOnce_FailClosedOnMissingOrInvalidProxy(t *testing.T) {
	origURLs := codexWireTimezoneLookupURLs
	origFactory := codexWireTimezoneHTTPClientFactory
	t.Cleanup(func() {
		codexWireTimezoneLookupURLs = origURLs
		codexWireTimezoneHTTPClientFactory = origFactory
	})

	var clientCalled atomic.Int32
	codexWireTimezoneLookupURLs = []string{"https://ipinfo.io/json"}
	codexWireTimezoneHTTPClientFactory = func(proxyURL string) (*http.Client, error) {
		clientCalled.Add(1)
		return http.DefaultClient, nil
	}

	proxyID := int64(99)

	t.Run("missing_proxy_repo_never_dials_direct", func(t *testing.T) {
		account := &Account{ID: 401, Platform: PlatformOpenAI, Type: AccountTypeOAuth, ProxyID: &proxyID}
		repo := &stubWireTimezoneAccountRepo{accounts: map[int64]*Account{account.ID: account}}

		resolveCodexWireTimezoneOnce(context.Background(), repo, nil, account.ID)
		require.Equal(t, int32(0), clientCalled.Load())
		require.Nil(t, repo.updates[account.ID])
	})

	t.Run("proxy_not_found_never_dials_direct", func(t *testing.T) {
		account := &Account{ID: 402, Platform: PlatformOpenAI, Type: AccountTypeOAuth, ProxyID: &proxyID}
		repo := &stubWireTimezoneAccountRepo{accounts: map[int64]*Account{account.ID: account}}
		proxyRepo := &stubWireTimezoneProxyRepo{proxies: map[int64]*Proxy{}}

		resolveCodexWireTimezoneOnce(context.Background(), repo, proxyRepo, account.ID)
		require.Equal(t, int32(0), clientCalled.Load())
		require.Nil(t, repo.updates[account.ID])
	})

	t.Run("invalid_proxy_scheme_never_dials_direct", func(t *testing.T) {
		badProxy := &Proxy{ID: proxyID, Protocol: "ftp", Host: "127.0.0.1", Port: 21}
		account := &Account{ID: 403, Platform: PlatformOpenAI, Type: AccountTypeOAuth, ProxyID: &proxyID, Proxy: badProxy}
		repo := &stubWireTimezoneAccountRepo{accounts: map[int64]*Account{account.ID: account}}

		resolveCodexWireTimezoneOnce(context.Background(), repo, nil, account.ID)
		require.Equal(t, int32(0), clientCalled.Load())
		require.Nil(t, repo.updates[account.ID])
	})
}

func TestResolveCodexWireTimezoneOnce_EmptyTimezoneBodyFallsBack(t *testing.T) {
	origURLs := codexWireTimezoneLookupURLs
	origFactory := codexWireTimezoneHTTPClientFactory
	t.Cleanup(func() {
		codexWireTimezoneLookupURLs = origURLs
		codexWireTimezoneHTTPClientFactory = origFactory
	})

	bogonSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ip":"10.0.0.1","bogon":true}`))
	}))
	defer bogonSrv.Close()

	goodSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ip":"1.2.3.4","timezone":"Europe/London"}`))
	}))
	defer goodSrv.Close()

	codexWireTimezoneLookupURLs = []string{bogonSrv.URL, goodSrv.URL}
	codexWireTimezoneHTTPClientFactory = func(proxyURL string) (*http.Client, error) {
		return goodSrv.Client(), nil
	}

	account := &Account{ID: 410, Platform: PlatformOpenAI, Type: AccountTypeOAuth}
	repo := &stubWireTimezoneAccountRepo{accounts: map[int64]*Account{account.ID: account}}

	resolveCodexWireTimezoneOnce(context.Background(), repo, nil, account.ID)
	updates := repo.updates[account.ID]
	require.NotNil(t, updates)
	require.Equal(t, "Europe/London", updates[codexWireTimezoneResolvedExtraKey])
	// Empty geo keys must still be written so stale cities are cleared and no infinite re-resolve occurs.
	_, hasCountry := updates[codexWireLocationCountryExtraKey]
	require.True(t, hasCountry)
	require.Equal(t, "", updates[codexWireLocationCountryExtraKey])
}

func TestMaybeRefreshCodexWireTimezone_AsyncAndDedup(t *testing.T) {
	origURLs := codexWireTimezoneLookupURLs
	origFactory := codexWireTimezoneHTTPClientFactory
	t.Cleanup(func() {
		codexWireTimezoneLookupURLs = origURLs
		codexWireTimezoneHTTPClientFactory = origFactory
		codexWireTimezoneInFlight.Flush()
	})
	codexWireTimezoneInFlight.Flush()

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ip":"5.6.7.8","timezone":"America/Los_Angeles","city":"Brea","region":"California","country":"US"}`))
	}))
	defer srv.Close()

	codexWireTimezoneLookupURLs = []string{srv.URL}
	codexWireTimezoneHTTPClientFactory = func(proxyURL string) (*http.Client, error) {
		return srv.Client(), nil
	}

	account := &Account{ID: 501, Platform: PlatformOpenAI, Type: AccountTypeOAuth}
	updatedCh := make(chan int64, 2)
	accountRepo := &stubWireTimezoneAccountRepo{
		accounts:  map[int64]*Account{account.ID: account},
		updatedCh: updatedCh,
	}
	proxyRepo := &stubWireTimezoneProxyRepo{}
	svc := &OpenAIGatewayService{
		accountRepo: accountRepo,
		openAITokenProvider: &OpenAITokenProvider{
			openAIOAuthService: &OpenAIOAuthService{proxyRepo: proxyRepo},
		},
	}

	// Trigger twice concurrently -> 5-min in-flight dedup ensures only 1 external lookup.
	svc.maybeRefreshCodexWireTimezone(context.Background(), account)
	svc.maybeRefreshCodexWireTimezone(context.Background(), account)

	select {
	case id := <-updatedCh:
		require.Equal(t, account.ID, id)
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for background exit timezone resolution")
	}

	require.Equal(t, int32(1), hits.Load())
	require.Equal(t, "America/Los_Angeles", accountRepo.updates[account.ID][codexWireTimezoneResolvedExtraKey])
}

func TestRedactCodexWireProxyError(t *testing.T) {
	proxyURL := "http://user1:topsecret99@proxy.example.com:8080"
	err := errors.New("Get \"https://ipinfo.io/json\": proxyconnect tcp: dial http://user1:topsecret99@proxy.example.com:8080: refused")
	redacted := redactCodexWireProxyError(err, proxyURL)
	require.NotContains(t, redacted, "topsecret99")
	require.Contains(t, redacted, "proxy.example.com:8080")

	// Unparseable proxy URL with credentials must never leak password or username in returned error.
	proxyID := int64(77)
	badProxy := &Proxy{
		ID:       proxyID,
		Protocol: "http",
		Host:     "proxy.example.com",
		Port:     -1,
		Username: "alice",
		Password: "super-secret-password",
	}
	_, resolveErr := resolveCodexWireProxyURL(context.Background(), nil, &proxyID, badProxy)
	require.Error(t, resolveErr)
	require.NotContains(t, resolveErr.Error(), "super-secret-password")
	require.NotContains(t, resolveErr.Error(), "alice")
}

func TestResolveCodexWireTimezoneOnce_SkipsGrokOAuth(t *testing.T) {
	origURLs := codexWireTimezoneLookupURLs
	origFactory := codexWireTimezoneHTTPClientFactory
	t.Cleanup(func() {
		codexWireTimezoneLookupURLs = origURLs
		codexWireTimezoneHTTPClientFactory = origFactory
	})

	var clientCalled atomic.Int32
	codexWireTimezoneLookupURLs = []string{"https://ipinfo.io/json"}
	codexWireTimezoneHTTPClientFactory = func(proxyURL string) (*http.Client, error) {
		clientCalled.Add(1)
		return http.DefaultClient, nil
	}

	grokAcc := &Account{ID: 601, Platform: PlatformGrok, Type: AccountTypeOAuth}
	repo := &stubWireTimezoneAccountRepo{accounts: map[int64]*Account{grokAcc.ID: grokAcc}}

	resolveCodexWireTimezoneOnce(context.Background(), repo, nil, grokAcc.ID)
	require.Equal(t, int32(0), clientCalled.Load())
	require.Nil(t, repo.updates[grokAcc.ID])
}
