package proxy

import (
	"io"
	"net/http"
	"testing"

	"github.com/tidwall/gjson"
)

// 端到端：客户端发两条 system（主提示词 + 实时时间），网关转发给上游时必须只剩一条且在首位。
// 假上游按 vLLM 规则严格校验——system 出现在 index>0 就 400，
// 这正是「直连 vLLM 新会话直接报错」的真实链路。
func TestChatCompletions_MergesMultipleSystem(t *testing.T) {
	var roles []string
	var upstreamBody []byte

	_, h := newTestHandler(t, func(w http.ResponseWriter, r *http.Request) {
		upstreamBody, _ = io.ReadAll(r.Body)
		msgs := gjson.GetBytes(upstreamBody, "messages").Array()
		for _, m := range msgs {
			roles = append(roles, m.Get("role").String())
		}
		for i, m := range msgs {
			if m.Get("role").String() == "system" && i != 0 {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":{"message":"System message must be at the beginning of the conversation (found at index 1)"}}`))
				return
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"x","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`))
	})

	body := `{"model":"deepseek-v4-flash","messages":[
		{"role":"system","content":"主提示词"},
		{"role":"system","content":"当前实时时间：2026-11-18 17:00"},
		{"role":"user","content":"hi"}]}`
	rec := doChat(t, h, body)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200（严格上游不该再 400）; body=%s", rec.Code, rec.Body.String())
	}
	if len(roles) != 2 || roles[0] != "system" || roles[1] != "user" {
		t.Fatalf("上游看到的角色序列 = %v, want [system user]", roles)
	}
	want := "主提示词\n\n当前实时时间：2026-11-18 17:00"
	if got := gjson.GetBytes(upstreamBody, "messages.0.content").String(); got != want {
		t.Fatalf("合并后的 system = %q, want %q", got, want)
	}
}

// 合规请求（本来就只有一条 system）必须原样透传，网关不能自作主张改字节。
func TestChatCompletions_CompliantSystemUntouched(t *testing.T) {
	var upstreamBody []byte
	_, h := newTestHandler(t, func(w http.ResponseWriter, r *http.Request) {
		upstreamBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"x","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`))
	})

	body := `{"model":"deepseek-v4-flash","messages":[{"role":"system","content":"S"},{"role":"user","content":"hi"}],"temperature":0.3}`
	rec := doChat(t, h, body)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d; body=%s", rec.Code, rec.Body.String())
	}
	if got := gjson.GetBytes(upstreamBody, "messages.0.content").String(); got != "S" {
		t.Fatalf("system 被改动: %q", got)
	}
	if n := len(gjson.GetBytes(upstreamBody, "messages").Array()); n != 2 {
		t.Fatalf("消息条数被改动: %d", n)
	}
	// 其它字段（非 messages）不受影响
	if v := gjson.GetBytes(upstreamBody, "temperature").Float(); v != 0.3 {
		t.Fatalf("temperature 被破坏: %v", v)
	}
}