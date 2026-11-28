package admin

import (
	"testing"
	"time"

	"github.com/icefairy/xuanji/internal/store"
)

// TestTokenACR 从 JWT access_token 的 payload 里读出 acr claim。
//
// 背景（2026-10-19）：WorkBuddy 国际版账号在上游侧被限制对话权限时，接口返回
// 11128 request illegal，但账号信息接口仍然 200，token 也能正常 refresh，
// 从外部看「账号一切正常」。实测该类账号的 access_token 里 acr=1（正常账号 acr=0），
// 因此把 acr 暴露到管理页，便于导入时就发现可疑账号，不用等发请求失败。
func TestTokenACR(t *testing.T) {
	// 三段 JWT：header.payload.signature，payload 为 {"acr":1,...}
	cases := []struct {
		name string
		tok  string
		want int
		ok   bool
	}{
		{
			name: "acr=1",
			// {"acr":1,"sub":"x"}
			tok:  "eyJhbGciOiJSUzI1NiJ9.eyJhY3IiOjEsInN1YiI6IngifQ.sig",
			want: 1, ok: true,
		},
		{
			name: "acr=0",
			tok:  "eyJhbGciOiJSUzI1NiJ9.eyJhY3IiOjAsInN1YiI6IngifQ.sig",
			want: 0, ok: true,
		},
		{
			name: "无 acr 字段",
			tok:  "eyJhbGciOiJSUzI1NiJ9.eyJzdWIiOiJ4In0.sig",
			want: 0, ok: false,
		},
		{
			name: "acr 是字符串 \"1\"（真实上游格式）",
			tok:  "eyJhbGciOiJSUzI1NiJ9.eyJhY3IiOiIxIn0.sig",
			want: 1, ok: true,
		},
		{
			name: "acr 是字符串 \"0\"",
			tok:  "eyJhbGciOiJSUzI1NiJ9.eyJhY3IiOiIwIn0.sig",
			want: 0, ok: true,
		},
		{name: "空 token", tok: "", want: 0, ok: false},
		{name: "非 JWT", tok: "not-a-jwt", want: 0, ok: false},
		{name: "只有两段", tok: "aaa.bbb", want: 0, ok: false},
		{name: "payload 非法 base64", tok: "a.!!!!.c", want: 0, ok: false},
		{name: "payload 非 JSON", tok: "a." + "YWJj" + ".c", want: 0, ok: false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, ok := tokenACR(c.tok)
			if ok != c.ok {
				t.Fatalf("ok = %v, want %v", ok, c.ok)
			}
			if got != c.want {
				t.Fatalf("acr = %d, want %d", got, c.want)
			}
		})
	}
}

// TestAccountViewACROnlyForInternational acr 诊断只在国际版平台展示。
//
// 为什么（2026-11-09）：acr=1 只在「国际版账号被上游限制对话权限」时才是异常。
// 国内版账号的 token 常态就是 acr=1（生产实测 5 个国内账号全是 1，且一直正常
// 供数），若一视同仁地标红，整张账号列表会亮红灯，真正的问题反而被掩盖。
func TestAccountViewACROnlyForInternational(t *testing.T) {
	// {"acr":"1","sub":"x"} —— 国内/国际都用同一个可疑 token
	tok := "eyJhbGciOiJSUzI1NiJ9.eyJhY3IiOiIxIiwic3ViIjoieCJ9.sig"

	cases := []struct {
		name     string
		vendor   string
		domain   string
		wantACR  int
		wantKnow bool
	}{
		{"国际版 www.codebuddy.ai", "codebuddy", "www.codebuddy.ai", 1, true},
		{"国际版 www.workbuddy.ai", "codebuddy", "www.workbuddy.ai", 1, true},
		{"国内版 copilot.tencent.com", "codebuddy", "copilot.tencent.com", 0, false},
		{"国内版 www.codebuddy.cn", "codebuddy", "www.codebuddy.cn", 0, false},
	}
	for _, c := range cases {
		a := &store.VendorAccount{
			Vendor: c.vendor, Domain: c.domain, AccessToken: tok,
			ExpiresAt: time.Now().Add(time.Hour).UnixMilli(),
		}
		v := toAccountView(a, nil, nil, time.Now(), nil)
		if v.TokenACR != c.wantACR || v.TokenACRKnown != c.wantKnow {
			t.Errorf("%s: acr=%d known=%v, want acr=%d known=%v",
				c.name, v.TokenACR, v.TokenACRKnown, c.wantACR, c.wantKnow)
		}
	}
}

// TestAccountViewPlatform 账号视图带平台归类（管理页「平台」列）。
func TestAccountViewPlatform(t *testing.T) {
	cases := []struct{ domain, want, name string }{
		{"www.codebuddy.ai", "international", "国际版"},
		{"www.workbuddy.ai", "international", "国际版"},
		{"copilot.tencent.com", "china", "国内版"},
		{"www.codebuddy.cn", "china", "国内版"},
		{"", "", ""},
	}
	for _, c := range cases {
		a := &store.VendorAccount{Vendor: "codebuddy", Domain: c.domain, AccessToken: "t"}
		v := toAccountView(a, nil, nil, time.Now(), nil)
		if v.Platform != c.want || v.PlatformName != c.name {
			t.Errorf("domain=%q: platform=%q/%q, want %q/%q",
				c.domain, v.Platform, v.PlatformName, c.want, c.name)
		}
	}
	// 非 codebuddy 厂商没有国内/国际之分
	q := &store.VendorAccount{Vendor: "qoder", AccessToken: "t"}
	if v := toAccountView(q, nil, nil, time.Now(), nil); v.Platform != "" {
		t.Errorf("qoder 不应有平台归类, got %q", v.Platform)
	}
}
