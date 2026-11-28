package codebuddy

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// 本文件锁定「流式请求不得受 http.Client.Timeout 约束」。
//
// 背景（2026-10-14 实测）：provider 池的 client 是
// `&http.Client{Timeout: cfg.Retry.UpstreamTimeout}`（=120s，见 cmd/server/main.go）。
// Go 的 `Client.Timeout` **覆盖整个请求生命周期，包括读取响应体**，
// 因此它会在流式转发期间把长时间输出的 SSE 流硬截断：
//
//	WARN upstream stream read error error="context deadline exceeded (Client.Timeout or ...)"
//	WARN codebuddy 流转发中断 ...
//	DB：  status=502 duration=120131ms ttft_ms=3709   ← 恒 120.0xx 秒，首 token 只用了 3.7s
//
// 而 forwardOnce 的注释明确写着「流式**不能**加超时……流式的时限由客户端请求
// context 与服务器 ReadTimeout 掌控，与通用转发路径一致」——它确实没给流式加
// ctx 超时，但**漏了 client 自带的 Timeout**，设计意图未真正落实。
// 通用转发路径的 client 无 Timeout（config.NewClientWithPiFingerprint 只设 Transport），
// 两条链路口径不一致。

// TestForwardStreamIgnoresClientTimeout 验证：即便 client 配了很短的 Timeout，
// 流式请求也不会被它截断（超时应由调用方 ctx 掌控）。
func TestForwardStreamIgnoresClientTimeout(t *testing.T) {
	// 上游：先给一帧，再保持连接 400ms 后才继续 —— 超过 client 的 100ms Timeout
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		f, _ := w.(http.Flusher)
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"A\"}}]}\n\n"))
		if f != nil {
			f.Flush()
		}
		time.Sleep(400 * time.Millisecond)
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"B\"}}]}\n\n"))
		if f != nil {
			f.Flush()
		}
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer srv.Close()

	st := newTestStore(t)
	addAccount(t, st, "a1", "at-1", 100, 100)

	// client Timeout 故意设得远小于上游输出间隔
	cl := NewClient(srv.URL, 100*time.Millisecond)
	pool := NewPool(st, cl, "codebuddy", nil)

	res, err := pool.Forward(context.Background(), ForwardOptions{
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

	// 读完整条流：若被 client Timeout 截断，这里会报 context deadline exceeded
	body, rerr := io.ReadAll(res.Stream)
	if rerr != nil {
		t.Fatalf("读流失败: %v —— 流被 client Timeout(%v) 截断，"+
			"而 forwardOnce 注释明确要求「流式不能加超时，时限由调用方 ctx 掌控」",
			rerr, 100*time.Millisecond)
	}
	got := string(body)
	if !strings.Contains(got, `"A"`) || !strings.Contains(got, `"B"`) {
		t.Errorf("流内容不完整（被截断）：%q", got)
	}
}

// TestForwardNonStreamStillHonorsClientTimeout 反向保护：
// 非流式请求仍应受超时约束（避免上游挂死时无限等待）。
func TestForwardNonStreamStillHonorsClientTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		f, _ := w.(http.Flusher)
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"A\"}}]}\n\n"))
		if f != nil {
			f.Flush()
		}
		time.Sleep(600 * time.Millisecond) // 远超 client Timeout
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer srv.Close()

	st := newTestStore(t)
	addAccount(t, st, "a1", "at-1", 100, 100)

	cl := NewClient(srv.URL, 150*time.Millisecond)
	pool := NewPool(st, cl, "codebuddy", nil)

	// 非流式：整体一次读完，应被超时打断（返回错误）
	_, err := pool.Forward(context.Background(), ForwardOptions{
		Body:   []byte(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`),
		Stream: false,
	})
	if err == nil {
		t.Error("非流式请求应受超时约束（上游挂死时不能无限等待）")
	}
}
