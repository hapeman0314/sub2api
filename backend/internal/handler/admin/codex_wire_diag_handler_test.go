package admin

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type stubCodexWireDiagRunner struct {
	refreshFn func(ctx context.Context, accountID int64) (*service.CodexWireGeoRefreshResult, error)
	previewFn func(ctx context.Context, accountID int64) (*service.CodexWirePreviewResult, error)
}

func (s *stubCodexWireDiagRunner) RefreshGeo(ctx context.Context, accountID int64) (*service.CodexWireGeoRefreshResult, error) {
	return s.refreshFn(ctx, accountID)
}

func (s *stubCodexWireDiagRunner) Preview(ctx context.Context, accountID int64) (*service.CodexWirePreviewResult, error) {
	return s.previewFn(ctx, accountID)
}

func TestCodexWireDiagHandler_RefreshGeo(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("success_returns_exact_envelope", func(t *testing.T) {
		var gotAccountID int64
		h := &CodexWireDiagHandler{
			diagSvc: &stubCodexWireDiagRunner{
				refreshFn: func(_ context.Context, accountID int64) (*service.CodexWireGeoRefreshResult, error) {
					gotAccountID = accountID
					return &service.CodexWireGeoRefreshResult{
						AccountID:         accountID,
						Refreshed:         true,
						ResolvedTimezone:  "America/Los_Angeles",
						ResolvedIP:        "166.0.104.43",
						ResolvedAt:        "2026-12-11T08:55:00Z",
						LocationCity:      "Los Angeles",
						LocationRegion:    "California",
						LocationCountry:   "US",
						EffectiveTimezone: "America/Los_Angeles",
						TimezoneSource:    "auto_resolved",
					}, nil
				},
			},
		}

		r := gin.New()
		r.POST("/api/v1/admin/accounts/:id/codex-wire-geo/refresh", h.RefreshGeo)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/accounts/12/codex-wire-geo/refresh", nil)
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)
		require.Equal(t, int64(12), gotAccountID)

		var envelope struct {
			Code    int                               `json:"code"`
			Message string                            `json:"message"`
			Data    service.CodexWireGeoRefreshResult `json:"data"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &envelope))
		require.Equal(t, 0, envelope.Code)
		require.Equal(t, int64(12), envelope.Data.AccountID)
		require.True(t, envelope.Data.Refreshed)
		require.Equal(t, "America/Los_Angeles", envelope.Data.ResolvedTimezone)
		require.Equal(t, "auto_resolved", envelope.Data.TimezoneSource)
	})

	t.Run("status_code_mapping", func(t *testing.T) {
		cases := []struct {
			name     string
			path     string
			err      error
			wantCode int
		}{
			{"invalid_id", "/api/v1/admin/accounts/abc/codex-wire-geo/refresh", nil, http.StatusBadRequest},
			{"not_found", "/api/v1/admin/accounts/1/codex-wire-geo/refresh", service.ErrAccountNotFound, http.StatusNotFound},
			{"unsupported_account", "/api/v1/admin/accounts/1/codex-wire-geo/refresh", service.ErrCodexWireUnsupportedAccount, http.StatusBadRequest},
			{"geo_refresh_failed", "/api/v1/admin/accounts/1/codex-wire-geo/refresh", service.ErrCodexWireGeoRefreshFailed, http.StatusBadGateway},
			{"internal_error", "/api/v1/admin/accounts/1/codex-wire-geo/refresh", errors.New("db down"), http.StatusInternalServerError},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				h := &CodexWireDiagHandler{
					diagSvc: &stubCodexWireDiagRunner{
						refreshFn: func(context.Context, int64) (*service.CodexWireGeoRefreshResult, error) {
							return nil, tc.err
						},
					},
				}
				r := gin.New()
				r.POST("/api/v1/admin/accounts/:id/codex-wire-geo/refresh", h.RefreshGeo)
				req := httptest.NewRequest(http.MethodPost, tc.path, nil)
				rec := httptest.NewRecorder()
				r.ServeHTTP(rec, req)
				require.Equal(t, tc.wantCode, rec.Code)
				if tc.wantCode == http.StatusInternalServerError {
					require.NotContains(t, rec.Body.String(), "db down")
				}
			})
		}
	})
}

func TestCodexWireDiagHandler_Preview(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("success_returns_exact_envelope", func(t *testing.T) {
		var gotAccountID int64
		h := &CodexWireDiagHandler{
			diagSvc: &stubCodexWireDiagRunner{
				previewFn: func(_ context.Context, accountID int64) (*service.CodexWirePreviewResult, error) {
					gotAccountID = accountID
					return &service.CodexWirePreviewResult{
						AccountID:   accountID,
						AccountName: "acct-1",
						Platform:    service.PlatformOpenAI,
						Type:        service.AccountTypeOAuth,
						TLS: service.CodexWireTLSPreview{
							Enabled:          true,
							ProfileName:      "Built-in Codex (rustls)",
							Source:           "builtin_codex_rustls",
							ALPN:             []string{"h2", "http/1.1"},
							CipherSuiteCount: 9,
							CurveCount:       3,
							WSProfileName:    "Built-in Codex WS (rustls)",
							HTTP2Enabled:     true,
						},
						Identity: service.CodexWireIdentityPreview{
							UserAgent:        "codex_cli_rs/0.175.0",
							Originator:       "codex_cli_rs",
							Version:          "0.175.0",
							Source:           "default_cli",
							SyncedCLIVersion: "0.175.0",
						},
						Compression: service.CodexWireCompressionPreview{
							Enabled:     true,
							Encoding:    "zstd",
							FrameHeader: "28 b5 2f fd 00 58",
						},
						Geo: service.CodexWireGeoPreview{
							Mode:               "auto",
							EffectiveTimezone:  "America/Los_Angeles",
							ResolvedTimezone:   "America/Los_Angeles",
							ResolvedIP:         "166.0.104.43",
							UserLocationActive: true,
							ProxyBound:         true,
							ProxyScheme:        "socks5",
						},
						FingerprintMode:             "off",
						ChatCompatIdentitySynthesis: true,
					}, nil
				},
			},
		}

		r := gin.New()
		r.GET("/api/v1/admin/accounts/:id/codex-wire-preview", h.Preview)
		req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/accounts/42/codex-wire-preview", nil)
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)
		require.Equal(t, int64(42), gotAccountID)

		var envelope struct {
			Code int                            `json:"code"`
			Data service.CodexWirePreviewResult `json:"data"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &envelope))
		require.Equal(t, 0, envelope.Code)
		require.Equal(t, int64(42), envelope.Data.AccountID)
		require.Equal(t, "builtin_codex_rustls", envelope.Data.TLS.Source)
		require.Equal(t, "28 b5 2f fd 00 58", envelope.Data.Compression.FrameHeader)
		require.True(t, envelope.Data.ChatCompatIdentitySynthesis)
	})

	t.Run("status_code_mapping", func(t *testing.T) {
		cases := []struct {
			name     string
			path     string
			err      error
			wantCode int
		}{
			{"invalid_id", "/api/v1/admin/accounts/0/codex-wire-preview", nil, http.StatusBadRequest},
			{"not_found", "/api/v1/admin/accounts/1/codex-wire-preview", service.ErrAccountNotFound, http.StatusNotFound},
			{"unsupported_account", "/api/v1/admin/accounts/1/codex-wire-preview", service.ErrCodexWireUnsupportedAccount, http.StatusBadRequest},
			{"internal_error", "/api/v1/admin/accounts/1/codex-wire-preview", errors.New("boom"), http.StatusInternalServerError},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				h := &CodexWireDiagHandler{
					diagSvc: &stubCodexWireDiagRunner{
						previewFn: func(context.Context, int64) (*service.CodexWirePreviewResult, error) {
							return nil, tc.err
						},
					},
				}
				r := gin.New()
				r.GET("/api/v1/admin/accounts/:id/codex-wire-preview", h.Preview)
				req := httptest.NewRequest(http.MethodGet, tc.path, nil)
				rec := httptest.NewRecorder()
				r.ServeHTTP(rec, req)
				require.Equal(t, tc.wantCode, rec.Code)
				if tc.wantCode == http.StatusInternalServerError {
					require.NotContains(t, rec.Body.String(), "boom")
				}
			})
		}
	})
}
