package codebuddy

// 本文件是「下游会话 id 派生」能力，原在 internal/provider/workbuddy 包内。
//
// 2026-11-09 合并背景：国内版 WorkBuddy 与 CodeBuddy 是同一套账户/积分体系，
// 国际版 WorkBuddy 与国际版 CodeBuddy 也是同一套。上游对话后端同源
// （/v2/chat/completions，官方 CLI 指纹也通吃两个国际版域名），
// 因此厂商账号池只需要一个 —— codebuddy（分国内/国际两个平台）。
// workbuddy 包里真正有价值的能力（会话头派生、模型目录、账号探测、400 自愈）
// 全部并入本包，那个包已删除。

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strings"

	"github.com/tidwall/gjson"
)

// sessionHeaders 是下游客户端可能携带的会话标识头（与 opencode 渠道同一套口径）。
var sessionHeaders = []string{
	"x-conversation-id",
	"x-session-id",
	"x-session-affinity",
	"session-id",
	"session_id",
}

// SessionIDFromHeader 从下游客户端的会话头派生会话 id（优先级最高）。
//
// 为什么优先用客户端的头：官方 X-Conversation-ID 是客户端一次会话的 uuid，
// 客户端的 session id 才是最接近的等价物。其次是 messages 内容派生。
// 返回空串表示客户端没带任何会话头（由调用方回退到内容派生）。
func SessionIDFromHeader(h http.Header) string {
	if h == nil {
		return ""
	}
	for _, k := range sessionHeaders {
		if v := strings.TrimSpace(h.Get(k)); v != "" {
			return nsUUIDFromSeed(k + ":" + v)
		}
	}
	return ""
}

// nsUUIDFromSeed 把任意种子（客户端会话头、消息内容）确定性地映射为 UUIDv7 形状。
//
// 命名空间哈希：同一 seed 永远得到同一 id（会话跨轮稳定），不同 seed 碰撞可忽略。
// 必须返回 v7 形状——上游对 X-Conversation-ID 做 uuid 校验，格式不符或为空
// 一律 11128 request illegal（2026-10-21 实测）。
func nsUUIDFromSeed(seed string) string {
	h := sha256.Sum256([]byte(seed))
	s := hex.EncodeToString(h[:16])
	// 套上 v7 的版本位 / RFC4122 variant 位
	return s[0:8] + "-" + s[8:12] + "-7" + s[13:16] + "-8" + s[17:20] + "-" + s[20:]
}

// SessionIDFromMessages 由请求体 messages 派生稳定的会话 id。
//
// 为什么不用「全部 messages 的哈希」：那样每加一轮 messages 就变一次，
// 同一段对话在上游看起来是 N 个不同会话，用量明细无法串成一串。
// 官方 X-Conversation-ID 在整段对话内恒定，最接近的等价物是
// 「system 提示 + 第一条 user 消息」——这两者在对话过程中不变。
//
// 返回 UUIDv7 形状（带横线）；空 messages 退回随机 v7。
func SessionIDFromMessages(messages []byte) string {
	if len(messages) == 0 {
		return uuidv7()
	}
	var seed strings.Builder
	if sys := gjson.GetBytes(messages, `#(role=="system").content`); sys.Exists() {
		seed.WriteString(sys.Raw)
	}
	if users := gjson.GetBytes(messages, `#(role=="user")`); users.Exists() {
		// gjson 的 `#(...)` 在只有一个匹配时直接返回该元素（不是数组），
		// 多个匹配时才返回数组。两种形态都要兼容，否则 seed 会漏掉 user 消息，
		// 导致不同对话派生出同一个会话 id。
		if users.IsArray() {
			if arr := users.Array(); len(arr) > 0 {
				seed.WriteString(arr[0].Raw)
			}
		} else {
			seed.WriteString(users.Raw)
		}
	}
	if seed.Len() == 0 {
		// 没有 system/user（例如只有 assistant 的续写请求）：退回全量哈希，至少稳定
		seed.WriteString(string(messages))
	}
	return nsUUIDFromSeed(seed.String())
}

// ConversationIDForRequest 是转发层选会话 id 的统一入口。
//
// 顺序：客户端会话头 → messages 内容派生（「system + 第一条 user」）。
// 老实现用 ConversationIDFromJSON（全量 messages 哈希），每加一轮就变，
// 官方侧会把同一段对话当成 N 个会话；这里沿用 workbuddy 的口径，
// 对两个平台都更接近官方 CLI 行为。
func ConversationIDForRequest(h http.Header, messages []byte) string {
	if id := SessionIDFromHeader(h); id != "" {
		return id
	}
	return SessionIDFromMessages(messages)
}
