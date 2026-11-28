package codebuddy

import (
	"context"
	"net/http"
	"net/http/httptest"
	"regexp"
	"testing"
	"time"

	"github.com/icefairy/xuanji/internal/provider/vendor"
	"github.com/icefairy/xuanji/internal/store"
)

// 本文件锁定「会话 id 必须合法且尽量跨轮稳定」这条约束。
//
// 背景（2026-10-21 实测）：上游对 X-Conversation-ID 做 uuid 校验，缺头或空值
// 直接回 {"code":11128,"msg":"request illegal"} —— 同一 token、同一 body，
// 只删这一个头就从 200 变 400。因此任何请求路径（转发 / 探测 / 辅助接口）
// 都必须带一个合法 UUIDv7 形态的会话 id。

var uuidV7ShapeRe = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-7[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

// TestSessionIDFromHeaderPrefersClientSession 客户端会话头优先，且稳定。
func TestSessionIDFromHeaderPrefersClientSession(t *testing.T) {
	cases := []struct {
		name   string
		header map[string]string
	}{
		{"x-conversation-id", map[string]string{"X-Conversation-Id": "abc"}},
		{"x-session-id", map[string]string{"X-Session-Id": "sess-9"}},
		{"x-session-affinity", map[string]string{"X-Session-Affinity": "aff-1"}},
		{"session_id", map[string]string{"session_id": "s-1"}},
	}
	for _, c := range cases {
		h := http.Header{}
		for k, v := range c.header {
			h.Set(k, v)
		}
		got := SessionIDFromHeader(h)
		if !uuidV7ShapeRe.MatchString(got) {
			t.Errorf("%s: SessionIDFromHeader = %q，应为大写 UUIDv7 形状", c.name, got)
		}
		// 同一个头值 → 同一个会话 id（跨轮、跨进程稳定）
		if again := SessionIDFromHeader(h); again != got {
			t.Errorf("%s: 同一会话头派生出不同 id: %q vs %q", c.name, got, again)
		}
	}

	// 不同会话头值 → 不同 id
	h1 := http.Header{"X-Session-Id": []string{"a"}}
	h2 := http.Header{"X-Session-Id": []string{"b"}}
	if SessionIDFromHeader(h1) == SessionIDFromHeader(h2) {
		t.Error("不同会话头不应派生出相同会话 id")
	}

	// 没有会话头 → 空串（交给内容派生）
	if got := SessionIDFromHeader(http.Header{}); got != "" {
		t.Errorf("无会话头时应返回空串，得到 %q", got)
	}
	if got := SessionIDFromHeader(nil); got != "" {
		t.Errorf("nil header 应返回空串，得到 %q", got)
	}
}

// TestSessionIDShapeIsUUIDv7 内容派生也必须产出 UUIDv7 形状（上游做 uuid 校验）。
func TestSessionIDShapeIsUUIDv7(t *testing.T) {
	for _, raw := range []string{
		`[{"role":"system","content":"s"},{"role":"user","content":"hi"}]`,
		`[{"role":"user","content":"hi"}]`,
		`[{"role":"assistant","content":"只有助手消息"}]`,
	} {
		got := SessionIDFromMessages([]byte(raw))
		if !uuidV7ShapeRe.MatchString(got) {
			t.Errorf("SessionIDFromMessages = %q（raw=%s），应为 UUIDv7 形状", got, raw)
		}
	}
}

// TestForwardOnceAlwaysSendsConversationID 兜底层：调用方漏传会话 id 时，
// forwardOnce 必须自己补一个合法值，而不是把头发空（那正是 11128 的触发条件）。
func TestForwardOnceAlwaysSendsConversationID(t *testing.T) {
	var gotConv, gotSession string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotConv = r.Header.Get("X-Conversation-ID")
		gotSession = r.Header.Get("X-Session-ID")
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer srv.Close()

	p := NewPool(nil, NewClient(srv.URL, 10*time.Second), "codebuddy", nil)
	acct := &store.VendorAccount{ID: 1, AccessToken: "at", Domain: "www.codebuddy.ai", UID: "u"}

	res, err := p.forwardOnce(context.Background(), acct, UpstreamChatPath,
		[]byte(`{"model":"hy3","messages":[{"role":"system","content":""}],"stream":true}`),
		vendor.ForwardOptions{Stream: true}) // 故意不传 ConversationID
	if err != nil {
		t.Fatalf("forwardOnce: %v", err)
	}
	if res.Stream != nil {
		res.Stream.Close()
	}
	if !uuidV7ShapeRe.MatchString(gotConv) {
		t.Errorf("X-Conversation-ID = %q，兜底值必须是合法 UUIDv7", gotConv)
	}
	// 官方 CLI 只发 X-Conversation-ID（不发 X-Session-ID），这里只要求前者合法即可。
	_ = gotSession
}

// TestProbeAccountSendsConversationID 「测试」按钮必须能过上游校验（此前必 400）。
func TestProbeAccountSendsConversationID(t *testing.T) {
	var gotConv string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotConv = r.Header.Get("X-Conversation-ID")
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer srv.Close()

	p := NewPool(nil, NewClient(srv.URL, 10*time.Second), "codebuddy", nil)
	acct := &store.VendorAccount{ID: 7, AccessToken: "at", Domain: "www.codebuddy.ai", UID: "u",
		ExpiresAt: time.Now().Add(time.Hour).UnixMilli()}

	res, err := p.ProbeAccount(context.Background(), acct)
	if err != nil {
		t.Fatalf("ProbeAccount: %v", err)
	}
	if !res.OK {
		t.Fatalf("探测应成功，detail=%s", res.Detail)
	}
	if !uuidV7ShapeRe.MatchString(gotConv) {
		t.Errorf("探测请求的 X-Conversation-ID = %q，必须为合法 UUIDv7", gotConv)
	}
}
