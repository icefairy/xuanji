package qoder

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/icefairy/xuanji/internal/provider/vendor"
	"github.com/icefairy/xuanji/internal/store"
)

// 本文件实现 Qoder 的账号感知转发，把协议差异收敛在这里。
//
// 与 OpenAI 协议的差异：
//   - 端点是 /algo/api/v2/service/pro/sse/agent_chat_generation（带固定 query）
//   - 认证是 COSY 签名 + 22 个 Cosy-* 头，请求体是自定义编码
//   - 上游只支持流式；客户端要非流式时，本地聚合 SSE 信封 → chat.completion
//   - 请求体不是「客户端 body 直接透传」：需要重建 RemoteChatAsk 结构
//     （业务字段 + model_config + messages + tools + parameters）

// 默认参数。
const (
	// DefaultMaxTokens 是未指定 max_tokens 时的默认值。
	DefaultMaxTokens = 8192
)

// rawMessage 是转发层看到的一条消息（结构松散：content 可能是 string 或数组）。
type rawMessage struct {
	Role       string          `json:"role"`
	Content    json.RawMessage `json:"content,omitempty"`
	Name       string          `json:"name,omitempty"`
	ToolCalls  json.RawMessage `json:"tool_calls,omitempty"`
	ToolCallID string          `json:"tool_call_id,omitempty"`
}

// BuildUpstreamBody 把客户端（OpenAI 格式）请求体改写成 Qoder 的 RemoteChatAsk 结构。
//
// 客户端 body 是 OpenAI /v1/chat/completions 格式；上游要的是完全不同的信封，
// 因此这里做结构重建而非字段删改。sessionID / requestID 由调用方提供
// （requestID 必须全局唯一，重复会被上游拒为 code 103）。
func BuildUpstreamBody(clientBody []byte, model, sessionID, requestID string) ([]byte, error) {
	var in struct {
		Messages    []rawMessage     `json:"messages"`
		Tools       []map[string]any `json:"tools"`
		MaxTokens   *int             `json:"max_tokens"`
		Temperature *float64         `json:"temperature"`
		TopP        *float64         `json:"top_p"`
		Stop        json.RawMessage  `json:"stop"`
	}
	if err := json.Unmarshal(clientBody, &in); err != nil {
		return nil, fmt.Errorf("解析客户端请求体失败: %w", err)
	}

	// 上游从 messages[0] 读 system 提示词（顶层 system 字段同时需要），
	// 因此把 system 消息抽出来并前置回 messages。
	system := ""
	msgs := make([]rawMessage, 0, len(in.Messages)+1)
	for _, m := range in.Messages {
		if m.Role == "system" || m.Role == "developer" {
			if system == "" {
				system = rawText(m.Content)
			}
			continue
		}
		msgs = append(msgs, m)
	}
	if system != "" {
		msgs = append([]rawMessage{{Role: "system", Content: json.RawMessage(strconvQuote(system))}}, msgs...)
	}

	params := map[string]any{}
	maxTokens := DefaultMaxTokens
	if in.MaxTokens != nil && *in.MaxTokens > 0 {
		maxTokens = *in.MaxTokens
	}
	params["max_tokens"] = maxTokens
	// 只透传客户端显式给出的采样参数，避免用零值覆盖上游默认行为。
	if in.Temperature != nil {
		params["temperature"] = *in.Temperature
	}
	if in.TopP != nil {
		params["top_p"] = *in.TopP
	}
	if len(in.Stop) > 0 && string(in.Stop) != "null" {
		params["stop"] = json.RawMessage(in.Stop)
	}

	tools := in.Tools
	if tools == nil {
		tools = []map[string]any{}
	}

	body := map[string]any{
		"business":         businessInfo(msgs),
		"request_id":       requestID,
		"request_set_id":   requestID,
		"chat_record_id":   requestID,
		"session_id":       sessionID,
		"stream":           true, // 上游只支持流式；非流式由本地聚合
		"chat_task":        "FREE_INPUT",
		"chat_context":     map[string]any{},
		"is_reply":         true,
		"is_retry":         false,
		"source":           1,
		"version":          "3",
		"agent_id":         "agent_common",
		"task_id":          "common",
		"session_type":     "qodercli",
		"aliyun_user_type": "",
		"model_config":     ModelKeyToConfig(model),
		"custom_model":     nil,
		"system":           system,
		"messages":         msgs,
		"tools":            tools,
		"parameters":       params,
	}
	return json.Marshal(body)
}

// businessInfo 构造上游必需的 business 字段。
// 缺该字段时部分模型会以 `Execution failed: null` 直接失败。
func businessInfo(msgs []rawMessage) map[string]any {
	name := lastUserText(msgs)
	if len(name) > 10 {
		// 按 rune 截断，避免把多字节汉字切成半个字符。
		r := []rune(name)
		if len(r) > 10 {
			r = r[:10]
		}
		name = string(r)
	}
	return map[string]any{
		"product":  DefaultBusinessProduct,
		"version":  CosyVersion,
		"type":     DefaultBusinessType,
		"id":       newUUID(),
		"name":     name,
		"begin_at": time.Now().UnixMilli(),
		"stage":    "start",
	}
}

// lastUserText 取最后一条 user 消息的文本（用于 business.name）。
func lastUserText(msgs []rawMessage) string {
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role != "user" {
			continue
		}
		if t := rawText(msgs[i].Content); t != "" {
			return t
		}
	}
	return ""
}

// rawText 从 OpenAI 的 content 字段取纯文本（兼容 string 与 [{type,text}] 两种形态）。
func rawText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &parts); err == nil {
		var b strings.Builder
		for _, p := range parts {
			if p.Type == "text" && p.Text != "" {
				b.WriteString(p.Text)
			}
		}
		return b.String()
	}
	return ""
}

// strconvQuote 用 JSON 规则给字符串加引号（供构造 rawMessage 用）。
func strconvQuote(s string) string {
	b, err := json.Marshal(s)
	if err != nil {
		return `""`
	}
	return string(b)
}

// newUUID 生成随机 UUID（用于 business.id 等非签名用途）。
func newUUID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return formatUUID([16]byte{})
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return formatUUID(b)
}

// ---------------------------------------------------------------------------
// 上游请求
// ---------------------------------------------------------------------------

// buildInferHeaders 组装上游要求的完整请求头集合。
//
// 这 22 个头是「客户端指纹」，缺任一项都可能被上游拒绝；其中 Authorization
// 由 COSY 签名生成，必须基于**最终**的编码体计算。
func buildInferHeaders(cred *Credential, machineID, model, authorization, unixSeconds string) http.Header {
	h := make(http.Header, 22)
	h.Set("Accept", "text/event-stream")
	h.Set("Authorization", authorization)
	h.Set("Cache-Control", "no-cache")
	h.Set("Connection", "keep-alive")
	h.Set("Content-Type", "application/json")
	h.Set("Cosy-Business-Product", DefaultBusinessProduct)
	h.Set("Cosy-Business-Type", DefaultBusinessType)
	h.Set("Cosy-ClientType", DefaultClientType)
	h.Set("Cosy-Data-Policy", dataPolicy(cred))
	h.Set("Cosy-Date", unixSeconds)
	h.Set("Cosy-Key", cred.Key)
	h.Set("Cosy-MachineId", machineID)
	h.Set("Cosy-MachineToken", machineID)
	h.Set("Cosy-MachineType", "5")
	if cred.OrganizationID != "" {
		h.Set("Cosy-Organization-Id", cred.OrganizationID)
	}
	if len(cred.OrganizationTags) > 0 {
		h.Set("Cosy-Organization-Tags", strings.Join(cred.OrganizationTags, ","))
	}
	h.Set("Cosy-Scene", DefaultScene)
	h.Set("Cosy-User", cred.UID)
	h.Set("Cosy-Version", CosyVersion)
	h.Set("Login-Version", "v2")
	if model != "" {
		h.Set("X-Model-Key", model)
		h.Set("X-Model-Source", "system")
	}
	return h
}

// dataPolicy 返回 Cosy-Data-Policy 头的取值。
func dataPolicy(cred *Credential) string {
	if cred != nil && cred.DataPolicyAgreed {
		return "agree"
	}
	return "disagree"
}

// doInfer 执行一次上游推理请求，返回已就绪的响应（调用方负责 Close）。
// encodedBody 是编码后的请求体，参与签名。
func (c *Client) doInfer(ctx context.Context, cred *Credential, machineID, model string, encodedBody []byte) (*http.Response, error) {
	var entropy [16]byte
	if _, err := rand.Read(entropy[:]); err != nil {
		return nil, fmt.Errorf("读取随机数失败: %w", err)
	}
	requestID, err := requestIDFromEntropy(entropy[:])
	if err != nil {
		return nil, err
	}
	now := time.Now()
	unixSeconds := formatUnixSeconds(now)
	auth, err := BuildAuthorization(requestID, cred.EncryptUserInfo, cred.Key, c.version(), now.Unix(), encodedBody)
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.InferURL(), bytes.NewReader(encodedBody))
	if err != nil {
		return nil, err
	}
	req.Header = buildInferHeaders(cred, machineID, model, auth, unixSeconds)

	// Qoder 上游只支持流式（非流式由本地聚合 SSE 信封），故一律用无总时长限制的
	// client，避免 SSE 流被 Client.Timeout 截断（见 httpClientForStream 注释）。
	resp, err := c.httpClientForStream().Do(req)
	if err != nil {
		return nil, err
	}
	return resp, nil
}

// ---------------------------------------------------------------------------
// SSE 信封解析
// ---------------------------------------------------------------------------

// envelope 是上游 SSE 的外层信封。
// body 通常是「字符串化的 OpenAI chunk」，也可能是精确的 `[DONE]`。
type envelope struct {
	Headers         map[string][]string `json:"headers"`
	Body            string              `json:"body"`
	StatusCodeValue int                 `json:"statusCodeValue"`
	StatusCode      string              `json:"statusCode"`
}

// sseEvent 是解析出的一个 SSE 事件。
type sseEvent struct {
	Event string // event: 字段（如 finish）
	Data  string // data: 字段原文
}

// readSSE 逐事件解析上游 SSE 流。cb 返回 false 时停止读取。
//
// 上游终止由 `event:finish` 权威收尾；信封 body 里的 `[DONE]` 只是普通内容，
// 不能据此判定流结束（官方客户端行为如此）。
func readSSE(r io.Reader, cb func(sseEvent) bool) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64<<10), 4<<20)
	var ev sseEvent
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "event:"):
			ev.Event = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		case strings.HasPrefix(line, "data:"):
			data := strings.TrimPrefix(line, "data:")
			data = strings.TrimPrefix(data, " ")
			if ev.Data != "" {
				ev.Data += "\n" + data
			} else {
				ev.Data = data
			}
		case strings.TrimSpace(line) == "":
			// 空行 = 事件边界
			if ev.Data != "" || ev.Event != "" {
				if !cb(ev) {
					return nil
				}
			}
			ev = sseEvent{}
		}
	}
	// 流在无尾随空行时结束：把残留事件交出去，避免丢掉最后一个 chunk。
	if ev.Data != "" || ev.Event != "" {
		cb(ev)
	}
	return sc.Err()
}

// parseEnvelope 解析信封；非 JSON 行返回错误（由调用方决定是否忽略）。
func parseEnvelope(data string) (*envelope, error) {
	data = strings.TrimSpace(data)
	if data == "" || data == "[DONE]" {
		return nil, nil
	}
	var env envelope
	if err := json.Unmarshal([]byte(data), &env); err != nil {
		return nil, err
	}
	return &env, nil
}

// ---------------------------------------------------------------------------
// 非流式聚合
// ---------------------------------------------------------------------------

// aggregateResult 是本地聚合出的完整回复。
type aggregateResult struct {
	Content      strings.Builder
	Reasoning    strings.Builder
	ToolCalls    map[int]*toolCall
	ToolOrder    []int
	FinishReason string
	Usage        *vendor.Usage
}

// toolCall 是聚合中的工具调用。
type toolCall struct {
	ID        string
	Name      string
	Arguments strings.Builder
}

// aggregateSSE 把上游 SSE 信封流聚合成一条完整的 OpenAI 非流式响应。
func aggregateSSE(ctx context.Context, r io.Reader, model string) ([]byte, *vendor.Usage, error) {
	agg := &aggregateResult{ToolCalls: map[int]*toolCall{}}
	var innerErr error

	err := readSSE(r, func(ev sseEvent) bool {
		if ctx.Err() != nil {
			return false
		}
		if ev.Event == "finish" {
			return false // 权威终止
		}
		env, perr := parseEnvelope(ev.Data)
		if perr != nil || env == nil {
			return true // 忽略无法解析的行（含 body 内的 [DONE]）
		}
		if env.StatusCodeValue != 0 && env.StatusCodeValue != http.StatusOK {
			innerErr = upstreamError(env)
			return false
		}
		body := strings.TrimSpace(env.Body)
		if body == "" || body == "[DONE]" {
			return true
		}
		var chunk struct {
			Model   string `json:"model"`
			Choices []struct {
				Delta struct {
					Content          string          `json:"content"`
					ReasoningContent string          `json:"reasoning_content"`
					ToolCalls        json.RawMessage `json:"tool_calls"`
				} `json:"delta"`
				FinishReason string `json:"finish_reason"`
			} `json:"choices"`
			Usage json.RawMessage `json:"usage"`
		}
		if err := json.Unmarshal([]byte(body), &chunk); err != nil {
			return true
		}
		if len(chunk.Usage) > 0 {
			agg.Usage = parseUsage(chunk.Usage, agg.Usage)
		}
		for _, ch := range chunk.Choices {
			agg.Content.WriteString(ch.Delta.Content)
			agg.Reasoning.WriteString(ch.Delta.ReasoningContent)
			if len(ch.Delta.ToolCalls) > 0 {
				mergeToolCalls(agg, ch.Delta.ToolCalls)
			}
			if ch.FinishReason != "" {
				agg.FinishReason = ch.FinishReason
			}
		}
		return true
	})
	if err != nil && innerErr == nil {
		innerErr = err
	}
	if innerErr != nil {
		return nil, nil, innerErr
	}
	return agg.completion(model), agg.Usage, nil
}

// mergeToolCalls 合并流式增量式 tool_calls（按 index 归并 id/name/arguments）。
func mergeToolCalls(agg *aggregateResult, raw json.RawMessage) {
	var calls []struct {
		Index    int    `json:"index"`
		ID       string `json:"id"`
		Function struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		} `json:"function"`
	}
	if err := json.Unmarshal(raw, &calls); err != nil {
		return
	}
	for _, c := range calls {
		tc, ok := agg.ToolCalls[c.Index]
		if !ok {
			tc = &toolCall{}
			agg.ToolCalls[c.Index] = tc
			agg.ToolOrder = append(agg.ToolOrder, c.Index)
		}
		if c.ID != "" {
			tc.ID = c.ID
		}
		if c.Function.Name != "" {
			tc.Name = c.Function.Name
		}
		tc.Arguments.WriteString(c.Function.Arguments)
	}
}

// completion 把聚合结果组装成 OpenAI chat.completion 响应体。
func (a *aggregateResult) completion(model string) []byte {
	msg := map[string]any{"role": "assistant"}
	content := a.Content.String()
	// 上游把思考增量放在 reasoning_content；非流式下按 DeepSeek 风格字段回传，
	// 保持与璇玑其它上游一致（客户端可自行忽略）。
	if content == "" && a.Reasoning.Len() > 0 {
		content = a.Reasoning.String()
	}
	msg["content"] = content
	if a.Reasoning.Len() > 0 {
		msg["reasoning_content"] = a.Reasoning.String()
	}
	if len(a.ToolOrder) > 0 {
		calls := make([]map[string]any, 0, len(a.ToolOrder))
		for _, idx := range a.ToolOrder {
			tc := a.ToolCalls[idx]
			calls = append(calls, map[string]any{
				"id":   tc.ID,
				"type": "function",
				"function": map[string]any{
					"name":      tc.Name,
					"arguments": tc.Arguments.String(),
				},
			})
		}
		msg["tool_calls"] = calls
	}
	finish := a.FinishReason
	if finish == "" {
		if len(a.ToolOrder) > 0 {
			finish = "tool_calls"
		} else {
			finish = "stop"
		}
	}
	out := map[string]any{
		"id":      "chatcmpl-" + newUUID(),
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":   model,
		"choices": []map[string]any{{
			"index":         0,
			"message":       msg,
			"finish_reason": finish,
		}},
	}
	if a.Usage != nil {
		out["usage"] = a.Usage
	}
	b, err := json.Marshal(out)
	if err != nil {
		return []byte(`{"error":{"message":"聚合响应序列化失败","type":"server_error"}}`)
	}
	return b
}

// parseUsage 从上游 usage 对象解析 token 用量（保留先前已解析的值）。
func parseUsage(raw json.RawMessage, prev *vendor.Usage) *vendor.Usage {
	var u struct {
		PromptTokens     int64 `json:"prompt_tokens"`
		CompletionTokens int64 `json:"completion_tokens"`
		TotalTokens      int64 `json:"total_tokens"`
		PromptDetails    struct {
			CachedTokens int64 `json:"cached_tokens"`
		} `json:"prompt_tokens_details"`
	}
	if err := json.Unmarshal(raw, &u); err != nil {
		return prev
	}
	out := &vendor.Usage{
		PromptTokens:     u.PromptTokens,
		CompletionTokens: u.CompletionTokens,
		TotalTokens:      u.TotalTokens,
		CachedTokens:     u.PromptDetails.CachedTokens,
	}
	if out.TotalTokens == 0 {
		out.TotalTokens = out.PromptTokens + out.CompletionTokens
	}
	return out
}

// upstreamStatusError 是「上游在 SSE 信封里报告的非 200 状态」。
//
// 为什么要单独一个类型：Qoder 的上游 HTTP 状态常常是 200，真正的错误在信封的
// statusCodeValue 里（如未订阅模型返回 403 + pricingUrl）。若当成普通读取错误，
// 就会把「这个模型要付费」误判成「上游挂了」，于是冷却账号并拉黑整条上游
// —— 2026-09-18 实测踩过：请求一次付费模型后，连免费模型也调不动。
type upstreamStatusError struct {
	Status int
	Body   string
}

func (e *upstreamStatusError) Error() string {
	return fmt.Sprintf("qoder 上游错误（status=%d）: %s", e.Status, truncate(e.Body, 300))
}

// upstreamError 把非 200 信封转成 error（尽量透出上游原始信息，便于排查）。
func upstreamError(env *envelope) error {
	msg := strings.TrimSpace(env.Body)
	if msg == "" {
		msg = env.StatusCode
	}
	return &upstreamStatusError{Status: env.StatusCodeValue, Body: msg}
}

// ReformatStream 实现 vendor.StreamReformatter：拆掉上游 SSE 信封，
// 把内部 OpenAI chunk 重写为标准 OpenAI SSE 流（并以 data: [DONE] 收尾）。
//
// 为什么必须重写而不能像 CodeBuddy/Cline 那样逐行透传：那些厂商的 SSE 本身就是
// 裸 OpenAI chunk；Qoder 的每一帧外层还包了 {"headers","body","statusCodeValue"}，
// 直接透传会让下游客户端解析到完全不同的结构。
func (p *Pool) ReformatStream(w io.Writer, body io.Reader, model string) error {
	flusher, _ := w.(http.Flusher)
	flush := func() {
		if flusher != nil {
			flusher.Flush()
		}
	}
	var streamErr error
	err := readSSE(body, func(ev sseEvent) bool {
		if ev.Event == "finish" {
			return false // 权威终止
		}
		env, perr := parseEnvelope(ev.Data)
		if perr != nil || env == nil {
			return true // 忽略无法解析的行（含 body 内的 [DONE]）
		}
		if env.StatusCodeValue != 0 && env.StatusCodeValue != http.StatusOK {
			streamErr = upstreamError(env)
			writeSSE(w, errorChunk(streamErr), "")
			flush()
			return false
		}
		inner := strings.TrimSpace(env.Body)
		if inner != "" && inner != "[DONE]" {
			writeSSE(w, rewriteChunkModel(inner, model), "")
			flush()
		}
		return true
	})
	if err != nil {
		return err
	}
	if streamErr != nil {
		return streamErr
	}
	// 上游用 event:finish 收尾，不会给裸 [DONE]；这里补上，符合 OpenAI SSE 约定。
	writeSSE(w, "[DONE]", "")
	flush()
	return nil
}

// rewriteChunkModel 把上游 chunk 里的 model 字段改写为客户端请求的模型名。
// 上游常回自己的内部模型名（实测为 "auto"），直接透传会让客户端看到不认识的模型。
// 解析/改写失败时原样返回，绝不因为改个展示字段而丢掉内容。
func rewriteChunkModel(chunk, model string) string {
	if model == "" || chunk == "" {
		return chunk
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal([]byte(chunk), &obj); err != nil {
		return chunk
	}
	cur, ok := obj["model"]
	if !ok {
		return chunk
	}
	var name string
	if err := json.Unmarshal(cur, &name); err != nil || name == model {
		return chunk
	}
	encoded, err := json.Marshal(model)
	if err != nil {
		return chunk
	}
	obj["model"] = encoded
	out, err := json.Marshal(obj)
	if err != nil {
		return chunk
	}
	return string(out)
}

// writeSSE 写一帧 SSE。data 非空时写 data 行；event 非空时写 event 行。
func writeSSE(w io.Writer, data, event string) {
	if event != "" {
		fmt.Fprintf(w, "event: %s\n", event)
	}
	if data != "" {
		fmt.Fprintf(w, "data: %s\n", data)
	}
	fmt.Fprint(w, "\n")
}

// errorChunk 把错误包装成 OpenAI 风格的 SSE 错误帧（保持流式协议的收尾形状）。
func errorChunk(err error) string {
	b, _ := json.Marshal(map[string]any{
		"error": map[string]any{
			"message": err.Error(),
			"type":    "upstream_error",
			"code":    "qoder_upstream_error",
		},
	})
	return string(b)
}

// Forward 执行一次账号感知转发。
//
// 与 Cline/CodeBuddy 池不同，本池**只承载本机登录的那一个账号**，
// 因此没有换号重试：失败即失败，但会用冷却避免连续打不可用账号。
func (p *Pool) Forward(ctx context.Context, opts vendor.ForwardOptions) (*vendor.ForwardResult, error) {
	model := modelFromBody(opts.Body)
	if model == "" {
		model = "qfmodel"
	}
	convID := opts.ConversationID
	if convID == "" {
		convID = newUUID()
	}
	// 上游只支持流式；客户端要非流式时本地聚合。
	raw, err := BuildUpstreamBody(opts.Body, model, convID, newUUID())
	if err != nil {
		return nil, err
	}
	encoded := EncodeBody(raw)

	maxAttempts := opts.MaxAttempts
	if maxAttempts <= 0 {
		maxAttempts = DefaultMaxAccountAttempts
	}
	if opts.ForcedAccountID > 0 {
		maxAttempts = 1
	}

	tried := make(map[int64]bool, maxAttempts)
	var lastStatus int
	var lastBody []byte
	var lastErr error
	var lastAccountID int64
	var lastAccountName string

	for attempt := 0; attempt < maxAttempts; attempt++ {
		// 客户端已断连：不再换号，也不冷却账号（否则一次断连会把整池冷却掉）。
		if cerr := ctx.Err(); cerr != nil {
			return nil, cerr
		}

		var acct *store.VendorAccount
		if opts.ForcedAccountID > 0 {
			acct, err = p.store.GetVendorAccount(opts.ForcedAccountID)
			if err != nil {
				return nil, fmt.Errorf("指定账号不存在: %w", err)
			}
		} else {
			acct, err = p.PickAccount(tried)
			if err != nil {
				if attempt == 0 {
					return nil, err
				}
				break // 后续没有别的号了，返回最后一次结果
			}
		}
		tried[acct.ID] = true
		lastAccountID, lastAccountName = acct.ID, accountLabel(acct)

		// 令牌临期先刷新（失败则该号不可用，换下一个）。
		if err := p.EnsureValidToken(ctx, acct); err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			p.log.Warn("qoder 令牌不可用，换下一个账号", "account_id", acct.ID, "error", err)
			p.markCooldownFor(acct.ID, AuthErrorCooldown)
			lastErr = err
			continue
		}
		cred, machineID, err := p.credentialFor(acct)
		if err != nil {
			p.log.Warn("qoder 账号凭证不可用，换下一个账号", "account_id", acct.ID, "error", err)
			p.markCooldownFor(acct.ID, AuthErrorCooldown)
			lastErr = err
			continue
		}

		resp, err := p.client.doInfer(ctx, cred, machineID, model, encoded)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			p.log.Warn("qoder 上游连接失败，换下一个账号", "account_id", acct.ID, "error", err)
			p.markCooldownFor(acct.ID, DefaultCooldown)
			lastErr = err
			continue
		}

		// 非 200：先读 body（要据它区分付费墙与真实错误），再决定换号还是直接返回。
		if resp.StatusCode != http.StatusOK {
			b, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
			resp.Body.Close()

			if isRetryableStatus(resp.StatusCode, b) && attempt < maxAttempts-1 {
				lastStatus, lastBody = resp.StatusCode, b
				p.applyFailureCooldown(acct.ID, resp.StatusCode, string(b))
				p.log.Warn("qoder 上游可重试状态，换下一个账号",
					"account_id", acct.ID, "status", resp.StatusCode, "attempt", attempt+1)
				continue
			}

			// 不换号（付费墙 / 请求本身的问题）：原样交给上层。
			p.applyFailureCooldown(acct.ID, resp.StatusCode, string(b))
			return &vendor.ForwardResult{
				Status: resp.StatusCode, Body: b, Attempts: attempt + 1,
				AccountID: acct.ID, AccountName: accountLabel(acct),
				ContentType: resp.Header.Get("Content-Type"),
			}, nil
		}

		result := &vendor.ForwardResult{
			Status:      resp.StatusCode,
			AccountID:   acct.ID,
			AccountName: accountLabel(acct),
			Attempts:    attempt + 1,
			ContentType: resp.Header.Get("Content-Type"),
		}
		if opts.Stream {
			// 流式下错误也藏在信封里（HTTP 仍是 200）。先读首帧判定，
			// 否则「付费墙」会以 200+流内错误发给客户端，上层也无法据此换上游。
			//
			// 注意：readSSE 内部用 bufio.Scanner，它会一次性把数据读进自己的缓冲
			// （可达 64KB）从而把 br 抽干；必须用 TeeReader 留存读过的原始字节，
			// 再与剩余流拼回，否则整个流会被吞掉（客户端只收到 [DONE]）。
			var preRead bytes.Buffer
			br := bufio.NewReaderSize(resp.Body, 64<<10)
			var first sseEvent
			got := false
			_ = readSSE(io.TeeReader(br, &preRead), func(ev sseEvent) bool { first, got = ev, true; return false })
			// 完整流 = 已读出的原始字节 + 尚未读取的剩余部分（br 本身仍可继续读）。
			fullStream := func() io.Reader { return io.MultiReader(bytes.NewReader(preRead.Bytes()), br) }
			if got {
				if env, perr := parseEnvelope(first.Data); perr == nil && env != nil &&
					env.StatusCodeValue != 0 && env.StatusCodeValue != http.StatusOK {
					// 把「首帧 + 剩余」拼回成新流，交给上层作为错误响应（不进流式路径）。
					b, _ := io.ReadAll(io.LimitReader(fullStream(), 8192))
					se := upstreamError(env)
					p.applyFailureCooldown(acct.ID, env.StatusCodeValue, env.Body)
					if st, ok := asUpstreamStatusError(se); ok {
						return &vendor.ForwardResult{
							Status: st.Status, Body: b, Attempts: attempt + 1,
							AccountID: acct.ID, AccountName: accountLabel(acct),
							ContentType: "application/json",
						}, nil
					}
				}
			}
			// 正常流：把预读字节接回去，保证客户端拿到完整流。
			result.Stream = &prefixedReadCloser{Reader: fullStream(), closer: resp.Body}
			p.markAccountUsed(acct.ID)
			return result, nil
		}
		defer resp.Body.Close()
		body, usage, aerr := aggregateSSE(ctx, resp.Body, model)
		if aerr != nil {
			// 信封内的非 200 是**模型级**限制（如未订阅模型的 403 + pricingUrl）：
			// 账号正常，不冷却，也不该让上层把上游判成故障。
			if se, ok := asUpstreamStatusError(aerr); ok {
				p.applyFailureCooldown(acct.ID, se.Status, se.Body)
				return &vendor.ForwardResult{
					Status: se.Status, Body: []byte(se.Body), Attempts: attempt + 1,
					AccountID: acct.ID, AccountName: accountLabel(acct),
					ContentType: "application/json",
				}, nil
			}
			p.markCooldownFor(acct.ID, DefaultCooldown)
			return nil, aerr
		}
		result.Body, result.Usage = body, usage
		p.markAccountUsed(acct.ID)
		return result, nil
	}

	// 所有账号都试过了：透出最后一次的上游状态（让上层决定换上游或报错）。
	if lastStatus != 0 {
		return &vendor.ForwardResult{
			Status: lastStatus, Body: lastBody, Attempts: len(tried),
			AccountID: lastAccountID, AccountName: lastAccountName,
			ContentType: "application/json",
		}, nil
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("qoder 账号池无可用账号: %w", vendor.ErrNoAccounts)
	}
	return nil, lastErr
}

// isRetryableStatus 判断上游状态码是否应换号重试。
// 429/5xx 与 401/403（可能只是该号令牌失效）都可换号；其余 4xx 是请求本身的问题。
func isRetryableStatus(status int, body []byte) bool {
	switch {
	case status == http.StatusTooManyRequests, status >= 500:
		return true
	case status == http.StatusUnauthorized:
		return true
	case status == http.StatusForbidden:
		// ⚠️ 403 必须区分：付费墙（pricingUrl / code 112）是模型级限制，
		// 换号或换账号都没用（实测同账号的其它模型照常可用）；
		// 只有非付费墙的 403（真·权限问题）才值得换号一试。
		return !isPaymentWall(status, string(body))
	}
	return false
}

// markAccountFailure 在连接层失败时冷却账号。
func (p *Pool) markAccountFailure(id int64) { p.markCooldownFor(id, DefaultCooldown) }

// modelFromBody 从客户端 body 里取模型名（不做映射，映射由璇玑上游配置负责）。
func modelFromBody(body []byte) string {
	var v struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(body, &v); err != nil {
		return ""
	}
	return strings.TrimSpace(v.Model)
}

// asUpstreamStatusError 提取信封状态错误。
func asUpstreamStatusError(err error) (*upstreamStatusError, bool) {
	var target *upstreamStatusError
	if errors.As(err, &target) {
		return target, true
	}
	return nil, false
}

// prefixedReadCloser 把 bufio 预读过的流交回调用方（保证首帧不丢）。
type prefixedReadCloser struct {
	io.Reader
	closer io.Closer
}

func (p *prefixedReadCloser) Close() error {
	if p.closer != nil {
		return p.closer.Close()
	}
	return nil
}
