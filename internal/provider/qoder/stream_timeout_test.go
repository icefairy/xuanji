package qoder

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/icefairy/xuanji/internal/provider/vendor"
	"github.com/icefairy/xuanji/internal/store"
)

// 本文件锁定「流式请求不得受 http.Client.Timeout 约束」（与 codebuddy/cline 同源缺陷）。
//
// 背景（2026-10-14 实测）：provider 池 client 的 `Timeout = retry.upstream_timeout`（120s），
// 而 Go 的 `http.Client.Timeout` 覆盖整个请求生命周期、**包括读取响应体**，
// 因此会在流式转发期间把长时间输出的 SSE 流硬截断：
//
//	DB 实证（qoder）：status=502 duration=120023ms ttft_ms=8003（恒 120.0xx 秒）
//
// Qoder 上游只支持流式（非流式由本地聚合 SSE 信封），故 doInfer 一律用无总时长限制的 client。

// TestDoInferStreamIgnoresClientTimeout 验证：client Timeout 远小于上游输出间隔时，
// 流式请求仍能完整读到 SSE（不被截断）。
func TestDoInferStreamIgnoresClientTimeout(t *testing.T) {
	cred := &Credential{
		UID: "u1", AccessToken: "at", RefreshToken: "rt",
		EncryptUserInfo: "enc-info-blob", Key: "key-blob",
		DataPolicyAgreed: true,
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		f, _ := w.(http.Flusher)
		_, _ = w.Write([]byte(upstreamEnvelope(`{"choices":[{"delta":{"content":"A"}}]}`)))
		if f != nil {
			f.Flush()
		}
		time.Sleep(400 * time.Millisecond) // 远超 client Timeout(100ms)
		_, _ = w.Write([]byte(upstreamEnvelope(`{"choices":[{"delta":{"content":"B"}}]}`)))
		if f != nil {
			f.Flush()
		}
		_, _ = w.Write([]byte("data:[DONE]\n\n"))
	}))
	defer srv.Close()

	st, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	acct := testAccount(cred, "machine-1")
	acct.Vendor = "qoder"
	if _, err := st.CreateVendorAccount(acct); err != nil {
		t.Fatalf("create account: %v", err)
	}

	// client Timeout 故意设得远小于上游输出间隔
	cl := NewClient(srv.URL, 100*time.Millisecond)
	pool := NewPool(st, cl, "qoder", nil)

	res, err := pool.Forward(context.Background(), vendor.ForwardOptions{
		Body:   []byte(`{"model":"qfmodel","messages":[{"role":"user","content":"hi"}]}`),
		Stream: true,
	})
	if err != nil {
		t.Fatalf("Forward error: %v（流式不应被 client Timeout 打断）", err)
	}
	if res.Stream == nil {
		t.Fatal("流式请求应返回流")
	}
	defer res.Stream.Close()

	body, rerr := io.ReadAll(res.Stream)
	if rerr != nil {
		t.Fatalf("读流失败: %v —— 流被 client Timeout(%v) 截断", rerr, 100*time.Millisecond)
	}
	got := string(body)
	// 上游信封把内层 JSON 作为字符串字段，故内容以转义形式出现。
	if !strings.Contains(got, `A`) || !strings.Contains(got, `B`) {
		t.Errorf("流内容不完整（被截断）：%q", got)
	}
	if !strings.Contains(got, "[DONE]") {
		t.Errorf("未读到结束帧，流可能被截断：%q", got)
	}
}
