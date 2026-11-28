package proxy

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/icefairy/xuanji/internal/config"
	"github.com/icefairy/xuanji/internal/provider/qoder"
	"github.com/icefairy/xuanji/internal/router"
	"github.com/icefairy/xuanji/internal/store"
)

// 本文件验证 Qoder（账号池 + 自带 SSE 信封）接入璇玑流的接缝。
//
// 为什么必须单测这一层：Qoder 与 CodeBuddy/Cline 在**流式**上有一个根本差异——
// 前两者的 SSE 就是裸 OpenAI chunk，逐行透传即可；Qoder 每一帧外面还包了一层
// 自有信封（{"headers","body","statusCodeValue"}）与私有 event:finish。
// 若不重格式化就透传，客户端会拿到完全无法解析的流（这条路径没有任何其它单测覆盖，
// 而线上表现为「客户端不报错但一个字都读不出来」，极难定位）。

// newQoderTestStore 造一个带 qoder 账号的临时库。
// 账号里的 credential_json 是自包含的，因此测试不依赖本机 qodercli 登录态。
func newQoderTestStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "xuanji.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { st.Close() })

	// credential_json 只存厂商专属信息（机器标识/组织/数据策略）；
	// 签名字段由璇玑自产，不入库也不依赖外部文件。
	snapshot, _ := json.Marshal(map[string]any{
		"machine_id": "machine-a", "data_policy_agreed": true,
	})
	if _, err := st.CreateVendorAccount(&store.VendorAccount{
		Vendor: "qoder", Name: "acc", UID: "u-qoder",
		AccessToken: "dt-x", RefreshToken: "drt-y",
		ExpiresAt:      1 << 62, // 远未来：不触发刷新
		CredentialJSON: string(snapshot),
		Enabled:        true, AutoCheckin: false,
	}); err != nil {
		t.Fatalf("create vendor account: %v", err)
	}
	return st
}

// newQoderHandler 构造一个上游为 qoder 账号池的 Handler。
func newQoderHandler(t *testing.T, st *store.Store, upstreamURL string) *Handler {
	t.Helper()
	cfg := &config.Config{
		Upstreams: []config.Upstream{{
			Name:    "qoder",
			Type:    "qoder",
			Vendor:  "qoder",
			BaseURL: "http://127.0.0.1:1", // 故意不可达：证明没走通用路径
			APIKey:  "sk-should-not-be-used",
			Models:  []string{"qfmodel"},
		}},
		Routing: config.Routing{
			DefaultStrategy: "primary_backup",
			Rules: []config.Rule{
				{Model: "qfmodel", Upstreams: []string{"qoder"}, Strategy: "primary_backup"},
			},
		},
	}
	h := New(cfg, router.New(cfg), nil)
	h.SetStore(st)
	h.SetRecorder(store.NewRecorder(st))
	// 凭证全部来自 DB（签名字段自产），测试不依赖本机 qodercli 登录态。
	pool := qoder.NewPool(st, qoder.NewClient(upstreamURL, 30*1e9), "qoder", nil)
	h.SetVendorPool("qoder", pool)
	return h
}

// envelope 按 Qoder 上游真实形态包装一帧。
func envelope(t *testing.T, body string) string {
	t.Helper()
	b, err := json.Marshal(map[string]any{
		"headers":         map[string][]string{"Content-Type": {"application/json"}},
		"body":            body,
		"statusCodeValue": 200,
		"statusCode":      "OK",
	})
	if err != nil {
		t.Fatalf("marshal envelope: %v", err)
	}
	return "data:" + string(b) + "\n\n"
}

// TestQoderStreamIsReformatted 是「流必须重格式化」的核心回归：
// 客户端流里不得出现上游信封痕迹，且内容与 [DONE] 收尾都要正确。
func TestQoderStreamIsReformatted(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(envelope(t, `{"choices":[{"delta":{"content":"你"},"index":0}],"model":"auto"}`)))
		_, _ = w.Write([]byte(envelope(t, `{"choices":[{"delta":{"content":"好"},"index":0}],"model":"auto"}`)))
		_, _ = w.Write([]byte("event:finish\ndata:{\"totalDuration\":12}\n\n"))
	}))
	defer srv.Close()

	h := newQoderHandler(t, newQoderTestStore(t), srv.URL)
	rec := doChat(t, h, `{"model":"qfmodel","stream":true,"messages":[{"role":"user","content":"hi"}]}`)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	out := rec.Body.String()

	if strings.Contains(out, "statusCodeValue") {
		t.Fatalf("上游信封字段泄漏到客户端流:\n%s", out)
	}
	if strings.Contains(out, "event: finish") || strings.Contains(out, `"totalDuration"`) {
		t.Fatalf("上游私有 finish 事件泄漏到客户端流:\n%s", out)
	}
	if strings.Contains(out, `"model":"auto"`) {
		t.Fatalf("上游内部模型名未被改写:\n%s", out)
	}
	if !strings.Contains(out, `"model":"qfmodel"`) {
		t.Fatalf("未改写为客户端请求的模型名:\n%s", out)
	}
	if !strings.Contains(out, "[DONE]") {
		t.Fatalf("流缺少 [DONE] 收尾:\n%s", out)
	}
	if !strings.Contains(out, `"content":"你"`) || !strings.Contains(out, `"content":"好"`) {
		t.Fatalf("内容丢失:\n%s", out)
	}
}

// TestQoderNonStreamAggregates 验证非流式由池层聚合（上游只支持流式）。
func TestQoderNonStreamAggregates(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(envelope(t, `{"choices":[{"delta":{"content":"聚合"},"index":0}]}`)))
		_, _ = w.Write([]byte(envelope(t, `{"choices":[{"delta":{"content":"成功"},"index":0,"finish_reason":"stop"}],"usage":{"prompt_tokens":7,"completion_tokens":3,"total_tokens":10}}`)))
		_, _ = w.Write([]byte("event:finish\ndata:{}\n\n"))
	}))
	defer srv.Close()

	h := newQoderHandler(t, newQoderTestStore(t), srv.URL)
	rec := doChat(t, h, `{"model":"qfmodel","messages":[{"role":"user","content":"hi"}]}`)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	var out struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage struct {
			PromptTokens     int64 `json:"prompt_tokens"`
			CompletionTokens int64 `json:"completion_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("响应不是合法 JSON: %v body=%s", err, rec.Body.String())
	}
	if len(out.Choices) != 1 || out.Choices[0].Message.Content != "聚合成功" {
		t.Fatalf("聚合内容错误: %+v", out.Choices)
	}
	if out.Choices[0].FinishReason != "stop" {
		t.Fatalf("finish_reason = %s", out.Choices[0].FinishReason)
	}
	if out.Usage.PromptTokens != 7 || out.Usage.CompletionTokens != 3 {
		t.Fatalf("usage 未透传: %+v", out.Usage)
	}
}

// TestQoderUpstreamSeesCosyHeaders 验证发往上游的请求带齐协议头。
func TestQoderUpstreamSeesCosyHeaders(t *testing.T) {
	var got http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(envelope(t, `{"choices":[{"delta":{"content":"ok"},"index":0}]}`)))
		_, _ = w.Write([]byte("event:finish\ndata:{}\n\n"))
	}))
	defer srv.Close()

	h := newQoderHandler(t, newQoderTestStore(t), srv.URL)
	rec := doChat(t, h, `{"model":"qfmodel","messages":[{"role":"user","content":"hi"}]}`)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	if got == nil {
		t.Fatal("上游没有收到请求")
	}
	if !strings.HasPrefix(got.Get("Authorization"), "Bearer COSY.") {
		t.Fatalf("Authorization = %q", got.Get("Authorization"))
	}
	// Cosy-Key 由璇玑自产（不再来自外部凭据）。
	if got.Get("Cosy-Key") == "" || got.Get("Cosy-Key") == "key-blob" {
		t.Fatalf("Cosy-Key 应为自产字段，实际 %q", got.Get("Cosy-Key"))
	}
	if got.Get("X-Model-Key") != "qfmodel" {
		t.Fatalf("X-Model-Key = %q", got.Get("X-Model-Key"))
	}
	// 上游只接受流式：即使客户端要非流式，池层也必须以流式请求。
	if got.Get("Accept") != "text/event-stream" {
		t.Fatalf("Accept = %q", got.Get("Accept"))
	}
}
