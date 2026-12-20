package middleware

import (
	"context"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/httputil"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

type groupAntiDistillationChecker func(context.Context, *service.APIKey) (time.Duration, error)

var antiDistillationJSONRoutes = map[string]bool{
	"/v1/responses":                true,
	"/responses":                   true,
	"/backend-api/codex/responses": true,
	"/v1/chat/completions":         true,
	"/chat/completions":            true,
	"/v1/messages":                 true,
	"/messages":                    true,
}

func GroupAntiDistillation(check groupAntiDistillationChecker) gin.HandlerFunc {
	return func(c *gin.Context) {
		key, ok := GetAPIKeyFromContext(c)
		if !ok || key == nil || key.Group == nil || !service.SupportsGroupAntiDistillation(key.Group.Platform) || check == nil || !isAntiDistillationGeneration(c) {
			c.Next()
			return
		}
		body, err := httputil.ReadLenientJSONRequestBodyWithPrealloc(c.Request, 0)
		if err != nil {
			// Leave body read/size errors to downstream handlers.
			c.Next()
			return
		}
		// Invalid requests retain the normal handler error. Streaming requests
		// (and WebSocket upgrades, which use GET) are always exempt.
		if !gjson.ValidBytes(body) || gjson.GetBytes(body, "stream").Bool() {
			c.Next()
			return
		}
		model := gjson.GetBytes(body, "model")
		if model.Type != gjson.String || strings.TrimSpace(model.String()) == "" {
			c.Next()
			return
		}
		ctx := service.WithGroupAntiDistillationRequestStart(c.Request.Context(), time.Now())
		ctx = service.WithGroupAntiDistillationModel(ctx, model.String())
		bounded, cancel := context.WithTimeout(ctx, 2*time.Second)
		remaining, checkErr := check(bounded, key)
		cancel()
		if checkErr != nil {
			slog.Warn("group anti-distillation admission unavailable", "group_id", key.Group.ID)
		}
		if checkErr == nil && remaining > 0 {
			service.MarkOpsClientBusinessLimited(c, service.OpsClientBusinessLimitedReasonLocalPolicyDenied)
			c.Header("Retry-After", strconv.Itoa(int(math.Ceil(remaining.Seconds()))))
			payload := gin.H{"error": gin.H{
				"type":    "rate_limit_error",
				"code":    "group_anti_distillation_paused",
				"message": "此分组和模型的零缓存保护已暂停非流式新请求，流式请求仍可使用；请按 Retry-After 等待恢复，此信号不代表已认定蒸馏。",
			}}
			if strings.HasSuffix(strings.TrimSuffix(c.Request.URL.Path, "/"), "/messages") {
				payload["type"] = "error"
			}
			c.AbortWithStatusJSON(http.StatusTooManyRequests, payload)
			return
		}
		c.Request = c.Request.WithContext(ctx)
		c.Next()
	}
}

func isAntiDistillationGeneration(c *gin.Context) bool {
	if c == nil || c.Request == nil {
		return false
	}
	return c.Request.Method == http.MethodPost && antiDistillationJSONRoutes[c.FullPath()]
}
