package admin

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/icefairy/xuanji/internal/provider/qoder"
)

// 本文件提供 Qoder 账号池的管理接口：设备码登录添加账号 + 手工导入本机登录态（兼容）。
//
// 与 CodeBuddy/Cline 的差异：Qoder 没有「用 refresh token 换账号信息」的导入接口，
// 因此**主路径是设备码登录**——璇玑自己生成 verifier/challenge/nonce/machine_id，
// 用户在浏览器授权后由璇玑轮询拿令牌并落库。全程不依赖机器上装 qodercli。
//
// 与 Cline 的设备流（WorkOS）关键差异：
//   - 这里的 poll 端点**未授权时返回 404**，不能直接透传给上游（会被当成错误）
//   - 需要服务端持续轮询直到用户完成，因此起有硬超时的 goroutine

// qoderDeviceLoginTTL 是设备授权会话的保留时长。
const qoderDeviceLoginTTL = 5 * time.Minute

// qoderLogin 记录一次进行中的设备授权。
type qoderLogin struct {
	auth      *qoder.DeviceAuth
	startedAt time.Time
	done      bool
	err       string
	accountID int64
}

var (
	qoderLoginsMu sync.Mutex
	qoderLogins   = map[string]*qoderLogin{}
)

// QoderOAuthStart 发起一次设备码登录（POST /admin/vendor-oauth/qoder/start）。
//
// 返回 auth_url 与 state，前端把 URL 展示给用户后开始轮询 /poll。
func (h *Handler) QoderOAuthStart(w http.ResponseWriter, r *http.Request) {
	pool, ok := h.vendorPoolFor("qoder").(*qoder.Pool)
	if !ok || pool == nil {
		writeJSONStatus(w, http.StatusServiceUnavailable, map[string]string{
			"error": "Qoder 账号池未初始化：请先配置 upstream.<name>.vendor=qoder（或 type=qoder）并重启服务",
		})
		return
	}

	auth := pool.Client().StartDeviceAuth()
	state := auth.Nonce

	qoderLoginsMu.Lock()
	// 顺带清理过期会话，避免内存泄漏
	for k, v := range qoderLogins {
		if time.Since(v.startedAt) > qoderDeviceLoginTTL {
			delete(qoderLogins, k)
		}
	}
	qoderLogins[state] = &qoderLogin{auth: auth, startedAt: time.Now()}
	qoderLoginsMu.Unlock()

	// 服务端后台跑完整流程（含硬超时），前端只查进度。
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), qoderDeviceLoginTTL)
		defer cancel()

		res, err := pool.Client().WaitDeviceAuth(ctx, auth)
		qoderLoginsMu.Lock()
		defer qoderLoginsMu.Unlock()
		entry, ok := qoderLogins[state]
		if !ok {
			return // 会话已被清理
		}
		entry.done = true
		if err != nil {
			entry.err = err.Error()
			return
		}
		acct, _, aerr := pool.AddAccount(context.Background(), res, "")
		if aerr != nil {
			entry.err = "保存账号失败: " + aerr.Error()
			return
		}
		entry.accountID = acct.ID
	}()

	writeJSONStatus(w, http.StatusOK, map[string]any{
		"ok":       true,
		"auth_url": auth.AuthURL,
		"state":    state,
	})
}

// QoderOAuthPoll 查询设备码登录进度（GET /admin/vendor-oauth/qoder/poll?state=）。
func (h *Handler) QoderOAuthPoll(w http.ResponseWriter, r *http.Request) {
	state := strings.TrimSpace(r.URL.Query().Get("state"))
	qoderLoginsMu.Lock()
	entry, ok := qoderLogins[state]
	qoderLoginsMu.Unlock()
	if !ok {
		writeJSONStatus(w, http.StatusOK, map[string]any{
			"ok": false, "error": "登录会话不存在或已过期，请重新发起"})
		return
	}
	if !entry.done {
		// 与 Cline 设备流保持同一约定：pending 时 ok=false + pending=true。
		// （前端把 ok 当作「已出终态」的信号，写成 ok=true 会被误判为登录成功。）
		writeJSONStatus(w, http.StatusOK, map[string]any{"ok": false, "pending": true})
		return
	}
	// 完成后清理会话（前端已拿到结果，不必保留）。
	qoderLoginsMu.Lock()
	delete(qoderLogins, state)
	qoderLoginsMu.Unlock()

	if entry.err != "" {
		writeJSONStatus(w, http.StatusOK, map[string]any{"ok": false, "error": entry.err})
		return
	}
	writeJSONStatus(w, http.StatusOK, map[string]any{
		"ok": true, "pending": false, "account_id": entry.accountID,
		"message": "账号已添加",
	})
}

// QoderImportLocal 从本机 qodercli 登录态导入（**兼容路径**）。
//
// 这条路径只有在机器上装着 qodercli 且已登录时可用，属于便利功能而非必需：
// 主路径是设备码登录（QoderOAuthStart）。两者写入的账号结构完全一致。
func (h *Handler) QoderImportLocal(w http.ResponseWriter, r *http.Request) {
	st := h.store
	if st == nil {
		writeJSONStatus(w, http.StatusServiceUnavailable, map[string]string{"error": "store 不可用"})
		return
	}
	pool, ok := h.vendorPoolFor("qoder").(*qoder.Pool)
	if !ok || pool == nil {
		writeJSONStatus(w, http.StatusServiceUnavailable, map[string]string{
			"error": "Qoder 账号池未初始化：请先配置 upstream.<name>.vendor=qoder（或 type=qoder）并重启服务",
		})
		return
	}

	var req struct {
		DryRun bool `json:"dry_run"`
	}
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&req)
	}

	client := pool.Client()
	cred, _, err := client.LoadCredential("")
	if err != nil {
		writeJSONStatus(w, http.StatusBadRequest, map[string]string{
			"error": "读取本机 qodercli 登录态失败（该路径需要本机已登录 qodercli；" +
				"也可以改用「添加账号」走设备码登录）: " + err.Error(),
		})
		return
	}
	if strings.TrimSpace(cred.UID) == "" {
		writeJSONStatus(w, http.StatusBadRequest, map[string]string{"error": "本机登录态缺少 uid"})
		return
	}

	res := &qoder.DeviceLoginResult{
		AccessToken:      cred.AccessToken,
		RefreshToken:     cred.RefreshToken,
		ExpireTime:       cred.ExpireTime,
		UID:              cred.UID,
		Name:             cred.Name,
		Email:            cred.Email,
		OrganizationID:   cred.OrganizationID,
		OrganizationTags: cred.OrganizationTags,
		DataPolicyAgreed: cred.DataPolicyAgreed,
	}
	if req.DryRun {
		existing, _ := st.FindVendorAccount("qoder", cred.UID)
		action := "created"
		if existing != nil {
			action = "updated"
		}
		writeJSONStatus(w, http.StatusOK, map[string]any{
			"ok": true, "dry_run": true, "action": action,
			"uid": cred.UID, "name": res.Name, "email": res.Email,
		})
		return
	}

	acct, updated, err := pool.AddAccount(r.Context(), res, "")
	if err != nil {
		writeJSONStatus(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	action := "created"
	if updated {
		action = "updated"
	}
	writeJSONStatus(w, http.StatusOK, map[string]any{
		"ok": true, "action": action, "id": acct.ID,
		"uid": acct.UID, "name": acct.Name, "email": acct.Email,
	})
}
