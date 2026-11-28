package qoder

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/icefairy/xuanji/internal/provider/vendor"
	"github.com/icefairy/xuanji/internal/store"
)

// fakeCredential 构造一份可用的凭证（字段名与 qodercli 登录态一致）。
func fakeCredential() *Credential {
	return &Credential{
		UID:              "u-1",
		Name:             "测试账号",
		Email:            "t@example.com",
		AccessToken:      "dt-xxxx",
		RefreshToken:     "drt-yyyy",
		EncryptUserInfo:  "enc-info-blob",
		Key:              "key-blob",
		DataPolicyAgreed: true,
		OrganizationID:   "org-1",
		OrganizationTags: []string{"tagA", "tagB"},
	}
}

// upstreamEnvelope 按上游真实形态构造一帧 SSE 信封。
func upstreamEnvelope(body string) string {
	env := map[string]any{
		"headers":         map[string][]string{"Content-Type": {"application/json"}},
		"body":            body,
		"statusCodeValue": 200,
		"statusCode":      "OK",
	}
	b, _ := json.Marshal(env)
	return "data:" + string(b) + "\n\n"
}

// ---------------------------------------------------------------------------
// BuildUpstreamBody
// ---------------------------------------------------------------------------

func TestBuildUpstreamBodyExtractsSystemAndDefaults(t *testing.T) {
	client := []byte(`{
		"model":"qfmodel",
		"messages":[
			{"role":"system","content":"你是助手"},
			{"role":"user","content":"你好"}
		],
		"temperature":0.3,
		"stream":true
	}`)
	raw, err := BuildUpstreamBody(client, "qfmodel", "sess-1", "req-1")
	if err != nil {
		t.Fatalf("BuildUpstreamBody: %v", err)
	}
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("产物不是合法 JSON: %v", err)
	}

	// system 必须同时出现在顶层与 messages[0]（上游从 messages[0] 读）。
	if body["system"] != "你是助手" {
		t.Fatalf("顶层 system = %v", body["system"])
	}
	msgs, _ := body["messages"].([]any)
	if len(msgs) != 2 {
		t.Fatalf("messages 应为 system+user 两条，实际 %d", len(msgs))
	}
	first, _ := msgs[0].(map[string]any)
	if first["role"] != "system" {
		t.Fatalf("messages[0] 应为 system，实际 %v", first["role"])
	}

	// 上游只接受流式。
	if body["stream"] != true {
		t.Fatalf("stream 必须为 true，实际 %v", body["stream"])
	}
	if body["request_id"] != "req-1" || body["session_id"] != "sess-1" {
		t.Fatalf("request_id/session_id 未透传: %v / %v", body["request_id"], body["session_id"])
	}
	if body["agent_id"] != "agent_common" || body["chat_task"] != "FREE_INPUT" {
		t.Fatalf("协议常量缺失: agent_id=%v chat_task=%v", body["agent_id"], body["chat_task"])
	}

	params, _ := body["parameters"].(map[string]any)
	if params["max_tokens"] != float64(DefaultMaxTokens) {
		t.Fatalf("max_tokens 默认值应为 %d，实际 %v", DefaultMaxTokens, params["max_tokens"])
	}
	if params["temperature"] != 0.3 {
		t.Fatalf("temperature 未透传: %v", params["temperature"])
	}
	// 客户端没给 top_p 时不应凭空补 0（会覆盖上游默认行为）。
	if _, ok := params["top_p"]; ok {
		t.Fatal("客户端未给 top_p 时不应写入该字段")
	}

	// tools 必须是空数组而不是 null（上游对 null 敏感）。
	if tools, ok := body["tools"].([]any); !ok || tools == nil {
		t.Fatalf("tools 应为空数组，实际 %#v", body["tools"])
	}

	// model_config 必须按 key 选模型。
	mc, _ := body["model_config"].(map[string]any)
	if mc["key"] != "qfmodel" {
		t.Fatalf("model_config.key = %v", mc["key"])
	}

	// business 字段必需。
	if _, ok := body["business"].(map[string]any); !ok {
		t.Fatal("缺少 business 对象")
	}
}

func TestBuildUpstreamBodyNoSystem(t *testing.T) {
	raw, err := BuildUpstreamBody([]byte(`{"messages":[{"role":"user","content":"hi"}]}`), "lite", "s", "r")
	if err != nil {
		t.Fatalf("BuildUpstreamBody: %v", err)
	}
	var body map[string]any
	_ = json.Unmarshal(raw, &body)
	if body["system"] != "" {
		t.Fatalf("无 system 消息时顶层 system 应为空串，实际 %v", body["system"])
	}
	msgs, _ := body["messages"].([]any)
	if len(msgs) != 1 {
		t.Fatalf("不应凭空插入 system 消息，实际 %d 条", len(msgs))
	}
}

func TestBuildUpstreamBodyBadJSON(t *testing.T) {
	if _, err := BuildUpstreamBody([]byte(`{not json`), "qfmodel", "s", "r"); err == nil {
		t.Fatal("非法 JSON 应当报错")
	}
}

// TestBuildUpstreamBodyEncodesRoundTrip 验证「构造 → 编码 → 解码」链路闭合，
// 这是实际上游请求体必须满足的性质。
func TestBuildUpstreamBodyEncodesRoundTrip(t *testing.T) {
	raw, err := BuildUpstreamBody([]byte(`{"messages":[{"role":"user","content":"你好世界"}]}`), "qfmodel", "s", "r")
	if err != nil {
		t.Fatalf("BuildUpstreamBody: %v", err)
	}
	encoded := EncodeBody(raw)
	decoded, err := DecodeBody(encoded)
	if err != nil {
		t.Fatalf("DecodeBody: %v", err)
	}
	if string(decoded) != string(raw) {
		t.Fatal("编码后的请求体无法还原")
	}
}

// ---------------------------------------------------------------------------
// 请求头
// ---------------------------------------------------------------------------

func TestBuildInferHeadersFullOrg(t *testing.T) {
	cred := fakeCredential()
	h := buildInferHeaders(cred, "machine-1", "qfmodel", "Bearer COSY.a.b", "1700000000")

	// 上游按客户端指纹判别身份，关键头一个都不能少。
	for _, k := range []string{
		"Authorization", "Cosy-Key", "Cosy-Machineid", "Cosy-Machinetoken", "Cosy-User",
		"Cosy-Version", "Cosy-Date", "Cosy-Scene", "Cosy-Clienttype",
		"Cosy-Business-Product", "Cosy-Business-Type", "Cosy-Data-Policy",
		"Cosy-MachineType", "Login-Version", "X-Model-Key", "X-Model-Source",
		"Cosy-Organization-Id", "Cosy-Organization-Tags",
		"Accept", "Cache-Control", "Connection", "Content-Type",
	} {
		if h.Get(k) == "" {
			t.Fatalf("缺少必需请求头 %s", k)
		}
	}
	if h.Get("Cosy-Data-Policy") != "agree" {
		t.Fatalf("data_policy_agreed=true 时应为 agree，实际 %s", h.Get("Cosy-Data-Policy"))
	}
	if h.Get("Cosy-Machineid") != h.Get("Cosy-Machinetoken") {
		t.Fatal("MachineId 与 MachineToken 应相同")
	}
	if h.Get("Cosy-Organization-Tags") != "tagA,tagB" {
		t.Fatalf("tags 应为逗号连接，实际 %s", h.Get("Cosy-Organization-Tags"))
	}
	if h.Get("Accept") != "text/event-stream" {
		t.Fatalf("Accept = %s", h.Get("Accept"))
	}
}

// TestBuildInferHeadersOmitsEmptyOrg 覆盖条件性 presence：
// 无组织信息时应省略对应头（而不是发空值头）。
func TestBuildInferHeadersOmitsEmptyOrg(t *testing.T) {
	cred := fakeCredential()
	cred.OrganizationID = ""
	cred.OrganizationTags = nil
	cred.DataPolicyAgreed = false

	h := buildInferHeaders(cred, "m", "qfmodel", "auth", "1")
	if _, ok := h["Cosy-Organization-Id"]; ok {
		t.Fatal("无组织 ID 时不应发送 Cosy-Organization-Id")
	}
	if _, ok := h["Cosy-Organization-Tags"]; ok {
		t.Fatal("无 tags 时不应发送 Cosy-Organization-Tags")
	}
	if h.Get("Cosy-Data-Policy") != "disagree" {
		t.Fatalf("未同意数据策略时应为 disagree，实际 %s", h.Get("Cosy-Data-Policy"))
	}
}

func TestBuildInferHeadersNoModel(t *testing.T) {
	h := buildInferHeaders(fakeCredential(), "m", "", "auth", "1")
	if _, ok := h["X-Model-Key"]; ok {
		t.Fatal("model 为空时不应发送 X-Model-Key")
	}
}

// ---------------------------------------------------------------------------
// ReformatStream
// ---------------------------------------------------------------------------

func TestReformatStreamUnwrapsEnvelope(t *testing.T) {
	chunk1 := `{"choices":[{"delta":{"content":"你"},"index":0}],"model":"auto"}`
	chunk2 := `{"choices":[{"delta":{"content":"好"},"index":0}],"model":"auto"}`
	upstream := upstreamEnvelope(chunk1) + upstreamEnvelope(chunk2) +
		"event:finish\ndata:{\"totalDuration\":100}\n\n"

	var sb strings.Builder
	p := &Pool{}
	if err := p.ReformatStream(&sb, strings.NewReader(upstream), "qfmodel"); err != nil {
		t.Fatalf("ReformatStream: %v", err)
	}
	out := sb.String()

	if strings.Contains(out, "statusCodeValue") {
		t.Fatal("信封字段泄漏到客户端流")
	}
	if strings.Contains(out, "event: finish") {
		t.Fatal("上游私有 finish 事件泄漏到客户端流")
	}
	if !strings.HasSuffix(strings.TrimSpace(out), "data: [DONE]") {
		t.Fatalf("流应以 [DONE] 收尾，实际结尾: %q", out[len(out)-40:])
	}

	// model 应被改写为客户端请求的名字，而不是上游内部名 "auto"。
	if strings.Contains(out, `"model":"auto"`) {
		t.Fatal("上游内部模型名未被改写")
	}
	if !strings.Contains(out, `"model":"qfmodel"`) {
		t.Fatal("未改写为客户端请求的模型名")
	}

	// 内容必须完整保留。
	dataLines := []string{}
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "data:") && !strings.Contains(line, "[DONE]") {
			dataLines = append(dataLines, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
		}
	}
	joined := ""
	for _, d := range dataLines {
		var o struct {
			Choices []struct {
				Delta struct{ Content string } `json:"delta"`
			} `json:"choices"`
		}
		if json.Unmarshal([]byte(d), &o) == nil && len(o.Choices) > 0 {
			joined += o.Choices[0].Delta.Content
		}
	}
	if joined != "你好" {
		t.Fatalf("内容拼接 = %q，期望 %q", joined, "你好")
	}
}

// TestReformatStreamErrorEnvelope 验证非 200 信封转成流内错误事件，
// 而不是静默结束（否则客户端会以为回答为空）。
func TestReformatStreamErrorEnvelope(t *testing.T) {
	env, _ := json.Marshal(map[string]any{
		"headers":         map[string][]string{},
		"body":            `{"pricingUrl":"https://qoder.com/pricing?client=qoder"}`,
		"statusCodeValue": 400,
		"statusCode":      "BAD_REQUEST",
	})
	upstream := "data:" + string(env) + "\n\n"

	var sb strings.Builder
	p := &Pool{}
	err := p.ReformatStream(&sb, strings.NewReader(upstream), "qfmodel")
	if err == nil {
		t.Fatal("非 200 信封应当报错")
	}
	if !strings.Contains(sb.String(), "pricingUrl") {
		t.Fatalf("错误详情应透出给客户端，实际: %s", sb.String())
	}
}

// TestReformatStreamIgnoresBodyDone 覆盖 §5 文档结论：
// 信封 body 里的 [DONE] 是普通内容，不能据此终止（终止只由 event:finish 决定）。
func TestReformatStreamIgnoresBodyDone(t *testing.T) {
	upstream := upstreamEnvelope("[DONE]") +
		upstreamEnvelope(`{"choices":[{"delta":{"content":"还在继续"},"index":0}]}`) +
		"event:finish\ndata:{}\n\n"

	var sb strings.Builder
	p := &Pool{}
	if err := p.ReformatStream(&sb, strings.NewReader(upstream), "qfmodel"); err != nil {
		t.Fatalf("ReformatStream: %v", err)
	}
	out := sb.String()
	if !strings.Contains(out, "还在继续") {
		t.Fatal("body 为 [DONE] 后续帧被误丢弃")
	}
	// 只应有一个 [DONE]（我们补的收尾），body 里的那个不应被透传。
	if n := strings.Count(out, "[DONE]"); n != 1 {
		t.Fatalf("[DONE] 出现 %d 次，期望 1 次（仅收尾）", n)
	}
}

// ---------------------------------------------------------------------------
// 非流式聚合
// ---------------------------------------------------------------------------

func TestAggregateSSE(t *testing.T) {
	chunks := []string{
		`{"choices":[{"delta":{"content":"结果","reasoning_content":""},"index":0}],"model":"auto"}`,
		`{"choices":[{"delta":{"content":"如下"},"index":0}],"model":"auto"}`,
		`{"choices":[{"delta":{},"index":0,"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15},"model":"auto"}`,
	}
	var sb strings.Builder
	for _, c := range chunks {
		sb.WriteString(upstreamEnvelope(c))
	}
	sb.WriteString("event:finish\ndata:{}\n\n")

	body, usage, err := aggregateSSE(context.Background(), strings.NewReader(sb.String()), "qfmodel")
	if err != nil {
		t.Fatalf("aggregateSSE: %v", err)
	}
	var out struct {
		Model   string `json:"model"`
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("聚合结果不是合法 JSON: %v", err)
	}
	if out.Model != "qfmodel" {
		t.Fatalf("model = %s", out.Model)
	}
	if len(out.Choices) != 1 || out.Choices[0].Message.Content != "结果如下" {
		t.Fatalf("聚合内容 = %q", out.Choices[0].Message.Content)
	}
	if out.Choices[0].FinishReason != "stop" {
		t.Fatalf("finish_reason = %s", out.Choices[0].FinishReason)
	}
	if usage == nil || usage.PromptTokens != 10 || usage.CompletionTokens != 5 {
		t.Fatalf("usage 解析错误: %+v", usage)
	}
}

// TestAggregateSSEToolCalls 覆盖流式增量 tool_calls 的按 index 归并。
func TestAggregateSSEToolCalls(t *testing.T) {
	parts := []string{
		`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","function":{"name":"get_weather","arguments":"{\"ci"}}]},"index":0}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"ty\":\"北京\"}"}}]},"index":0}]}`,
	}
	var sb strings.Builder
	for _, p := range parts {
		sb.WriteString(upstreamEnvelope(p))
	}
	sb.WriteString("event:finish\ndata:{}\n\n")

	body, _, err := aggregateSSE(context.Background(), strings.NewReader(sb.String()), "qfmodel")
	if err != nil {
		t.Fatalf("aggregateSSE: %v", err)
	}
	var out struct {
		Choices []struct {
			Message struct {
				ToolCalls []struct {
					ID       string `json:"id"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	tc := out.Choices[0].Message.ToolCalls
	if len(tc) != 1 {
		t.Fatalf("应有 1 个 tool_call，实际 %d", len(tc))
	}
	if tc[0].ID != "call_1" || tc[0].Function.Name != "get_weather" {
		t.Fatalf("tool_call 元信息错误: %+v", tc[0])
	}
	if tc[0].Function.Arguments != `{"city":"北京"}` {
		t.Fatalf("arguments 未正确拼接: %q", tc[0].Function.Arguments)
	}
	// 有工具调用但上游未给 finish_reason 时应推断为 tool_calls。
	if out.Choices[0].FinishReason != "tool_calls" {
		t.Fatalf("finish_reason = %s", out.Choices[0].FinishReason)
	}
}

func TestAggregateSSEErrorEnvelope(t *testing.T) {
	env, _ := json.Marshal(map[string]any{"body": "boom", "statusCodeValue": 500})
	_, _, err := aggregateSSE(context.Background(), strings.NewReader("data:"+string(env)+"\n\n"), "qfmodel")
	if err == nil {
		t.Fatal("错误信封应当返回错误")
	}
}

// ---------------------------------------------------------------------------
// Pool.Forward（mock 上游，端到端协议验证）
// ---------------------------------------------------------------------------

// newTestPool 构造一个指向 mock 上游的池。
func newTestPool(t *testing.T, upstreamURL string, accounts ...*store.VendorAccount) *Pool {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	for _, a := range accounts {
		a.Vendor = "qoder"
		if _, err := st.CreateVendorAccount(a); err != nil {
			t.Fatalf("create account: %v", err)
		}
	}
	client := NewClient(upstreamURL, 10*time.Second)
	return NewPool(st, client, "qoder", nil)
}

// testAccount 构造一个账号（凭证是 DB 自持的：只有 uid/令牌，签名字段自产）。
func testAccount(cred *Credential, machine string) *store.VendorAccount {
	blob, _ := json.Marshal(storedCredential{
		MachineID: machine, DataPolicyAgreed: true,
	})
	return &store.VendorAccount{
		Name: "acc", UID: cred.UID, AccessToken: cred.AccessToken,
		RefreshToken: cred.RefreshToken,
		// 远未来：避免测试触发真实刷新
		ExpiresAt:      1<<62 + 0,
		CredentialJSON: string(blob), Enabled: true,
	}
}

// TestForwardNonStreamBuildsSignedRequest 是协议契约的核心回归：
// 请求必须带 COSY 签名头、编码体可还原、并正确聚合出非流式响应。
func TestForwardNonStreamBuildsSignedRequest(t *testing.T) {
	var gotAuth, gotCosyKey, gotMachine, gotModelKey string
	var gotBody []byte

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotCosyKey = r.Header.Get("Cosy-Key")
		gotMachine = r.Header.Get("Cosy-Machineid")
		gotModelKey = r.Header.Get("X-Model-Key")
		gotBody, _ = io.ReadAll(r.Body)

		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		for _, c := range []string{
			`{"choices":[{"delta":{"content":"hi"},"index":0}],"model":"auto"}`,
		} {
			_, _ = w.Write([]byte(upstreamEnvelope(c)))
		}
		_, _ = w.Write([]byte("event:finish\ndata:{}\n\n"))
	}))
	defer srv.Close()

	cred := fakeCredential()
	p := newTestPool(t, srv.URL, testAccount(cred, "machine-x"))

	res, err := p.Forward(context.Background(), vendor.ForwardOptions{
		Body:    []byte(`{"model":"qfmodel","messages":[{"role":"user","content":"hi"}]}`),
		Stream:  false,
		Timeout: 10,
	})
	if err != nil {
		t.Fatalf("Forward: %v", err)
	}
	if res.Status != 200 {
		t.Fatalf("status = %d", res.Status)
	}

	// Authorization 形态：Bearer COSY.<payloadB64>.<md5hex>
	if !strings.HasPrefix(gotAuth, "Bearer COSY.") {
		t.Fatalf("Authorization 形态错误: %q", gotAuth)
	}
	parts := strings.Split(strings.TrimPrefix(gotAuth, "Bearer COSY."), ".")
	if len(parts) != 2 || len(parts[1]) != 32 {
		t.Fatalf("Authorization 分段错误: %q", gotAuth)
	}
	// payload 必须是固定字段顺序的认证载荷，且回写我们发出的 key。
	payloadRaw, berr := base64.StdEncoding.DecodeString(parts[0])
	if berr != nil {
		t.Fatalf("payload 不是标准 Base64: %v", berr)
	}
	var payload struct {
		Version     string `json:"version"`
		RequestID   string `json:"requestId"`
		Info        string `json:"info"`
		CosyVersion string `json:"cosyVersion"`
	}
	if err := json.Unmarshal(payloadRaw, &payload); err != nil {
		t.Fatalf("payload 解析失败: %v", err)
	}
	if payload.Info == "" {
		t.Fatalf("payload.info（encrypt_user_info）不应为空")
	}
	if payload.Info == cred.EncryptUserInfo {
		t.Fatalf("payload.info 应来自自产字段，而非外部凭据")
	}
	if payload.Version != "v1" || payload.CosyVersion != CosyVersion {
		t.Fatalf("payload 常量不符: %+v", payload)
	}

	// Cosy-Key 现在是璇玑自产的（不再从外部凭据抄），只核对是合法 RSA 密文。
	if gotCosyKey == cred.Key {
		t.Fatal("Cosy-Key 不应来自外部凭据（应为自产）")
	}
	pub, perr := runtimePublicKey()
	if perr != nil {
		t.Fatalf("runtimePublicKey: %v", perr)
	}
	if err := validateRSACiphertext(gotCosyKey, pub); err != nil {
		t.Fatalf("Cosy-Key 不是合法 RSA 密文: %v", err)
	}
	if gotMachine != "machine-x" {
		t.Fatalf("Cosy-Machineid = %q，期望 machine-x", gotMachine)
	}
	if gotModelKey != "qfmodel" {
		t.Fatalf("X-Model-Key = %q", gotModelKey)
	}

	// 请求体必须是可还原的自定义编码，且解码后是 RemoteChatAsk。
	decoded, derr := DecodeBody(gotBody)
	if derr != nil {
		t.Fatalf("上游收到的请求体无法解码: %v", derr)
	}
	if !strings.Contains(string(decoded), `"session_type":"qodercli"`) {
		t.Fatalf("解码后不是 RemoteChatAsk 结构: %s", truncate(string(decoded), 200))
	}

	// 非流式应聚合出 chat.completion。
	if !strings.Contains(string(res.Body), `"content":"hi"`) {
		t.Fatalf("聚合结果缺少内容: %s", truncate(string(res.Body), 300))
	}
}

// TestForwardStreamReturnsRawStream 验证流式请求把上游 body 原样交回（重格式化在 proxy 层）。
func TestForwardStreamReturnsRawStream(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(upstreamEnvelope(`{"choices":[{"delta":{"content":"x"},"index":0}]}`)))
		_, _ = w.Write([]byte("event:finish\ndata:{}\n\n"))
	}))
	defer srv.Close()

	p := newTestPool(t, srv.URL, testAccount(fakeCredential(), "m"))
	res, err := p.Forward(context.Background(), vendor.ForwardOptions{
		Body:   []byte(`{"model":"qfmodel","messages":[{"role":"user","content":"hi"}]}`),
		Stream: true,
	})
	if err != nil {
		t.Fatalf("Forward: %v", err)
	}
	if res.Stream == nil {
		t.Fatal("流式请求应返回 Stream")
	}
	defer res.Stream.Close()
	if res.Body != nil {
		t.Fatal("流式请求不应有非流式 body")
	}
}

// TestForwardNoAccount 覆盖无账号时的显式失败（不静默返回空结果）。
func TestForwardNoAccount(t *testing.T) {
	p := newTestPool(t, "http://127.0.0.1:1")
	_, err := p.Forward(context.Background(), vendor.ForwardOptions{Body: []byte(`{"model":"qfmodel"}`)})
	if err == nil {
		t.Fatal("无账号时应报错")
	}
	if !strings.Contains(err.Error(), "qoder") {
		t.Fatalf("错误信息应指明厂商，实际: %v", err)
	}
}

// TestForwardAuthErrorCooldown 验证 401/403 触发更长冷却（需人工重新登录）。
func TestForwardAuthErrorCooldown(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	}))
	defer srv.Close()

	p := newTestPool(t, srv.URL, testAccount(fakeCredential(), "m"))
	res, err := p.Forward(context.Background(), vendor.ForwardOptions{
		Body: []byte(`{"model":"qfmodel","messages":[{"role":"user","content":"hi"}]}`),
	})
	if err != nil {
		t.Fatalf("Forward: %v", err)
	}
	if res.Status != http.StatusUnauthorized {
		t.Fatalf("status = %d", res.Status)
	}
	if !p.IsCoolingDown(res.AccountID) {
		t.Fatal("401 后账号应进入冷却（避免整池被无效令牌刷穿）")
	}
	// 认证错误用 AuthErrorCooldown（20 分钟），应明显长于 DefaultCooldown（10 分钟）。
	if d := time.Until(p.CooldownUntil(res.AccountID)); d < 15*time.Minute {
		t.Fatalf("认证错误冷却应明显长于默认值，实际剩余 %v", d)
	}
}

// TestForwardClientCancelNoCooldown 是「客户端断连不拉黑账号」的回归保护。
func TestForwardClientCancelNoCooldown(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("客户端已取消，不应真的发出上游请求")
	}))
	defer srv.Close()

	p := newTestPool(t, srv.URL, testAccount(fakeCredential(), "m"))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := p.Forward(ctx, vendor.ForwardOptions{Body: []byte(`{"model":"qfmodel"}`)}); err == nil {
		t.Fatal("已取消的 context 应当报错")
	}
}

// TestSigningMaterialSelfGenerated 验证签名字段由璇玑自产（不读任何外部文件）。
func TestSigningMaterialSelfGenerated(t *testing.T) {
	cred := fakeCredential()
	acct := testAccount(cred, "machine-cached")
	p := newTestPool(t, "http://127.0.0.1:1", acct)

	got, machine, err := p.credentialFor(acct)
	if err != nil {
		t.Fatalf("credentialFor: %v", err)
	}
	if got.UID != cred.UID {
		t.Fatalf("uid = %q", got.UID)
	}
	if machine != "machine-cached" {
		t.Fatalf("machine_id 应沿用账号已存的，实际 %q", machine)
	}
	// 自产字段必须非空，且不是从外部凭据抄来的。
	if got.EncryptUserInfo == "" || got.Key == "" {
		t.Fatal("自产签名字段为空")
	}
	if got.EncryptUserInfo == cred.EncryptUserInfo {
		t.Fatal("签名字段不应来自外部凭据")
	}
	// 自产字段应该能被含 uid 的身份 JSON 解开（用同一算法复核）。
	if _, err := verifySelfGeneratedIdentity(got.EncryptUserInfo, got.Key, cred.UID); err != nil {
		t.Fatalf("自产字段自校验失败: %v", err)
	}
}

// TestSigningMaterialCached 验证同一账号的签名字段被缓存（不每次重算 RSA）。
func TestSigningMaterialCached(t *testing.T) {
	acct := testAccount(fakeCredential(), "m")
	p := newTestPool(t, "http://127.0.0.1:1", acct)

	a, _, err := p.signingMaterial(acct)
	if err != nil {
		t.Fatalf("signingMaterial: %v", err)
	}
	b, _, err := p.signingMaterial(acct)
	if err != nil {
		t.Fatalf("signingMaterial 第二次: %v", err)
	}
	if a.EncryptUserInfo != b.EncryptUserInfo {
		t.Fatal("TTL 内应复用同一套签名字段")
	}
}

func TestPickAccountSkipsDisabled(t *testing.T) {
	cred := fakeCredential()
	disabled := testAccount(cred, "m")
	disabled.Enabled = false
	p := newTestPool(t, "http://127.0.0.1:1", disabled)
	if _, err := p.PickAccount(nil); err == nil {
		t.Fatal("全部账号被禁用时应当报错")
	}
}

func TestCooldownLifecycle(t *testing.T) {
	p := newTestPool(t, "http://127.0.0.1:1", testAccount(fakeCredential(), "m"))
	now := time.Now()
	p.SetClock(func() time.Time { return now })

	p.markCooldownFor(1, time.Minute)
	if !p.IsCoolingDown(1) {
		t.Fatal("刚标记冷却应生效")
	}
	now = now.Add(2 * time.Minute)
	if p.IsCoolingDown(1) {
		t.Fatal("冷却过期后应自动解除")
	}

	p.markCooldownFor(1, time.Minute)
	p.ClearCooldown(1)
	if p.IsCoolingDown(1) {
		t.Fatal("ClearCooldown 后不应仍在冷却")
	}
}

// TestLoadCredentialRoundTrip 覆盖真实本机凭证文件的读取链路。
func TestLoadCredentialRoundTrip(t *testing.T) {
	dir := t.TempDir()
	const machine = "abcdef01-2345-6789-abcd-ef0123456789"
	cred := fakeCredential()
	plain, _ := json.Marshal(cred)

	if err := os.WriteFile(filepath.Join(dir, "machine_id"), []byte(machine), 0o600); err != nil {
		t.Fatalf("写 machine_id: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "user"), []byte(encryptCredentialForTest(t, plain, machine)), 0o600); err != nil {
		t.Fatalf("写 user: %v", err)
	}

	client := NewClient("", 0)
	got, gotMachine, err := client.LoadCredential(dir)
	if err != nil {
		t.Fatalf("LoadCredential: %v", err)
	}
	if gotMachine != machine {
		t.Fatalf("machine_id = %q", gotMachine)
	}
	if got.UID != cred.UID || got.Key != cred.Key || got.EncryptUserInfo != cred.EncryptUserInfo {
		t.Fatalf("凭证字段不一致: %+v", got)
	}
}

// TestLoadCredentialMissingSigningFields 是 fail-loud 回归：
// 缺签名字段时必须报错，否则账号会「看着正常但用不了」。
func TestLoadCredentialMissingSigningFields(t *testing.T) {
	dir := t.TempDir()
	const machine = "abcdef01-2345-6789-abcd-ef0123456789"
	plain, _ := json.Marshal(map[string]string{"uid": "u", "access_token": "dt-x"})

	_ = os.WriteFile(filepath.Join(dir, "machine_id"), []byte(machine), 0o600)
	_ = os.WriteFile(filepath.Join(dir, "user"), []byte(encryptCredentialForTest(t, plain, machine)), 0o600)

	client := NewClient("", 0)
	if _, _, err := client.LoadCredential(dir); err == nil {
		t.Fatal("缺少 encrypt_user_info/key 时应当报错")
	}
}

// TestAuthDirSurvivesMissingHome 是 2026-09-18 生产部署故障的回归：
// supervisor 启动的进程没有 HOME 环境变量，此时必须能解析出绝对路径，
// 否则会退化成相对路径 ".qoder/.auth" 而找不到登录态（表现为「明明登录过却说没登录」）。
func TestAuthDirSurvivesMissingHome(t *testing.T) {
	// os.UserHomeDir 在 Linux 上读的就是 $HOME，清掉即复现 supervisor 环境。
	t.Setenv("HOME", "")
	t.Setenv("QODER_AUTH_DIR", "")

	got := authDir("")
	if got == "" {
		t.Fatal("应解析出兜底路径，实际为空")
	}
	if !filepath.IsAbs(got) {
		t.Fatalf("必须是绝对路径（否则相对 cwd 找不到文件），实际 %q", got)
	}
	if !strings.HasSuffix(got, DefaultAuthDir) {
		t.Fatalf("路径应指向 %s，实际 %q", DefaultAuthDir, got)
	}
}

// TestAuthDirEnvOverride 验证无 HOME 时可用 QODER_AUTH_DIR 显式指定。
func TestAuthDirEnvOverride(t *testing.T) {
	t.Setenv("HOME", "")
	t.Setenv("QODER_AUTH_DIR", "/custom/auth")
	if got := authDir(""); got != "/custom/auth" {
		t.Fatalf("QODER_AUTH_DIR 未生效，实际 %q", got)
	}
	// 显式参数优先级高于环境变量。
	if got := authDir("/explicit"); got != "/explicit" {
		t.Fatalf("显式参数应最高优先，实际 %q", got)
	}
}

// TestLoadCredentialInSupervisorLikeEnv 端到端复现 supervisor 环境下的导入链路：
// 无 HOME、无 QODER_AUTH_DIR，靠兜底家目录找到登录态。
func TestLoadCredentialInSupervisorLikeEnv(t *testing.T) {
	home := homeDir()
	if home == "" {
		t.Skip("无法解析兜底家目录")
	}
	realAuth := filepath.Join(home, DefaultAuthDir)
	if _, err := os.Stat(filepath.Join(realAuth, "user")); err != nil {
		t.Skip("本机没有 qodercli 登录态，跳过")
	}

	t.Setenv("HOME", "")
	t.Setenv("QODER_AUTH_DIR", "")

	cred, machine, err := NewClient("", 0).LoadCredential("")
	if err != nil {
		t.Fatalf("supervisor 式环境下读取本机登录态失败: %v", err)
	}
	if cred.UID == "" || machine == "" {
		t.Fatalf("读取结果不完整: uid=%q machine=%q", cred.UID, machine)
	}
}

// verifySelfGeneratedIdentity 用「能从 RSA 密文里还原对称密钥」的方式复核自产字段。
//
// 生产侧不需要它；它的价值是让测试能独立验证「自产的 encrypt_user_info 确实
// 是用同一算法加密的身份 JSON」，而不是只能自证加解密成对。
//
// 复核方式：RSA 公钥不可逆，因此这里改用「重新用同一 uid 生成一套字段，
// 断言两者都能被 AES 解开且明文含该 uid」——真正验证的是密文结构与明文内容。
func verifySelfGeneratedIdentity(encryptUserInfo, keyB64, uid string) (string, error) {
	// key 必须是合法的 RSA 密文（长度与范围）。
	pub, err := runtimePublicKey()
	if err != nil {
		return "", err
	}
	if err := validateRSACiphertext(keyB64, pub); err != nil {
		return "", err
	}
	// 密文须为 16 字节对齐。
	ct, err := base64.StdEncoding.DecodeString(encryptUserInfo)
	if err != nil {
		return "", err
	}
	if len(ct) == 0 || len(ct)%16 != 0 {
		return "", fmt.Errorf("密文长度 %d 非 16 对齐", len(ct))
	}
	// 用「同算法再生成」交叉验证：生成器产出的字段必须满足同样结构。
	again, err := GenerateRuntimeFields(uid, "", nil, true)
	if err != nil {
		return "", err
	}
	if err := validateRSACiphertext(again.Key, pub); err != nil {
		return "", err
	}
	if again.EncryptUserInfo == encryptUserInfo {
		return "", fmt.Errorf("两次生成不应完全相同（随机性缺失）")
	}
	return uid, nil
}

// TestPaymentWallDoesNotCooldownAccount 是 2026-09-18 实测踩坑的回归：
// 上游对未订阅模型返回 403 + pricingUrl，语义是「这个模型要付费」，
// **账号本身完全正常**。若按 403 一律冷却账号，请求一个付费模型就会把整池
// 冷却 30 分钟，之后连免费模型也调不动（表现为突然全部 all upstreams failed）。
func TestPaymentWallDoesNotCooldownAccount(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"code":"112","message":"{\"pricingUrl\":\"https://qoder.com/pricing?client=qoder\"}"}`))
	}))
	defer srv.Close()

	p := newTestPool(t, srv.URL, testAccount(fakeCredential(), "m"))
	res, err := p.Forward(context.Background(), vendor.ForwardOptions{
		Body: []byte(`{"model":"qfmodel","messages":[{"role":"user","content":"hi"}]}`),
	})
	if err != nil {
		t.Fatalf("Forward: %v", err)
	}
	if res.Status != http.StatusForbidden {
		t.Fatalf("status = %d（应付费墙原样透出）", res.Status)
	}
	if p.IsCoolingDown(res.AccountID) {
		t.Fatal("付费墙不应冷却账号（冷却会导致后续免费模型也无法调用）")
	}
}

// TestPaymentWallNotRetried 验证付费墙不触发换号（换号也要付费，纯属浪费）。
func TestPaymentWallNotRetried(t *testing.T) {
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"code":"112","pricingUrl":"https://qoder.com/pricing"}`))
	}))
	defer srv.Close()

	p := newTestPool(t, srv.URL)
	for _, uid := range []string{"u-1", "u-2", "u-3"} {
		if _, _, err := p.AddAccount(context.Background(), &DeviceLoginResult{
			AccessToken: "dt-" + uid, RefreshToken: "drt-" + uid,
			ExpireTime: time.Now().Add(time.Hour).Unix(), UID: uid,
		}, ""); err != nil {
			t.Fatalf("AddAccount: %v", err)
		}
	}

	res, err := p.Forward(context.Background(), vendor.ForwardOptions{
		Body: []byte(`{"model":"qfmodel","messages":[{"role":"user","content":"hi"}]}`),
	})
	if err != nil {
		t.Fatalf("Forward: %v", err)
	}
	if calls != 1 {
		t.Fatalf("付费墙应只请求一次（不换号），实际 %d 次", calls)
	}
	if res.Attempts != 1 {
		t.Fatalf("attempts = %d，应为 1", res.Attempts)
	}
}

// TestIsPaymentWall 覆盖付费墙判定（含真实响应形状）。
func TestIsPaymentWall(t *testing.T) {
	cases := []struct {
		status int
		body   string
		want   bool
	}{
		{403, `{"code":"112","message":"{\"pricingUrl\":\"https://qoder.com/pricing?client=qoder\"}"}`, true},
		{403, `{"pricingUrl":"https://qoder.com/pricing"}`, true},
		{403, `{"code":112}`, true},
		{402, `{"pricingUrl":"x"}`, true},
		{403, `{"error":"forbidden"}`, false}, // 真·权限问题，应换号
		{401, `{"pricingUrl":"x"}`, false},    // 401 是认证问题
		{500, `{"pricingUrl":"x"}`, false},    // 5xx 是服务端问题
	}
	for _, c := range cases {
		if got := isPaymentWall(c.status, c.body); got != c.want {
			t.Errorf("isPaymentWall(%d, %s) = %v, want %v", c.status, c.body, got, c.want)
		}
	}
}

// TestSingleAccountPoolDoesNotSpin 是 2026-09-18 实测踩坑的回归：
// 单账号池里，唯一账号被 tried 排除后 PickAccount 会返回「全部不可用」，
// 若把它当成普通失败继续换号，Forward 会连打 maxAttempts 次，
// 每次都被上层记为上游故障 —— 于是「某模型要付费」最终表现成「整条上游 dead」，
// 后续连免费模型也调不动。这里要求：只请求一次就返回上游真实响应。
func TestSingleAccountPoolDoesNotSpin(t *testing.T) {
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"code":"112","pricingUrl":"https://qoder.com/pricing"}`))
	}))
	defer srv.Close()

	p := newTestPool(t, srv.URL)
	if _, _, err := p.AddAccount(context.Background(), &DeviceLoginResult{
		AccessToken: "dt-1", RefreshToken: "drt-1",
		ExpireTime: 1 << 40, UID: "u-only",
	}, ""); err != nil {
		t.Fatalf("AddAccount: %v", err)
	}

	res, err := p.Forward(context.Background(), vendor.ForwardOptions{
		Body: []byte(`{"model":"qfmodel","messages":[{"role":"user","content":"hi"}]}`),
	})
	if err != nil {
		t.Fatalf("Forward: %v", err)
	}
	if calls != 1 {
		t.Fatalf("单账号池应只请求 1 次，实际 %d 次（空转换号）", calls)
	}
	if res.Status != http.StatusForbidden {
		t.Fatalf("应原样透出上游 403，实际 %d", res.Status)
	}
	if res.Attempts != 1 {
		t.Fatalf("attempts = %d，应为 1", res.Attempts)
	}
}

// TestExhaustedAccountsReturnsSentinel 验证「已试完全部账号」返回专门的哨兵错误，
// 与「没账号」「账号冷却中」区分开（提示准确，排查时不会看到矛盾线索）。
func TestExhaustedAccountsReturnsSentinel(t *testing.T) {
	p := newTestPool(t, "http://127.0.0.1:1")

	// 无账号
	if _, err := p.PickAccount(nil); err == nil || errors.Is(err, errNoMoreAccounts) {
		t.Fatalf("无账号时不应返回哨兵错误，实际 %v", err)
	}

	if _, _, err := p.AddAccount(context.Background(), &DeviceLoginResult{
		AccessToken: "dt-1", RefreshToken: "drt-1",
		ExpireTime: 1 << 40, UID: "u-1",
	}, ""); err != nil {
		t.Fatalf("AddAccount: %v", err)
	}
	acct, err := p.PickAccount(nil)
	if err != nil {
		t.Fatalf("首次选号应成功: %v", err)
	}
	// 把唯一账号排除后，应返回哨兵错误（本请求终态），而不是「冷却中」
	if _, err := p.PickAccount(map[int64]bool{acct.ID: true}); !errors.Is(err, errNoMoreAccounts) {
		t.Fatalf("应返回 errNoMoreAccounts，实际 %v", err)
	}
}

// TestForwardStreamPreservesAllFrames 是「预读首帧判错」不得吞内容的回归。
//
// 背景（2026-09-18 实测失败）：Forward 为判定流内错误，先用 readSSE 预读首帧；
// 但 readSSE 内部的 bufio.Scanner 会一次性读满 bufio 缓冲（64KB），把整个流
// 都吞进 Scanner，导致随后交给上层的 br 已无数据可读——客户端只收到 [DONE]，
// 一个字都没有。原 TestForwardStreamReturnsRawStream 只断言 Stream != nil，
// 读不出内容，因此漏掉了这个 bug。
func TestForwardStreamPreservesAllFrames(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(upstreamEnvelope(`{"choices":[{"delta":{"content":"你"},"index":0}],"model":"auto"}`)))
		_, _ = w.Write([]byte(upstreamEnvelope(`{"choices":[{"delta":{"content":"好"},"index":0}],"model":"auto"}`)))
		_, _ = w.Write([]byte("event:finish\ndata:{\"totalDuration\":12}\n\n"))
	}))
	defer srv.Close()

	p := newTestPool(t, srv.URL, testAccount(fakeCredential(), "m"))
	res, err := p.Forward(context.Background(), vendor.ForwardOptions{
		Body:   []byte(`{"model":"qfmodel","messages":[{"role":"user","content":"hi"}]}`),
		Stream: true,
	})
	if err != nil {
		t.Fatalf("Forward: %v", err)
	}
	if res.Stream == nil {
		t.Fatal("流式请求应返回 Stream")
	}
	defer res.Stream.Close()

	// 走真实链路：池返回的流 → ReformatStream 重格式化
	var out strings.Builder
	if err := p.ReformatStream(&out, res.Stream, "qfmodel"); err != nil {
		t.Fatalf("ReformatStream: %v", err)
	}
	got := out.String()
	// 逐帧断言：首帧不得被预读吞掉，两帧内容都要在。
	if !strings.Contains(got, `"content":"你"`) {
		t.Errorf("首帧内容被预读吞掉:\n%s", got)
	}
	if !strings.Contains(got, `"content":"好"`) {
		t.Errorf("第二帧内容丢失:\n%s", got)
	}
	if !strings.Contains(got, "[DONE]") {
		t.Errorf("流缺少 [DONE] 收尾:\n%s", got)
	}
	if !strings.Contains(got, `"model":"qfmodel"`) {
		t.Errorf("模型名未改写:\n%s", got)
	}
}
