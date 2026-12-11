package admin

import (
	"bytes"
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

type stubDubiasProbeRunner struct {
	fn func(ctx context.Context, accountID int64, req service.DubiasProbeRequest) (*service.DubiasProbeResult, error)
}

func (s *stubDubiasProbeRunner) RunProbe(ctx context.Context, accountID int64, req service.DubiasProbeRequest) (*service.DubiasProbeResult, error) {
	return s.fn(ctx, accountID, req)
}

func TestDubiasProbeHandler_RunProbe(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("success with empty body", func(t *testing.T) {
		var gotAccountID int64
		var gotReq service.DubiasProbeRequest
		conf := 0.94
		h := &DubiasProbeHandler{
			probeSvc: &stubDubiasProbeRunner{
				fn: func(_ context.Context, accountID int64, req service.DubiasProbeRequest) (*service.DubiasProbeResult, error) {
					gotAccountID = accountID
					gotReq = req
					return &service.DubiasProbeResult{
						AccountID:       accountID,
						Decision:        "scored",
						Prediction:      "gpt-5.4",
						Confidence:      &conf,
						ValidChallenges: 3,
						TotalChallenges: 3,
					}, nil
				},
			},
		}

		r := gin.New()
		r.POST("/api/v1/admin/accounts/:id/dubias-probe", h.RunProbe)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/accounts/12/dubias-probe", nil)
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)
		require.Equal(t, int64(12), gotAccountID)
		require.Equal(t, service.DubiasProbeRequest{}, gotReq)
		require.Contains(t, rec.Body.String(), `"prediction":"gpt-5.4"`)
	})

	t.Run("forwards json params", func(t *testing.T) {
		var gotReq service.DubiasProbeRequest
		h := &DubiasProbeHandler{
			probeSvc: &stubDubiasProbeRunner{
				fn: func(_ context.Context, accountID int64, req service.DubiasProbeRequest) (*service.DubiasProbeResult, error) {
					gotReq = req
					return &service.DubiasProbeResult{AccountID: accountID, Decision: "partial"}, nil
				},
			},
		}
		r := gin.New()
		r.POST("/api/v1/admin/accounts/:id/dubias-probe", h.RunProbe)
		body, _ := json.Marshal(service.DubiasProbeRequest{
			Model:          "gpt-5.4",
			Protocol:       "responses",
			Count:          2,
			TokenizerProbe: true,
		})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/accounts/7/dubias-probe", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)
		require.Equal(t, "gpt-5.4", gotReq.Model)
		require.Equal(t, "responses", gotReq.Protocol)
		require.Equal(t, 2, gotReq.Count)
		require.True(t, gotReq.TokenizerProbe)
	})

	t.Run("status code mapping", func(t *testing.T) {
		cases := []struct {
			name     string
			path     string
			err      error
			wantCode int
		}{
			{"invalid id", "/api/v1/admin/accounts/abc/dubias-probe", nil, http.StatusBadRequest},
			{"busy", "/api/v1/admin/accounts/1/dubias-probe", service.ErrDubiasProbeBusy, http.StatusConflict},
			{"not found", "/api/v1/admin/accounts/1/dubias-probe", service.ErrAccountNotFound, http.StatusNotFound},
			{"invalid request", "/api/v1/admin/accounts/1/dubias-probe", service.ErrDubiasProbeInvalidRequest, http.StatusBadRequest},
			{"internal", "/api/v1/admin/accounts/1/dubias-probe", errors.New("boom"), http.StatusInternalServerError},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				h := &DubiasProbeHandler{
					probeSvc: &stubDubiasProbeRunner{
						fn: func(context.Context, int64, service.DubiasProbeRequest) (*service.DubiasProbeResult, error) {
							return nil, tc.err
						},
					},
				}
				r := gin.New()
				r.POST("/api/v1/admin/accounts/:id/dubias-probe", h.RunProbe)
				req := httptest.NewRequest(http.MethodPost, tc.path, nil)
				rec := httptest.NewRecorder()
				r.ServeHTTP(rec, req)
				require.Equal(t, tc.wantCode, rec.Code)
			})
		}
	})
}
