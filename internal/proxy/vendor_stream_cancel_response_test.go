package proxy

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/icefairy/xuanji/internal/config"
	"github.com/icefairy/xuanji/internal/provider/codebuddy"
	"github.com/icefairy/xuanji/internal/router"
	"github.com/icefairy/xuanji/internal/store"
)

// 本文件覆盖「账号池上游在源头就因客户端断连失败」时的响应行为。
//
// 背景（2026-10-21 日志实测，workbuddy）：
//
//	22:14:14 WARN workbuddy 上游连接失败，换下一个账号 account_id=21 error="Post \"https://www.workbuddy.ai/v2/chat/completions\": context canceled"
//	22:14:14 WARN upstream failed, trying next upstream=workbuddy model=deepseek-v4-flash error="context canceled"
//	22:14:14 INFO chat/completions ... model=deepseek-v4-flash stream=true upstream="" status=502 duration=887ms
//
// 以及 11:50:51 同样的一对（workbuddy 断连 + status=502）。
//
// 与 2026-09-27 那批 502 的区别：那批是「上游已经接受连接、读 body 时被取消」
// （池返回 retryable=true 之外的路径，已由 vendor_cancel_record_test.go 覆盖落库语义）；
// 这里是 client.Do 阶段就返回 context canceled，账号池对上下文取消返回
// retryable=false（语义正确：客户端走了，换号无意义），主循环随即 break，
// 落到末尾兜底 `all upstreams failed` → 向已断开的客户端写 502。
//
// 判定：客户端主动关闭请求不是上游故障，不该产生 502 响应体，
// 也不该被记成上游失败（499 是落库语义，响应体不应该存在）。

// TestChatCompletions_VendorStreamClientCancelNotReportedAs502 验证：账号池上游
// 在 client.Do 阶段因客户端断连失败时，不得写出 502 响应。
func TestChatCompletions_VendorStreamClientCancelNotReportedAs502(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "xuanji.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	// 上游「接受连接但永不返回」：客户端取消后 client.Do 或读 body 报 context canceled
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		once.Do(func() { close(entered) })
		<-release
	}))
	defer up.Close()
	defer close(release)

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
			Models: []string{"hy4-preview"},
		}},
		Routing: config.Routing{
			DefaultStrategy: "primary_backup",
			Rules: []config.Rule{
				{Model: "hy4-preview", Upstreams: []string{"codebuddy"}, Strategy: "primary_backup"},
			},
		},
		Retry: config.Retry{MaxRetries: 3, RetryStatuses: []int{429, 500, 502, 503, 504}},
	}
	h := New(cfg, router.New(cfg), nil)
	h.SetStore(st)
	h.SetRecorder(store.NewRecorder(st))
	pool := codebuddy.NewPool(st, codebuddy.NewClient(up.URL, 5*60*1e9), "codebuddy", nil)
	h.SetVendorPool("codebuddy", pool)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"hy4-preview","messages":[{"role":"user","content":"hi"}],"stream":true}`)).WithContext(ctx)
	req.Header.Set("Content-Type", "application/json")

	var saw atomic.Bool
	go func() {
		select {
		case <-entered:
			saw.Store(true)
			cancel() // 客户端断开
		case <-release:
		}
	}()

	rec := httptest.NewRecorder()
	h.ChatCompletions(rec, req)
	h.recorder.Close() // flush

	if !saw.Load() {
		t.Fatal("precondition failed: 上游未被访问，测试未复现客户端断连场景")
	}
	if rec.Code == http.StatusBadGateway {
		t.Fatalf("客户端断连被报成 502（上游故障语义）；2026-10-21 实测 workbuddy "+
			"11:50:51 / 22:14:14 各一次; body=%s", rec.Body.String())
	}
}

// TestChatCompletions_UpstreamCancelStillReports502 反向保护：真正的上游侧
// 取消（不是客户端断连）必须照旧报 502，不得被上面的修复吞掉。
func TestChatCompletions_UpstreamCancelStillReports502(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "xuanji.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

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
			Models: []string{"hy4-preview"},
		}},
		Routing: config.Routing{
			DefaultStrategy: "primary_backup",
			Rules: []config.Rule{
				{Model: "hy4-preview", Upstreams: []string{"codebuddy"}, Strategy: "primary_backup"},
			},
		},
		Retry: config.Retry{MaxRetries: 0, RetryStatuses: []int{429, 500, 502, 503, 504}},
	}
	h := New(cfg, router.New(cfg), nil)
	h.SetStore(st)
	h.SetRecorder(store.NewRecorder(st))
	// 指向不可达端口：client.Do 立刻失败（connection refused），属真实上游/网络故障
	pool := codebuddy.NewPool(st, codebuddy.NewClient("http://127.0.0.1:1", 2*1e9), "codebuddy", nil)
	h.SetVendorPool("codebuddy", pool)

	// ctx 保持有效（客户端没有断开）
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"hy4-preview","messages":[{"role":"user","content":"hi"}],"stream":true}`))
	req.Header.Set("Content-Type", "application/json")

	rec := httptest.NewRecorder()
	h.ChatCompletions(rec, req)
	h.recorder.Close()

	if rec.Code != http.StatusBadGateway {
		t.Fatalf("连接拒绝（真实上游/网络故障）应报 502，got %d body=%s",
			rec.Code, rec.Body.String())
	}
}
