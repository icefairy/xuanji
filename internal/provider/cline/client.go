// Package cline 把 Cline（api.cline.bot）账号池接入璇玑的厂商账号池体系。
//
// 移植自独立进程 Cline-Proxy（/data/codes/Cline-Proxy，Go 8294 行）的核心：
//   - 账号池：多账号轮询 + 冷却 + 429「Try again in」恢复时长解析
//   - 登录态：workos: 前缀的 access token，过期用 refresh token 换新
//   - 转发：Cline 原生端点 /api/v1/chat/completions，X-Task-ID 传会话 id
//
// 有意**不**移植的部分（按实测用量取舍，见 HMEM #4024）：
//   - zen（opencode 免费模型）：uTLS/H2 指纹伪装 + 多 IP 代理池，属风控对抗；
//     实测本机仅 2 条记录（1 成功 1 失败），几乎未使用，收益远小于复杂度。
//   - 官方摘要压缩（compact.go 519 行）：仅 zen 超长上下文用。
//   - 管理后台（admin*.go 2600+ 行）：璇玑管理界面已覆盖。
package cline

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// DefaultEndpoint 是 Cline 官方 API 基址。
const DefaultEndpoint = "https://api.cline.bot"

// APIPathPrefix 是 Cline 的业务 API 前缀（对话端点 = 该前缀 + /chat/completions）。
const APIPathPrefix = "/api/v1"

// ChatPath 是 Cline 对话端点路径。
const ChatPath = APIPathPrefix + "/chat/completions"

// UserAgent 与真实 Cline 3.0.61 CLI 对齐（2026-09-12 MITM 抓包）。
// Cline 服务端会校验该指纹，改动需谨慎。
const UserAgent = "Cline/3.0.61 ai-sdk/openai-compatible/3.0.37 ai-sdk/provider-utils/5.0.30 runtime/bun/1.3.13"

// ClientHeaders 是 Cline 识别「官方 CLI 客户端」所需的请求头。
//
// ❗ 必需：2026-09-17 实测，缺少这些头直接请求会得到
// 403 "... is only available via Cline product surfaces. If you are using an old
// version of Cline, please update to the latest version" ——
// 即服务端按客户端身份判别，属风控范畴（与 CodeBuddy 的指纹机制同类）。
// 值取自 Cline-Proxy 的 defaultProxyConfig（MITM 真包对齐）。
var ClientHeaders = map[string]string{
	"User-Agent":         UserAgent,
	"HTTP-Referer":       "https://cline.bot",
	"X-Title":            "Cline",
	"X-IS-MULTIROOT":     "false",
	"X-CLIENT-TYPE":      "cline-cli",
	"X-CLIENT-VERSION":   "3.0.61",
	"X-PLATFORM":         "cli",
	"X-PLATFORM-VERSION": "3.0.61",
	"X-CORE-VERSION":     "0.0.82",
	"Accept":             "*/*",
	"Accept-Encoding":    "gzip, deflate, br, zstd",
}

// WorkOS 设备码登录参数（客户端 id 是 Cline 官方公开值）。
const workosClientID = "client_01K3A541FN8TA3EPPHTD2325AR"

// WorkOS 端点默认值；可由 Client 字段覆盖（测试指向 mock 用）。
const (
	defaultWorkOSDeviceAuthURL = "https://api.workos.com/user_management/authorize/device"
	defaultWorkOSAuthURL       = "https://api.workos.com/user_management/authenticate"
)

// AccessTokenPrefix 是 Cline access token 的前缀（上游要求带它）。
const AccessTokenPrefix = "workos:"

// Client 是与 Cline 上游通信的 HTTP 客户端。
type Client struct {
	// Endpoint Cline API 基址（默认 DefaultEndpoint）。
	Endpoint string
	// WorkOSDeviceAuthURL / WorkOSAuthURL 是 WorkOS 设备码登录端点；
	// 留空用官方地址。暴露为字段是为了测试能指向 mock（与 Endpoint 同理）。
	WorkOSDeviceAuthURL string
	WorkOSAuthURL       string
	http                *http.Client
}

// NewClient 创建客户端。endpoint 为空时用官方基址；timeout<=0 时用 30s。
func NewClient(endpoint string, timeout time.Duration) *Client {
	if strings.TrimSpace(endpoint) == "" {
		endpoint = DefaultEndpoint
	}
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	return &Client{
		Endpoint: strings.TrimRight(endpoint, "/"),
		http:     &http.Client{Timeout: timeout},
	}
}

// SetHTTPClient 注入自定义 HTTP 客户端（测试/代理用）。
func (c *Client) SetHTTPClient(hc *http.Client) { c.http = hc }

// httpClientForStream 返回用于**流式**请求的客户端：清掉 Client.Timeout。
//
// 为什么必须清（2026-10-14 实测）：Go 的 `http.Client.Timeout` 覆盖整个请求生命周期，
// **包括读取响应体**，会在流式转发期间把长时间输出的 SSE 流硬截断
//（codebuddy 已实测：duration 恒 120.0xx 秒而首 token 只用了 3.7s，落库 status=502）。
// 流式的时限应由调用方 ctx 与服务器 ReadTimeout 掌控。
//
// 返回浅拷贝（http.Client 可安全复制，共享同一 Transport 连接池），不改动原 client，
// 避免影响非流式请求的超时约束。
func (c *Client) httpClientForStream() *http.Client {
	if c == nil || c.http == nil {
		return &http.Client{}
	}
	cp := *c.http
	cp.Timeout = 0
	return &cp
}

// endpoint 返回规范化后的基址。
func (c *Client) endpoint() string {
	if c.Endpoint == "" {
		return DefaultEndpoint
	}
	return strings.TrimRight(c.Endpoint, "/")
}

// clineRefreshResp 是 Cline /auth/refresh 的响应。
type clineRefreshResp struct {
	Data struct {
		AccessToken  string `json:"accessToken"`
		RefreshToken string `json:"refreshToken"`
		ExpiresAt    any    `json:"expiresAt"`
	} `json:"data"`
}

// clineAuthResp 是 Cline /auth/register 的响应。
type clineAuthResp struct {
	Data struct {
		AccessToken  string `json:"accessToken"`
		RefreshToken string `json:"refreshToken"`
		ExpiresAt    any    `json:"expiresAt"`
		UserInfo     *struct {
			Email string `json:"email"`
		} `json:"userInfo"`
	} `json:"data"`
}

// RefreshToken 用 refresh token 换新的 access token。
func (c *Client) RefreshToken(refreshToken string) (*clineRefreshResp, error) {
	if strings.TrimSpace(refreshToken) == "" {
		return nil, fmt.Errorf("refresh token 为空")
	}
	body := map[string]string{
		"refreshToken": refreshToken,
		"grantType":    "refresh_token",
	}
	payload, _ := json.Marshal(body)

	req, err := http.NewRequest(http.MethodPost, c.endpoint()+APIPathPrefix+"/auth/refresh", bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", UserAgent)
	req.Header.Set("Accept", "*/*")
	req.Header.Set("Accept-Encoding", "gzip, deflate, br, zstd")
	req.Header.Set("Connection", "keep-alive")

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("cline refresh: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("cline refresh failed: %d %s", resp.StatusCode, truncate(string(b), 200))
	}
	var out clineRefreshResp
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("cline refresh decode: %w", err)
	}
	return &out, nil
}

// ParseExpiry 把 Cline 的 expiresAt（可能是毫秒数、数字或 RFC3339 串）统一成 Unix 毫秒。
func ParseExpiry(v any) int64 {
	switch x := v.(type) {
	case float64:
		return int64(x)
	case int64:
		return x
	case int:
		return int64(x)
	case string:
		if x == "" {
			return 0
		}
		for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
			if ts, err := time.Parse(layout, x); err == nil {
				return ts.UnixMilli()
			}
		}
		// 纯数字串
		if n, err := strconv.ParseInt(x, 10, 64); err == nil {
			return n
		}
	}
	return 0
}

// ---------------------------------------------------------------------------
// WorkOS 设备码登录（CLI 交互式添加账号；管理界面走同一套）
// ---------------------------------------------------------------------------

// DeviceAuthResp 是 WorkOS 设备授权的响应。
type DeviceAuthResp struct {
	DeviceCode              string `json:"device_code"`
	UserCode                string `json:"user_code"`
	VerificationURI         string `json:"verification_uri"`
	VerificationURIComplete string `json:"verification_uri_complete"`
	Interval                int    `json:"interval"`
	ExpiresIn               int    `json:"expires_in"`
}

// workosDeviceAuthURL 返回设备授权端点（测试可覆盖）。
func (c *Client) workosDeviceAuthURL() string {
	if strings.TrimSpace(c.WorkOSDeviceAuthURL) != "" {
		return c.WorkOSDeviceAuthURL
	}
	return defaultWorkOSDeviceAuthURL
}

// workosAuthURL 返回 token 轮询端点（测试可覆盖）。
func (c *Client) workosAuthURL() string {
	if strings.TrimSpace(c.WorkOSAuthURL) != "" {
		return c.WorkOSAuthURL
	}
	return defaultWorkOSAuthURL
}

// StartDeviceAuth 发起 WorkOS 设备授权，返回用户需要在浏览器打开的链接与验证码。
func (c *Client) StartDeviceAuth() (*DeviceAuthResp, error) {
	form := url.Values{"client_id": {workosClientID}}
	resp, err := c.http.PostForm(c.workosDeviceAuthURL(), form)
	if err != nil {
		return nil, fmt.Errorf("workos device auth: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("workos device auth failed: %d %s", resp.StatusCode, truncate(string(b), 200))
	}
	var d DeviceAuthResp
	if err := json.NewDecoder(resp.Body).Decode(&d); err != nil {
		return nil, fmt.Errorf("workos device auth decode: %w", err)
	}
	return &d, nil
}

// PollDeviceToken 轮询等待用户在浏览器完成授权，返回 WorkOS access/refresh token。
// 调用方应设置合理上限（expiresIn 秒）；authorization_pending 时按 interval 重试。
func (c *Client) PollDeviceToken(deviceCode string, interval, expiresIn int) (access, refresh string, err error) {
	deadline := time.Now().Add(time.Duration(expiresIn) * time.Second)
	cur := interval
	if cur < 5 {
		cur = 5
	}
	for time.Now().Before(deadline) {
		form := url.Values{
			"grant_type":  {"urn:ietf:params:oauth:grant-type:device_code"},
			"device_code": {deviceCode},
			"client_id":   {workosClientID},
		}
		resp, perr := c.http.PostForm(c.workosAuthURL(), form)
		if perr != nil {
			return "", "", fmt.Errorf("workos poll: %w", perr)
		}
		var a struct {
			AccessToken  string `json:"access_token"`
			RefreshToken string `json:"refresh_token"`
			Error        string `json:"error"`
			ErrorDesc    string `json:"error_description"`
		}
		derr := json.NewDecoder(resp.Body).Decode(&a)
		resp.Body.Close()
		if derr != nil {
			return "", "", fmt.Errorf("workos poll decode: %w", derr)
		}
		if resp.StatusCode == http.StatusOK {
			return a.AccessToken, a.RefreshToken, nil
		}
		switch a.Error {
		case "authorization_pending":
			time.Sleep(time.Duration(cur) * time.Second)
		case "slow_down":
			cur += 5
			time.Sleep(time.Duration(cur) * time.Second)
		default:
			desc := a.ErrorDesc
			if desc == "" {
				desc = a.Error
			}
			return "", "", fmt.Errorf("workos polling error: %s", desc)
		}
	}
	return "", "", fmt.Errorf("设备授权超时（用户未在有效期内完成登录）")
}

// RegisterWithCline 用 WorkOS token 在 Cline 侧注册，换取 Cline 自己的 access/refresh token。
func (c *Client) RegisterWithCline(workosAccess, workosRefresh string) (*clineAuthResp, error) {
	body := map[string]string{
		"accessToken":  workosAccess,
		"refreshToken": workosRefresh,
	}
	payload, _ := json.Marshal(body)
	req, err := http.NewRequest(http.MethodPost, c.endpoint()+APIPathPrefix+"/auth/register", bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", UserAgent)
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("cline register: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("cline register failed: %d %s", resp.StatusCode, truncate(string(b), 200))
	}
	var out clineAuthResp
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("cline register decode: %w", err)
	}
	return &out, nil
}

// ---------------------------------------------------------------------------
// 小工具
// ---------------------------------------------------------------------------

// truncate 截断字符串用于日志/错误信息（避免把整包响应体塞进错误）。
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

// envDefault 读环境变量，未设置返回默认值（便于本地抓包/测试指向 mock）。
func envDefault(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}
