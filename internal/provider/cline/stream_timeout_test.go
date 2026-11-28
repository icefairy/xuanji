package cline

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/icefairy/xuanji/internal/provider/vendor"
)

// 本文件锁定「流式请求不得受 http.Client.Timeout 约束」（与 codebuddy 同源缺陷）。
//
// 背景（2026-10-14 实测）：provider 池 client 的 `Timeout = retry.upstream_timeout`（120s），
// 而 Go 的 `http.Client.Timeout` 覆盖整个请求生命周期、**包括读取响应体**，
// 因此会在流式转发期间把长时间输出的 SSE 流硬截断：
//
//	DB 实证（codebuddy）：status=502 duration=120131ms ttft_ms=3709（恒 120.0xx 秒）
//
// cline 的 chat 路径恒为流式（`upstreamStream = opts.Stream || isChatPath(path)`），
// 故同样受影响。

// TestDoRequestStreamIgnoresClientTimeout 验证：client Timeout 远小于上游输出间隔时，
// 流式请求仍能完整读到 SSE（不被截断）。
func TestDoRequestStreamIgnoresClientTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		f, _ := w.(http.Flusher)
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"A\"}}]}\n\n"))
		if f != nil {
			f.Flush()
		}
		time.Sleep(400 * time.Millisecond) // 远超 client Timeout(100ms)
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"B\"}}]}\n\n"))
		if f != nil {
			f.Flush()
		}
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer srv.Close()

	st := newClineTestStore(t)
	addClineAccount(t, st, "acc1", "workos:t1")

	// client Timeout 故意设得远小于上游输出间隔
	cl := NewClient(srv.URL, 100*time.Millisecond)
	pool := NewPool(st, cl, "cline", nil)

	res, err := pool.Forward(context.Background(), vendor.ForwardOptions{
		Body:   []byte(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`),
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
	if !strings.Contains(got, `"A"`) || !strings.Contains(got, `"B"`) {
		t.Errorf("流内容不完整（被截断）：%q", got)
	}
}
