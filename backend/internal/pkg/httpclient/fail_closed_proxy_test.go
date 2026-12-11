package httpclient

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Mirrors service.FailClosedProxyURL (kept literal to avoid an import cycle).
const failClosedProxyURL = "socks5h://127.0.0.1:1"

func TestFailClosedProxyNeverReachesTargetDirectly(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&hits, 1)
	}))
	defer srv.Close()

	for _, validate := range []bool{false, true} {
		client, err := GetClient(Options{
			ProxyURL:           failClosedProxyURL,
			Timeout:            3 * time.Second,
			ValidateResolvedIP: validate,
			AllowPrivateHosts:  false,
		})
		if err != nil {
			t.Fatalf("validate=%v: sentinel proxy must be accepted, got %v", validate, err)
		}
		resp, err := client.Get(srv.URL)
		if err == nil {
			_ = resp.Body.Close()
			t.Fatalf("validate=%v: request through fail-closed proxy unexpectedly succeeded", validate)
		}
	}
	if n := atomic.LoadInt32(&hits); n != 0 {
		t.Fatalf("target received %d direct request(s); fail-closed proxy leaked", n)
	}
}

func TestProxiedClientSkipsLocalDNSLookupButBlocksPrivateLiterals(t *testing.T) {
	originalValidate := validateResolvedIP
	defer func() { validateResolvedIP = originalValidate }()

	var dnsCalls int32
	validateResolvedIP = func(_ string) error {
		atomic.AddInt32(&dnsCalls, 1)
		return errors.New("local dns lookup must not run when proxy is configured")
	}

	// 1. Public domain through fail-closed proxy must NOT invoke local DNS
	// validation (e.g. local /etc/hosts blackholing must not break proxied calls)
	// and instead fail when dialing the sentinel proxy.
	client, err := GetClient(Options{
		ProxyURL:           failClosedProxyURL,
		Timeout:            2 * time.Second,
		ValidateResolvedIP: true,
		AllowPrivateHosts:  false,
	})
	if err != nil {
		t.Fatalf("GetClient failed: %v", err)
	}
	resp, err := client.Get("https://api.openai.com/v1/models")
	if err == nil {
		_ = resp.Body.Close()
		t.Fatal("expected sentinel proxy dial failure")
	}
	if strings.Contains(err.Error(), "host is not allowed") {
		t.Fatalf("public domain should fail at sentinel proxy dial, not host allowlist: %v", err)
	}
	if n := atomic.LoadInt32(&dnsCalls); n != 0 {
		t.Fatalf("expected 0 local DNS validation calls when proxy is configured, got %d", n)
	}

	// 2. Literal private/loopback/metadata hosts must still be rejected before
	// reaching the proxy (prevents proxy-side SSRF, including on redirects).
	var baseCalls int32
	base := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		atomic.AddInt32(&baseCalls, 1)
		if req.URL.Hostname() == "public.example.com" {
			h := make(http.Header)
			h.Set("Location", "http://169.254.169.254/latest/meta-data/")
			return &http.Response{
				StatusCode: http.StatusFound,
				Header:     h,
				Body:       io.NopCloser(strings.NewReader("")),
				Request:    req,
			}, nil
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader("ok")),
			Request:    req,
		}, nil
	})

	proxyValidated := newProxyValidatedTransport(base)
	for _, blocked := range []string{
		"http://127.0.0.1:8080/secret",
		"http://[::1]:8080/secret",
		"http://localhost/secret",
		"http://localhost./secret",
		"http://sub.localhost/secret",
		"http://169.254.169.254/latest/meta-data/",
		"http://10.0.0.1/internal",
	} {
		req, reqErr := http.NewRequest(http.MethodGet, blocked, nil)
		if reqErr != nil {
			t.Fatalf("NewRequest(%s): %v", blocked, reqErr)
		}
		if _, rtErr := proxyValidated.RoundTrip(req); rtErr == nil || !strings.Contains(rtErr.Error(), "host is not allowed") {
			t.Fatalf("expected %s to be blocked, got err=%v", blocked, rtErr)
		}
	}
	if n := atomic.LoadInt32(&baseCalls); n != 0 {
		t.Fatalf("blocked hosts should never hit base transport, got %d calls", n)
	}

	// 3. Redirect from a public domain to cloud metadata IP must also be blocked.
	redirectClient := &http.Client{Transport: proxyValidated}
	resp, err = redirectClient.Get("https://public.example.com/start")
	if err == nil {
		_ = resp.Body.Close()
		t.Fatal("expected redirect to metadata IP to be blocked")
	}
	if !strings.Contains(err.Error(), "host is not allowed") {
		t.Fatalf("expected host-not-allowed error on redirect, got: %v", err)
	}
	if n := atomic.LoadInt32(&baseCalls); n != 1 {
		t.Fatalf("expected only initial public request to hit base transport, got %d", n)
	}
}
