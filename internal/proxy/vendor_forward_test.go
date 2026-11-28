package proxy

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/icefairy/xuanji/internal/config"
	"github.com/icefairy/xuanji/internal/provider/codebuddy"
	"github.com/icefairy/xuanji/internal/router"
	"github.com/icefairy/xuanji/internal/store"
)

// 本文件验证「厂商账号池」类型上游接入璇玑转发链路的接缝：
// 配了 vendor 的上游必须走账号池（而不是拿 api_key 直接打上游），
// 且账号池返回的响应要按与通用路径一致的口径写回客户端。
//
// 之所以单独写：这段逻辑是 internal/proxy 与 internal/provider/codebuddy 的接缝，
// 两边各自的单测都覆盖不到——池单测不知道璇玑的响应约定，proxy 单测不知道账号池。

// newVendorTestStore 造一个带账号的临时库。
func newVendorTestStore(t *testing.T, accessToken string) *store.Store {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "xuanji.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	_, err = st.CreateVendorAccount(&store.VendorAccount{
		Vendor: "codebuddy", Name: "acct-a", UID: "u-1",
		AccessToken: accessToken, RefreshToken: "rt",
		ExpiresAt: 1 << 62, // 远未来：避免触发刷新
		Enabled:   true, AutoCheckin: true,
	})
	if err != nil {
		t.Fatalf("create vendor account: %v", err)
	}
	return st
}

// newVendorHandler 构造一个上游为「厂商账号池」的 Handler。
func newVendorHandler(t *testing.T, st *store.Store, upstreamURL string, stream bool) *Handler {
	t.Helper()
	cfg := &config.Config{
		Upstreams: []config.Upstream{{
			Name:     "codebuddy",
			Type:     "openai", // 对话协议是 OpenAI 兼容，差异只在凭证形态
			Vendor:   "codebuddy",
			BaseURL:  "http://127.0.0.1:1/v1", // 故意不可达：证明没走通用路径
			APIKey:   "sk-should-not-be-used",
			Priority: 10,
			Models:   []string{"deepseek-v4-flash"},
		}},
		Routing: config.Routing{
			DefaultStrategy: "primary_backup",
			Rules: []config.Rule{
				{Model: "deepseek-v4-flash", Upstreams: []string{"codebuddy"}, Strategy: "primary_backup"},
			},
		},
	}
	h := New(cfg, router.New(cfg), nil)
	h.SetStore(st)
	h.SetRecorder(store.NewRecorder(st))
	pool := codebuddy.NewPool(st, codebuddy.NewClient(upstreamURL, 5*60*1e9), "codebuddy", nil)
	h.SetVendorPool("codebuddy", pool)
	_ = stream
	return h
}

// TestVendorUpstreamUsesAccountPool 验证配了 vendor 的上游走账号池转发。
//
// 关键断言：上游收到的是账号的 accessToken（而非 upstreams 表里的 api_key），
// 且请求路径是 CodeBuddy 原生的 /v2/chat/completions。
func TestVendorUpstreamUsesAccountPool(t *testing.T) {
	var gotAuth, gotPath string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotPath = r.URL.Path
		w.Header().Set("Content-Type", "text/event-stream")
		f, _ := w.(http.Flusher)
		_, _ = w.Write([]byte("data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"你好\"}}]}\n\n"))
		if f != nil {
			f.Flush()
		}
		_, _ = w.Write([]byte("data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":3,\"total_tokens\":13}}\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer upstream.Close()

	st := newVendorTestStore(t, "at-from-account")
	h := newVendorHandler(t, st, upstream.URL, false)

	rec := doChat(t, h, `{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"hi"}],"stream":false}`)

	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if gotAuth != "Bearer at-from-account" {
		t.Fatalf("上游应收到账号的 accessToken, got %q", gotAuth)
	}
	if gotPath != "/v2/chat/completions" {
		t.Fatalf("应打到 CodeBuddy 原生路径 /v2/chat/completions, got %q", gotPath)
	}
	// 非流式客户端应拿到聚合后的 chat.completion
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("响应不是合法 JSON: %v (%s)", err, rec.Body.String())
	}
	if out["object"] != "chat.completion" {
		t.Fatalf("非流式应返回 chat.completion, got %v", out["object"])
	}
	usage, _ := out["usage"].(map[string]any)
	if usage == nil || usage["prompt_tokens"].(float64) != 10 {
		t.Fatalf("usage 应保留, got %v", out["usage"])
	}
}

// TestVendorUpstreamStreamsThrough 验证流式请求把上游 SSE 透传给客户端。
func TestVendorUpstreamStreamsThrough(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		f, _ := w.(http.Flusher)
		for _, s := range []string{"你", "好"} {
			_, _ = w.Write([]byte(`data: {"choices":[{"delta":{"content":"` + s + `"}}]}` + "\n\n"))
			if f != nil {
				f.Flush()
			}
		}
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer upstream.Close()

	st := newVendorTestStore(t, "at-1")
	h := newVendorHandler(t, st, upstream.URL, true)

	rec := doChat(t, h, `{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"hi"}],"stream":true}`)

	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "你好") && !(strings.Contains(body, `"你"`) && strings.Contains(body, `"好"`)) {
		t.Fatalf("客户端应收到上游流内容, got %q", body)
	}
	if !strings.Contains(body, "[DONE]") {
		t.Fatalf("流应以 [DONE] 结束, got %q", body)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "text/event-stream") {
		t.Fatalf("流式响应 Content-Type 应为 SSE, got %q", ct)
	}
}

// TestVendorUpstreamMissingVendorConfig 验证配了 type=codebuddy 但缺 vendor 时给出明确 502，
// 而不是拿空 key 去打上游（否则故障现场只有上游 401，看不出根因）。
func TestVendorUpstreamMissingVendorConfig(t *testing.T) {
	cfg := &config.Config{
		Upstreams: []config.Upstream{{
			Name: "codebuddy", Type: "codebuddy",
			BaseURL: "http://127.0.0.1:1/v1", Priority: 10,
			Models: []string{"deepseek-v4-flash"},
		}},
		Routing: config.Routing{
			DefaultStrategy: "primary_backup",
			Rules: []config.Rule{
				{Model: "deepseek-v4-flash", Upstreams: []string{"codebuddy"}, Strategy: "primary_backup"},
			},
		},
	}
	h := New(cfg, router.New(cfg), nil)
	rec := doChat(t, h, `{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"hi"}],"stream":false}`)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("缺 vendor 配置应 502, got %d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "厂商标识") && !strings.Contains(rec.Body.String(), "vendor") {
		t.Fatalf("错误信息应提到 vendor 配置: %s", rec.Body.String())
	}
}

// TestVendorUpstreamEmptyPoolFailsOver 验证账号池为空时不算成功，且错误可重试（让上层切下一个上游）。
func TestVendorUpstreamEmptyPoolFailsOver(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "xuanji.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	cfg := &config.Config{
		Upstreams: []config.Upstream{{
			Name: "codebuddy", Type: "codebuddy", Vendor: "codebuddy",
			BaseURL: "http://127.0.0.1:1/v1", Priority: 10,
			Models: []string{"deepseek-v4-flash"},
		}},
		Routing: config.Routing{
			DefaultStrategy: "primary_backup",
			Rules: []config.Rule{
				{Model: "deepseek-v4-flash", Upstreams: []string{"codebuddy"}, Strategy: "primary_backup"},
			},
		},
	}
	h := New(cfg, router.New(cfg), nil)
	h.SetStore(st)
	h.SetVendorPool("codebuddy", codebuddy.NewPool(st, codebuddy.NewClient("http://127.0.0.1:1", 1e9), "codebuddy", nil))

	rec := doChat(t, h, `{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"hi"}],"stream":false}`)
	// 没有账号 → 池转发失败；最后一个候选时写 502
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("空账号池应 502, got %d body=%s", rec.Code, rec.Body.String())
	}
}

// arrearKeywordsForTest 暴露欠费关键词表供测试断言（防止两处各写一份而失同步）。
func arrearKeywordsForTest() []string { return arrearKeywords }

// TestVendorUpstreamAllAccountsExhaustedNotTreatedAsArrears 验证「账号全部耗尽」不会被
// 璇玑的欠费机制误判为整条上游欠费（账号额度耗尽是次日可自愈的）。
//
// 这是移植时最需要防的回归：上游池返回的 429 响应体若含 quota/余额不足等词，
// arrears 检测会把整条 codebuddy 上游停路由，等于整条免费通道消失。
func TestVendorUpstreamAllAccountsExhaustedNotTreatedAsArrears(t *testing.T) {
	keywords := arrearKeywordsForTest()
	body := `{"error":{"message":"all upstream accounts are temporarily unavailable, please retry later","type":"rate_limit_error","code":"upstream_accounts_exhausted"}}`
	lower := strings.ToLower(body)
	for _, kw := range keywords {
		if kw == "" {
			continue
		}
		if strings.Contains(lower, strings.ToLower(kw)) {
			t.Fatalf("账号耗尽的响应体命中欠费关键词 %q，会被误判为整条上游欠费: %s", kw, body)
		}
	}
}
