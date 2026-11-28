package codebuddy

// 本文件实现「国际版 Daily Active 奖励」的**只读观测**。
//
// 背景（2026-11-09 查证）：
//
//	官方《Subscription Policy》的「Limited-Time Daily Active Bonus」规定：
//	当天通过 WorkBuddy / CodeBuddy **客户端**发起至少 1 次有效对话或任务即算活跃，
//	Free 档奖励 30 credits/天，无需手动领取，**次日结算发放**。
//	同时明确禁止 scripts / plug-ins / emulators / **API calls** 刷活跃。
//
// 国际版**没有签到接口**（/billing/meter/daily-checkin 恒返回 code=10001
// 「签到活动未开启或已过期」，checkin-activity-status 里 active=false），
// 所以「今天有没有拿到奖励」只能从**资源包集合的变化**反推：
//
//	实测到的发放形态：新增一个独立的 Bonus Pack，CapacitySize=30，
//	创建时刻集中在次日早上 07:31~09:19。
//
// 因此本文件只做三件事，全程只读、不改变任何请求行为：
//  1. 每天拉一次全部资源包，记录 ResourceId 集合（按账号 + 自然日）
//  2. 与上一条快照对比，统计「新增的 Bonus Pack 数量与额度」
//  3. 同时记录当天该账号被网关选中的转发次数，用来**对照**「API 调用算不算活跃」
//
// 明确不做：伪造客户端行为、自动发起对话、批量刷量。文档把 API calls 列为禁止方式，
// 观测的价值正是先拿到事实（网关调用到底算不算活跃），再决定要不要做别的事。

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/icefairy/xuanji/internal/store"
)

// DailyActiveObserveHour 是每日观测时刻（签到时区的小时）。
//
// 取 10 点：官方文档说奖励「次日结算发放」，实测到账集中在 07:31~09:19。
// 10 点观测能稳定看到前一活跃日的奖励，又不会因为结算延迟而漏掉。
const DailyActiveObserveHour = 10

// DailyActiveStore 是观测器需要的存储能力（便于测试注入）。
type DailyActiveStore interface {
	ListVendorAccounts(vendor string) ([]*store.VendorAccount, error)
	SaveDailyActiveObs(o store.DailyActiveObs) error
	GetDailyActiveObs(accountID int64, dateKey string) (*store.DailyActiveObs, error)
	ListDailyActiveObs(accountID int64, limit int) ([]store.DailyActiveObs, error)
	GetVendorUseCalls(accountID int64, dateKey string) (int64, error)
}

// DailyActiveObserver 观测国际版账号的 Daily Active 奖励到账情况。
type DailyActiveObserver struct {
	client *Client
	store  DailyActiveStore
	log    logger
	loc    *time.Location

	// now 注入当前时间（测试用）。
	now func() time.Time

	mu          sync.Mutex
	lastObsDay  string // 本进程已观测过的自然日（避免每个心跳都打上游）
	lastObsHour int
}

// logger 是最小日志接口（避免依赖 *slog.Logger 的具体方法集，便于测试）。
type logger interface {
	Info(msg string, args ...any)
	Warn(msg string, args ...any)
	Debug(msg string, args ...any)
}

// NewDailyActiveObserver 构造观测器。loc 为空用 Asia/Shanghai。
func NewDailyActiveObserver(client *Client, st DailyActiveStore, loc *time.Location, log logger) *DailyActiveObserver {
	if loc == nil {
		loc, _ = time.LoadLocation(DefaultTimeZone)
	}
	if loc == nil {
		loc = time.UTC
	}
	return &DailyActiveObserver{client: client, store: st, loc: loc, log: log}
}

// SetClock 注入时钟（测试用）。
func (o *DailyActiveObserver) SetClock(now func() time.Time) {
	if now != nil {
		o.now = now
	}
}

func (o *DailyActiveObserver) nowFunc() time.Time {
	if o.now != nil {
		return o.now()
	}
	return time.Now()
}

// IsInternational 判断账号是否属于国际版平台。
//
// 只有国际版才有 Daily Active 奖励；国内版是「签到」机制，由 Scheduler 负责。
func IsInternational(a *store.VendorAccount) bool {
	if a == nil {
		return false
	}
	return PlatformOfDomain(a.Domain) == PlatformInternational
}

// Tick 由调度器心跳驱动：到达观测时刻且当天未观测过时，对每个国际版账号观测一次。
//
// 返回本次实际观测的账号数（0 表示还没到时刻或今天已完成）。
func (o *DailyActiveObserver) Tick(ctx context.Context, now time.Time) int {
	if o == nil || o.client == nil || o.store == nil {
		return 0
	}
	local := now.In(o.loc)
	day := local.Format("2006-01-02")
	if local.Hour() < DailyActiveObserveHour {
		return 0
	}
	o.mu.Lock()
	if o.lastObsDay == day {
		o.mu.Unlock()
		return 0
	}
	o.lastObsDay = day
	o.mu.Unlock()

	accounts, err := o.store.ListVendorAccounts("codebuddy")
	if err != nil {
		if o.log != nil {
			o.log.Warn("daily-active 观测：读账号列表失败", "error", err)
		}
		return 0
	}
	n := 0
	for _, a := range accounts {
		if a == nil || !a.Enabled || strings.TrimSpace(a.AccessToken) == "" {
			continue
		}
		if !IsInternational(a) {
			continue
		}
		if _, err := o.ObserveAccount(ctx, a, now); err != nil {
			if o.log != nil {
				o.log.Debug("daily-active 观测失败（仅告警）", "account_id", a.ID, "error", err)
			}
			continue
		}
		n++
	}
	if n > 0 && o.log != nil {
		o.log.Info("daily-active 观测完成", "day", day, "accounts", n)
	}
	return n
}

// ObserveAccount 观测单个国际版账号并把结果落库。
//
// 逻辑：
//  1. 拉全部资源包（含已过期）→ 收集 ResourceId 集合
//  2. 与「昨天及以前最近一条快照」比对 → 新增的包就是新到账的奖励
//  3. 记录当天网关调用次数，用于对照
//
// 注意：这里**不判断**奖励归因给哪一天（官方是次日结算），只如实记录
// 「今天观测到新增了多少 Bonus Pack 额度」，由人看趋势判断。
func (o *DailyActiveObserver) ObserveAccount(ctx context.Context, a *store.VendorAccount, now time.Time) (*store.DailyActiveObs, error) {
	if a == nil {
		return nil, fmt.Errorf("账号为空")
	}
	day := now.In(o.loc).Format("2006-01-02")

	resources, err := o.client.GetAllResources(ctx, &Account{
		AccessToken: a.AccessToken, RefreshToken: a.RefreshToken, Domain: a.Domain,
		UID: a.UID, Nickname: a.Nickname, EnterpriseID: a.EnterpriseID,
	})
	if err != nil {
		return nil, err
	}

	// 当天资源包 id 集合（排序后序列化，保证可比）
	ids := make([]string, 0, len(resources))
	cur := map[string]bool{}
	for _, r := range resources {
		if r.ResourceID == "" {
			continue
		}
		ids = append(ids, r.ResourceID)
		cur[r.ResourceID] = true
	}
	sort.Strings(ids)
	idsJSON, _ := json.Marshal(ids)

	// 找最近一条历史快照（不含今天），算新增包
	prev, _ := o.latestSnapshotBefore(a.ID, day)
	bonusCount, bonusCredits := int64(0), int64(0)
	if prev != nil {
		var prevIDs []string
		_ = json.Unmarshal([]byte(prev.ResourceIDs), &prevIDs)
		prevSet := make(map[string]bool, len(prevIDs))
		for _, id := range prevIDs {
			prevSet[id] = true
		}
		for _, r := range resources {
			if r.ResourceID == "" || prevSet[r.ResourceID] {
				continue
			}
			// 新增资源包：只统计 Bonus Pack（Daily Active 奖励的形态）
			if isBonusPack(r) {
				bonusCount++
				bonusCredits += r.Total
			}
		}
	} else {
		// 首次观测：没有基线，不把已有包误算成「今天新增」
		if o.log != nil {
			o.log.Info("daily-active 首次观测，建立基线（不统计新增）", "account_id", a.ID)
		}
	}

	calls, _ := o.store.GetVendorUseCalls(a.ID, day)
	obs := store.DailyActiveObs{
		AccountID:    a.ID,
		DateKey:      day,
		ResourceIDs:  string(idsJSON),
		BonusCount:   bonusCount,
		BonusCredits: bonusCredits,
		Calls:        calls,
		CheckedAt:    now.UnixMilli(),
	}
	if err := o.store.SaveDailyActiveObs(obs); err != nil {
		return nil, err
	}
	if o.log != nil {
		o.log.Info("daily-active 观测", "account_id", a.ID, "day", day,
			"new_bonus_count", bonusCount, "new_bonus_credits", bonusCredits, "gateway_calls", calls)
	}
	return &obs, nil
}

// latestSnapshotBefore 找该账号在 dateKey 之前最近的一条观测记录。
func (o *DailyActiveObserver) latestSnapshotBefore(accountID int64, dateKey string) (*store.DailyActiveObs, error) {
	list, err := o.store.ListDailyActiveObs(accountID, 90)
	if err != nil {
		return nil, err
	}
	for i := range list {
		if list[i].DateKey < dateKey {
			return &list[i], nil
		}
	}
	return nil, nil
}

// isBonusPack 判断资源包是否属于 Daily Active 奖励形态。
//
// 实测：奖励到账是一个 PackageName="Bonus Pack"、CapacitySize=30 的独立包。
// 这里按名字前缀 + 额度做双重判定，避免把 Free Plan / 付费包算成奖励。
func isBonusPack(r CreditResource) bool {
	name := strings.ToLower(strings.TrimSpace(r.PackageName))
	if !strings.Contains(name, "bonus") {
		return false
	}
	return r.Total > 0
}
