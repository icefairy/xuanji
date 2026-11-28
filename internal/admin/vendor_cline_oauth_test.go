package admin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/icefairy/xuanji/internal/config"
	"github.com/icefairy/xuanji/internal/provider/cline"
	"github.com/icefairy/xuanji/internal/provider/vendor"
	"github.com/icefairy/xuanji/internal/store"
)

// 本文件测试 Cline 的设备码 OAuth 登录（移植自 Cline-Proxy 的 handleOAuthStart/Status）。
//
// 与 CodeBuddy 的关键差异：Cline 需要**持续轮询 WorkOS** 直到用户在浏览器完成登录，
// 因此由服务端起一个短命 goroutine 跑完整流程，前端只按 state 查进度。
// 这里用 mock 覆盖「登录成功」与「用户未完成/超时」两条路径。

// newClineOAuthTestHandler 造一个带 cline 池的 Handler，池的 WorkOS 与 Cline 端点
// 都指向 mock，从而无需真实网络。
func newClineOAuthTestHandler(t *testing.T, mockURL string) (*Handler, *store.Store) {
	t.Helper()
	st, err := store.Open(t.TempDir() + "/test.db")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { st.Close() })

	cfg := &config.Config{Server: config.Server{Port: 8787}}
	h, hc := newTestHandler(t, cfg)
	t.Cleanup(hc.Close)
	h.SetStore(st)

	client := cline.NewClient(mockURL, 15*time.Second)
	client.WorkOSDeviceAuthURL = mockURL + "/workos/device"
	client.WorkOSAuthURL = mockURL + "/workos/authenticate"
	pool := cline.NewPool(st, client, "cline", nil)
	h.SetVendorPool(func(name string) vendor.Pool {
		if name == "cline" {
			return pool
		}
		return nil
	})
	return h, st
}

// TestClineOAuthStartAndPollSuccess 覆盖设备码登录全流程：
// start 返回 auth_url + user_code，后台完成轮询后在 poll 里报告成功且账号已入库。
func TestClineOAuthStartAndPollSuccess(t *testing.T) {
	var polls int
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/workos/device": // 设备授权
			_ = r.ParseForm()
			if r.FormValue("client_id") == "" {
				t.Error("device auth 未带 client_id")
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"device_code": "dev-code", "user_code": "ABCD-1234",
				"verification_uri":          "https://workos.example/verify",
				"verification_uri_complete": "https://workos.example/verify?code=ABCD-1234",
				"interval":                  1, "expires_in": 60,
			})
		case "/workos/authenticate": // token 轮询：第一次 pending，第二次成功
			polls++
			if polls == 1 {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "authorization_pending"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token": "workos-access", "refresh_token": "workos-refresh",
			})
		case "/api/v1/auth/register": // 注册进 Cline
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"accessToken": "cline-access", "refreshToken": "cline-refresh",
					"expiresAt": time.Now().Add(2 * time.Hour).UnixMilli(),
					"userInfo":  map[string]any{"email": "tester@example.com"},
				},
			})
		default:
			t.Errorf("意外的 mock 路径 %q", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer mock.Close()

	h, st := newClineOAuthTestHandler(t, mock.URL)

	// ---- start ----
	rr := httptest.NewRecorder()
	h.ClineOAuthStart(rr, httptest.NewRequest(http.MethodPost, "/admin/vendor-oauth/cline/start", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("start status = %d, body = %s", rr.Code, rr.Body.String())
	}
	var started struct {
		OK       bool   `json:"ok"`
		State    string `json:"state"`
		AuthURL  string `json:"auth_url"`
		UserCode string `json:"user_code"`
	}
	decodeBody(t, rr, &started)
	if !started.OK || started.State == "" || started.AuthURL == "" {
		t.Fatalf("start 响应不完整: %s", rr.Body.String())
	}
	if started.UserCode != "ABCD-1234" {
		t.Errorf("user_code = %q, want ABCD-1234", started.UserCode)
	}

	// ---- poll：等待后台完成（不超时）----
	var succeeded bool
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		rr2 := httptest.NewRecorder()
		h.ClineOAuthPoll(rr2, httptest.NewRequest(http.MethodGet,
			"/admin/vendor-oauth/cline/poll?state="+url.QueryEscape(started.State), nil))
		var pr struct {
			OK      bool   `json:"ok"`
			Pending bool   `json:"pending"`
			Name    string `json:"name"`
			Error   string `json:"error"`
		}
		decodeBody(t, rr2, &pr)
		if pr.OK {
			succeeded = true
			if pr.Name != "tester@example.com" {
				t.Errorf("登录成功但 name = %q, want tester@example.com", pr.Name)
			}
			break
		}
		if !pr.Pending {
			t.Fatalf("轮询返回非 pending 且未成功: %s", rr2.Body.String())
		}
		time.Sleep(200 * time.Millisecond)
	}
	if !succeeded {
		t.Fatal("等待 OAuth 完成超时")
	}

	// ---- 账号应已入库，且 token 形态正确 ----
	accs, err := st.ListVendorAccounts("cline")
	if err != nil {
		t.Fatalf("list accounts: %v", err)
	}
	if len(accs) != 1 {
		t.Fatalf("账号数 = %d, want 1", len(accs))
	}
	a := accs[0]
	if a.Email != "tester@example.com" {
		t.Errorf("email = %q", a.Email)
	}
	if a.AccessToken != "workos:cline-access" {
		t.Errorf("access_token = %q, want workos:cline-access（必须带 workos: 前缀）", a.AccessToken)
	}
	if a.RefreshToken != "cline-refresh" {
		t.Errorf("refresh_token = %q, want cline-refresh", a.RefreshToken)
	}
	if a.Source != "oauth" {
		t.Errorf("source = %q, want oauth", a.Source)
	}
	if a.AutoCheckin {
		t.Error("Cline 无签到概念，auto_checkin 应为 false")
	}
	if !a.Enabled {
		t.Error("新导入账号应默认启用")
	}
}

// TestClineOAuthPollUnknownState 未知/过期 state 应给出明确提示，
// 而不是让前端无限轮询。
func TestClineOAuthPollUnknownState(t *testing.T) {
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer mock.Close()
	h, _ := newClineOAuthTestHandler(t, mock.URL)

	rr := httptest.NewRecorder()
	h.ClineOAuthPoll(rr, httptest.NewRequest(http.MethodGet,
		"/admin/vendor-oauth/cline/poll?state=nonexistent", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d", rr.Code)
	}
	var pr struct {
		OK      bool   `json:"ok"`
		Pending bool   `json:"pending"`
		Error   string `json:"error"`
	}
	decodeBody(t, rr, &pr)
	if pr.OK || pr.Pending {
		t.Errorf("未知 state 不应 pending/success: %s", rr.Body.String())
	}
	if !strings.Contains(pr.Error, "过期") && !strings.Contains(pr.Error, "不存在") {
		t.Errorf("error = %q，应说明会话不存在或已过期", pr.Error)
	}
}

// TestClineOAuthPollMissingState 缺 state 参数应 400。
func TestClineOAuthPollMissingState(t *testing.T) {
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer mock.Close()
	h, _ := newClineOAuthTestHandler(t, mock.URL)

	rr := httptest.NewRecorder()
	h.ClineOAuthPoll(rr, httptest.NewRequest(http.MethodGet, "/admin/vendor-oauth/cline/poll", nil))
	if rr.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", rr.Code)
	}
}

// TestClineOAuthStartWithoutPool 池未注册时应给出可操作提示（与导入路径一致的 fail loud）。
// 注意需先注入 store，否则会先被「store 不可用」拦下（503），测不到池检查这一层。
func TestClineOAuthStartWithoutPool(t *testing.T) {
	st, err := store.Open(t.TempDir() + "/test.db")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	cfg := &config.Config{Server: config.Server{Port: 8787}}
	h, hc := newTestHandler(t, cfg)
	defer hc.Close()
	h.SetStore(st) // 有 store，但不注入 cline 池

	rr := httptest.NewRecorder()
	h.ClineOAuthStart(rr, httptest.NewRequest(http.MethodPost, "/admin/vendor-oauth/cline/start", nil))
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rr.Code)
	}
	var out map[string]any
	decodeBody(t, rr, &out)
	msg, _ := out["error"].(string)
	if !strings.Contains(msg, "vendor") {
		t.Errorf("error = %q，应提示需先配置 upstream.cline.vendor", msg)
	}
}
