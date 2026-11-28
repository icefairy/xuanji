// Package codebuddy 实现腾讯 CodeBuddy 账号的上游适配：
// OAuth 登录、令牌自动刷新、每日随机签到、积分查询，以及与账号池配合的转发。
//
// 该包移植自 Node 版 CodeBuddy-API-Proxy（core/auth.js、checkin.js、credits.js、
// checkinScheduler.js），保留其关键行为与阈值，便于行为对齐与回归校对：
//   - 登录：state + 轮询（非 redirect 回调），authUrl 可在任意设备打开
//   - 刷新：过期前 60s 自动刷新（tokenRefreshAhead）
//   - 签到：05:00–09:00 随机 + 秒级抖动，错过窗口立即补签，失败 5 分钟后重试
//   - 积分：剩余 ≤ 0 且总量 > 0 视为耗尽，池模式跳过
//
// 之所以内建到网关而不是继续跑独立代理进程：签到是纯代码定时任务，无需人工点按；
// 登录只需在浏览器打开一次 authUrl，与网关自身的 HTTP 服务共用进程即可。
package codebuddy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"
)

// 平台 → 上游端点。**写死在代码里，不需要用户在页面上填写、也不落配置表。**
//
// 为什么要按平台分端点（2026-11-09 实测）：CodeBuddy 国内版与国际版是两套独立
// 部署，token 与 refresh_token 都**平台绑定**——拿国际版 token 打
// copilot.tencent.com 被 APISIX 直接 401，拿国内版 token 打 www.codebuddy.ai
// 同样 401；刷新的 X-Refresh-Token 更是只在该平台自己的端点上才认。
// 因此端点必须跟**账号**走，而不是跟网关配置走（Client.Endpoint 仅作
// domain 缺失时的兜底）。
const (
	// PlatformChina 是 CodeBuddy 国内版（copilot.tencent.com / www.codebuddy.cn）。
	PlatformChina = "china"
	// PlatformInternational 是 CodeBuddy 国际版（www.codebuddy.ai）。
	PlatformInternational = "international"

	// ChinaEndpoint 国内版后端。
	ChinaEndpoint = "https://copilot.tencent.com"
	// InternationalEndpoint 国际版后端。
	InternationalEndpoint = "https://www.codebuddy.ai"
)

// PlatformEndpoints 是平台到端点的写死映射（导出供管理页展示/测试比对）。
var PlatformEndpoints = map[string]string{
	PlatformChina:         ChinaEndpoint,
	PlatformInternational: InternationalEndpoint,
}

// PlatformOfDomain 按账号认证域推断平台。
//
// 只做**平台归类**，域名本身仍然来自登录/刷新响应（不需要用户输入）：
//   - *.codebuddy.ai / *.workbuddy.ai          → 国际版
//   - *.codebuddy.cn / *.tencent.com / *.copilot.qq.com → 国内版
//   - 其他 .cn                        → 国内版（保守，国内域名走国内端点）
//   - 其余（含空串）                  → 空串（调用方回落到 Client.Endpoint）
func PlatformOfDomain(domain string) string {
	h := strings.ToLower(strings.TrimSpace(domain))
	h = strings.TrimPrefix(h, "https://")
	h = strings.TrimPrefix(h, "http://")
	if i := strings.IndexAny(h, "/?#"); i >= 0 {
		h = h[:i]
	}
	if i := strings.Index(h, ":"); i >= 0 {
		h = h[:i]
	}
	switch {
	case h == "":
		return ""
	case h == "codebuddy.ai" || strings.HasSuffix(h, ".codebuddy.ai"),
		h == "workbuddy.ai" || strings.HasSuffix(h, ".workbuddy.ai"):
		return PlatformInternational
	case h == "codebuddy.cn" || strings.HasSuffix(h, ".codebuddy.cn"),
		h == "tencent.com" || strings.HasSuffix(h, ".tencent.com"),
		h == "copilot.qq.com" || strings.HasSuffix(h, ".copilot.qq.com"):
		return PlatformChina
	case strings.HasSuffix(h, ".cn"):
		return PlatformChina
	}
	return ""
}

// EndpointForDomain 返回该认证域对应的端点（未知域返回空串，由调用方兜底）。
func EndpointForDomain(domain string) string {
	return PlatformEndpoints[PlatformOfDomain(domain)]
}

// CanonicalDomain 把认证域归一成该平台的规范域名。
//
// 为什么要归一（2026-11-09 实测）：国际版历史上有两个入口 www.workbuddy.ai 与
// www.codebuddy.ai，指向**同一套账号与积分体系**（同一 uin，签到/积分/对话接口
// 两边都通，refresh_token 在两个端点都能换出新令牌）。留下两种写法只会让管理页
// 看起来像两个平台。因此统一按 codebuddy.ai 记：
//   - 国内版：www.codebuddy.cn / copilot.tencent.com 等保持原样（各自是真实认证域）
//   - 国际版：*.workbuddy.ai → www.codebuddy.ai
//
// 非官方域名原样返回（本地 mock / 自建反代不能被改写）。
func CanonicalDomain(domain string) string {
	d := strings.ToLower(strings.TrimSpace(domain))
	if d == "" {
		return ""
	}
	host := d
	host = strings.TrimPrefix(host, "https://")
	host = strings.TrimPrefix(host, "http://")
	if i := strings.IndexAny(host, "/?#"); i >= 0 {
		host = host[:i]
	}
	if i := strings.Index(host, ":"); i >= 0 {
		host = host[:i]
	}
	// 只归一官方国际版入口；其它（含自建反代、staging）一律原样返回。
	if host == "workbuddy.ai" || strings.HasSuffix(host, ".workbuddy.ai") {
		if host == "www.workbuddy.ai" || host == "workbuddy.ai" {
			return "www.codebuddy.ai"
		}
		// staging/www2 之类非官方入口保持原样，避免把非生产域错误改写
		return domain
	}
	return domain
}

// 上游默认配置（与 Node 版 config.js 一致）。
const (
	// DefaultEndpoint 国内版后端；国际版为 https://www.codebuddy.ai。
	DefaultEndpoint = ChinaEndpoint
	// authPrefixPath 认证接口前缀。
	authPrefixPath = "/plugin"
	// DefaultPlatform 平台标识（OAuth 申请 state 时使用）。
	DefaultPlatform = "VSCode"
	// WorkBuddyClientVersion 是签到/积分接口要求的客户端版本号。
	// 这两个接口会校验客户端身份标识头，缺失时返回 10085「请求不合法」。
	WorkBuddyClientVersion = "5.3.14"
	// DefaultSDKVersion 是 x-stainless-package-version。
	// 实测：2.158.0 及以前为 6.25.0，2.17x 起底层 stainless SDK 升到 7.39.0
	// （2.177.1 / 2.178.1 均为 7.39.0）。
	DefaultSDKVersion = "7.39.0"
	// DefaultRuntimeVersion 是 x-stainless-runtime-version（Node 版本）。
	// 实测 2.151.0 → 2.178.1 一直是 v26.3.0。
	DefaultRuntimeVersion = "v26.3.0"
	// DefaultCLIVersion 是转发请求的 CLI 指纹版本（探测不到本机版本时的兜底）。
	DefaultCLIVersion = "2.178.1"
)

// 上游业务状态码。
const (
	// codeOK 成功。
	codeOK = 0
	// codeAuthPending 登录尚未完成（OAuth 轮询中的正常态，继续轮询）。
	codeAuthPending = 11217
	// codeAlreadyCheckedIn 今日已签到（业务正常态，不算失败）。
	codeAlreadyCheckedIn = 10001
)

// Client 是与账号无关的 CodeBuddy 上游客户端（endpoint / 超时 / 指纹版本）。
// 账号相关的令牌与身份由调用方通过 Account 传入。
type Client struct {
	// Endpoint 后端地址，空则用 DefaultEndpoint。
	Endpoint string
	// HTTP 用于所有出站请求；nil 则用默认客户端。
	HTTP *http.Client
	// CLIVersion 指纹版本（User-Agent: CLI/<v> CodeBuddy/<v>）。
	CLIVersion string
	// SDKVersion / RuntimeVersion 是 x-stainless-* 指纹字段。
	SDKVersion     string
	RuntimeVersion string
	Log            *slog.Logger
}

// NewClient 构造客户端。endpoint 为空则用默认后端。
func NewClient(endpoint string, timeout time.Duration) *Client {
	if strings.TrimSpace(endpoint) == "" {
		endpoint = DefaultEndpoint
	}
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	return &Client{
		Endpoint: strings.TrimRight(endpoint, "/"),
		HTTP:     &http.Client{Timeout: timeout},
		// 默认用内置兜底版本；需要跟随本机已装 CLI 时由调用方用
		// DetectCLIVersion() 覆盖（main.go 建池处已这么做，见 newVendorPool）。
		CLIVersion:     DefaultCLIVersion,
		SDKVersion:     DefaultSDKVersion,
		RuntimeVersion: DefaultRuntimeVersion,
		Log:            slog.Default(),
	}
}

// log 返回可用日志器（零值 Client 安全）。
func (c *Client) logger() *slog.Logger {
	if c == nil || c.Log == nil {
		return slog.Default()
	}
	return c.Log
}

// endpoint 返回归一化后端地址（domain 未知时的兜底端点）。
func (c *Client) endpoint() string {
	if c == nil || strings.TrimSpace(c.Endpoint) == "" {
		return DefaultEndpoint
	}
	return strings.TrimRight(c.Endpoint, "/")
}

// endpointFor 返回**该账号**应使用的端点：按账号认证域推断平台后取写死的端点。
//
// 账号 domain 为空或无法归类时回落到 Client.Endpoint（历史行为不变）。
// 所有账号相关的出站请求（刷新令牌、拉账号信息、签到、积分、转发）都必须
// 走这里，不要再直接用 c.endpoint()——那会让国际版账号被发到国内端点而 401。
//
// 例外：Client.Endpoint 指向**非官方地址**（本地 mock、自建反代、单测 httptest）
// 时一律以它为准。理由是那种场景下用户/测试明确指定了"所有请求都去这里"，
// 再按 domain 改写会绕过它（历史上本地代理方案的配置就会失效）。
func (c *Client) endpointFor(domain string) string {
	if !c.usesOfficialEndpoint() {
		return c.endpoint()
	}
	if ep := EndpointForDomain(domain); ep != "" {
		return ep
	}
	return c.endpoint()
}

// officialEndpointHosts 是「属于官方部署」的主机名集合。
//
// 除两个规范端点外，把 www.workbuddy.ai 也算进来：它是同一个国际版后端的
// 另一个入口（2026-11-09 实测官方 CLI 指纹与国内/国际端点互通），
// 历史配置里 vendor_endpoint 可能写的就是它。把它们都视为「官方」，
// 才能让「按账号 domain 选择平台端点」的规则在混装账号池里正确生效。
var officialEndpointHosts = map[string]bool{
	"copilot.tencent.com": true,
	"www.codebuddy.ai":    true,
	"www.workbuddy.ai":    true,
	"codebuddy.ai":        true,
	"workbuddy.ai":        true,
}

// usesOfficialEndpoint 判断 Client.Endpoint 是否为空或指向官方端点。
//
// 空 = 用默认（官方国内版）；属于官方部署 = 官方。
// 其它（本地 mock / 自建反代）返回 false，此时不做平台改写——
// 那种场景下调用方明确指定了「所有请求都去这里」，按 domain 改写会绕过它。
func (c *Client) usesOfficialEndpoint() bool {
	raw := ""
	if c != nil {
		raw = strings.TrimSpace(c.Endpoint)
	}
	if raw == "" {
		return true
	}
	return officialEndpointHosts[strings.ToLower(hostOf(raw))]
}

// endpointForAccount 是 endpointFor 的 Account 版便捷封装。
func (c *Client) endpointForAccount(acct *Account) string {
	if acct == nil {
		return c.endpoint()
	}
	return c.endpointFor(acct.Domain)
}

// httpClient 返回可用 HTTP 客户端。
func (c *Client) httpClient() *http.Client {
	if c == nil || c.HTTP == nil {
		return &http.Client{Timeout: 30 * time.Second}
	}
	return c.HTTP
}

// httpClientForStream 返回用于**流式**请求的客户端：清掉 Client.Timeout。
//
// 为什么必须清（2026-10-14 实测）：Go 的 `http.Client.Timeout` 覆盖整个请求生命周期，
// **包括读取响应体**，因此会在流式转发期间把长时间输出的 SSE 流硬截断：
//
//	WARN upstream stream read error error="context deadline exceeded (Client.Timeout or ...)"
//	WARN codebuddy 流转发中断 ...
//	DB：  status=502 duration=120131ms ttft_ms=3709   ← 恒 120.0xx 秒，而首 token 只用了 3.7s
//
// forwardOnce 的注释已明确「流式**不能**加超时……时限由客户端请求 context 与
// 服务器 ReadTimeout 掌控」，且它确实没给流式加 ctx 超时——但漏了 client 自带的
// Timeout，设计意图未真正落实。通用转发路径的 client 无 Timeout
// （config.NewClientWithPiFingerprint 只设 Transport），此处对齐。
//
// 返回的是**浅拷贝**（http.Client 可安全复制，共享同一 Transport 连接池），
// 不改动原 client，避免影响非流式请求的超时约束。
func (c *Client) httpClientForStream() *http.Client {
	base := c.httpClient()
	cp := *base
	cp.Timeout = 0 // 0 = 不限制总时长；时限由调用方 ctx 掌控
	return &cp
}

// cliVersion 返回 CLI 指纹版本。
func (c *Client) cliVersion() string {
	if c == nil || strings.TrimSpace(c.CLIVersion) == "" {
		return DefaultCLIVersion
	}
	return c.CLIVersion
}

// authURL 拼接认证接口地址（Client 兜底端点）。
func (c *Client) authURL(sub string) string {
	return authURLAt(c.endpoint(), sub)
}

// authURLAt 在指定端点上拼接认证接口地址。
func authURLAt(endpoint, sub string) string {
	return strings.TrimRight(endpoint, "/") + "/v2" + authPrefixPath + sub
}

// apiResponse 是 CodeBuddy 统一响应外壳：{code, msg, data}。
type apiResponse struct {
	Code int             `json:"code"`
	Msg  string          `json:"msg"`
	Data json.RawMessage `json:"data"`
}

// doJSON 发起 JSON 请求并解析统一响应外壳。
// body 为 nil 时发送空 JSON 对象（上游多数接口要求 POST + JSON）。
func (c *Client) doJSON(ctx context.Context, method, url string, headers map[string]string, body any) (*apiResponse, int, error) {
	var payload []byte
	if body == nil {
		payload = []byte("{}")
	} else {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, 0, fmt.Errorf("marshal body: %w", err)
		}
		payload = b
	}

	req, err := http.NewRequestWithContext(ctx, method, url, bytes.NewReader(payload))
	if err != nil {
		return nil, 0, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	for k, v := range headers {
		if v != "" {
			req.Header.Set(k, v)
		}
	}
	// 全局上游 UA 可能被系统设置改过；CodeBuddy 需要自己的指纹 UA，故此处兜底。
	if req.Header.Get("User-Agent") == "" {
		req.Header.Set("User-Agent", cliUserAgent(c.cliVersion()))
	}

	resp, err := c.httpClient().Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, resp.StatusCode, fmt.Errorf("read body: %w", err)
	}

	var out apiResponse
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &out); err != nil {
			// 上游非 JSON（如网关错误页）时返回原始片段便于排查
			return nil, resp.StatusCode, fmt.Errorf("decode response (http %d): %s", resp.StatusCode, truncate(string(raw), 200))
		}
	}
	return &out, resp.StatusCode, nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

// PlatformName 返回平台的中文展示名（管理页账号列表「平台」列用）。
func PlatformName(platform string) string {
	switch platform {
	case PlatformChina:
		return "国内版"
	case PlatformInternational:
		return "国际版"
	}
	return ""
}
