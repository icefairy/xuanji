package codebuddy

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// newMockUpstream 起一个模拟 CodeBuddy 后端的测试服务器。
// handler 收到 (path, 请求头, 请求体) 后返回 (状态码, 响应体)。
func newMockUpstream(t *testing.T, handler func(w http.ResponseWriter, r *http.Request)) (*Client, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(handler))
	t.Cleanup(srv.Close)
	c := NewClient(srv.URL, 5*time.Second)
	return c, srv
}

// TestRefreshTokenSuccess 验证刷新成功时解析新令牌并保留原 refresh_token。
func TestRefreshTokenSuccess(t *testing.T) {
	var gotRefreshToken string
	c, _ := newMockUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/v2/plugin/auth/token/refresh") {
			t.Errorf("非预期路径: %s", r.URL.Path)
		}
		gotRefreshToken = r.Header.Get("X-Refresh-Token")
		if r.Header.Get("X-Auth-Refresh-Source") != "plugin" {
			t.Errorf("应带 X-Auth-Refresh-Source: plugin, got %q", r.Header.Get("X-Auth-Refresh-Source"))
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"accessToken":  "new-access",
				"expiresIn":    3600,
				"tokenType":    "Bearer",
				"refreshToken": "", // 上游不回新 refresh_token（实测常见）
			},
		})
	})

	acct := &Account{RefreshToken: "rt-xyz", Domain: "copilot.tencent.com", AccessToken: "old-access", ExpiresAt: 1}
	res, err := c.RefreshToken(context.Background(), acct, 1_700_000_000_000)
	if err != nil {
		t.Fatalf("refresh: %v", err)
	}
	if gotRefreshToken != "rt-xyz" {
		t.Fatalf("应把 refreshToken 放在 X-Refresh-Token 头, got %q", gotRefreshToken)
	}
	if res.AccessToken != "new-access" {
		t.Fatalf("access_token 未更新: %q", res.AccessToken)
	}
	// 上游不回 refresh_token → 保留原值（否则下次无法刷新，账号作废）
	if res.RefreshToken != "rt-xyz" {
		t.Fatalf("上游未回 refresh_token 时应保留原值, got %q", res.RefreshToken)
	}
	// expiresIn 3600s → expiresAt = now + 3600000
	if res.ExpiresAt != 1_700_000_000_000+3_600_000 {
		t.Fatalf("expiresAt 换算错误: %d", res.ExpiresAt)
	}
	if res.LastRefreshAt != 1_700_000_000_000 {
		t.Fatalf("lastRefreshAt 应为当前时间: %d", res.LastRefreshAt)
	}
}

// TestRefreshTokenPreservesDomain 验证上游不回 domain 时沿用账号原 domain。
// 关键：手工导入时账户信息接口可能不回 domain，若不补齐会导致后续 X-Domain 头不一致。
func TestRefreshTokenPreservesDomain(t *testing.T) {
	c, _ := newMockUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{"accessToken": "a", "expiresIn": 100},
		})
	})
	acct := &Account{RefreshToken: "rt", Domain: "copilot.tencent.com"}
	res, err := c.RefreshToken(context.Background(), acct, 1)
	if err != nil {
		t.Fatalf("refresh: %v", err)
	}
	if res.Domain != "copilot.tencent.com" {
		t.Fatalf("应保留原 domain, got %q", res.Domain)
	}
}

// TestRefreshTokenKeepsNewRefreshToken 验证上游返回新 refresh_token 时采用新值。
func TestRefreshTokenKeepsNewRefreshToken(t *testing.T) {
	c, _ := newMockUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{"accessToken": "a2", "refreshToken": "rt-new", "expiresIn": 100},
		})
	})
	res, err := c.RefreshToken(context.Background(), &Account{RefreshToken: "rt-old"}, 1)
	if err != nil {
		t.Fatalf("refresh: %v", err)
	}
	if res.RefreshToken != "rt-new" {
		t.Fatalf("应采用上游返回的新 refresh_token, got %q", res.RefreshToken)
	}
}

// TestRefreshTokenFailure 覆盖各类失败：业务错误码、HTTP 5xx、缺字段。
func TestRefreshTokenFailure(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   any
	}{
		{"业务错误码", 200, map[string]any{"code": 40001, "msg": "refresh token expired"}},
		{"HTTP 500", 500, map[string]any{"code": 0, "data": nil}},
		{"缺 accessToken", 200, map[string]any{"code": 0, "data": map[string]any{"expiresIn": 100}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := newMockUpstream(t, func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_ = json.NewEncoder(w).Encode(tc.body)
			})
			if _, err := c.RefreshToken(context.Background(), &Account{RefreshToken: "rt"}, 1); err == nil {
				t.Fatal("应返回错误")
			}
		})
	}
}

// TestRefreshTokenNoRefreshToken 验证无 refresh_token 时明确报错（提示需重新登录）。
func TestRefreshTokenNoRefreshToken(t *testing.T) {
	c := NewClient("http://127.0.0.1:1", time.Second)
	_, err := c.RefreshToken(context.Background(), &Account{}, 1)
	if err == nil {
		t.Fatal("应报错")
	}
	if !strings.Contains(err.Error(), "refreshToken") && !strings.Contains(err.Error(), "refresh_token") {
		t.Fatalf("错误信息应提示 refresh_token 缺失, got %v", err)
	}
}

// TestFetchAuthState 验证申请 OAuth state 返回 authUrl。
func TestFetchAuthState(t *testing.T) {
	c, _ := newMockUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/v2/plugin/auth/state") {
			t.Errorf("路径错误: %s", r.URL.Path)
		}
		if got := r.URL.Query().Get("platform"); got != "VSCode" {
			t.Errorf("platform 参数应为 VSCode, got %q", got)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{"state": "st-1", "authUrl": "https://example.com/auth?x=1"},
		})
	})

	st, err := c.FetchAuthState(context.Background())
	if err != nil {
		t.Fatalf("fetch state: %v", err)
	}
	if st.State != "st-1" || st.AuthURL != "https://example.com/auth?x=1" {
		t.Fatalf("state 解析错误: %+v", st)
	}
}

// TestFetchAuthStateFailure 验证上游异常时明确报错。
func TestFetchAuthStateFailure(t *testing.T) {
	c, _ := newMockUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 40000, "msg": "bad platform"})
	})
	_, err := c.FetchAuthState(context.Background())
	if err == nil {
		t.Fatal("应报错")
	}
	if !strings.Contains(err.Error(), "bad platform") {
		t.Fatalf("错误应包含上游 msg, got %v", err)
	}
}

// TestPollAuthTokenPendingThenSuccess 验证轮询：11217 继续、成功后返回令牌。
func TestPollAuthTokenPendingThenSuccess(t *testing.T) {
	var calls int
	c, _ := newMockUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls < 3 {
			_ = json.NewEncoder(w).Encode(map[string]any{"code": codeAuthPending, "msg": "登录中"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{"accessToken": "at-final", "expiresIn": 7200},
		})
	})

	var polls, sleeps int
	out, err := c.pollAuthToken(context.Background(), "st-1", 1_700_000_000_000, 20,
		func(int) { polls++ },
		func(context.Context, time.Duration) error { sleeps++; return nil },
	)
	if err != nil {
		t.Fatalf("poll: %v", err)
	}
	if out.AccessToken != "at-final" {
		t.Fatalf("未取到令牌: %+v", out)
	}
	if polls != 3 {
		t.Fatalf("应轮询 3 次（2 次 pending + 1 次成功）, got %d", polls)
	}
	if sleeps != 2 {
		t.Fatalf("应在 pending 间等待 2 次, got %d", sleeps)
	}
	if out.ExpiresAt != 1_700_000_000_000+7_200_000 {
		t.Fatalf("expiresAt 换算错误: %d", out.ExpiresAt)
	}
}

// TestPollAuthTokenBusinessError 验证非 pending 的业务错误码立即失败（不空转到超时）。
func TestPollAuthTokenBusinessError(t *testing.T) {
	c, _ := newMockUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 40002, "msg": "登录失败"})
	})
	_, err := c.pollAuthToken(context.Background(), "st-1", 0, 20,
		func(int) {}, func(context.Context, time.Duration) error { return nil })
	if err == nil {
		t.Fatal("应报错")
	}
	if !strings.Contains(err.Error(), "登录失败") {
		t.Fatalf("错误应含上游 msg, got %v", err)
	}
}

// TestPollAuthTokenContextCancel 验证 ctx 取消时立即退出（用户关闭页面/取消登录）。
func TestPollAuthTokenContextCancel(t *testing.T) {
	c, _ := newMockUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"code": codeAuthPending})
	})
	ctx, cancel := context.WithCancel(context.Background())
	_, err := c.pollAuthToken(ctx, "st-1", 0, 100,
		func(i int) {
			if i == 2 {
				cancel()
			}
		},
		func(ctx context.Context, d time.Duration) error { return ctx.Err() },
	)
	if err == nil {
		t.Fatal("ctx 取消后应返回错误")
	}
}

// TestPollAuthTokenTimeout 验证上游持续回「登录中」时归为 ErrAuthPending（前端应继续轮询）。
func TestPollAuthTokenTimeout(t *testing.T) {
	// 上游一直回「其他错误码」（不是 code 11217）：属明确的异常态，应报超时
	c, _ := newMockUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"code": codeAuthPending})
	})
	_, err := c.pollAuthToken(context.Background(), "st-1", 0, 3,
		func(int) {}, func(context.Context, time.Duration) error { return nil })
	if err == nil || !errors.Is(err, ErrAuthPending) {
		t.Fatalf("上游持续回「登录中」应报 ErrAuthPending, got %v", err)
	}
}

// TestPollAuthTokenTimeoutWithoutPending 验证未收到「登录中」信号时的超时归为 ErrAuthTimeout。
func TestPollAuthTokenTimeoutWithoutPending(t *testing.T) {
	c, _ := newMockUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"code":500}`))
	})
	_, err := c.pollAuthToken(context.Background(), "st-1", 0, 2,
		func(int) {}, func(context.Context, time.Duration) error { return nil })
	if err == nil || !errors.Is(err, ErrAuthTimeout) {
		t.Fatalf("未收到 pending 信号的超时应报 ErrAuthTimeout, got %v", err)
	}
}

// TestFetchAccountByToken 验证用 accessToken 拉取账号信息。
func TestFetchAccountByToken(t *testing.T) {
	c, _ := newMockUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/v2/plugin/login/account") {
			t.Errorf("路径错误: %s", r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer at-1" {
			t.Errorf("Authorization 错误: %q", got)
		}
		// 已鉴权链路不得再带 X-No-Authorization（与伪装身份自相矛盾）
		if r.Header.Get("X-No-Authorization") != "" {
			t.Errorf("鉴权请求不应带 X-No-Authorization")
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{"uid": "u-9", "nickname": "绿树", "enterpriseId": "ent-1"},
		})
	})

	a, err := c.FetchAccount(context.Background(), &Account{AccessToken: "at-1", Domain: "copilot.tencent.com"})
	if err != nil {
		t.Fatalf("fetch account: %v", err)
	}
	if a.UID != "u-9" || a.Nickname != "绿树" || a.EnterpriseID != "ent-1" {
		t.Fatalf("账号信息解析错误: %+v", a)
	}
}

// TestCompleteOAuthLogin 验证完整登录流程（state → 轮询 → 拉账号）产出的账号对象。
func TestCompleteOAuthLogin(t *testing.T) {
	c, _ := newMockUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/auth/state"):
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0,
				"data": map[string]any{"state": "st-9", "authUrl": "https://example.com/go"}})
		case strings.HasSuffix(r.URL.Path, "/auth/token"):
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0,
				"data": map[string]any{"accessToken": "at-9", "refreshToken": "rt-9", "expiresIn": 1000}})
		case strings.HasSuffix(r.URL.Path, "/login/account"):
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0,
				"data": map[string]any{"uid": "u-9", "nickname": "紫苏"}})
		default:
			t.Errorf("非预期路径: %s", r.URL.Path)
		}
	})

	acct, err := c.CompleteOAuthLogin(context.Background(), "st-9", 1_700_000_000_000, 5,
		func(int) {}, func(context.Context, time.Duration) error { return nil })
	if err != nil {
		t.Fatalf("complete login: %v", err)
	}
	if acct.AccessToken != "at-9" || acct.RefreshToken != "rt-9" {
		t.Fatalf("令牌未回填: %+v", acct)
	}
	if acct.UID != "u-9" || acct.Nickname != "紫苏" {
		t.Fatalf("账号信息未回填: %+v", acct)
	}
	if acct.Domain == "" {
		t.Fatal("domain 应被补齐（否则后续 X-Domain 头缺失）")
	}
}
