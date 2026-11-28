package codebuddy

import (
	"regexp"
	"testing"
	"time"

	"github.com/tidwall/gjson"
)

// cliIDPattern 匹配官方 messageId / conversationRequestId 的取值形态。
//
// 官方 CLI 发的是「去横线的 UUIDv7」32 位小写十六进制
// （assertClientConversationRequestId: /^[0-9a-f]{12}7[0-9a-f]{3}[89ab][0-9a-f]{15}$/）。
// 本包的历史实现发送带横线的 uuidv7（上游同样接受，2026-11-09 两个平台实测 200），
// 因此这里两条形态都接受，锁定的是「时间有序 UUIDv7 + 非空」而不是具体分隔符。
var cliIDPattern = regexp.MustCompile(`^(?:[0-9a-f]{12}7[0-9a-f]{3}[89ab][0-9a-f]{15}|[0-9a-f]{8}-[0-9a-f]{4}-7[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12})$`)

// TestCLIHeadersConversationIDsAlignWithCLI 校验请求指纹头与官方 CLI 保持一致。
//
// 官方 CLI（cli/dist/codebuddy-lite.mjs 的 model 请求拦截器）：
//
//	messageID := uuidv7 去横线
//	X-Conversation-Message-ID = messageID
//	X-Request-ID              = messageID   ← 同一个值
//	X-Conversation-Request-ID = conversationRequestId（同样是 32 位 v7）
//
// 上游按这批头把请求归因到用量明细（使用端/模型/积分），格式不符可能查不到。
func TestCLIHeadersConversationIDsAlignWithCLI(t *testing.T) {
	c := NewClient("", 5*time.Second)
	h := c.cliHeaders("3ba187dd-fecf-4c27-8558-ff5f3dce15b3")

	msgID := h["X-Conversation-Message-Id"]
	reqID := h["X-Request-Id"]
	convReqID := h["X-Conversation-Request-Id"]

	for name, v := range map[string]string{
		"X-Conversation-Message-Id": msgID,
		"X-Request-Id":              reqID,
		"X-Conversation-Request-Id": convReqID,
	} {
		if !cliIDPattern.MatchString(v) {
			t.Errorf("%s = %q，与官方 CLI 的 32 位 UUIDv7 格式不符", name, v)
		}
	}
	if reqID == "" || convReqID == "" {
		t.Fatal("请求 id 不应为空")
	}
	if h["X-Conversation-Id"] != "3ba187dd-fecf-4c27-8558-ff5f3dce15b3" {
		t.Errorf("X-Conversation-Id 应沿用调用方传入的会话 id, got %q", h["X-Conversation-Id"])
	}
}

// TestSessionIDStableAcrossTurns 会话 id 必须跨轮稳定。
//
// 官方 X-Conversation-ID 是客户端会话的 uuid，一次对话里所有轮次、所有模型调用
// 都相同。此前网关用「全部 messages 的 sha256」派生：每加一轮 messages 就变一次，
// 同一段对话在上游看起来是 N 个不同会话。
func TestSessionIDStableAcrossTurns(t *testing.T) {
	turn1 := []byte(`[{"role":"system","content":"sys"},{"role":"user","content":"帮我改个 bug"}]`)
	turn2 := []byte(`[{"role":"system","content":"sys"},{"role":"user","content":"帮我改个 bug"},
		{"role":"assistant","content":"好的"},
		{"role":"user","content":"再优化一下"}]`)

	id1 := SessionIDFromMessages(turn1)
	id2 := SessionIDFromMessages(turn2)
	if id1 == "" {
		t.Fatal("会话 id 为空")
	}
	if id1 != id2 {
		t.Errorf("同一段对话两轮派生出不同会话 id: %q vs %q", id1, id2)
	}

	other := []byte(`[{"role":"system","content":"sys"},{"role":"user","content":"另一件事"}]`)
	if SessionIDFromMessages(other) == id1 {
		t.Error("不同对话不应派生出相同会话 id")
	}
}

// TestSessionIDFallsBackWhenNoUserMessage 无 user 消息时不能返回空串
// （空串会让上游收不到 X-Conversation-ID）。
func TestSessionIDFallsBackWhenNoUserMessage(t *testing.T) {
	if got := SessionIDFromMessages([]byte(`[]`)); got == "" {
		t.Error("空 messages 时应返回随机兜底 id，不能为空")
	}
	if got := SessionIDFromMessages(nil); got == "" {
		t.Error("nil messages 时应返回随机兜底 id，不能为空")
	}
}

// TestSessionIDFromUserMessageShape 会话 id 需是官方同一形状（带横线的 uuid）。
func TestSessionIDFromUserMessageShape(t *testing.T) {
	raw := []byte(`[{"role":"user","content":"hi"}]`)
	got := SessionIDFromMessages(raw)
	if !regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-7[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`).MatchString(got) {
		t.Errorf("会话 id = %q，期望 UUIDv7 带横线格式（对齐官方 session.id）", got)
	}
}

// TestSessionIDHandlesMultimodalContent 多模态 content（数组）也要能派生。
func TestSessionIDHandlesMultimodalContent(t *testing.T) {
	raw := []byte(`[{"role":"user","content":[{"type":"text","text":"看图"},{"type":"image_url","image_url":{"url":"data:image/png;base64,AAA"}}]}]`)
	if got := SessionIDFromMessages(raw); got == "" {
		t.Error("多模态 content 应能派生会话 id")
	}
	// gjson 解析结果应可定位首个 user
	msgs := []byte(`[{"role":"system","content":"s"},{"role":"user","content":"u"}]`)
	if first := gjson.GetBytes(msgs, `#(role=="user").content`); first.String() != "u" {
		t.Errorf("gjson 首个 user 定位失败: %q", first.String())
	}
}
