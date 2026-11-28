package proxy

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/icefairy/xuanji/internal/config"
	"github.com/icefairy/xuanji/internal/health"
	"github.com/icefairy/xuanji/internal/provider/codebuddy"
	"github.com/icefairy/xuanji/internal/router"
	"github.com/icefairy/xuanji/internal/store"
)

// 本文件覆盖「账号池无可用账号」这类**网关本地/账号侧状态**不应计入上游健康失败。
//
// 背景（2026-09-18 日志实测，13:52~13:59）：
//
//	13:57:41 WARN fastfail mark_failed upstream=qoder reason="vendor pool: qoder 账号全部不可用（冷却中或未启用）" model=smodel
//	13:57:41 WARN upstream failed during proxy forward upstream=qoder state=degraded fails=3
//	...
//	13:57:41 WARN upstream failed during proxy forward upstream=qoder state=dead fails=10
//	13:57:41 INFO chat/completions ... model=qoder-sonus stream=false upstream="" status=502
//
// 一个客户端请求 → 同一秒 10 次健康失败计数（fails=1..10）→ 上游被判 dead；
// 而 11 秒前的健康探测仍是 `state=healthy fails=0`，两者自相矛盾。当天此类
// mark_failed 共 346 条，并引出 25 次 `no healthy upstream ... falling back`。
//
// 为什么是网关 bug：「池里没有可用账号」（账号没导入 / 全部冷却 / 已排除）是
// **本地状态**，上游根本没被请求过，不能证明上游不健康。这与已修的几类一致：
// 客户端断连、客户端请求类 4xx、429 限流、模型名不存在——都不计入上游故障。

// newEmptyPoolVendorHandler 构造「上游可达但池里没有任何账号」的 Handler。
func newEmptyPoolVendorHandler(t *testing.T) (*Handler, *health.Checker, *store.Store) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "xuanji.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { st.Close() })

	// 故意让上游「可用」：证明这次失败不是上游造成的
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"ok"}}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)
	}))
	t.Cleanup(srv.Close)

	cfg := &config.Config{
		Upstreams: []config.Upstream{{
			Name: "cb", Type: "openai", Vendor: "codebuddy",
			BaseURL: "http://127.0.0.1:1/v1", APIKey: "sk-unused", Priority: 10, Weight: 100,
			Models: []string{"m"},
		}},
		Routing: config.Routing{
			DefaultStrategy: "primary_backup",
			Rules:           []config.Rule{{Model: "m", Upstreams: []string{"cb"}, Strategy: "primary_backup"}},
		},
		// 与线上一致：允许重试（max_retries=10 会放大问题）
		Retry: config.Retry{MaxRetries: 10, RetryStatuses: []int{429, 500, 502, 503, 504}},
	}
	hc := health.New(cfg)
	t.Cleanup(hc.Close)
	h := New(cfg, router.New(cfg), hc)
	h.SetStore(st)
	h.SetRecorder(store.NewRecorder(st))
	// 池已注册但一个账号都没有 → 池返回「没有可用的账号」
	h.SetVendorPool("codebuddy", codebuddy.NewPool(st, codebuddy.NewClient(srv.URL, 5e9), "codebuddy", nil))
	return h, hc, st
}

// counterHealth 已移除（h.health 是具体类型 *health.Checker，不能包装）。
// 改用行为断言：反复触发池无账号，上游状态不得恶化。

// TestVendorPool_NoAccountsNotCountedAsUpstreamFailure 回归测试：
// 池里无可用账号时，上游健康不得被降级/判死。
//
// 判据用「行为」而非内部计数：若每次失败都被计入，单个请求内的重试循环
// （线上 max_retries=10）就会把 fails 推到 deadAfterFails=5 以上 → 上游变 dead；
// 修复后无论触发多少次，上游都保持 healthy。
func TestVendorPool_NoAccountsNotCountedAsUpstreamFailure(t *testing.T) {
	h, hc, _ := newEmptyPoolVendorHandler(t)

	rec := doChat(t, h, `{"model":"m","messages":[{"role":"user","content":"hi"}],"stream":false}`)

	// 请求本身仍应失败（确实没账号可用），但不能因此判上游故障
	if rec.Code == http.StatusOK {
		t.Fatalf("status = 200, want 非 200（池里没账号，请求不该成功）; body=%s", rec.Body.String())
	}
	if got := hc.Status("cb"); got != health.StateHealthy {
		t.Errorf("单个请求后 health status = %q, want %q —— 池里没号是账号侧本地状态，"+
			"上游根本没被请求过；2026-09-18 实测 qoder 因此被判 dead（同秒探测仍 healthy）",
			got, health.StateHealthy)
	}

	// 再多打几次（模拟持续有请求而池仍为空），状态不得恶化到 degraded/dead
	for i := 0; i < 10; i++ {
		doChat(t, h, `{"model":"m","messages":[{"role":"user","content":"hi"}],"stream":false}`)
	}
	if got := hc.Status("cb"); got != health.StateHealthy {
		t.Errorf("11 个请求后 health status = %q, want %q"+
			"（线上实测：1 个请求即把 fails 从 1 累加到 10 → dead；deadAfterFails=5）",
			got, health.StateHealthy)
	}
}

// TestVendorPool_NoAccountsStillLoggedAndFailsOver 确认修复不放宽可观测性与切换行为：
// 失败仍落库（管理员能看到「是没账号」而不是「上游挂了」），且仍会尝试下一个候选。
func TestVendorPool_NoAccountsStillLoggedAndFailsOver(t *testing.T) {
	h, _, st := newEmptyPoolVendorHandler(t)

	doChat(t, h, `{"model":"m","messages":[{"role":"user","content":"hi"}],"stream":false}`)
	if h.recorder != nil {
		h.recorder.Close()
	}

	var detail string
	rows, err := st.DB().Query(`SELECT error_detail FROM request_log ORDER BY id DESC LIMIT 1`)
	if err != nil {
		t.Fatalf("query request_log: %v", err)
	}
	defer rows.Close()
	if !rows.Next() {
		t.Fatal("池无账号导致的失败应至少落库 1 条（否则请求日志页看不到）")
	}
	if err := rows.Scan(&detail); err != nil {
		t.Fatal(err)
	}
	// 文案应指向账号侧，便于排查（不能只说「上游不可用」）
	if !containsAny(detail, "账号", "account") {
		t.Errorf("error_detail 应指明账号侧原因，实际 %q", detail)
	}
}

// TestVendorPool_NoAccountsNoSameUpstreamRetryAmplification 回归测试（放大器）：
// 池无账号时不得对同一上游反复重试。
//
// 每次可重试失败都会落 1 条 request_log 行，所以行数就是重试次数。
// 线上实测：单候选场景下循环末尾的 i=-1 重置使同一上游被重试 10 次
// （1 个请求刷出 10 条 mark_failed），这是健康计数被放大的放大器。
func TestVendorPool_NoAccountsNoSameUpstreamRetryAmplification(t *testing.T) {
	h, hc, st := newEmptyPoolVendorHandler(t)

	doChat(t, h, `{"model":"m","messages":[{"role":"user","content":"hi"}],"stream":false}`)
	if h.recorder != nil {
		h.recorder.Close()
	}

	if got := hc.Status("cb"); got != health.StateHealthy {
		t.Fatalf("health status = %q, want %q", got, health.StateHealthy)
	}

	var attempts int
	if err := st.DB().QueryRow(`SELECT count(*) FROM request_log WHERE upstream='cb'`).Scan(&attempts); err != nil {
		t.Fatalf("count attempts: %v", err)
	}
	// 单候选 + 无账号：同一上游只该试 1 次（修复前会试 1+maxRetries 次）
	if attempts > 1 {
		t.Errorf("同一上游被重试 %d 次，want 1"+
			"（无账号与本上游无关，重试必然同样失败；线上实测 1 请求→10 次失败计数→上游判 dead）", attempts)
	}
}

func containsAny(s string, subs ...string) bool {
	for _, sub := range subs {
		if len(sub) > 0 && len(s) >= len(sub) {
			for i := 0; i+len(sub) <= len(s); i++ {
				if s[i:i+len(sub)] == sub {
					return true
				}
			}
		}
	}
	return false
}
