package proxy

import (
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

// 本文件锁定「账号池路径的不可重试 4xx 透传」必须把上游错误摘要落进 error_detail。
//
// 背景（2026-10-10 实测）：codebuddy 当天 28 条 status=400 记录的 error_detail
// **全部为空**（28/28）：
//
//	DB：  ts=2026-10-10T15:00:49Z upstream=codebuddy model=deepseek-v4-flash status=400 error_detail=""
//	日志：23:00:49 INFO chat/completions ... upstream=codebuddy status=400 duration=6.44s
//
// 根因：forwardViaVendorPool 的「不可重试 4xx 透传」分支直接
// `return true, false, nil`（handled=true），既不返回 error，也没有任何途径把
// 上游响应体摘要交给 forwardOnce 的统一落库 defer —— 该 defer 只读它自己的
// `errorDetail` 变量，而账号池分支从未给它赋值。
//
// 对比：通用路径的同位置会 `errorDetail = summarizeUpstreamError(respBody)`（proxy.go），
// 不可重试 4xx 因此能带上 `message=…`。两条链路口径不一致，管理页「请求日志」
// 只能看到光秃秃的 400，管理员无从判断上游到底说了什么。

// newVendor400Handler 构造「账号池上游返回不可重试 400」的 Handler。
func newVendor400Handler(t *testing.T, status int, respBody string) (*Handler, *store.Store) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "xuanji.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { st.Close() })

	// 上游返回 400：CodeBuddy 只支持流式，池层会把响应交给调用方
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(respBody))
	}))
	t.Cleanup(srv.Close)

	if _, err := st.CreateVendorAccount(&store.VendorAccount{
		Vendor: "codebuddy", Name: "acct-a", UID: "u-1",
		AccessToken: "at-1", RefreshToken: "rt",
		ExpiresAt: 1 << 62, Enabled: true,
	}); err != nil {
		t.Fatalf("create vendor account: %v", err)
	}

	cfg := &config.Config{
		Upstreams: []config.Upstream{{
			Name: "codebuddy", Type: "openai", Vendor: "codebuddy",
			BaseURL: "http://127.0.0.1:1/v1", APIKey: "sk-unused", Priority: 10, Weight: 100,
			Models: []string{"deepseek-v4-flash"},
		}},
		Routing: config.Routing{
			DefaultStrategy: "primary_backup",
			Rules: []config.Rule{
				{Model: "deepseek-v4-flash", Upstreams: []string{"codebuddy"}, Strategy: "primary_backup"},
			},
		},
		// 400 不在白名单 → 走「不可重试 4xx 透传」分支（handled=true）
		Retry: config.Retry{MaxRetries: 3, RetryStatuses: []int{429, 500, 502, 503, 504}},
	}
	h := New(cfg, router.New(cfg), nil)
	h.SetStore(st)
	h.SetRecorder(store.NewRecorder(st))
	h.SetVendorPool("codebuddy", codebuddy.NewPool(st, codebuddy.NewClient(srv.URL, 30*1e9), "codebuddy", nil))
	return h, st
}

// TestVendor_NonRetryable4xxRecordsUpstreamDetail 验证账号池路径透传不可重试 4xx 时，
// request_log.error_detail 必须带上上游错误摘要（与通用路径口径一致）。
func TestVendor_NonRetryable4xxRecordsUpstreamDetail(t *testing.T) {
	const upstreamMsg = "Model hy4-preview is not available for your plan"
	body := `{"error":{"message":"` + upstreamMsg + `","type":"invalid_request_error"}}`
	h, st := newVendor400Handler(t, http.StatusBadRequest, body)

	rec := doChat(t, h, `{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"hi"}],"stream":true}`)
	h.recorder.Close() // flush

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400（不可重试 4xx 应透传客户端）; body=%s", rec.Code, rec.Body.String())
	}

	var status int
	var detail string
	rows, err := st.DB().Query(`SELECT status, error_detail FROM request_log WHERE upstream='codebuddy' ORDER BY id DESC LIMIT 1`)
	if err != nil {
		t.Fatalf("query request_log: %v", err)
	}
	defer rows.Close()
	if !rows.Next() {
		t.Fatal("账号池 4xx 透传应落库（否则请求日志页看不到这次失败）")
	}
	if err := rows.Scan(&status, &detail); err != nil {
		t.Fatal(err)
	}
	if status != http.StatusBadRequest {
		t.Errorf("落库 status = %d, want 400", status)
	}
	if strings.TrimSpace(detail) == "" {
		t.Fatalf("error_detail 为空 —— 账号池 4xx 透传丢失上游说明" +
			"（2026-10-10 实测：codebuddy 28 条 400 记录 error_detail 全为空）")
	}
	if !strings.Contains(detail, upstreamMsg) {
		t.Errorf("error_detail = %q, want 含上游 message %q", detail, upstreamMsg)
	}
}
