package codebuddy

import (
	"encoding/base64"

	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/tidwall/gjson"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// 本文件移植自 Node 版 core/checkin.js：每日签到（查询状态 + 执行签到）。
//
// 接口来源（WorkBuddy 桌面端逆向）：
//   - POST /v2/billing/meter/checkin-activity-status  查询签到活动状态
//   - POST /v2/billing/meter/daily-checkin            执行每日签到
//
// 注意：不能用 /billing/meter/checkin-status（无 /v2、无 -activity），
// 那是废弃的旧接口，永远返回 active:false。
//
// 这两个接口要求携带 WorkBuddy 客户端身份标识头，缺失会返回 10085「请求不合法」。
// 与转发链路不同：此处**不**使用 CLI 指纹，而是伪装 WorkBuddy 桌面端。

// CheckinStatus 是签到状态查询结果。
type CheckinStatus struct {
	// TodayCheckedIn 今日是否已签到（兼容上游多种字段命名）。
	TodayCheckedIn bool `json:"today_checked_in"`
	// Active 签到活动是否有效（上游显式 false 才为 false）。
	Active bool `json:"active"`
	// Raw 上游原始 data（便于排查与前端展示）。
	Raw map[string]any `json:"raw,omitempty"`
}

// CheckinResult 是执行签到的结果。
type CheckinResult struct {
	// AlreadyCheckedIn 今日已签到（业务正常态，不算失败）。
	AlreadyCheckedIn bool `json:"already_checked_in"`
	// Code / Msg 上游返回码与描述。
	Code int    `json:"code"`
	Msg  string `json:"msg"`
	// Data 上游原始 data。
	Data map[string]any `json:"data,omitempty"`
}

// checkinURL 拼接签到接口地址（Client 兜底端点）。
func (c *Client) checkinURL(sub string) string {
	return c.endpoint() + "/v2/billing/meter/" + sub
}

// checkinURLFor 在**该账号**所属平台上拼接签到接口地址。
//
// 签到/积分接口与对话接口一样按平台隔离：国际版账号必须打
// www.codebuddy.ai，打国内端点会 401（2026-11-09 实测）。
func (c *Client) checkinURLFor(acct *Account, sub string) string {
	return c.endpointForAccount(acct) + "/v2/billing/meter/" + sub
}

// workBuddyHeaders 构造 WorkBuddy 桌面端身份请求头（签到/积分接口要求）。
// 注意：刻意**不**调用 withCLIHeaders——这两个接口属于 WorkBuddy 身份，
// 混入 CLI 指纹反而自相矛盾（Node 版同样只补 CLI 头给转发链路）。
func (c *Client) workBuddyHeaders(acct *Account) map[string]string {
	h := map[string]string{
		"Authorization": "Bearer " + acct.AccessToken,
		"Accept":        "application/json",
		"X-Product":     "WorkBuddy",
		"X-IDE-Type":    "WorkBuddy",
		"X-IDE-Name":    "WorkBuddy",
		"X-IDE-Version": WorkBuddyClientVersion,
		"User-Agent":    "WorkBuddy/" + WorkBuddyClientVersion,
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
		// 没 domain 时用该平台端点的 host，保证 X-Domain 与实际请求端点一致
		h["X-Domain"] = hostOf(c.endpointForAccount(acct))
	}
	return h
}

// truthyFlag 判断上游各种「真值」表示（bool / 数字 / 字符串）。
func truthyFlag(v any) bool {
	switch t := v.(type) {
	case bool:
		return t
	case float64:
		return t == 1
	case int:
		return t == 1
	case int64:
		return t == 1
	case string:
		return t == "1" || strings.EqualFold(t, "true")
	default:
		return false
	}
}

// todayCheckedIn 兼容上游 snake_case / camelCase 的「今日已签」字段命名。
// 上游字段名不稳定，Node 版逐一枚举，此处保持一致以免漏判导致重复签到。
func todayCheckedIn(data map[string]any) bool {
	if data == nil {
		return false
	}
	for _, k := range []string{
		"today_checked_in", "todayCheckedIn",
		"already_checked_in", "alreadyCheckedIn",
		"checked_in", "checkedIn",
		"has_checked_in", "hasCheckedIn",
		"is_checkin", "isCheckin",
	} {
		if v, ok := data[k]; ok && truthyFlag(v) {
			return true
		}
	}
	return false
}

// CheckinStatus 查询指定账号的签到活动状态。
// state 为空时始终返回 active=true（与 Node 版 normalizeStatusData 一致），
// 避免上游未返回该字段时前端错误提示「活动已结束」。
func (c *Client) CheckinStatus(ctx context.Context, acct *Account) (*CheckinStatus, error) {
	if acct == nil || acct.AccessToken == "" {
		return nil, fmt.Errorf("账号缺少 accessToken")
	}
	resp, status, err := c.doJSON(ctx, "POST", c.checkinURLFor(acct, "checkin-activity-status"), c.workBuddyHeaders(acct), map[string]any{})
	if err != nil {
		return nil, fmt.Errorf("查询签到状态请求失败: %w", err)
	}
	if status >= 400 || resp.Code != codeOK {
		return nil, fmt.Errorf("查询签到状态失败: %s", upstreamMsg(resp, status))
	}

	var raw map[string]any
	if len(resp.Data) > 0 {
		_ = json.Unmarshal(resp.Data, &raw)
	}
	out := &CheckinStatus{
		TodayCheckedIn: todayCheckedIn(raw),
		Active:         true,
		Raw:            raw,
	}
	if v, ok := raw["active"]; ok && v == false {
		out.Active = false
	}
	return out, nil
}

// DailyCheckin 执行每日签到。
//
// 「今日已签到」按业务正常态处理（code 10001 或提示文案命中），返回
// AlreadyCheckedIn=true 且不报错——否则调度器会把正常态当失败而反复重试。
func (c *Client) DailyCheckin(ctx context.Context, acct *Account) (*CheckinResult, error) {
	if acct == nil || acct.AccessToken == "" {
		return nil, fmt.Errorf("账号缺少 accessToken")
	}
	resp, status, err := c.doJSON(ctx, "POST", c.checkinURLFor(acct, "daily-checkin"), c.workBuddyHeaders(acct), map[string]any{})
	if err != nil {
		// 带上状态码，供调度器区分「凭证失效」与「瞬时失败」（见 isCredentialError）。
		// 非 JSON 错误页（如 openresty 的 401 HTML）会走到这条路径。
		return nil, &CheckinError{Status: status, Err: fmt.Errorf("执行签到请求失败: %w", err)}
	}

	msg := ""
	if resp != nil {
		msg = resp.Msg
	}
	code := 0
	if resp != nil {
		code = resp.Code
	}

	// 今日已签到：业务正常态
	if code == codeAlreadyCheckedIn || strings.Contains(msg, "已签到") || strings.Contains(strings.ToLower(msg), "already checked") {
		return &CheckinResult{AlreadyCheckedIn: true, Code: code, Msg: msg, Data: map[string]any{}}, nil
	}
	if status >= 400 || code != codeOK {
		return nil, &CheckinError{Status: status, Err: fmt.Errorf("执行签到失败: %s", upstreamMsg(resp, status))}
	}

	var data map[string]any
	if resp != nil && len(resp.Data) > 0 {
		_ = json.Unmarshal(resp.Data, &data)
	}
	return &CheckinResult{
		AlreadyCheckedIn: todayCheckedIn(data),
		Code:             code,
		Msg:              msg,
		Data:             data,
	}, nil
}

// ---------------------------------------------------------------------------
// 积分查询
// ---------------------------------------------------------------------------

// CreditResource / Credits 的定义见 pool.go 的别名块（指向 internal/provider/vendor）。

// getResourceBody 是积分查询的固定请求体（与 Node 版一致）。
// ProductCode p_tcaca 是 CodeBuddy 个人版资源包；Status [0,3] 含有效与冻结态。
var getResourceBody = map[string]any{
	"PageNumber":      1,
	"PageSize":        100,
	"ProductCode":     "p_tcaca",
	"Status":          []int{0, 3},
	"OnlyValidPeriod": true,
}

// GetCredits 查询账号积分余额。
//
// 返回结构取自 data.Response.Data.Accounts（资源包数组），各包
// CycleCapacityRemainPrecise（剩余）/ CycleCapacitySizePrecise（总量）求和。
func (c *Client) GetCredits(ctx context.Context, acct *Account) (*Credits, error) {
	if acct == nil || acct.AccessToken == "" {
		return nil, fmt.Errorf("账号缺少 accessToken")
	}
	resp, status, err := c.doJSON(ctx, "POST", c.endpointForAccount(acct)+"/v2/billing/meter/get-user-resource",
		c.workBuddyHeaders(acct), getResourceBody)
	if err != nil {
		return nil, fmt.Errorf("查询积分请求失败: %w", err)
	}
	if status >= 400 || resp.Code != codeOK {
		return nil, fmt.Errorf("查询积分失败: %s", upstreamMsg(resp, status))
	}

	// 嵌套结构：data.Response.Data.Accounts。
	//
	// 字段类型刻意用 「宽松型」（flexNumber / flexString）：真实上游报文里
	// CycleCapacityRemainPrecise 是**字符串**（"74.18000124"，带小数保精度），
	// DeductionEndTime 是**毫秒时间戳数字**，而另一部分环境又回数字。
	// Node 版靠 JS 隐式转换能过，Go 强类型直接报错（2026-09-16 实测）。
	var shell struct {
		Response struct {
			Data struct {
				Accounts []struct {
					ResourceID                 string     `json:"ResourceId"`
					PackageCode                string     `json:"PackageCode"`
					PackageName                string     `json:"PackageName"`
					CreateTime                 flexNumber `json:"CreateTime"`
					CapacitySize               flexNumber `json:"CapacitySize"`
					CycleCapacityRemainPrecise flexNumber `json:"CycleCapacityRemainPrecise"`
					CycleCapacitySizePrecise   flexNumber `json:"CycleCapacitySizePrecise"`
					DeductionEndTime           flexString `json:"DeductionEndTime"`
					CycleEndTime               flexString `json:"CycleEndTime"`
				} `json:"Accounts"`
			} `json:"Data"`
		} `json:"Response"`
	}
	if len(resp.Data) > 0 {
		if err := json.Unmarshal(resp.Data, &shell); err != nil {
			return nil, fmt.Errorf("解析积分响应失败: %w", err)
		}
	}

	out := &Credits{Resources: make([]CreditResource, 0, len(shell.Response.Data.Accounts))}
	for _, a := range shell.Response.Data.Accounts {
		left := int64(a.CycleCapacityRemainPrecise)
		total := int64(a.CycleCapacitySizePrecise)
		used := total - left
		if used < 0 {
			used = 0
		}
		expireAt := normalizeExpire(a.DeductionEndTime)
		if expireAt == "" {
			expireAt = a.CycleEndTime.String()
		}
		out.Resources = append(out.Resources, CreditResource{
			ResourceID:  a.ResourceID,
			CreatedAt:   int64(a.CreateTime),
			PackageCode: a.PackageCode,
			PackageName: a.PackageName,
			Left:        left,
			Total:       total,
			Used:        used,
			ExpireAt:    expireAt,
		})
		out.UsageLeft += left
		out.UsageTotal += total
		out.UsageUsed += used
	}
	return out, nil
}

// ImportByRefreshToken 用 refresh_token 手工导入账号：
// 换取 accessToken 并拉取账号身份信息。name/domain 为空时用默认值。
func (c *Client) ImportByRefreshToken(ctx context.Context, refreshToken, name, domain string, now int64) (*Account, error) {
	rt := strings.TrimSpace(refreshToken)
	if rt == "" {
		return nil, fmt.Errorf("refreshToken 不能为空")
	}
	// 平台自动识别：用户只粘贴 refresh_token，**不需要**填域名/地址。
	//
	// 识别顺序：
	//  1. 调用方显式给的 domain（脚本/搬家场景）
	//  2. refresh_token 自身 JWT 的 iss 声明（最准：iss 就是该平台的认证域）
	//  3. 依次尝试两个平台端点（兜底，两条都试一次，代价各一次 HTTP）
	dom := strings.TrimSpace(domain)
	if dom == "" {
		dom = DomainFromJWT(rt)
	}
	var acct *Account
	var err error
	switch {
	case !c.usesOfficialEndpoint():
		// 非官方端点（本地 mock / 自建反代 / 单测）：用户明确指定了去哪，
		// 不再猜平台，直接在该端点刷新。
		if dom == "" {
			dom = hostOf(c.endpoint())
		}
		acct, err = c.refreshAtEndpoint(ctx, c.endpoint(), dom, rt, now)
	case dom != "":
		acct, err = c.RefreshToken(ctx, &Account{RefreshToken: rt, Domain: dom}, now)
	default:
		acct, err = c.refreshOnAnyPlatform(ctx, rt, now)
	}
	if err != nil {
		return nil, fmt.Errorf("刷新失败（refresh_token 可能已失效）: %w", err)
	}
	if dom == "" {
		dom = acct.Domain
	}
	info, ierr := c.FetchAccount(ctx, acct)
	if ierr != nil {
		c.logger().Warn("codebuddy 导入: 拉取账号信息失败（令牌已拿到）", "error", ierr)
		return acct, nil
	}
	acct.UID = info.UID
	acct.Nickname = info.Nickname
	acct.EnterpriseID = info.EnterpriseID
	if acct.Domain == "" {
		acct.Domain = dom
	}
	return acct, nil
}

// escapeState 对 state 做 URL 编码（state 可能含特殊字符）。
func escapeState(s string) string { return url.QueryEscape(s) }

// 保证 time 包被使用（pollAuthToken 的默认间隔常量定义在此文件之外时仍需 time）。
var _ = time.Second

// ---------------------------------------------------------------------------
// 宽松 JSON 类型：上游同一字段在不同环境会以字符串/数字两种形态返回。
// Go 的强类型解析会直接失败，而 Node 版靠 JS 隐式转换能过——这里补上等价能力。
// ---------------------------------------------------------------------------

// flexNumber 兼容 JSON 数字与数字字符串（如 "74.18000124"、500）。
type flexNumber float64

// UnmarshalJSON 实现 JSON 宽松数字解析。
func (f *flexNumber) UnmarshalJSON(b []byte) error {
	s := strings.Trim(string(b), `"`)
	if s == "" || s == "null" {
		*f = 0
		return nil
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		// 无法解析时退化为 0 而不是报错：单个字段异常不应让整次积分查询失败
		*f = 0
		return nil
	}
	*f = flexNumber(v)
	return nil
}

// flexString 兼容 JSON 字符串与数字（毫秒时间戳）两种形态。
type flexString string

// UnmarshalJSON 实现 JSON 宽松字符串解析。
func (f *flexString) UnmarshalJSON(b []byte) error {
	s := strings.Trim(string(b), `"`)
	if s == "null" {
		s = ""
	}
	*f = flexString(s)
	return nil
}

// String 返回原始字符串值。
func (f flexString) String() string { return string(f) }

// normalizeExpire 把过期时间字段统一转成人读字符串。
//
// DeductionEndTime 实测是毫秒时间戳（如 1791727840000），上一版直接当字符串用，
// 结果把一长串数字当日期展示给用户；CycleEndTime 则是 "2026-10-11 22:10:40" 这种
// 已经可读的格式。此处按「纯数字且像毫秒时间戳」判定并格式化，其余原样返回。
func normalizeExpire(v flexString) string {
	s := strings.TrimSpace(v.String())
	if s == "" {
		return ""
	}
	// 纯数字 → 视为毫秒时间戳（10 位及以上视为秒级时间戳也一并兼容）
	if n, err := strconv.ParseInt(s, 10, 64); err == nil && n > 0 {
		if n < 1e12 { // 秒级
			n *= 1000
		}
		t := time.UnixMilli(n)
		// 早于 2000 年或晚于 2100 年的值明显不是有效额度到期时间，原样返回更利于排查
		if t.Year() >= 2000 && t.Year() <= 2100 {
			return t.Format("2006-01-02")
		}
	}
	return s
}

// CheckinError 是签到请求失败时返回的错误，带上游 HTTP 状态码。
//
// 存在意义：401/403 属凭证失效，重试不可能自愈。原实现把状态码丢在
// 错误字符串里，调度器无法区分，只能一律 5 分钟重试 —— 2026-10-24/25
// 生产实测：4 个 token 失效账号连续 42 小时每秒级重试，两天刷出
// 1360 条 401 告警（占 WARN 总量 66%），淹没了真正需要关注的日志。
type CheckinError struct {
	// Status 是上游 HTTP 状态码；0 表示未拿到响应（网络错误）。
	Status int
	// Err 是原始错误。
	Err error
}

func (e *CheckinError) Error() string {
	if e == nil || e.Err == nil {
		return "签到失败"
	}
	return e.Err.Error()
}

func (e *CheckinError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// isCredentialError 判断错误是否表示「凭证失效」。
// 401/403 重试不会改变结果，应退避到次日而非每 5 分钟重打。
func isCredentialError(err error) bool {
	var ce *CheckinError
	if !errors.As(err, &ce) {
		return false
	}
	return ce.Status == http.StatusUnauthorized || ce.Status == http.StatusForbidden
}

// DomainFromJWT 从 JWT 的 iss 声明推断认证域（非 JWT 或解析失败返回空串）。
//
// 为什么用它做首选：refresh_token 是平台签发的 JWT，iss 直接就是该平台的
// 认证域（https://www.codebuddy.cn/auth/realms/copilot 等），比猜端点更准，
// 也不需要任何用户输入。只解析 payload 段，不验签——我们只是读域名字符串。
func DomainFromJWT(token string) string {
	parts := strings.Split(token, ".")
	if len(parts) < 2 {
		return ""
	}
	payload, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return ""
	}
	iss := gjson.GetBytes(payload, "iss").String()
	if iss == "" {
		return ""
	}
	return hostOf(iss)
}

// refreshOnAnyPlatform 在不知道平台时依次尝试两个官方端点刷新令牌。
//
// 两个平台各自只认自己的 refresh_token（实测：国际版 RT 打国内端点回
// 12153 invalid_grant），所以「试一遍」就能确定归属，代价最多 2 次 HTTP，
// 而且不需要用户填任何东西。
func (c *Client) refreshOnAnyPlatform(ctx context.Context, refreshToken string, now int64) (*Account, error) {
	order := []string{PlatformChina, PlatformInternational}
	var firstErr error
	for _, pf := range order {
		ep := PlatformEndpoints[pf]
		host := hostOf(ep)
		acct, err := c.refreshAtEndpoint(ctx, ep, host, refreshToken, now)
		if err == nil {
			return acct, nil
		}
		if firstErr == nil {
			firstErr = err
		}
	}
	return nil, firstErr
}

// refreshAtEndpoint 在指定端点上刷新令牌（不做平台推断）。
func (c *Client) refreshAtEndpoint(ctx context.Context, endpoint, domain, refreshToken string, now int64) (*Account, error) {
	headers := map[string]string{
		"X-Refresh-Token":       refreshToken,
		"X-Auth-Refresh-Source": "plugin",
		"X-Domain":              domain,
		"User-Agent":            cliUserAgent(c.cliVersion()),
	}
	resp, status, err := c.doJSON(ctx, "POST", authURLAt(endpoint, "/auth/token/refresh"), headers, map[string]any{})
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
		RefreshExpiresAt: 0,
		LastRefreshAt:    now,
	}
	if out.TokenType == "" {
		out.TokenType = "Bearer"
	}
	if out.RefreshToken == "" {
		out.RefreshToken = refreshToken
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

// GetAllResources 查询账号的**全部**资源包（含已过期/已用尽的冻结态）。
//
// 与 GetCredits 的差别：GetCredits 带 OnlyValidPeriod=true 只看当前有效包，
// 而 Daily Active 奖励是独立的 Bonus Pack（30 credits，次日发放），
// 有效期一个月内通常仍然有效，但为了不漏掉「已过期但今天刚发」的边界情况，
// 观测路径用这个不筛状态的版本。
//
// 只读，不产生任何消耗；也不会伪造客户端行为。
func (c *Client) GetAllResources(ctx context.Context, acct *Account) ([]CreditResource, error) {
	if acct == nil || acct.AccessToken == "" {
		return nil, fmt.Errorf("账号缺少 accessToken")
	}
	body := map[string]any{
		"PageNumber":  1,
		"PageSize":    100,
		"ProductCode": "p_tcaca",
	}
	resp, status, err := c.doJSON(ctx, "POST", c.endpointForAccount(acct)+"/v2/billing/meter/get-user-resource",
		c.workBuddyHeaders(acct), body)
	if err != nil {
		return nil, fmt.Errorf("查询资源包请求失败: %w", err)
	}
	if status >= 400 || resp.Code != codeOK {
		return nil, fmt.Errorf("查询资源包失败: %s", upstreamMsg(resp, status))
	}
	var shell struct {
		Response struct {
			Data struct {
				Accounts []struct {
					ResourceID                 string     `json:"ResourceId"`
					PackageCode                string     `json:"PackageCode"`
					PackageName                string     `json:"PackageName"`
					CreateTime                 flexNumber `json:"CreateTime"`
					CapacitySize               flexNumber `json:"CapacitySize"`
					CapacityUsed               flexNumber `json:"CapacityUsed"`
					CycleCapacityRemainPrecise flexNumber `json:"CycleCapacityRemainPrecise"`
					CycleCapacitySizePrecise   flexNumber `json:"CycleCapacitySizePrecise"`
					DeductionEndTime           flexString `json:"DeductionEndTime"`
					CycleEndTime               flexString `json:"CycleEndTime"`
				} `json:"Accounts"`
			} `json:"Data"`
		} `json:"Response"`
	}
	if len(resp.Data) > 0 {
		if err := json.Unmarshal(resp.Data, &shell); err != nil {
			return nil, fmt.Errorf("解析资源包响应失败: %w", err)
		}
	}
	out := make([]CreditResource, 0, len(shell.Response.Data.Accounts))
	for _, a := range shell.Response.Data.Accounts {
		left := int64(a.CycleCapacityRemainPrecise)
		total := int64(a.CycleCapacitySizePrecise)
		if total == 0 {
			total = int64(a.CapacitySize)
		}
		used := total - left
		if used < 0 {
			used = int64(a.CapacityUsed)
		}
		expireAt := normalizeExpire(a.DeductionEndTime)
		if expireAt == "" {
			expireAt = a.CycleEndTime.String()
		}
		out = append(out, CreditResource{
			ResourceID:  a.ResourceID,
			CreatedAt:   int64(a.CreateTime),
			PackageCode: a.PackageCode,
			PackageName: a.PackageName,
			Left:        left,
			Total:       total,
			Used:        used,
			ExpireAt:    expireAt,
		})
	}
	return out, nil
}
