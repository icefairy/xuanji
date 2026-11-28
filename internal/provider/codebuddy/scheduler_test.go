package codebuddy

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/icefairy/xuanji/internal/store"
)

// fakeStore 是内存版账号存储，供调度器测试使用。
type fakeStore struct {
	mu       sync.Mutex
	accounts []*store.VendorAccount
	// config 模拟 config 表（全局签到总闸等）
	config map[string]string
	// checkinUpdates 记录每次签到状态写入 (id, lastDate, nextAt)
	checkinUpdates []checkinUpdate
}

type checkinUpdate struct {
	ID       int64
	LastDate string
	NextAt   int64
}

func (f *fakeStore) ListVendorAccounts(vendor string) ([]*store.VendorAccount, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]*store.VendorAccount, 0, len(f.accounts))
	for _, a := range f.accounts {
		cp := *a
		out = append(out, &cp)
	}
	return out, nil
}

func (f *fakeStore) UpdateVendorAccountCheckin(id int64, lastDate string, nextAt int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.checkinUpdates = append(f.checkinUpdates, checkinUpdate{ID: id, LastDate: lastDate, NextAt: nextAt})
	for _, a := range f.accounts {
		if a.ID == id {
			if lastDate != "" {
				a.LastCheckinDate = lastDate
			}
			a.NextCheckinAt = nextAt
		}
	}
	return nil
}

// GetConfig 实现 AccountStore 的配置读取（返回空串=未设置，即全局签到默认开启）。
func (f *fakeStore) GetConfig(key string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.config == nil {
		return "", nil
	}
	return f.config[key], nil
}

// lastUpdate 返回最近一次签到状态写入。
func (f *fakeStore) lastUpdate() (checkinUpdate, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.checkinUpdates) == 0 {
		return checkinUpdate{}, false
	}
	return f.checkinUpdates[len(f.checkinUpdates)-1], true
}

// shanghai 返回签到时区（测试固定用 Asia/Shanghai）。
func shanghai(t *testing.T) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatalf("load Asia/Shanghai: %v", err)
	}
	return loc
}

// mockCheckinUpstream 造一个「像真的」签到上游：按路径分别返回签到状态与签到结果，
// 并只统计 daily-checkin 的调用次数（签到状态确认查询不计入）。
//
// 之所以需要它：调度器在签到接口返回成功后会再查一次签到状态确认当日确实已签
// （见 Scheduler.confirmCheckedIn），因此一次成功签到 = 2 个请求。
// 若 mock 对两个路径返回同一个空 data，状态确认会失败并被判为「需重试」。
func mockCheckinUpstream(t *testing.T) (*Client, *int32) {
	t.Helper()
	var dailyCalls int32
	c, _ := newMockUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/daily-checkin"):
			atomic.AddInt32(&dailyCalls, 1)
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "msg": "签到成功"})
		case strings.HasSuffix(r.URL.Path, "/checkin-activity-status"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "data": map[string]any{"today_checked_in": true, "active": true},
			})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0})
		}
	})
	return c, &dailyCalls
}

// TestSchedulerSkipsAlreadyCheckedIn 验证今日已签到的账号不再重复签。
func TestSchedulerSkipsAlreadyCheckedIn(t *testing.T) {
	var calls int
	c, _ := newMockUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0})
	})
	loc := shanghai(t)
	now := time.Date(2026, 9, 16, 10, 0, 0, 0, loc) // 窗口后
	day := TodayKey(now, loc)

	fs := &fakeStore{accounts: []*store.VendorAccount{{
		ID: 1, Name: "A", AccessToken: "at", Enabled: true, AutoCheckin: true, LastCheckinDate: day,
	}}}
	s := NewScheduler(c, fs, "codebuddy", "Asia/Shanghai", nil)
	s.SetClock(func() time.Time { return now }, func(n int) int { return 0 })

	if err := s.Tick(context.Background(), now); err != nil {
		t.Fatalf("tick: %v", err)
	}
	if calls != 0 {
		t.Fatalf("今日已签到不应发起请求, 实际 %d 次", calls)
	}
}

// TestSchedulerImmediateCatchUpAfterWindow 验证服务在窗口后才启动时立即补签（不漏签）。
func TestSchedulerImmediateCatchUpAfterWindow(t *testing.T) {
	c, dailyCalls := mockCheckinUpstream(t)
	loc := shanghai(t)
	now := time.Date(2026, 9, 16, 10, 30, 0, 0, loc) // 09:00 窗口已过
	day := TodayKey(now, loc)

	fs := &fakeStore{accounts: []*store.VendorAccount{{
		ID: 7, Name: "补签号", AccessToken: "at", Enabled: true, AutoCheckin: true,
	}}}
	s := NewScheduler(c, fs, "codebuddy", "Asia/Shanghai", nil)
	s.SetClock(func() time.Time { return now }, func(n int) int { return 0 })

	if err := s.Tick(context.Background(), now); err != nil {
		t.Fatalf("tick: %v", err)
	}
	if got := atomic.LoadInt32(dailyCalls); got != 1 {
		t.Fatalf("窗口过后应立即补签, 实际 %d 次签到请求", got)
	}
	if u, ok := fs.lastUpdate(); !ok || u.LastDate != day {
		t.Fatalf("应记录今日已签到(%s), got %+v", day, u)
	}
}

// TestSchedulerSchedulesWithinWindowWithoutSigning 验证窗口内未到点只安排不签到。
func TestSchedulerSchedulesWithinWindowWithoutSigning(t *testing.T) {
	var calls int
	c, _ := newMockUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0})
	})
	loc := shanghai(t)
	now := time.Date(2026, 9, 16, 6, 0, 0, 0, loc) // 窗口内

	fs := &fakeStore{accounts: []*store.VendorAccount{{
		ID: 2, Name: "B", AccessToken: "at", Enabled: true, AutoCheckin: true,
	}}}
	s := NewScheduler(c, fs, "codebuddy", "Asia/Shanghai", nil)
	// 随机到窗口靠后位置（"分钟" 取 200 → 但上限 180 分钟，这里用固定函数返回 100 分钟）
	s.SetClock(func() time.Time { return now }, func(n int) int {
		if n > 100 {
			return 100
		}
		return 0
	})

	if err := s.Tick(context.Background(), now); err != nil {
		t.Fatalf("tick: %v", err)
	}
	if calls != 0 {
		t.Fatalf("未到目标时间不应签到, 实际 %d 次", calls)
	}
	u, ok := fs.lastUpdate()
	if !ok {
		t.Fatal("应保存目标签到时间")
	}
	if u.NextAt <= now.UnixMilli() {
		t.Fatalf("目标时间应在未来, got %d (now=%d)", u.NextAt, now.UnixMilli())
	}
	// 目标必须落在今天的窗口内
	target := time.UnixMilli(u.NextAt)
	start, end := WindowBounds(now, loc)
	if target.Before(start) || !target.Before(end) {
		t.Fatalf("目标时间 %v 应落在窗口 [%v, %v) 内", target, start, end)
	}
}

// TestSchedulerReusesExistingTarget 验证已有计划被沿用（重启不重抽，避免抖动漂移）。
func TestSchedulerReusesExistingTarget(t *testing.T) {
	c, _ := newMockUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0})
	})
	loc := shanghai(t)
	now := time.Date(2026, 9, 16, 6, 0, 0, 0, loc)
	planned := time.Date(2026, 9, 16, 7, 30, 0, 0, loc)

	fs := &fakeStore{accounts: []*store.VendorAccount{{
		ID: 3, Name: "C", AccessToken: "at", Enabled: true, AutoCheckin: true,
		NextCheckinAt: planned.UnixMilli(),
	}}}
	s := NewScheduler(c, fs, "codebuddy", "Asia/Shanghai", nil)
	// 随机源若被调用会返回截然不同的时间；沿用原计划时不应被调用
	s.SetClock(func() time.Time { return now }, func(n int) int { return n - 1 })

	if err := s.Tick(context.Background(), now); err != nil {
		t.Fatalf("tick: %v", err)
	}
	if u, ok := fs.lastUpdate(); ok && u.NextAt != planned.UnixMilli() {
		t.Fatalf("应沿用原计划 %d, got %d", planned.UnixMilli(), u.NextAt)
	}
}

// TestSchedulerRetryOnFailure 验证签到失败后安排 5 分钟后重试，且不写「今日已签」。
func TestSchedulerRetryOnFailure(t *testing.T) {
	c, _ := newMockUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 10085, "msg": "请求不合法"})
	})
	loc := shanghai(t)
	now := time.Date(2026, 9, 16, 10, 0, 0, 0, loc) // 窗口后 → 立即尝试

	fs := &fakeStore{accounts: []*store.VendorAccount{{
		ID: 4, Name: "D", AccessToken: "at", Enabled: true, AutoCheckin: true,
	}}}
	s := NewScheduler(c, fs, "codebuddy", "Asia/Shanghai", nil)
	s.SetClock(func() time.Time { return now }, func(n int) int { return 0 })

	if err := s.Tick(context.Background(), now); err != nil {
		t.Fatalf("tick: %v", err)
	}
	u, ok := fs.lastUpdate()
	if !ok {
		t.Fatal("失败后应保存重试计划")
	}
	if u.LastDate != "" {
		t.Fatalf("失败不得写今日已签到, got %q", u.LastDate)
	}
	wantMin := now.UnixMilli() + retryDelay.Milliseconds()
	if u.NextAt < wantMin || u.NextAt > wantMin+retryJitterMax.Milliseconds() {
		t.Fatalf("重试时间应在 %d~%d, got %d", wantMin, wantMin+retryJitterMax.Milliseconds(), u.NextAt)
	}
}

// TestSchedulerTreatsAlreadyCheckedInAsSuccess 验证「今日已签到」按成功处理并记录日期。
func TestSchedulerTreatsAlreadyCheckedInAsSuccess(t *testing.T) {
	c, _ := newMockUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"code": codeAlreadyCheckedIn, "msg": "今日已签到"})
	})
	loc := shanghai(t)
	now := time.Date(2026, 9, 16, 10, 0, 0, 0, loc)
	day := TodayKey(now, loc)

	fs := &fakeStore{accounts: []*store.VendorAccount{{
		ID: 5, Name: "E", AccessToken: "at", Enabled: true, AutoCheckin: true,
	}}}
	s := NewScheduler(c, fs, "codebuddy", "Asia/Shanghai", nil)
	s.SetClock(func() time.Time { return now }, func(n int) int { return 0 })

	if err := s.Tick(context.Background(), now); err != nil {
		t.Fatalf("tick: %v", err)
	}
	u, _ := fs.lastUpdate()
	if u.LastDate != day || u.NextAt != 0 {
		t.Fatalf("已签到应按成功记录日期并清空目标, got %+v", u)
	}
}

// TestSchedulerSkipsDisabledAccounts 验证禁用账号与关闭自动签到的账号被跳过。
func TestSchedulerSkipsDisabledAccounts(t *testing.T) {
	var calls int
	c, _ := newMockUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0})
	})
	loc := shanghai(t)
	now := time.Date(2026, 9, 16, 10, 0, 0, 0, loc)

	fs := &fakeStore{accounts: []*store.VendorAccount{
		{ID: 1, AccessToken: "at", Enabled: false, AutoCheckin: true}, // 账号禁用
		{ID: 2, AccessToken: "at", Enabled: true, AutoCheckin: false}, // 自动签到关闭
		{ID: 3, AccessToken: "", Enabled: true, AutoCheckin: true},    // 无令牌
	}}
	s := NewScheduler(c, fs, "codebuddy", "Asia/Shanghai", nil)
	s.SetClock(func() time.Time { return now }, func(n int) int { return 0 })

	if err := s.Tick(context.Background(), now); err != nil {
		t.Fatalf("tick: %v", err)
	}
	if calls != 0 {
		t.Fatalf("应跳过所有不合格账号, 实际 %d 次请求", calls)
	}
}

// TestPickTargetResetsStaleTarget 验证昨天遗留/过远的旧目标会被重抽。
func TestPickTargetResetsStaleTarget(t *testing.T) {
	loc := shanghai(t)
	now := time.Date(2026, 9, 16, 6, 0, 0, 0, loc)
	randFixed := func(n int) int { return 0 }

	// 昨天 10 点的目标 → 早于今天窗口起点，应重抽
	yesterday := time.Date(2026, 9, 15, 10, 0, 0, 0, loc)
	got := PickTarget(now, yesterday.UnixMilli(), loc, randFixed)
	start, end := WindowBounds(now, loc)
	if !got.Equal(start) && (got.Before(start) || !got.Before(end)) {
		t.Fatalf("昨天的旧目标应重抽到今日窗口内, got %v (窗口 %v~%v)", got, start, end)
	}

	// 今天窗口内的目标 → 沿用
	inWindow := time.Date(2026, 9, 16, 7, 15, 0, 0, loc)
	if got := PickTarget(now, inWindow.UnixMilli(), loc, randFixed); !got.Equal(inWindow) {
		t.Fatalf("窗口内目标应沿用, want %v got %v", inWindow, got)
	}

	// 过远的旧目标（远晚于重试范围）→ 重抽
	farFuture := now.Add(48 * time.Hour)
	if got := PickTarget(now, farFuture.UnixMilli(), loc, randFixed); got.Equal(farFuture) {
		t.Fatal("过远的旧目标应被重抽")
	}

	// 昨天的目标不应让账号今天就跳过（关键：不漏签）
	if got := PickTarget(now, yesterday.UnixMilli(), loc, randFixed); !got.After(now.Add(-time.Second)) {
		t.Fatalf("重抽目标不应早于当前时间, got %v", got)
	}
}

// TestPickTargetImmediateAfterWindow 验证窗口过后返回当前时间（立即补签语义）。
func TestPickTargetImmediateAfterWindow(t *testing.T) {
	loc := shanghai(t)
	now := time.Date(2026, 9, 16, 12, 0, 0, 0, loc)
	got := PickTarget(now, 0, loc, func(n int) int { return 0 })
	if !got.Equal(now) {
		t.Fatalf("窗口过后应返回当前时间以立即补签, got %v", got)
	}
}

// TestRandomBetweenRange 验证随机时间落在 [from, to) 且带秒级抖动。
func TestRandomBetweenRange(t *testing.T) {
	loc := shanghai(t)
	from := time.Date(2026, 9, 16, 5, 0, 0, 0, loc)
	to := time.Date(2026, 9, 16, 9, 0, 0, 0, loc)

	// 覆盖多种随机组合，全部必须落在窗口内
	for _, mins := range []int{0, 30, 120, 239} {
		for _, secs := range []int{0, 17, 59} {
			got := RandomBetween(from, to, func(n int) int {
				if n == 60 {
					return secs
				}
				return mins
			})
			if got.Before(from) || !got.Before(to) {
				t.Fatalf("随机时间 %v 越界（from=%v to=%v, mins=%d secs=%d）", got, from, to, mins, secs)
			}
		}
	}

	// 不足一分钟的范围也应工作（只随机秒）
	narrow := RandomBetween(from, from.Add(30*time.Second), func(n int) int { return 0 })
	if narrow.Before(from) {
		t.Fatalf("极窄范围不应越界, got %v", narrow)
	}
}

// TestTodayKeyUsesTimezone 验证自然日按签到时区计算（不跟服务器本地时区）。
func TestTodayKeyUsesTimezone(t *testing.T) {
	loc := shanghai(t)
	// UTC 2026-09-15 17:30 = 北京时间 2026-09-16 01:30
	utcTime := time.Date(2026, 9, 15, 17, 30, 0, 0, time.UTC)
	if got := TodayKey(utcTime, loc); got != "2026-09-16" {
		t.Fatalf("应按 Asia/Shanghai 计算自然日, got %q", got)
	}
	if got := TodayKey(utcTime, time.UTC); got != "2026-09-15" {
		t.Fatalf("UTC 下应为 09-15, got %q", got)
	}
}

// TestSchedulerStartStopIsIdempotent 验证调度器可安全启动与停止。
func TestSchedulerStartStopIsIdempotent(t *testing.T) {
	c, _ := mockCheckinUpstream(t)
	fs := &fakeStore{}
	s := NewScheduler(c, fs, "codebuddy", "Asia/Shanghai", nil)
	s.SetInterval(10 * time.Millisecond)

	ctx, cancel := context.WithCancel(context.Background())
	s.Start(ctx)
	time.Sleep(30 * time.Millisecond)
	s.Stop() // 显式停止
	s.Stop() // 重复停止不应 panic

	// ctx 取消路径
	s2 := NewScheduler(c, fs, "codebuddy", "Asia/Shanghai", nil)
	s2.SetInterval(10 * time.Millisecond)
	s2.Start(ctx)
	cancel()
	s2.Stop()
}

// TestSchedulerHandlesStoreError 验证存储报错时 Tick 返回错误而非 panic。
func TestSchedulerHandlesStoreError(t *testing.T) {
	c, _ := newMockUpstream(t, func(w http.ResponseWriter, r *http.Request) {})
	s := NewScheduler(c, errStore{}, "codebuddy", "Asia/Shanghai", nil)
	if err := s.Tick(context.Background(), time.Now()); err == nil {
		t.Fatal("存储报错时 Tick 应返回错误")
	}
}

type errStore struct{}

func (errStore) ListVendorAccounts(string) ([]*store.VendorAccount, error) {
	return nil, context.DeadlineExceeded
}
func (errStore) UpdateVendorAccountCheckin(int64, string, int64) error { return nil }
func (errStore) GetConfig(string) (string, error)                      { return "", nil }

// TestSchedulerBuildsDailyBaselineAtMidnight 验证「今日消耗」的基线在当天 0 点后
// 就已建立，而不是等到 05:00-09:00 签到成功那一刻。
//
// 签到窗口在早上，若基线只在签到后写，则 00:00-签到 之间的消耗会被计到「今日」之外
// （前一天的数字里），用户看到的就不是「从当天 00:00 起算」。
func TestSchedulerBuildsDailyBaselineAtMidnight(t *testing.T) {
	st := newTestStore(t)
	id := addAccount(t, st, "基线号", "at-1", 0, 0)

	var creditCalls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/get-user-resource") {
			atomic.AddInt32(&creditCalls, 1)
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{
				"Response": map[string]any{"Data": map[string]any{"Accounts": []map[string]any{
					{"PackageCode": "p1", "PackageName": "体验包",
						"CycleCapacityRemainPrecise": 6000, "CycleCapacitySizePrecise": 10000},
				}},
				}}})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0})
	}))
	defer srv.Close()

	pool := NewPool(st, NewClient(srv.URL, 5*time.Second), "codebuddy", nil)
	// *store.Store 本身满足 AccountStore，直接用真库驱动（fakeStore 不带积分快照能力）。
	s := NewScheduler(pool.Client(), st, "codebuddy", "Asia/Shanghai", nil, pool)

	loc := shanghai(t)
	now := time.Date(2026, 9, 28, 0, 5, 0, 0, loc) // 刚过 0 点，签到窗口还没开
	// 两个时钟都要注入：Scheduler 用它算 day/签到目标，而 Pool.EnsureDailyBaseline
	// 自己读 **Pool 的** nowFunc 取 day。只设 Scheduler 时钟时，基线会按真实「今天」建档，
	// 与本测试期望的 2026-09-28 不一致 → 断言失败。
	// （该测试因此只在编写当天通过，是典型的时间炸弹：2026-09-28 之后每天必红。）
	s.SetClock(func() time.Time { return now }, func(n int) int { return 0 })
	pool.SetClock(func() time.Time { return now })
	if err := s.Tick(context.Background(), now); err != nil {
		t.Fatalf("tick: %v", err)
	}

	day := TodayKey(now, loc)
	base, found, _ := st.GetVendorCreditSnapshot(id, day)
	if !found {
		t.Fatal("0 点后首个 tick 应建立当日基线（否则今日消耗只能从签到时刻起算）")
	}
	if base != 4000 {
		t.Fatalf("基线应为当时的累计已用 4000, got %d", base)
	}

	// 基线已存在：后续 tick 不再重复打上游积分接口
	calls := atomic.LoadInt32(&creditCalls)
	if err := s.Tick(context.Background(), now.Add(30*time.Second)); err != nil {
		t.Fatalf("tick 2: %v", err)
	}
	if got := atomic.LoadInt32(&creditCalls); got != calls {
		t.Fatalf("当日基线已存在时不应重复请求积分接口: %d -> %d", calls, got)
	}
}

// TestSchedulerUsesFullVendorPath 验证签到请求打到正确的网关端点（防回归）。
func TestSchedulerUsesFullVendorPath(t *testing.T) {
	var paths []string
	c, _ := newMockUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0})
	})
	loc := shanghai(t)
	now := time.Date(2026, 9, 16, 10, 0, 0, 0, loc)
	fs := &fakeStore{accounts: []*store.VendorAccount{{ID: 1, AccessToken: "at", Enabled: true, AutoCheckin: true}}}
	s := NewScheduler(c, fs, "codebuddy", "Asia/Shanghai", nil)
	s.SetClock(func() time.Time { return now }, func(n int) int { return 0 })
	_ = s.Tick(context.Background(), now)

	// 应包含签到请求；可能附带一次签到状态确认（confirmCheckedIn）
	foundDaily := false
	for _, p := range paths {
		if !strings.HasPrefix(p, "/v2/billing/meter/") {
			t.Fatalf("签到请求路径前缀错误（应为 /v2/billing/meter/）: %v", paths)
		}
		if strings.HasSuffix(p, "/daily-checkin") {
			foundDaily = true
		}
	}
	if !foundDaily {
		t.Fatalf("签到应打到 /v2/billing/meter/daily-checkin, got %v", paths)
	}
}

// TestSchedulerGlobalSwitchOff 验证全局总闸关闭时整个调度不动作。
// 这是「临时停掉全部签到而不动账号配置」的开关（Node 版 store.autoCheckinEnabled）。
func TestSchedulerGlobalSwitchOff(t *testing.T) {
	c, dailyCalls := mockCheckinUpstream(t)
	loc := shanghai(t)
	now := time.Date(2026, 9, 16, 10, 30, 0, 0, loc)

	fs := &fakeStore{
		accounts: []*store.VendorAccount{{
			ID: 1, Name: "A", AccessToken: "at", Enabled: true, AutoCheckin: true,
		}},
		config: map[string]string{AutoCheckinConfigKey: "false"},
	}
	s := NewScheduler(c, fs, "codebuddy", "Asia/Shanghai", nil)
	s.SetClock(func() time.Time { return now }, func(n int) int { return 0 })

	if err := s.Tick(context.Background(), now); err != nil {
		t.Fatalf("tick: %v", err)
	}
	if got := atomic.LoadInt32(dailyCalls); got != 0 {
		t.Fatalf("全局开关关闭时不应签到, 实际 %d 次", got)
	}
	if len(fs.checkinUpdates) != 0 {
		t.Fatalf("全局开关关闭时不应改写签到状态, got %+v", fs.checkinUpdates)
	}
}

// TestSchedulerRetriesWhenStatusNotConfirmed 验证「签到接口返回成功但状态未确认」按失败重试。
//
// 这是防漏签的关键：上游可能返回 code=0 但实际未计入（活动规则变更等）。
// 只看返回码会漏签一整天且不再重试。
func TestSchedulerRetriesWhenStatusNotConfirmed(t *testing.T) {
	var statusCalls int32
	c, _ := newMockUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/checkin-activity-status") {
			atomic.AddInt32(&statusCalls, 1)
			// 状态明确为「今日未签到」→ 应判为未确认，稍后重试
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "data": map[string]any{"today_checked_in": false},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "msg": "签到成功"})
	})
	loc := shanghai(t)
	now := time.Date(2026, 9, 16, 10, 30, 0, 0, loc)
	day := TodayKey(now, loc)

	fs := &fakeStore{accounts: []*store.VendorAccount{{
		ID: 9, Name: "待确认号", AccessToken: "at", Enabled: true, AutoCheckin: true,
	}}}
	s := NewScheduler(c, fs, "codebuddy", "Asia/Shanghai", nil)
	s.SetClock(func() time.Time { return now }, func(n int) int { return 0 })
	if err := s.Tick(context.Background(), now); err != nil {
		t.Fatalf("tick: %v", err)
	}

	if atomic.LoadInt32(&statusCalls) == 0 {
		t.Fatal("应查询签到状态做确认")
	}
	u, ok := fs.lastUpdate()
	if !ok {
		t.Fatal("应写入重试计划")
	}
	if u.LastDate == day {
		t.Fatalf("状态未确认不应记录为今日已签, got %+v", u)
	}
	if u.NextAt <= now.UnixMilli() {
		t.Fatalf("应安排未来重试, got nextAt=%d now=%d", u.NextAt, now.UnixMilli())
	}
}

// TestSchedulerTrustsCheckinWhenStatusQueryFails 验证状态查询失败时信任签到成功返回（不空转重试）。
func TestSchedulerTrustsCheckinWhenStatusQueryFails(t *testing.T) {
	c, _ := newMockUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/checkin-activity-status") {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"code":500,"msg":"boom"}`))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "msg": "签到成功"})
	})
	loc := shanghai(t)
	now := time.Date(2026, 9, 16, 10, 30, 0, 0, loc)
	day := TodayKey(now, loc)

	fs := &fakeStore{accounts: []*store.VendorAccount{{
		ID: 10, Name: "查询失败号", AccessToken: "at", Enabled: true, AutoCheckin: true,
	}}}
	s := NewScheduler(c, fs, "codebuddy", "Asia/Shanghai", nil)
	s.SetClock(func() time.Time { return now }, func(n int) int { return 0 })
	if err := s.Tick(context.Background(), now); err != nil {
		t.Fatalf("tick: %v", err)
	}

	u, _ := fs.lastUpdate()
	if u.LastDate != day || u.NextAt != 0 {
		t.Fatalf("状态查询失败时应信任签到成功并记为已签, got %+v", u)
	}
}
