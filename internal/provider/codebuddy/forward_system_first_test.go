package codebuddy

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/tidwall/gjson"
)

// 本文件覆盖 CodeBuddy 的「首条必须是 system」渠道校验修复：
// 首条非 system 的请求会被上游判 11128（Illegal API invocation from an unapproved channel）。

// TestEnsureSystemFirst 验证各类 body 的前插行为。
func TestEnsureSystemFirst(t *testing.T) {
	cases := []struct {
		name       string
		body       string
		wantTop    string            // 期望 messages[0].role
		wantLen    int               // 期望 messages 数量
		wantSecond map[string]string // 期望 messages[1] 的角色/内容（可选）
	}{
		{
			name:       "user 首条",
			body:       `{"model":"m","messages":[{"role":"user","content":"hi"}]}`,
			wantTop:    "system",
			wantLen:    2,
			wantSecond: map[string]string{"role": "user", "content": "hi"},
		},
		{
			// 194 日志的确切形态：首条 developer，其后才是 user/history。
			name:    "developer 首条",
			body:    `{"model":"m","messages":[{"role":"developer","content":"sys"},{"role":"user","content":"q"}]}`,
			wantTop: "system", wantLen: 3,
			wantSecond: map[string]string{"role": "developer", "content": "sys"},
		},
		{
			name:    "空 messages",
			body:    `{"model":"m","messages":[]}`,
			wantTop: "system", wantLen: 1,
		},
		{
			name:    "首条已 system 不重复插入",
			body:    `{"model":"m","messages":[{"role":"system","content":"be nice"},{"role":"user","content":"q"}]}`,
			wantTop: "system", wantLen: 2,
			wantSecond: map[string]string{"role": "user", "content": "q"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out := ensureSystemFirst([]byte(tc.body))
			if !gjson.ValidBytes(out) {
				t.Fatalf("输出应为合法 JSON: %s", out)
			}
			msgs := gjson.GetBytes(out, "messages").Array()
			if len(msgs) != tc.wantLen {
				t.Fatalf("messages 长度应为 %d, got %d (%s)", tc.wantLen, len(msgs), out)
			}
			if got := msgs[0].Get("role").String(); got != tc.wantTop {
				t.Fatalf("首条 role 应为 %q, got %q", tc.wantTop, got)
			}
			if tc.wantTop == "system" && tc.name != "首条已 system 不重复插入" {
				if got := msgs[0].Get("content").String(); got != "" {
					t.Fatalf("前插的 system 内容应为空, got %q", got)
				}
			}
			if tc.wantSecond != nil {
				if got := msgs[1].Get("role").String(); got != tc.wantSecond["role"] {
					t.Fatalf("messages[1].role 应为 %q, got %q", tc.wantSecond["role"], got)
				}
				if got := msgs[1].Get("content").String(); got != tc.wantSecond["content"] {
					t.Fatalf("messages[1].content 应为 %q, got %q", tc.wantSecond["content"], got)
				}
			}
			// 其余顶层字段不得被改动
			if got := gjson.GetBytes(out, "model").String(); got != "m" {
				t.Fatalf("model 字段应保留, got %q", got)
			}
		})
	}
}

// TestEnsureSystemFirstPassthroughBadInput 验证坏输入原样返回且不 panic。
func TestEnsureSystemFirstPassthroughBadInput(t *testing.T) {
	for _, in := range []string{
		"",
		"not json",
		`{"model":"m","messages":"oops"}`,
		`{"model":"m","messages":{"role":"user"}}`,
		`{"model":"m"}`,
		`[]`,
		`{"model":"m","messages":[1,2,3]}`, // 元素非对象：仍前插，但不 panic
	} {
		func() {
			defer func() {
				if r := recover(); r != nil {
					t.Fatalf("ensureSystemFirst(%q) panic: %v", in, r)
				}
			}()
			_ = ensureSystemFirst([]byte(in))
		}()
	}
	// 明确的两种「不该动 body」情形
	for _, in := range []string{"", "not json", `{"model":"m","messages":"oops"}`} {
		if got := string(ensureSystemFirst([]byte(in))); got != in {
			t.Fatalf("坏输入 %q 应原样返回, got %q", in, got)
		}
	}
}

// TestForwardInsertsSystemFirst 是转发级断言：httptest 上游实际收到的 body
// 首条必须是 system，且客户端消息顺序与内容完整保留。
func TestForwardInsertsSystemFirst(t *testing.T) {
	st := newTestStore(t)
	addAccount(t, st, "a", "at-1", 100, 1000)

	var got []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, _ = io.ReadAll(r.Body)
		_, _ = w.Write([]byte(`{"id":"1","choices":[{"message":{"content":"ok"}}]}`))
	}))
	defer srv.Close()

	p := NewPool(st, NewClient(srv.URL, 5*time.Second), "codebuddy", nil)
	body := `{"model":"deepseek-v4.1-flash","messages":[{"role":"developer","content":"d"},{"role":"user","content":"q"}]}`
	if _, err := p.Forward(context.Background(), ForwardOptions{Body: []byte(body)}); err != nil {
		t.Fatalf("forward: %v", err)
	}

	msgs := gjson.GetBytes(got, "messages").Array()
	if len(msgs) != 3 {
		t.Fatalf("上游应收到 3 条消息（空 system + 原 2 条）, got %d: %s", len(msgs), got)
	}
	if role := msgs[0].Get("role").String(); role != "system" {
		t.Fatalf("上游收到的首条应为 system, got %q", role)
	}
	if role := msgs[1].Get("role").String(); role != "developer" {
		t.Fatalf("developer 消息不得被删除, got %q", role)
	}
	if role := msgs[2].Get("role").String(); role != "user" {
		t.Fatalf("顺序应保持不变, got %q", role)
	}
	// 非流式请求发上游时仍强制 stream=true
	if !gjson.GetBytes(got, "stream").Bool() {
		t.Fatalf("非流式请求发上游仍应 stream=true: %s", got)
	}
}

// TestForwardKeepsExistingSystem 验证已有 system 首条时不重复插入。
func TestForwardKeepsExistingSystem(t *testing.T) {
	st := newTestStore(t)
	addAccount(t, st, "a", "at-1", 100, 1000)

	var got []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"x\"}}]}\n\ndata: [DONE]\n\n"))
	}))
	defer srv.Close()

	p := NewPool(st, NewClient(srv.URL, 5*time.Second), "codebuddy", nil)
	body := `{"model":"m","messages":[{"role":"system","content":"orig"},{"role":"user","content":"q"}]}`
	res, err := p.Forward(context.Background(), ForwardOptions{Body: []byte(body), Stream: true})
	if err != nil {
		t.Fatalf("forward: %v", err)
	}
	if res.Stream != nil {
		res.Stream.Close()
	}
	msgs := gjson.GetBytes(got, "messages").Array()
	if len(msgs) != 2 {
		t.Fatalf("已有 system 首条时不应插入, got %d 条: %s", len(msgs), got)
	}
	if c := msgs[0].Get("content").String(); c != "orig" {
		t.Fatalf("原 system 内容应保留, got %q", c)
	}
}
