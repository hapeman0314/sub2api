package middleware

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestGroupAntiDistillationMiddleware_ExemptsStreamingAndBlocksPausedNonStream(t *testing.T) {
	gin.SetMode(gin.TestMode)

	newRouter := func(pause time.Duration, platform string) *gin.Engine {
		r := gin.New()
		r.Use(func(c *gin.Context) {
			c.Set(string(ContextKeyAPIKey), &service.APIKey{
				ID:     1,
				UserID: 9,
				Group:  &service.Group{ID: 42, Platform: platform},
			})
			c.Next()
		})
		r.Use(GroupAntiDistillation(func(_ context.Context, _ *service.APIKey) (time.Duration, error) {
			return pause, nil
		}))
		okHandler := func(c *gin.Context) { c.String(http.StatusOK, "ok") }
		r.POST("/v1/responses", okHandler)
		r.POST("/v1/messages", okHandler)
		return r
	}

	// 1. Streaming request is always exempt even when paused.
	r := newRouter(2*time.Minute, service.PlatformOpenAI)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader([]byte(`{"model":"gpt-5.4","stream":true,"input":"hi"}`)))
	r.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)

	// 2. Non-streaming OpenAI request returns 429 + Retry-After when paused.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader([]byte(`{"model":"gpt-5.4","stream":false,"input":"hi"}`)))
	r.ServeHTTP(rec, req)
	require.Equal(t, http.StatusTooManyRequests, rec.Code)
	require.Equal(t, "120", rec.Header().Get("Retry-After"))
	require.Contains(t, rec.Body.String(), "group_anti_distillation_paused")

	// 3. Anthropic /v1/messages preserves type=error outer envelope.
	rAnth := newRouter(30*time.Second, service.PlatformAnthropic)
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader([]byte(`{"model":"claude-sonnet-4-5","messages":[]}`)))
	rAnth.ServeHTTP(rec, req)
	require.Equal(t, http.StatusTooManyRequests, rec.Code)
	require.Contains(t, rec.Body.String(), `"type":"error"`)
}
