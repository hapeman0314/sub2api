package repository

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/imroc/req/v3"
	"github.com/stretchr/testify/require"
)

func TestOpenAIExcelOAuthClient_UsesUnifiedEndpointAndOmitsCodexHeaders(t *testing.T) {
	var seenQuery string
	var seenOriginator string
	var seenUserAgent string
	var seenScope string
	var seenClientID string
	var seenSecChUA string
	var seenSecFetchMode string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, r.ParseForm())
		seenQuery = r.URL.RawQuery
		seenOriginator = r.Header.Get("originator")
		seenUserAgent = r.Header.Get("User-Agent")
		seenScope = r.PostForm.Get("scope")
		seenClientID = r.PostForm.Get("client_id")
		seenSecChUA = r.Header.Get("Sec-Ch-Ua")
		seenSecFetchMode = r.Header.Get("Sec-Fetch-Mode")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"at_1","refresh_token":"rt_1","expires_in":3600}`))
	}))
	defer srv.Close()

	client := &openaiOAuthService{tokenURL: srv.URL + "/oauth/token"}

	// ExchangeCode for Excel client
	resp, err := client.ExchangeCode(context.Background(), "code1", "ver1", openai.ExcelRedirectURI, "", openai.ExcelClientID)
	require.NoError(t, err)
	require.Equal(t, "at_1", resp.AccessToken)
	require.Equal(t, "unified=true", seenQuery)
	require.Empty(t, seenOriginator)
	require.Contains(t, seenUserAgent, "Edg/")
	require.NotContains(t, seenUserAgent, "req/v3")
	require.Empty(t, seenSecChUA, "must not leak stale Chrome 120 Client Hints alongside Edge 134 UA")
	require.Empty(t, seenSecFetchMode, "must not leak navigate Sec-Fetch-Mode on OAuth form POST")
	require.Equal(t, openai.ExcelClientID, seenClientID)

	// RefreshTokenWithClientID for Excel client omits scope & originator
	resp, err = client.RefreshTokenWithClientID(context.Background(), "rt_old", "", openai.ExcelClientID)
	require.NoError(t, err)
	require.Equal(t, "at_1", resp.AccessToken)
	require.Equal(t, "unified=true", seenQuery)
	require.Empty(t, seenOriginator)
	require.Contains(t, seenUserAgent, "Edg/")
	require.NotContains(t, seenUserAgent, "req/v3")
	require.Empty(t, seenSecChUA)
	require.Empty(t, seenSecFetchMode)
	require.Empty(t, seenScope)
	require.Equal(t, openai.ExcelClientID, seenClientID)

	// RefreshTokenWithClientID for Codex client keeps scope & originator and no unified=true
	resp, err = client.RefreshTokenWithClientID(context.Background(), "rt_codex", "", openai.ClientID)
	require.NoError(t, err)
	require.Equal(t, "at_1", resp.AccessToken)
	require.Empty(t, seenQuery)
	require.NotEmpty(t, seenOriginator)
	require.Equal(t, openai.RefreshScopes, seenScope)
}

func TestOpenAIExcelOAuthClient_UsesChromeUTLSFingerprintOnHTTPS(t *testing.T) {
	var (
		mu       sync.Mutex
		captured *tls.ClientHelloInfo
		seenUA   string
	)
	certSrv := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	certs := certSrv.TLS.Certificates
	leafCert := certSrv.Certificate()
	certSrv.Close()

	serverTLS := &tls.Config{
		Certificates: certs,
		NextProtos:   []string{"h2", "http/1.1"},
	}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seenUA = r.Header.Get("User-Agent")
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"at_tls","refresh_token":"rt_tls","expires_in":3600}`))
	}))
	srv.EnableHTTP2 = true
	srv.TLS = &tls.Config{
		Certificates: certs,
		NextProtos:   []string{"h2", "http/1.1"},
		GetConfigForClient: func(chi *tls.ClientHelloInfo) (*tls.Config, error) {
			mu.Lock()
			copied := *chi
			copied.CipherSuites = append([]uint16(nil), chi.CipherSuites...)
			copied.SupportedProtos = append([]string(nil), chi.SupportedProtos...)
			captured = &copied
			mu.Unlock()
			return serverTLS, nil
		},
	}
	srv.StartTLS()
	defer srv.Close()

	importCheckClient, err := createOpenAIOAuthReqClient("", openai.ExcelClientID, srv.URL+"/oauth/token?unified=true")
	require.NoError(t, err)
	require.NotNil(t, importCheckClient.GetTransport().TLSHandshakeContext, "Excel OAuth client must configure uTLS browser handshake instead of Go stdlib crypto/tls")

	// Build an uncached private client using the exact production options so we
	// never mutate RootCAs on a globally shared req.Client.
	roots := x509.NewCertPool()
	roots.AddCert(leafCert)
	svc := &openaiOAuthService{
		tokenURL: srv.URL + "/oauth/token",
		clientFactory: func(proxyURL, clientID, targetURL string) (*req.Client, error) {
			c, err := newReqClient(openAIOAuthReqClientOptions(proxyURL, clientID, targetURL))
			if err != nil {
				return nil, err
			}
			c.GetTLSClientConfig().RootCAs = roots
			return c, nil
		},
	}
	resp, err := svc.RefreshTokenWithClientID(context.Background(), "rt_tls_old", "", openai.ExcelClientID)
	require.NoError(t, err)
	require.Equal(t, "at_tls", resp.AccessToken)

	mu.Lock()
	hello := captured
	ua := seenUA
	mu.Unlock()
	require.NotNil(t, hello, "HTTPS Excel OAuth request must complete uTLS handshake")
	require.Contains(t, ua, "Edg/")
	require.NotEmpty(t, hello.CipherSuites)
	// Chrome/Edge BoringSSL uTLS starts CipherSuites with a GREASE value (0x?a?a),
	// which Go's stdlib crypto/tls never emits.
	firstCipher := hello.CipherSuites[0]
	require.True(t, firstCipher&0x0f0f == 0x0a0a && firstCipher>>8 == firstCipher&0xff,
		"expected Chromium GREASE first cipher suite from uTLS, got 0x%04x", firstCipher)
}

func TestOpenAIExcelOAuthClient_RespectsConfiguredProxyInsteadOfBypassing(t *testing.T) {
	var directHits atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		directHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"leaked_direct","refresh_token":"rt","expires_in":3600}`))
	}))
	defer srv.Close()

	roots := x509.NewCertPool()
	roots.AddCert(srv.Certificate())

	svc := &openaiOAuthService{
		tokenURL: srv.URL + "/oauth/token",
		clientFactory: func(proxyURL, clientID, targetURL string) (*req.Client, error) {
			opts := openAIOAuthReqClientOptions(proxyURL, clientID, targetURL)
			require.False(t, opts.ForceHTTP2, "Excel OAuth must not force HTTP/2 because req/v3 EnableForceHTTP2 bypasses Transport.Proxy")
			c, err := newReqClient(opts)
			if err != nil {
				return nil, err
			}
			c.GetTLSClientConfig().RootCAs = roots
			return c, nil
		},
	}

	// Unreachable proxy must fail the request instead of bypassing directly to the TLS server.
	_, err := svc.RefreshTokenWithClientID(context.Background(), "rt_proxy", "http://127.0.0.1:1", openai.ExcelClientID)
	require.Error(t, err)
	require.Zero(t, directHits.Load(), "Excel OAuth must NEVER bypass configured proxy and dial target directly")
}
