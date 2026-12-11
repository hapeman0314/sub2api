package service

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/proxyurl"
)

type guardProxyRepoStub struct {
	ProxyRepository
	proxy *Proxy
	err   error
	calls int
}

func (r *guardProxyRepoStub) GetByID(_ context.Context, _ int64) (*Proxy, error) {
	r.calls++
	return r.proxy, r.err
}

func TestAccountProxyURLFailClosed(t *testing.T) {
	id := int64(2)
	other := int64(3)
	good := &Proxy{ID: id, Protocol: "socks5h", Host: "proxy.internal", Port: 1080}

	cases := []struct {
		name    string
		account *Account
		want    string
	}{
		{"nil account", nil, ""},
		{"no proxy bound", &Account{ID: 1}, ""},
		{"bound and loaded", &Account{ID: 1, ProxyID: &id, Proxy: good}, "socks5h://proxy.internal:1080"},
		{"bound but not loaded", &Account{ID: 1, ProxyID: &id}, FailClosedProxyURL},
		{"bound but stale proxy id", &Account{ID: 1, ProxyID: &other, Proxy: good}, FailClosedProxyURL},
		{"hand-built proxy without id", &Account{ID: 1, ProxyID: &id, Proxy: &Proxy{Protocol: "http", Host: "p", Port: 1}}, "http://p:1"},
		{"bound but empty host", &Account{ID: 1, ProxyID: &id, Proxy: &Proxy{ID: id, Protocol: "socks5h", Port: 1080}}, FailClosedProxyURL},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := AccountProxyURLFailClosed(tc.account); got != tc.want {
				t.Fatalf("got %q want %q", got, tc.want)
			}
		})
	}
}

func TestResolveAccountProxyURLFailClosed(t *testing.T) {
	id := int64(2)
	other := int64(9)
	acc := &Account{ID: 24, ProxyID: &id}

	if got := ResolveAccountProxyURLFailClosed(context.Background(), &guardProxyRepoStub{}, &Account{ID: 1}); got != "" {
		t.Fatalf("unbound account: got %q", got)
	}
	ok := &guardProxyRepoStub{proxy: &Proxy{ID: id, Protocol: "socks5h", Host: "proxy.internal", Port: 1080}}
	if got := ResolveAccountProxyURLFailClosed(context.Background(), ok, acc); got != "socks5h://proxy.internal:1080" {
		t.Fatalf("healthy lookup: got %q", got)
	}
	for name, repo := range map[string]ProxyRepository{
		"lookup error":  &guardProxyRepoStub{err: errors.New("db down")},
		"not found":     &guardProxyRepoStub{err: ErrProxyNotFound},
		"nil proxy":     &guardProxyRepoStub{},
		"nil repo":      nil,
		"empty host":    &guardProxyRepoStub{proxy: &Proxy{ID: id, Protocol: "socks5h", Port: 1080}},
		"mismatched id": &guardProxyRepoStub{proxy: &Proxy{ID: other, Protocol: "socks5h", Host: "proxy.internal", Port: 1080}},
	} {
		if got := ResolveAccountProxyURLFailClosed(context.Background(), repo, acc); got != FailClosedProxyURL {
			t.Fatalf("%s: got %q, want fail-closed", name, got)
		}
	}
}

func TestFailClosedProxyURLIsUsableProxy(t *testing.T) {
	// The sentinel must be a syntactically valid proxy URL so that transports
	// accept it and then fail to dial, rather than rejecting it and some caller
	// treating the error as "no proxy".
	if FailClosedProxyURL == "" {
		t.Fatal("sentinel must not be empty")
	}
	trimmed, parsed, err := proxyurl.Parse(FailClosedProxyURL)
	if err != nil || parsed == nil || trimmed != FailClosedProxyURL {
		t.Fatalf("sentinel proxy URL must parse cleanly: trimmed=%q parsed=%v err=%v", trimmed, parsed, err)
	}
}

func TestLoadAccountProxyURLFailClosedCachesProxy(t *testing.T) {
	id := int64(2)
	acc := &Account{ID: 24, ProxyID: &id}
	repo := &guardProxyRepoStub{proxy: &Proxy{ID: id, Protocol: "socks5h", Host: "proxy.internal", Port: 1080}}

	for i := 0; i < 2; i++ {
		if got := LoadAccountProxyURLFailClosed(context.Background(), repo, acc); got != "socks5h://proxy.internal:1080" {
			t.Fatalf("call %d: got %q", i, got)
		}
	}
	if repo.calls != 1 {
		t.Fatalf("expected proxy to be cached after first lookup, got %d repo calls", repo.calls)
	}

	failing := &guardProxyRepoStub{err: errors.New("db down")}
	if got := LoadAccountProxyURLFailClosed(context.Background(), failing, &Account{ID: 1, ProxyID: &id}); got != FailClosedProxyURL {
		t.Fatalf("lookup error: got %q, want fail-closed", got)
	}
	if failing.calls != 1 {
		t.Fatalf("lookup error: expected a single repo call, got %d", failing.calls)
	}
}

func TestRedactProxyURLForLog(t *testing.T) {
	if got := redactProxyURLForLog(""); got != "" {
		t.Fatalf("empty: got %q", got)
	}
	if got := redactProxyURLForLog("socks5h://proxy.internal:1080"); got != "socks5h://proxy.internal:1080" {
		t.Fatalf("no creds: got %q", got)
	}
	got := redactProxyURLForLog("http://alice:super-secret@proxy.internal:8080")
	if strings.Contains(got, "super-secret") {
		t.Fatalf("password leaked in redacted proxy URL: %q", got)
	}
	if !strings.Contains(got, "proxy.internal:8080") {
		t.Fatalf("host missing from redacted proxy URL: %q", got)
	}
	if got := redactProxyURLForLog("://bad\nurl"); got != "<redacted>" {
		t.Fatalf("unparseable: got %q", got)
	}
}

func TestSanitizeUpstreamErrorMessageRedactsProxyQueryParam(t *testing.T) {
	raw := `Post "https://relay.example.com/v1/messages?beta=true&proxy=http%3A%2F%2Falice%3As3cr3t%40proxy.internal%3A8080": dial tcp: i/o timeout`
	safe := sanitizeUpstreamErrorMessage(raw)
	if strings.Contains(safe, "s3cr3t") || strings.Contains(safe, "alice") || strings.Contains(safe, "proxy.internal") {
		t.Fatalf("proxy query param leaked in sanitized error: %q", safe)
	}
	if !strings.Contains(safe, "&proxy=***\"") {
		t.Fatalf("expected redacted proxy query param, got: %q", safe)
	}
}

func TestBuildCustomRelayURLFailClosed(t *testing.T) {
	svc := &GatewayService{}
	proxyID := int64(7)
	otherID := int64(8)

	// Unbound account: direct relay URL without proxy query parameter.
	directURL, err := svc.buildCustomRelayURL("https://relay.example.com", "/v1/messages", &Account{ID: 1})
	if err != nil {
		t.Fatalf("unbound account unexpected err: %v", err)
	}
	if directURL != "https://relay.example.com/v1/messages?beta=true" {
		t.Fatalf("unbound account url=%q", directURL)
	}

	// Bound and loaded proxy: attaches proxy query parameter.
	proxiedAcc := &Account{
		ID:      2,
		ProxyID: &proxyID,
		Proxy:   &Proxy{ID: proxyID, Protocol: "http", Host: "proxy.internal", Port: 8080},
	}
	proxiedURL, err := svc.buildCustomRelayURL("https://relay.example.com", "/v1/messages", proxiedAcc)
	if err != nil {
		t.Fatalf("proxied account unexpected err: %v", err)
	}
	if !strings.Contains(proxiedURL, "&proxy=http%3A%2F%2Fproxy.internal%3A8080") {
		t.Fatalf("proxied account url=%q", proxiedURL)
	}

	// Bound proxy missing or stale: must fail closed before contacting relay.
	for name, acc := range map[string]*Account{
		"nil proxy": {ID: 3, ProxyID: &proxyID},
		"stale id": {
			ID:      4,
			ProxyID: &proxyID,
			Proxy:   &Proxy{ID: otherID, Protocol: "http", Host: "old.internal", Port: 8080},
		},
	} {
		gotURL, err := svc.buildCustomRelayURL("https://relay.example.com", "/v1/messages", acc)
		if err == nil {
			t.Fatalf("%s: expected fail-closed error, got url=%q", name, gotURL)
		}
		if strings.Contains(err.Error(), FailClosedProxyURL) {
			t.Fatalf("%s: error should not expose sentinel URL: %v", name, err)
		}
	}
}
