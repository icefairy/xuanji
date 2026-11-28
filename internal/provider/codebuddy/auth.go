package codebuddy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Account 是一个 CodeBuddy 账号的登录态与身份信息。
// 与 store.VendorAccount 的令牌字段一一对应，本包不依赖 store，便于单测与复用。
type Account struct {
	// AccessToken / RefreshToken 登录令牌（敏感）。
	AccessToken  string
	RefreshToken string
	// Domain 认证域，转发时作为 X-Domain 头。
	Domain string
	// ExpiresAt 访问令牌过期时间（Unix 毫秒）。
	ExpiresAt int64
	// RefreshExpiresAt 刷新令牌过期时间（Unix 毫秒）。
	RefreshExpiresAt int64
	// LastRefreshAt 最近一次刷新时间（Unix 毫秒）。
	LastRefreshAt int64
	// TokenType / Scope 令牌元信息（透传保存）。
	TokenType string
	Scope     string
	// UID / Nickname / EnterpriseID 账号身份（转发时作为 X-User-Id / X-Enterprise-Id）。
	UID          string
	Nickname     string
	EnterpriseID string
}

// AccountInfo 是 /v2/plugin/login/account 返回的账号身份信息。
type AccountInfo struct {
	UID          string `json:"uid"`
	Nickname     string `json:"nickname"`
	EnterpriseID string `json:"enterpriseId"`
	Type         string `json:"type"`
}

// AuthState 是 OAuth 登录申请到的 state 与授权地址。
type AuthState struct {
	State   string `json:"state"`
	AuthURL string `json:"authUrl"`
	// Platform 是该 state 所属平台（PlatformChina / PlatformInternational）。
	// 轮询换令牌必须用同一平台端点，否则 state 无效。
	Platform string `json:"-"`
}

// 登录轮询相关错误。调用方用 errors.Is 判类型，不要匹配错误文案
// （文案可能随时调整，字符串匹配会静默失效）。
var (
	// ErrAuthPending 表示用户在浏览器里还没完成授权，调用方应继续轮询。
	ErrAuthPending = errors.New("登录尚未完成")
	// ErrAuthTimeout 表示轮询次数用尽仍未完成授权。
	ErrAuthTimeout = errors.New("登录超时")
)

// tokenData 是令牌接口返回的 data 结构。
type tokenData struct {
	AccessToken      string `json:"accessToken"`
	RefreshToken     string `json:"refreshToken"`
	TokenType        string `json:"tokenType"`
	Scope            string `json:"scope"`
	Domain           string `json:"domain"`
	ExpiresIn        int64  `json:"expiresIn"` // 秒
	ExpiresAt        int64  `json:"expiresAt"` // 毫秒（部分接口直接回）
	RefreshExpiresIn int64  `json:"refreshExpiresIn"`
}

// 登录轮询参数（与 Node 版 config.js 一致）。
const (
	// defaultPollInterval 轮询间隔。
	defaultPollInterval = 1 * time.Second
	// defaultMaxPolls 轮询上限（约 5 分钟，对应 Node 版 LOGIN_TIMEOUT_MS）。
	defaultMaxPolls = 300
)

// RefreshToken 用 refresh_token 换取新的访问令牌。
// now 为当前 Unix 毫秒（由调用方注入，便于测试与统一时钟）。
//
// 与 Node 版对齐的行为：
//   - 上游不回 refresh_token 时保留原值（否则账号下次无法刷新而作废）
//   - 上游不回 domain 时沿用账号原 domain（保证后续 X-Domain 头一致）
//   - expiresAt 优先用上游返回值，缺失时由 expiresIn（秒）换算
func (c *Client) RefreshToken(ctx context.Context, acct *Account, now int64) (*Account, error) {
	if acct == nil || strings.TrimSpace(acct.RefreshToken) == "" {
		return nil, fmt.Errorf("无 refreshToken，需要重新登录或用 refresh_token 手工导入")
	}
	domain := acct.Domain
	if strings.TrimSpace(domain) == "" {
		domain = hostOf(c.endpoint())
	}
	// 刷新端点必须跟着**账号所在平台**走：refresh_token 是平台绑定的，
	// 拿国际版 RT 打国内端点会 12153 invalid_grant（2026-11-09 实测）。
	ep := c.endpointFor(acct.Domain)
	headers := map[string]string{
		"X-Refresh-Token":       acct.RefreshToken,
		"X-Auth-Refresh-Source": "plugin",
		"X-Domain":              domain,
		"User-Agent":            cliUserAgent(c.cliVersion()),
	}

	resp, status, err := c.doJSON(ctx, "POST", authURLAt(ep, "/auth/token/refresh"), headers, map[string]any{})
	if err != nil {
		return nil, fmt.Errorf("刷新 token 请求失败: %w", err)
	}
	if status >= 400 || resp.Code != codeOK {
		return nil, fmt.Errorf("刷新 token 失败: %s", upstreamMsg(resp, status))
	}

	var d tokenData
	if len(resp.Data) > 0 {
		if err := json.Unmarshal(resp.Data, &d); err != nil {
			return nil, fmt.Errorf("解析刷新响应失败: %w", err)
		}
	}
	if d.AccessToken == "" {
		return nil, fmt.Errorf("刷新 token 失败: 响应缺少 accessToken")
	}

	out := &Account{
		AccessToken:      d.AccessToken,
		RefreshToken:     d.RefreshToken,
		TokenType:        d.TokenType,
		Scope:            d.Scope,
		Domain:           d.Domain,
		ExpiresAt:        d.ExpiresAt,
		RefreshExpiresAt: acct.RefreshExpiresAt,
		LastRefreshAt:    now,
		UID:              acct.UID,
		Nickname:         acct.Nickname,
		EnterpriseID:     acct.EnterpriseID,
	}
	if out.TokenType == "" {
		out.TokenType = "Bearer"
	}
	// 上游未返回项一律沿用旧值
	if out.RefreshToken == "" {
		out.RefreshToken = acct.RefreshToken
	}
	if out.Domain == "" {
		out.Domain = domain
	}
	if out.ExpiresAt == 0 && d.ExpiresIn > 0 {
		out.ExpiresAt = now + d.ExpiresIn*1000
	}
	if d.RefreshExpiresIn > 0 {
		out.RefreshExpiresAt = now + d.RefreshExpiresIn*1000
	}
	return out, nil
}

// FetchAuthState 申请 OAuth 登录的 state 与授权地址。
// 返回的 authUrl 可在任意设备（手机/另一台电脑）浏览器打开完成登录。
//
// 使用 Client 的兜底端点（= 默认国内版）。要指定平台请用 FetchAuthStateFor。
func (c *Client) FetchAuthState(ctx context.Context) (*AuthState, error) {
	return c.FetchAuthStateFor(ctx, "")
}

// FetchAuthStateFor 在指定平台上申请 OAuth 登录的 state 与授权地址。
//
// platform 为 PlatformChina / PlatformInternational，空串表示用 Client 兜底端点。
// 端点写死在代码里（PlatformEndpoints），**不需要**用户填写任何地址。
//
// 为什么必须按平台申请：state 与 authUrl 都归属于该平台的登录页/令牌接口，
// 在国内端点拿到的 state 只能在国内端点轮询换 token（2026-11-09 实测）。
func (c *Client) FetchAuthStateFor(ctx context.Context, platform string) (*AuthState, error) {
	ep := c.endpoint()
	if p := PlatformEndpoints[platform]; p != "" {
		ep = p
	}
	url := authURLAt(ep, "/auth/state") + "?platform=" + DefaultPlatform
	resp, status, err := c.doJSON(ctx, "POST", url, noAuthHeadersAt(ep, c.cliVersion()), map[string]any{})
	if err != nil {
		return nil, fmt.Errorf("获取登录 state 请求失败: %w", err)
	}
	if status >= 400 || resp.Code != codeOK {
		return nil, fmt.Errorf("获取登录 state 失败: %s", upstreamMsg(resp, status))
	}
	var st AuthState
	if len(resp.Data) > 0 {
		if err := json.Unmarshal(resp.Data, &st); err != nil {
			return nil, fmt.Errorf("解析登录 state 响应失败: %w", err)
		}
	}
	if st.State == "" || st.AuthURL == "" {
		return nil, fmt.Errorf("获取登录 state 失败: 响应缺少 state 或 authUrl")
	}
	// 回填平台，供后续轮询在同一端点上换取令牌。
	st.Platform = platformOfEndpoint(ep)
	return &st, nil
}

// pollAuthToken 轮询换取令牌。
//
// onPoll(i) 在每次尝试前回调（i 从 0 开始），sleep 用于注入等待实现，
// 二者为 nil 时使用真实实现。抽出来是为了让超时/取消路径可被单元测试覆盖。
func (c *Client) pollAuthToken(
	ctx context.Context,
	state string,
	now int64,
	maxPolls int,
	onPoll func(int),
	sleep func(context.Context, time.Duration) error,
) (*Account, error) {
	return c.pollAuthTokenOn(ctx, c.endpoint(), state, now, maxPolls, onPoll, sleep)
}

// PollAuthTokenOnPlatform 在指定平台上轮询换取令牌（管理端 OAuth 轮询用）。
//
// platform 为空或未知时用 Client 兜底端点（历史行为）。
func (c *Client) PollAuthTokenOnPlatform(
	ctx context.Context,
	platform string,
	state string,
	now int64,
	maxPolls int,
	onPoll func(int),
	sleep func(context.Context, time.Duration) error,
) (*Account, error) {
	ep := c.endpoint()
	if p := PlatformEndpoints[platform]; p != "" {
		ep = p
	}
	return c.pollAuthTokenOn(ctx, ep, state, now, maxPolls, onPoll, sleep)
}

// CompleteOAuthLoginOnPlatform 在指定平台上完成 OAuth 登录（检测账号 → 拉身份）。
func (c *Client) CompleteOAuthLoginOnPlatform(
	ctx context.Context,
	platform string,
	state string,
	now int64,
	maxPolls int,
	onPoll func(int),
	sleep func(context.Context, time.Duration) error,
) (*Account, error) {
	acct, err := c.PollAuthTokenOnPlatform(ctx, platform, state, now, maxPolls, onPoll, sleep)
	if err != nil {
		return nil, err
	}
	info, ierr := c.FetchAccount(ctx, acct)
	if ierr != nil {
		c.logger().Warn("codebuddy oauth: 拉取账号信息失败（登录本身已成功）", "error", ierr)
		return acct, nil
	}
	acct.UID = info.UID
	acct.Nickname = info.Nickname
	acct.EnterpriseID = info.EnterpriseID
	return acct, nil
}

// pollAuthTokenOn 在指定端点上轮询换取令牌（state 与端点必须同平台）。
func (c *Client) pollAuthTokenOn(
	ctx context.Context,
	endpoint string,
	state string,
	now int64,
	maxPolls int,
	onPoll func(int),
	sleep func(context.Context, time.Duration) error,
) (*Account, error) {
	if maxPolls <= 0 {
		maxPolls = defaultMaxPolls
	}
	if sleep == nil {
		sleep = sleepCtx
	}
	url := authURLAt(endpoint, "/auth/token") + "?state=" + state
	hdr := noAuthHeadersAt(endpoint, c.cliVersion())

	// pending 标记上游是否回显过「登录中」（code 11217）。
	// 用于让调用方区分「用户还没授权（应继续轮询）」与「真的出错了」。
	pending := false

	for i := 0; i < maxPolls; i++ {
		if onPoll != nil {
			onPoll(i)
		}
		resp, status, err := c.doJSON(ctx, "GET", url, hdr, nil)
		if err == nil && resp != nil {
			switch {
			case resp.Code == codeOK:
				var d tokenData
				if len(resp.Data) > 0 {
					if uerr := json.Unmarshal(resp.Data, &d); uerr == nil && d.AccessToken != "" {
						out := &Account{
							AccessToken:      d.AccessToken,
							RefreshToken:     d.RefreshToken,
							TokenType:        d.TokenType,
							Scope:            d.Scope,
							Domain:           d.Domain,
							ExpiresAt:        d.ExpiresAt,
							RefreshExpiresAt: 0,
							LastRefreshAt:    now,
						}
						if out.TokenType == "" {
							out.TokenType = "Bearer"
						}
						if out.Domain == "" {
							out.Domain = hostOf(c.endpoint())
						}
						if out.ExpiresAt == 0 && d.ExpiresIn > 0 {
							out.ExpiresAt = now + d.ExpiresIn*1000
						}
						if d.RefreshExpiresIn > 0 {
							out.RefreshExpiresAt = now + d.RefreshExpiresIn*1000
						}
						return out, nil
					}
				}
				return nil, fmt.Errorf("登录响应缺少 accessToken")
			case resp.Code == codeAuthPending:
				// 登录中，继续轮询（标记 pending 供调用方区分「等待中」与「失败」）
				pending = true
			case status >= 400:
				// HTTP 层错误按网络抖动处理，继续轮询
			default:
				// 明确的业务错误（state 失效等）：立即失败，避免空转到超时
				return nil, fmt.Errorf("登录未完成或失败: %s", upstreamMsg(resp, status))
			}
		}
		// 网络抖动同样继续轮询；ctx 取消时 sleep 返回错误以立即退出
		if err := sleep(ctx, defaultPollInterval); err != nil {
			return nil, err
		}
	}
	// 轮询用尽：若期间上游一直回「登录中」，属于「用户还没完成授权」而非故障
	if pending {
		return nil, fmt.Errorf("%w：等待 %d 次轮询未完成授权", ErrAuthPending, maxPolls)
	}
	return nil, fmt.Errorf("%w：等待 %d 次轮询未完成授权", ErrAuthTimeout, maxPolls)
}

// sleepCtx 按 ctx 睡眠（ctx 取消立即返回其错误）。
func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// authenticatedHeaders 构造已鉴权请求头：Authorization + 官方 CLI 指纹，
// 并剥离 X-No-*（与伪装身份自相矛盾）。
func (c *Client) authenticatedHeaders(acct *Account, conversationID string) map[string]string {
	h := map[string]string{
		"Authorization": "Bearer " + acct.AccessToken,
	}
	if acct.UID != "" {
		h["X-User-Id"] = acct.UID
	}
	if acct.EnterpriseID != "" {
		h["X-Enterprise-Id"] = acct.EnterpriseID
		h["X-Tenant-Id"] = acct.EnterpriseID
	}
	if acct.Domain != "" {
		h["X-Domain"] = acct.Domain
	} else {
		h["X-Domain"] = hostOf(c.endpoint())
	}
	return c.withCLIHeaders(h, conversationID)
}

// FetchAccount 用访问令牌拉取账号身份信息。
func (c *Client) FetchAccount(ctx context.Context, acct *Account) (*AccountInfo, error) {
	if acct == nil || acct.AccessToken == "" {
		return nil, fmt.Errorf("缺少 accessToken")
	}
	ep := c.endpointFor(acct.Domain)
	resp, status, err := c.doJSON(ctx, "GET", authURLAt(ep, "/login/account"), c.authenticatedHeaders(acct, ""), nil)
	if err != nil {
		return nil, fmt.Errorf("获取账号信息请求失败: %w", err)
	}
	if status >= 400 || resp.Code != codeOK {
		return nil, fmt.Errorf("获取账号信息失败: %s", upstreamMsg(resp, status))
	}
	var info AccountInfo
	if len(resp.Data) > 0 {
		if err := json.Unmarshal(resp.Data, &info); err != nil {
			return nil, fmt.Errorf("解析账号信息失败: %w", err)
		}
	}
	return &info, nil
}

// CompleteOAuthLogin 完成一次 OAuth 登录：轮询令牌 → 拉取账号信息 → 合并为账号对象。
// 拉取账号信息失败不视为致命（令牌已拿到），仅缺身份字段。
func (c *Client) CompleteOAuthLogin(
	ctx context.Context,
	state string,
	now int64,
	maxPolls int,
	onPoll func(int),
	sleep func(context.Context, time.Duration) error,
) (*Account, error) {
	acct, err := c.pollAuthToken(ctx, state, now, maxPolls, onPoll, sleep)
	if err != nil {
		return nil, err
	}
	info, ierr := c.FetchAccount(ctx, acct)
	if ierr != nil {
		c.logger().Warn("codebuddy oauth: 拉取账号信息失败（登录本身已成功）", "error", ierr)
		return acct, nil
	}
	acct.UID = info.UID
	acct.Nickname = info.Nickname
	acct.EnterpriseID = info.EnterpriseID
	return acct, nil
}

// upstreamMsg 提取上游错误描述：优先业务 msg，其次 HTTP 状态。
func upstreamMsg(resp *apiResponse, status int) string {
	if resp != nil && strings.TrimSpace(resp.Msg) != "" {
		return resp.Msg
	}
	if resp != nil && resp.Code != 0 {
		return fmt.Sprintf("code=%d", resp.Code)
	}
	return fmt.Sprintf("HTTP %d", status)
}
