package codebuddy

import (
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/icefairy/xuanji/internal/store"
)

// 本文件覆盖 2026-11-09 从 workbuddy 包合并进来的三项能力：
//   - 平台端点自动选择（endpointFor / PlatformOfDomain）
//   - 400「原始 body」自愈
//   - ProbeAccount 真实对话探测

// TestPlatformOfDomain 平台归类与端点选择。
//
// 这是合并 workbuddy 池的核心依据：国内版/国际版是两套独立部署，
// token 平台绑定，端点必须跟**账号 domain** 走（而不是跟网关配置走）。
func TestPlatformOfDomain(t *testing.T) {
	cases := []struct {
		domain string
		want   string
		ep     string
	}{
		{"www.codebuddy.cn", PlatformChina, ChinaEndpoint},
		{"copilot.tencent.com", PlatformChina, ChinaEndpoint},
		{"staging-copilot.tencent.com", PlatformChina, ChinaEndpoint},
		{"copilot.qq.com", PlatformChina, ChinaEndpoint},
		{"https://copilot.tencent.com/x", PlatformChina, ChinaEndpoint},
		{"www.codebuddy.ai", PlatformInternational, InternationalEndpoint},
		{"www.workbuddy.ai", PlatformInternational, InternationalEndpoint},
		{"staging-codebuddy.tencent.com", PlatformChina, ChinaEndpoint},
		{"", "", ""},
		{"example.com", "", ""},
	}
	for _, c := range cases {
		if got := PlatformOfDomain(c.domain); got != c.want {
			t.Errorf("PlatformOfDomain(%q) = %q, want %q", c.domain, got, c.want)
		}
		if got := EndpointForDomain(c.domain); got != c.ep {
			t.Errorf("EndpointForDomain(%q) = %q, want %q", c.domain, got, c.ep)
		}
	}
}

// TestEndpointForFollowsAccountDomain 账号 domain 决定请求落点。
func TestEndpointForFollowsAccountDomain(t *testing.T) {
	// 空 Endpoint = 官方默认：按 domain 选平台端点
	c := NewClient("", 5*time.Second)
	if got := c.endpointFor("www.codebuddy.ai"); got != InternationalEndpoint {
		t.Errorf("国际版账号应打 %s, got %s", InternationalEndpoint, got)
	}
	if got := c.endpointFor("copilot.tencent.com"); got != ChinaEndpoint {
		t.Errorf("国内版账号应打 %s, got %s", ChinaEndpoint, got)
	}
	// 未知 domain 回落到 Client.Endpoint（默认国内）
	if got := c.endpointFor("whatever.example"); got != ChinaEndpoint {
		t.Errorf("未知 domain 应回落默认端点, got %s", got)
	}

	// 显式配置官方端点时同样按 domain 选
	c2 := NewClient("https://copilot.tencent.com", 5*time.Second)
	if got := c2.endpointFor("www.codebuddy.ai"); got != InternationalEndpoint {
		t.Errorf("显式配置官方端点后仍应按 domain 选, got %s", got)
	}

	// 非官方端点（本地 mock / 自建反代）一律以它为准，不被 domain 改写
	c3 := NewClient("http://127.0.0.1:18099", 5*time.Second)
	if got := c3.endpointFor("www.codebuddy.ai"); got != "http://127.0.0.1:18099" {
		t.Errorf("本地 mock 端点不应被不改写, got %s", got)
	}
}

// TestForwardSelfHealsOnParam400 「改写被上游拒绝时用原始 body 重发」。
//
// 官方网关自己就是权威协议转换方（官方 CLI 对自家 host 跳过全部兼容改写）。
// 网关侧若多做了一次改写（如 reasoning_effort 档位越界），会被判非法请求 400。
// 池层用「未经本层改写的原始 body」再打一次兜底。
func TestForwardSelfHealsOnParam400(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	if _, err := st.CreateVendorAccount(&store.VendorAccount{
		Vendor: "codebuddy", Name: "a", AccessToken: "at", Domain: "copilot.tencent.com",
		ExpiresAt: time.Now().Add(time.Hour).UnixMilli(), Enabled: true,
	}); err != nil {
		t.Fatalf("create: %v", err)
	}

	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&calls, 1)
		if n == 1 {
			// 第一次：改造写后的 body（补了 system）→ 故意回参数类 400
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"code":10816,"msg":"reasoning_effort is illegal"}`))
			return
		}
		// 第二次：原始 body → 正常 SSE
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("data: {\"id\":\"x\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"}}]}\n\ndata: [DONE]\n\n"))
	}))
	defer srv.Close()

	p := NewPool(st, NewClient(srv.URL, 5*time.Second), "codebuddy", nil)
	// 注意：Client.Endpoint 是 httptest 地址（非官方端点），不做平台改写
	res, err := p.Forward(context.Background(), ForwardOptions{
		Body:   []byte(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`),
		Stream: true,
	})
	if err != nil {
		t.Fatalf("forward: %v", err)
	}
	if res.Status != http.StatusOK {
		t.Fatalf("自愈后应 200, got %d body=%s", res.Status, res.Body)
	}
	if res.Stream != nil {
		res.Stream.Close()
	}
	if got := atomic.LoadInt32(&calls); got != 2 {
		t.Fatalf("应发生 2 次请求（改写版 + 原始 body），got %d", got)
	}
}

// TestForwardDoesNotSelfHealOnPlain400 纯 "bad request"（无 code/关键词）不重发。
func TestForwardDoesNotSelfHealOnPlain400(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	if _, err := st.CreateVendorAccount(&store.VendorAccount{
		Vendor: "codebuddy", Name: "a", AccessToken: "at", Domain: "copilot.tencent.com",
		ExpiresAt: time.Now().Add(time.Hour).UnixMilli(), Enabled: true,
	}); err != nil {
		t.Fatalf("create: %v", err)
	}
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"message":"bad request"}}`))
	}))
	defer srv.Close()

	p := NewPool(st, NewClient(srv.URL, 5*time.Second), "codebuddy", nil)
	res, err := p.Forward(context.Background(), ForwardOptions{
		Body: []byte(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`),
	})
	if err != nil {
		t.Fatalf("forward: %v", err)
	}
	if res.Status != http.StatusBadRequest {
		t.Fatalf("应透传 400, got %d", res.Status)
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("纯 bad request 不应重发, got %d 次", got)
	}
}

// TestProbeAccountSendsValidConversationID 「测试」按钮要能过上游校验。
//
// 上游对 X-Conversation-ID 做 uuid 校验，缺头/空值/格式不符一律 11128，
// 会让测试按钮永远红叉（2026-10-21 实测）。
func TestProbeAccountSendsValidConversationID(t *testing.T) {
	var gotConv, gotModel string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotConv = r.Header.Get("X-Conversation-ID")
		gotModel = r.Header.Get("X-Model")
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer srv.Close()

	p := NewPool(nil, NewClient(srv.URL, 10*time.Second), "codebuddy", nil)
	acct := &store.VendorAccount{ID: 7, AccessToken: "at", Domain: "copilot.tencent.com",
		UID: "u", ExpiresAt: time.Now().Add(time.Hour).UnixMilli()}

	res, err := p.ProbeAccount(context.Background(), acct)
	if err != nil {
		t.Fatalf("ProbeAccount: %v", err)
	}
	if !res.OK {
		t.Fatalf("探测应成功，detail=%s", res.Detail)
	}
	if res.Detail != "hy3" {
		t.Errorf("探测模型应为免费模型 hy3, got %q", res.Detail)
	}
	if gotConv == "" {
		t.Error("探测请求必须带 X-Conversation-ID（缺了上游回 11128）")
	}
	_ = gotModel
}

// TestProbeAccountSurfacesUpstreamCode 上游错误要把 code/msg 原样带出。
func TestProbeAccountSurfacesUpstreamCode(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"code":11128,"msg":"request illegal"}`))
	}))
	defer srv.Close()

	p := NewPool(nil, NewClient(srv.URL, 10*time.Second), "codebuddy", nil)
	acct := &store.VendorAccount{ID: 8, AccessToken: "at", Domain: "copilot.tencent.com",
		ExpiresAt: time.Now().Add(time.Hour).UnixMilli()}
	res, err := p.ProbeAccount(context.Background(), acct)
	if err != nil {
		t.Fatalf("ProbeAccount: %v", err)
	}
	if res.OK {
		t.Fatal("上游 400 时不应报 ok")
	}
	if want := "11128"; !contains(res.Detail, want) {
		t.Errorf("detail 应含上游 code %s, got %q", want, res.Detail)
	}
}

func contains(s, sub string) bool {
	return len(s) >= len(sub) && (func() bool {
		for i := 0; i+len(sub) <= len(s); i++ {
			if s[i:i+len(sub)] == sub {
				return true
			}
		}
		return false
	})()
}

// TestDomainFromJWT 从 refresh_token 的 iss 推断平台认证域（导入免手填的关键）。
func TestDomainFromJWT(t *testing.T) {
	// 真实样本：国内版 refresh_token 的 iss 指向 www.codebuddy.cn，
	// 国际版（WorkBuddy/CodeBuddy 同一套）指向 www.workbuddy.ai。
	mk := func(iss string) string {
		payload := base64.RawURLEncoding.EncodeToString([]byte(`{"iss":"` + iss + `","typ":"Offline"}`))
		return "hdr." + payload + ".sig"
	}
	cases := []struct{ iss, want string }{
		{"https://www.codebuddy.cn/auth/realms/copilot", "www.codebuddy.cn"},
		{"https://www.workbuddy.ai/auth/realms/copilot", "www.workbuddy.ai"},
		{"https://www.codebuddy.ai/auth/realms/copilot", "www.codebuddy.ai"},
		{"", ""},
	}
	for _, c := range cases {
		if got := DomainFromJWT(mk(c.iss)); got != c.want {
			t.Errorf("DomainFromJWT(iss=%q) = %q, want %q", c.iss, got, c.want)
		}
	}
	// 非 JWT 输入不应 panic
	if got := DomainFromJWT("not-a-jwt"); got != "" {
		t.Errorf("非 JWT 应返回空串, got %q", got)
	}
	if got := DomainFromJWT(""); got != "" {
		t.Errorf("空串应返回空串, got %q", got)
	}
	// 解析出来的域必须能被平台识别（导入时靠它选端点）
	if p := PlatformOfDomain(DomainFromJWT(mk("https://www.codebuddy.ai/auth/realms/copilot"))); p != PlatformInternational {
		t.Errorf("国际版 iss 应识别为 %s, got %q", PlatformInternational, p)
	}
}

// TestEndpointForMixedPool 混装账号池（国内 + 国际账号同一池）必须各走各的端点。
//
// 这正是合并 workbuddy/codebuddy 后的关键行为：单一池既容纳国内账号
// （copilot.tencent.com）也容纳国际账号（www.codebuddy.ai），
// 历史配置里 vendor_endpoint 写 www.workbuddy.ai 时也要按账号 domain 改写。
func TestEndpointForMixedPool(t *testing.T) {
	for _, ep := range []string{
		"", "https://copilot.tencent.com", "https://www.codebuddy.ai", "https://www.workbuddy.ai",
	} {
		c := NewClient(ep, time.Second)
		if got := c.endpointFor("copilot.tencent.com"); got != ChinaEndpoint {
			t.Errorf("endpoint=%q: 国内账号应打 %s, got %s", ep, ChinaEndpoint, got)
		}
		if got := c.endpointFor("www.codebuddy.ai"); got != InternationalEndpoint {
			t.Errorf("endpoint=%q: 国际账号应打 %s, got %s", ep, InternationalEndpoint, got)
		}
		if got := c.endpointFor("www.workbuddy.ai"); got != InternationalEndpoint {
			t.Errorf("endpoint=%q: workbuddy.ai 账号也应打 %s, got %s", ep, InternationalEndpoint, got)
		}
	}
}

// TestCanonicalDomain 认证域归一：国际版统一记 codebuddy.ai。
//
// 依据（2026-11-09 实测）：www.workbuddy.ai 与 www.codebuddy.ai 是同一套账号与
// 积分体系（同一 uin，签到/积分/对话两边都通，refresh_token 两边都能换新令牌），
// 因此管理页不应出现两种写法。
func TestCanonicalDomain(t *testing.T) {
	same := map[string]bool{
		"www.workbuddy.ai":           true,
		"workbuddy.ai":               true,
		"WWW.WorkBuddy.AI":           true,
		"https://www.workbuddy.ai/x": true,
	}
	for in := range same {
		if got := CanonicalDomain(in); got != "www.codebuddy.ai" {
			t.Errorf("CanonicalDomain(%q) = %q, want www.codebuddy.ai", in, got)
		}
	}
	// 其它域名原样保留
	for _, in := range []string{
		"www.codebuddy.ai", "copilot.tencent.com", "www.codebuddy.cn",
		"staging.workbuddy.ai", // 非官方生产入口，不改写
		"http://127.0.0.1:8080", "", "example.com",
	} {
		if got := CanonicalDomain(in); got != in {
			t.Errorf("CanonicalDomain(%q) = %q, 应原样返回", in, got)
		}
	}
	// 归一后平台判定不变（仍是国际版）
	if p := PlatformOfDomain(CanonicalDomain("www.workbuddy.ai")); p != PlatformInternational {
		t.Errorf("归一后平台 = %q, want %q", p, PlatformInternational)
	}
}
