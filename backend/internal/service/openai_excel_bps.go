package service

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/Wei-Shaw/sub2api/internal/service/basispoints"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

var (
	excelBPSReplay  basispoints.ReplayCache
	excelBPSCatalog basispoints.CatalogCache
)

type excelBPSForwardError struct {
	code string
}

func (e *excelBPSForwardError) Error() string {
	return e.code
}

func excelBPSAccountID(account *Account, accessToken string) string {
	if account != nil {
		if accountID := strings.TrimSpace(account.GetChatGPTAccountID()); accountID != "" {
			return accountID
		}
	}
	if accessToken == "" {
		return ""
	}
	claims, err := openai.DecodeIDToken(accessToken)
	if err != nil {
		return ""
	}
	if claims.OpenAIAuth != nil {
		if id := strings.TrimSpace(claims.OpenAIAuth.ChatGPTAccountID); id != "" {
			return id
		}
	}
	return strings.TrimSpace(claims.SID)
}

func excelBPSUserIDFromToken(accessToken string) string {
	claims, err := openai.DecodeIDToken(accessToken)
	if err != nil || claims.OpenAIAuth == nil {
		return ""
	}
	userID := strings.TrimSpace(claims.OpenAIAuth.ChatGPTUserID)
	if userID == "" {
		userID = strings.TrimSpace(claims.OpenAIAuth.UserID)
	}
	if userID == "" || strings.ContainsAny(userID, "\r\n") {
		return ""
	}
	return userID
}

func newExcelBPSRequest(ctx context.Context, body []byte, token, accountID string) (*http.Request, error) {
	return newExcelBPSRequestTo(ctx, basispoints.ResponsesURL, "text/event-stream", body, token, accountID)
}

const excelBPSDefaultUserAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/134.0.0.0 Safari/537.36 Edg/134.0.0.0"

func newExcelBPSRequestTo(ctx context.Context, targetURL, accept string, body []byte, token, accountID string) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header = http.Header{
		"Authorization":           {"Bearer " + token},
		"Chatgpt-Account-Id":      {accountID},
		"X-Openai-Account-Id":     {accountID},
		"X-Basispoints-Auth-Mode": {"chatgpt"},
		"Content-Type":            {"application/json"},
		"Accept":                  {accept},
		"Accept-Language":         {"en-US,en;q=0.9"},
		"Origin":                  {"https://bps.openai.com"},
		"User-Agent":              {excelBPSDefaultUserAgent},
		"X-Openai-Internal-Basispoints-Client-Product":       {"basispoints-excel-plugin"},
		"X-Openai-Internal-Basispoints-Client-Agent-Profile": {"excel"},
	}
	if userID := excelBPSUserIDFromToken(token); userID != "" {
		req.Header.Set("X-Openai-Account-User-Id", userID)
	}
	return req, nil
}

func resolveExcelBPSScope(c *gin.Context, account *Account, body []byte) string {
	var id string
	if c != nil {
		for _, hdr := range []string{"session_id", "conversation_id", "x-session-id"} {
			if v := strings.TrimSpace(c.GetHeader(hdr)); v != "" {
				id = v
				break
			}
		}
	}
	if id == "" {
		for _, path := range []string{"prompt_cache_key", "metadata.session_id", "metadata.conversation_id"} {
			if v := strings.TrimSpace(gjson.GetBytes(body, path).String()); v != "" {
				id = v
				break
			}
		}
	}
	if id == "" {
		return ""
	}
	if account != nil && account.ID > 0 {
		return "acct:" + strconv.FormatInt(account.ID, 10) + ":" + id
	}
	return id
}

func isExcelBPSInvalidEncryptedContent(raw []byte) bool {
	if len(raw) == 0 {
		return false
	}
	code := strings.ToLower(strings.TrimSpace(gjson.GetBytes(raw, "error.code").String()))
	if strings.Contains(code, "encrypted_content") {
		return true
	}
	msg := strings.ToLower(strings.TrimSpace(gjson.GetBytes(raw, "error.message").String()))
	return strings.Contains(msg, "encrypted_content") || strings.Contains(msg, "encrypted content")
}

func stripExcelBPSOpaqueReasoningItems(raw []byte) ([]byte, bool) {
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil || doc == nil {
		return nil, false
	}
	items, ok := doc["input"].([]any)
	if !ok || len(items) == 0 {
		return nil, false
	}
	filtered := make([]any, 0, len(items))
	removed := false
	for _, rawItem := range items {
		item, ok := rawItem.(map[string]any)
		if ok {
			itemType, _ := item["type"].(string)
			if itemType == "reasoning" {
				if enc, hasEnc := item["encrypted_content"]; hasEnc && enc != nil && enc != "" {
					removed = true
					continue
				}
			}
		}
		filtered = append(filtered, rawItem)
	}
	if !removed {
		return nil, false
	}
	doc["input"] = filtered
	out, err := json.Marshal(doc)
	if err != nil {
		return nil, false
	}
	return out, true
}

func (s *OpenAIGatewayService) excelBPSResponsesURL() string {
	return basispoints.ResponsesURL
}

// forwardExcelBPS adapts a standard OpenAI Responses request onto the official
// Excel/BPS endpoint (https://bps.openai.com/basispoints/api/responses) while
// inheriting the account's Adaptive Weighted Proxy Pool and OAuth lifecycle.
func (s *OpenAIGatewayService) forwardExcelBPS(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	body []byte,
	route openAIProxyRoute,
	triedProxyIDs map[int64]struct{},
	allowProxyRetry bool,
) (*OpenAIForwardResult, error) {
	start := time.Now()
	outputSizeBefore := OpenAICompactKeepaliveAdjustedWrittenSize(c)
	SetActualOpenAIUpstreamEndpoint(c, "/basispoints/api/responses")

	fail := func(status int, code, message string, param ...string) (*OpenAIForwardResult, error) {
		committed := StopOpenAICompactSSEKeepaliveCommitted(c)
		MarkResponseCommitted(c)
		if committed {
			writeOpenAICompactSSEFailureMessage(c, status, code, message)
		} else {
			errorType := "invalid_request_error"
			if status >= 500 {
				errorType = "server_error"
			}
			errorBody := gin.H{"type": errorType, "code": code, "message": message}
			if len(param) > 0 && param[0] != "" {
				errorBody["param"] = param[0]
			}
			c.JSON(status, gin.H{"error": errorBody})
		}
		return nil, &excelBPSForwardError{code: code}
	}

	originalModel := gjson.GetBytes(body, "model").String()
	model := account.GetMappedModel(originalModel)
	stream := gjson.GetBytes(body, "stream").Bool()

	var err error
	body, err = sjson.SetBytes(body, "model", model)
	if err != nil {
		return fail(http.StatusBadRequest, "basispoints_request_invalid", "Invalid model request")
	}

	// Best-effort strip historical encrypted sub-agent content that cannot cross
	// from native Codex into Excel/BPS.
	if stripped, stripErr := basispoints.StripEncryptedContent(body); stripErr == nil {
		body = stripped
	}

	scope := resolveExcelBPSScope(c, account, body)
	var replay *basispoints.ReplayCache
	var catalog *basispoints.CatalogCache
	if scope != "" {
		replay = &excelBPSReplay
		catalog = &excelBPSCatalog
	}

	upstreamBody, bridge, err := basispoints.PrepareWithCatalog(body, scope, replay, catalog)
	if err != nil {
		var schemaErr *basispoints.ToolSchemaValidationError
		if errors.As(err, &schemaErr) {
			return fail(http.StatusBadRequest, "basispoints_request_invalid", schemaErr.Error(), schemaErr.Path)
		}
		var contentErr *basispoints.ContentValidationError
		if errors.As(err, &contentErr) {
			return fail(http.StatusBadRequest, "basispoints_request_invalid", err.Error(), contentErr.Path)
		}
		return fail(http.StatusBadRequest, "basispoints_request_invalid", err.Error())
	}

	token, _, err := s.GetAccessToken(ctx, account)
	if err != nil {
		return fail(http.StatusBadGateway, "basispoints_auth_unavailable", "Excel OAuth credential is unavailable")
	}
	accountID := excelBPSAccountID(account, token)
	if accountID == "" {
		return fail(http.StatusBadRequest, "basispoints_account_id_missing", "Excel BPS requires chatgpt_account_id")
	}

	requestCtx := WithHTTPUpstreamRedirectsDisabled(WithHTTPUpstreamProfile(ctx, HTTPUpstreamProfileOpenAI))
	targetURL := s.excelBPSResponsesURL()
	req, err := newExcelBPSRequestTo(requestCtx, targetURL, "text/event-stream", upstreamBody, token, accountID)
	if err != nil {
		return fail(http.StatusInternalServerError, "basispoints_request_build_failed", "Failed to build Excel BPS request")
	}

	sent := time.Now()
	resp, err := s.doOpenAIUpstreamOnRoute(requestCtx, req, route, account)
	if err != nil {
		if retrySig := s.handleOpenAIProxyTransportFailure(ctx, c, account, route, triedProxyIDs, outputSizeBefore, allowProxyRetry, err); retrySig != nil {
			return nil, retrySig
		}
		if ctx.Err() != nil {
			MarkResponseCommitted(c)
			return nil, context.Canceled
		}
		return fail(http.StatusBadGateway, "basispoints_transport_error", "Excel BPS upstream connection failed")
	}
	defer func() {
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
	}()

	// Retry once on HTTP 400 invalid_encrypted_content by dropping opaque
	// reasoning items from the prepared wire body.
	if resp.StatusCode == http.StatusBadRequest {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 512<<10))
		if isExcelBPSInvalidEncryptedContent(raw) {
			if retryBody, ok := stripExcelBPSOpaqueReasoningItems(upstreamBody); ok {
				_ = resp.Body.Close()
				retryReq, reqErr := newExcelBPSRequestTo(requestCtx, targetURL, "text/event-stream", retryBody, token, accountID)
				if reqErr == nil {
					sent = time.Now()
					retryResp, retryErr := s.doOpenAIUpstreamOnRoute(requestCtx, retryReq, route, account)
					if retryErr != nil {
						return fail(http.StatusBadGateway, "basispoints_transport_error", "Excel BPS recovery connection failed")
					}
					resp = retryResp
					upstreamBody = retryBody
				}
			} else {
				resp.Body = io.NopCloser(bytes.NewReader(raw))
			}
		} else {
			resp.Body = io.NopCloser(bytes.NewReader(raw))
		}
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 512<<10))
		if resp.StatusCode == http.StatusTooManyRequests {
			return nil, &UpstreamFailoverError{
				StatusCode:      http.StatusTooManyRequests,
				ResponseBody:    raw,
				ResponseHeaders: resp.Header.Clone(),
			}
		}
		if resp.StatusCode == http.StatusUnauthorized {
			return fail(http.StatusUnauthorized, "basispoints_upstream_error", "Excel BPS authentication failed")
		}
		errCode := strings.TrimSpace(gjson.GetBytes(raw, "error.code").String())
		if errCode == "" {
			errCode = "basispoints_upstream_error"
		}
		errMsg := strings.TrimSpace(gjson.GetBytes(raw, "error.message").String())
		if errMsg == "" {
			errMsg = fmt.Sprintf("Excel BPS rejected request with HTTP %d", resp.StatusCode)
		}
		return fail(resp.StatusCode, errCode, truncateString(errMsg, 1024))
	}

	s.recordOpenAIProxyTransportSuccessWithLatency(route, time.Since(sent))
	s.UpdateCodexUsageSnapshotFromHeaders(ctx, account.ID, resp.Header)

	repairUpstreamBody := upstreamBody
	converted := bridge.StreamWithRepairs(requestCtx, resp.Body, func(repairCtx context.Context, failed map[string]any, validation error) (map[string]any, error) {
		correctedBody, buildErr := basispoints.BuildToolRepairRequest(repairUpstreamBody, failed, validation)
		if buildErr != nil {
			return nil, buildErr
		}
		repairReq, reqErr := newExcelBPSRequestTo(repairCtx, targetURL, "text/event-stream", correctedBody, token, accountID)
		if reqErr != nil {
			return nil, reqErr
		}
		repairResp, doErr := s.doOpenAIUpstreamOnRoute(repairCtx, repairReq, route, account)
		if doErr != nil {
			return nil, fmt.Errorf("excel BPS tool repair connection failed: %w", doErr)
		}
		defer func() { _ = repairResp.Body.Close() }()
		if repairResp.StatusCode < 200 || repairResp.StatusCode >= 300 {
			return nil, fmt.Errorf("excel BPS tool repair returned HTTP %d", repairResp.StatusCode)
		}
		s.UpdateCodexUsageSnapshotFromHeaders(repairCtx, account.ID, repairResp.Header)
		repairUpstreamBody = correctedBody
		return basispoints.ReadToolRepairResponse(repairResp.Body)
	}, func(repairCtx context.Context) (io.ReadCloser, error) {
		repairBody, buildErr := basispoints.RepairRequest(repairUpstreamBody)
		if buildErr != nil {
			return nil, buildErr
		}
		repairReq, reqErr := newExcelBPSRequestTo(repairCtx, targetURL, "text/event-stream", repairBody, token, accountID)
		if reqErr != nil {
			return nil, reqErr
		}
		repairResp, doErr := s.doOpenAIUpstreamOnRoute(repairCtx, repairReq, route, account)
		if doErr != nil {
			return nil, fmt.Errorf("excel BPS unknown tool repair connection failed: %w", doErr)
		}
		if repairResp.StatusCode < 200 || repairResp.StatusCode >= 300 {
			_ = repairResp.Body.Close()
			return nil, fmt.Errorf("excel BPS unknown tool repair returned HTTP %d", repairResp.StatusCode)
		}
		s.UpdateCodexUsageSnapshotFromHeaders(repairCtx, account.ID, repairResp.Header)
		return repairResp.Body, nil
	})
	defer func() { _ = converted.Close() }()

	effort := bridge.Effort
	requestedEffort := bridge.RequestedEffort
	result := &OpenAIForwardResult{
		Model:            originalModel,
		UpstreamModel:    model,
		UpstreamEndpoint: "/basispoints/api/responses",
		Stream:           stream,
		ReasoningEffort:  &effort,
		ServiceTier:      extractOpenAIServiceTierFromBody(upstreamBody),
		RequestID:        resp.Header.Get("x-request-id"),
	}
	if requestedEffort != "" {
		result.RequestedReasoningEffort = &requestedEffort
	}

	if stream {
		c.Header("Content-Type", "text/event-stream")
		c.Header("Cache-Control", "no-cache")
		c.Header("X-Accel-Buffering", "no")
	}

	ttftMode := s.openAITTFTMode(ctx)
	scanner := bufio.NewScanner(converted)
	scanner.Buffer(make([]byte, 64*1024), 16*1024*1024)

	var completed []byte
	var upstreamFailure *basispoints.UpstreamFailure
	terminal := ""

	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "data: ") {
			payload := []byte(strings.TrimPrefix(line, "data: "))
			kind := gjson.GetBytes(payload, "type").String()
			s.parseSSEUsageBytes(payload, &result.Usage)
			if result.FirstTokenMs == nil && openAIStreamDataStartsTTFT(string(payload), kind, false, ttftMode) {
				ms := int(time.Since(start).Milliseconds())
				result.FirstTokenMs = &ms
			}
			switch kind {
			case "response.completed", "response.failed", "response.cancelled", "response.incomplete", "error":
				terminal = kind
				completed = []byte(gjson.GetBytes(payload, "response").Raw)
				result.ResponseID = gjson.GetBytes(payload, "response.id").String()
				if obsModel := strings.TrimSpace(gjson.GetBytes(payload, "response.model").String()); obsModel != "" {
					result.UpstreamResponseModel = obsModel
				}
				result.UpstreamTerminalEvent = kind
				upstreamFailure = basispoints.ParseNormalizedUpstreamFailure(payload)
			}
		}
		if stream {
			if _, writeErr := c.Writer.WriteString(line + "\n"); writeErr != nil {
				result.Duration = time.Since(start)
				return result, writeErr
			}
			if line == "" {
				c.Writer.Flush()
			}
		}
	}

	result.Duration = time.Since(start)
	if scanErr := scanner.Err(); scanErr != nil || terminal == "" {
		if ctx.Err() != nil {
			MarkResponseCommitted(c)
			return result, ctx.Err()
		}
		MarkResponseCommitted(c)
		if stream {
			_, _ = c.Writer.WriteString("event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"status\":\"failed\",\"error\":{\"type\":\"server_error\",\"code\":\"basispoints_stream_incomplete\",\"message\":\"Upstream stream ended before completion\"}}}\n\n")
			c.Writer.Flush()
		} else {
			c.JSON(http.StatusBadGateway, gin.H{"error": gin.H{
				"type":    "server_error",
				"code":    "basispoints_stream_incomplete",
				"message": "Excel BPS stream ended before completion",
			}})
		}
		return result, fmt.Errorf("excel BPS stream incomplete")
	}

	if terminal != "response.completed" {
		MarkResponseCommitted(c)
	}

	if !stream {
		if upstreamFailure != nil {
			if StopOpenAICompactSSEKeepaliveCommitted(c) {
				writeOpenAICompactSSEFailureMessage(c, upstreamFailure.Status, upstreamFailure.Code, upstreamFailure.Message)
			} else {
				c.JSON(upstreamFailure.Status, gin.H{"error": gin.H{
					"type":    upstreamFailure.Type,
					"code":    upstreamFailure.Code,
					"message": upstreamFailure.Message,
				}})
			}
			return result, &excelBPSForwardError{code: upstreamFailure.Code}
		}
		if len(completed) == 0 {
			return fail(http.StatusBadGateway, "basispoints_empty_response", "Excel BPS returned empty terminal response")
		}
		StopOpenAICompactSSEKeepaliveCommitted(c)
		c.Data(http.StatusOK, "application/json", completed)
	}

	return result, nil
}
