package cline

import (
	"context"
	"encoding/json"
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

// 本文件测试 Cline 账号池的核心行为（移植自 Cline-Proxy 的 pool.go / proxy.go）。
//
// 与 CodeBuddy 的差异（决定了本包不能复用 codebuddy 实现）：
//   - 对话端点 /api/v1/chat/completions（非 /v2/），请求头用 X-Task-ID 传会话 id
//   - 请求体需带 session_id + reasoning_effort，并有 max_tokens 默认值
//   - 无「签到」「积分」概念，令牌是 workos: 前缀的 access token
//   - 429 的恢复时间要从响应体的 "Try again in 17h 59m" 解析

func newClineTestStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

func addClineAccount(t *testing.T, st *store.Store, name, token string) int64 {
	t.Helper()
	id, err := st.CreateVendorAccount(&store.VendorAccount{
		Vendor:      "cline",
		Name:        name,
		UID:         "uid-" + name,
		Email:       name + "@example.com",
		AccessToken: token,
		// 令牌未临近过期（远超 72h 刷新窗口），避免测试触发刷新
		ExpiresAt:        time.Now().Add(30 * 24 * time.Hour).UnixMilli(),
		RefreshExpiresAt: time.Now().Add(60 * 24 * time.Hour).UnixMilli(),
		Enabled:          true,
	})
	if err != nil {
		t.Fatalf("create cline account: %v", err)
	}
	return id
}

// TestParseHumanDuration 覆盖 Cline 429 恢复时长的解析（"17h 59m" / "2h" / "30s" / "1d 2h"）。
func TestParseHumanDuration(t *testing.T) {
	cases := map[string]time.Duration{
		"17h 59m": 17*time.Hour + 59*time.Minute,
		"2h":      2 * time.Hour,
		"59m":     59 * time.Minute,
		"30s":     30 * time.Second,
		"1d 2h":   26 * time.Hour,
		"":        0,
		"abc":     0,
	}
	for in, want := range cases {
		if got := parseHumanDuration(in); got != want {
			t.Errorf("parseHumanDuration(%q) = %v, want %v", in, got, want)
		}
	}
}

// TestParseInferenceCapDuration 从 Cline 的错误体里提取冷却时长。
func TestParseInferenceCapDuration(t *testing.T) {
	body := `{"error":{"message":"INFERENCE_CAP_ERROR: limit reached. Try again in 17h 59m","type":"rate_limit"}}`
	got := parseInferenceCapDuration(body)
	want := 17*time.Hour + 59*time.Minute
	if got != want {
		t.Errorf("parseInferenceCapDuration = %v, want %v", got, want)
	}
	if d := parseInferenceCapDuration(`{"error":{"message":"no hint here"}}`); d != 0 {
		t.Errorf("无提示时应返回 0，得到 %v", d)
	}
}

// TestPoolForwardUsesTaskIDHeader 核心：Cline 用 X-Task-ID 头 + session_id 字段传会话，
// 且 Authorization 用账号 access token。
func TestPoolForwardUsesTaskIDHeader(t *testing.T) {
	var gotPath, gotAuth, gotTaskID string
	var gotBody map[string]any

	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		gotTaskID = r.Header.Get("X-Task-ID")
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &gotBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"ok"}}],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`))
	}))
	defer mock.Close()

	st := newClineTestStore(t)
	addClineAccount(t, st, "acc1", "workos:token-abc")

	pool := NewPool(st, NewClient(mock.URL, 30*time.Second), "cline", nil)

	res, err := pool.Forward(context.Background(), vendor.ForwardOptions{
		Body: []byte(`{"model":"deepseek/deepseek-v4-flash","messages":[{"role":"user","content":"hi"}]}`),
	})
	if err != nil {
		t.Fatalf("Forward error: %v", err)
	}
	if res.Status != 200 {
		t.Fatalf("status = %d, body = %s", res.Status, string(res.Body))
	}

	if gotAuth != "Bearer workos:token-abc" {
		t.Errorf("Authorization = %q, want %q", gotAuth, "Bearer workos:token-abc")
	}
	if !strings.HasSuffix(gotPath, "/chat/completions") {
		t.Errorf("path = %q, 应指向 Cline 对话端点", gotPath)
	}
	// 会话 id：真实 Cline 3.0.61 格式 <毫秒>_<5位随机>，头与 body 必须一致
	if gotTaskID == "" {
		t.Error("X-Task-ID 头缺失（Cline 靠它识别会话）")
	}
	if sid, _ := gotBody["session_id"].(string); sid != gotTaskID {
		t.Errorf("session_id = %q 与 X-Task-ID = %q 不一致", sid, gotTaskID)
	}
	if gotBody["reasoning_effort"] == nil {
		t.Error("请求体缺少 reasoning_effort（Cline 要求该字段）")
	}
	// 账号计数应被更新
	if res.AccountName == "" {
		t.Error("AccountName 为空，应记录承接账号")
	}
}

// TestPoolCooldownOn429 Cline 的额度耗尽用 429 + "Try again in ..." 表达，
// 池应把该账号冷却到该时刻，并换下一个账号重试。
func TestPoolCooldownOn429(t *testing.T) {
	var hits int
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"message":"INFERENCE_CAP_ERROR. Try again in 2h"}}`))
	}))
	defer mock.Close()

	st := newClineTestStore(t)
	id := addClineAccount(t, st, "acc1", "workos:t1")

	pool := NewPool(st, NewClient(mock.URL, 30*time.Second), "cline", nil)

	_, err := pool.Forward(context.Background(), vendor.ForwardOptions{
		Body: []byte(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`),
	})
	if err == nil {
		// 池实现可能返回耗尽结果而非 error；两者都可接受，但账号必须进冷却
		t.Log("Forward 返回 nil error（全账号耗尽路径）")
	}

	if !pool.IsCoolingDown(id) {
		t.Fatal("429 后账号未进入冷却")
	}
	if hits == 0 {
		t.Fatal("未向上游发起请求")
	}
}

// TestRefreshCreditsNoopForCline Cline 无积分概念，RefreshCredits 不应报错
// （返回零值即可），以免管理界面「刷新余额」按钮变成错误。
func TestRefreshCreditsNoopForCline(t *testing.T) {
	st := newClineTestStore(t)
	id := addClineAccount(t, st, "acc1", "workos:t1")
	acc, err := st.GetVendorAccount(id)
	if err != nil {
		t.Fatalf("get account: %v", err)
	}

	pool := NewPool(st, NewClient("http://127.0.0.1:1", time.Second), "cline", nil)
	cr, err := pool.RefreshCredits(context.Background(), acc)
	if err != nil {
		t.Errorf("RefreshCredits 返回错误 %v，Cline 无积分概念应返回 nil error", err)
	}
	if cr == nil {
		t.Fatal("RefreshCredits 返回 nil Credits")
	}
}

// TestPickAccountSkipsCoolingDown 选号应跳过冷却中的账号。
func TestPickAccountSkipsCoolingDown(t *testing.T) {
	st := newClineTestStore(t)
	id1 := addClineAccount(t, st, "acc1", "workos:t1")
	addClineAccount(t, st, "acc2", "workos:t2")

	pool := NewPool(st, NewClient("http://127.0.0.1:1", time.Second), "cline", nil)
	pool.markCooldownFor(id1, time.Hour)

	acc, err := pool.PickAccount(nil)
	if err != nil {
		t.Fatalf("PickAccount error: %v", err)
	}
	if acc.ID == id1 {
		t.Errorf("选到了冷却中的账号 %d", id1)
	}
}

// TestPoolSatisfiesVendorInterface 编译期契约 + 运行期类型检查。
func TestPoolSatisfiesVendorInterface(t *testing.T) {
	st := newClineTestStore(t)
	var p vendor.Pool = NewPool(st, NewClient("http://127.0.0.1:1", time.Second), "cline", nil)
	if p.Vendor() != "cline" {
		t.Errorf("Vendor() = %q, want cline", p.Vendor())
	}
}
