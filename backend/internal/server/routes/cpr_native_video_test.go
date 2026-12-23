//go:build unit

package routes

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/handler"
	servermiddleware "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type cprRepoErrBox struct {
	err error
}

type cprMultiAccountRepo struct {
	service.AccountRepository
	accounts []service.Account
	getErr   *atomic.Value
}

func (r cprMultiAccountRepo) GetByID(_ context.Context, id int64) (*service.Account, error) {
	if r.getErr != nil {
		if v := r.getErr.Load(); v != nil {
			if box, ok := v.(cprRepoErrBox); ok && box.err != nil {
				return nil, box.err
			}
		}
	}
	for i := range r.accounts {
		if r.accounts[i].ID == id {
			acc := r.accounts[i]
			return &acc, nil
		}
	}
	return nil, service.ErrAccountNotFound
}

func (r cprMultiAccountRepo) ListSchedulableByPlatform(context.Context, string) ([]service.Account, error) {
	return append([]service.Account(nil), r.accounts...), nil
}

func (r cprMultiAccountRepo) ListSchedulableByGroupIDAndPlatform(context.Context, int64, string) ([]service.Account, error) {
	return append([]service.Account(nil), r.accounts...), nil
}

func (r cprMultiAccountRepo) ListSchedulableUngroupedByPlatform(context.Context, string) ([]service.Account, error) {
	return append([]service.Account(nil), r.accounts...), nil
}

type cprRouteCacheStub struct {
	service.GatewayCache
	mu      sync.Mutex
	entries map[string]int64
	setErr  error
}

func (c *cprRouteCacheStub) GetSessionAccountID(_ context.Context, groupID int64, sessionHash string) (int64, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if id, ok := c.entries[cprRouteCacheKey(groupID, sessionHash)]; ok {
		return id, nil
	}
	return 0, service.ErrStickySessionNotFound
}

func (c *cprRouteCacheStub) SetSessionAccountID(_ context.Context, groupID int64, sessionHash string, accountID int64, _ time.Duration) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.setErr != nil {
		return c.setErr
	}
	if c.entries == nil {
		c.entries = map[string]int64{}
	}
	c.entries[cprRouteCacheKey(groupID, sessionHash)] = accountID
	return nil
}

func (c *cprRouteCacheStub) RefreshSessionTTL(_ context.Context, _ int64, _ string, _ time.Duration) error {
	return nil
}

func cprRouteCacheKey(groupID int64, sessionHash string) string {
	return strconv.FormatInt(groupID, 10) + ":" + sessionHash
}

type cprCompositeRouteRepoStub struct {
	service.CompositeModelRouteRepository
	routes []service.CompositeModelRoute
}

func (r cprCompositeRouteRepoStub) ListByGroup(context.Context, int64, bool) ([]service.CompositeModelRoute, error) {
	return append([]service.CompositeModelRoute(nil), r.routes...), nil
}

func TestCPRNativeVideoRoutesRegisteredAndNormalized(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	cfg := &config.Config{}
	cfg.Gateway.MaxBodySize = 10 << 20
	cfg.Gateway.TextMaxBodySize = 2 << 20
	noopAuth := servermiddleware.APIKeyAuthMiddleware(func(c *gin.Context) { c.Next() })
	RegisterGatewayRoutes(r, &handler.Handlers{
		Gateway:       &handler.GatewayHandler{},
		OpenAIGateway: &handler.OpenAIGatewayHandler{},
		AsyncImage:    &handler.AsyncImageHandler{},
		BatchImage:    &handler.BatchImageHandler{},
	}, noopAuth, nil, nil, nil, nil, nil, cfg)

	registered := make(map[string]bool)
	for _, ri := range r.Routes() {
		registered[ri.Method+" "+ri.Path] = true
	}

	for _, want := range []string{
		"POST /v1/openai/backend-api/files",
		"POST /v1/openai/backend-api/files/:file_id/uploaded",
		"POST /v1/openai/backend-api/ps/mcp",
		"POST /backend-api/files",
		"POST /backend-api/files/:file_id/uploaded",
		"POST /backend-api/ps/mcp",
	} {
		require.True(t, registered[want], "route %s must be registered", want)
	}

	// Ops 端点归一化与出站推导不得把动态 file_id 写入基数，也不得回落到 /v1/responses。
	require.Equal(t, handler.EndpointCodexNativeVideoFiles, handler.NormalizeInboundEndpoint("/v1/openai/backend-api/files"))
	require.Equal(t, handler.EndpointCodexNativeVideoFiles, handler.NormalizeInboundEndpoint("/backend-api/files"))
	require.Equal(t, handler.EndpointCodexNativeVideoUploaded, handler.NormalizeInboundEndpoint("/v1/openai/backend-api/files/file_dyn_123/uploaded"))
	require.Equal(t, handler.EndpointCodexNativeVideoUploaded, handler.NormalizeInboundEndpoint("/backend-api/files/file_dyn_123/uploaded"))
	require.Equal(t, handler.EndpointCodexNativeVideoMCP, handler.NormalizeInboundEndpoint("/v1/openai/backend-api/ps/mcp"))
	require.Equal(t, handler.EndpointCodexNativeVideoMCP, handler.NormalizeInboundEndpoint("/backend-api/ps/mcp"))

	require.Equal(t, handler.EndpointCodexNativeVideoFiles, handler.DeriveUpstreamEndpoint(handler.EndpointCodexNativeVideoFiles, "/backend-api/files", service.PlatformOpenAI))
	require.Equal(t, handler.EndpointCodexNativeVideoUploaded, handler.DeriveUpstreamEndpoint(handler.EndpointCodexNativeVideoUploaded, "/backend-api/files/file_dyn_123/uploaded", service.PlatformOpenAI))
	require.Equal(t, handler.EndpointCodexNativeVideoMCP, handler.DeriveUpstreamEndpoint(handler.EndpointCodexNativeVideoMCP, "/backend-api/ps/mcp", service.PlatformOpenAI))
}

func TestCPRNativeVideoFullMiddlewareChainPinsIsolatesAndHardens(t *testing.T) {
	gin.SetMode(gin.TestMode)

	var hitsA, hitsB atomic.Int32
	var lastCreateBody atomic.Value
	newStubCPR := func(label string, counter *atomic.Int32) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			counter.Add(1)
			body, _ := io.ReadAll(r.Body)
			switch r.URL.Path {
			case "/v1/openai/backend-api/files":
				lastCreateBody.Store(string(body))
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"file_id":"file_` + label + `_001","upload_url":"https://blob.example/` + label + `"}`))
			case "/v1/openai/backend-api/files/file_" + label + "_001/uploaded":
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"status":"success","download_url":"https://blob.example/dl/` + label + `"}`))
			case "/v1/openai/backend-api/ps/mcp":
				var req map[string]any
				_ = json.Unmarshal(body, &req)
				if req["method"] == "notifications/initialized" {
					w.WriteHeader(http.StatusAccepted)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"handled_by":"` + label + `"}}`))
			default:
				http.NotFound(w, r)
			}
		}))
	}

	cprA := newStubCPR("cprA", &hitsA)
	defer cprA.Close()
	cprB := newStubCPR("cprB", &hitsB)
	defer cprB.Close()

	groupID := int64(4)
	accA := service.Account{
		ID: 5001, Name: "cpr-a", Platform: service.PlatformOpenAI, Type: service.AccountTypeCPR,
		Status: service.StatusActive, Schedulable: true, Concurrency: 2, Priority: 1,
		GroupIDs:    []int64{groupID},
		Credentials: map[string]any{"base_url": cprA.URL, "api_key": "sk_cpr_a"},
		Extra:       map[string]any{},
	}
	accB := service.Account{
		ID: 5002, Name: "cpr-b", Platform: service.PlatformOpenAI, Type: service.AccountTypeCPR,
		Status: service.StatusActive, Schedulable: true, Concurrency: 2, Priority: 100,
		GroupIDs:    []int64{groupID},
		Credentials: map[string]any{"base_url": cprB.URL, "api_key": "sk_cpr_b"},
		Extra:       map[string]any{},
	}

	cfg := &config.Config{RunMode: config.RunModeSimple}
	cfg.Default.RateMultiplier = 1
	cfg.Gateway.MaxBodySize = 10 << 20
	cfg.Gateway.TextMaxBodySize = 2 << 20
	cfg.Security.URLAllowlist.AllowInsecureHTTP = true
	cfg.Security.URLAllowlist.AllowPrivateHosts = true
	var repoGetErr atomic.Value
	repo := cprMultiAccountRepo{accounts: []service.Account{accA, accB}, getErr: &repoGetErr}
	cache := &cprRouteCacheStub{}
	billing := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, cfg, nil)
	defer billing.Stop()
	gateway := service.NewOpenAIGatewayService(repo, nil, nil, nil, nil, nil, cache, cfg, nil, nil,
		service.NewBillingService(cfg, nil), nil, billing, cprCompositeTransport{}, &service.DeferredService{}, nil, nil, nil, nil, nil, nil, nil)
	defer gateway.CloseOpenAIWSPool()
	h := handler.NewOpenAIGatewayHandler(gateway, service.NewConcurrencyService(nil), billing,
		service.NewAPIKeyService(nil, nil, nil, nil, nil, nil, cfg), nil, nil, nil, nil, cfg)

	compositeResolver := service.NewCompositeRouteResolver(cprCompositeRouteRepoStub{
		routes: []service.CompositeModelRoute{
			{
				ID: 1, GroupID: groupID, PublicModel: "my-video-alias",
				MatchType: service.CompositeRouteMatchExact, Endpoint: service.CompositeRouteEndpointAny,
				TargetPlatform: service.PlatformOpenAI, UpstreamModel: "gpt-6.3-astra", Enabled: true,
			},
			{
				ID: 2, GroupID: groupID, PublicModel: "claude-video-alias",
				MatchType: service.CompositeRouteMatchExact, Endpoint: service.CompositeRouteEndpointAny,
				TargetPlatform: service.PlatformAnthropic, UpstreamModel: "claude-sonnet-4-5", Enabled: true,
			},
		},
	})

	var activeKeyID int64 = 101
	activePlatform := service.PlatformOpenAI
	var allowlist service.GroupModelAllowlist
	router := gin.New()
	authMW := servermiddleware.APIKeyAuthMiddleware(func(c *gin.Context) {
		c.Set(string(servermiddleware.ContextKeyAPIKey), &service.APIKey{
			ID: activeKeyID, GroupID: &groupID,
			User:  &service.User{ID: activeKeyID, Status: service.StatusActive},
			Group: &service.Group{ID: groupID, Platform: activePlatform, Status: service.StatusActive, ModelAllowlist: allowlist},
		})
		c.Set(string(servermiddleware.ContextKeyUser), servermiddleware.AuthSubject{UserID: activeKeyID, Concurrency: 0})
		c.Next()
	})
	RegisterGatewayRoutes(router, &handler.Handlers{
		Gateway:       &handler.GatewayHandler{},
		OpenAIGateway: h,
		AsyncImage:    &handler.AsyncImageHandler{},
		BatchImage:    &handler.BatchImageHandler{},
	}, authMW, nil, nil, nil, nil, compositeResolver, cfg)

	post := func(path, body string, headers map[string]string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewBufferString(body))
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	// 0. 预先写入一条普通 /v1/responses 的 sticky 会话（假设粘在 OAuth 账号 9999），
	//    验证原生视频请求携带同一 session_id 时绝不覆盖普通 Responses 粘性绑定。
	cRespCtx, _ := gin.CreateTestContext(httptest.NewRecorder())
	cRespCtx.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	cRespCtx.Request.Header.Set("session_id", "shared_codex_session")
	respSessionHash := gateway.GenerateSessionHash(cRespCtx, nil)
	require.NoError(t, cache.SetSessionAccountID(context.Background(), groupID, "openai:"+respSessionHash, 9999, time.Hour))

	// 1. 创建文件（经完整中间件链选中 accA），返回 file_cprA_001 并绑定给 key=101 -> accA。
	rec := post("/v1/openai/backend-api/files", `{"file_name":"demo.mp4","file_size":1024,"use_case":"codex","codex_model":"gpt-6.3-astra"}`, map[string]string{
		"session_id": "shared_codex_session",
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "file_cprA_001")
	require.Equal(t, int32(1), hitsA.Load())
	require.Equal(t, int32(0), hitsB.Load())

	// 确认普通 Responses 的 sticky 绑定仍指向 9999，未被视频请求覆盖。
	gotRespAcc, err := cache.GetSessionAccountID(context.Background(), groupID, "openai:"+respSessionHash)
	require.NoError(t, err)
	require.Equal(t, int64(9999), gotRespAcc)

	// 2. 通过 /v1/openai/backend-api/files/:id/uploaded 确认上传（兼容空请求体与 {}），均必须命中 accA。
	rec = post("/v1/openai/backend-api/files/file_cprA_001/uploaded", "", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "https://blob.example/dl/cprA")

	rec = post("/v1/openai/backend-api/files/file_cprA_001/uploaded", `{}`, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, int32(3), hitsA.Load())
	require.Equal(t, int32(0), hitsB.Load())

	// 带前导空格的 file_id 必须在入口返回 400（而非 502）。
	rec = post("/v1/openai/backend-api/files/%20file_cprA_001/uploaded", `{}`, nil)
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), "invalid_video_request")

	// 3. 通过 /backend-api/ps/mcp 别名调用 get_metadata 和 video_view，必须钉在 accA。
	rec = post("/backend-api/ps/mcp", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"video_understanding.get_metadata","arguments":{"path":{"file_id":"file_cprA_001","download_url":"https://blob.example/dl/cprA"}}}}`, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), `"handled_by":"cprA"`)

	rec = post("/v1/openai/backend-api/ps/mcp", `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"video_understanding.video_view","arguments":{"source_ref":"sediment://file_cprA_001","start":0,"end":2,"modalities":["frames","audio"]}}}`, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), `"handled_by":"cprA"`)

	// 4. MCP notifications/initialized 返回 202 Accepted。
	rec = post("/backend-api/ps/mcp", `{"jsonrpc":"2.0","method":"notifications/initialized"}`, nil)
	require.Equal(t, http.StatusAccepted, rec.Code)

	// 5. P0 攻击防线：换用 API Key 202 先合法创建自己的文件，再尝试双字段走私和 JSON-RPC 批量数组窃取 Key 101 的文件。
	activeKeyID = 202
	rec = post("/v1/openai/backend-api/files", `{"file_name":"attacker.mp4","file_size":512}`, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	beforeA, beforeB := hitsA.Load(), hitsB.Load()

	// 5a. 双字段走私（path.file_id=自己，source_ref=受害者）必须直接 400 拦下，零上游请求。
	rec = post("/v1/openai/backend-api/ps/mcp", `{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"video_understanding.video_view","arguments":{"path":{"file_id":"file_cprA_001"},"source_ref":"sediment://file_cprA_001"}}}`, nil)
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), "invalid_video_request")

	// 5b. JSON-RPC 批量数组必须直接 400 拦下，零上游请求。
	rec = post("/v1/openai/backend-api/ps/mcp", `[{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"video_understanding.video_view","arguments":{"source_ref":"sediment://file_cprA_001"}}}]`, nil)
	require.Equal(t, http.StatusBadRequest, rec.Code)

	// 5c. Key 202 仍无法访问 Key 101 的 file_cprA_001（因为 202 创建时覆盖的是不同 key 的 hash）。
	//     先确认 Key 303（无任何文件）访问 file_cprA_001 返回 400 video_file_unavailable。
	activeKeyID = 303
	rec = post("/v1/openai/backend-api/files/file_cprA_001/uploaded", `{}`, nil)
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), "video_file_unavailable")
	require.Equal(t, beforeA, hitsA.Load())
	require.Equal(t, beforeB, hitsB.Load())

	// 6. 数据库瞬态错误查询固定账号时，必须返回 503（而非 400 video_file_unavailable）。
	activeKeyID = 101
	repoGetErr.Store(cprRepoErrBox{err: errors.New("db connection reset")})
	rec = post("/v1/openai/backend-api/files/file_cprA_001/uploaded", `{}`, nil)
	require.Equal(t, http.StatusServiceUnavailable, rec.Code)
	repoGetErr.Store(cprRepoErrBox{})

	// 7. Redis 写入失败时，POST /files 不得提交 200，必须返回 503。
	cache.mu.Lock()
	cache.setErr = errors.New("redis down")
	cache.mu.Unlock()
	rec = post("/v1/openai/backend-api/files", `{"file_name":"fail.mp4","file_size":1024}`, nil)
	require.Equal(t, http.StatusServiceUnavailable, rec.Code)
	cache.mu.Lock()
	cache.setErr = nil
	cache.mu.Unlock()

	// 8. Composite 分组 + 自定义模型别名 + 模型白名单：
	//    - 别名 my-video-alias（路由到 openai）在白名单中应放行，且 CPR 仍收到原始线上请求体；
	//    - 别名 claude-video-alias（路由到 anthropic）应被拒绝 404；
	//    - 不在白名单中的模型应被 GroupModelAllowlist 中间件直接拒绝 404。
	activePlatform = service.PlatformComposite
	allowlist = service.GroupModelAllowlist{Enabled: true, Models: []string{"my-video-alias", "claude-video-alias"}}

	rec = post("/v1/openai/backend-api/files", `{"file_name":"alias.mp4","file_size":1024,"codex_model":"my-video-alias"}`, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Contains(t, lastCreateBody.Load().(string), `"my-video-alias"`)

	rec = post("/v1/openai/backend-api/files", `{"file_name":"claude.mp4","file_size":1024,"codex_model":"claude-video-alias"}`, nil)
	require.Equal(t, http.StatusNotFound, rec.Code)

	rec = post("/v1/openai/backend-api/files", `{"file_name":"blocked.mp4","file_size":1024,"codex_model":"gpt-6.3-astra"}`, nil)
	require.Equal(t, http.StatusNotFound, rec.Code)
}
