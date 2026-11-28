package admin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/icefairy/xuanji/internal/config"
	"github.com/icefairy/xuanji/internal/provider/codebuddy"
	"github.com/icefairy/xuanji/internal/provider/vendor"
	"github.com/icefairy/xuanji/internal/store"
)

// 背景（2026-09-17 实测）：管理页「测试上游」对 type=codebuddy 的上游恒返回 401。
//
// 原因：TestUpstream 是通用直连测试，用 up.APIKey 作 Bearer 打 BaseURL。
// 而 codebuddy 上游的真实凭证是账号池里各账号的 OAuth accessToken，
// up.APIKey 只是给旧 Node 代理（:3800）用的下游 key，对腾讯官方端点无效，
// 直连必然被 openresty/APISIX 拦成 401。
//
// 修复方向：TestUpstream 识别账号池上游（up.UsesVendorPool()），改走 pool.Forward()
// 复用真实转发链路；非账号池上游的行为保持不变（见 test_upstream_pipe_test.go）。

// newVendorTestHandler 造一个带 store + codebuddy 账号池的管理 Handler。
// mockEndpoint 为上游 mock 服务器地址，accountToken 为账号池里唯一账号的令牌。
func newVendorTestHandler(t *testing.T, mockEndpoint, accountToken string) (*Handler, *store.Store) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	if _, err := st.CreateVendorAccount(&store.VendorAccount{
		Vendor:      "codebuddy",
		Name:        "tester",
		UID:         "uid-1",
		AccessToken: accountToken,
		Domain:      "copilot.tencent.com",
		Enabled:     true,
		// 令牌未临近过期，避免测试触发刷新（刷新会打向 mock 的对话端点，语义不符）
		ExpiresAt:        time.Now().Add(30 * 24 * time.Hour).UnixMilli(),
		RefreshExpiresAt: time.Now().Add(60 * 24 * time.Hour).UnixMilli(),
	}); err != nil {
		t.Fatalf("create vendor account: %v", err)
	}

	cfg := &config.Config{Server: config.Server{Port: 8787}}
	h, hc := newTestHandler(t, cfg)
	t.Cleanup(hc.Close)
	h.SetStore(st)

	pool := codebuddy.NewPool(st, codebuddy.NewClient(mockEndpoint, 30*time.Second), "codebuddy", nil)
	h.SetVendorPool(func(vendorName string) vendor.Pool {
		if vendorName == "codebuddy" {
			return pool
		}
		return nil
	})
	return h, st
}

// vendorUpstream 造一条账号池类型上游（Vendor 非空 → UsesVendorPool 为 true）。
func vendorUpstream(baseURL, apiKey string) config.Upstream {
	return config.Upstream{
		Name:     "localcodebuddy",
		Type:     "openai",
		Vendor:   "codebuddy",
		BaseURL:  baseURL,
		APIKey:   apiKey,
		Models:   []string{"hy3"},
		Enabled:  true,
		Tier:     "free",
		Priority: 1,
		Weight:   170,
	}
}

// TestTestUpstream_VendorPoolUsesAccountToken 是本次 bug 的核心回归：
// 账号池上游的测试必须用账号 accessToken 鉴权（而非 up.APIKey），
// 并且打到 CodeBuddy 原生端点 /v2/chat/completions。
func TestTestUpstream_VendorPoolUsesAccountToken(t *testing.T) {
	const (
		accountToken  = "oauth-account-token"
		downstreamKey = "cb-65-downstream-key" // 对官方端点无效的那个 key
	)

	var gotAuth, gotPath string
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotPath = r.URL.Path
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		// 上游只支持流式：返回一段最小 SSE，非流式由池内聚合
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"role\":\"assistant\",\"content\":\"测试通过\"}}]}\n\n"))
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":5,\"completion_tokens\":3,\"total_tokens\":8}}\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer mock.Close()

	h, st := newVendorTestHandler(t, mock.URL, accountToken)
	defer st.Close()

	up := vendorUpstream(mock.URL, downstreamKey)
	h.cfg.Upstreams = []config.Upstream{up}

	rr := httptest.NewRecorder()
	payload, _ := json.Marshal(map[string]any{"model": "hy3", "max_tokens": 64})
	req := httptest.NewRequest(http.MethodPost, "/admin/upstreams/localcodebuddy/test", strings.NewReader(string(payload)))
	req.SetPathValue("name", "localcodebuddy")

	h.TestUpstream(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rr.Code, rr.Body.String())
	}

	// 核心断言：用的是账号 accessToken，不是下游 key
	if gotAuth != "Bearer "+accountToken {
		t.Errorf("上游收到 Authorization = %q, want %q（账号池应使用账号 accessToken）", gotAuth, "Bearer "+accountToken)
	}
	if strings.Contains(gotAuth, downstreamKey) {
		t.Errorf("Authorization 仍带着下游 API key %q（对官方端点无效，这正是 401 的根因）", downstreamKey)
	}
	// 账号池走原生 /v2 端点
	if gotPath != codebuddy.UpstreamChatPath {
		t.Errorf("上游路径 = %q, want %q", gotPath, codebuddy.UpstreamChatPath)
	}

	// 响应应被适配成标准 OpenAI 格式（前端 testUpstream 解析 choices[0].message.content）
	var out struct {
		Status string `json:"status"`
		Body   struct {
			Choices []struct {
				Message struct {
					Content string `json:"content"`
				} `json:"message"`
			} `json:"choices"`
		} `json:"body"`
		ViaAccount string `json:"via_account"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode response %q: %v", rr.Body.String(), err)
	}
	if out.Status != "ok" {
		t.Fatalf("status = %q, want ok; body = %s", out.Status, rr.Body.String())
	}
	if len(out.Body.Choices) == 0 || out.Body.Choices[0].Message.Content != "测试通过" {
		t.Errorf("响应体未适配成标准 OpenAI 结构: %s", rr.Body.String())
	}
	if !strings.Contains(out.ViaAccount, "tester") {
		t.Errorf("via_account = %q, 应包含实际承接的账号名 %q（便于排查）", out.ViaAccount, "tester")
	}
}

// TestTestUpstream_VendorPoolMissingConfig 账号池未注册/未配置 vendor 时，
// 应给出可操作的错误提示，且绝不退化成「用 APIKey 裸直连」拿回误导性的 401。
func TestTestUpstream_VendorPoolMissingConfig(t *testing.T) {
	const downstreamKey = "cb-65-downstream-key"

	var hit int
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hit++
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer mock.Close()

	// 上游声明了 vendor=codebuddy，但不注入账号池 → 模拟池未注册
	cfg := &config.Config{Server: config.Server{Port: 8787}}
	h, hc := newTestHandler(t, cfg)
	defer hc.Close()
	h.cfg.Upstreams = []config.Upstream{vendorUpstream(mock.URL, downstreamKey)}

	rr := httptest.NewRecorder()
	payload, _ := json.Marshal(map[string]any{"model": "hy3"})
	req := httptest.NewRequest(http.MethodPost, "/admin/upstreams/localcodebuddy/test", strings.NewReader(string(payload)))
	req.SetPathValue("name", "localcodebuddy")

	h.TestUpstream(rr, req)

	if hit != 0 {
		t.Errorf("账号池不可用时不应发起裸直连请求（发起了 %d 次，会拿回误导性的 401）", hit)
	}
	var out struct {
		Status string `json:"status"`
		Error  string `json:"error"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode response %q: %v", rr.Body.String(), err)
	}
	if out.Status != "fail" {
		t.Errorf("status = %q, want fail", out.Status)
	}
	if !strings.Contains(out.Error, "账号池") {
		t.Errorf("error = %q, 应说明账号池相关原因", out.Error)
	}
}

// TestTestUpstream_NonVendorStillDirect 回归：非账号池上游仍走原有直连逻辑
// （用 up.APIKey 打 BaseURL + /chat/completions），不能被本次改动影响。
func TestTestUpstream_NonVendorStillDirect(t *testing.T) {
	var gotAuth, gotPath string
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`))
	}))
	defer mock.Close()

	cfg := &config.Config{Server: config.Server{Port: 8787}}
	h, hc := newTestHandler(t, cfg)
	defer hc.Close()
	h.cfg.Upstreams = []config.Upstream{{
		Name:    "plain",
		Type:    "openai",
		BaseURL: mock.URL,
		APIKey:  "sk-plain",
		Models:  []string{"m"},
		Enabled: true,
	}}

	rr := httptest.NewRecorder()
	payload, _ := json.Marshal(map[string]any{"model": "m"})
	req := httptest.NewRequest(http.MethodPost, "/admin/upstreams/plain/test", strings.NewReader(string(payload)))
	req.SetPathValue("name", "plain")

	h.TestUpstream(rr, req)

	if gotAuth != "Bearer sk-plain" {
		t.Errorf("非账号池上游 Authorization = %q, want %q", gotAuth, "Bearer sk-plain")
	}
	if gotPath != "/chat/completions" {
		t.Errorf("非账号池上游路径 = %q, want /chat/completions", gotPath)
	}
}

// TestUpstreamByName_VendorFromConfig 回归 2026-09-17 线上 401 的真正根因：
// vendor 与 per_model_billing 一样存在 config 表（upstream.<name>.vendor），
// 不在 upstreams 表里。upstreamByName 从 DB 行重建 config.Upstream 时必须回填它，
// 否则 UsesVendorPool() 恒为 false，账号池上游会被当成普通上游走 APIKey 直连 → 401。
func TestUpstreamByName_VendorFromConfig(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	const name = "localcodebuddy"
	if err := st.CreateUpstream(&store.UpstreamRow{
		Name:    name,
		Type:    "openai",
		BaseURL: "https://copilot.tencent.com/v2",
		APIKey:  "cb-65-downstream-key",
		Tier:    "free",
		Models:  "hy3",
	}); err != nil {
		t.Fatalf("create upstream: %v", err)
	}
	if err := st.SetConfig("upstream."+name+".vendor", "codebuddy"); err != nil {
		t.Fatalf("set config: %v", err)
	}

	cfg := &config.Config{Server: config.Server{Port: 8787}}
	h, hc := newTestHandler(t, cfg)
	defer hc.Close()
	h.SetStore(st)

	up := h.upstreamByName(name)
	if up == nil {
		t.Fatalf("upstreamByName(%q) = nil", name)
	}
	if up.Vendor != "codebuddy" {
		t.Errorf("up.Vendor = %q, want %q（须从 config 表回填）", up.Vendor, "codebuddy")
	}
	if !up.UsesVendorPool() {
		t.Error("UsesVendorPool() = false，账号池上游会被误判成普通上游（这正是 401 的根因）")
	}
	if !up.IsCodeBuddy() {
		t.Error("IsCodeBuddy() = false，want true")
	}
}
