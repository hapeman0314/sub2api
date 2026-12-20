package service

import (
	"context"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/google/uuid"
	"github.com/tidwall/gjson"
)

// SetGroupAntiDistillationService installs the shared group protection service.
func (s *APIKeyService) SetGroupAntiDistillationService(protection *GroupAntiDistillationService) {
	s.groupAntiDistillation = protection
}

// CheckGroupAntiDistillation uses the effective customer billing group and
// never changes the upstream account state or routes to a more expensive group.
func (s *APIKeyService) CheckGroupAntiDistillation(ctx context.Context, key *APIKey) (time.Duration, error) {
	if s == nil || s.groupAntiDistillation == nil || key == nil || key.Group == nil || !SupportsGroupAntiDistillation(key.Group.Platform) {
		return 0, nil
	}
	return s.groupAntiDistillation.Check(ctx, GroupAntiDistillationScope{
		UserID:  key.UserID,
		GroupID: key.Group.ID,
		Model:   groupAntiDistillationModel(ctx),
	})
}

// ObserveClaudeGroupAntiDistillationUsage observes a completed non-streaming
// Anthropic text-generation request when explicit cache-read usage was reported.
func (s *APIKeyService) ObserveClaudeGroupAntiDistillationUsage(ctx context.Context, key *APIKey, account *Account, result *ForwardResult, forwardErr error, body []byte) {
	if s == nil || s.groupAntiDistillation == nil || key == nil || key.Group == nil || key.Group.Platform != PlatformAnthropic ||
		account == nil || account.Platform != PlatformAnthropic || result == nil || forwardErr != nil || result.Stream || result.ClientDisconnect ||
		!result.Usage.antiDistillationCacheKnown ||
		result.Usage.InputTokens+result.Usage.CacheReadInputTokens+result.Usage.CacheCreationInputTokens <= 0 ||
		result.ImageEndpoint || result.ImageCount > 0 || result.AudioUsage != nil || result.Usage.ImageOutputTokens > 0 ||
		!gjson.ValidBytes(body) || gjson.GetBytes(body, "stream").Bool() ||
		openAIGroupAntiDistillationRequestHasOpaqueHistory(body) || openAIGroupAntiDistillationRequestHasMedia(body) ||
		groupProtectionContentHasMedia(gjson.GetBytes(body, "system")) || groupProtectionContentHasMedia(gjson.GetBytes(body, "messages")) {
		return
	}
	model := groupAntiDistillationModel(ctx)
	if model == "" {
		model = strings.TrimSpace(result.Model)
	}
	startedAt, _ := ctx.Value(groupAntiDistillationRequestStartKey{}).(time.Time)
	if startedAt.IsZero() {
		startedAt, _ = ctx.Value(ctxkey.RequestStartTime).(time.Time)
	}
	if startedAt.IsZero() {
		startedAt = time.Now().Add(-result.Duration)
	}
	sampleCtx := WithGroupAntiDistillationRequestStart(context.WithoutCancel(ctx), startedAt)
	if result.antiDistillationRequestID == "" {
		result.antiDistillationRequestID = uuid.NewString()
	}
	s.groupAntiDistillation.Observe(sampleCtx, key, model, result.antiDistillationRequestID, result.Usage.CacheReadInputTokens)
}

func groupProtectionContentHasMedia(value gjson.Result) bool {
	if openAIGroupAntiDistillationContentHasMedia(value) {
		return true
	}
	if value.IsArray() {
		for _, part := range value.Array() {
			if groupProtectionContentHasMedia(part) {
				return true
			}
		}
	} else if value.IsObject() {
		switch value.Get("type").String() {
		case "document", "file", "input_file":
			return true
		}
		for _, field := range []string{"content", "output"} {
			if groupProtectionContentHasMedia(value.Get(field)) {
				return true
			}
		}
	}
	return false
}
