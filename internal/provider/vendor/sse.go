package vendor

import (
	"bufio"
	"bytes"
	"encoding/json"
	"strings"

	"github.com/tidwall/gjson"
)

// 本文件提供「OpenAI 风格 SSE 流 → 非流式 chat.completion」的聚合能力。
//
// 来源：原在 internal/provider/codebuddy 内，因 Cline 等厂商同样需要
// 「上游只给流式、而客户端要非流式」的聚合，故上提到共享契约包。
// 两个厂商的 SSE 格式都是 OpenAI 兼容（data: {...chat.completion.chunk}），
// 因此这份实现可直接复用，无需各自维护。

// AggregateSSEToCompletion 把厂商网关的 SSE 流聚合成一个 OpenAI 非流式
// chat.completion 响应（移植自 Node 版 aggregateSseToCompletion）。
//
// 覆盖：content 分片拼接、reasoning_content 拼接、tool_calls 按 index 合并
// （name/arguments 各自累加）、usage 取最后一个非空块。
func AggregateSSEToCompletion(sseText []byte) ([]byte, *Usage) {
	type toolAcc struct {
		ID        string
		Type      string
		Name      string
		Arguments string
	}
	toolCalls := map[int]*toolAcc{}

	var (
		id, model string
		created   int64
		finish    = "stop"
		usage     map[string]any
		content   strings.Builder
		reasoning strings.Builder
	)

	sc := bufio.NewScanner(bytes.NewReader(sseText))
	sc.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "" || data == "[DONE]" {
			continue
		}
		var chunk map[string]any
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			continue // 跳过畸形分片（与 Node 版一致，不因个别坏块整包失败）
		}
		if s, ok := chunk["id"].(string); ok && s != "" {
			id = s
		}
		if s, ok := chunk["model"].(string); ok && s != "" {
			model = s
		}
		if f, ok := chunk["created"].(float64); ok {
			created = int64(f)
		}
		if u, ok := chunk["usage"].(map[string]any); ok && len(u) > 0 {
			usage = u
		}
		choices, _ := chunk["choices"].([]any)
		if len(choices) == 0 {
			continue
		}
		choice, _ := choices[0].(map[string]any)
		if choice == nil {
			continue
		}
		if fr, ok := choice["finish_reason"].(string); ok && fr != "" {
			finish = fr
		}
		delta, _ := choice["delta"].(map[string]any)
		if delta == nil {
			continue
		}
		if s, ok := delta["content"].(string); ok {
			content.WriteString(s)
		}
		if s, ok := delta["reasoning_content"].(string); ok {
			reasoning.WriteString(s)
		}
		if tcs, ok := delta["tool_calls"].([]any); ok {
			for _, raw := range tcs {
				tc, _ := raw.(map[string]any)
				if tc == nil {
					continue
				}
				idx := 0
				if f, ok := tc["index"].(float64); ok {
					idx = int(f)
				}
				acc := toolCalls[idx]
				if acc == nil {
					acc = &toolAcc{Type: "function"}
					toolCalls[idx] = acc
				}
				if s, ok := tc["id"].(string); ok && s != "" {
					acc.ID = s
				}
				if s, ok := tc["type"].(string); ok && s != "" {
					acc.Type = s
				}
				if fn, ok := tc["function"].(map[string]any); ok {
					if s, ok := fn["name"].(string); ok {
						acc.Name += s
					}
					if s, ok := fn["arguments"].(string); ok {
						acc.Arguments += s
					}
				}
			}
		}
	}

	message := map[string]any{"role": "assistant", "content": content.String()}
	if reasoning.Len() > 0 {
		message["reasoning_content"] = reasoning.String()
	}
	if len(toolCalls) > 0 {
		idx := make([]int, 0, len(toolCalls))
		for k := range toolCalls {
			idx = append(idx, k)
		}
		SortInts(idx)
		list := make([]any, 0, len(idx))
		for _, i := range idx {
			tc := toolCalls[i]
			list = append(list, map[string]any{
				"id": tc.ID, "type": tc.Type,
				"function": map[string]any{"name": tc.Name, "arguments": tc.Arguments},
			})
		}
		message["tool_calls"] = list
	}

	out := map[string]any{
		"id":      id,
		"object":  "chat.completion",
		"created": created,
		"model":   model,
		"choices": []any{map[string]any{"index": 0, "message": message, "finish_reason": finish}},
	}
	var u *Usage
	if usage != nil {
		out["usage"] = usage
		u = ParseUsage(usage)
	}

	b, err := json.Marshal(out)
	if err != nil {
		return []byte(`{"error":{"message":"aggregate failed"}}`), nil
	}
	return b, u
}

func ParseUsage(u map[string]any) *Usage {
	get := func(k string) int64 {
		if f, ok := u[k].(float64); ok {
			return int64(f)
		}
		return 0
	}
	out := &Usage{
		PromptTokens:     get("prompt_tokens"),
		CompletionTokens: get("completion_tokens"),
		TotalTokens:      get("total_tokens"),
		CachedTokens:     get("prompt_cache_hit_tokens"),
	}
	if out.CachedTokens == 0 {
		// 兜底：prompt_tokens_details.cached_tokens
		if d, ok := u["prompt_tokens_details"].(map[string]any); ok {
			if f, ok := d["cached_tokens"].(float64); ok {
				out.CachedTokens = int64(f)
			}
		}
	}
	return out
}

func SortInts(a []int) {
	for i := 1; i < len(a); i++ {
		for j := i; j > 0 && a[j-1] > a[j]; j-- {
			a[j-1], a[j] = a[j], a[j-1]
		}
	}
}

// peekSSEFirstEvent 读 SSE 流的**首个实质事件**：
// 跳过注释/空行/event:/id:/retry: 行与「无实质内容」的 chunk
// （role 空 chunk、空 delta——ocapi 类反代会先发一个再发错误），
// 遇到顶层带 error 字段的 JSON 即报告错误事件；
// 遇到有内容/finish/usage 的事件即报告正常。
//
// 返回已读 payload、是否为错误事件、**已消费的原始字节**。
// 错误事件时 consumed 无需保留（连接将被丢弃）；
// 正常时必须把 consumed 回填流头（io.MultiReader(bytes.NewReader(consumed), br)），
// 否则窥探过的内容丢失（bufio 消费过的字节不会重现）。
func peekSSEFirstEvent(br *bufio.Reader) (payload string, isErr bool, consumed []byte) {
	var buf []byte
	for i := 0; i < 16; i++ { // 上限防御：最多窥探 16 个空事件
		line, rerr := br.ReadString('\n')
		buf = append(buf, line...)
		t := strings.TrimSpace(line)
		if t == "" || strings.HasPrefix(t, ":") ||
			strings.HasPrefix(t, "event:") || strings.HasPrefix(t, "id:") ||
			strings.HasPrefix(t, "retry:") {
			if rerr != nil {
				return "", false, buf
			}
			continue
		}
		if !strings.HasPrefix(t, "data:") {
			if rerr != nil {
				return "", false, buf
			}
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(t, "data:"))
		if payload == "[DONE]" {
			return payload, false, buf
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(payload), &obj); err != nil {
			if rerr != nil {
				return "", false, buf
			}
			continue
		}
		if _, has := obj["error"]; has {
			return payload, true, buf
		}
		if hasMeaningfulPayload(obj) {
			return payload, false, buf
		}
		// 无实质内容（role 空chunk 等）→ 继续窥探
		if rerr != nil {
			return "", false, buf
		}
	}
	return "", false, buf
}

// hasMeaningfulPayload 报告 SSE chunk 是否承载实质内容
// （非空 delta 内容/工具调用/finish_reason/usage）。
func hasMeaningfulPayload(obj map[string]any) bool {
	if _, ok := obj["usage"]; ok {
		return true
	}
	choices, _ := obj["choices"].([]any)
	for _, c := range choices {
		cm, _ := c.(map[string]any)
		if cm == nil {
			continue
		}
		if fr, _ := cm["finish_reason"].(string); fr != "" && fr != "null" {
			return true
		}
		delta, _ := cm["delta"].(map[string]any)
		if delta == nil {
			continue
		}
		if s, _ := delta["content"].(string); s != "" {
			return true
		}
		if s, _ := delta["reasoning_content"].(string); s != "" {
			return true
		}
		if s, _ := delta["reasoning"].(string); s != "" {
			return true
		}
		if tc, ok := delta["tool_calls"].([]any); ok && len(tc) > 0 {
			return true
		}
	}
	return false
}

// isFreeLimitPayload 判断 SSE error 事件是否为免费额度类限流
// （provider.free-limit / FreeUsageLimitError / Free usage limit）。
// 是则按 429 语义处理（冷却+切换），否则按 5xx 语义（fastfail+切换）。
func isFreeLimitPayload(payload string) bool {
	s := strings.ToLower(payload)
	return strings.Contains(s, "free-limit") ||
		strings.Contains(s, "free usage limit") ||
		strings.Contains(s, "freelimit") ||
		strings.Contains(s, "rate_limit")
}

// wrappedErrorContent 判断非流式 chat.completion 的 content 是否
// 本身就是错误文案（ocapi 类上游偶发的 200 包装错误形态）。
func wrappedErrorContent(data []byte) bool {
	c := gjson.GetBytes(data, "choices.0.message.content")
	if !c.Exists() {
		return false
	}
	return isFreeLimitPayload(c.String())
}

// isEmptyStopCompletion 报告「content 为空且 finish_reason=stop」的
// 空响应（ocapi 类反代在错误事件后聚合出的形态：无内容、无 tool_calls、
// 无 reasoning、finish=stop）。这类响应与 IsEmptyCompletion（length 截断）
// 互斥：本函数专门兜 stop 空内容，仅对 ocapi/opencode 类上游启用。
func isEmptyStopCompletion(data []byte) bool {
	c0 := gjson.GetBytes(data, "choices.0")
	if !c0.Exists() {
		return false
	}
	if c0.Get("finish_reason").String() != "stop" && c0.Get("finish_reason").String() != "" {
		return false
	}
	msg := c0.Get("message")
	if !msg.Exists() {
		return false
	}
	if msg.Get("content").String() != "" {
		return false
	}
	if msg.Get("tool_calls").Exists() {
		return false
	}
	if msg.Get("reasoning").String() != "" || msg.Get("reasoning_content").String() != "" {
		return false
	}
	return true
}
