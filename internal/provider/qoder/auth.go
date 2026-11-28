package qoder

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// 本文件实现 Qoder 的账号生命周期：设备码登录 + 令牌刷新 + 用户信息查询。
//
// 为什么必须自建：璇玑要能**独立**管理 Qoder 账号池，不能要求机器上装着 qodercli
// 并预先登录。设备授权流的参数（verifier/challenge/nonce/machine_id）全部可在
// 本地生成（2026-09-18 实测服务端接受），因此整个链路自给自足。
//
// 流程（自定义 Device Authorization Grant 变体，非标准 OAuth 授权码流）：
//  1. 本地生成 verifier(43~128 随机字符) + challenge=b64url_nopad(SHA256(verifier)) + nonce(uuid)
//  2. 让用户在浏览器打开 qoder.com/device/selectAccounts?... 完成授权
//  3. 每 interval 秒轮询 openapi.qoder.sh/api/v1/deviceToken/poll，404=pending
//  4. 200 拿到 token/refresh_token → 再查 /api/v1/userinfo 补全 uid/邮箱等

// 上游端点（设备流相关）。
const (
	// DefaultOpenAPIEndpoint 是认证/用户信息端点基址。
	DefaultOpenAPIEndpoint = "https://openapi.qoder.sh"
	// DefaultWebEndpoint 是浏览器授权页基址。
	DefaultWebEndpoint = "https://qoder.com"
	// prodClientID 是官方公开客户端标识（设备流需要，非秘密）。
	prodClientID = "e883ade2-e6e3-4d6d-adf7-f92ceff5fdcb"
	// deviceAuthPath 是设备授权落地页路径。
	deviceAuthPath = "/device/selectAccounts"
	// devicePollPath 是设备授权轮询路径。
	devicePollPath = "/api/v1/deviceToken/poll"
	// deviceRefreshPath 是设备令牌刷新路径。
	deviceRefreshPath = "/api/v1/deviceToken/refresh"
	// userInfoPath 是用户信息路径。
	userInfoPath = "/api/v1/userinfo"
	// jobTokenExchangePath 是 PAT 换令牌路径。
	jobTokenExchangePath = "/api/v1/jobToken/exchange"
)

// 设备流参数。
const (
	// DeviceFlowTimeout 是设备授权的最长等待时长。
	DeviceFlowTimeout = 5 * time.Minute
	// devicePollInterval 是轮询间隔（上游要求约 1 秒）。
	devicePollInterval = 1 * time.Second
	// refreshAheadSeconds 是提前刷新窗口（expire_time - 该值 < now 即刷新）。
	refreshAheadSeconds = 3600
)

// DeviceAuth 是一次设备授权的会话状态。
type DeviceAuth struct {
	// Verifier PKCE 风格的校验串（本地生成，不发给用户）。
	Verifier string
	// Challenge = base64url_nopad(SHA256(verifier))。
	Challenge string
	// Nonce 本次授权的一次性标识。
	Nonce string
	// MachineID 本次授权使用的机器标识（本地生成，服务端不校验）。
	MachineID string
	// AuthURL 用户需要在浏览器打开的授权地址。
	AuthURL string
	// CreatedAt 会话创建时间（用于超时清理）。
	CreatedAt time.Time
}

// DeviceLoginResult 是设备授权成功后的账号信息。
type DeviceLoginResult struct {
	AccessToken            string
	RefreshToken           string
	ExpireTime             int64 // Unix 秒
	RefreshTokenExpireTime int64 // Unix 秒
	UID                    string
	Name                   string
	Email                  string
	OrganizationID         string
	OrganizationTags       []string
	DataPolicyAgreed       bool
}

// StartDeviceAuth 生成一次设备授权会话（纯本地计算，无网络请求）。
func (c *Client) StartDeviceAuth() *DeviceAuth {
	verifier := randomVerifier()
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])
	nonce := newUUID()
	machineID := newUUID()

	url := fmt.Sprintf("%s%s?challenge=%s&challenge_method=S256&nonce=%s&machine_id=%s&client_id=%s",
		c.webEndpoint(), deviceAuthPath, challenge, nonce, machineID, prodClientID)

	return &DeviceAuth{
		Verifier:  verifier,
		Challenge: challenge,
		Nonce:     nonce,
		MachineID: machineID,
		AuthURL:   url,
		CreatedAt: time.Now(),
	}
}

// PollDeviceToken 轮询一次设备授权结果。
//
// 返回值语义：
//   - pending=true：用户尚未完成授权（上游 404），调用方应稍后重试
//   - pending=false 且 err=nil：授权完成，结果为账号信息
//   - err!=nil：硬错误（参数非法 / 上游异常），不应重试
func (c *Client) PollDeviceToken(ctx context.Context, auth *DeviceAuth) (*DeviceLoginResult, bool, error) {
	if auth == nil {
		return nil, false, fmt.Errorf("设备授权会话为空")
	}
	url := fmt.Sprintf("%s%s?nonce=%s&verifier=%s&challenge_method=S256",
		c.openAPIEndpoint(), devicePollPath, auth.Nonce, auth.Verifier)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, false, err
	}
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient().Do(req)
	if err != nil {
		// 传输层错误按 pending 处理（与官方 CLI 行为一致：网络抖动不算失败），
		// 由调用方的超时兜底，避免一次抖动就废掉整个授权会话。
		return nil, true, nil
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))

	if resp.StatusCode == http.StatusNotFound {
		return nil, true, nil // pending：用户还没在浏览器完成授权
	}
	if resp.StatusCode != http.StatusOK {
		return nil, false, fmt.Errorf("设备授权轮询失败: HTTP %d %s", resp.StatusCode, truncate(string(body), 200))
	}

	var dr struct {
		Token                 string `json:"token"`
		RefreshToken          string `json:"refresh_token"`
		ExpiresAt             string `json:"expires_at"`
		ExpiresIn             int64  `json:"expires_in"`
		RefreshTokenExpiresAt string `json:"refresh_token_expires_at"`
		RefreshTokenExpiresIn int64  `json:"refresh_token_expires_in"`
		UserID                string `json:"user_id"`
		UserName              string `json:"user_name"`
	}
	if err := json.Unmarshal(body, &dr); err != nil {
		return nil, false, fmt.Errorf("解析设备授权响应失败: %w", err)
	}
	token := firstNonEmpty(dr.Token, dr.RefreshToken)
	if token == "" {
		return nil, false, fmt.Errorf("设备授权响应缺少令牌: %s", truncate(string(body), 200))
	}

	out := &DeviceLoginResult{
		AccessToken:            token,
		RefreshToken:           dr.RefreshToken,
		ExpireTime:             parseExpiry(dr.ExpiresAt, dr.ExpiresIn),
		RefreshTokenExpireTime: parseExpiry(dr.RefreshTokenExpiresAt, dr.RefreshTokenExpiresIn),
		UID:                    dr.UserID,
		Name:                   dr.UserName,
	}
	// 补全 profile（失败不阻断登录：uid/email 仅为展示用）。
	if profile, perr := c.FetchUserInfo(ctx, token); perr == nil {
		if out.UID == "" {
			out.UID = profile.UID
		}
		if out.Name == "" {
			out.Name = profile.Name
		}
		out.Email = profile.Email
		out.OrganizationID = profile.OrganizationID
		out.OrganizationTags = profile.OrganizationTags
		out.DataPolicyAgreed = true
	}
	if out.UID == "" {
		return nil, false, fmt.Errorf("设备授权成功但拿不到 uid（请重试）")
	}
	return out, false, nil
}

// WaitDeviceAuth 完整跑完一次设备授权（供 CLI/测试用；服务内由前端驱动轮询）。
func (c *Client) WaitDeviceAuth(ctx context.Context, auth *DeviceAuth) (*DeviceLoginResult, error) {
	deadline := time.Now().Add(DeviceFlowTimeout)
	for time.Now().Before(deadline) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		res, pending, err := c.PollDeviceToken(ctx, auth)
		if err != nil {
			return nil, err
		}
		if !pending {
			return res, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(devicePollInterval):
		}
	}
	return nil, fmt.Errorf("设备授权超时（用户未在 %s 内完成登录）", DeviceFlowTimeout)
}

// UserInfo 是 /api/v1/userinfo 的关键字段。
type UserInfo struct {
	UID              string   `json:"uid"`
	Name             string   `json:"name"`
	Email            string   `json:"email"`
	OrganizationID   string   `json:"organization_id"`
	OrganizationName string   `json:"organization_name"`
	OrganizationTags []string `json:"organization_tags"`
}

// FetchUserInfo 查询账号资料（需要 access token）。
func (c *Client) FetchUserInfo(ctx context.Context, accessToken string) (*UserInfo, error) {
	if strings.TrimSpace(accessToken) == "" {
		return nil, fmt.Errorf("缺少 access token")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.openAPIEndpoint()+userInfoPath, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("User-Agent", "qoder/"+c.version())

	resp, err := c.httpClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("查询用户信息失败: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("查询用户信息失败: HTTP %d %s", resp.StatusCode, truncate(string(body), 200))
	}
	var out UserInfo
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("解析用户信息失败: %w", err)
	}
	return &out, nil
}

// RefreshToken 用 refresh token 换新的访问令牌。
//
// 上游没有轮换 refresh_token（返回体里通常只有新 token），因此刷新后
// refresh token 保持不变。
func (c *Client) RefreshToken(ctx context.Context, refreshToken string) (*DeviceLoginResult, error) {
	if strings.TrimSpace(refreshToken) == "" {
		return nil, fmt.Errorf("refresh token 为空")
	}
	payload, _ := json.Marshal(map[string]string{"refresh_token": refreshToken})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		c.openAPIEndpoint()+deviceRefreshPath, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "qoder/"+c.version())

	resp, err := c.httpClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("刷新令牌失败: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("刷新令牌失败: HTTP %d %s", resp.StatusCode, truncate(string(body), 200))
	}

	var rr struct {
		Token                 string `json:"token"`
		DeviceToken           string `json:"device_token"`
		AccessToken           string `json:"access_token"`
		RefreshToken          string `json:"refresh_token"`
		ExpiresAt             string `json:"expires_at"`
		ExpiresIn             int64  `json:"expires_in"`
		RefreshTokenExpiresAt string `json:"refresh_token_expires_at"`
		RefreshTokenExpiresIn int64  `json:"refresh_token_expires_in"`
	}
	if err := json.Unmarshal(body, &rr); err != nil {
		return nil, fmt.Errorf("解析刷新响应失败: %w", err)
	}
	token := firstNonEmpty(rr.Token, rr.DeviceToken, rr.AccessToken)
	if token == "" {
		return nil, fmt.Errorf("刷新响应缺少令牌: %s", truncate(string(body), 200))
	}
	nextRefresh := firstNonEmpty(rr.RefreshToken, refreshToken)
	return &DeviceLoginResult{
		AccessToken:            token,
		RefreshToken:           nextRefresh,
		ExpireTime:             parseExpiry(rr.ExpiresAt, rr.ExpiresIn),
		RefreshTokenExpireTime: parseExpiry(rr.RefreshTokenExpiresAt, rr.RefreshTokenExpiresIn),
	}, nil
}

// ---------------------------------------------------------------------------
// 端点与工具
// ---------------------------------------------------------------------------

// openAPIEndpoint 返回认证端点基址。
func (c *Client) openAPIEndpoint() string {
	if c == nil || strings.TrimSpace(c.OpenAPIEndpoint) == "" {
		return DefaultOpenAPIEndpoint
	}
	return strings.TrimRight(c.OpenAPIEndpoint, "/")
}

// webEndpoint 返回浏览器授权页基址。
func (c *Client) webEndpoint() string {
	if c == nil || strings.TrimSpace(c.WebEndpoint) == "" {
		return DefaultWebEndpoint
	}
	return strings.TrimRight(c.WebEndpoint, "/")
}

// randomVerifier 生成 43~128 个 URL 安全随机字符（PKCE 规范允许的字符集）。
func randomVerifier() string {
	const charset = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-._~"
	var b [64]byte
	if _, err := cryptoRead(b[:]); err != nil {
		return newUUID() + newUUID()
	}
	out := make([]byte, len(b))
	for i, v := range b {
		out[i] = charset[int(v)%len(charset)]
	}
	return string(out)
}

// parseExpiry 把「RFC3339 字符串」或「相对秒数」统一成 Unix 秒。
func parseExpiry(abs string, in int64) int64 {
	if s := strings.TrimSpace(abs); s != "" {
		for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02T15:04:05.000Z"} {
			if ts, err := time.Parse(layout, s); err == nil {
				return ts.Unix()
			}
		}
	}
	if in > 0 {
		return time.Now().Unix() + in
	}
	return 0
}

// firstNonEmpty 返回第一个非空字符串。
func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
