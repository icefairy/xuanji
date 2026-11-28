package codebuddy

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

// 本文件移植自 Node 版 core/session.js 的池模式 + core/openai.js 的换号重试：
//   - 池模式轮询选号，跳过「积分耗尽」与「冷却中」的账号
//   - 上游 429（实测即该账号额度耗尽，不会秒级自愈）→ 冷却该账号并换下一个
//   - 只有 429 / 5xx / 连接层错误才换号；其余 4xx 是请求本身的问题，换号无意义
//   - 显式指定账号时只试一次（指定了就尊重用户选择）

// 与共享契约 internal/provider/vendor 的关系（2026-09-17）：
// 以下类型以别名指向 vendor 包，使本包原有的 ForwardOptions/ForwardResult/Usage/
// Credits 等写法零改动即可满足 vendor.Pool 接口。新增厂商请直接使用 vendor 包类型。
type (
	// ForwardOptions 转发参数（见 vendor.ForwardOptions）。
	ForwardOptions = vendor.ForwardOptions
	// ForwardResult 一次账号感知转发的产物（见 vendor.ForwardResult）。
	ForwardResult = vendor.ForwardResult
	// Usage token 用量（见 vendor.Usage）。
	Usage = vendor.Usage
	// Credits 账号积分余额（见 vendor.Credits）。
	Credits = vendor.Credits
	// CreditResource 积分资源包明细（见 vendor.CreditResource）。
	CreditResource = vendor.CreditResource
)

// 编译期断言：*Pool 必须满足共享契约 vendor.Pool。
var _ vendor.Pool = (*Pool)(nil)

// 池参数（与 Node 版 config.js 一致）。
const (
	// DefaultCooldown429 是收到 429 后该账号的冷却时长。
	//
	// 1 分钟（而非早前的 60 分钟）：上游 429 的实际语义是模型繁忙
	// （"Model busy. Please switch models or retry later"），几分钟内就恢复，
	// 不是封号。60 分钟会让整个池在单账号场景下空转一小时。
	// 生产可用 upstream.<name>.cooldown_429 覆盖（见 SetCooldown429）。
	DefaultCooldown429 = 1 * time.Minute
	// DefaultMaxAccountAttempts 是单次请求最多尝试的账号数（换号重试上限）。
	DefaultMaxAccountAttempts = 3
	// DefaultCreditRefreshInterval 是积分自动刷新的间隔。默认 10 分钟：
	// 签到每天一次，积分刷新不需要那么频繁；10 分钟足够在额度耗尽后快速感知，
	// 也不会对上游造成过多查询压力（每个账号一次 HTTP）。
	DefaultCreditRefreshInterval = 10 * time.Minute
)

// Pool 管理 CodeBuddy 账号池：选号、冷却、积分感知、令牌刷新。
type Pool struct {
	store  *store.Store
	client *Client
	vendor string
	log    *slog.Logger

	// cooldowns 账号冷却表：id → 冷却到期时间。仅内存（重启后由积分缓存兜底）。
	cooldowns map[int64]time.Time
	// picker 加权轮询选号器（按账号 weight 决定优先用哪个）。
	// 取代原先的 cursor 取模轮询：同权重时行为与原来完全一致，
	// 权重不同则按比例分配。
	picker *provider.WeightedPicker
	mu     sync.Mutex

	// 可注入用于测试
	now func() time.Time

	// cooldown429 收到 429 后的冷却时长；0 表示用 DefaultCooldown429。
	cooldown429 time.Duration
}

// NewPool 创建账号池。
func NewPool(st *store.Store, client *Client, vendor string, log *slog.Logger) *Pool {
	if log == nil {
		log = slog.Default()
	}
	if vendor == "" {
		vendor = "codebuddy"
	}
	return &Pool{
		store:     st,
		client:    client,
		vendor:    vendor,
		log:       log,
		cooldowns: make(map[int64]time.Time),
		picker:    provider.NewWeightedPicker(),
	}
}

// SetClock 注入时钟（测试用）。
func (p *Pool) SetClock(now func() time.Time) {
	if now != nil {
		p.now = now
	}
}

func (p *Pool) nowFunc() time.Time {
	if p.now != nil {
		return p.now()
	}
	return time.Now()
}

// MarkCooldown 把账号标记为冷却中（收到 429 或额度耗尽时调用）。
func (p *Pool) MarkCooldown(id int64) {
	p.markCooldownFor(id, p.Cooldown429())
}

// Cooldown429 返回 429 冷却时长（已配置值优先，否则默认值）。
func (p *Pool) Cooldown429() time.Duration {
	p.mu.Lock()
	d := p.cooldown429
	p.mu.Unlock()
	if d <= 0 {
		return DefaultCooldown429
	}
	return d
}

// SetCooldown429 设置 429 冷却时长（配置热重载时调用）。
// 非正值忽略，保留默认值——避免把账号永久锁死。
func (p *Pool) SetCooldown429(d time.Duration) {
	if d <= 0 {
		return
	}
	p.mu.Lock()
	p.cooldown429 = d
	p.mu.Unlock()
}

// markCooldownFor 按指定时长冷却账号。
func (p *Pool) markCooldownFor(id int64, d time.Duration) {
	if d <= 0 {
		d = DefaultCooldown429
	}
	p.mu.Lock()
	p.cooldowns[id] = p.nowFunc().Add(d)
	p.mu.Unlock()
	p.log.Warn("codebuddy 账号进入冷却", "account_id", id, "cooldown", d.String())
}

// ClearCooldown 清除账号冷却（人工测试成功或积分恢复时调用）。
func (p *Pool) ClearCooldown(id int64) {
	p.mu.Lock()
	delete(p.cooldowns, id)
	p.mu.Unlock()
}

// IsCoolingDown 查询账号是否在冷却中。
func (p *Pool) IsCoolingDown(id int64) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	until, ok := p.cooldowns[id]
	if !ok {
		return false
	}
	if !p.nowFunc().Before(until) {
		delete(p.cooldowns, id) // 到期自动恢复
		return false
	}
	return true
}

// CooldownUntil 返回账号冷却到期时间（未冷却返回零值）。
func (p *Pool) CooldownUntil(id int64) time.Time {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.cooldowns[id]
}

// Client 返回底层上游客户端（签到调度器需要它自己的 endpoint / 超时配置）。
func (p *Pool) Client() *Client { return p.client }

// SetEndpoint 更新上游后端地址（配置热重载时同步；空值表示用默认后端）。
func (p *Pool) SetEndpoint(endpoint string) {
	if p == nil || p.client == nil {
		return
	}
	p.client.Endpoint = strings.TrimRight(strings.TrimSpace(endpoint), "/")
}

// Vendor 返回池管理的厂商标识。
func (p *Pool) Vendor() string { return p.vendor }

// IsRetryableStatus 判断上游状态码是否应该「换账号重试」。
//
// 429 = 实测即该账号额度耗尽（调用方会冷却它）；5xx = 上游瞬时故障。
// 其余 4xx（如 400 参数错）是请求本身的问题，换号也没用。
func IsRetryableStatus(status int) bool {
	return status == 429 || status >= 500
}

// PickAccount 选出一个可用账号（等价于 PickAccountForModel(exclude, "")）。
//
// exclude 为本次请求已尝试过的账号 id（换号重试时排除）。
// 选择顺序（与 Node 版 pickAccount 一致）：
//  1. 跳过禁用、无令牌、冷却中、积分耗尽的账号
//  2. 从被查过的账号里取「积分可查且越多越优先」中的最高分（单账号时即它自己）
//  3. 若全部不可用（都被判耗尽/冷却），退化为在全部账号间轮询，而不是直接拒绝请求
func (p *Pool) PickAccount(exclude map[int64]bool) (*store.VendorAccount, error) {
	return p.PickAccountForModel(exclude, "")
}

// PickAccountForModel 按本次请求的模型选号。
//
// 与 PickAccount 的唯一区别：「真正免额度」的模型（hy3 / hy4free，以及探测出的
// 动态白名单，见 IsQuotaExemptModel）不因账号积分耗尽而被排除 —— 免费模型不吃
// 周期额度，已耗尽账号照样能服务，让它们继续分担免费模型流量。
//
// model 为空或非免费模型时行为与 PickAccount 完全一致。
func (p *Pool) PickAccountForModel(exclude map[int64]bool, model string) (*store.VendorAccount, error) {
	accounts, err := p.store.ListVendorAccounts(p.vendor)
	if err != nil {
		return nil, fmt.Errorf("读取账号池失败: %w", err)
	}

	freeModel := IsQuotaExemptModel(model)

	var avail []*store.VendorAccount    // 完全可用（未冷却、未耗尽）
	var fallback []*store.VendorAccount // 退化候选（冷却/耗尽，但仍可作为最后手段）
	for _, a := range accounts {
		if a == nil || !a.Enabled || strings.TrimSpace(a.AccessToken) == "" {
			continue
		}
		if exclude != nil && exclude[a.ID] {
			continue
		}
		// 冷却与积分耗尽是两件事：冷却表示上游刚报错（模型繁忙/限流），
		// 免费模型同样要等；积分耗尽则只是不吃免费额度，可放行。
		if p.IsCoolingDown(a.ID) {
			fallback = append(fallback, a)
			continue
		}
		if a.IsCreditExhausted() && !freeModel {
			fallback = append(fallback, a)
			continue
		}
		avail = append(avail, a)
	}

	pick := avail
	if len(pick) == 0 {
		// 全部被判耗尽/冷却：退化为在 fallback 里轮询，不直接拒绝请求
		//（与 Node 版一致：宁可试一下也不让用户拿不到服务）
		pick = fallback
		if len(pick) > 0 {
			p.log.Warn("codebuddy 账号池全部不可用（冷却/积分耗尽），退化为轮询", "count", len(pick))
		}
	}
	if len(pick) == 0 {
		return nil, fmt.Errorf("没有可用的 codebuddy 账号（全部禁用、无令牌或已排除）: %w", vendor.ErrNoAccounts)
	}

	// 加权轮询：权重由「厂商账户」列表里那一列决定，权重越高越常被选中。
	// 同权重时退化为均匀轮询，与升级前行为一致。
	idx := p.picker.Pick(pick)
	if idx < 0 {
		return nil, fmt.Errorf("没有可用的 codebuddy 账号（全部禁用、无令牌或已排除）: %w", vendor.ErrNoAccounts)
	}
	return pick[idx], nil
}

// EnsureValidToken 确保账号令牌可用：即将过期或已过期时先刷新，并写回 DB。
// 刷新失败时返回错误（调用方决定是否换号）；若只是网络抖动，Node 版会「继续用旧 token 尝试」，
// 此处保持一致：刷新失败但旧 token 尚未真正过期时不阻断。
func (p *Pool) EnsureValidToken(ctx context.Context, a *store.VendorAccount) error {
	if a == nil {
		return fmt.Errorf("账号为空")
	}
	nowMs := p.nowFunc().UnixMilli()
	if !a.NeedRefresh(nowMs) {
		return nil
	}

	acct := &Account{
		AccessToken:      a.AccessToken,
		RefreshToken:     a.RefreshToken,
		Domain:           a.Domain,
		ExpiresAt:        a.ExpiresAt,
		RefreshExpiresAt: a.RefreshExpiresAt,
		UID:              a.UID,
		Nickname:         a.Nickname,
		EnterpriseID:     a.EnterpriseID,
	}
	out, err := p.client.RefreshToken(ctx, acct, nowMs)
	if err != nil {
		// 旧 token 还没真正过期 → 继续用它试（避免一次刷新抖动就整轮失败）
		if a.ExpiresAt > nowMs {
			p.log.Warn("codebuddy 刷新令牌失败，暂用旧令牌继续", "account_id", a.ID, "error", err)
			return nil
		}
		return fmt.Errorf("刷新令牌失败: %w", err)
	}

	if uerr := p.store.UpdateVendorAccountToken(a.ID, out.AccessToken, out.RefreshToken,
		out.ExpiresAt, out.RefreshExpiresAt, out.LastRefreshAt); uerr != nil {
		p.log.Warn("codebuddy 保存刷新后的令牌失败", "account_id", a.ID, "error", uerr)
	}
	// 归一认证域：国际版历史入口 www.workbuddy.ai 与 www.codebuddy.ai 是同一套
	// 账号/积分体系（2026-11-09 实测同一 uin、两边接口都通），统一记成 codebuddy.ai。
	// 刷新响应可能把 domain 回成 workbuddy.ai，这里一并归一后再落库。
	out.Domain = CanonicalDomain(firstNonEmptyStr(out.Domain, a.Domain))
	if out.Domain != "" && out.Domain != a.Domain {
		if derr := p.store.UpdateVendorAccountDomain(a.ID, out.Domain); derr != nil {
			p.log.Warn("codebuddy 保存归一后的认证域失败", "account_id", a.ID, "error", derr)
		}
		a.Domain = out.Domain
	}
	// 回写内存视图，供本次请求直接使用
	a.AccessToken = out.AccessToken
	a.RefreshToken = out.RefreshToken
	a.ExpiresAt = out.ExpiresAt
	a.RefreshExpiresAt = out.RefreshExpiresAt
	a.LastRefreshAt = out.LastRefreshAt
	p.log.Info("codebuddy 令牌已刷新", "account_id", a.ID, "account", a.Name)
	return nil
}

// RefreshCredits 查询账号积分并写回缓存（供池模式跳过耗尽账号）。
// 同时写入当日基线快照，用于计算「今日消耗」。
func (p *Pool) RefreshCredits(ctx context.Context, a *store.VendorAccount) (*Credits, error) {
	if a == nil {
		return nil, fmt.Errorf("账号为空")
	}
	if err := p.EnsureValidToken(ctx, a); err != nil {
		return nil, err
	}
	acct := &Account{
		AccessToken: a.AccessToken, RefreshToken: a.RefreshToken, Domain: a.Domain,
		UID: a.UID, Nickname: a.Nickname, EnterpriseID: a.EnterpriseID,
	}
	cr, err := p.client.GetCredits(ctx, acct)
	if err != nil {
		return nil, err
	}
	nowMs := p.nowFunc().UnixMilli()
	detail := creditDetailJSON(cr.Resources)
	if err := p.store.SetVendorCredit(a.ID, cr.UsageLeft, cr.UsageTotal, cr.UsageUsed, nowMs, detail); err != nil {
		p.log.Warn("codebuddy 保存积分缓存失败", "account_id", a.ID, "error", err)
	}
	// 当日基线快照（幂等：首次写入生效，作为「今日消耗」的 0 点基线）。
	// 用 Ensure 而非 Set：确保「读路径尚未建档」时在这里也能补上，
	// 否则今日消耗在下次列表刷新前会缺基线。
	day := TodayKey(p.nowFunc(), locOf(p))
	if _, _, err := p.store.EnsureVendorCreditSnapshot(a.ID, day, cr.UsageUsed, cr.UsageLeft, cr.UsageTotal); err != nil {
		p.log.Warn("codebuddy 保存积分快照失败", "account_id", a.ID, "error", err)
	}
	// 余额恢复 → 解除冷却（人工充值或额度重置后无需手动干预）
	if !isExhausted(cr.UsageLeft, cr.UsageTotal) {
		p.ClearCooldown(a.ID)
	}
	return cr, nil
}

// EnsureDailyBaseline 保证「今日消耗」的基线在当天 0 点后尽早建立。
//
// 上游只给累计已用（无「今日」字段），因此「今日消耗」只能是「当前累计 - 当日基线」。
// 而建基线需要打一次积分接口，不能靠「每次读列表」隐式触发（那会把每次刷新都变成一次
// 上游请求）。所以由调度器在当天首个心跳触发一次（见 Scheduler.ensureDailyBaselines）。
// **调用方必须先自查当日快照是否存在**（本方法会再查一次，但调用方在循环前查可避免
// 每 30s 把每个账号查一遍库）；每账号一天最多一次上游请求。
//
// 已建档则直接返回（不再请求上游）；created 区分「本次建档」与「已存在」。
func (p *Pool) EnsureDailyBaseline(ctx context.Context, a *store.VendorAccount) (created bool, err error) {
	if a == nil || !a.Enabled || strings.TrimSpace(a.AccessToken) == "" {
		return false, nil
	}
	day := TodayKey(p.nowFunc(), locOf(p))
	if _, found, gerr := p.store.GetVendorCreditSnapshot(a.ID, day); gerr != nil {
		return false, gerr
	} else if found {
		return false, nil
	}
	if _, rerr := p.RefreshCredits(ctx, a); rerr != nil {
		return false, rerr
	}
	// RefreshCredits 内部已用 Ensure 建基线；这里只确认结果。
	_, found, _ := p.store.GetVendorCreditSnapshot(a.ID, day)
	return found, nil
}

// StartCreditRefresh 启动积分自动刷新后台任务。
//
// 每隔 DefaultCreditRefreshInterval 扫描所有启用/有令牌的账号，
// 调用 RefreshCredits 更新缓存与当日快照。刷新失败只告警，
// 不阻断池的其他能力。
//
// ctx 取消时自动退出；停止方法：直接 cancel(ctx) 或在调用方持有 stop 函数调用。
func (p *Pool) StartCreditRefresh(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}
	go func() {
		ticker := time.NewTicker(DefaultCreditRefreshInterval)
		defer ticker.Stop()
		// 启动即跑一次：避免刚启动时缓存陈旧导致选到耗尽账号
		p.refreshAllCreditsLocked(ctx)
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				p.refreshAllCreditsLocked(ctx)
			}
		}
	}()
	p.log.Info("codebuddy 积分自动刷新已启动", "interval", DefaultCreditRefreshInterval.String())
}

// refreshAllCreditsLocked 为所有活跃账号刷新一次积分（在后台 goroutine 中运行）。
func (p *Pool) refreshAllCreditsLocked(ctx context.Context) {
	accounts, err := p.store.ListVendorAccounts(p.vendor)
	if err != nil {
		p.log.Warn("codebuddy 积分刷新：读账号列表失败", "error", err)
		return
	}
	for _, a := range accounts {
		if a == nil || !a.Enabled || strings.TrimSpace(a.AccessToken) == "" {
			continue
		}
		if _, cerr := p.RefreshCredits(ctx, a); cerr != nil {
			p.log.Debug("codebuddy 积分刷新失败（仅告警，不影响选号）", "account_id", a.ID, "error", cerr)
		}
	}
}

// isExhausted 判断积分是否耗尽（与 store.VendorAccount.IsCreditExhausted 同语义）。
func isExhausted(left, total int64) bool {
	if total <= 0 {
		return false
	}
	return left <= 0
}

// shanghaiLoc 是积分快照/签到共用的时区（腾讯侧按国内自然日结算）。
// 启动时解析一次；解析失败退回固定 +8 时区（不依赖 tzdata，容器内更稳）。
var shanghaiLoc = func() *time.Location {
	if loc, err := time.LoadLocation(DefaultTimeZone); err == nil && loc != nil {
		return loc
	}
	return time.FixedZone("CST", 8*3600)
}()

// locOf 返回池使用的时区（用于积分快照的日期 key）。
func locOf(p *Pool) *time.Location {
	return shanghaiLoc
}

// creditDetailJSON 把资源包明细序列化为 JSON（前端展示用）。
func creditDetailJSON(rs []CreditResource) string {
	if len(rs) == 0 {
		return "[]"
	}
	var b strings.Builder
	b.WriteByte('[')
	for i, r := range rs {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `{"package_code":%q,"package_name":%q,"left":%d,"total":%d,"used":%d,"expire_at":%q}`,
			r.PackageCode, r.PackageName, r.Left, r.Total, r.Used, r.ExpireAt)
	}
	b.WriteByte(']')
	return b.String()
}

// firstNonEmptyStr 返回第一个非空字符串（domain 兜底用）。
func firstNonEmptyStr(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
