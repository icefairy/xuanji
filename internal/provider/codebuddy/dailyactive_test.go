package codebuddy

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/icefairy/xuanji/internal/store"
)

// 本文件覆盖国际版「Daily Active 奖励」的只读观测（2026-11-09 新增）。
//
// 背景：国际版没有签到接口（/billing/meter/daily-checkin 恒返回 10001
// 「签到活动未开启或已过期」），官方奖励是「当天通过客户端发起过对话 →
// 次日自动到账 30 credits」，到账形态是新增一个独立的 Bonus Pack。
// 因此观测手段只能是「资源包 id 集合是否新增」，不能靠总积分变动。

// resourcePack 描述一个上游资源包（构造 mock 响应用）。
type resourcePack struct {
	id      string
	name    string
	size    int64
	created int64
}

// mockResources 起一个返回指定资源包集合的 get-user-resource mock 上游。
func mockResources(t *testing.T, packs *[]resourcePack) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v2/billing/meter/get-user-resource" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		accounts := make([]map[string]any, 0, len(*packs))
		for _, p := range *packs {
			accounts = append(accounts, map[string]any{
				"ResourceId":                 p.id,
				"PackageName":                p.name,
				"PackageCode":                "code_" + p.id,
				"CreateTime":                 p.created,
				"CapacitySize":               p.size,
				"CapacityUsed":               0,
				"CycleCapacitySizePrecise":   p.size,
				"CycleCapacityRemainPrecise": p.size,
				"CycleEndTime":               "2026-12-31 23:59:59",
			})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0, "msg": "OK",
			"data": map[string]any{"Response": map[string]any{"Data": map[string]any{
				"TotalCount": len(accounts), "Accounts": accounts,
			}}},
		})
	}))
}

func openObsStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "obs.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	return st
}

// TestDailyActiveFirstObservationOnlyBaseline 首次观测只建基线，不把存量包算成「新增」。
func TestDailyActiveFirstObservationOnlyBaseline(t *testing.T) {
	packs := []resourcePack{
		{id: "free-1", name: "Free Plan Subscription", size: 100, created: 1},
		{id: "bonus-old", name: "Bonus Pack", size: 30, created: 2},
	}
	srv := mockResources(t, &packs)
	defer srv.Close()

	st := openObsStore(t)
	id, err := st.CreateVendorAccount(&store.VendorAccount{
		Vendor: "codebuddy", Name: "x", AccessToken: "at", Domain: "www.codebuddy.ai",
		ExpiresAt: time.Now().Add(time.Hour).UnixMilli(), Enabled: true,
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	obs := NewDailyActiveObserver(NewClient(srv.URL, 5*time.Second), st, time.UTC, nil)
	now := time.Date(2026, 11, 9, 10, 5, 0, 0, time.UTC)
	acct, _ := st.GetVendorAccount(id)
	res, err := obs.ObserveAccount(context.Background(), acct, now)
	if err != nil {
		t.Fatalf("observe: %v", err)
	}
	if res.BonusCount != 0 || res.BonusCredits != 0 {
		t.Fatalf("首次观测不应统计新增, got count=%d credits=%d", res.BonusCount, res.BonusCredits)
	}
	if res.DateKey != "2026-11-09" {
		t.Fatalf("date_key = %q", res.DateKey)
	}
}

// TestDailyActiveDetectsNewBonusPack 上一次快照之后新增的 Bonus Pack 要被识别出来。
//
// 这正是「Daily Active 奖励到账」的可观测信号：奖励不是积分总额变化，
// 而是多出一个 CapacitySize=30 的独立包。
func TestDailyActiveDetectsNewBonusPack(t *testing.T) {
	packs := []resourcePack{
		{id: "free-1", name: "Free Plan Subscription", size: 100, created: 1},
		{id: "bonus-old", name: "Bonus Pack", size: 30, created: 2},
	}
	srv := mockResources(t, &packs)
	defer srv.Close()

	st := openObsStore(t)
	id, _ := st.CreateVendorAccount(&store.VendorAccount{
		Vendor: "codebuddy", Name: "x", AccessToken: "at", Domain: "www.codebuddy.ai",
		ExpiresAt: time.Now().Add(time.Hour).UnixMilli(), Enabled: true,
	})
	acct, _ := st.GetVendorAccount(id)
	obs := NewDailyActiveObserver(NewClient(srv.URL, 5*time.Second), st, time.UTC, nil)

	// 第 1 天：建基线
	if _, err := obs.ObserveAccount(context.Background(), acct,
		time.Date(2026, 11, 9, 10, 5, 0, 0, time.UTC)); err != nil {
		t.Fatalf("observe day1: %v", err)
	}

	// 第 2 天：上游新增一个 Bonus Pack（模拟 Daily Active 奖励到账）
	packs = append(packs, resourcePack{id: "bonus-new", name: "Bonus Pack", size: 30, created: 3})
	if _, err := obs.ObserveAccount(context.Background(), acct,
		time.Date(2026, 11, 10, 10, 5, 0, 0, time.UTC)); err != nil {
		t.Fatalf("observe day2: %v", err)
	}

	got, err := st.GetDailyActiveObs(id, "2026-11-10")
	if err != nil || got == nil {
		t.Fatalf("应写入 11-10 观测记录, err=%v", err)
	}
	if got.BonusCount != 1 || got.BonusCredits != 30 {
		t.Fatalf("应识别出 1 个新增 Bonus Pack / 30 积分, got count=%d credits=%d",
			got.BonusCount, got.BonusCredits)
	}
}

// TestDailyActiveIgnoresNonBonusPack 新增 Free Plan / 付费包不算 Daily Active 奖励。
func TestDailyActiveIgnoresNonBonusPack(t *testing.T) {
	packs := []resourcePack{{id: "free-1", name: "Free Plan Subscription", size: 100, created: 1}}
	srv := mockResources(t, &packs)
	defer srv.Close()

	st := openObsStore(t)
	id, _ := st.CreateVendorAccount(&store.VendorAccount{
		Vendor: "codebuddy", Name: "x", AccessToken: "at", Domain: "www.codebuddy.ai",
		ExpiresAt: time.Now().Add(time.Hour).UnixMilli(), Enabled: true,
	})
	acct, _ := st.GetVendorAccount(id)
	obs := NewDailyActiveObserver(NewClient(srv.URL, 5*time.Second), st, time.UTC, nil)
	_, _ = obs.ObserveAccount(context.Background(), acct, time.Date(2026, 11, 9, 10, 5, 0, 0, time.UTC))

	// 第二天新增的是月度 Free Plan 包（不是奖励）
	packs = append(packs, resourcePack{id: "free-2", name: "Free Plan Subscription", size: 100, created: 9})
	_, _ = obs.ObserveAccount(context.Background(), acct, time.Date(2026, 11, 10, 10, 5, 0, 0, time.UTC))

	got, _ := st.GetDailyActiveObs(id, "2026-11-10")
	if got == nil {
		t.Fatal("应写入观测记录")
	}
	if got.BonusCount != 0 || got.BonusCredits != 0 {
		t.Fatalf("非 Bonus Pack 不应计入, got count=%d credits=%d", got.BonusCount, got.BonusCredits)
	}
}

// TestDailyActiveTickOnlyAfterHourTick 每天 10 点后才观测，且当天只观测一次。
func TestDailyActiveTickOnlyAfterHourTick(t *testing.T) {
	packs := []resourcePack{{id: "free-1", name: "Free Plan Subscription", size: 100, created: 1}}
	srv := mockResources(t, &packs)
	defer srv.Close()

	st := openObsStore(t)
	id, _ := st.CreateVendorAccount(&store.VendorAccount{
		Vendor: "codebuddy", Name: "x", AccessToken: "at", Domain: "www.codebuddy.ai",
		ExpiresAt: time.Now().Add(time.Hour).UnixMilli(), Enabled: true,
	})
	obs := NewDailyActiveObserver(NewClient(srv.URL, 5*time.Second), st, time.UTC, nil)

	// 09:00 还没到观测时刻
	if n := obs.Tick(context.Background(), time.Date(2026, 11, 9, 9, 0, 0, 0, time.UTC)); n != 0 {
		t.Fatalf("9 点不应观测, got %d", n)
	}
	// 10:30 观测一次
	if n := obs.Tick(context.Background(), time.Date(2026, 11, 9, 10, 30, 0, 0, time.UTC)); n != 1 {
		t.Fatalf("10:30 应观测 1 个账号, got %d", n)
	}
	// 同一天再 tick 不重复观测
	if n := obs.Tick(context.Background(), time.Date(2026, 11, 9, 15, 0, 0, 0, time.UTC)); n != 0 {
		t.Fatalf("同一天不应重复观测, got %d", n)
	}
	// 只观测国际版账号：把账号改成国内域后不再计入
	_ = st.UpdateVendorAccountDomain(id, "copilot.tencent.com")
	obs2 := NewDailyActiveObserver(NewClient(srv.URL, 5*time.Second), st, time.UTC, nil)
	if n := obs2.Tick(context.Background(), time.Date(2026, 11, 10, 10, 30, 0, 0, time.UTC)); n != 0 {
		t.Fatalf("国内版账号不应被 Daily Active 观测, got %d", n)
	}
}

// TestIsInternational 平台判定（决定走签到还是 Daily Active 观测）。
func TestIsInternational(t *testing.T) {
	cases := []struct {
		domain string
		want   bool
	}{
		{"www.codebuddy.ai", true},
		{"www.workbuddy.ai", true},
		{"copilot.tencent.com", false},
		{"www.codebuddy.cn", false},
		{"", false},
	}
	for _, c := range cases {
		a := &store.VendorAccount{Domain: c.domain}
		if got := IsInternational(a); got != c.want {
			t.Errorf("IsInternational(%q) = %v, want %v", c.domain, got, c.want)
		}
	}
}
