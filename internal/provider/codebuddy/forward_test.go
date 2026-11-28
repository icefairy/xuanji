package codebuddy

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/icefairy/xuanji/internal/store"
	"github.com/tidwall/gjson"
)

// newTestStore 建临时库（store 包内同名函数不导出，这里重建一份）。
func newTestStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

// addAccount 往库里插一个账号并返回 id。
func addAccount(t *testing.T, st *store.Store, name, token string, left, total int64) int64 {
	t.Helper()
	id, err := st.CreateVendorAccount(&store.VendorAccount{
		Vendor: "codebuddy", Name: name, AccessToken: token,
		Domain: "copilot.tencent.com", ExpiresAt: time.Now().Add(24 * time.Hour).UnixMilli(),
		Source: "manual", Enabled: true, AutoCheckin: true,
	})
	if err != nil {
		t.Fatalf("create account: %v", err)
	}
	if left != 0 || total != 0 {
		if err := st.SetVendorCredit(id, left, total, total-left, time.Now().UnixMilli(), "[]"); err != nil {
			t.Fatalf("set credit: %v", err)
		}
	}
	return id
}

// TestPickAccountSkipsDisabledAndEmptyToken 验证选号跳过禁用与无令牌账号。
func TestPickAccountSkipsDisabledAndEmptyToken(t *testing.T) {
	st := newTestStore(t)
	good := addAccount(t, st, "good", "at-good", 100, 1000)

	disabled := addAccount(t, st, "disabled", "at-d", 100, 1000)
	a, _ := st.GetVendorAccount(disabled)
	a.Enabled = false
	_ = st.UpdateVendorAccount(a)

	empty := addAccount(t, st, "empty", "", 100, 1000)
	_ = empty

	p := NewPool(st, NewClient("http://127.0.0.1:1", time.Second), "codebuddy", nil)
	got, err := p.PickAccount(nil)
	if err != nil {
		t.Fatalf("pick: %v", err)
	}
	if got.ID != good {
		t.Fatalf("应选中唯一可用账号 %d, got %d", good, got.ID)
	}
}

// TestPickAccountSkipsExhaustedCredits 验证积分耗尽的账号被跳过。
// 判定要求「查得到总量」：未知（-1）与总量 0 都不跳。
func TestPickAccountSkipsExhaustedCredits(t *testing.T) {
	st := newTestStore(t)
	exhausted := addAccount(t, st, "exhausted", "at-1", 0, 1000) // 有总量且余额 0 → 耗尽
	healthy := addAccount(t, st, "healthy", "at-2", 500, 1000)

	p := NewPool(st, NewClient("http://127.0.0.1:1", time.Second), "codebuddy", nil)
	seen := map[int64]int{}
	for i := 0; i < 6; i++ {
		a, err := p.PickAccount(nil)
		if err != nil {
			t.Fatalf("pick: %v", err)
		}
		seen[a.ID]++
	}
	if seen[exhausted] != 0 {
		t.Fatalf("积分耗尽账号不应被选中, 实际 %d 次", seen[exhausted])
	}
	if seen[healthy] != 6 {
		t.Fatalf("健康账号应承担全部请求, got %d", seen[healthy])
	}
}

// TestPickAccountFallbackWhenAllExhausted 验证全部耗尽时退化为轮询而非拒绝请求。
// 这很重要：宁可试一下，也不要让用户直接拿不到服务（与 Node 版一致）。
func TestPickAccountFallbackWhenAllExhausted(t *testing.T) {
	st := newTestStore(t)
	addAccount(t, st, "e1", "at-1", 0, 1000)
	addAccount(t, st, "e2", "at-2", 0, 1000)

	p := NewPool(st, NewClient("http://127.0.0.1:1", time.Second), "codebuddy", nil)
	a, err := p.PickAccount(nil)
	if err != nil {
		t.Fatalf("全部耗尽应退化为轮询而非报错, got %v", err)
	}
	if a == nil {
		t.Fatal("应返回一个候选账号")
	}
}

// TestPickAccountExcludeAndRotation 验证排除集与轮询轮转。
func TestPickAccountExcludeAndRotation(t *testing.T) {
	st := newTestStore(t)
	id1 := addAccount(t, st, "a", "at-1", 100, 1000)
	id2 := addAccount(t, st, "b", "at-2", 100, 1000)

	p := NewPool(st, NewClient("http://127.0.0.1:1", time.Second), "codebuddy", nil)
	first, _ := p.PickAccount(nil)
	second, _ := p.PickAccount(map[int64]bool{first.ID: true})
	if second.ID == first.ID {
		t.Fatal("被排除的账号不应再次选中")
	}

	// 轮转：连续 4 次应覆盖两个账号（顺序无所谓，但必须都出现）
	counts := map[int64]int{id1: 0, id2: 0}
	for i := 0; i < 4; i++ {
		a, err := p.PickAccount(nil)
		if err != nil {
			t.Fatalf("pick: %v", err)
		}
		counts[a.ID]++
	}
	if counts[id1] == 0 || counts[id2] == 0 {
		t.Fatalf("轮询应覆盖全部账号, got %v", counts)
	}
}

// TestPickAccountNoAccounts 验证池空时报错。
func TestPickAccountNoAccounts(t *testing.T) {
	st := newTestStore(t)
	p := NewPool(st, NewClient("http://127.0.0.1:1", time.Second), "codebuddy", nil)
	if _, err := p.PickAccount(nil); err == nil {
		t.Fatal("池空应报错")
	}
}

// TestPoolCooldown 验证 429 冷却：冷却期内跳过、到期自动恢复。
func TestPoolCooldown(t *testing.T) {
	st := newTestStore(t)
	cooled := addAccount(t, st, "cooled", "at-1", 100, 1000)
	healthy := addAccount(t, st, "healthy", "at-2", 100, 1000)

	p := NewPool(st, NewClient("http://127.0.0.1:1", time.Second), "codebuddy", nil)
	base := time.Now()
	now := base
	p.SetClock(func() time.Time { return now })

	p.MarkCooldown(cooled)
	if !p.IsCoolingDown(cooled) {
		t.Fatal("标记后应处于冷却")
	}

	// 冷却期内选号应跳过（健康账号可用时）
	for i := 0; i < 3; i++ {
		a, err := p.PickAccount(nil)
		if err != nil {
			t.Fatalf("pick: %v", err)
		}
		if a.ID == cooled {
			t.Fatal("健康账号可用时，冷却中的账号不应被选中")
		}
	}

	// 只有冷却账号可用（健康账号被排除）时退化为轮询选中它——
	// 这是刻意行为：宁可试一下，也不让请求直接失败。
	if a, err := p.PickAccount(map[int64]bool{healthy: true}); err != nil || a.ID != cooled {
		t.Fatalf("仅剩冷却账号时应退化为轮询选中它, got id=%v err=%v", a, err)
	}

	// 到期恢复：排除健康账号，确认冷却账号重新可用
	now = base.Add(DefaultCooldown429 + time.Second)
	if p.IsCoolingDown(cooled) {
		t.Fatal("冷却到期后应自动恢复")
	}
	a, err := p.PickAccount(map[int64]bool{healthy: true})
	if err != nil {
		t.Fatalf("pick after cooldown: %v", err)
	}
	if a.ID != cooled {
		t.Fatalf("冷却到期后应可选中, got %d", a.ID)
	}
	_ = healthy
}

// TestPoolClearCooldownOnCreditRecovery 验证积分恢复时自动解除冷却（无需人工干预）。
func TestPoolClearCooldownOnCreditRecovery(t *testing.T) {
	st := newTestStore(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{
			"Response": map[string]any{"Data": map[string]any{"Accounts": []map[string]any{
				{"CycleCapacityRemainPrecise": 800, "CycleCapacitySizePrecise": 1000},
			}}},
		}})
	}))
	defer srv.Close()

	id := addAccount(t, st, "a", "at-1", 0, 1000)
	p := NewPool(st, NewClient(srv.URL, 5*time.Second), "codebuddy", nil)
	p.MarkCooldown(id)
	if !p.IsCoolingDown(id) {
		t.Fatal("应先处于冷却")
	}

	a, _ := st.GetVendorAccount(id)
	if _, err := p.RefreshCredits(context.Background(), a); err != nil {
		t.Fatalf("refresh credits: %v", err)
	}
	if p.IsCoolingDown(id) {
		t.Fatal("积分恢复后应自动解除冷却")
	}
}

// TestIsRetryableStatus 验证「换号重试」的判定边界。
// 429/5xx 换号；其余 4xx 是请求本身问题，换号无用。
func TestIsRetryableStatus(t *testing.T) {
	cases := map[int]bool{
		200: false, 400: false, 401: false, 403: false, 404: false, 413: false,
		429: true, 500: true, 502: true, 503: true, 504: true,
	}
	for code, want := range cases {
		if got := IsRetryableStatus(code); got != want {
			t.Fatalf("IsRetryableStatus(%d) = %v, want %v", code, got, want)
		}
	}
}

// TestForwardRetriesOn429WithDifferentAccount 验证 429 换号重试并冷却失败账号。
func TestForwardRetriesOn429WithDifferentAccount(t *testing.T) {
	st := newTestStore(t)
	bad := addAccount(t, st, "bad", "at-bad", 100, 1000)
	good := addAccount(t, st, "good", "at-good", 100, 1000)

	var seenTokens []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		seenTokens = append(seenTokens, tok)
		if tok == "at-bad" {
			w.WriteHeader(429)
			_, _ = w.Write([]byte(`{"error":{"message":"rate limited"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"id":"1","choices":[{"message":{"content":"ok"}}]}`))
	}))
	defer srv.Close()

	p := NewPool(st, NewClient(srv.URL, 5*time.Second), "codebuddy", nil)
	res, err := p.Forward(context.Background(), ForwardOptions{
		Body: []byte(`{"model":"m","messages":[]}`), Stream: false,
	})
	if err != nil {
		t.Fatalf("forward: %v", err)
	}
	if res.Status != 200 {
		t.Fatalf("应最终成功, got %d body=%s", res.Status, res.Body)
	}
	// 429 分支会先按需刷新积分，bad 账号因此多一次调用，最终仍会被冷却。
	if len(seenTokens) != 3 {
		t.Fatalf("429 按需刷新会导致 3 次尝试, got %d (%v)", len(seenTokens), seenTokens)
	}
	// 失败的账号应被冷却
	if !p.IsCoolingDown(bad) {
		t.Fatal("429 的账号应被冷却")
	}
	if p.IsCoolingDown(good) {
		t.Fatal("成功账号不应被冷却")
	}
	_ = bad
}

// TestForwardDoesNotRetryOn400 验证 400（请求本身问题）**不换号**，直接透传。
// 换号重试对参数错误没有意义，只会浪费账号额度。
//
// 注意：同一个账号上可能再打一次「原始 body」（400 自愈，见 Forward 中的说明），
// 那是**同一账号**的 body 回退重试，不是换号。这里用两个账号验证「只打到 1 个账号」。
func TestForwardDoesNotRetryOn400(t *testing.T) {
	st := newTestStore(t)
	addAccount(t, st, "a", "at-1", 100, 1000)
	addAccount(t, st, "b", "at-2", 100, 1000)

	var calls int
	var tokens = map[string]bool{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		tokens[r.Header.Get("Authorization")] = true
		w.WriteHeader(400)
		// 不带 code、也不含 illegal/invalid/param 等关键词：不触发自愈，也便于断言纯透传
		_, _ = w.Write([]byte(`{"error":{"message":"bad request"}}`))
	}))
	defer srv.Close()

	p := NewPool(st, NewClient(srv.URL, 5*time.Second), "codebuddy", nil)
	res, err := p.Forward(context.Background(), ForwardOptions{Body: []byte(`{"model":"m","messages":[{"role":"system","content":""}]}`)})
	if err != nil {
		t.Fatalf("forward: %v", err)
	}
	if res.Status != 400 {
		t.Fatalf("应透传 400, got %d", res.Status)
	}
	if calls != 1 {
		t.Fatalf("400 不应换号重试, 实际调用 %d 次", calls)
	}
	if len(tokens) != 1 {
		t.Fatalf("400 只应打到 1 个账号, 实际 %d 个", len(tokens))
	}
}

// TestForwardExhaustedBodyHasNoArrearsKeywords 是最关键的回归测试。
//
// 全部账号耗尽时返回的 429 响应体**绝不能**含 quota/余额不足/套餐用完了 等欠费关键词：
// 璇玑自身（internal/proxy/arrears.go）命中这些词会把整条上游标记 arrears 并停路由，
// 把「账号级额度耗尽」（次日签到可自愈）升级成「整条通道欠费」（需人工充值）。
func TestForwardExhaustedBodyHasNoArrearsKeywords(t *testing.T) {
	st := newTestStore(t)
	addAccount(t, st, "a", "at-1", 100, 1000)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(429)
		_, _ = w.Write([]byte(`{"error":{"message":"rate limited"}}`))
	}))
	defer srv.Close()

	p := NewPool(st, NewClient(srv.URL, 5*time.Second), "codebuddy", nil)
	p.SetClock(func() time.Time { return time.Now() })
	// 单账号：第一次 429 后冷却，剩余尝试因池空而结束
	res, err := p.Forward(context.Background(), ForwardOptions{Body: []byte(`{}`), MaxAttempts: 1})
	if err != nil {
		t.Fatalf("forward: %v", err)
	}
	if res.Status != 429 {
		t.Fatalf("全部失败应返回 429, got %d", res.Status)
	}

	// 与 internal/proxy/arrears.go 的 arrearKeywords 保持同源的检查
	arrearKeywords := []string{
		"余额不足", "欠费", "套餐用完了", "insufficient balance",
		"insufficient_quota", "quota exceeded", "increase your quota", "billing hard limit",
	}
	body := strings.ToLower(string(res.Body))
	for _, kw := range arrearKeywords {
		if strings.Contains(body, strings.ToLower(kw)) {
			t.Fatalf("耗尽响应体不得含欠费关键词 %q（会让璇玑把整条上游停路由）: %s", kw, res.Body)
		}
	}
	// 必须带可识别的自定义错误码，便于前端与日志区分
	if !strings.Contains(body, "upstream_accounts_exhausted") {
		t.Fatalf("应含 code=upstream_accounts_exhausted, got %s", res.Body)
	}
}

// TestForwardNonStreamAggregatesSSE 验证上游只给 SSE 时非流式请求被正确聚合。
// 这是实际主用路径：实测近 7 天 36% 的 codebuddy 请求是非流式。
func TestForwardNonStreamAggregatesSSE(t *testing.T) {
	st := newTestStore(t)
	addAccount(t, st, "a", "at-1", 100, 1000)

	sse := strings.Join([]string{
		`data: {"id":"c1","model":"deepseek-v4-flash","created":1700000000,"choices":[{"index":0,"delta":{"role":"assistant","content":"你"}}]}`,
		`data: {"id":"c1","choices":[{"index":0,"delta":{"content":"好"}}]}`,
		`data: {"id":"c1","choices":[{"index":0,"delta":{"reasoning_content":"想想"}}]}`,
		`data: {"id":"c1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"get_","arguments":"{\"a\":"}}]}}]}`,
		`data: {"id":"c1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"name":"weather","arguments":"1}"}}]}}]}`,
		`data: {"id":"c1","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15,"prompt_cache_hit_tokens":4}}`,
		`data: [DONE]`,
		``,
	}, "\n")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(sse))
	}))
	defer srv.Close()

	p := NewPool(st, NewClient(srv.URL, 5*time.Second), "codebuddy", nil)
	res, err := p.Forward(context.Background(), ForwardOptions{
		Body: []byte(`{"model":"m"}`), Stream: false, // 非流式
	})
	if err != nil {
		t.Fatalf("forward: %v", err)
	}
	if res.Status != 200 {
		t.Fatalf("status: %d", res.Status)
	}

	var out struct {
		ID      string `json:"id"`
		Object  string `json:"object"`
		Model   string `json:"model"`
		Choices []struct {
			Message struct {
				Content          string `json:"content"`
				ReasoningContent string `json:"reasoning_content"`
				ToolCalls        []struct {
					ID       string `json:"id"`
					Type     string `json:"type"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage Usage `json:"usage"`
	}
	if err := json.Unmarshal(res.Body, &out); err != nil {
		t.Fatalf("聚合结果不是合法 JSON: %v\n%s", err, res.Body)
	}
	if out.Object != "chat.completion" {
		t.Fatalf("object 应为 chat.completion, got %q", out.Object)
	}
	if out.ID != "c1" || out.Model != "deepseek-v4-flash" {
		t.Fatalf("id/model 未透传: %+v", out)
	}
	if out.Choices[0].Message.Content != "你好" {
		t.Fatalf("content 拼接错误: %q", out.Choices[0].Message.Content)
	}
	if out.Choices[0].Message.ReasoningContent != "想想" {
		t.Fatalf("reasoning_content 拼接错误: %q", out.Choices[0].Message.ReasoningContent)
	}
	if out.Choices[0].FinishReason != "tool_calls" {
		t.Fatalf("finish_reason 错误: %q", out.Choices[0].FinishReason)
	}
	// tool_calls 分片必须合并为一条完整的调用（name/arguments 各自累加）
	tcs := out.Choices[0].Message.ToolCalls
	if len(tcs) != 1 {
		t.Fatalf("tool_calls 应合并为 1 条, got %d", len(tcs))
	}
	if tcs[0].ID != "call_1" || tcs[0].Function.Name != "get_weather" || tcs[0].Function.Arguments != `{"a":1}` {
		t.Fatalf("tool_calls 合并错误: %+v", tcs[0])
	}
	if out.Usage.TotalTokens != 15 {
		t.Fatalf("usage 未透传: %+v", out.Usage)
	}
	// 缓存命中字段按上游原样透传（璇玑 proxy 优先读 prompt_cache_hit_tokens），
	// 故直接检查原始 usage 对象而非内部 Usage 结构。
	var rawUsage struct {
		Usage map[string]any `json:"usage"`
	}
	if err := json.Unmarshal(res.Body, &rawUsage); err != nil {
		t.Fatalf("usage 解析失败: %v", err)
	}
	if got := rawUsage.Usage["prompt_cache_hit_tokens"]; got != float64(4) {
		t.Fatalf("prompt_cache_hit_tokens 应原样透传为 4, got %v", got)
	}
}

// TestForwardStreamPassesThrough 验证流式请求把上游流原样交出（不缓冲）。
func TestForwardStreamPassesThrough(t *testing.T) {
	st := newTestStore(t)
	addAccount(t, st, "a", "at-1", 100, 1000)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		fl, _ := w.(http.Flusher)
		for i := 0; i < 3; i++ {
			fmt.Fprintf(w, "data: {\"id\":\"c\",\"choices\":[{\"delta\":{\"content\":\"%d\"}}]}\n\n", i)
			if fl != nil {
				fl.Flush()
			}
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	p := NewPool(st, NewClient(srv.URL, 5*time.Second), "codebuddy", nil)
	res, err := p.Forward(context.Background(), ForwardOptions{Body: []byte(`{}`), Stream: true})
	if err != nil {
		t.Fatalf("forward: %v", err)
	}
	if res.Stream == nil {
		t.Fatal("流式请求应返回未读取的流")
	}
	defer res.Stream.Close()
	raw, _ := io.ReadAll(res.Stream)
	if !strings.Contains(string(raw), "data: [DONE]") {
		t.Fatalf("流内容未透传: %s", raw)
	}
}

// TestForwardForcedAccountNoRetry 验证显式指定账号时，429 按需刷新积分会多一次
// 内部调用，但最终仍只返回该账号的结果（不换号）。
func TestForwardForcedAccountNoRetry(t *testing.T) {
	st := newTestStore(t)
	other := addAccount(t, st, "other", "at-other", 100, 1000)
	forced := addAccount(t, st, "forced", "at-forced", 100, 1000)

	var calls int
	var tokens []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		tokens = append(tokens, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
		w.WriteHeader(429)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	p := NewPool(st, NewClient(srv.URL, 5*time.Second), "codebuddy", nil)
	res, err := p.Forward(context.Background(), ForwardOptions{
		Body: []byte(`{}`), ForcedAccountID: forced,
	})
	if err != nil {
		t.Fatalf("forward: %v", err)
	}
	// 429 会触发一次按需 RefreshCredits，因此会出现 2 次调用，但都使用同一账号。
	if calls != 2 {
		t.Fatalf("指定账号时应尝试 2 次（含 429 刷新积分）, got %d", calls)
	}
	if len(tokens) != 2 || tokens[0] != "at-forced" || tokens[1] != "at-forced" {
		t.Fatalf("应始终使用指定账号, got %v", tokens)
	}
	if res.Status != 429 {
		t.Fatalf("应返回 429, got %d", res.Status)
	}
	_ = other
}

// TestForwardSendsFingerprintHeaders 验证转发请求带官方 CLI 指纹头（降低被识别显眼度）。
func TestForwardSendsFingerprintHeaders(t *testing.T) {
	st := newTestStore(t)
	addAccount(t, st, "a", "at-1", 100, 1000)

	var h http.Header
	var path string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h = r.Header.Clone()
		path = r.URL.Path
		_, _ = w.Write([]byte(`{"id":"x","choices":[]}`))
	}))
	defer srv.Close()

	p := NewPool(st, NewClient(srv.URL, 5*time.Second), "codebuddy", nil)
	res, err := p.Forward(context.Background(), ForwardOptions{
		Body: []byte(`{}`), Stream: false, ConversationID: "conv-fixed",
	})
	if err != nil {
		t.Fatalf("forward: %v", err)
	}
	if res.Status != 200 {
		t.Fatalf("status %d", res.Status)
	}

	// 上游端点必须是 CodeBuddy 原生 /v2/chat/completions（不是 /v1）
	if path != "/v2/chat/completions" {
		t.Fatalf("上游路径应为 /v2/chat/completions, got %s", path)
	}
	if got := h.Get("Authorization"); got != "Bearer at-1" {
		t.Fatalf("Authorization 错误: %q", got)
	}
	if ua := h.Get("User-Agent"); !strings.HasPrefix(ua, "CLI/") {
		t.Fatalf("UA 应为 CLI/<v> CodeBuddy/<v>, got %q", ua)
	}
	for _, k := range []string{"X-Product", "X-IDE-Name", "X-Codebuddy-Request",
		"X-Conversation-Id", "X-Agent-Type", "Traceparent", "X-Stainless-Lang", "X-Request-Id"} {
		if h.Get(k) == "" {
			t.Fatalf("缺少指纹头 %s", k)
		}
	}
	// 2.176 起官方 CLI 必发 X-Agent-Runtime（网关转发属「其他」形态 → other）
	if got := h.Get("X-Agent-Runtime"); got != "other" {
		t.Fatalf("X-Agent-Runtime 应为 other, got %q", got)
	}
	// X-Product-Version 与 X-IDE-Version 同值（官方 CLI 二者一致）
	if pv, iv := h.Get("X-Product-Version"), h.Get("X-IDE-Version"); pv == "" || pv != iv {
		t.Fatalf("X-Product-Version 应与 X-IDE-Version 同为 %q, got %q", iv, pv)
	}
	// 条件性头不得伪造：压缩标记仅在真实压缩时发送，WorkBuddy uid 仅 WB 场景发送
	for _, k := range []string{"X-Compaction", "X-Context-Compacted", "X-Wb-Uid"} {
		if got := h.Get(k); got != "" {
			t.Fatalf("不应伪造条件性头 %s, got %q", k, got)
		}
	}
	// 同会话内 conversation-id 应稳定（由调用方传入）
	if got := h.Get("X-Conversation-Id"); got != "conv-fixed" {
		t.Fatalf("X-Conversation-Id 应为 conv-fixed, got %q", got)
	}
	// 鉴权链路不得带 X-No-*（与伪装身份自相矛盾）
	for k := range h {
		if strings.HasPrefix(strings.ToLower(k), "x-no-") {
			t.Fatalf("鉴权请求不应带 %s", k)
		}
	}
	// 必须请求 SSE（上游只支持流式）
	if got := h.Get("Accept"); !strings.Contains(got, "text/event-stream") {
		t.Fatalf("Accept 应含 text/event-stream, got %q", got)
	}
}

// TestEnsureValidTokenRefreshesWhenExpiring 验证临近过期时自动刷新并回写 DB。
func TestEnsureValidTokenRefreshesWhenExpiring(t *testing.T) {
	st := newTestStore(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/auth/token/refresh") {
			t.Errorf("非预期路径: %s", r.URL.Path)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0,
			"data": map[string]any{"accessToken": "fresh-token", "expiresIn": 3600}})
	}))
	defer srv.Close()

	// 剩余 30s（< 60s 提前量）→ 应触发刷新
	id := addAccount(t, st, "a", "at-old", 100, 1000)
	a, _ := st.GetVendorAccount(id)
	a.RefreshToken = "rt-1"
	a.ExpiresAt = time.Now().Add(30 * time.Second).UnixMilli()
	_ = st.UpdateVendorAccount(a)

	p := NewPool(st, NewClient(srv.URL, 5*time.Second), "codebuddy", nil)
	if err := p.EnsureValidToken(context.Background(), a); err != nil {
		t.Fatalf("ensure: %v", err)
	}
	if a.AccessToken != "fresh-token" {
		t.Fatalf("内存视图未更新: %q", a.AccessToken)
	}
	// 必须落库（否则重启后仍用旧令牌）
	reloaded, _ := st.GetVendorAccount(id)
	if reloaded.AccessToken != "fresh-token" {
		t.Fatalf("刷新结果未落库: %q", reloaded.AccessToken)
	}
	if reloaded.ExpiresAt <= time.Now().UnixMilli() {
		t.Fatalf("新过期时间应在未来: %d", reloaded.ExpiresAt)
	}
}

// TestEnsureValidTokenSkipsWhenFresh 验证令牌充足时不发起刷新请求。
func TestEnsureValidTokenSkipsWhenFresh(t *testing.T) {
	st := newTestStore(t)
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0})
	}))
	defer srv.Close()

	id := addAccount(t, st, "a", "at-1", 100, 1000)
	a, _ := st.GetVendorAccount(id)
	a.ExpiresAt = time.Now().Add(2 * time.Hour).UnixMilli()
	_ = st.UpdateVendorAccount(a)
	a, _ = st.GetVendorAccount(id)

	p := NewPool(st, NewClient(srv.URL, 5*time.Second), "codebuddy", nil)
	if err := p.EnsureValidToken(context.Background(), a); err != nil {
		t.Fatalf("ensure: %v", err)
	}
	if calls != 0 {
		t.Fatalf("令牌充足时不应刷新, 实际 %d 次", calls)
	}
}

// TestEnsureValidTokenTolerantOfRefreshFailure 验证刷新失败但旧令牌未过期时继续使用。
// 一次刷新抖动不应让整轮请求失败。
func TestEnsureValidTokenTolerantOfRefreshFailure(t *testing.T) {
	st := newTestStore(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(500)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	id := addAccount(t, st, "a", "at-old", 100, 1000)
	a, _ := st.GetVendorAccount(id)
	a.RefreshToken = "rt"
	a.ExpiresAt = time.Now().Add(30 * time.Second).UnixMilli() // 即将过期但仍有效
	_ = st.UpdateVendorAccount(a)
	a, _ = st.GetVendorAccount(id)

	p := NewPool(st, NewClient(srv.URL, 5*time.Second), "codebuddy", nil)
	if err := p.EnsureValidToken(context.Background(), a); err != nil {
		t.Fatalf("旧令牌未过期时刷新失败不应阻断: %v", err)
	}
}

// TestEnsureValidTokenFailsWhenExpired 验证令牌已过期且刷新失败时返回错误（调用方换号）。
func TestEnsureValidTokenFailsWhenExpired(t *testing.T) {
	st := newTestStore(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(500)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	id := addAccount(t, st, "a", "at-old", 100, 1000)
	a, _ := st.GetVendorAccount(id)
	a.RefreshToken = "rt"
	a.ExpiresAt = time.Now().Add(-time.Hour).UnixMilli() // 已过期
	_ = st.UpdateVendorAccount(a)
	a, _ = st.GetVendorAccount(id)

	p := NewPool(st, NewClient(srv.URL, 5*time.Second), "codebuddy", nil)
	if err := p.EnsureValidToken(context.Background(), a); err == nil {
		t.Fatal("已过期且刷新失败应报错")
	}
}

// TestRefreshCreditsSnapshotsTwiceADay 验证「今日消耗」基线按当天 00:00 建立。
//
// 签到窗口是 05:00-09:00，若基线只在签到成功后写，当天 00:00-签到时段的消耗会被归到「今日」
// 之外（签到那一刻的用量被当成了 0 点基线）。这里用「刷新两次积分」模拟：
// 今天第一次刷新建档，之后每次刷新都不应覆盖基线，否则今日消耗会反复归零。
func TestRefreshCreditsSnapshotsTwiceADay(t *testing.T) {
	st := newTestStore(t)
	used := int64(4000)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{
			"Response": map[string]any{"Data": map[string]any{"Accounts": []map[string]any{
				{"PackageCode": "p1", "PackageName": "体验包",
					"CycleCapacityRemainPrecise": 8000 - used, "CycleCapacitySizePrecise": 8000},
			}}},
		}})
	}))
	defer srv.Close()

	id := addAccount(t, st, "a", "at-1", 0, 0)
	a, _ := st.GetVendorAccount(id)
	p := NewPool(st, NewClient(srv.URL, 5*time.Second), "codebuddy", nil)

	// 当天首次刷新 → 建立基线
	if _, err := p.RefreshCredits(context.Background(), a); err != nil {
		t.Fatalf("refresh 1: %v", err)
	}
	day := TodayKey(time.Now(), shanghaiLoc)
	if base, found, _ := st.GetVendorCreditSnapshot(id, day); !found || base != 4000 {
		t.Fatalf("当天首次刷新应把当前累计建档为基线 4000, got %d found=%v", base, found)
	}

	// 当天再次刷新（用量增长）→ 基线不变
	used = 4035
	if _, err := p.RefreshCredits(context.Background(), a); err != nil {
		t.Fatalf("refresh 2: %v", err)
	}
	base, _, _ := st.GetVendorCreditSnapshot(id, day)
	if base != 4000 {
		t.Fatalf("再次刷新不得覆盖当日基线（否则今日消耗反复归零）, got %d", base)
	}
}

// TestRefreshCreditsPersistsAndSnapshots 验证积分查询落库并写当日基线快照。
func TestRefreshCreditsPersistsAndSnapshots(t *testing.T) {
	st := newTestStore(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{
			"Response": map[string]any{"Data": map[string]any{"Accounts": []map[string]any{
				{"PackageCode": "p1", "PackageName": "体验包",
					"CycleCapacityRemainPrecise": 250, "CycleCapacitySizePrecise": 1000},
			}}},
		}})
	}))
	defer srv.Close()

	id := addAccount(t, st, "a", "at-1", 0, 0)
	a, _ := st.GetVendorAccount(id)
	p := NewPool(st, NewClient(srv.URL, 5*time.Second), "codebuddy", nil)

	cr, err := p.RefreshCredits(context.Background(), a)
	if err != nil {
		t.Fatalf("refresh credits: %v", err)
	}
	if cr.UsageLeft != 250 || cr.UsageTotal != 1000 {
		t.Fatalf("积分解析错误: %+v", cr)
	}

	left, total, _, checkedAt, detail, _ := st.GetVendorCredit(id)
	if left != 250 || total != 1000 || checkedAt == 0 {
		t.Fatalf("积分未落库: left=%d total=%d at=%d", left, total, checkedAt)
	}
	if !strings.Contains(detail, "体验包") {
		t.Fatalf("资源包明细未保存: %s", detail)
	}

	// 账号列表应带出积分（池模式据此跳过耗尽账号）
	list, _ := st.ListVendorAccounts("codebuddy")
	if len(list) != 1 || list[0].UsageLeft != 250 {
		t.Fatalf("列表未带出积分: %+v", list)
	}

	// 当日快照已写入
	day := TodayKey(time.Now(), shanghaiLoc)
	if _, found, _ := st.GetVendorCreditSnapshot(id, day); !found {
		t.Fatal("应写入当日积分基线快照")
	}
}

// TestForwardConnectionErrorRetries 验证连接层错误换号重试。
func TestForwardConnectionErrorRetries(t *testing.T) {
	st := newTestStore(t)
	addAccount(t, st, "a", "at-1", 100, 1000)
	addAccount(t, st, "b", "at-2", 100, 1000)

	// 指向一个必然连不上的端口
	p := NewPool(st, NewClient("http://127.0.0.1:1", 300*time.Millisecond), "codebuddy", nil)
	_, err := p.Forward(context.Background(), ForwardOptions{Body: []byte(`{}`), MaxAttempts: 2})
	if err == nil {
		t.Fatal("全部连接失败应返回错误")
	}
}

// TestAggregateSSEHandlesMalformedChunks 验证聚合对畸形分片容错（不整包失败）。
func TestAggregateSSEHandlesMalformedChunks(t *testing.T) {
	sse := []byte("data: {bad json\n\ndata: {\"id\":\"ok\",\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\ndata: [DONE]\n\n")
	out, _ := AggregateSSEToCompletion(sse)
	var got struct {
		ID      string `json:"id"`
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("应产出合法 JSON: %v (%s)", err, out)
	}
	if got.ID != "ok" || got.Choices[0].Message.Content != "hi" {
		t.Fatalf("畸形分片应被跳过而保留有效内容: %+v", got)
	}
}

// TestAggregateSSEEmptyInput 验证空输入不 panic。
func TestAggregateSSEEmptyInput(t *testing.T) {
	for _, in := range [][]byte{nil, {}, []byte("data: [DONE]\n\n"), []byte("garbage")} {
		out, usage := AggregateSSEToCompletion(in)
		if len(out) == 0 {
			t.Fatalf("空输入也应产出合法 JSON 响应, got empty for %q", in)
		}
		if usage != nil {
			t.Fatalf("无 usage 时应返回 nil, got %+v", usage)
		}
		var m map[string]any
		if err := json.Unmarshal(out, &m); err != nil {
			t.Fatalf("产出必须可解析: %v (%s)", err, out)
		}
	}
}

// TestConversationIDStable 验证会话 id 由消息内容派生（同会话稳定、不同会话不同）。
func TestConversationIDStable(t *testing.T) {
	msgs := []byte(`[{"role":"user","content":"hi"}]`)
	a := conversationIDFrom(msgs)
	b := conversationIDFrom(msgs)
	if a != b {
		t.Fatalf("相同消息应派生出相同会话 id: %q vs %q", a, b)
	}
	c := conversationIDFrom([]byte(`[{"role":"user","content":"other"}]`))
	if a == c {
		t.Fatal("不同消息应派生出不同会话 id")
	}
	if conversationIDFrom(nil) == "" {
		t.Fatal("空消息也应返回非空 id")
	}
}

// TestForwardNonStreamForcesUpstreamStream 验证非流式请求会先强制 stream=true 再发上游。
//
// 上游明确拒绝非流式：`{"code":11101,"msg":"Non-stream chat request is currently not supported"}`
// （2026-09-16 实测）。只设 Accept: text/event-stream 不够——上游看的是请求体里的 stream 字段。
// Node 版的做法就是 needAggregate 时 payload.stream = true。
func TestForwardNonStreamForcesUpstreamStream(t *testing.T) {
	st := newTestStore(t)
	addAccount(t, st, "a", "at-1", 100, 1000)

	var gotStream any
	var gotAccept string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAccept = r.Header.Get("Accept")
		raw, _ := io.ReadAll(r.Body)
		gotStream = gjson.GetBytes(raw, "stream").Value()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"}}]}\n\ndata: [DONE]\n\n"))
	}))
	defer srv.Close()

	p := NewPool(st, NewClient(srv.URL, 5*time.Second), "codebuddy", nil)
	res, err := p.Forward(context.Background(), ForwardOptions{
		Body:   []byte(`{"model":"m","stream":false}`),
		Stream: false, // 客户端要非流式
	})
	if err != nil {
		t.Fatalf("forward: %v", err)
	}
	if gotStream != true {
		t.Fatalf("非流式请求必须强制 stream=true 发给上游（否则 11101）, 实际 stream=%v", gotStream)
	}
	if !strings.Contains(gotAccept, "text/event-stream") {
		t.Fatalf("Accept 应为 text/event-stream, got %q", gotAccept)
	}
	if res.Stream != nil {
		t.Fatal("非流式请求不应把流交给调用方")
	}
	if !strings.Contains(string(res.Body), "chat.completion") {
		t.Fatalf("应返回聚合后的 chat.completion, got %s", truncate(string(res.Body), 200))
	}
}

// TestForwardStreamKeepsClientStreamFlag 验证流式请求不改动 stream 字段（原样透传）。
func TestForwardStreamKeepsClientStreamFlag(t *testing.T) {
	st := newTestStore(t)
	addAccount(t, st, "a", "at-1", 100, 1000)

	var gotStream any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		gotStream = gjson.GetBytes(raw, "stream").Value()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer srv.Close()

	p := NewPool(st, NewClient(srv.URL, 5*time.Second), "codebuddy", nil)
	res, err := p.Forward(context.Background(), ForwardOptions{
		Body:   []byte(`{"model":"m","stream":true}`),
		Stream: true,
	})
	if err != nil {
		t.Fatalf("forward: %v", err)
	}
	if gotStream != true {
		t.Fatalf("流式请求 stream 应为 true, got %v", gotStream)
	}
	if res.Stream == nil {
		t.Fatal("流式请求应把上游流交给调用方")
	}
	res.Stream.Close()
}

// TestForwardStreamNotKilledByInternalTimeout 验证流式响应交回调用方后不会被内部超时取消。
//
// 这是一个真实的 Go 陷阱：forwardOnce 里为「单次上游请求超时」建的 context 若用
// defer cancel()，函数返回（交出流）时就立刻把上游响应体的读取也取消了。
// 现象是流只输出一两块就断，日志出现 `upstream stream read error error="context canceled"`
// （2026-09-16 实测：流式只撑 650ms 就断，而非流式正常）。
//
// 与通用转发路径（internal/proxy/forwardOnce）口径一致：只有非流式才加请求级超时，
// 流式由客户端请求 context 与读超时掌控。
func TestForwardStreamNotKilledByInternalTimeout(t *testing.T) {
	st := newTestStore(t)
	addAccount(t, st, "a", "at-1", 100, 1000)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		f, _ := w.(http.Flusher)
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"A\"}}]}\n\n"))
		if f != nil {
			f.Flush()
		}
		time.Sleep(1200 * time.Millisecond) // 超过下面的 1s 单次超时
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"B\"}}]}\n\n"))
		if f != nil {
			f.Flush()
		}
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer srv.Close()

	p := NewPool(st, NewClient(srv.URL, 10*time.Second), "codebuddy", nil)
	res, err := p.Forward(context.Background(), ForwardOptions{
		Body:    []byte(`{"model":"m","stream":true}`),
		Stream:  true,
		Timeout: 1, // 1 秒：若内部超时作用于流读取，第二块就收不到
	})
	if err != nil {
		t.Fatalf("forward: %v", err)
	}
	if res.Stream == nil {
		t.Fatal("应返回流")
	}
	defer res.Stream.Close()

	all, rerr := io.ReadAll(res.Stream)
	if rerr != nil {
		t.Fatalf("读取流应成功（内部超时不应取消已交出的流）: %v", rerr)
	}
	body := string(all)
	if !strings.Contains(body, `"A"`) || !strings.Contains(body, `"B"`) || !strings.Contains(body, "[DONE]") {
		t.Fatalf("流应完整收到 A、B 与 [DONE], got %q", body)
	}
}

// TestForwardRecordsAccountUsage 验证每次转发都累计账号使用次数。
//
// 管理界面「用量」列读的就是 use_count；不记录则永远显示 0 次，
// 用户无法判断流量实际落在哪个账号上（多账号时这是最常用的排查入口）。
func TestForwardRecordsAccountUsage(t *testing.T) {
	st := newTestStore(t)
	id := addAccount(t, st, "a", "at-1", 100, 1000)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\ndata: [DONE]\n\n"))
	}))
	defer srv.Close()

	p := NewPool(st, NewClient(srv.URL, 5*time.Second), "codebuddy", nil)
	for i := 0; i < 2; i++ {
		res, err := p.Forward(context.Background(), ForwardOptions{
			Body: []byte(`{"model":"m"}`), Stream: false,
		})
		if err != nil {
			t.Fatalf("forward %d: %v", i, err)
		}
		if res.Status != 200 {
			t.Fatalf("forward %d status: %d", i, res.Status)
		}
	}

	acct, err := st.GetVendorAccount(id)
	if err != nil {
		t.Fatalf("get account: %v", err)
	}
	if acct.UseCount != 2 {
		t.Fatalf("使用次数应累计为 2, got %d", acct.UseCount)
	}
	if acct.LastUsedAt == 0 {
		t.Fatal("最近使用时间应被记录")
	}
}
