package proxy

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/icefairy/xuanji/internal/config"
	"github.com/icefairy/xuanji/internal/provider/vendor"
	"github.com/icefairy/xuanji/internal/router"
	"github.com/icefairy/xuanji/internal/store"
	"github.com/tidwall/gjson"
)

// 本文件锁定「官方网关必须跳过客户端语义适配类改写」这条约束。
//
// 背景（2026-10-19 定位）：WorkBuddy 对话请求稳定 400，根因是网关对厂商官方网关
// （/v2/chat/completions）做了二次协议转换——而官方 CLI 对自家网关明确跳过全部
// 兼容规则（prepareCompatibleModelRequest 的 skippedProductGateway 分支）。
// 典型错配：glm-5.3 的 reasoning_effort=max 被归一化成 xhigh，而上游枚举不含 xhigh；
// kimi-k2.6 被塞 thinking.type；max_tokens 被 clamp 到 209715。
//
// 这些测试用「桩 Pool 记录收到的 body」的方式，断言官方网关路径下 body 原样透传；
// 另有一条反例，确保非官方上游的既有改写行为没被误伤。

// echoPool 是 vendor.Pool 的最小桩：记录收到的 body，回一个非流式 JSON。
type echoPool struct {
	lastBody []byte
	calls    int
}

func (p *echoPool) Vendor() string { return "workbuddy" }

func (p *echoPool) Forward(_ context.Context, opts vendor.ForwardOptions) (*vendor.ForwardResult, error) {
	p.calls++
	p.lastBody = append([]byte(nil), opts.Body...)
	return &vendor.ForwardResult{
		Status:      http.StatusOK,
		ContentType: "application/json",
		Body:        []byte(`{"id":"x","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`),
		AccountID:   1,
		Attempts:    1,
	}, nil
}

func (p *echoPool) EnsureValidToken(context.Context, *store.VendorAccount) error { return nil }
func (p *echoPool) RefreshCredits(context.Context, *store.VendorAccount) (*vendor.Credits, error) {
	return &vendor.Credits{}, nil
}
func (p *echoPool) ClearCooldown(int64)           {}
func (p *echoPool) IsCoolingDown(int64) bool      { return false }
func (p *echoPool) CooldownUntil(int64) time.Time { return time.Time{} }

// newOfficialGatewayHandler 构造 vendor 可配的官方网关型上游（走账号池分支）。
func newOfficialGatewayHandler(t *testing.T, vendorName string) (*Handler, *echoPool) {
	t.Helper()
	cfg := &config.Config{
		Upstreams: []config.Upstream{{
			Name:     "wb",
			Type:     "openai",
			Vendor:   vendorName,
			BaseURL:  "http://127.0.0.1:1/v1", // 故意不可达：证明没走通用路径
			APIKey:   "sk-not-used",
			Priority: 10,
			Models:   []string{"glm-5.3", "kimi-k2.6", "deepseek-v4.1-flash"},
		}},
		Routing: config.Routing{
			DefaultStrategy: "primary_backup",
			Rules: []config.Rule{
				{Model: "glm-5.3", Upstreams: []string{"wb"}, Strategy: "primary_backup"},
				{Model: "kimi-k2.6", Upstreams: []string{"wb"}, Strategy: "primary_backup"},
				{Model: "deepseek-v4.1-flash", Upstreams: []string{"wb"}, Strategy: "primary_backup"},
			},
		},
	}
	h := New(cfg, router.New(cfg), nil)
	pool := &echoPool{}
	h.SetVendorPool(vendorName, pool)
	return h, pool
}

// TestOfficialGatewaySkipsThinkingNormalization 断言 reasoning_effort 原样透传。
//
// glm-5.3 命中网关的 "glm-x" profile，非官方网关时 max 会被改成 xhigh；
// 而 cli/product.json 里 glm-5.3 的 supportedEfforts 是 low|high|max（不含 xhigh），
// 改动后上游直接 400。官方网关必须原样保留 max。
func TestOfficialGatewaySkipsThinkingNormalization(t *testing.T) {
	h, pool := newOfficialGatewayHandler(t, "workbuddy")

	body := `{"model":"glm-5.3","messages":[{"role":"system","content":""},{"role":"user","content":"hi"}],"reasoning_effort":"max","stream":false}`
	rec := doChat(t, h, body)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	if pool.calls != 1 {
		t.Fatalf("pool.Forward 调用次数 = %d, want 1（应走账号池）", pool.calls)
	}
	if got := gjson.GetBytes(pool.lastBody, "reasoning_effort").String(); got != "max" {
		t.Errorf("reasoning_effort = %q, want max（官方网关不应归一化为 xhigh）", got)
	}
	if gjson.GetBytes(pool.lastBody, "thinking").Exists() {
		t.Errorf("官方网关 body 不应被注入 thinking 字段: %s", string(pool.lastBody))
	}
}

// TestOfficialGatewaySkipsThinkingSwitchForKimi 断言不会被塞 thinking:{type}。
//
// kimi-k2.6 命中 "kimi-k2" profile → applySwitchOnly 会删 reasoning_effort 并写
// thinking.type；官方该模型用的是 reasoning_effort，thinking 属未知字段。
func TestOfficialGatewaySkipsThinkingSwitchForKimi(t *testing.T) {
	h, pool := newOfficialGatewayHandler(t, "workbuddy")

	body := `{"model":"kimi-k2.6","messages":[{"role":"system","content":""},{"role":"user","content":"hi"}],"reasoning_effort":"medium","stream":false}`
	rec := doChat(t, h, body)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	if gjson.GetBytes(pool.lastBody, "thinking").Exists() {
		t.Errorf("官方网关 body 不应被注入 thinking 字段: %s", string(pool.lastBody))
	}
	if got := gjson.GetBytes(pool.lastBody, "reasoning_effort").String(); got != "medium" {
		t.Errorf("reasoning_effort = %q, want medium（应原样透传）", got)
	}
}

// TestOfficialGatewaySkipsMaxTokensClamp 断言 max_tokens 不被 clamp。
//
// 官方模型窗口可达 1M，max_tokens 填 900000 属合法；默认 cap=209715 不得生效。
func TestOfficialGatewaySkipsMaxTokensClamp(t *testing.T) {
	h, pool := newOfficialGatewayHandler(t, "workbuddy")

	body := `{"model":"glm-5.3","messages":[{"role":"user","content":"hi"}],"max_tokens":900000,"stream":false}`
	rec := doChat(t, h, body)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	if got := gjson.GetBytes(pool.lastBody, "max_tokens").Int(); got != 900000 {
		t.Errorf("max_tokens = %d, want 900000（官方网关不应 clamp）", got)
	}
}

// TestOfficialGatewaySkipsOrphanToolCleanup 断言孤儿 tool 消息原样透传。
//
// 清理会删掉 role=tool 的消息，但前一条 assistant.tool_calls 还在 →
// 触发「tool_calls 必须紧跟 tool 消息」校验 400。
func TestOfficialGatewaySkipsOrphanToolCleanup(t *testing.T) {
	h, pool := newOfficialGatewayHandler(t, "workbuddy")

	body := `{"model":"glm-5.3","messages":[` +
		`{"role":"system","content":""},` +
		`{"role":"user","content":"hi"},` +
		`{"role":"assistant","content":"","tool_calls":[{"id":"call_1","type":"function","function":{"name":"f","arguments":"{}"}}]},` +
		`{"role":"tool","content":"result"}` +
		`],"stream":false}`
	rec := doChat(t, h, body)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	msgs := gjson.GetBytes(pool.lastBody, "messages").Array()
	if len(msgs) != 4 {
		t.Fatalf("messages 条数 = %d, want 4（不应删除孤儿 tool 消息）: %s", len(msgs), string(pool.lastBody))
	}
}

// TestOfficialGatewaySkipsMultiSystemMerge 断言多 system 不被合并。
//
// 合并会把 content 数组压成纯文本并破坏原始结构；官方网关自己负责多 system。
func TestOfficialGatewaySkipsMultiSystemMerge(t *testing.T) {
	h, pool := newOfficialGatewayHandler(t, "workbuddy")

	body := `{"model":"glm-5.3","messages":[` +
		`{"role":"system","content":"a"},` +
		`{"role":"system","content":"b"},` +
		`{"role":"user","content":"hi"}` +
		`],"stream":false}`
	rec := doChat(t, h, body)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	msgs := gjson.GetBytes(pool.lastBody, "messages").Array()
	if len(msgs) != 3 {
		t.Fatalf("messages 条数 = %d, want 3（不应合并 system）: %s", len(msgs), string(pool.lastBody))
	}
}

// TestOfficialGatewayStillInjectsIncludeUsage 断言官方路径仍保留 include_usage。
// 官方 CLI 同样会带 stream_options.include_usage，属于「官方也会做的动作」。
func TestOfficialGatewayStillInjectsIncludeUsage(t *testing.T) {
	h, pool := newOfficialGatewayHandler(t, "workbuddy")

	body := `{"model":"glm-5.3","messages":[{"role":"user","content":"hi"}],"stream":true}`
	rec := doChat(t, h, body)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	if got := gjson.GetBytes(pool.lastBody, "stream_options.include_usage"); !got.Bool() {
		t.Errorf("stream_options.include_usage 应为 true: %s", string(pool.lastBody))
	}
}

// TestNonOfficialGatewayStillNormalizes 反例：普通第三方上游的既有改写行为不能回归。
func TestNonOfficialGatewayStillNormalizes(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		// glm-5.3 命中 glm-x profile：max → xhigh（历史行为）
		if got := gjson.GetBytes(data, "reasoning_effort").String(); got != "xhigh" {
			t.Errorf("reasoning_effort = %q, want xhigh（第三方上游仍应归一化）", got)
		}
		// max_tokens 900000 应被默认 cap 209715 截断
		if got := gjson.GetBytes(data, "max_tokens").Int(); got != 209715 {
			t.Errorf("max_tokens = %d, want 209715（第三方上游仍应 clamp）", got)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"u","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`))
	}))
	defer upstream.Close()

	cfg := &config.Config{
		Upstreams: []config.Upstream{{
			Name:     "third",
			BaseURL:  upstream.URL + "/v1",
			APIKey:   "sk-test",
			Priority: 10,
			Models:   []string{"glm-5.3"},
		}},
		Routing: config.Routing{
			DefaultStrategy: "primary_backup",
			Rules: []config.Rule{
				{Model: "glm-5.3", Upstreams: []string{"third"}, Strategy: "primary_backup"},
			},
		},
	}
	third := New(cfg, router.New(cfg), nil)

	body := `{"model":"glm-5.3","messages":[{"role":"user","content":"hi"}],"reasoning_effort":"max","max_tokens":900000,"stream":false}`
	rec := doChat(t, third, body)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
}
