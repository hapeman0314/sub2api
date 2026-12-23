//go:build unit

package service

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/require"
)

type cprVideoAccountRepoStub struct {
	AccountRepository
	accounts map[int64]*Account
	getErr   error
}

func (r *cprVideoAccountRepoStub) GetByID(_ context.Context, id int64) (*Account, error) {
	if r.getErr != nil {
		return nil, r.getErr
	}
	acc, ok := r.accounts[id]
	if !ok || acc == nil {
		return nil, ErrAccountNotFound
	}
	copyAcc := *acc
	return &copyAcc, nil
}

type cprVideoCacheStub struct {
	GatewayCache
	entries      map[string]int64
	refreshCount int
	getErr       error
	setErr       error
}

func (c *cprVideoCacheStub) GetSessionAccountID(_ context.Context, groupID int64, sessionHash string) (int64, error) {
	if c.getErr != nil {
		return 0, c.getErr
	}
	if id, ok := c.entries[cprVideoStubKey(groupID, sessionHash)]; ok {
		return id, nil
	}
	return 0, ErrStickySessionNotFound
}

func (c *cprVideoCacheStub) SetSessionAccountID(_ context.Context, groupID int64, sessionHash string, accountID int64, _ time.Duration) error {
	if c.setErr != nil {
		return c.setErr
	}
	if c.entries == nil {
		c.entries = map[string]int64{}
	}
	c.entries[cprVideoStubKey(groupID, sessionHash)] = accountID
	return nil
}

func (c *cprVideoCacheStub) RefreshSessionTTL(_ context.Context, _ int64, _ string, _ time.Duration) error {
	c.refreshCount++
	return nil
}

func cprVideoStubKey(groupID int64, hash string) string {
	return strconv.FormatInt(groupID, 10) + ":" + hash
}

func TestCPRNativeVideoTargetURLMappingAndSafety(t *testing.T) {
	cases := []struct {
		name    string
		inbound string
		want    string
		wantErr bool
	}{
		{
			name:    "cpr_canonical_files",
			inbound: "/v1/openai/backend-api/files?x=1",
			want:    cprTestGatewayBase + "/v1/openai/backend-api/files?x=1",
		},
		{
			name:    "cpr_canonical_uploaded",
			inbound: "/v1/openai/backend-api/files/file_abc-123.v1/uploaded",
			want:    cprTestGatewayBase + "/v1/openai/backend-api/files/file_abc-123.v1/uploaded",
		},
		{
			name:    "cpr_canonical_mcp",
			inbound: "/v1/openai/backend-api/ps/mcp",
			want:    cprTestGatewayBase + "/v1/openai/backend-api/ps/mcp",
		},
		{
			name:    "backend_api_alias_files",
			inbound: "/backend-api/files",
			want:    cprTestGatewayBase + "/v1/openai/backend-api/files",
		},
		{
			name:    "backend_api_alias_uploaded",
			inbound: "/backend-api/files/file_xyz_789/uploaded",
			want:    cprTestGatewayBase + "/v1/openai/backend-api/files/file_xyz_789/uploaded",
		},
		{
			name:    "backend_api_alias_mcp",
			inbound: "/backend-api/ps/mcp",
			want:    cprTestGatewayBase + "/v1/openai/backend-api/ps/mcp",
		},
		{
			name:    "reject_unrouted_openai_prefix",
			inbound: "/openai/v1/openai/backend-api/files",
			wantErr: true,
		},
		{
			name:    "reject_path_traversal_file_id",
			inbound: "/v1/openai/backend-api/files/..%2fadmin/uploaded",
			wantErr: true,
		},
		{
			name:    "reject_whitespace_file_id",
			inbound: "/v1/openai/backend-api/files/%20file_1/uploaded",
			wantErr: true,
		},
		{
			name:    "reject_special_char_file_id",
			inbound: "/v1/openai/backend-api/files/file$1/uploaded",
			wantErr: true,
		},
		{
			name:    "reject_dotdot_file_id",
			inbound: "/backend-api/files/../uploaded",
			wantErr: true,
		},
		{
			name:    "reject_unknown_subpath",
			inbound: "/v1/openai/backend-api/admin/accounts",
			wantErr: true,
		},
		{
			name:    "reject_nested_file_id",
			inbound: "/v1/openai/backend-api/files/a/b/uploaded",
			wantErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, tc.inbound, nil)
			got, err := cprRelayTargetURL(cprTestGatewayBase, c)
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestCPRNativeVideoEndpointCapability(t *testing.T) {
	cpr := newCPRTestAccount()
	require.True(t, cpr.SupportsOpenAIEndpointCapability(OpenAIEndpointCapabilityCodexNativeVideo))

	noBase := newCPRTestAccount()
	delete(noBase.Credentials, "base_url")
	require.False(t, noBase.SupportsOpenAIEndpointCapability(OpenAIEndpointCapabilityCodexNativeVideo))

	oauth := cprOAuthTestAccount()
	require.False(t, oauth.SupportsOpenAIEndpointCapability(OpenAIEndpointCapabilityCodexNativeVideo))

	apikey := &Account{
		ID: 4202, Platform: PlatformOpenAI, Type: AccountTypeAPIKey,
		Credentials: map[string]any{"api_key": "sk-1", "base_url": "https://relay.example.com"},
	}
	require.False(t, apikey.SupportsOpenAIEndpointCapability(OpenAIEndpointCapabilityCodexNativeVideo))
}

func TestParseCPRNativeVideoMCPRequest(t *testing.T) {
	// 合法 get_metadata
	id, err := ParseCPRNativeVideoMCPRequest([]byte(`{
		"jsonrpc":"2.0","id":1,"method":"tools/call",
		"params":{"name":"video_understanding.get_metadata","arguments":{"path":{"file_id":"file_meta_1","download_url":"https://blob.example/x"}}}
	}`))
	require.NoError(t, err)
	require.Equal(t, "file_meta_1", id)

	// 合法 video_view（小写和大小写混合 sediment:// 均需正常提取并钉死）
	id, err = ParseCPRNativeVideoMCPRequest([]byte(`{
		"jsonrpc":"2.0","id":2,"method":"tools/call",
		"params":{"name":"video_understanding.video_view","arguments":{"source_ref":"sediment://file_view_2","start":0,"end":2,"modalities":["frames","audio"]}}
	}`))
	require.NoError(t, err)
	require.Equal(t, "file_view_2", id)

	id, err = ParseCPRNativeVideoMCPRequest([]byte(`{
		"jsonrpc":"2.0","id":2,"method":"tools/call",
		"params":{"name":"video_understanding.video_view","arguments":{"source_ref":"SEDIMENT://file_view_upper"}}
	}`))
	require.NoError(t, err)
	require.Equal(t, "file_view_upper", id)

	// 合法发现/生命周期方法
	for _, payload := range []string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":1}}`,
		`{"jsonrpc":"2.0","id":3,"method":"ping"}`,
	} {
		got, parseErr := ParseCPRNativeVideoMCPRequest([]byte(payload))
		require.NoError(t, parseErr, payload)
		require.Empty(t, got)
	}

	// 安全拦截：双字段走私、JSON-RPC 批量数组、未知工具、未知方法、非法/缺失 file_id 必须全部 fail-closed。
	rejected := []struct {
		name    string
		payload string
	}{
		{
			name:    "dual_field_smuggling_on_video_view",
			payload: `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"video_understanding.video_view","arguments":{"path":{"file_id":"file_attacker"},"source_ref":"sediment://file_victim"}}}`,
		},
		{
			name:    "dual_field_smuggling_on_get_metadata",
			payload: `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"video_understanding.get_metadata","arguments":{"path":{"file_id":"file_meta_1"},"source_ref":"sediment://file_victim"}}}`,
		},
		{
			name:    "jsonrpc_batch_array",
			payload: `[{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"video_understanding.video_view","arguments":{"source_ref":"sediment://file_victim"}}}]`,
		},
		{
			name:    "unknown_tool_name",
			payload: `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"video_understanding.unknown","arguments":{"source_ref":"sediment://file_1"}}}`,
		},
		{
			name:    "unknown_method",
			payload: `{"jsonrpc":"2.0","id":1,"method":"resources/read","params":{}}`,
		},
		{
			name:    "non_sediment_source_ref",
			payload: `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"video_understanding.video_view","arguments":{"source_ref":"https://not-sediment"}}}`,
		},
		{
			name:    "empty_sediment_id",
			payload: `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"video_understanding.video_view","arguments":{"source_ref":"sediment://"}}}`,
		},
		{
			name:    "non_string_file_id",
			payload: `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"video_understanding.get_metadata","arguments":{"path":{"file_id":12345}}}}`,
		},
		{
			name:    "whitespace_file_id",
			payload: `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"video_understanding.get_metadata","arguments":{"path":{"file_id":" file_1"}}}}`,
		},
	}
	for _, tc := range rejected {
		t.Run(tc.name, func(t *testing.T) {
			_, parseErr := ParseCPRNativeVideoMCPRequest([]byte(tc.payload))
			require.ErrorIs(t, parseErr, ErrCPRVideoInvalidRequest)
		})
	}
}

func TestCPRNativeVideoSessionHashNamespaceIsolation(t *testing.T) {
	svc := &OpenAIGatewayService{cfg: cprTestConfig()}

	// 同一 session_id 头在普通 Responses 与原生视频控制面必须产出不同的主哈希和旧版兼容哈希。
	cResp, _ := gin.CreateTestContext(httptest.NewRecorder())
	cResp.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	cResp.Request.Header.Set("session_id", "sess_shared_123")
	respHash := svc.GenerateSessionHash(cResp, nil)
	respLegacy := openAILegacySessionHashFromContext(cResp.Request.Context())

	cVid, _ := gin.CreateTestContext(httptest.NewRecorder())
	cVid.Request = httptest.NewRequest(http.MethodPost, "/v1/openai/backend-api/files", nil)
	cVid.Request.Header.Set("session_id", "sess_shared_123")
	vidHash := svc.GenerateCPRNativeVideoSessionHash(cVid, "")
	vidLegacy := openAILegacySessionHashFromContext(cVid.Request.Context())

	require.NotEmpty(t, respHash)
	require.NotEmpty(t, vidHash)
	require.NotEqual(t, respHash, vidHash)
	require.NotEqual(t, respLegacy, vidLegacy)

	// 无 OpenAI 会话头时优先回落到 Mcp-Session-Id，再回落到 codex_thread_id。
	cMCP, _ := gin.CreateTestContext(httptest.NewRecorder())
	cMCP.Request = httptest.NewRequest(http.MethodPost, "/v1/openai/backend-api/ps/mcp", nil)
	cMCP.Request.Header.Set("Mcp-Session-Id", "mcp_sess_abc")
	mcpHash := svc.GenerateCPRNativeVideoSessionHash(cMCP, "thread_ignored")
	require.NotEmpty(t, mcpHash)

	cThread, _ := gin.CreateTestContext(httptest.NewRecorder())
	cThread.Request = httptest.NewRequest(http.MethodPost, "/v1/openai/backend-api/files", nil)
	threadHash := svc.GenerateCPRNativeVideoSessionHash(cThread, "thread_only")
	require.NotEmpty(t, threadHash)
	require.NotEqual(t, mcpHash, threadHash)
}

func TestCPRVideoFileBindingIsolationAndValidation(t *testing.T) {
	groupID := int64(10)
	otherGroupID := int64(20)
	acc := newCPRTestAccount()
	acc.GroupIDs = []int64{groupID}

	disabledAcc := newCPRTestAccount()
	disabledAcc.ID = 4202
	disabledAcc.Status = StatusDisabled
	disabledAcc.GroupIDs = []int64{groupID}

	repo := &cprVideoAccountRepoStub{accounts: map[int64]*Account{
		acc.ID:         acc,
		disabledAcc.ID: disabledAcc,
	}}
	cache := &cprVideoCacheStub{}
	svc := &OpenAIGatewayService{cfg: cprTestConfig(), accountRepo: repo, cache: cache}
	defer svc.CloseOpenAIWSPool()

	require.NoError(t, svc.BindCPRVideoFileAccount(context.Background(), &groupID, 100, "file_1", acc.ID))

	// 同一 API Key + 分组可命中并续期 TTL。
	resolved, err := svc.ResolveCPRVideoFileAccount(context.Background(), &groupID, 100, "file_1")
	require.NoError(t, err)
	require.Equal(t, acc.ID, resolved.ID)
	require.Equal(t, 1, cache.refreshCount)

	// 另一把 API Key 访问同一个 file_id 必须拒绝（严格跨 Key 隔离）。
	_, err = svc.ResolveCPRVideoFileAccount(context.Background(), &groupID, 200, "file_1")
	require.ErrorIs(t, err, ErrCPRVideoFileUnavailable)

	// 分组不匹配必须拒绝。
	_, err = svc.ResolveCPRVideoFileAccount(context.Background(), &otherGroupID, 100, "file_1")
	require.ErrorIs(t, err, ErrCPRVideoFileUnavailable)

	// 原账号被禁用后必须拒绝。
	require.NoError(t, svc.BindCPRVideoFileAccount(context.Background(), &groupID, 100, "file_disabled", disabledAcc.ID))
	_, err = svc.ResolveCPRVideoFileAccount(context.Background(), &groupID, 100, "file_disabled")
	require.ErrorIs(t, err, ErrCPRVideoFileUnavailable)

	// 原账号被物理删除（ErrAccountNotFound）返回 ErrCPRVideoFileUnavailable。
	require.NoError(t, svc.BindCPRVideoFileAccount(context.Background(), &groupID, 100, "file_deleted_acc", 999999))
	_, err = svc.ResolveCPRVideoFileAccount(context.Background(), &groupID, 100, "file_deleted_acc")
	require.ErrorIs(t, err, ErrCPRVideoFileUnavailable)

	// 数据库瞬态错误不得被伪装成 ErrCPRVideoFileUnavailable（上层应返回 503）。
	dbErr := errors.New("postgres timeout")
	repo.getErr = dbErr
	_, err = svc.ResolveCPRVideoFileAccount(context.Background(), &groupID, 100, "file_1")
	require.ErrorIs(t, err, dbErr)
	require.False(t, errors.Is(err, ErrCPRVideoFileUnavailable))
	repo.getErr = nil

	// Redis 读取失败必须 fail-closed 返回 ErrCPRVideoFileBindingUnavailable。
	cache.getErr = errors.New("redis connection refused")
	_, err = svc.ResolveCPRVideoFileAccount(context.Background(), &groupID, 100, "file_1")
	require.ErrorIs(t, err, ErrCPRVideoFileBindingUnavailable)

	// 无外部 cache 时内存兜底（有界 sessionMemoryCache）仍保持隔离、命中与过期清理。
	memSvc := &OpenAIGatewayService{cfg: cprTestConfig(), accountRepo: repo}
	defer memSvc.CloseOpenAIWSPool()
	require.NoError(t, memSvc.BindCPRVideoFileAccount(context.Background(), &groupID, 101, "file_mem", acc.ID))
	require.Equal(t, 1, memSvc.cprVideoFileBindings.ItemCount())
	resolved, err = memSvc.ResolveCPRVideoFileAccount(context.Background(), &groupID, 101, "file_mem")
	require.NoError(t, err)
	require.Equal(t, acc.ID, resolved.ID)
	_, err = memSvc.ResolveCPRVideoFileAccount(context.Background(), &groupID, 102, "file_mem")
	require.ErrorIs(t, err, ErrCPRVideoFileUnavailable)

	// 过期条目在后台/手动 sweep 时应被回收，避免无限增长。
	memSvc.cprVideoFileBindings.Store("10:expired-test", cprVideoFileBindingEntry{
		accountID: acc.ID,
		expiresAt: time.Now().Add(-time.Second),
	})
	memSvc.cprVideoFileBindings.sweepExpired()
	require.Equal(t, 1, memSvc.cprVideoFileBindings.ItemCount())
}

func TestForwardCPRNativeVideoPreservesWireAndHandles202(t *testing.T) {
	groupID := int64(7)

	t.Run("create_file_preserves_zstd_and_binds_before_commit", func(t *testing.T) {
		seen := &rawRelaySeen{}
		svc, account := rawRelayTestSetup(t, func(w http.ResponseWriter, r *http.Request) {
			seen.record(r)
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-Gateway-Request-Id", "req_cpr_vid_1")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"file_id":"file_created_999","upload_url":"https://blob.example/upload"}`)
		})
		defer svc.CloseOpenAIWSPool()
		cache := &cprVideoCacheStub{}
		svc.cache = cache

		plain := []byte(`{"file_name":"clip.mp4","file_size":95737,"use_case":"codex","codex_model":"gpt-6.3-astra"}`)
		enc, err := zstd.NewWriter(nil)
		require.NoError(t, err)
		wire := enc.EncodeAll(plain, nil)
		enc.Close()

		c, rec, body := rawRelayTestContext(t, context.Background(), "/backend-api/files", wire, "zstd", nil)
		res, err := svc.ForwardCPRNativeVideo(context.Background(), c, account, body, CPRNativeVideoForwardOptions{
			GroupID:              &groupID,
			APIKeyID:             101,
			RequestedModel:       "gpt-6.3-astra",
			CaptureCreatedFileID: true,
		})
		require.NoError(t, err)
		require.NotNil(t, res)
		require.Equal(t, http.StatusOK, res.StatusCode)
		require.Equal(t, "file_created_999", res.CreatedFileID)
		require.Equal(t, "/v1/openai/backend-api/files", seen.path)
		require.Equal(t, wire, seen.rawBody)
		require.Equal(t, "zstd", seen.header.Get("Content-Encoding"))
		require.Equal(t, "req_cpr_vid_1", rec.Header().Get("X-Gateway-Request-Id"))
		require.Contains(t, rec.Body.String(), "file_created_999")
		require.Equal(t, account.ID, cache.entries[cprVideoStubKey(groupID, cprVideoFileCacheKey(101, "file_created_999"))])
	})

	t.Run("create_file_redis_bind_failure_does_not_commit_200", func(t *testing.T) {
		svc, account := rawRelayTestSetup(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"file_id":"file_unbound","upload_url":"https://blob.example/upload"}`)
		})
		defer svc.CloseOpenAIWSPool()
		svc.cache = &cprVideoCacheStub{setErr: errors.New("redis write timeout")}

		plain := []byte(`{"file_name":"clip.mp4","file_size":1024}`)
		c, rec, body := rawRelayTestContext(t, context.Background(), "/v1/openai/backend-api/files", plain, "", nil)
		_, err := svc.ForwardCPRNativeVideo(context.Background(), c, account, body, CPRNativeVideoForwardOptions{
			GroupID:              &groupID,
			APIKeyID:             101,
			CaptureCreatedFileID: true,
		})
		require.ErrorIs(t, err, ErrCPRVideoFileBindingUnavailable)
		require.False(t, IsResponseCommitted(c))
		require.Empty(t, rec.Body.String())
	})

	t.Run("create_file_missing_file_id_does_not_commit_200", func(t *testing.T) {
		svc, account := rawRelayTestSetup(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"upload_url":"https://blob.example/upload"}`)
		})
		defer svc.CloseOpenAIWSPool()

		plain := []byte(`{"file_name":"clip.mp4","file_size":1024}`)
		c, rec, body := rawRelayTestContext(t, context.Background(), "/v1/openai/backend-api/files", plain, "", nil)
		_, err := svc.ForwardCPRNativeVideo(context.Background(), c, account, body, CPRNativeVideoForwardOptions{
			GroupID:              &groupID,
			APIKeyID:             101,
			CaptureCreatedFileID: true,
		})
		require.Error(t, err)
		require.False(t, IsResponseCommitted(c))
		require.Empty(t, rec.Body.String())
	})

	t.Run("create_file_gzip_response_decoded_and_bound", func(t *testing.T) {
		var gzBuf bytes.Buffer
		gw := gzip.NewWriter(&gzBuf)
		_, _ = gw.Write([]byte(`{"file_id":"file_gz_01","upload_url":"https://blob.example/gz"}`))
		require.NoError(t, gw.Close())

		svc, account := rawRelayTestSetup(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Encoding", "gzip")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(gzBuf.Bytes())
		})
		defer svc.CloseOpenAIWSPool()
		cache := &cprVideoCacheStub{}
		svc.cache = cache

		plain := []byte(`{"file_name":"clip.mp4","file_size":1024}`)
		c, rec, body := rawRelayTestContext(t, context.Background(), "/v1/openai/backend-api/files", plain, "", nil)
		res, err := svc.ForwardCPRNativeVideo(context.Background(), c, account, body, CPRNativeVideoForwardOptions{
			GroupID:              &groupID,
			APIKeyID:             101,
			CaptureCreatedFileID: true,
		})
		require.NoError(t, err)
		require.Equal(t, "file_gz_01", res.CreatedFileID)
		require.Empty(t, rec.Header().Get("Content-Encoding"))
		require.Contains(t, rec.Body.String(), "file_gz_01")
	})

	t.Run("create_file_identity_encoding_accepted", func(t *testing.T) {
		svc, account := rawRelayTestSetup(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Encoding", "identity")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"file_id":"file_id_01","upload_url":"https://blob.example/id"}`)
		})
		defer svc.CloseOpenAIWSPool()
		cache := &cprVideoCacheStub{}
		svc.cache = cache

		plain := []byte(`{"file_name":"clip.mp4","file_size":1024}`)
		c, rec, body := rawRelayTestContext(t, context.Background(), "/v1/openai/backend-api/files", plain, "", nil)
		res, err := svc.ForwardCPRNativeVideo(context.Background(), c, account, body, CPRNativeVideoForwardOptions{
			GroupID:              &groupID,
			APIKeyID:             101,
			CaptureCreatedFileID: true,
		})
		require.NoError(t, err)
		require.Equal(t, "file_id_01", res.CreatedFileID)
		require.Empty(t, rec.Header().Get("Content-Encoding"))
		require.Contains(t, rec.Body.String(), "file_id_01")
	})

	t.Run("create_file_gzip_decompressed_over_limit_rejected", func(t *testing.T) {
		var gzBuf bytes.Buffer
		gw := gzip.NewWriter(&gzBuf)
		_, _ = gw.Write(bytes.Repeat([]byte("a"), 2048))
		require.NoError(t, gw.Close())

		svc, account := rawRelayTestSetup(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Encoding", "gzip")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(gzBuf.Bytes())
		})
		defer svc.CloseOpenAIWSPool()
		svc.cfg.Gateway.UpstreamResponseReadMaxBytes = 512

		plain := []byte(`{"file_name":"clip.mp4","file_size":1024}`)
		c, rec, body := rawRelayTestContext(t, context.Background(), "/v1/openai/backend-api/files", plain, "", nil)
		_, err := svc.ForwardCPRNativeVideo(context.Background(), c, account, body, CPRNativeVideoForwardOptions{
			GroupID:              &groupID,
			APIKeyID:             101,
			CaptureCreatedFileID: true,
		})
		require.ErrorIs(t, err, ErrUpstreamResponseBodyTooLarge)
		require.Equal(t, http.StatusBadGateway, rec.Code)
	})

	t.Run("mcp_initialized_returns_202_empty_body", func(t *testing.T) {
		seen := &rawRelaySeen{}
		svc, account := rawRelayTestSetup(t, func(w http.ResponseWriter, r *http.Request) {
			seen.record(r)
			w.WriteHeader(http.StatusAccepted)
		})
		defer svc.CloseOpenAIWSPool()
		body := []byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)
		c, rec, reqBody := rawRelayTestContext(t, context.Background(), "/v1/openai/backend-api/ps/mcp", body, "", nil)
		res, err := svc.ForwardCPRNativeVideo(context.Background(), c, account, reqBody, CPRNativeVideoForwardOptions{AllowStream: true})
		require.NoError(t, err)
		require.Equal(t, http.StatusAccepted, res.StatusCode)
		require.Equal(t, http.StatusAccepted, rec.Code)
		require.Empty(t, rec.Body.String())
		require.Equal(t, "/v1/openai/backend-api/ps/mcp", seen.path)
	})

	t.Run("mcp_sse_response_streams", func(t *testing.T) {
		svc, account := rawRelayTestSetup(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"ok\":true}}\n\n")
		})
		defer svc.CloseOpenAIWSPool()
		body := []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
		c, rec, reqBody := rawRelayTestContext(t, context.Background(), "/v1/openai/backend-api/ps/mcp", body, "", nil)
		res, err := svc.ForwardCPRNativeVideo(context.Background(), c, account, reqBody, CPRNativeVideoForwardOptions{AllowStream: true})
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, res.StatusCode)
		require.Equal(t, "text/event-stream", rec.Header().Get("Content-Type"))
		require.Contains(t, rec.Body.String(), `"ok":true`)
	})

	t.Run("non_create_preserves_unhandled_content_encoding", func(t *testing.T) {
		svc, account := rawRelayTestSetup(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Encoding", "br")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("raw-brotli-bytes"))
		})
		defer svc.CloseOpenAIWSPool()
		body := []byte(`{}`)
		c, rec, reqBody := rawRelayTestContext(t, context.Background(), "/v1/openai/backend-api/files/file_1/uploaded", body, "", nil)
		_, err := svc.ForwardCPRNativeVideo(context.Background(), c, account, reqBody, CPRNativeVideoForwardOptions{})
		require.NoError(t, err)
		require.Equal(t, "br", rec.Header().Get("Content-Encoding"))
		require.Equal(t, "raw-brotli-bytes", rec.Body.String())
	})

	t.Run("upstream_400_passed_through_without_failover", func(t *testing.T) {
		svc, account := rawRelayTestSetup(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"type":"invalid_request_error","code":"invalid_video_request","message":"bad tool"}}`)
		})
		defer svc.CloseOpenAIWSPool()
		body := []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"video_understanding.video_view","arguments":{"source_ref":"sediment://file_1"}}}`)
		c, rec, reqBody := rawRelayTestContext(t, context.Background(), "/v1/openai/backend-api/ps/mcp", body, "", nil)
		_, err := svc.ForwardCPRNativeVideo(context.Background(), c, account, reqBody, CPRNativeVideoForwardOptions{AllowStream: true})
		require.Error(t, err)
		var failover *UpstreamFailoverError
		require.False(t, errors.As(err, &failover))
		require.Equal(t, http.StatusBadRequest, rec.Code)
		require.Contains(t, rec.Body.String(), "invalid_video_request")
	})
}
