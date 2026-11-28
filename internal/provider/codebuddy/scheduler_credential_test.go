package codebuddy

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/icefairy/xuanji/internal/store"
)

// 背景（2026-10-24/25 生产实测）：
//
//	4 个账号的 access_token 在上游整体失效（chat / checkin 所有接口均返回
//	openresty 的 401 HTML），连续 42 小时零恢复、无任何刷新日志。
//	调度器把 401 当成普通瞬时失败，每 5~6 分钟重试一次，两天累计 1360 次
//	401 告警（占全天 WARN 的 66%），把真正需要关注的日志完全淹没。
//
// 期望：凭证类错误（401/403）不按 5 分钟粒度重试——它不可能通过重试自愈，
// 只会持续刷屏；改为退避到次日签到窗口再试。

// TestSchedulerDoesNotRetryFastOnUnauthorized 验证 401 走长时间退避，
// 而不是 5 分钟一次的高频重试。
func TestSchedulerDoesNotRetryFastOnUnauthorized(t *testing.T) {
	c, _ := newMockUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte("<html><head><title>401 Authorization Required</title></head></html>"))
	})
	loc := shanghai(t)
	now := time.Date(2026, 10, 25, 10, 0, 0, 0, loc) // 窗口后 → 立即尝试

	fs := &fakeStore{accounts: []*store.VendorAccount{{
		ID: 9, Name: "401账号", AccessToken: "at", Enabled: true, AutoCheckin: true,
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
	fastMax := now.Add(retryDelay + retryJitterMax).UnixMilli()
	if u.NextAt <= fastMax {
		t.Fatalf("401 属凭证失效，不应 5 分钟重试；nextAt=%d 仍在快速重试区间(<=%d) 内，"+
			"生产实测导致每天 600+ 条重复告警", u.NextAt, fastMax)
	}
	// 退避后仍应在次日签到窗口前被重新安排，避免永久放弃。
	if u.NextAt-now.UnixMilli() > int64(24*time.Hour) {
		t.Fatalf("退避过长，会漏掉次日签到；nextAt=%d", u.NextAt)
	}
}

// TestSchedulerRetriesFastOnTransientFailure 反向保护：非凭证类失败
// （如上游 5xx / 限流）必须仍然 5 分钟快速重试，不能被退避逻辑连带改掉。
func TestSchedulerRetriesFastOnTransientFailure(t *testing.T) {
	c, _ := newMockUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = fmt.Fprint(w, `{"code":500,"msg":"internal error"}`)
	})
	loc := shanghai(t)
	now := time.Date(2026, 10, 25, 10, 0, 0, 0, loc)

	fs := &fakeStore{accounts: []*store.VendorAccount{{
		ID: 10, Name: "E", AccessToken: "at", Enabled: true, AutoCheckin: true,
	}}}
	s := NewScheduler(c, fs, "codebuddy", "Asia/Shanghai", nil)
	s.SetClock(func() time.Time { return now }, func(n int) int { return 0 })

	if err := s.Tick(context.Background(), now); err != nil {
		t.Fatalf("tick: %v", err)
	}
	u, _ := fs.lastUpdate()
	wantMin := now.UnixMilli() + retryDelay.Milliseconds()
	wantMax := wantMin + retryJitterMax.Milliseconds()
	if u.NextAt < wantMin || u.NextAt > wantMax {
		t.Fatalf("瞬时失败应保持 5 分钟快速重试, want %d~%d, got %d", wantMin, wantMax, u.NextAt)
	}
}
