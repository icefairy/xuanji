package proxy

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/icefairy/xuanji/internal/config"
	"github.com/icefairy/xuanji/internal/health"
	"github.com/icefairy/xuanji/internal/router"
	"github.com/icefairy/xuanji/internal/store"
)

// 本文件覆盖「ocapi 类上游把错误包成 200」的三种形态：
//
//  1. 流式：200 + SSE 首事件 {"error":{...}}（free-limit / 其它）；
//  2. 非流式：200 + content 本身是错误文案；
//  3. 非流式：200 + stop 空内容（错误事件聚合后的空响应）。
//
// 三种都必须触发 failover（切到下一个上游），
// 否则「其余上游有额度」的场景下请求白白失败。

// newOcapiFailoverHandler 构造「主上游返回 200 包装错误 + 备用上游正常」的双上游 Handler。
// primaryKind 决定主上游的包装形态：sse_free_limit / sse_generic / content_text / stop_empty。
func newOcapiFailoverHandler(t *testing.T, primaryKind string) (*Handler, *int) {
	t.Helper()

	backupHits := 0
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		switch primaryKind {
		case "sse_free_limit":
			// ocapi 流式错误：先发 role chunk，再发 error 事件（free-limit）
			fmt.Fprint(w, `data: {"id":"x","choices":[{"index":0,"delta":{"role":"assistant","content":""},"finish_reason":null}]}`+"\n\n")
			fmt.Fprint(w, `data: {"error":{"message":"{\"type\":\"provider.free-limit\",\"message\":\"Free usage limit reached.\"}","type":"free_limit","status":429}}`+"\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
		case "sse_generic":
			fmt.Fprint(w, `data: {"error":{"message":"internal daemon crash","type":"upstream_error","status":502}}`+"\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
		case "content_text":
			// 非流式 JSON：content 本身是错误文案
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"id":"x","choices":[{"index":0,"message":{"role":"assistant","content":"Free usage limit reached. Connect a provider or subscribe to OpenCode Go to keep going."},"finish_reason":"stop"}]}`)
		case "stop_empty":
			// 非流式 JSON：stop 空内容（错误事件聚合后的形态）
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"id":"x","choices":[{"index":0,"message":{"role":"assistant","content":""},"finish_reason":"stop"}]}`)
		}
	}))
	t.Cleanup(primary.Close)

	backup := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		backupHits++
		// 按客户端请求流式与否返回对应形态（与真实 OpenAI 上游一致）
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if s, _ := body["stream"].(bool); s {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, `data: {"id":"ok","choices":[{"index":0,"delta":{"role":"assistant","content":""},"finish_reason":null}]}`+"\n\n")
			fmt.Fprint(w, `data: {"id":"ok","choices":[{"index":0,"delta":{"content":"42"},"finish_reason":null}]}`+"\n\n")
			fmt.Fprint(w, `data: {"id":"ok","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`+"\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"ok","choices":[{"index":0,"message":{"role":"assistant","content":"42"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`)
	}))
	t.Cleanup(backup.Close)

	cfg := &config.Config{
		Upstreams: []config.Upstream{
			{
				Name: "ocapi", BaseURL: primary.URL, APIKey: "123",
				Type: "openai", Tier: "subscription", Priority: 10, Weight: 100,
				Models: []string{"hy4-flash"},
			},
			{
				Name: "ocapi-109", BaseURL: backup.URL, APIKey: "123",
				Type: "openai", Tier: "free", Priority: 20, Weight: 100,
				Models: []string{"hy4-flash"},
			},
		},
		Routing: config.Routing{
			DefaultStrategy: "primary_backup",
			Rules: []config.Rule{
				{Model: "hy4-flash", Upstreams: []string{"ocapi", "ocapi-109"}, Strategy: "primary_backup"},
			},
		},
		Retry: config.Retry{MaxRetries: 3, RetryStatuses: []int{429, 500, 502, 503, 504}},
	}
	hc := health.New(cfg)
	t.Cleanup(hc.Close)

	st, err := store.Open(filepath.Join(t.TempDir(), "xuanji.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { st.Close() })

	h := New(cfg, router.New(cfg), hc)
	h.SetStore(st)
	h.SetRecorder(store.NewRecorder(st))
	return h, &backupHits
}

// truncStr 安全截断（超长截断，避免 panic）。
func truncStr(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

func doOcapiChat(h *Handler, model string, stream bool) *httptest.ResponseRecorder {
	suffix := ""
	if stream {
		suffix = `,"stream":true`
	}
	body := fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"hi"}]%s}`, model, suffix)
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ChatCompletions(rec, req)
	return rec
}

// TestSSEFirstEventError_Failover：流式 200 + SSE 首事件 error（free-limit）
// → 必须 failover 到备用上游，客户端拿到正常补全。
func TestSSEFirstEventError_Failover(t *testing.T) {
	for _, kind := range []string{"sse_free_limit", "sse_generic"} {
		t.Run(kind, func(t *testing.T) {
			h, hits := newOcapiFailoverHandler(t, kind)
			rec := doOcapiChat(h, "hy4-flash", true)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
			}
			if *hits != 1 {
				t.Fatalf("backup hits = %d, want 1（必须切换到备用上游）", *hits)
			}
			if !strings.Contains(rec.Body.String(), `"content":"42"`) &&
				!strings.Contains(rec.Body.String(), `\\"content\\":\\"42\\"`) {
				t.Fatalf("流式响应应来自备用上游的正常内容, got: %s", truncStr(rec.Body.String(), 300))
			}
			var errObj map[string]any
			if strings.Contains(rec.Body.String(), `"free_limit"`) || strings.Contains(rec.Body.String(), `"upstream_error"`) {
				if err := json.Unmarshal(rec.Body.Bytes(), &errObj); err == nil {
					if _, has := errObj["error"]; has {
						t.Fatalf("错误事件不应透传给客户端: %s", truncStr(rec.Body.String(), 200))
					}
				}
			}
		})
	}
}

// TestWrappedErrorContent_Failover：非流式 200 + content 是错误文案 → failover。
func TestWrappedErrorContent_Failover(t *testing.T) {
	h, hits := newOcapiFailoverHandler(t, "content_text")
	rec := doOcapiChat(h, "hy4-flash", false)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	if *hits != 1 {
		t.Fatalf("backup hits = %d, want 1（content 错误文案必须 failover）", *hits)
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("响应非合法 JSON: %v", err)
	}
	choices, _ := out["choices"].([]any)
	if len(choices) == 0 {
		t.Fatalf("无 choices: %s", rec.Body.String())
	}
	c0, _ := choices[0].(map[string]any)
	msg, _ := c0["message"].(map[string]any)
	if got, _ := msg["content"].(string); !strings.Contains(got, "42") {
		t.Fatalf("应拿到备用上游的答案，got: %q", got)
	}
}

// TestStopEmptyCompletion_Failover：非流式 200 + stop 空内容 → failover。
func TestStopEmptyCompletion_Failover(t *testing.T) {
	h, hits := newOcapiFailoverHandler(t, "stop_empty")
	rec := doOcapiChat(h, "hy4-flash", false)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	if *hits != 1 {
		t.Fatalf("backup hits = %d, want 1（stop 空内容必须 failover）", *hits)
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("响应非合法 JSON: %v", err)
	}
	choices, _ := out["choices"].([]any)
	if len(choices) == 0 {
		t.Fatalf("无 choices: %s", rec.Body.String())
	}
	c0, _ := choices[0].(map[string]any)
	msg, _ := c0["message"].(map[string]any)
	if got, _ := msg["content"].(string); !strings.Contains(got, "42") {
		t.Fatalf("应拿到备用上游的答案，got: %q", got)
	}
}

// TestNormalCompletion_NoFailover：正常上游（无包装错误）不应触发切换。
func TestNormalCompletion_NoFailover(t *testing.T) {
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		stream := strings.Contains(r.URL.RawQuery, "stream=true") ||
			strings.Contains(r.Header.Get("Content-Type"), "json") // 总是 JSON，按 body 判断
		_ = stream
		// 请求体里 stream=true 时回 SSE，否则回 JSON（模拟 OpenAI 兼容上游）
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if s, _ := body["stream"].(bool); s {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, `data: {"id":"x","choices":[{"index":0,"delta":{"role":"assistant","content":"hello"},"finish_reason":null}]}`+"\n\n")
			fmt.Fprint(w, `data: {"id":"x","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`+"\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"x","choices":[{"index":0,"message":{"role":"assistant","content":"hello"},"finish_reason":"stop"}]}`)
	}))
	t.Cleanup(primary.Close)

	cfg := &config.Config{
		Upstreams: []config.Upstream{
			{Name: "ocapi", BaseURL: primary.URL, APIKey: "123",
				Type: "openai", Tier: "subscription", Priority: 10, Weight: 100,
				Models: []string{"m"}},
		},
		Routing: config.Routing{
			DefaultStrategy: "primary_backup",
			Rules:           []config.Rule{{Model: "m", Upstreams: []string{"ocapi"}}},
		},
		Retry: config.Retry{MaxRetries: 2, RetryStatuses: []int{429, 500, 502}},
	}
	hc := health.New(cfg)
	t.Cleanup(hc.Close)
	st, err := store.Open(filepath.Join(t.TempDir(), "xuanji.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	h := New(cfg, router.New(cfg), hc)
	h.SetStore(st)

	// 流式正常
	rec := doOcapiChat(h, "m", true)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "hello") {
		t.Fatalf("流式正常响应被破坏: %d %s", rec.Code, truncStr(rec.Body.String(), 200))
	}
	// 非流式正常
	rec = doOcapiChat(h, "m", false)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "hello") {
		t.Fatalf("非流式正常响应被破坏: %d %s", rec.Code, truncStr(rec.Body.String(), 200))
	}
}

// TestPeekSSEFirstEvent 直接单测 peekSSEFirstEvent 的分支行为。
func TestPeekSSEFirstEvent(t *testing.T) {
	cases := []struct {
		name    string
		input   string
		payload string
		isErr   bool
	}{
		{"错误事件", "data: {\"error\":{\"message\":\"x\"}}\n\ndata: [DONE]\n\n", `{"error":{"message":"x"}}`, true},
		{"正常事件", "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n", `{"choices":[{"delta":{"content":"hi"}}]}`, false},
		{"注释与空行", ": keep-alive\n\ndata: {\"choices\":[]}\n\n", `{"choices":[]}`, false},
		{"DONE先到", "data: [DONE]\n\n", "[DONE]", false},
		{"无空格data", "data:{\"error\":1}\n\n", `{"error":1}`, true},
		{"纯空流", "", "", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			br := bufio.NewReader(strings.NewReader(c.input))
			payload, isErr, consumed := peekSSEFirstEvent(br)
			if isErr != c.isErr {
				t.Fatalf("isErr = %v, want %v (payload=%q)", isErr, c.isErr, payload)
			}
			if c.isErr && payload != c.payload {
				t.Fatalf("payload = %q, want %q", payload, c.payload)
			}
			_ = consumed
		})
	}
}
