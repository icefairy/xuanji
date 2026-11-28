package codebuddy

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/icefairy/xuanji/internal/store"
)

// 背景（2026-10-26 生产实测）：
//
//	上一版修复把凭证失效的 next_checkin_at 设为「次日窗口起点 05:00」，
//	但 PickTarget 会把「早于当前窗口起点」的目标视为「昨天遗留」而清零，
//	于是次日 05:00 到达后变成「窗口内 30 秒一次的满速重试」：
//	09:00-18:00 每个整点固定 480 次 = 30 秒一次，全天 4769 条告警
//	（比修复前的 1360 条更严重）。
//
// 期望：凭证失效后，当天不再重试；失败已发生就必须等到下一个自然日。

// TestSchedulerCredentialFailureDoesNotRetrySameDay 验证 401 失败后，
// 同一天内继续心跳也不会再打上游。
func TestSchedulerCredentialFailureDoesNotRetrySameDay(t *testing.T) {
	var calls int
	c, _ := newMockUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
		calls++
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte("<html><head><title>401 Authorization Required</title></head></html>"))
	})
	loc := shanghai(t)

	fs := &fakeStore{accounts: []*store.VendorAccount{{
		ID: 9, Name: "401账号", AccessToken: "at", Enabled: true, AutoCheckin: true,
	}}}
	s := NewScheduler(c, fs, "codebuddy", "Asia/Shanghai", nil)

	// 第一次：窗口内 09:00，立即重试（无既有计划 → PickTarget 抽到窗口内时刻）
	first := time.Date(2026, 10, 26, 9, 0, 0, 0, loc)
	s.SetClock(func() time.Time { return first }, func(int) int { return 0 })
	if err := s.Tick(context.Background(), first); err != nil {
		t.Fatalf("tick: %v", err)
	}
	if calls != 1 {
		t.Fatalf("首次应调用上游 1 次, got %d", calls)
	}

	// 模拟后续心跳：每 30 秒一次，持续到当天 18:00
	for ts := first.Add(30 * time.Second); ts.Hour() < 18; ts = ts.Add(30 * time.Second) {
		now := ts
		s.SetClock(func() time.Time { return now }, func(int) int { return 0 })
		if err := s.Tick(context.Background(), now); err != nil {
			t.Fatalf("tick: %v", err)
		}
	}
	if calls != 1 {
		t.Fatalf("凭证失效后当天不应再打上游；失败 1 次后又被重试了 %d 次（生产实测每 30 秒一次，全天 4769 条）", calls-1)
	}
}

// TestSchedulerCredentialFailureRetriesNextDay 验证次日窗口会重新尝试，
// 保证人工更新 token 后能自动恢复。
func TestSchedulerCredentialFailureRetriesNextDay(t *testing.T) {
	var calls int
	c, _ := newMockUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
		calls++
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte("401"))
	})
	loc := shanghai(t)
	fs := &fakeStore{accounts: []*store.VendorAccount{{
		ID: 9, Name: "401账号", AccessToken: "at", Enabled: true, AutoCheckin: true,
	}}}
	s := NewScheduler(c, fs, "codebuddy", "Asia/Shanghai", nil)

	first := time.Date(2026, 10, 26, 9, 0, 0, 0, loc)
	s.SetClock(func() time.Time { return first }, func(int) int { return 0 })
	if err := s.Tick(context.Background(), first); err != nil {
		t.Fatalf("tick: %v", err)
	}
	if calls != 1 {
		t.Fatalf("首次应调用 1 次, got %d", calls)
	}

	// 次日窗口开始后应再次尝试
	next := time.Date(2026, 10, 27, 5, 0, 1, 0, loc)
	s.SetClock(func() time.Time { return next }, func(int) int { return 0 })
	if err := s.Tick(context.Background(), next); err != nil {
		t.Fatalf("tick: %v", err)
	}
	if calls != 2 {
		t.Fatalf("次日窗口应重试一次, 累计调用 got %d want 2（否则人工换 token 后永远不恢复）", calls)
	}
}

// TestSchedulerCredentialBlockedSelfHeals 验证「修复前遗留的次日计划」不会卡死：
// 到了该计划日期的窗口内，会正常重试一次；失败后又被推到再下一天。
//
// 场景：库中已有 next_checkin_at = 明天 05:00（旧版本写入）。到今天 05:00 时
// 该值早于窗口起点，PickTarget 会把它当「昨天遗留」清零并抽窗口内时刻，
// 保证不会因为遗留值而永远不恢复。
func TestSchedulerCredentialBlockedSelfHeals(t *testing.T) {
	var calls int
	c, _ := newMockUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
		calls++
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte("401"))
	})
	loc := shanghai(t)

	// 库中已是被旧逻辑写入的"次日 05:00"，现在正好是那一天 05:00:30
	nextAt := time.Date(2026, 10, 27, 5, 0, 0, 0, loc)
	fs := &fakeStore{accounts: []*store.VendorAccount{{
		ID: 9, Name: "401账号", AccessToken: "at", Enabled: true, AutoCheckin: true,
		NextCheckinAt: nextAt.UnixMilli(), LastCheckinDate: "2026-10-23",
	}}}
	s := NewScheduler(c, fs, "codebuddy", "Asia/Shanghai", nil)

	now := nextAt.Add(30 * time.Second)
	s.SetClock(func() time.Time { return now }, func(int) int { return 0 })
	if err := s.Tick(context.Background(), now); err != nil {
		t.Fatalf("tick: %v", err)
	}
	if calls != 1 {
		t.Fatalf("遗留计划到点后应重试一次（否则永久卡死）, got %d", calls)
	}

	// 失败后写入的计划必须晚于当天窗口终点（即推到下一天）
	u, ok := fs.lastUpdate()
	if !ok {
		t.Fatal("失败后应保存重试计划")
	}
	_, end := WindowBounds(now, loc)
	if !time.UnixMilli(u.NextAt).After(end) {
		t.Fatalf("401 后应推到次日窗口, nextAt=%v end=%v",
			time.UnixMilli(u.NextAt), end)
	}

	// 当天剩余时间应静默
	for cur := now.Add(30 * time.Second); cur.Before(time.Date(2026, 10, 27, 18, 0, 0, 0, loc)); cur = cur.Add(30 * time.Second) {
		fs.accounts[0].NextCheckinAt = u.NextAt
		c1 := cur
		s.SetClock(func() time.Time { return c1 }, func(int) int { return 0 })
		if err := s.Tick(context.Background(), c1); err != nil {
			t.Fatalf("tick: %v", err)
		}
	}
	if calls != 1 {
		t.Fatalf("第二次失败后当天不应再重试, 累计调用 got %d want 1", calls)
	}
}

