package store

import (
	"path/filepath"
	"testing"
	"time"
)

// newTestStore 建立临时库并返回 Store（测试结束自动清理）。
func newTestStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// TestVendorAccountCRUD 覆盖账号建/查/改/删与默认值。
func TestVendorAccountCRUD(t *testing.T) {
	s := newTestStore(t)

	id, err := s.CreateVendorAccount(&VendorAccount{
		Vendor:       "codebuddy",
		Name:         "绿树",
		UID:          "u-123",
		Nickname:     "lxr",
		Email:        "lxr@example.com",
		AccessToken:  "at-1",
		RefreshToken: "rt-1",
		Domain:       "copilot.tencent.com",
		ExpiresAt:    1000,
		Source:       "import",
		Enabled:      true,
		AutoCheckin:  true,
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if id <= 0 {
		t.Fatalf("expected positive id, got %d", id)
	}

	got, err := s.GetVendorAccount(id)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Name != "绿树" || got.Vendor != "codebuddy" || got.AccessToken != "at-1" {
		t.Fatalf("unexpected account: %+v", got)
	}
	if !got.Enabled || !got.AutoCheckin {
		t.Fatalf("enabled/auto_checkin 应为 true: %+v", got)
	}
	// 未查询过积分 → 未知哨兵值，且不得被判为耗尽
	if got.UsageLeft != VendorCreditUnknown {
		t.Fatalf("未查询积分应为未知(%d), got %d", VendorCreditUnknown, got.UsageLeft)
	}
	if got.IsCreditExhausted() {
		t.Fatal("未知积分不得判为耗尽（否则新账号会被永久跳过）")
	}

	// 更新
	got.Name = "绿树2"
	got.Note = "主力账号"
	if err := s.UpdateVendorAccount(got); err != nil {
		t.Fatalf("update: %v", err)
	}
	got2, _ := s.GetVendorAccount(id)
	if got2.Name != "绿树2" || got2.Note != "主力账号" {
		t.Fatalf("update 未生效: %+v", got2)
	}

	// 空 refresh_token 不覆盖已有值
	got2.RefreshToken = ""
	got2.Name = "绿树3"
	if err := s.UpdateVendorAccount(got2); err != nil {
		t.Fatalf("update with empty rt: %v", err)
	}
	got3, _ := s.GetVendorAccount(id)
	if got3.RefreshToken != "rt-1" {
		t.Fatalf("空 refresh_token 不应覆盖已有值, got %q", got3.RefreshToken)
	}

	// 删除
	if err := s.DeleteVendorAccount(id); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := s.GetVendorAccount(id); err == nil {
		t.Fatal("删除后不应还能查到")
	}
}

// TestVendorAccountListByVendor 验证按厂商过滤与排序。
func TestVendorAccountListByVendor(t *testing.T) {
	s := newTestStore(t)
	for _, v := range []string{"codebuddy", "codebuddy", "other"} {
		if _, err := s.CreateVendorAccount(&VendorAccount{Vendor: v, Name: v, Enabled: true, AutoCheckin: true}); err != nil {
			t.Fatalf("create: %v", err)
		}
	}

	cb, err := s.ListVendorAccounts("codebuddy")
	if err != nil {
		t.Fatalf("list codebuddy: %v", err)
	}
	if len(cb) != 2 {
		t.Fatalf("expected 2 codebuddy accounts, got %d", len(cb))
	}

	all, err := s.ListVendorAccounts("")
	if err != nil {
		t.Fatalf("list all: %v", err)
	}
	if len(all) != 3 {
		t.Fatalf("expected 3 accounts, got %d", len(all))
	}
}

// TestVendorAccountFindByUID 验证导入去重用的按 (vendor, uid) 查找。
func TestVendorAccountFindByUID(t *testing.T) {
	s := newTestStore(t)
	id, _ := s.CreateVendorAccount(&VendorAccount{Vendor: "codebuddy", UID: "u-abc", Enabled: true, AutoCheckin: true})

	found, err := s.FindVendorAccount("codebuddy", "u-abc")
	if err != nil {
		t.Fatalf("find: %v", err)
	}
	if found == nil || found.ID != id {
		t.Fatalf("应找到 id=%d, got %+v", id, found)
	}

	// 不存在的 uid → (nil, nil)，不能报错（导入流程据此判定新增）
	missing, err := s.FindVendorAccount("codebuddy", "nope")
	if err != nil {
		t.Fatalf("find missing 不应报错: %v", err)
	}
	if missing != nil {
		t.Fatalf("不存在的 uid 应返回 nil, got %+v", missing)
	}

	// 同 uid 不同厂商互不干扰
	other, _ := s.FindVendorAccount("cline", "u-abc")
	if other != nil {
		t.Fatal("不同厂商的同名 uid 不应命中")
	}
}

// TestVendorAccountTokenUpdate 验证令牌刷新热路径（只更新登录态字段）。
func TestVendorAccountTokenUpdate(t *testing.T) {
	s := newTestStore(t)
	id, _ := s.CreateVendorAccount(&VendorAccount{
		Vendor: "codebuddy", Name: "A", AccessToken: "old", RefreshToken: "rt", ExpiresAt: 100, Enabled: true, AutoCheckin: true,
	})

	// 不带新 refresh_token（厂商续期常不回新的）→ 保留原值
	if err := s.UpdateVendorAccountToken(id, "new-at", "", 2000, 3000, 1500); err != nil {
		t.Fatalf("update token: %v", err)
	}
	a, _ := s.GetVendorAccount(id)
	if a.AccessToken != "new-at" || a.RefreshToken != "rt" {
		t.Fatalf("access_token 应更新、refresh_token 应保留: %+v", a)
	}
	if a.ExpiresAt != 2000 || a.LastRefreshAt != 1500 {
		t.Fatalf("过期时间/刷新时间未更新: %+v", a)
	}

	// 带新 refresh_token → 一并更新
	if err := s.UpdateVendorAccountToken(id, "at2", "rt2", 4000, 5000, 3500); err != nil {
		t.Fatalf("update token 2: %v", err)
	}
	a2, _ := s.GetVendorAccount(id)
	if a2.RefreshToken != "rt2" {
		t.Fatalf("refresh_token 应更新, got %q", a2.RefreshToken)
	}
}

// TestVendorAccountCheckinState 验证签到状态持久化（服务重启后不重复签、不漏签）。
func TestVendorAccountCheckinState(t *testing.T) {
	s := newTestStore(t)
	id, _ := s.CreateVendorAccount(&VendorAccount{Vendor: "codebuddy", Enabled: true, AutoCheckin: true})

	got, _ := s.GetVendorAccount(id)
	if got.LastCheckinDate != "" || got.NextCheckinAt != 0 {
		t.Fatalf("初始签到状态应为空: %+v", got)
	}

	if err := s.UpdateVendorAccountCheckin(id, "2026-09-16", 1789519721812); err != nil {
		t.Fatalf("update checkin: %v", err)
	}
	got2, _ := s.GetVendorAccount(id)
	if got2.LastCheckinDate != "2026-09-16" || got2.NextCheckinAt != 1789519721812 {
		t.Fatalf("签到状态未持久化: %+v", got2)
	}
}

// TestVendorAccountMarkUsed 验证选号统计自增。
func TestVendorAccountMarkUsed(t *testing.T) {
	s := newTestStore(t)
	id, _ := s.CreateVendorAccount(&VendorAccount{Vendor: "codebuddy", Enabled: true, AutoCheckin: true})

	for i := 0; i < 3; i++ {
		if err := s.MarkVendorAccountUsed(id, int64(1000+i), "2026-09-16"); err != nil {
			t.Fatalf("mark used: %v", err)
		}
	}
	a, _ := s.GetVendorAccount(id)
	if a.UseCount != 3 {
		t.Fatalf("use_count 应为 3, got %d", a.UseCount)
	}
	if a.LastUsedAt != 1002 {
		t.Fatalf("last_used_at 应为 1002, got %d", a.LastUsedAt)
	}
}

// TestVendorCreditExhaustion 验证积分耗尽的判定语义。
// 关键：只有「查得到总量且剩余<=0」才算耗尽；未知/总量 0 一律照常参与轮询。
func TestVendorCreditExhaustion(t *testing.T) {
	cases := []struct {
		name             string
		left, total      int64
		wantExhausted    bool
	}{
		{"未知积分不判耗尽", VendorCreditUnknown, 0, false},
		{"总量为0(空资源包)不判耗尽", 0, 0, false},
		{"有总量但余额为0 → 耗尽", 0, 1000, true},
		{"余额为负 → 耗尽", -5, 1000, true},
		{"余额充足 → 不耗尽", 100, 1000, false},
		{"总量未知但余额正 → 不耗尽", 50, 0, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			a := &VendorAccount{UsageLeft: c.left, UsageTotal: c.total}
			if got := a.IsCreditExhausted(); got != c.wantExhausted {
				t.Fatalf("IsCreditExhausted() = %v, want %v (left=%d total=%d)", got, c.wantExhausted, c.left, c.total)
			}
		})
	}
}

// TestVendorAccountNeedRefresh 验证「即将过期」窗口（长寿命令牌提前 24h 刷新）。
func TestVendorAccountNeedRefresh(t *testing.T) {
	const now int64 = 1_000_000_000_000
	const hourMs = int64(time.Hour / time.Millisecond)

	// 无过期时间 → 视为需要刷新
	if !(&VendorAccount{ExpiresAt: 0}).NeedRefresh(now) {
		t.Fatal("无 expiresAt 应视为需要刷新")
	}
	// 已过期 → 需要刷新
	if !(&VendorAccount{ExpiresAt: now - 1}).NeedRefresh(now) {
		t.Fatal("已过期应需要刷新")
	}
	// 剩余 30s（< 24h 提前量）→ 需要刷新
	if !(&VendorAccount{ExpiresAt: now + 30_000}).NeedRefresh(now) {
		t.Fatal("剩余 30s 应需要刷新")
	}
	// 剩余 23h（< 24h 提前量）→ 需要刷新
	if !(&VendorAccount{ExpiresAt: now + 23*hourMs}).NeedRefresh(now) {
		t.Fatal("剩余 23h 应需要刷新（提前 24h 窗口）")
	}
	// 剩余 25h（> 24h 提前量）→ 不需要
	if (&VendorAccount{ExpiresAt: now + 25*hourMs}).NeedRefresh(now) {
		t.Fatal("剩余 25h 不应需要刷新")
	}
}

// TestVendorAccountNeedRefreshShortLived 验证短寿命令牌（如 1 小时级）
// 不被 24h 窗口捕获，否则会退化成「每个请求都刷新」。
func TestVendorAccountNeedRefreshShortLived(t *testing.T) {
	const now int64 = 1_000_000_000_000
	const hourMs = int64(time.Hour / time.Millisecond)

	// 寿命 1 小时：剩余 50 分钟，远离 60s 窗口 → 不应刷新
	short := &VendorAccount{ExpiresAt: now + 50*60_000, LastRefreshAt: now - 10*60_000}
	if short.NeedRefresh(now) {
		t.Fatal("寿命 1 小时的令牌剩余 50 分钟不应刷新")
	}
	// 寿命 1 小时：剩余 30s → 应刷新
	shortSoon := &VendorAccount{ExpiresAt: now + 30_000, LastRefreshAt: now - 59*60_000}
	if !shortSoon.NeedRefresh(now) {
		t.Fatal("寿命 1 小时的令牌剩余 30s 应刷新")
	}
	// LastRefreshAt 缺失 → 无法推断寿命，按长寿命处理，走 24h 窗口
	unknown := &VendorAccount{ExpiresAt: now + 20*hourMs}
	if !unknown.NeedRefresh(now) {
		t.Fatal("寿命未知时剩余 20h 应按 24h 窗口刷新")
	}
	// 长寿命令牌（寿命 7 天）仍走 24h 窗口：剩余 20 小时 → 应刷新
	longLived := &VendorAccount{ExpiresAt: now + 20*hourMs, LastRefreshAt: now - 7*24*hourMs + 20*hourMs}
	if !longLived.NeedRefresh(now) {
		t.Fatal("寿命 7 天的令牌剩余 20h 应刷新")
	}
	// 长寿命令牌剩余 100 小时（> 24h）→ 不应刷新
	longFresh := &VendorAccount{ExpiresAt: now + 100*hourMs, LastRefreshAt: now - 7*24*hourMs + 100*hourMs}
	if longFresh.NeedRefresh(now) {
		t.Fatal("寿命 7 天的令牌剩余 100h 不应刷新")
	}
}

// TestVendorCreditCache 验证积分缓存读写与快照基线。
func TestVendorCreditCache(t *testing.T) {
	s := newTestStore(t)
	id, _ := s.CreateVendorAccount(&VendorAccount{Vendor: "codebuddy", Enabled: true, AutoCheckin: true})

	// 未查询过 → 未知哨兵
	left, total, _, _, _, err := s.GetVendorCredit(id)
	if err != nil {
		t.Fatalf("get credit: %v", err)
	}
	if left != VendorCreditUnknown || total != 0 {
		t.Fatalf("未查询应返回未知哨兵, got left=%d total=%d", left, total)
	}

	// 写入后可读
	if err := s.SetVendorCredit(id, 500, 1000, 500, 1789000000000, `[{"packageName":"体验包"}]`); err != nil {
		t.Fatalf("set credit: %v", err)
	}
	left, total, used, checkedAt, detail, err := s.GetVendorCredit(id)
	if err != nil {
		t.Fatalf("get credit 2: %v", err)
	}
	if left != 500 || total != 1000 || used != 500 || checkedAt != 1789000000000 {
		t.Fatalf("积分缓存不匹配: left=%d total=%d used=%d at=%d", left, total, used, checkedAt)
	}
	if detail == "[]" || detail == "" {
		t.Fatal("资源包明细应被保存")
	}

	// 账号列表应带出积分缓存
	list, _ := s.ListVendorAccounts("codebuddy")
	if len(list) != 1 || list[0].UsageLeft != 500 || list[0].UsageTotal != 1000 {
		t.Fatalf("列表未带出积分缓存: %+v", list)
	}

	// 快照：首次写入生效，二次写入不覆盖（保留 0 时基线语义）
	if err := s.SetVendorCreditSnapshot(id, "2026-09-16", 100, 900, 1000); err != nil {
		t.Fatalf("set snapshot: %v", err)
	}
	if err := s.SetVendorCreditSnapshot(id, "2026-09-16", 999, 1, 1000); err != nil {
		t.Fatalf("set snapshot 2: %v", err)
	}
	usedSnapshot, found, err := s.GetVendorCreditSnapshot(id, "2026-09-16")
	if err != nil || !found {
		t.Fatalf("读取快照失败: found=%v err=%v", found, err)
	}
	if usedSnapshot != 100 {
		t.Fatalf("快照不应被二次写入覆盖, got %d", usedSnapshot)
	}

	// 不存在的日期 → found=false
	_, found2, _ := s.GetVendorCreditSnapshot(id, "1999-01-01")
	if found2 {
		t.Fatal("不存在的日期快照应返回 found=false")
	}
}

// TestEnsureVendorCreditSnapshot 验证「今日消耗」的基线兜底：
// 当日尚无快照时，用首次观测到的累计值建档（今日从 0 起算），而不是把历史累计
// 当成今日消耗；已存在则一律不覆盖（保住 0 点基线语义）。
func TestEnsureVendorCreditSnapshot(t *testing.T) {
	s := newTestStore(t)
	id, _ := s.CreateVendorAccount(&VendorAccount{Vendor: "codebuddy", Enabled: true, AutoCheckin: true})

	// 首次观测：建档并返回本次基线（=刚看到的累计值）
	base, created, err := s.EnsureVendorCreditSnapshot(id, "2026-09-28", 4275, 4035, 8310)
	if err != nil {
		t.Fatalf("ensure: %v", err)
	}
	if !created {
		t.Fatal("当日无快照时应建档")
	}
	if base != 4275 {
		t.Fatalf("基线应为首次观测值 4275, got %d", base)
	}

	// 二次观测：不覆盖，仍返回原基线
	base2, created2, err := s.EnsureVendorCreditSnapshot(id, "2026-09-28", 9999, 1, 8310)
	if err != nil {
		t.Fatalf("ensure 2: %v", err)
	}
	if created2 {
		t.Fatal("已有快照不应重复建档")
	}
	if base2 != 4275 {
		t.Fatalf("二次观测不得覆盖基线, got %d", base2)
	}
	if snap, found, _ := s.GetVendorCreditSnapshot(id, "2026-09-28"); !found || snap != 4275 {
		t.Fatalf("库中快照应为 4275, got %d found=%v", snap, found)
	}
}

// TestVendorUseDailyCounter 验证「今日用量」的按日计数。
//
// use_count 是累计总数、没有日期概念，无法回答「今天用了多少」；
// vendor_use_daily 在转发热路径上实时 +1，因此今日次数不依赖积分缓存刷新。
func TestVendorUseDailyCounter(t *testing.T) {
	s := newTestStore(t)
	id, _ := s.CreateVendorAccount(&VendorAccount{Vendor: "codebuddy", Enabled: true, AutoCheckin: true})

	// 未跑过 → 0
	if n, err := s.GetVendorUseCalls(id, "2026-09-28"); err != nil || n != 0 {
		t.Fatalf("未使用应得 0, got %d err=%v", n, err)
	}

	// 当日 3 次、次日 1 次
	for i := 0; i < 3; i++ {
		if err := s.MarkVendorAccountUsed(id, 1789000000000, "2026-09-28"); err != nil {
			t.Fatalf("mark: %v", err)
		}
	}
	if err := s.MarkVendorAccountUsed(id, 1789086400000, "2026-09-29"); err != nil {
		t.Fatalf("mark 2: %v", err)
	}

	if n, _ := s.GetVendorUseCalls(id, "2026-09-28"); n != 3 {
		t.Fatalf("当日应为 3 次, got %d", n)
	}
	if n, _ := s.GetVendorUseCalls(id, "2026-09-29"); n != 1 {
		t.Fatalf("次日应为 1 次（不得叠到当天）, got %d", n)
	}

	// 累计 use_count 仍照旧自增（两处互不影响）
	a, _ := s.GetVendorAccount(id)
	if a.UseCount != 4 {
		t.Fatalf("累计 use_count 应为 4, got %d", a.UseCount)
	}
}

// TestDeleteVendorAccountCascades 验证删除账号时级联清理缓存与快照。
func TestDeleteVendorAccountCascades(t *testing.T) {
	s := newTestStore(t)
	id, _ := s.CreateVendorAccount(&VendorAccount{Vendor: "codebuddy", Enabled: true, AutoCheckin: true})
	_ = s.SetVendorCredit(id, 5, 10, 5, 1, "[]")
	_ = s.SetVendorCreditSnapshot(id, "2026-09-16", 5, 5, 10)
	_ = s.MarkVendorAccountUsed(id, 1, "2026-09-16")

	if err := s.DeleteVendorAccount(id); err != nil {
		t.Fatalf("delete: %v", err)
	}

	left, _, _, _, _, _ := s.GetVendorCredit(id)
	if left != VendorCreditUnknown {
		t.Fatalf("删除后积分缓存应清空(返回未知), got %d", left)
	}
	_, found, _ := s.GetVendorCreditSnapshot(id, "2026-09-16")
	if found {
		t.Fatal("删除后快照应一并清理")
	}
	if n, _ := s.GetVendorUseCalls(id, "2026-09-16"); n != 0 {
		t.Fatalf("删除后按日用量应一并清理, got %d", n)
	}
}

// TestVendorAccountCreateRequiresVendor 验证必填字段校验。
func TestVendorAccountCreateRequiresVendor(t *testing.T) {
	s := newTestStore(t)
	if _, err := s.CreateVendorAccount(&VendorAccount{Name: "no-vendor"}); err == nil {
		t.Fatal("vendor 为空时应报错")
	}
}
