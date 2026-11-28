package admin

import (
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/icefairy/xuanji/internal/provider/cline"
	"github.com/icefairy/xuanji/internal/store"
)

// 本文件提供 Cline 账号池的管理辅助：
//   - importClineAccount：用 refresh token 手工添加单个账号

// importClineAccount 用 refresh token 直接添加一个 Cline 账号。
//
// 与 CodeBuddy 的差异：Cline 没有「用 refresh token 换账号信息」的导入接口，
// 因此这里主动做一次令牌交换——既能验证凭证有效（避免存入坏的 token），
// 又能顺便拿到邮箱作为显示名。
func (h *Handler) importClineAccount(
	w http.ResponseWriter,
	r *http.Request,
	st *store.Store,
	vendorName, refreshToken, name string,
) {
	pool, ok := h.vendorPoolFor(vendorName).(*cline.Pool)
	if !ok || pool == nil {
		writeJSONStatus(w, http.StatusServiceUnavailable,
			map[string]string{"error": "Cline 账号池未初始化"})
		return
	}

	_ = r // ctx 仅用于超时保护；RefreshToken 走客户端自身超时

	resp, err := pool.Client().RefreshToken(refreshToken)
	if err != nil {
		writeJSONStatus(w, http.StatusBadRequest, map[string]string{
			"error": "refresh token 无效或已失效: " + err.Error()})
		return
	}
	access := resp.Data.AccessToken
	if access == "" {
		writeJSONStatus(w, http.StatusBadRequest, map[string]string{
			"error": "上游未返回 access token，无法导入"})
		return
	}
	if !strings.HasPrefix(access, cline.AccessTokenPrefix) {
		access = cline.AccessTokenPrefix + access
	}
	newRefresh := resp.Data.RefreshToken
	if newRefresh == "" {
		newRefresh = refreshToken
	}
	expiresAt := cline.ParseExpiry(resp.Data.ExpiresAt)
	if expiresAt > 0 {
		expiresAt -= 60000
	}

	// 用刷新后的 refresh token 作为去重键（Cline 无稳定 uid 字段暴露给我们）
	existing, _ := st.FindVendorAccountByRefreshToken(vendorName, newRefresh)
	if existing != nil {
		existing.AccessToken = access
		existing.RefreshToken = newRefresh
		existing.ExpiresAt = expiresAt
		existing.LastRefreshAt = time.Now().UnixMilli()
		if name != "" {
			existing.Name = name
		}
		if err := st.UpdateVendorAccount(existing); err != nil {
			writeJSONStatus(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		pool.ClearCooldown(existing.ID)
		writeJSONStatus(w, http.StatusOK, map[string]any{"ok": true, "updated": true, "id": existing.ID})
		return
	}

	display := firstNonEmpty(name, "cline-"+shortToken(newRefresh))
	id, err := st.CreateVendorAccount(&store.VendorAccount{
		Vendor:        vendorName,
		Name:          display,
		UID:           shortToken(newRefresh), // 无 uid 时用 token 指纹占位，保证幂等
		AccessToken:   access,
		RefreshToken:  newRefresh,
		ExpiresAt:     expiresAt,
		LastRefreshAt: time.Now().UnixMilli(),
		Source:        "manual",
		Enabled:       true,
		AutoCheckin:   false, // Cline 无签到概念
	})
	if err != nil {
		writeJSONStatus(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSONStatus(w, http.StatusOK, map[string]any{"ok": true, "created": true, "id": id, "name": display})
}

// shortToken 取 token 的短指纹（前 12 位）用于显示与去重（不泄露完整凭证）。
func shortToken(tok string) string {
	t := strings.TrimSpace(tok)
	if len(t) <= 12 {
		return t
	}
	return t[:12]
}

// ---------------------------------------------------------------------------
// Cline OAuth 设备码登录
// ---------------------------------------------------------------------------

// clinePendingAuth 是一次进行中的 Cline 设备码登录。
type clinePendingAuth struct {
	DeviceCode string
	UserCode   string
	AuthURL    string
	CreatedAt  time.Time
	// done/success/err/email 由后台 goroutine 写入，读取方持锁。
	Done    bool
	Success bool
	Err     string
	Email   string
}

// clinePendingLogins 记录进行中的 Cline 登录：state → 会话。
// 与 CodeBuddy 的 pendingLogins 分开维护：CodeBuddy 存的是上游返回的 state
// （由上游在校验回调时识别），Cline 的 state 是我们自己生成的会话 id。
var (
	clinePendingMu     sync.Mutex
	clinePendingLogins = map[string]*clinePendingAuth{}
)

const clinePendingTTL = 10 * time.Minute

// getClinePending 取会话并顺带清理过期项。
func getClinePending(state string) *clinePendingAuth {
	clinePendingMu.Lock()
	defer clinePendingMu.Unlock()
	now := time.Now()
	for k, v := range clinePendingLogins {
		if now.Sub(v.CreatedAt) > clinePendingTTL {
			delete(clinePendingLogins, k)
		}
	}
	return clinePendingLogins[state]
}

// ClineOAuthStart 处理 POST /admin/vendor-oauth/cline/start。
//
// 设计取舍：Cline 走 WorkOS 设备码（device code）授权，用户需要在浏览器打开
// 一个带 user_code 的链接完成登录。与 CodeBuddy 的差异是——CodeBuddy 由我们
// 主动轮询一次上游就能拿到结果，而 Cline 需要持续轮询 WorkOS 直到用户完成或超时。
// 因此这里由**服务端起一个短命 goroutine** 完成「轮询 WorkOS → 换 Cline token → 入库」，
// 前端只按 state 查询进度。goroutine 有硬超时（5 分钟），不会悬挂。
func (h *Handler) ClineOAuthStart(w http.ResponseWriter, r *http.Request) {
	st := h.store
	if st == nil {
		writeJSONStatus(w, http.StatusServiceUnavailable, map[string]string{"error": "store 不可用"})
		return
	}
	vendorName := strings.TrimSpace(r.URL.Query().Get("vendor"))
	if vendorName == "" {
		vendorName = "cline"
	}
	pool, ok := h.vendorPoolFor(vendorName).(*cline.Pool)
	if !ok || pool == nil {
		writeJSONStatus(w, http.StatusBadRequest, map[string]string{
			"error": "Cline 账号池未初始化：请先配置 upstream.cline.vendor=cline 并重启服务"})
		return
	}

	device, err := pool.Client().StartDeviceAuth()
	if err != nil {
		writeJSONStatus(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	authURL := device.VerificationURIComplete
	if authURL == "" {
		authURL = device.VerificationURI
	}

	state := fmt.Sprintf("cline_oauth_%d", time.Now().UnixMilli())
	pending := &clinePendingAuth{
		DeviceCode: device.DeviceCode,
		UserCode:   device.UserCode,
		AuthURL:    authURL,
		CreatedAt:  time.Now(),
	}
	clinePendingMu.Lock()
	clinePendingLogins[state] = pending
	clinePendingMu.Unlock()

	go h.clineOAuthRunner(pending, device, st, vendorName)

	writeJSONStatus(w, http.StatusOK, map[string]any{
		"ok":        true,
		"state":     state,
		"auth_url":  authURL,
		"user_code": device.UserCode,
	})
}

// clineOAuthRunner 在后台完成「轮询 WorkOS → 注册 Cline → 入库」。
// 失败与超时都会写回 pending，前端据此停止轮询并展示原因。
func (h *Handler) clineOAuthRunner(
	pending *clinePendingAuth,
	device *cline.DeviceAuthResp,
	st *store.Store,
	vendorName string,
) {
	fail := func(msg string) {
		clinePendingMu.Lock()
		pending.Done, pending.Success, pending.Err = true, false, msg
		clinePendingMu.Unlock()
	}

	pool, ok := h.vendorPoolFor(vendorName).(*cline.Pool)
	if !ok || pool == nil {
		fail("Cline 账号池不可用（可能在登录期间被重载）")
		return
	}

	interval := device.Interval
	if interval < 5 {
		interval = 5
	}
	expiresIn := device.ExpiresIn
	if expiresIn <= 0 || expiresIn > 600 {
		expiresIn = 300 // 上游未给或异常时兜底 5 分钟
	}

	workosAccess, workosRefresh, err := pool.Client().PollDeviceToken(device.DeviceCode, interval, expiresIn)
	if err != nil {
		fail("设备授权未完成或已超时：" + err.Error())
		return
	}

	reg, err := pool.Client().RegisterWithCline(workosAccess, workosRefresh)
	if err != nil {
		fail("Cline 注册失败：" + err.Error())
		return
	}
	refresh := reg.Data.RefreshToken
	if refresh == "" {
		fail("上游未返回 refresh token，无法保存账号")
		return
	}
	access := reg.Data.AccessToken
	if access != "" && !strings.HasPrefix(access, cline.AccessTokenPrefix) {
		access = cline.AccessTokenPrefix + access
	}
	expiresAt := cline.ParseExpiry(reg.Data.ExpiresAt)
	if expiresAt > 0 {
		expiresAt -= 60000
	}
	email := ""
	if reg.Data.UserInfo != nil {
		email = reg.Data.UserInfo.Email
	}

	// 幂等：同 refresh token 已存在则更新
	existing, _ := st.FindVendorAccountByRefreshToken(vendorName, refresh)
	if existing != nil {
		existing.AccessToken = access
		existing.RefreshToken = refresh
		if expiresAt > 0 {
			existing.ExpiresAt = expiresAt
		}
		existing.LastRefreshAt = time.Now().UnixMilli()
		if email != "" {
			existing.Email = email
		}
		if uerr := st.UpdateVendorAccount(existing); uerr != nil {
			fail("保存账号失败：" + uerr.Error())
			return
		}
	} else {
		display := firstNonEmpty(email, "cline-"+shortToken(refresh))
		if _, cerr := st.CreateVendorAccount(&store.VendorAccount{
			Vendor:        vendorName,
			Name:          display,
			UID:           shortToken(refresh),
			Email:         email,
			AccessToken:   access,
			RefreshToken:  refresh,
			ExpiresAt:     expiresAt,
			LastRefreshAt: time.Now().UnixMilli(),
			Source:        "oauth",
			Enabled:       true,
			AutoCheckin:   false, // Cline 无签到概念
		}); cerr != nil {
			fail("保存账号失败：" + cerr.Error())
			return
		}
	}

	clinePendingMu.Lock()
	pending.Done, pending.Success, pending.Email = true, true, email
	clinePendingMu.Unlock()
}

// ClineOAuthPoll 处理 GET /admin/vendor-oauth/cline/poll?state=xxx。
func (h *Handler) ClineOAuthPoll(w http.ResponseWriter, r *http.Request) {
	state := strings.TrimSpace(r.URL.Query().Get("state"))
	if state == "" {
		writeJSONStatus(w, http.StatusBadRequest, map[string]string{"error": "缺少 state 参数"})
		return
	}
	p := getClinePending(state)
	if p == nil {
		writeJSONStatus(w, http.StatusOK, map[string]any{
			"ok": false, "pending": false,
			"error": "登录会话不存在或已过期，请重新发起登录",
		})
		return
	}

	clinePendingMu.Lock()
	done, success, errMsg, email := p.Done, p.Success, p.Err, p.Email
	clinePendingMu.Unlock()

	if !done {
		writeJSONStatus(w, http.StatusOK, map[string]any{
			"ok": false, "pending": true, "user_code": p.UserCode,
		})
		return
	}
	if !success {
		writeJSONStatus(w, http.StatusOK, map[string]any{
			"ok": false, "pending": false, "error": errMsg,
		})
		return
	}
	clinePendingMu.Lock()
	delete(clinePendingLogins, state)
	clinePendingMu.Unlock()
	writeJSONStatus(w, http.StatusOK, map[string]any{
		"ok": true, "pending": false, "name": email,
	})
}
