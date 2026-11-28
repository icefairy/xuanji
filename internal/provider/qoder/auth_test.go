package qoder

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/icefairy/xuanji/internal/provider/vendor"
)

// 本文件验证「账号生命周期自持」的关键性质：设备码登录参数全部本地生成、
// 轮询语义正确（404=pending）、令牌刷新可写回。这些是**摆脱 qodercli 依赖**的基础，
// 因为璇玑必须能独立添加账号。

// TestStartDeviceAuthSelfGenerated 验证设备流参数完全本地生成。
//
// 关键断言：machine_id 是**我们造的**（服务端不校验），verifier/challenge 满足
// PKCE 规范，且 challenge 确实是 verifier 的 SHA256（否则上游会拒）。
func TestStartDeviceAuthSelfGenerated(t *testing.T) {
	c := NewClient("", 0)
	a := c.StartDeviceAuth()

	if a.MachineID == "" || a.Nonce == "" || a.Verifier == "" {
		t.Fatal("设备流参数不应为空")
	}
	// 每次调用都应是新会话（nonce/machine_id 不复用）。
	b := c.StartDeviceAuth()
	if b.Nonce == a.Nonce || b.MachineID == a.MachineID {
		t.Fatal("每次 StartDeviceAuth 都应生成新 nonce/machine_id")
	}

	// verifier 长度须在 PKCE 允许范围（43~128）。
	if n := len(a.Verifier); n < 43 || n > 128 {
		t.Fatalf("verifier 长度 %d 超出 PKCE 范围", n)
	}
	// challenge 必须等于 base64url_nopad(SHA256(verifier))。
	sum := sha256.Sum256([]byte(a.Verifier))
	if want := base64.RawURLEncoding.EncodeToString(sum[:]); a.Challenge != want {
		t.Fatalf("challenge 与 verifier 不匹配:\n got=%s\nwant=%s", a.Challenge, want)
	}
	// 授权 URL 必须带上全部必需参数。
	for _, p := range []string{a.Challenge, a.Nonce, a.MachineID, "challenge_method=S256", "client_id="} {
		if !strings.Contains(a.AuthURL, p) {
			t.Fatalf("授权 URL 缺少参数 %q: %s", p, a.AuthURL)
		}
	}
}

// TestPollDeviceTokenPending 验证 404 被当作 pending（而非错误）。
//
// 这是与 Cline/WorkOS 设备流最关键的差异：上游用 404 表示「用户还没授权」，
// 若当成错误透出，用户永远看不到授权页。
func TestPollDeviceTokenPending(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"errorCode":"NotFound"}`))
	}))
	defer srv.Close()

	c := NewClient("", 0)
	c.OpenAPIEndpoint = srv.URL
	a := c.StartDeviceAuth()

	res, pending, err := c.PollDeviceToken(context.Background(), a)
	if err != nil {
		t.Fatalf("404 不应报错: %v", err)
	}
	if !pending {
		t.Fatal("404 应被视为 pending")
	}
	if res != nil {
		t.Fatal("pending 时不应返回结果")
	}
}

// TestPollDeviceTokenSuccess 验证授权成功后解析出令牌与账号信息。
func TestPollDeviceTokenSuccess(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "userinfo") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"uid":"u-9","name":"九号","email":"a@b.c","organization_id":"org-1","organization_tags":["t1"]}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"token":"dt-token","refresh_token":"drt-refresh","expires_in":3600,"refresh_token_expires_in":86400,"user_id":"u-9","user_name":"九号"}`))
	}))
	defer srv.Close()

	c := NewClient("", 0)
	c.OpenAPIEndpoint = srv.URL
	a := c.StartDeviceAuth()

	res, pending, err := c.PollDeviceToken(context.Background(), a)
	if err != nil {
		t.Fatalf("PollDeviceToken: %v", err)
	}
	if pending {
		t.Fatal("不应是 pending")
	}
	if res.AccessToken != "dt-token" || res.RefreshToken != "drt-refresh" {
		t.Fatalf("令牌解析错误: %+v", res)
	}
	if res.UID != "u-9" || res.Email != "a@b.c" {
		t.Fatalf("账号信息未补全: %+v", res)
	}
	if res.OrganizationID != "org-1" || len(res.OrganizationTags) != 1 {
		t.Fatalf("组织信息未补全: %+v", res)
	}
	if res.ExpireTime <= time.Now().Unix() {
		t.Fatalf("expire_time 应由 expires_in 推算: %d", res.ExpireTime)
	}
}

// TestPollDeviceTokenHardError 验证非 200/404 是硬错误（参数非法等，不该重试）。
func TestPollDeviceTokenHardError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"errorMessage":"invalid verifier"}`))
	}))
	defer srv.Close()

	c := NewClient("", 0)
	c.OpenAPIEndpoint = srv.URL
	if _, _, err := c.PollDeviceToken(context.Background(), c.StartDeviceAuth()); err == nil {
		t.Fatal("4xx（非 404）应为硬错误")
	}
}

// TestRefreshToken 验证令牌刷新解析（含 refresh token 不轮换的兜底）。
func TestRefreshToken(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]string
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req["refresh_token"] != "drt-old" {
			t.Errorf("请求应带上 refresh_token，实际 %v", req)
		}
		w.Header().Set("Content-Type", "application/json")
		// 上游通常不返回新 refresh token
		_, _ = w.Write([]byte(`{"token":"dt-new","expires_in":7200}`))
	}))
	defer srv.Close()

	c := NewClient("", 0)
	c.OpenAPIEndpoint = srv.URL
	res, err := c.RefreshToken(context.Background(), "drt-old")
	if err != nil {
		t.Fatalf("RefreshToken: %v", err)
	}
	if res.AccessToken != "dt-new" {
		t.Fatalf("access token = %q", res.AccessToken)
	}
	// 上游没给新 refresh token 时不应把它清空（否则下次无法刷新）。
	if res.RefreshToken != "drt-old" {
		t.Fatalf("refresh token 应保留原值，实际 %q", res.RefreshToken)
	}
}

// TestAddAccountPersistsWithoutExternalFiles 是「不依赖外部凭据」的核心回归：
// 添加账号后，池能在没有任何 ~/.qoder/.auth 的机器上工作（凭证全来自 DB）。
func TestAddAccountPersistsWithoutExternalFiles(t *testing.T) {
	p := newTestPool(t, "http://127.0.0.1:1") // 库里一开始没有账号

	acct, updated, err := p.AddAccount(context.Background(), &DeviceLoginResult{
		AccessToken:            "dt-1",
		RefreshToken:           "drt-1",
		ExpireTime:             time.Now().Add(2 * time.Hour).Unix(),
		RefreshTokenExpireTime: time.Now().Add(100 * time.Hour).Unix(),
		UID:                    "u-self-managed",
		Name:                   "自管账号",
		Email:                  "self@example.com",
		OrganizationID:         "org-9",
		OrganizationTags:       []string{"tag"},
	}, "")
	if err != nil {
		t.Fatalf("AddAccount: %v", err)
	}
	if updated {
		t.Fatal("首次添加不应是更新")
	}
	if acct.ID == 0 {
		t.Fatal("应返回落库后的 id")
	}

	// 账号必须能被选中（说明池只依赖 DB）。
	picked, err := p.PickAccount(nil)
	if err != nil {
		t.Fatalf("PickAccount: %v", err)
	}
	if picked.UID != "u-self-managed" {
		t.Fatalf("选中的账号 uid = %q", picked.UID)
	}

	// 凭证可从 DB 完整重建（含自产签名字段）。
	cred, machine, err := p.credentialFor(picked)
	if err != nil {
		t.Fatalf("credentialFor: %v", err)
	}
	if cred.UID != "u-self-managed" || cred.OrganizationID != "org-9" {
		t.Fatalf("凭证重建不完整: %+v", cred)
	}
	if machine == "" {
		t.Fatal("应有机器标识")
	}
	if cred.EncryptUserInfo == "" || cred.Key == "" {
		t.Fatal("自产签名字段应为空")
	}
}

// TestAddAccountIdempotentByUID 验证同 uid 重复添加是「更新」而非新建。
func TestAddAccountIdempotentByUID(t *testing.T) {
	p := newTestPool(t, "http://127.0.0.1:1")
	res := &DeviceLoginResult{
		AccessToken: "dt-1", RefreshToken: "drt-1",
		ExpireTime: time.Now().Add(time.Hour).Unix(), UID: "u-1", Name: "n",
	}
	first, _, err := p.AddAccount(context.Background(), res, "")
	if err != nil {
		t.Fatalf("AddAccount: %v", err)
	}

	res.AccessToken = "dt-2"
	second, updated, err := p.AddAccount(context.Background(), res, "")
	if err != nil {
		t.Fatalf("AddAccount 第二次: %v", err)
	}
	if !updated {
		t.Fatal("同 uid 应报告为更新")
	}
	if second.ID != first.ID {
		t.Fatalf("应复用同一行，id %d -> %d", first.ID, second.ID)
	}

	accounts, err := p.store.ListVendorAccounts("qoder")
	if err != nil {
		t.Fatalf("ListVendorAccounts: %v", err)
	}
	if len(accounts) != 1 {
		t.Fatalf("应有 1 个账号，实际 %d", len(accounts))
	}
	if accounts[0].AccessToken != "dt-2" {
		t.Fatalf("令牌未更新: %q", accounts[0].AccessToken)
	}
}

// TestPickAccountRotates 验证多账号按游标轮询（真正的账号池语义）。
func TestPickAccountRotates(t *testing.T) {
	p := newTestPool(t, "http://127.0.0.1:1")
	for _, uid := range []string{"u-a", "u-b", "u-c"} {
		if _, _, err := p.AddAccount(context.Background(), &DeviceLoginResult{
			AccessToken: "dt-" + uid, RefreshToken: "drt-" + uid,
			ExpireTime: time.Now().Add(time.Hour).Unix(), UID: uid,
		}, ""); err != nil {
			t.Fatalf("AddAccount(%s): %v", uid, err)
		}
	}

	seen := map[string]int{}
	for i := 0; i < 6; i++ {
		a, err := p.PickAccount(nil)
		if err != nil {
			t.Fatalf("PickAccount: %v", err)
		}
		seen[a.UID]++
	}
	// 轮询应覆盖全部账号（而不是总选同一个）。
	if len(seen) != 3 {
		t.Fatalf("应轮询到 3 个账号，实际 %v", seen)
	}
	for uid, n := range seen {
		if n != 2 {
			t.Fatalf("6 次轮询应各命中 2 次，%s 命中 %d 次", uid, n)
		}
	}
}

// TestForwardFailsOverAcrossAccounts 是账号池的核心价值回归：
// 第一个账号 401 时自动换到下一个账号并成功。
func TestForwardFailsOverAcrossAccounts(t *testing.T) {
	var calls []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		calls = append(calls, auth)
		// 第一个账号（fakeCredential 的 dt-xxxx 路径）无法区分账号，
		// 因此用「第几次调用」模拟：第一次 401，之后成功。
		if len(calls) == 1 {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte("unauthorized"))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(upstreamEnvelope(`{"choices":[{"delta":{"content":"第二个号成功"},"index":0}]}`)))
		_, _ = w.Write([]byte("event:finish\ndata:{}\n\n"))
	}))
	defer srv.Close()

	p := newTestPool(t, srv.URL)
	for _, uid := range []string{"u-1", "u-2"} {
		if _, _, err := p.AddAccount(context.Background(), &DeviceLoginResult{
			AccessToken: "dt-" + uid, RefreshToken: "drt-" + uid,
			ExpireTime: time.Now().Add(time.Hour).Unix(), UID: uid,
		}, ""); err != nil {
			t.Fatalf("AddAccount(%s): %v", uid, err)
		}
	}

	res, err := p.Forward(context.Background(), vendor.ForwardOptions{
		Body: []byte(`{"model":"qfmodel","messages":[{"role":"user","content":"hi"}]}`),
	})
	if err != nil {
		t.Fatalf("Forward: %v", err)
	}
	if res.Status != http.StatusOK {
		t.Fatalf("status = %d（应换号后成功）", res.Status)
	}
	if !strings.Contains(string(res.Body), "第二个号成功") {
		t.Fatalf("未拿到第二个账号的响应: %s", truncate(string(res.Body), 200))
	}
	if res.Attempts < 2 {
		t.Fatalf("应尝试了至少 2 个账号，实际 %d", res.Attempts)
	}
	if len(calls) < 2 {
		t.Fatalf("应有至少 2 次上游调用，实际 %d", len(calls))
	}
}
