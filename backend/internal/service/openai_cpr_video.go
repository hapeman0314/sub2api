package service

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/klauspost/compress/zstd"
	"github.com/tidwall/gjson"
)

const (
	cprNativeVideoFilesPathPrefix   = "/v1/openai/backend-api"
	cprNativeVideoSessionPrefix     = "cpr-native-video:v1:"
	cprVideoFileBindingTTL          = 6 * time.Hour
	cprVideoFileBindingWriteTimeout = 5 * time.Second
	maxCPRVideoFileIDLen            = 256
)

var (
	// ErrCPRVideoInvalidRequest 表示原生视频控制面请求体或 MCP tools/call 参数非法。
	ErrCPRVideoInvalidRequest = errors.New("invalid cpr video request")
	// ErrCPRVideoFileUnavailable 表示视频文件未在本站登记、已过期、不属于当前 API Key，
	// 或原创建 CPR 账号已停用/移出分组（与上游 CPR 的 400 video_file_unavailable 对齐）。
	ErrCPRVideoFileUnavailable = errors.New("cpr video file unavailable")
	// ErrCPRVideoFileBindingUnavailable 表示外部归属缓存（Redis）读写失败，必须 fail-closed 拒绝，
	// 防止创建出未登记归属的文件或将文件操作路由到错误的 CPR 账号。
	ErrCPRVideoFileBindingUnavailable = errors.New("cpr video file binding storage unavailable")
)

type cprVideoFileBindingEntry struct {
	accountID int64
	expiresAt time.Time
}

func (e cprVideoFileBindingEntry) sessionExpiresAt() time.Time { return e.expiresAt }
func (e cprVideoFileBindingEntry) sessionCost() int            { return 64 }
func (e cprVideoFileBindingEntry) cloneSessionValue() sessionMemoryValue {
	return e
}

// CPRNativeVideoForwardOptions 配置一次 CPR 原生视频控制面请求的中继与归属绑定行为。
type CPRNativeVideoForwardOptions struct {
	GroupID              *int64
	APIKeyID             int64
	RequestedModel       string
	CaptureCreatedFileID bool
	AllowStream          bool
}

// CPRNativeVideoForwardResult 记录一次成功的 CPR 原生视频控制请求转发结果。
type CPRNativeVideoForwardResult struct {
	StatusCode    int
	CreatedFileID string
}

// ValidateCPRVideoFileID 使用封闭白名单校验视频文件 ID（[a-zA-Z0-9._-]，禁止 . / ..），
// 阻断路径穿越、编码混淆、空白与查询注入。
func ValidateCPRVideoFileID(id string) bool {
	if len(id) == 0 || len(id) > maxCPRVideoFileIDLen {
		return false
	}
	if id == "." || id == ".." || strings.Contains(id, "..") {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		isAlphaNum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		if !isAlphaNum && c != '.' && c != '_' && c != '-' {
			return false
		}
	}
	return true
}

// normalizeCPRNativeVideoTargetPath 将入站的 CPR 原生视频路径或 ChatGPT backend-api 别名
// 统一映射为 CPR 网关规范路径（/v1/openai/backend-api/...）。
// 返回 (targetPath, matched, err)：仅当入站属于原生视频前缀时 matched=true。
func normalizeCPRNativeVideoTargetPath(rawPath string) (string, bool, error) {
	var rest string
	switch {
	case strings.HasPrefix(rawPath, "/v1/openai/backend-api/"):
		rest = strings.TrimPrefix(rawPath, "/v1/openai/backend-api")
	case strings.HasPrefix(rawPath, "/backend-api/"):
		candidate := strings.TrimPrefix(rawPath, "/backend-api")
		if candidate != "/files" && candidate != "/ps/mcp" &&
			(!strings.HasPrefix(candidate, "/files/") || !strings.HasSuffix(candidate, "/uploaded")) {
			return "", false, nil
		}
		rest = candidate
	default:
		return "", false, nil
	}

	switch rest {
	case "/files":
		return cprNativeVideoFilesPathPrefix + "/files", true, nil
	case "/ps/mcp":
		return cprNativeVideoFilesPathPrefix + "/ps/mcp", true, nil
	default:
		if strings.HasPrefix(rest, "/files/") && strings.HasSuffix(rest, "/uploaded") {
			fileID := strings.TrimSuffix(strings.TrimPrefix(rest, "/files/"), "/uploaded")
			if !ValidateCPRVideoFileID(fileID) {
				return "", true, fmt.Errorf("invalid cpr video file_id")
			}
			return cprNativeVideoFilesPathPrefix + "/files/" + fileID + "/uploaded", true, nil
		}
		return "", true, fmt.Errorf("unsupported cpr native video endpoint")
	}
}

// ParseCPRNativeVideoMCPRequest 严格 fail-closed 校验并解析 MCP JSON-RPC 2.0 请求体。
//   - 仅接受顶层 JSON 对象（拒绝批量数组、非对象 JSON）。
//   - 放行标准发现/生命周期方法（initialize / notifications/initialized / notifications/cancelled / ping / tools/list），返回空 fileID。
//   - 对 tools/call 严格按 params.name 分派并做双字段互斥校验（阻断双字段走私与未知工具 fail-open）：
//   - video_understanding.get_metadata: 仅允许 params.arguments.path.file_id，拒绝同时携带 source_ref
//   - video_understanding.video_view:   仅允许 params.arguments.source_ref (大小写不敏感 sediment://{file_id})，拒绝同时携带 path.file_id
//   - 其余方法、未知工具或缺失/非法 file_id 一律返回 ErrCPRVideoInvalidRequest。
func ParseCPRNativeVideoMCPRequest(body []byte) (string, error) {
	if len(body) == 0 || !gjson.ValidBytes(body) {
		return "", ErrCPRVideoInvalidRequest
	}
	root := gjson.ParseBytes(body)
	if !root.IsObject() {
		return "", ErrCPRVideoInvalidRequest
	}
	methodRes := root.Get("method")
	if !methodRes.Exists() || methodRes.Type != gjson.String {
		return "", ErrCPRVideoInvalidRequest
	}
	method := strings.TrimSpace(methodRes.String())
	switch method {
	case "initialize", "notifications/initialized", "notifications/cancelled", "ping", "tools/list":
		return "", nil
	case "tools/call":
		params := root.Get("params")
		if !params.Exists() || !params.IsObject() {
			return "", ErrCPRVideoInvalidRequest
		}
		nameRes := params.Get("name")
		if !nameRes.Exists() || nameRes.Type != gjson.String {
			return "", ErrCPRVideoInvalidRequest
		}
		args := params.Get("arguments")
		if !args.Exists() || !args.IsObject() {
			return "", ErrCPRVideoInvalidRequest
		}
		pathFileIDRes := args.Get("path.file_id")
		sourceRefRes := args.Get("source_ref")

		switch strings.TrimSpace(nameRes.String()) {
		case "video_understanding.get_metadata":
			if sourceRefRes.Exists() {
				return "", ErrCPRVideoInvalidRequest
			}
			if !pathFileIDRes.Exists() || pathFileIDRes.Type != gjson.String {
				return "", ErrCPRVideoInvalidRequest
			}
			fileID := pathFileIDRes.String()
			if !ValidateCPRVideoFileID(fileID) {
				return "", ErrCPRVideoInvalidRequest
			}
			return fileID, nil

		case "video_understanding.video_view":
			if pathFileIDRes.Exists() {
				return "", ErrCPRVideoInvalidRequest
			}
			if !sourceRefRes.Exists() || sourceRefRes.Type != gjson.String {
				return "", ErrCPRVideoInvalidRequest
			}
			const sedimentScheme = "sediment://"
			rawRef := sourceRefRes.String()
			if len(rawRef) <= len(sedimentScheme) || !strings.EqualFold(rawRef[:len(sedimentScheme)], sedimentScheme) {
				return "", ErrCPRVideoInvalidRequest
			}
			fileID := rawRef[len(sedimentScheme):]
			if !ValidateCPRVideoFileID(fileID) {
				return "", ErrCPRVideoInvalidRequest
			}
			return fileID, nil

		default:
			return "", ErrCPRVideoInvalidRequest
		}
	default:
		return "", ErrCPRVideoInvalidRequest
	}
}

// GenerateCPRNativeVideoSessionHash 为原生视频控制面生成独立命名空间的会话哈希，
// 避免与普通 /v1/responses 共用 openai: sticky 键导致混合 OAuth+CPR 账号池的会话漂移。
// 信号优先级：OpenAI 会话头 > Mcp-Session-Id > codex_thread_id fallback。
func (s *OpenAIGatewayService) GenerateCPRNativeVideoSessionHash(c *gin.Context, threadSeed string) string {
	var rawSeed string
	if c != nil {
		rawSeed = explicitOpenAIHeaderSessionID(c)
		if rawSeed == "" {
			rawSeed = strings.TrimSpace(c.GetHeader("Mcp-Session-Id"))
		}
	}
	if rawSeed == "" {
		rawSeed = strings.TrimSpace(threadSeed)
	}
	if rawSeed == "" {
		return ""
	}
	currentHash, legacyHash := deriveOpenAISessionHashes(cprNativeVideoSessionPrefix + rawSeed)
	attachOpenAILegacySessionHashToGin(c, legacyHash)
	return currentHash
}

func cprVideoFileCacheKey(apiKeyID int64, fileID string) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%d|%s", apiKeyID, fileID)))
	return "cpr-video-file:" + hex.EncodeToString(sum[:])
}

// BindCPRVideoFileAccount 登记 (apiKey, file_id) → CPR 账号归属，供后续 /uploaded 与 MCP tools/call
// 固定路由到创建该文件的同一 CPR 账号，并在 API Key 之间严格隔离。
func (s *OpenAIGatewayService) BindCPRVideoFileAccount(
	ctx context.Context,
	groupID *int64,
	apiKeyID int64,
	fileID string,
	accountID int64,
) error {
	if s == nil || apiKeyID <= 0 || accountID <= 0 || !ValidateCPRVideoFileID(fileID) {
		return nil
	}
	key := cprVideoFileCacheKey(apiKeyID, fileID)
	if s.cache != nil {
		return s.cache.SetSessionAccountID(ctx, derefGroupID(groupID), key, accountID, cprVideoFileBindingTTL)
	}
	s.cprVideoFileBindings.Store(
		fmt.Sprintf("%d:%s", derefGroupID(groupID), key),
		cprVideoFileBindingEntry{accountID: accountID, expiresAt: time.Now().Add(cprVideoFileBindingTTL)},
	)
	return nil
}

// ResolveCPRVideoFileAccount 查找并验证文件绑定的原 CPR 账号（仍启用、可调度、属于当前分组）。
// 外部缓存读取失败返回 ErrCPRVideoFileBindingUnavailable（fail-closed）；
// 数据库/快照瞬态异常保留原始错误（由上层返回 503）；
// 未找到绑定或原账号已不可用/失权时返回 ErrCPRVideoFileUnavailable（上层返回 400）。
func (s *OpenAIGatewayService) ResolveCPRVideoFileAccount(
	ctx context.Context,
	groupID *int64,
	apiKeyID int64,
	fileID string,
) (*Account, error) {
	if s == nil || apiKeyID <= 0 || !ValidateCPRVideoFileID(fileID) {
		return nil, ErrCPRVideoFileUnavailable
	}
	key := cprVideoFileCacheKey(apiKeyID, fileID)
	gid := derefGroupID(groupID)

	var accountID int64
	if s.cache != nil {
		id, err := s.cache.GetSessionAccountID(ctx, gid, key)
		if err != nil {
			if errors.Is(err, ErrStickySessionNotFound) {
				return nil, ErrCPRVideoFileUnavailable
			}
			return nil, fmt.Errorf("%w: %v", ErrCPRVideoFileBindingUnavailable, err)
		}
		accountID = id
	} else {
		memKey := fmt.Sprintf("%d:%s", gid, key)
		raw, ok := s.cprVideoFileBindings.Load(memKey)
		if !ok {
			return nil, ErrCPRVideoFileUnavailable
		}
		entry, _ := raw.(cprVideoFileBindingEntry)
		if entry.accountID <= 0 {
			s.cprVideoFileBindings.Delete(memKey)
			return nil, ErrCPRVideoFileUnavailable
		}
		accountID = entry.accountID
		s.cprVideoFileBindings.Store(memKey, cprVideoFileBindingEntry{
			accountID: entry.accountID,
			expiresAt: time.Now().Add(cprVideoFileBindingTTL),
		})
	}
	if accountID <= 0 {
		return nil, ErrCPRVideoFileUnavailable
	}

	account, err := s.getSchedulableAccount(ctx, accountID)
	if err != nil {
		if errors.Is(err, ErrAccountNotFound) {
			return nil, ErrCPRVideoFileUnavailable
		}
		return nil, fmt.Errorf("load pinned cpr video account %d: %w", accountID, err)
	}
	if account == nil {
		return nil, ErrCPRVideoFileUnavailable
	}
	if !account.IsCPR() || !account.IsSchedulable() ||
		!account.SupportsOpenAIEndpointCapability(OpenAIEndpointCapabilityCodexNativeVideo) {
		return nil, ErrCPRVideoFileUnavailable
	}
	if !s.openAIAccountMatchesSchedulingGroup(account, groupID) {
		return nil, ErrCPRVideoFileUnavailable
	}
	if s.cache != nil {
		if err := s.cache.RefreshSessionTTL(ctx, gid, key, cprVideoFileBindingTTL); err != nil {
			slog.Warn("cpr_video_file_binding_ttl_refresh_failed",
				"group_id", gid,
				"account_id", account.ID,
				"error", err,
			)
		}
	}
	return account, nil
}

// SelectPinnedCPRVideoAccount 解析文件绑定的原 CPR 账号并按既有并发策略抢槽或生成等待计划。
func (s *OpenAIGatewayService) SelectPinnedCPRVideoAccount(
	ctx context.Context,
	groupID *int64,
	apiKeyID int64,
	fileID string,
) (*AccountSelectionResult, error) {
	account, err := s.ResolveCPRVideoFileAccount(ctx, groupID, apiKeyID, fileID)
	if err != nil {
		return nil, err
	}
	result, err := s.tryAcquireAccountSlot(ctx, account.ID, account.Concurrency)
	if err != nil {
		return nil, fmt.Errorf("acquire pinned cpr video account slot: %w", err)
	}
	if result != nil && result.Acquired {
		return s.newAcquiredSelectionResult(ctx, groupID, account, result.ReleaseFunc)
	}
	cfg := s.schedulingConfig()
	return s.newSelectionResult(ctx, groupID, account, false, nil, &AccountWaitPlan{
		AccountID:      account.ID,
		MaxConcurrency: account.Concurrency,
		Timeout:        cfg.StickySessionWaitTimeout,
		MaxWaiting:     cfg.StickySessionMaxWaiting,
	})
}

// ForwardCPRNativeVideo 将 Codex 原生视频直传控制面请求（files / uploaded / ps/mcp）
// 按原字节中继到指定 CPR 账号：
//   - 当 opts.CaptureCreatedFileID 为 true（POST /files）时，先解析并校验返回的 file_id，
//     再用独立超时上下文完成归属绑定，绑定成功后才向客户端提交 HTTP 200 响应；
//   - 当 opts.AllowStream 为 true 且上游返回 text/event-stream 时，流式透传 SSE 事件。
func (s *OpenAIGatewayService) ForwardCPRNativeVideo(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	body []byte,
	opts CPRNativeVideoForwardOptions,
) (*CPRNativeVideoForwardResult, error) {
	if s == nil || c == nil || account == nil {
		return nil, fmt.Errorf("service, context, and account are required")
	}
	if !account.IsCPR() {
		return nil, fmt.Errorf("codex native video relay requires a cpr account")
	}
	if _, err := s.prepareCodexAccountIdentitySource(ctx, c, account); err != nil {
		return nil, err
	}

	outBody, _, encoding, err := s.openAIRawRelayOutboundBody(ctx, c, account, body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeOpenAIRawRelayLocalRejection(c, http.StatusRequestEntityTooLarge, "request_too_large",
				fmt.Sprintf("Request body too large, limit is %d bytes", tooLarge.Limit))
			return nil, openAIRawRelayNotAccountFault(err)
		}
		if errors.Is(err, errOpenAIRawRelayDuplicateKeys) {
			writeOpenAIRawRelayLocalRejection(c, http.StatusBadRequest, "invalid_request_error", err.Error())
			return nil, openAIRawRelayNotAccountFault(err)
		}
		return nil, err
	}

	req, err := s.buildOpenAIRawRelayRequest(ctx, c, account, outBody, encoding)
	if err != nil {
		return nil, err
	}
	SetOpsUpstreamRequestTarget(c, req, opts.RequestedModel)

	proxyURL := AccountProxyURLFailClosed(account)
	upstreamStart := time.Now()
	resp, err := s.doOpenAIUpstream(req, proxyURL, account)
	SetOpsLatencyMs(c, OpsUpstreamLatencyMsKey, time.Since(upstreamStart).Milliseconds())
	if err != nil {
		return nil, s.openAIRawRelayTransportError(ctx, c, account, err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode >= http.StatusBadRequest {
		return nil, s.handleOpenAIRawRelayErrorResponse(c, account, resp)
	}

	if turnState := extractOpenAICodexTurnState(resp.Header); turnState != "" {
		s.noteOpenAICodexTurnStateOrigin(c, account, turnState)
	}
	if snapshot := ParseCodexRateLimitHeaders(resp.Header); snapshot != nil {
		s.updateCodexUsageSnapshot(ctx, account.ID, snapshot)
	}

	if opts.AllowStream && !opts.CaptureCreatedFileID && isEventStreamResponse(resp.Header) {
		if !c.Writer.Written() {
			copyOpenAIRawRelayResponseHeaders(c.Writer.Header(), resp.Header)
		}
		_, streamErr := s.relayOpenAIRawStream(ctx, c, resp, upstreamStart, false)
		MarkResponseCommitted(c)
		return &CPRNativeVideoForwardResult{StatusCode: resp.StatusCode}, streamErr
	}

	respBody, err := ReadUpstreamResponseBody(resp.Body, s.cfg, c, openAITooLargeError)
	if err != nil {
		return nil, err
	}

	respEncoding := strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Encoding")))
	if respEncoding == "identity" {
		respEncoding = ""
	}
	decompressedLocally := false
	inspectBody := respBody
	if opts.CaptureCreatedFileID && respEncoding != "" {
		decoded, decErr := decodeCPRVideoEncodedBody(respBody, respEncoding, s.cfg, c)
		if decErr != nil {
			return nil, fmt.Errorf("decode cpr /files response (%s): %w", respEncoding, decErr)
		}
		inspectBody = decoded
		respBody = decoded
		decompressedLocally = true
	}

	result := &CPRNativeVideoForwardResult{StatusCode: resp.StatusCode}
	if opts.CaptureCreatedFileID {
		if !gjson.ValidBytes(inspectBody) {
			return nil, fmt.Errorf("upstream cpr /files response is not valid json")
		}
		root := gjson.ParseBytes(inspectBody)
		if !root.IsObject() {
			return nil, fmt.Errorf("upstream cpr /files response is not a json object")
		}
		fileID := ""
		if res := root.Get("file_id"); res.Exists() && res.Type == gjson.String {
			fileID = res.String()
		}
		if fileID == "" {
			if res := root.Get("id"); res.Exists() && res.Type == gjson.String {
				fileID = res.String()
			}
		}
		if !ValidateCPRVideoFileID(fileID) {
			return nil, fmt.Errorf("upstream cpr /files response missing valid file_id")
		}
		bindCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cprVideoFileBindingWriteTimeout)
		bindErr := s.BindCPRVideoFileAccount(bindCtx, opts.GroupID, opts.APIKeyID, fileID, account.ID)
		cancel()
		if bindErr != nil {
			return nil, fmt.Errorf("%w: %v", ErrCPRVideoFileBindingUnavailable, bindErr)
		}
		result.CreatedFileID = fileID
	}

	if !c.Writer.Written() {
		copyOpenAIRawRelayResponseHeaders(c.Writer.Header(), resp.Header)
		c.Writer.Header().Del("Content-Length")
		if decompressedLocally || respEncoding == "" {
			c.Writer.Header().Del("Content-Encoding")
		}
		c.Writer.WriteHeader(resp.StatusCode)
	}
	if len(respBody) > 0 {
		if _, err := c.Writer.Write(respBody); err != nil {
			return nil, err
		}
	} else {
		c.Writer.WriteHeaderNow()
	}
	MarkResponseCommitted(c)
	return result, nil
}

func decodeCPRVideoEncodedBody(raw []byte, encoding string, cfg *config.Config, c *gin.Context) ([]byte, error) {
	switch encoding {
	case "gzip":
		gr, err := gzip.NewReader(bytes.NewReader(raw))
		if err != nil {
			return nil, err
		}
		defer func() { _ = gr.Close() }()
		return ReadUpstreamResponseBody(gr, cfg, c, openAITooLargeError)
	case "zstd":
		zr, err := zstd.NewReader(bytes.NewReader(raw))
		if err != nil {
			return nil, err
		}
		defer zr.Close()
		return ReadUpstreamResponseBody(zr, cfg, c, openAITooLargeError)
	default:
		return nil, fmt.Errorf("unsupported content-encoding %q", encoding)
	}
}
