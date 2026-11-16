package proxy

import (
	"bytes"
	"fmt"
	"log/slog"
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

// 本文件覆盖 429 分支的**日志与真实行为一致性**。
//
// 背景（2026-11-16 日志实测）：
//
//	22:33:53 WARN upstream 4xx/5xx detail upstream=书生-gh status=429
//	22:33:53 INFO upstream rate limited (429), cooldown instead of fastfail upstream=书生-gh
//	22:34:01 WARN upstream 4xx/5xx detail upstream=书生-gh status=429   ← 8 秒后又打同一上游
//
// DB 配置 `proxy.cooldown_upstreams = ["商汤","bai","opencode"]`——**书生不在名单里**。
// 而代码里日志是无条件打印的：
//
//	if h.needCooldownForUpstream(up.Name) {
//	    h.markCooldown(up.Name, upstreamModel)   // 仅名单内才真冷却
//	}
//	h.log.Info("upstream rate limited (429), cooldown instead of fastfail", ...)  // ← 无条件
//
// 于是一个从未被冷却的上游，日志却在宣称「已用 cooldown 代替 fastfail」。
// 排障时看到这句会以为限流已被抑制，实际每个请求都还会白打一遍该上游。

// newCooldownTestHandler 构造一个 429 上游 + 可控 cooldown 配置的 Handler，
// 并返回捕获日志的缓冲区，便于断言日志文案与真实行为一致。
func newCooldownTestHandler(t *testing.T, cooldownUpstreams []string) (*Handler, *bytes.Buffer) {
	t.Helper()

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		fmt.Fprint(w, `{"error":{"message":"Cluster TPM rate limit exceeded.","code":"upstream_request_rejected"}}`)
	}))
	t.Cleanup(upstream.Close)

	cfg := &config.Config{
		Upstreams: []config.Upstream{{
			Name: "rate-up", BaseURL: upstream.URL + "/v1", APIKey: "sk-1",
			Priority: 10, Models: []string{"deepseek-v4-flash"},
		}},
		Routing: config.Routing{
			DefaultStrategy: "primary_backup",
			Rules:           []config.Rule{{Model: "deepseek-v4-flash", Upstreams: []string{"rate-up"}, Strategy: "primary_backup"}},
		},
		Retry: config.Retry{MaxRetries: 1, RetryStatuses: []int{429, 500, 502, 503, 504}},
		Proxy: config.Proxy{CooldownUpstreams: cooldownUpstreams, CooldownSeconds: 30},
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

	var buf bytes.Buffer
	h.log = slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	return h, &buf
}

// TestRateLimit_NotInCooldownList_LogMustNotClaimCooldown 回归测试：
// 上游不在 cooldown_upstreams 时，429 不得让日志宣称「已 cooldown」。
//
// 修复前：日志永远是 "cooldown instead of fastfail"，而实际 isCooldown=false。
func TestRateLimit_NotInCooldownList_LogMustNotClaimCooldown(t *testing.T) {
	h, buf := newCooldownTestHandler(t, []string{"商汤"}) // rate-up 不在名单内

	doChat(t, h, `{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"hi"}],"stream":false}`)

	logs := buf.String()

	// 事实核对：确认真的没有冷却（这是断言日志是否说谎的前提）
	if h.isCooldown("rate-up", "deepseek-v4-flash") {
		t.Fatalf("rate-up 不在 cooldown_upstreams 中，不应被标记冷却；实际 isCooldown=true")
	}

	if strings.Contains(logs, "cooldown instead of fastfail") {
		t.Errorf("上游未进入冷却，日志却宣称 \"cooldown instead of fastfail\" —— 与真实行为不符，"+
			"排查时会误以为限流已被抑制。\n日志: %s", logs)
	}
	// 但 429 的事实本身必须留下可观测记录
	if !strings.Contains(logs, "rate limited (429)") {
		t.Errorf("429 本身仍应记录日志，实际未找到:\n%s", logs)
	}
}

// TestRateLimit_InCooldownList_ActuallyCoolsDown 反向保护：
// 上游在名单内时，必须真的冷却，且日志文案保持原样。
func TestRateLimit_InCooldownList_ActuallyCoolsDown(t *testing.T) {
	h, buf := newCooldownTestHandler(t, []string{"rate-up"})

	doChat(t, h, `{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"hi"}],"stream":false}`)

	if !h.isCooldown("rate-up", "deepseek-v4-flash") {
		t.Errorf("rate-up 在 cooldown_upstreams 中，429 后应进入冷却；实际 isCooldown=false")
	}
	if !strings.Contains(buf.String(), "cooldown instead of fastfail") {
		t.Errorf("已真正冷却时，日志应保留 \"cooldown instead of fastfail\"，实际:\n%s", buf.String())
	}
}

// TestRateLimit_CompletionsLogConsistent 同一缺陷在 completions 链路的另一处：
// /v1/completions 的 429 分支也曾经无条件打印 “cooldown instead of fastfail”。
// 两处必须口径一致，否则同一个上游在 chat 与 completions 下日志说法相反。
func TestRateLimit_CompletionsLogConsistent(t *testing.T) {
	h, buf := newCooldownTestHandler(t, []string{"商汤"}) // rate-up 不在名单内

	req := httptest.NewRequest(http.MethodPost, "/v1/completions",
		strings.NewReader(`{"model":"deepseek-v4-flash","prompt":"hi","stream":false}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.Completions(rec, req)

	logs := buf.String()
	if h.isCooldown("rate-up", "deepseek-v4-flash") {
		t.Fatalf("rate-up 不在 cooldown_upstreams 中，不应被标记冷却")
	}
	if strings.Contains(logs, "cooldown instead of fastfail") {
		t.Errorf("completions 链路：上游未冷却却宣称已 cooldown，与 chat 链路口径不一致:\n%s", logs)
	}
}
