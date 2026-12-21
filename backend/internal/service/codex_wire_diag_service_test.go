package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/model"
	"github.com/stretchr/testify/require"
)

type stubDiagAccountRepo struct {
	AccountRepository
	accounts    map[int64]*Account
	updates     map[int64]map[string]any
	updateCalls atomic.Int32
}

func (r *stubDiagAccountRepo) GetByID(_ context.Context, id int64) (*Account, error) {
	acc, ok := r.accounts[id]
	if !ok {
		return nil, ErrAccountNotFound
	}
	return acc, nil
}

func (r *stubDiagAccountRepo) Update(_ context.Context, account *Account) error {
	if r.accounts == nil {
		r.accounts = make(map[int64]*Account)
	}
	cp := *account
	r.accounts[account.ID] = &cp
	return nil
}

func (r *stubDiagAccountRepo) UpdateExtra(_ context.Context, id int64, updates map[string]any) error {
	r.updateCalls.Add(1)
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
	return nil
}

type stubDiagProxyRepo struct {
	ProxyRepository
	proxies map[int64]*Proxy
	err     error
}

func (r *stubDiagProxyRepo) GetByID(_ context.Context, id int64) (*Proxy, error) {
	if r.err != nil {
		return nil, r.err
	}
	p, ok := r.proxies[id]
	if !ok {
		return nil, ErrProxyNotFound
	}
	return p, nil
}

type stubDiagSettingRepo struct {
	SettingRepository
	values map[string]string
}

func (r *stubDiagSettingRepo) GetValue(_ context.Context, key string) (string, error) {
	if v, ok := r.values[key]; ok {
		return v, nil
	}
	return "", ErrSettingNotFound
}

func (r *stubDiagSettingRepo) GetMultiple(_ context.Context, keys []string) (map[string]string, error) {
	out := make(map[string]string, len(keys))
	for _, k := range keys {
		if v, ok := r.values[k]; ok {
			out[k] = v
		}
	}
	return out, nil
}

type stubDiagTLSProfileRepo struct {
	TLSFingerprintProfileRepository
	profiles []*model.TLSFingerprintProfile
}

func (r *stubDiagTLSProfileRepo) List(_ context.Context) ([]*model.TLSFingerprintProfile, error) {
	return r.profiles, nil
}

func TestCodexWireDiagService_RefreshGeo_BypassesTTLAndPreservesExtra(t *testing.T) {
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
		_, _ = w.Write([]byte(`{"ip":"166.0.104.43","timezone":"America/Los_Angeles","city":"Los Angeles","region":"California","country":"US"}`))
	}))
	defer srv.Close()

	var capturedProxyURL string
	codexWireTimezoneLookupURLs = []string{srv.URL}
	codexWireTimezoneHTTPClientFactory = func(proxyURL string) (*http.Client, error) {
		capturedProxyURL = proxyURL
		return srv.Client(), nil
	}

	proxyID := int64(11)
	proxy := &Proxy{ID: proxyID, Protocol: "socks5", Host: "10.0.0.5", Port: 1080, Username: "alice", Password: "secret-password"}
	proxyTag := codexWireTimezoneProxyTagFor(&proxyID, proxy.URL())
	fixedNow := time.Date(2026, 12, 11, 8, 55, 0, 0, time.UTC)

	// Cached entry is only 5 minutes old (well within 24h TTL) -> force refresh must still re-probe.
	account := &Account{
		ID:       1,
		Name:     "codex-oauth-1",
		Platform: PlatformOpenAI,
		Type:     AccountTypeOAuth,
		ProxyID:  &proxyID,
		Extra: map[string]any{
			codexWireTimezoneResolvedExtraKey:      "Europe/Berlin",
			codexWireTimezoneResolvedAtExtraKey:    fixedNow.Add(-5 * time.Minute).Format(time.RFC3339),
			codexWireTimezoneResolvedIPExtraKey:    "1.1.1.1",
			codexWireTimezoneResolvedProxyExtraKey: proxyTag,
			codexWireLocationCityExtraKey:          "Berlin",
			codexWireLocationRegionExtraKey:        "Berlin",
			codexWireLocationCountryExtraKey:       "DE",
			"custom_preserved_key":                 "keep-me",
		},
	}

	accountRepo := &stubDiagAccountRepo{accounts: map[int64]*Account{account.ID: account}}
	proxyRepo := &stubDiagProxyRepo{proxies: map[int64]*Proxy{proxyID: proxy}}

	svc := NewCodexWireDiagService(accountRepo, proxyRepo, nil, nil, &config.Config{})
	svc.nowFunc = func() time.Time { return fixedNow }

	res, err := svc.RefreshGeo(context.Background(), account.ID)
	require.NoError(t, err)
	require.Equal(t, int32(1), hits.Load())
	require.Equal(t, "socks5h://alice:secret-password@10.0.0.5:1080", capturedProxyURL)

	require.Equal(t, &CodexWireGeoRefreshResult{
		AccountID:         1,
		Refreshed:         true,
		ResolvedTimezone:  "America/Los_Angeles",
		ResolvedIP:        "166.0.104.43",
		ResolvedAt:        "2026-12-11T08:55:00Z",
		LocationCity:      "Los Angeles",
		LocationRegion:    "California",
		LocationCountry:   "US",
		EffectiveTimezone: "America/Los_Angeles",
		TimezoneSource:    "auto_resolved",
	}, res)

	// Atomic extra update preserves unrelated keys and updates all geo keys.
	require.Equal(t, "keep-me", account.Extra["custom_preserved_key"])
	require.Equal(t, "America/Los_Angeles", account.Extra[codexWireTimezoneResolvedExtraKey])
	require.Equal(t, "166.0.104.43", account.Extra[codexWireTimezoneResolvedIPExtraKey])
	require.Equal(t, proxyTag, account.Extra[codexWireTimezoneResolvedProxyExtraKey])
	require.Equal(t, "Los Angeles", account.Extra[codexWireLocationCityExtraKey])
	require.Equal(t, "California", account.Extra[codexWireLocationRegionExtraKey])
	require.Equal(t, "US", account.Extra[codexWireLocationCountryExtraKey])
}

func TestCodexWireDiagService_RefreshGeo_PreservesManualAndOffOverrides(t *testing.T) {
	origURLs := codexWireTimezoneLookupURLs
	origFactory := codexWireTimezoneHTTPClientFactory
	t.Cleanup(func() {
		codexWireTimezoneLookupURLs = origURLs
		codexWireTimezoneHTTPClientFactory = origFactory
	})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ip":"166.0.104.43","timezone":"America/Los_Angeles","city":"Los Angeles","region":"California","country":"US"}`))
	}))
	defer srv.Close()

	codexWireTimezoneLookupURLs = []string{srv.URL}
	codexWireTimezoneHTTPClientFactory = func(string) (*http.Client, error) {
		return srv.Client(), nil
	}

	t.Run("manual_override_preserved_and_reported", func(t *testing.T) {
		acc := &Account{
			ID:       2,
			Platform: PlatformOpenAI,
			Type:     AccountTypeOAuth,
			Extra: map[string]any{
				codexWireTimezoneExtraKey: "Asia/Tokyo",
			},
		}
		repo := &stubDiagAccountRepo{accounts: map[int64]*Account{acc.ID: acc}}
		svc := NewCodexWireDiagService(repo, &stubDiagProxyRepo{}, nil, nil, nil)

		res, err := svc.RefreshGeo(context.Background(), acc.ID)
		require.NoError(t, err)
		require.True(t, res.Refreshed)
		require.Equal(t, "America/Los_Angeles", res.ResolvedTimezone)
		require.Equal(t, "Asia/Tokyo", res.EffectiveTimezone)
		require.Equal(t, "manual", res.TimezoneSource)
		require.Equal(t, "Asia/Tokyo", acc.Extra[codexWireTimezoneExtraKey], "manual override must remain untouched")
		require.Equal(t, "166.0.104.43", acc.Extra[codexWireTimezoneResolvedIPExtraKey])
	})

	t.Run("off_override_preserved_and_reported", func(t *testing.T) {
		acc := &Account{
			ID:       3,
			Platform: PlatformOpenAI,
			Type:     AccountTypeSetupToken,
			Extra: map[string]any{
				codexWireTimezoneExtraKey: "off",
			},
		}
		repo := &stubDiagAccountRepo{accounts: map[int64]*Account{acc.ID: acc}}
		svc := NewCodexWireDiagService(repo, &stubDiagProxyRepo{}, nil, nil, nil)

		res, err := svc.RefreshGeo(context.Background(), acc.ID)
		require.NoError(t, err)
		require.True(t, res.Refreshed)
		require.Equal(t, "America/Los_Angeles", res.ResolvedTimezone)
		require.Equal(t, "", res.EffectiveTimezone)
		require.Equal(t, "off", res.TimezoneSource)
		require.Equal(t, "off", acc.Extra[codexWireTimezoneExtraKey], "off override must remain untouched")
		require.Equal(t, "Los Angeles", acc.Extra[codexWireLocationCityExtraKey])
	})
}

func TestCodexWireDiagService_RefreshGeo_FailClosedAndRedactsProxyCredentials(t *testing.T) {
	origURLs := codexWireTimezoneLookupURLs
	origFactory := codexWireTimezoneHTTPClientFactory
	t.Cleanup(func() {
		codexWireTimezoneLookupURLs = origURLs
		codexWireTimezoneHTTPClientFactory = origFactory
	})

	proxyID := int64(77)

	t.Run("missing_proxy_fails_closed_without_direct_dial", func(t *testing.T) {
		var dialCalled atomic.Int32
		codexWireTimezoneHTTPClientFactory = func(string) (*http.Client, error) {
			dialCalled.Add(1)
			return http.DefaultClient, nil
		}

		acc := &Account{ID: 10, Platform: PlatformOpenAI, Type: AccountTypeOAuth, ProxyID: &proxyID}
		repo := &stubDiagAccountRepo{accounts: map[int64]*Account{acc.ID: acc}}
		svc := NewCodexWireDiagService(repo, &stubDiagProxyRepo{proxies: map[int64]*Proxy{}}, nil, nil, nil)

		_, err := svc.RefreshGeo(context.Background(), acc.ID)
		require.ErrorIs(t, err, ErrCodexWireGeoRefreshFailed)
		require.Equal(t, int32(0), dialCalled.Load(), "must never dial direct when bound proxy is missing")
		require.Equal(t, int32(0), repo.updateCalls.Load())
	})

	t.Run("broken_proxy_transport_error_redacts_credentials", func(t *testing.T) {
		codexWireTimezoneLookupURLs = []string{"https://ipinfo.io/json"}
		codexWireTimezoneHTTPClientFactory = func(proxyURL string) (*http.Client, error) {
			return nil, errors.New("proxyconnect tcp: dial " + proxyURL + ": connection refused")
		}

		proxy := &Proxy{
			ID:       proxyID,
			Protocol: "http",
			Host:     "proxy.internal.test",
			Port:     8080,
			Username: "proxyuser",
			Password: "super-secret-password-99",
		}
		acc := &Account{ID: 11, Platform: PlatformOpenAI, Type: AccountTypeOAuth, ProxyID: &proxyID}
		repo := &stubDiagAccountRepo{accounts: map[int64]*Account{acc.ID: acc}}
		svc := NewCodexWireDiagService(repo, &stubDiagProxyRepo{proxies: map[int64]*Proxy{proxyID: proxy}}, nil, nil, nil)

		_, err := svc.RefreshGeo(context.Background(), acc.ID)
		require.ErrorIs(t, err, ErrCodexWireGeoRefreshFailed)
		require.NotContains(t, err.Error(), "super-secret-password-99")
		require.NotContains(t, err.Error(), "proxyuser")
		require.NotContains(t, err.Error(), "proxy.internal.test")
		require.NotContains(t, err.Error(), "8080")
		require.Equal(t, int32(0), repo.updateCalls.Load())
	})
}

func TestCodexWireDiagService_GatingNonOpenAICodexAccounts(t *testing.T) {
	accounts := map[int64]*Account{
		1: {ID: 1, Platform: PlatformOpenAI, Type: AccountTypeAPIKey},
		2: {ID: 2, Platform: PlatformAnthropic, Type: AccountTypeOAuth},
		3: {ID: 3, Platform: PlatformGrok, Type: AccountTypeOAuth},
		4: {ID: 4, Platform: PlatformGemini, Type: AccountTypeOAuth},
	}
	repo := &stubDiagAccountRepo{accounts: accounts}
	svc := NewCodexWireDiagService(repo, &stubDiagProxyRepo{}, nil, nil, nil)

	for id := range accounts {
		_, err := svc.RefreshGeo(context.Background(), id)
		require.ErrorIs(t, err, ErrCodexWireUnsupportedAccount)

		_, err = svc.Preview(context.Background(), id)
		require.ErrorIs(t, err, ErrCodexWireUnsupportedAccount)
	}

	_, err := svc.RefreshGeo(context.Background(), 999)
	require.ErrorIs(t, err, ErrAccountNotFound)

	_, err = svc.Preview(context.Background(), 999)
	require.ErrorIs(t, err, ErrAccountNotFound)
}

func TestCodexWireDiagService_Preview_ScenariosAndZeroNetwork(t *testing.T) {
	origFactory := codexWireTimezoneHTTPClientFactory
	origRuntime := codexProfileRuntimeState.Load()
	t.Cleanup(func() {
		codexWireTimezoneHTTPClientFactory = origFactory
		codexProfileRuntimeState.Store(origRuntime)
	})

	// Guard: preview MUST NEVER attempt any outbound lookup.
	var outboundCalled atomic.Int32
	codexWireTimezoneHTTPClientFactory = func(string) (*http.Client, error) {
		outboundCalled.Add(1)
		return nil, errors.New("network calls forbidden in preview")
	}
	publishCodexProfileRuntime(nil, nil)

	settingRepo := &stubDiagSettingRepo{
		values: map[string]string{
			SettingKeyOpenAICodexClientVersionSynced: "0.999.0",
		},
	}
	settingSvc := NewSettingService(settingRepo, &config.Config{})

	customProfileID := int64(55)
	tlsRepo := &stubDiagTLSProfileRepo{
		profiles: []*model.TLSFingerprintProfile{
			{
				ID:            customProfileID,
				Name:          "Custom Rustls Profile",
				EnableGREASE:  true,
				CipherSuites:  []uint16{0x1301, 0x1302, 0x1303, 0xc02b},
				Curves:        []uint16{0x001d, 0x0017},
				ALPNProtocols: []string{"h2"},
			},
		},
	}
	tlsSvc := NewTLSFingerprintProfileService(tlsRepo, nil)

	proxyID := int64(21)
	proxy := &Proxy{
		ID:       proxyID,
		Protocol: "socks5",
		Host:     "secret-proxy-host.internal",
		Port:     1080,
		Username: "secret-user",
		Password: "secret-password",
	}
	proxyTag := codexWireTimezoneProxyTagFor(&proxyID, proxy.URL())
	proxyRepo := &stubDiagProxyRepo{proxies: map[int64]*Proxy{proxyID: proxy}}

	cfgDefault := &config.Config{}
	cfgDefault.Gateway.OpenAIHTTP2.Enabled = true

	t.Run("default_codex_oauth_account", func(t *testing.T) {
		acc := &Account{
			ID:       101,
			Name:     "Default Codex OAuth",
			Platform: PlatformOpenAI,
			Type:     AccountTypeOAuth,
			ProxyID:  &proxyID,
			Extra: map[string]any{
				"codex_request_compression":            true,
				codexWireTimezoneResolvedExtraKey:      "America/Los_Angeles",
				codexWireTimezoneResolvedIPExtraKey:    "166.0.104.43",
				codexWireTimezoneResolvedAtExtraKey:    "2026-12-11T08:00:00Z",
				codexWireTimezoneResolvedProxyExtraKey: proxyTag,
				codexWireLocationCityExtraKey:          "Los Angeles",
				codexWireLocationRegionExtraKey:        "California",
				codexWireLocationCountryExtraKey:       "US",
				codexFingerprintModeExtraKey:           "session",
			},
		}
		repo := &stubDiagAccountRepo{accounts: map[int64]*Account{acc.ID: acc}}
		svc := NewCodexWireDiagService(repo, proxyRepo, tlsSvc, settingSvc, cfgDefault)

		res, err := svc.Preview(context.Background(), acc.ID)
		require.NoError(t, err)
		require.Equal(t, int64(101), res.AccountID)
		require.Equal(t, "Default Codex OAuth", res.AccountName)
		require.Equal(t, PlatformOpenAI, res.Platform)
		require.Equal(t, AccountTypeOAuth, res.Type)

		// TLS built-in Codex rustls
		require.True(t, res.TLS.Enabled)
		require.Equal(t, "Built-in Codex (rustls)", res.TLS.ProfileName)
		require.Nil(t, res.TLS.ProfileID)
		require.Equal(t, "builtin_codex_rustls", res.TLS.Source)
		require.Equal(t, []string{"h2", "http/1.1"}, res.TLS.ALPN)
		require.False(t, res.TLS.GREASE)
		require.Equal(t, 10, res.TLS.CipherSuiteCount)
		require.Equal(t, 4, res.TLS.CurveCount)
		require.Equal(t, "Built-in Codex WS (rustls)", res.TLS.WSProfileName)
		require.True(t, res.TLS.HTTP2Enabled)

		// Identity default CLI
		require.Equal(t, "default_cli", res.Identity.Source)
		require.Equal(t, "codex_cli_rs", res.Identity.Originator)
		require.False(t, res.Identity.ForceCodexCLI)
		require.Equal(t, "0.999.0", res.Identity.SyncedCLIVersion)
		require.NotEmpty(t, res.Identity.SyncedDesktopVersion)
		require.Nil(t, res.Identity.ConfiguredProfile)

		// Compression
		require.True(t, res.Compression.Enabled)
		require.Equal(t, "zstd", res.Compression.Encoding)
		require.Equal(t, "28 b5 2f fd 00 58", res.Compression.FrameHeader)

		// Geo (strictly no proxy secrets exposed)
		require.Equal(t, "auto", res.Geo.Mode)
		require.Equal(t, "", res.Geo.ManualTimezone)
		require.Equal(t, "America/Los_Angeles", res.Geo.EffectiveTimezone)
		require.Equal(t, "America/Los_Angeles", res.Geo.ResolvedTimezone)
		require.Equal(t, "166.0.104.43", res.Geo.ResolvedIP)
		require.Equal(t, "2026-12-11T08:00:00Z", res.Geo.ResolvedAt)
		require.Equal(t, "Los Angeles", res.Geo.LocationCity)
		require.Equal(t, "California", res.Geo.LocationRegion)
		require.Equal(t, "US", res.Geo.LocationCountry)
		require.True(t, res.Geo.UserLocationActive)
		require.True(t, res.Geo.ProxyBound)
		require.Equal(t, "socks5", res.Geo.ProxyScheme)

		// Fingerprint mode & chat compat
		require.Equal(t, "session", res.FingerprintMode)
		require.True(t, res.ChatCompatIdentitySynthesis)

		// Verify serialized JSON contains zero proxy credentials/host
		raw, err := json.Marshal(res)
		require.NoError(t, err)
		require.NotContains(t, string(raw), "secret-proxy-host.internal")
		require.NotContains(t, string(raw), "secret-user")
		require.NotContains(t, string(raw), "secret-password")

		require.Equal(t, int32(0), repo.updateCalls.Load())
	})

	t.Run("custom_codex_client_profile_desktop_macos", func(t *testing.T) {
		acc := &Account{
			ID:       102,
			Name:     "Desktop macOS Account",
			Platform: PlatformOpenAI,
			Type:     AccountTypeOAuth,
			Extra: map[string]any{
				CodexClientProfileExtraKey: map[string]any{
					"client":      "desktop",
					"platform":    "macos",
					"versionMode": "latest",
				},
			},
		}
		repo := &stubDiagAccountRepo{accounts: map[int64]*Account{acc.ID: acc}}
		svc := NewCodexWireDiagService(repo, proxyRepo, tlsSvc, settingSvc, cfgDefault)

		res, err := svc.Preview(context.Background(), acc.ID)
		require.NoError(t, err)
		require.Equal(t, "account_preset", res.Identity.Source)
		require.Equal(t, "Codex Desktop", res.Identity.Originator)
		require.Contains(t, res.Identity.UserAgent, "Codex Desktop/")
		require.Contains(t, res.Identity.UserAgent, "Mac OS")
		require.NotNil(t, res.Identity.ConfiguredProfile)
		require.Equal(t, "desktop", res.Identity.ConfiguredProfile.Client)
		require.Equal(t, "macos", res.Identity.ConfiguredProfile.Platform)
		require.False(t, res.Compression.Enabled)
		require.Equal(t, "none", res.Compression.Encoding)
		require.Equal(t, "", res.Compression.FrameHeader)
		require.False(t, res.Geo.ProxyBound)
		require.Equal(t, "direct", res.Geo.ProxyScheme)
	})

	t.Run("force_codex_cli_overrides_account_preset", func(t *testing.T) {
		cfgForce := &config.Config{}
		cfgForce.Gateway.ForceCodexCLI = true
		acc := &Account{
			ID:       103,
			Platform: PlatformOpenAI,
			Type:     AccountTypeOAuth,
			Extra: map[string]any{
				CodexClientProfileExtraKey: map[string]any{
					"client":      "desktop",
					"platform":    "macos",
					"versionMode": "latest",
				},
			},
		}
		repo := &stubDiagAccountRepo{accounts: map[int64]*Account{acc.ID: acc}}
		svc := NewCodexWireDiagService(repo, proxyRepo, tlsSvc, settingSvc, cfgForce)

		res, err := svc.Preview(context.Background(), acc.ID)
		require.NoError(t, err)
		require.Equal(t, "force_codex_cli", res.Identity.Source)
		require.True(t, res.Identity.ForceCodexCLI)
		require.Equal(t, "codex_cli_rs", res.Identity.Originator)
		require.NotNil(t, res.Identity.ConfiguredProfile)
	})

	t.Run("tls_fingerprint_disabled", func(t *testing.T) {
		acc := &Account{
			ID:       104,
			Platform: PlatformOpenAI,
			Type:     AccountTypeOAuth,
			Extra: map[string]any{
				"enable_tls_fingerprint": false,
			},
		}
		repo := &stubDiagAccountRepo{accounts: map[int64]*Account{acc.ID: acc}}
		svc := NewCodexWireDiagService(repo, proxyRepo, tlsSvc, settingSvc, cfgDefault)

		res, err := svc.Preview(context.Background(), acc.ID)
		require.NoError(t, err)
		require.False(t, res.TLS.Enabled)
		require.Equal(t, "disabled", res.TLS.Source)
		require.Equal(t, "", res.TLS.ProfileName)
		require.Nil(t, res.TLS.ProfileID)
		require.Empty(t, res.TLS.ALPN)
		require.NotNil(t, res.TLS.ALPN)
		require.Equal(t, 0, res.TLS.CipherSuiteCount)
		require.Equal(t, 0, res.TLS.CurveCount)
		require.Equal(t, "Built-in Codex WS (rustls)", res.TLS.WSProfileName)
	})

	t.Run("http2_disabled_forces_http1_alpn", func(t *testing.T) {
		cfgNoH2 := &config.Config{}
		cfgNoH2.Gateway.OpenAIHTTP2.Enabled = false
		acc := &Account{
			ID:       108,
			Platform: PlatformOpenAI,
			Type:     AccountTypeOAuth,
		}
		repo := &stubDiagAccountRepo{accounts: map[int64]*Account{acc.ID: acc}}
		svc := NewCodexWireDiagService(repo, proxyRepo, tlsSvc, settingSvc, cfgNoH2)

		res, err := svc.Preview(context.Background(), acc.ID)
		require.NoError(t, err)
		require.True(t, res.TLS.Enabled)
		require.False(t, res.TLS.HTTP2Enabled)
		require.Equal(t, []string{"http/1.1"}, res.TLS.ALPN)
	})

	t.Run("global_preset_and_account_user_agent_identity_sources", func(t *testing.T) {
		globalPreset := &CodexClientProfile{
			Client:      "desktop",
			Platform:    "macos",
			VersionMode: "latest",
		}
		publishCodexProfileRuntime(globalPreset, nil)
		defer publishCodexProfileRuntime(nil, nil)

		globalAcc := &Account{
			ID:       109,
			Platform: PlatformOpenAI,
			Type:     AccountTypeOAuth,
		}
		customUAAcc := &Account{
			ID:       110,
			Platform: PlatformOpenAI,
			Type:     AccountTypeOAuth,
			Credentials: map[string]any{
				"user_agent": "codex_cli_rs/0.150.0 (Ubuntu 24.04; x86_64) tmux",
			},
		}
		repo := &stubDiagAccountRepo{accounts: map[int64]*Account{
			globalAcc.ID:   globalAcc,
			customUAAcc.ID: customUAAcc,
		}}
		svc := NewCodexWireDiagService(repo, proxyRepo, tlsSvc, settingSvc, cfgDefault)

		globalRes, err := svc.Preview(context.Background(), globalAcc.ID)
		require.NoError(t, err)
		require.Equal(t, "global_preset", globalRes.Identity.Source)
		require.Equal(t, "Codex Desktop", globalRes.Identity.Originator)

		customUARes, err := svc.Preview(context.Background(), customUAAcc.ID)
		require.NoError(t, err)
		require.Equal(t, "account_user_agent", customUARes.Identity.Source)
		require.Equal(t, "codex_cli_rs", customUARes.Identity.Originator)
		require.Contains(t, customUARes.Identity.UserAgent, "Ubuntu 24.04")
	})

	t.Run("custom_tls_profile", func(t *testing.T) {
		acc := &Account{
			ID:       105,
			Platform: PlatformOpenAI,
			Type:     AccountTypeOAuth,
			Extra: map[string]any{
				"tls_fingerprint_profile_id": customProfileID,
			},
		}
		repo := &stubDiagAccountRepo{accounts: map[int64]*Account{acc.ID: acc}}
		svc := NewCodexWireDiagService(repo, proxyRepo, tlsSvc, settingSvc, cfgDefault)

		res, err := svc.Preview(context.Background(), acc.ID)
		require.NoError(t, err)
		require.True(t, res.TLS.Enabled)
		require.Equal(t, "custom_profile", res.TLS.Source)
		require.Equal(t, "Custom Rustls Profile", res.TLS.ProfileName)
		require.NotNil(t, res.TLS.ProfileID)
		require.Equal(t, customProfileID, *res.TLS.ProfileID)
		require.Equal(t, []string{"h2"}, res.TLS.ALPN)
		require.True(t, res.TLS.GREASE)
		require.Equal(t, 4, res.TLS.CipherSuiteCount)
		require.Equal(t, 2, res.TLS.CurveCount)
	})

	t.Run("manual_and_off_timezone_modes", func(t *testing.T) {
		manualAcc := &Account{
			ID:       106,
			Platform: PlatformOpenAI,
			Type:     AccountTypeOAuth,
			Extra: map[string]any{
				codexWireTimezoneExtraKey:              "Europe/London",
				codexWireTimezoneResolvedExtraKey:      "America/Los_Angeles",
				codexWireTimezoneResolvedProxyExtraKey: "none",
				codexWireLocationCityExtraKey:          "Los Angeles",
				codexWireLocationRegionExtraKey:        "California",
				codexWireLocationCountryExtraKey:       "US",
			},
		}
		offAcc := &Account{
			ID:       107,
			Platform: PlatformOpenAI,
			Type:     AccountTypeOAuth,
			Extra: map[string]any{
				codexWireTimezoneExtraKey:              "off",
				codexWireTimezoneResolvedExtraKey:      "America/Los_Angeles",
				codexWireTimezoneResolvedProxyExtraKey: "none",
				codexWireLocationCityExtraKey:          "Los Angeles",
				codexWireLocationRegionExtraKey:        "California",
				codexWireLocationCountryExtraKey:       "US",
			},
		}
		repo := &stubDiagAccountRepo{accounts: map[int64]*Account{
			manualAcc.ID: manualAcc,
			offAcc.ID:    offAcc,
		}}
		svc := NewCodexWireDiagService(repo, proxyRepo, tlsSvc, settingSvc, cfgDefault)

		manualRes, err := svc.Preview(context.Background(), manualAcc.ID)
		require.NoError(t, err)
		require.Equal(t, "manual", manualRes.Geo.Mode)
		require.Equal(t, "Europe/London", manualRes.Geo.ManualTimezone)
		require.Equal(t, "Europe/London", manualRes.Geo.EffectiveTimezone)
		require.Equal(t, "America/Los_Angeles", manualRes.Geo.ResolvedTimezone)
		require.False(t, manualRes.Geo.UserLocationActive)

		offRes, err := svc.Preview(context.Background(), offAcc.ID)
		require.NoError(t, err)
		require.Equal(t, "off", offRes.Geo.Mode)
		require.Equal(t, "", offRes.Geo.ManualTimezone)
		require.Equal(t, "", offRes.Geo.EffectiveTimezone)
		require.Equal(t, "America/Los_Angeles", offRes.Geo.ResolvedTimezone)
		require.False(t, offRes.Geo.UserLocationActive)
	})

	t.Run("spark_shadow_account_inherits_parent_client_profile", func(t *testing.T) {
		parentID := int64(200)
		parent := &Account{
			ID:       parentID,
			Name:     "Parent Codex OAuth",
			Platform: PlatformOpenAI,
			Type:     AccountTypeOAuth,
			Extra: map[string]any{
				CodexClientProfileExtraKey: map[string]any{
					"client":      "desktop",
					"platform":    "macos",
					"versionMode": "latest",
				},
			},
		}
		shadow := &Account{
			ID:              201,
			Name:            "Spark Shadow",
			Platform:        PlatformOpenAI,
			Type:            AccountTypeOAuth,
			ParentAccountID: &parentID,
		}
		repo := &stubDiagAccountRepo{accounts: map[int64]*Account{
			parent.ID: parent,
			shadow.ID: shadow,
		}}
		svc := NewCodexWireDiagService(repo, proxyRepo, tlsSvc, settingSvc, cfgDefault)

		res, err := svc.Preview(context.Background(), shadow.ID)
		require.NoError(t, err)
		require.Equal(t, int64(201), res.AccountID)
		require.Equal(t, "Spark Shadow", res.AccountName)
		require.Equal(t, "account_preset", res.Identity.Source)
		require.Equal(t, "Codex Desktop", res.Identity.Originator)
		require.NotNil(t, res.Identity.ConfiguredProfile)
		require.Equal(t, "desktop", res.Identity.ConfiguredProfile.Client)
	})

	require.Equal(t, int32(0), outboundCalled.Load(), "preview must never make any outbound network calls")
}

func TestAdminService_UpdateAccount_PreservesCodexWireResolvedGeoKeys(t *testing.T) {
	proxyID := int64(5)
	proxyTag := "proxy:5|deadbeef"
	account := &Account{
		ID:       301,
		Name:     "Codex Account",
		Platform: PlatformOpenAI,
		Type:     AccountTypeOAuth,
		ProxyID:  &proxyID,
		Extra: map[string]any{
			codexWireTimezoneExtraKey:              "America/New_York",
			codexWireTimezoneResolvedExtraKey:      "America/Los_Angeles",
			codexWireTimezoneResolvedAtExtraKey:    "2026-12-11T08:55:00Z",
			codexWireTimezoneResolvedIPExtraKey:    "166.0.104.43",
			codexWireTimezoneResolvedProxyExtraKey: proxyTag,
			codexWireLocationCityExtraKey:          "Los Angeles",
			codexWireLocationRegionExtraKey:        "California",
			codexWireLocationCountryExtraKey:       "US",
		},
	}

	repo := &stubDiagAccountRepo{accounts: map[int64]*Account{account.ID: account}}
	adminSvc := &adminServiceImpl{accountRepo: repo}

	t.Run("omitted_resolved_geo_keys_are_preserved_from_db", func(t *testing.T) {
		updated, err := adminSvc.UpdateAccount(context.Background(), account.ID, &UpdateAccountInput{
			Extra: map[string]any{
				"codex_request_compression": true,
				codexWireTimezoneExtraKey:   "Asia/Tokyo",
			},
		})
		require.NoError(t, err)
		require.Equal(t, "Asia/Tokyo", updated.Extra[codexWireTimezoneExtraKey])
		require.Equal(t, true, updated.Extra["codex_request_compression"])
		require.Equal(t, "America/Los_Angeles", updated.Extra[codexWireTimezoneResolvedExtraKey])
		require.Equal(t, "2026-12-11T08:55:00Z", updated.Extra[codexWireTimezoneResolvedAtExtraKey])
		require.Equal(t, "166.0.104.43", updated.Extra[codexWireTimezoneResolvedIPExtraKey])
		require.Equal(t, proxyTag, updated.Extra[codexWireTimezoneResolvedProxyExtraKey])
		require.Equal(t, "Los Angeles", updated.Extra[codexWireLocationCityExtraKey])
		require.Equal(t, "California", updated.Extra[codexWireLocationRegionExtraKey])
		require.Equal(t, "US", updated.Extra[codexWireLocationCountryExtraKey])
	})

	t.Run("stale_or_forged_client_resolved_geo_keys_cannot_overwrite_db", func(t *testing.T) {
		updated, err := adminSvc.UpdateAccount(context.Background(), account.ID, &UpdateAccountInput{
			Extra: map[string]any{
				codexWireTimezoneResolvedExtraKey:      "Europe/Berlin",
				codexWireTimezoneResolvedAtExtraKey:    "2020-01-01T00:00:00Z",
				codexWireTimezoneResolvedIPExtraKey:    "1.2.3.4",
				codexWireTimezoneResolvedProxyExtraKey: "proxy:999|forged",
				codexWireLocationCityExtraKey:          "Berlin",
				codexWireLocationRegionExtraKey:        "Berlin",
				codexWireLocationCountryExtraKey:       "DE",
			},
		})
		require.NoError(t, err)
		require.Equal(t, "America/Los_Angeles", updated.Extra[codexWireTimezoneResolvedExtraKey])
		require.Equal(t, "2026-12-11T08:55:00Z", updated.Extra[codexWireTimezoneResolvedAtExtraKey])
		require.Equal(t, "166.0.104.43", updated.Extra[codexWireTimezoneResolvedIPExtraKey])
		require.Equal(t, proxyTag, updated.Extra[codexWireTimezoneResolvedProxyExtraKey])
		require.Equal(t, "Los Angeles", updated.Extra[codexWireLocationCityExtraKey])
		require.Equal(t, "California", updated.Extra[codexWireLocationRegionExtraKey])
		require.Equal(t, "US", updated.Extra[codexWireLocationCountryExtraKey])
	})
}
