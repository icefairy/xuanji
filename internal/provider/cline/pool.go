package cline

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/icefairy/xuanji/internal/provider"
	"github.com/icefairy/xuanji/internal/provider/vendor"
	"github.com/icefairy/xuanji/internal/store"
)

// 本文件移植自 Cline-Proxy 的 pool.go（账号池 + 冷却 + 令牌刷新）。
//
// 与 CodeBuddy 池的差异：
//   - 无「积分」「签到」概念：选号只按 状态/冷却 过滤，RefreshCredits 为空实现
//   - 冷却时长来自上游 429 响应体的 "Try again in ..."（而非固定值）
//   - 令牌是 workos: 前缀，刷新用 refresh token（无 refresh_token 轮换兜底）
//
// 池参数。
const (
	// DefaultCooldown 是收到 429 但无法从响应体解析恢复时间时的兜底冷却时长。
	// 实测 Cline 免费额度按日重置，故默认 18 小时（与 Cline-Proxy 一致）。
	DefaultCooldown = 18 * time.Hour
	// NetworkErrorCooldown 是连接层错误（网络/超时）的短冷却，避免连续打同一不可达节点。
	NetworkErrorCooldown = 5 * time.Minute
	// DefaultMaxAccountAttempts 是单次请求最多尝试的账号数。
	DefaultMaxAccountAttempts = 3
)

// Pool 管理 Cline 账号池：选号、冷却、令牌刷新、换号重试。
type Pool struct {
	store  *store.Store
	client *Client
	vendor string
	log    *slog.Logger

	cooldowns map[int64]time.Time
	// picker 加权轮询选号器（按账号 weight 决定优先用哪个）
	picker *provider.WeightedPicker
	mu     sync.Mutex

	now func() time.Time
}

// 编译期断言：*Pool 满足共享契约。
var _ vendor.Pool = (*Pool)(nil)

// NewPool 创建账号池。
func NewPool(st *store.Store, client *Client, vendorName string, log *slog.Logger) *Pool {
	if log == nil {
		log = slog.Default()
	}
	if vendorName == "" {
		vendorName = "cline"
	}
	return &Pool{
		store:     st,
		client:    client,
		vendor:    vendorName,
		log:       log,
		cooldowns: make(map[int64]time.Time),
		picker:    provider.NewWeightedPicker(),
	}
}

// SetClock 注入时钟（测试用）。
func (p *Pool) SetClock(now func() time.Time) { p.now = now }

func (p *Pool) nowFunc() time.Time {
	if p.now != nil {
		return p.now()
	}
	return time.Now()
}

// Vendor 返回厂商标识。
func (p *Pool) Vendor() string { return p.vendor }

// Client 返回底层 HTTP 客户端（管理接口的业务调用用）。
func (p *Pool) Client() *Client { return p.client }

// SetEndpoint 更新上游地址（配置热重载时用）。
func (p *Pool) SetEndpoint(endpoint string) {
	if p.client == nil {
		return
	}
	p.client.Endpoint = strings.TrimRight(endpoint, "/")
}

// ---------------------------------------------------------------------------
// 冷却
// ---------------------------------------------------------------------------

// MarkCooldown 用默认时长冷却账号。
func (p *Pool) MarkCooldown(id int64) { p.markCooldownFor(id, DefaultCooldown) }

// markCooldownFor 冷却账号指定时长。
func (p *Pool) markCooldownFor(id int64, d time.Duration) {
	if id <= 0 {
		return
	}
	if d <= 0 {
		d = DefaultCooldown
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	until := p.nowFunc().Add(d)
	if cur, ok := p.cooldowns[id]; !ok || until.After(cur) {
		p.cooldowns[id] = until
	}
}

// ClearCooldown 解除账号冷却（人工确认账号已恢复）。
func (p *Pool) ClearCooldown(id int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.cooldowns, id)
}

// IsCoolingDown 报告账号是否冷却中（已过期的冷却自动清除）。
func (p *Pool) IsCoolingDown(id int64) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	until, ok := p.cooldowns[id]
	if !ok {
		return false
	}
	if !p.nowFunc().Before(until) {
		delete(p.cooldowns, id)
		return false
	}
	return true
}

// CooldownUntil 返回账号冷却到期时间（未冷却为零值）。
func (p *Pool) CooldownUntil(id int64) time.Time {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.cooldowns[id]
}

// ---------------------------------------------------------------------------
// 选号与令牌
// ---------------------------------------------------------------------------

// PickAccount 选出一个可用账号：跳过禁用/无令牌/冷却中的账号，其余按游标轮询。
// exclude 为本请求已尝试过的账号 id。
//
// 与 CodeBuddy 池的差异：无「积分耗尽」维度，因此不存在耗尽退化逻辑——
// 全部冷却时直接返回错误（上层换上游），而不是硬塞一个明知不可用的号。
func (p *Pool) PickAccount(exclude map[int64]bool) (*store.VendorAccount, error) {
	accounts, err := p.store.ListVendorAccounts(p.vendor)
	if err != nil {
		return nil, fmt.Errorf("读取账号池失败: %w", err)
	}
	var avail []*store.VendorAccount
	for _, a := range accounts {
		if a == nil || !a.Enabled || strings.TrimSpace(a.AccessToken) == "" {
			continue
		}
		if exclude != nil && exclude[a.ID] {
			continue
		}
		if p.IsCoolingDown(a.ID) {
			continue
		}
		avail = append(avail, a)
	}
	if len(avail) == 0 {
		return nil, fmt.Errorf("没有可用的 cline 账号（全部禁用、无令牌或冷却中）: %w", vendor.ErrNoAccounts)
	}

	// 加权轮询：按账号 weight 分配，权重越高越常被选中；同权重即均匀轮询。
	idx := p.picker.Pick(avail)
	if idx < 0 {
		return nil, fmt.Errorf("没有可用的 cline 账号（全部禁用、无令牌或冷却中）: %w", vendor.ErrNoAccounts)
	}
	return avail[idx], nil
}

// EnsureValidToken 确保账号 access token 可用：临近/已过期则用 refresh token 刷新并写回。
func (p *Pool) EnsureValidToken(ctx context.Context, a *store.VendorAccount) error {
	if a == nil {
		return fmt.Errorf("账号为空")
	}
	if !a.NeedRefresh(p.nowFunc().UnixMilli()) {
		return nil
	}
	if strings.TrimSpace(a.RefreshToken) == "" {
		return fmt.Errorf("账号 %d 缺少 refresh token，无法刷新", a.ID)
	}

	resp, err := p.client.RefreshToken(a.RefreshToken)
	if err != nil {
		// 旧 token 尚未真正过期 → 继续用它（一次刷新抖动不该阻断请求）
		if a.ExpiresAt > p.nowFunc().UnixMilli() {
			p.log.Warn("cline 刷新令牌失败，暂用旧令牌继续", "account_id", a.ID, "error", err)
			return nil
		}
		return fmt.Errorf("刷新令牌失败: %w", err)
	}

	access := resp.Data.AccessToken
	if access != "" && !strings.HasPrefix(access, AccessTokenPrefix) {
		access = AccessTokenPrefix + access
	}
	refresh := resp.Data.RefreshToken
	if refresh == "" {
		refresh = a.RefreshToken
	}
	// 提前 60 秒视为过期，避免边界上带着刚失效的令牌打上游（与 Cline-Proxy 一致）
	expiresAt := ParseExpiry(resp.Data.ExpiresAt)
	if expiresAt > 0 {
		expiresAt -= 60000
	}

	if uerr := p.store.UpdateVendorAccountToken(a.ID, access, refresh, expiresAt, 0, p.nowFunc().UnixMilli()); uerr != nil {
		p.log.Warn("cline 保存刷新后的令牌失败", "account_id", a.ID, "error", uerr)
	}
	a.AccessToken = access
	a.RefreshToken = refresh
	if expiresAt > 0 {
		a.ExpiresAt = expiresAt
	}
	p.log.Info("cline 令牌已刷新", "account_id", a.ID, "account", a.Name)
	return nil
}

// RefreshCredits Cline 无额度查询接口，返回零值（管理界面「刷新余额」不会报错）。
func (p *Pool) RefreshCredits(_ context.Context, _ *store.VendorAccount) (*vendor.Credits, error) {
	return &vendor.Credits{}, nil
}
