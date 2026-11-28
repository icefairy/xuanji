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

// 本文件覆盖「客户端断连导致的失败是否落库」。
//
// 背景（2026-09-27 实测）：hy4-preview（codebuddy 账号池，慢模型，单次常需 20~60s）
// 当天日志有 **301 条** `status=502`：
//
//	13:41:00 WARN codebuddy 上游连接失败，换下一个账号 account_id=1 error="read upstream body: context canceled"
//	13:41:00 WARN upstream failed, trying next upstream=codebuddy model=hy4-preview error="context canceled"
//	13:41:00 INFO chat/completions ... model=hy4-preview stream=false upstream="" status=502 duration=1m0.060018943s
//
// 而 DB 里 hy4-preview **0 条非 200 记录** —— 这些失败完全没落库。
//
// 根因：有两条落库路径，客户端断连时两条都不满足：
//   A) forwardOnce 的 defer：要求 handled=true；断连时 handled=false
//   B) 上层循环内联块：要求 `ferr != nil && retryable`；vendor 池对
//      context.Canceled 返回 retryable=false（见 vendor_forward.go，语义正确：
//      客户端已走，换号无意义）→ 不落库
//
// 后果：管理页「请求日志/成功率」看不到这批失败（当天 301 次），排障时只能翻
// supervisor 日志；且状态记为 502（上游故障语义），而流式路径对同一场景已改记 499
// （client closed request，见 2026-09-12 修复）——两条链路口径不一致。

// TestChatCompletions_VendorClientCancelIsRecorded 验证：账号池路径的**非流式**
// 请求因客户端断连失败时，必须落库且状态为 499（而非完全不落库/记 502）。
func TestChatCompletions_VendorClientCancelIsRecorded(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "xuanji.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	// 上游「已接受请求但永不返回 body」：客户端取消后读 body 报 context canceled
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
		strings.NewReader(`{"model":"hy4-preview","messages":[{"role":"user","content":"hi"}],"stream":false}`)).WithContext(ctx)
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
	h.ChatCompletions(httptest.NewRecorder(), req)
	h.recorder.Close() // flush

	rows, err := st.DB().Query(`SELECT endpoint, upstream, status, error_detail FROM request_log`)
	if err != nil {
		t.Fatalf("query request_log: %v", err)
	}
	defer rows.Close()

	n := 0
	var statuses []int
	for rows.Next() {
		var ep, up2, detail string
		var st2 int
		if err := rows.Scan(&ep, &up2, &st2, &detail); err != nil {
			t.Fatal(err)
		}
		n++
		statuses = append(statuses, st2)
	}
	if !saw.Load() {
		t.Fatal("precondition failed: 上游未被访问，测试未复现客户端断连场景")
	}
	if n == 0 {
		t.Fatalf("客户端断连导致的失败未落库：日志有 status=502 但 request_log 无记录" +
			"（2026-09-27 实测：日志 301 条 hy4-preview 502，DB 0 条）")
	}
	// 客户端断连 → 499（client closed request），不是 502（上游故障）
	for _, s := range statuses {
		if s == http.StatusBadGateway {
			t.Errorf("status = 502, want 499 —— 客户端断连被记为上游故障"+
				"（与流式路径 2026-09-12 修复的口径不一致）; all=%v", statuses)
		}
	}
	found499 := false
	for _, s := range statuses {
		if s == 499 {
			found499 = true
		}
	}
	if !found499 {
		t.Errorf("no status=499 record, want client-close semantics; all=%v", statuses)
	}
}

// TestChatCompletions_UpstreamFailureStillRecordedAsBefore 反向保护：
// 本次修复只新增「客户端断连走 499 落库」，不得改变普通上游失败（5xx）的
// 落库状态与重试行为——那些仍应记真实状态码（如 502）并继续 failover。
func TestChatCompletions_UpstreamFailureStillRecordedAsBefore(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte(`{"error":{"message":"bad gateway"}}`))
	}))
	defer up.Close()

	s, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer s.Close()
	rec := store.NewRecorder(s)

	cfg := &config.Config{
		Upstreams: []config.Upstream{{
			Name: "up-502", BaseURL: up.URL, APIKey: "k", Weight: 100, Models: []string{"m"},
		}},
		Routing: config.Routing{
			DefaultStrategy: "primary_backup",
			Rules:           []config.Rule{{Model: "m", Upstreams: []string{"up-502"}, Strategy: "primary_backup"}},
		},
		Retry: config.Retry{MaxRetries: 2, RetryStatuses: []int{429, 500, 502, 503, 504}},
	}
	h := New(cfg, router.New(cfg), nil)
	h.SetRecorder(rec)

	doChat(t, h, `{"model":"m","messages":[{"role":"user","content":"hi"}],"stream":false}`)
	rec.Close()

	var statuses []int
	rows, err := s.DB().Query(`SELECT status FROM request_log ORDER BY id`)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	defer rows.Close()
	for rows.Next() {
		var st2 int
		if err := rows.Scan(&st2); err != nil {
			t.Fatal(err)
		}
		statuses = append(statuses, st2)
	}
	if len(statuses) == 0 {
		t.Fatal("上游 502 应落库")
	}
	if statuses[0] != http.StatusBadGateway {
		t.Errorf("status = %d, want 502（上游真实故障仍按原口径落库，修复不应改变）; all=%v",
			statuses[0], statuses)
	}
}
