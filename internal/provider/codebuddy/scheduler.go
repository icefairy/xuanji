package codebuddy

import (
	"context"
	"crypto/rand"
	"fmt"
	"log/slog"
	"math/big"
	"strings"
	"sync"
	"time"

	"github.com/icefairy/xuanji/internal/store"
)

// 本文件移植自 Node 版 core/checkinScheduler.js：每日自动签到调度。
//
// 核心行为（逐条保留，这些都是「看起来像真人」与「不漏签」的关键）：
//   - 按签到时区（默认 Asia/Shanghai）的自然日结算，不跟服务器本地时区走
//   - 每天在 05:00–09:00 之间随机取整分钟 + 秒级抖动，每个账号各自独立随机
//   - 窗口已过（如服务睡到 10 点才启动）→ 立即补签，不漏当天
//   - 签到失败 → 5 分钟后（再加 0–60s 抖动）重试
//   - 「上次签到日期」与「下次签到时间」持久化，重启后不重复签也不漏签
//
// 之所以内建到网关：签到是纯代码定时任务，不需要任何界面点按。

// 调度参数（与 Node 版一致）。
const (
	// WindowStartHour / WindowEndHour 每日随机签到窗口（签到时区的小时）。
	WindowStartHour = 5
	WindowEndHour   = 9
	// retryDelay 签到失败后的重试间隔。
	retryDelay = 5 * time.Minute
	// retryJitterMax 重试间隔上的随机抖动上限（避免同刻扎堆重试）。
	retryJitterMax = 60 * time.Second
	// DefaultTickInterval 调度心跳间隔。
	DefaultTickInterval = 30 * time.Second
	// DefaultTimeZone 签到时区（腾讯侧按国内自然日结算）。
	DefaultTimeZone = "Asia/Shanghai"
)

// AutoCheckinConfigKey 是自动签到的全局开关配置键。
// 与 Node 版 store.autoCheckinEnabled 对应：除了单个账号的 auto_checkin 开关，
// 另有一个全局总闸（任一为关则不签），便于临时停掉全部签到而不动账号配置。
const AutoCheckinConfigKey = "vendor.codebuddy.auto_checkin"

// AccountStore 是调度器需要的账号读写能力（便于测试注入）。
type AccountStore interface {
	// ListVendorAccounts 列出账号（vendor 为空表示全部）。
	ListVendorAccounts(vendor string) ([]*store.VendorAccount, error)
	// UpdateVendorAccountCheckin 持久化签到状态（lastDate 为空表示保持原值）。
	UpdateVendorAccountCheckin(id int64, lastDate string, nextAt int64) error
	// GetConfig 读配置（全局签到开关）；实现方可返回空串表示未设置。
	GetConfig(key string) (string, error)
}

// Scheduler 驱动每日自动签到。
type Scheduler struct {
	client   *Client
	store    AccountStore
	loc      *time.Location
	vendor   string
	interval time.Duration
	log      *slog.Logger

	// now 注入当前时间（测试用）；nil 用 time.Now。
	now func() time.Time
	// randomInt 注入随机数 [0,n)（测试用）；nil 用 crypto/rand。
	randomInt func(n int) int

	stop    chan struct{}
	done    chan struct{}
	running bool
	// baselineDay 记录本进程已建过「今日消耗」基线的日子（避免每次心跳都打上游）。
	baselineDay string
	mu          sync.Mutex

	// refreshPool 可选：签到成功后用于刷新积分缓存。
	refreshPool *Pool

	// dailyActive 可选：国际版 Daily Active 奖励的只读观测器。
	// 国际版没有签到接口，奖励是次日到账的资源包，只能靠快照比对观测。
	dailyActive *DailyActiveObserver
}

// NewScheduler 构造签到调度器。tz 为空则用 DefaultTimeZone（无法解析时退回 UTC 并在日志告警）。
func NewScheduler(client *Client, store AccountStore, vendor string, tz string, log *slog.Logger, pool ...*Pool) *Scheduler {
	if log == nil {
		log = slog.Default()
	}
	loc, err := time.LoadLocation(tz)
	if err != nil || loc == nil {
		if tz != "" {
			log.Warn("codebuddy 签到：时区解析失败，退回 Asia/Shanghai", "tz", tz, "error", err)
		}
		loc, err = time.LoadLocation(DefaultTimeZone)
		if err != nil {
			log.Warn("codebuddy 签到：Asia/Shanghai 也不可用，退回 UTC", "error", err)
			loc = time.UTC
		}
	}
	s := &Scheduler{
		client:      client,
		store:       store,
		loc:         loc,
		vendor:      vendor,
		interval:    DefaultTickInterval,
		log:         log,
		stop:        make(chan struct{}),
		done:        make(chan struct{}),
	}
	if len(pool) > 0 {
		s.refreshPool = pool[0]
	}
	return s
}

// SetDailyActiveObserver 注入 Daily Active 观测器（国际版用；国内版无此概念）。
func (s *Scheduler) SetDailyActiveObserver(o *DailyActiveObserver) {
	s.dailyActive = o
}

// SetInterval 覆盖心跳间隔（测试用）。
func (s *Scheduler) SetInterval(d time.Duration) {
	if d > 0 {
		s.interval = d
	}
}

// SetClock 注入时钟与随机源（测试用）。
func (s *Scheduler) SetClock(now func() time.Time, randomInt func(n int) int) {
	if now != nil {
		s.now = now
	}
	if randomInt != nil {
		s.randomInt = randomInt
	}
}

func (s *Scheduler) nowFunc() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

func (s *Scheduler) randInt(n int) int {
	if n <= 0 {
		return 0
	}
	if s.randomInt != nil {
		return s.randomInt(n)
	}
	v, err := rand.Int(rand.Reader, big.NewInt(int64(n)))
	if err != nil {
		return 0
	}
	return int(v.Int64())
}

// Start 启动调度循环（幂等）。启动后先跑一次（覆盖「服务在窗口后才启动」的补签）。
func (s *Scheduler) Start(ctx context.Context) {
	go func() {
		defer close(s.done)
		// 启动即跑一次：错过的窗口要立即补签，不能等下一个 tick
		s.SafeTick(ctx)
		t := time.NewTicker(s.interval)
		defer t.Stop()
		for {
			select {
			case <-s.stop:
				return
			case <-ctx.Done():
				return
			case <-t.C:
				s.SafeTick(ctx)
			}
		}
	}()
	s.log.Info("codebuddy 自动签到调度已启动",
		"tz", s.loc.String(),
		"window", fmt.Sprintf("%02d:00-%02d:00", WindowStartHour, WindowEndHour),
		"interval", s.interval.String())
}

// Stop 停止调度循环并等待退出。
func (s *Scheduler) Stop() {
	select {
	case <-s.stop:
	default:
		close(s.stop)
	}
	select {
	case <-s.done:
	case <-time.After(3 * time.Second):
	}
}

// SafeTick 执行一次调度，保证不并发进入、不因 panic 打断循环。
func (s *Scheduler) SafeTick(ctx context.Context) {
	if s.running {
		return
	}
	s.running = true
	defer func() {
		s.running = false
		if r := recover(); r != nil {
			s.log.Error("codebuddy 签到调度 panic", "panic", r)
		}
	}()
	if err := s.Tick(ctx, s.nowFunc()); err != nil {
		s.log.Warn("codebuddy 签到调度出错", "error", err)
	}
}

// Tick 执行一次调度（导出便于测试直接驱动）。
// now 为当前时间；返回错误仅用于日志，单个账号失败不影响其他账号。
func (s *Scheduler) Tick(ctx context.Context, now time.Time) error {
	// Daily Active 观测（国际版）优先：它是只读的，不受签到总闸影响——
	// 即使关掉自动签到，也应继续记录「昨天有没有拿到每日活跃奖励」。
	if s.dailyActive != nil {
		s.dailyActive.Tick(ctx, now)
	}
	// 全局总闸：未设置默认开启（与 Node 版默认 true 一致）
	if !s.globalEnabled() {
		return nil
	}
	accounts, err := s.store.ListVendorAccounts(s.vendor)
	if err != nil {
		return fmt.Errorf("list accounts: %w", err)
	}
	day := TodayKey(now, s.loc)
	nowMs := now.UnixMilli()
	// 0 点后的首个心跳：为未建档账号建「今日消耗」基线。
	// 放在签到窗口（05:00-09:00）之前，今日消耗才真的是「从 00:00 起算」；
	// 同一天只扫一轮（已建档的账号会被 EnsureDailyBaseline 跳过，不发请求）。
	if s.beginBaselineDay(day) {
		s.ensureDailyBaselines(ctx, day)
	}
	for _, a := range accounts {
		if a == nil || !a.Enabled || !a.AutoCheckin || a.AccessToken == "" {
			continue
		}
		s.processAccount(ctx, a, now, nowMs, day)
	}
	return nil
}

// ensureDailyBaselines 为本日内尚未建档的账号建立「今日消耗」基线。
//
// 由 beginBaselineDay 选中的那一次 tick 调用（即签到时区下当天首个心跳），
// 每个账号一天最多打一次积分接口；已建档的账号直接跳过，不发请求。
func (s *Scheduler) ensureDailyBaselines(ctx context.Context, day string) {
	if s.refreshPool == nil {
		return
	}
	accounts, err := s.store.ListVendorAccounts(s.vendor)
	if err != nil {
		s.log.Warn("codebuddy 建每日积分基线：读账号列表失败", "error", err)
		return
	}
	for _, a := range accounts {
		if a == nil || !a.Enabled || a.AccessToken == "" {
			continue
		}
		created, err := s.refreshPool.EnsureDailyBaseline(ctx, a)
		if err != nil {
			// 失败仅告警（不重试）：常见原因是令牌已失效，当天重试也是同样结果，
			// 而每 30s 重试一遍会给上游白打上千次请求。次日心跳会自然重试。
			s.log.Debug("codebuddy 建每日积分基线失败",
				"account", s.label(a), "error", err)
			continue
		}
		if created {
			s.log.Info("codebuddy 已建立当日积分基线，今日消耗从 00:00 起算",
				"account", s.label(a), "day", day)
		}
	}
}

// beginBaselineDay 报告「今天还没建过基线」并把今天记为已处理。
//
// 用进程内标记而非纯按时刻判断：心跳可能因重启/停机错过 0 点周边，
// 只看「距 0 点多久」会永远不建基线；用「今天是否处理过」则重启后也能补建
// （DB 快照本身幂等，已建档的账号不会重复写库、不会重复请求上游）。
func (s *Scheduler) beginBaselineDay(day string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.baselineDay == day {
		return false
	}
	s.baselineDay = day
	return true
}

func (s *Scheduler) processAccount(ctx context.Context, a *store.VendorAccount, now time.Time, nowMs int64, day string) {
	// 今日已签 → 跳过（幂等：重启后不会重复签）
	if a.LastCheckinDate == day {
		return
	}

	target := PickTarget(now, a.NextCheckinAt, s.loc, s.randInt)
	targetMs := target.UnixMilli()

	// 凭证失效（401/403）当天不再尝试：重试不可能自愈，只会每 30 秒刷一条告警。
	// 2026-10-26 生产实测：上一版只把 next 写成「次日 05:00」，但 PickTarget 会把
	// 「早于当前窗口起点」的目标当成「昨天遗留」清零，次日 05:00 一到就退化成
	// 30 秒一次的满速重试（09:00-18:00 每个整点固定 480 次，全天 4769 条）。
	// 这里在抽签之前就拦住：目标晚于当前窗口终点（即次日窗口）则直接静默等待。
	if s.resizeIfCredentialBlocked(now, a) {
		return
	}

	// 目标时间变化则落库，避免重启后重新抽签（也避免同一天重复安排）
	if targetMs != a.NextCheckinAt {
		if err := s.store.UpdateVendorAccountCheckin(a.ID, a.LastCheckinDate, targetMs); err != nil {
			s.log.Warn("codebuddy 保存签到计划失败", "account", s.label(a), "error", err)
		}
		if target.After(now) {
			s.log.Info("codebuddy 已安排自动签到",
				"account", s.label(a), "at", target.In(s.loc).Format("2006-01-02 15:04:05"))
		}
	}

	if now.Before(target) {
		return
	}

	// 到点：执行签到
	acct := checkinAccount(a)
	res, err := s.client.DailyCheckin(ctx, acct)
	if err != nil {
		// 失败：保留原签到日期，安排稍后重试
		next := nowMs + retryDelay.Milliseconds() + int64(s.randInt(int(retryJitterMax/time.Millisecond)))
		// 凭证失效（401/403）不可能靠重试自愈：继续 5 分钟重打只会持续刷屏。
		// 2026-10-24/25 生产实测：4 个 token 失效账号连续 42 小时零恢复，
		// 两天累计 1360 条 401 告警（占 WARN 总量 66%），淹没真正的故障信号。
		// 退避到次日签到窗口前重试：既不再刷屏，又能在人工更新 token 后自动恢复。
		if isCredentialError(err) {
			next = s.credentialRetryAt(now, nowMs)
		}
		if uerr := s.store.UpdateVendorAccountCheckin(a.ID, a.LastCheckinDate, next); uerr != nil {
			s.log.Warn("codebuddy 保存重试计划失败", "account", s.label(a), "error", uerr)
		}
		s.log.Warn("codebuddy 自动签到失败（稍后重试）", "account", s.label(a), "error", err)
		return
	}

	// 成功（含「今日已签到」正常态）：记录日期并清空目标时间
	if !s.confirmCheckedIn(ctx, a, res) {
		// 签到接口返回成功但状态确认未签到：按失败处理，稍后重试（避免空转漏签）
		next := nowMs + retryDelay.Milliseconds() + int64(s.randInt(int(retryJitterMax/time.Millisecond)))
		if uerr := s.store.UpdateVendorAccountCheckin(a.ID, a.LastCheckinDate, next); uerr != nil {
			s.log.Warn("codebuddy 保存重试计划失败", "account", s.label(a), "error", uerr)
		}
		s.log.Warn("codebuddy 签到返回成功但状态未确认，稍后重试", "account", s.label(a))
		return
	}
	if err := s.store.UpdateVendorAccountCheckin(a.ID, day, 0); err != nil {
		s.log.Warn("codebuddy 保存签到结果失败", "account", s.label(a), "error", err)
	}
	if res != nil && res.AlreadyCheckedIn {
		s.log.Info("codebuddy 签到：今日已签到", "account", s.label(a))
		return
	}
	s.log.Info("codebuddy 自动签到成功", "account", s.label(a))
	// 签到成功后刷新一次积分（更新缓存/当日快照）；失败仅告警，不阻断。
	if s.refreshPool != nil {
		if _, err := s.refreshPool.RefreshCredits(context.Background(), a); err != nil {
			s.log.Warn("codebuddy 签到后刷新积分失败", "account", s.label(a), "error", err)
		}
	}
}

// confirmCheckedIn 在签到接口返回成功后再查一次签到状态，确认当日确实已签。
//
// 为什么要多这一查：上游签到接口存在「返回成功但实际未计入」的情况（活动规则变更、
// 幂等窗口等）。只看接口返回码会漏签一整天且不再重试。查询失败时信任签到返回，
// 避免因状态字段差异而空转重试（与 Node 版 confirmCheckedIn 一致）。
func (s *Scheduler) confirmCheckedIn(ctx context.Context, a *store.VendorAccount, res *CheckinResult) bool {
	if res != nil && res.AlreadyCheckedIn {
		return true
	}
	if res == nil {
		return false
	}
	st, err := s.client.CheckinStatus(ctx, checkinAccount(a))
	if err != nil {
		// 查询失败：信任签到接口的成功返回
		return true
	}
	return st.TodayCheckedIn
}

// globalEnabled 读全局签到总闸（未配置视为开启）。
func (s *Scheduler) globalEnabled() bool {
	v, err := s.store.GetConfig(AutoCheckinConfigKey)
	if err != nil || strings.TrimSpace(v) == "" {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "false", "0", "off", "no":
		return false
	}
	return true
}

// checkinAccount 把存储层账号转为 provider 账号（调度器内部用）。
func checkinAccount(a *store.VendorAccount) *Account {
	if a == nil {
		return nil
	}
	return &Account{
		AccessToken:      a.AccessToken,
		RefreshToken:     a.RefreshToken,
		Domain:           a.Domain,
		ExpiresAt:        a.ExpiresAt,
		RefreshExpiresAt: a.RefreshExpiresAt,
		LastRefreshAt:    a.LastRefreshAt,
		UID:              a.UID,
		Nickname:         a.Nickname,
		EnterpriseID:     a.EnterpriseID,
	}
}

func (s *Scheduler) label(a *store.VendorAccount) string {
	if a == nil {
		return ""
	}
	if a.Name != "" {
		return a.Name
	}
	if a.UID != "" {
		return a.UID
	}
	return fmt.Sprintf("#%d", a.ID)
}

// TodayKey 返回签到时区下的自然日 key（YYYY-MM-DD）。
func TodayKey(now time.Time, loc *time.Location) string {
	if loc == nil {
		loc = time.UTC
	}
	return now.In(loc).Format("2006-01-02")
}

// WindowBounds 返回签到时区下「今天」的签到窗口起止时间。
func WindowBounds(now time.Time, loc *time.Location) (start, end time.Time) {
	if loc == nil {
		loc = time.UTC
	}
	l := now.In(loc)
	start = time.Date(l.Year(), l.Month(), l.Day(), WindowStartHour, 0, 0, 0, loc)
	end = time.Date(l.Year(), l.Month(), l.Day(), WindowEndHour, 0, 0, 0, loc)
	return start, end
}

// RandomBetween 在 [from, to) 内取随机时刻，粒度到「整分钟 + 随机秒」。
// 与 Node 版 randomBetween 一致：分钟随机 + 秒随机，让签到在窗口内分散开。
func RandomBetween(from, to time.Time, randomInt func(n int) int) time.Time {
	if !to.After(from) {
		return from
	}
	rangeMs := to.Sub(from).Milliseconds()
	// 分钟数上限；不足 1 分钟时取 0（只随机秒）
	minMax := int(rangeMs / 60000)
	if minMax < 1 {
		minMax = 1
	}
	randMin := randomInt(minMax)
	if randMin < 0 {
		randMin = 0
	}
	randSec := randomInt(60)
	if randSec < 0 {
		randSec = 0
	}
	offset := time.Duration(randMin)*time.Minute + time.Duration(randSec)*time.Second
	out := from.Add(offset)
	if !out.Before(to) {
		// 随机越界（理论上不会）时回退到窗口内随机前一秒
		return to.Add(-time.Second)
	}
	return out
}

// PickTarget 决定「今天」的目标签到时间。
//
// 决策规则（与 Node 版 pickTarget 逐条对应）：
//  1. 已有目标且落在今天窗口内 → 沿用（保证重启不重抽）
//  2. 已有目标早于今天窗口起点 → 视为昨天遗留，重抽
//  3. 已有目标晚于窗口终点且不属于重试 → 视为旧版宽窗口遗留，重抽
//  4. 窗口已过（now >= end）→ 返回 now，立即补签
//  5. 否则在 [max(now, start), end) 内随机
func PickTarget(now time.Time, existingNextAt int64, loc *time.Location, randomInt func(n int) int) time.Time {
	start, end := WindowBounds(now, loc)

	// 重试目标允许晚于窗口终点（失败后 5 分钟重试可能落在 9 点后），
	// 因此仅在「远超重试范围」时才作废。
	maxRetryAt := now.Add(retryDelay + time.Minute)

	if existingNextAt > 0 {
		next := time.UnixMilli(existingNextAt)
		if next.Before(start) {
			existingNextAt = 0 // 昨天遗留
		} else if next.After(end) && next.After(maxRetryAt) {
			existingNextAt = 0 // 过远的旧目标
		}
	}
	if existingNextAt > 0 {
		return time.UnixMilli(existingNextAt)
	}

	// 窗口已过 → 立即补签
	if !now.Before(end) {
		return now
	}
	from := now
	if start.After(from) {
		from = start
	}
	return RandomBetween(from, end, randomInt)
}

// resizeIfCredentialBlocked 判断账号是否处于「凭证失效、今日不再尝试」状态。
//
// 判据：next_checkin_at 晚于当前窗口终点（即已被安排到次日窗口）。
// 这种情况下不做任何重试，也不改动已落库的计划，保持静默直到次日。
// 返回 true 表示今日应跳过。
func (s *Scheduler) resizeIfCredentialBlocked(now time.Time, a *store.VendorAccount) bool {
	if a == nil || a.NextCheckinAt <= 0 {
		return false
	}
	_, end := WindowBounds(now, s.loc)
	return time.UnixMilli(a.NextCheckinAt).After(end)
}

// credentialRetryAt 计算「凭证失效」后的下次重试时刻：次日签到窗口起点。
//
// 为什么不用固定长退避：签到按自然日结算，跨过一次窗口就少签一天；
// 锚定到次日窗口起点，既能保证人工更新 token 后第二天自动恢复签到，
// 也把重试频率从「每 5 分钟」降到「每天一次」。
func (s *Scheduler) credentialRetryAt(now time.Time, nowMs int64) int64 {
	day := now.In(s.loc)
	next := time.Date(day.Year(), day.Month(), day.Day()+1, WindowStartHour, 0, 0, 0, s.loc)
	at := next.UnixMilli()
	// 极端情况下（时钟异常）若算出的时刻不晚于当下，退化为标准重试间隔。
	if at <= nowMs {
		return nowMs + retryDelay.Milliseconds() + int64(s.randInt(int(retryJitterMax/time.Millisecond)))
	}
	return at
}
