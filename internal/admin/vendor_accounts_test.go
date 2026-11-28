package admin

import (
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/icefairy/xuanji/internal/provider/codebuddy"
	"github.com/icefairy/xuanji/internal/store"
)

// 本文件测试厂商账号的 refresh_token 读取端点（管理页「复制RT」，用于多套实例间搬运账号）。
// 列表接口只给 has_refresh_token 布尔，明文凭证按需经 /admin/vendor-accounts/{id}/token 取回。

func init() {
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
}

// newVendorAccountTestHandler 造一个带临时 store 的 admin Handler。
func newVendorAccountTestHandler(t *testing.T) (*Handler, *store.Store) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "xuanji.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	return &Handler{store: st}, st
}

// seedAccount 入库一个账号，返回自增 id。rt 传空则不带 refresh_token。
func seedAccount(t *testing.T, st *store.Store, vendor, name, rt string) int64 {
	id, err := st.CreateVendorAccount(&store.VendorAccount{
		Vendor: vendor, Name: name, UID: "u-" + name,
		AccessToken: "at-" + name, RefreshToken: rt,
		Source: "manual",
	})
	if err != nil {
		t.Fatalf("seed account: %v", err)
	}
	return id
}

// reqToken 对 /admin/vendor-accounts/{id}/token 发一次 POST。
func reqToken(h *Handler, id int64) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost,
		"/admin/vendor-accounts/" + fmt.Sprintf("%d", id) + "/token", strings.NewReader(""))
	req.SetPathValue("id", fmt.Sprintf("%d", id))
	req.SetPathValue("action", "token")
	h.CodeBuddyAccountAction(rec, req)
	return rec
}

// TestGetRefreshTokenReturnsPlaintext 验证 token 端点返回明文，可粘贴到另一套实例「+ 手工导入」。
func TestGetRefreshTokenReturnsPlaintext(t *testing.T) {
	h, st := newVendorAccountTestHandler(t)
	id := seedAccount(t, st, "codebuddy", "绿树", "rt-abc123")

	rec := reqToken(h, id)
	if rec.Result().StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %v: %v", rec.Result().StatusCode, rec.Body.String())
	}
	var d struct {
		Ok           bool   `json:"ok"`
		Vendor       string `json:"vendor"`
		Name         string `json:"name"`
		RefreshToken string `json:"refresh_token"`
	}
	decodeBody(t, rec, &d)
	if !d.Ok {
		t.Fatalf("expected ok=true")
	}
	if d.RefreshToken != "rt-abc123" {
		t.Fatalf("expected refresh_token=rt-abc123, got %q", d.RefreshToken)
	}
	if d.Vendor != "codebuddy" || d.Name != "绿树" {
		t.Fatalf("unexpected vendor/name: %v/%v", d.Vendor, d.Name)
	}
}

// TestGetRefreshTokenNotFound 验证不存在的账号返回 404。
func TestGetRefreshTokenNotFound(t *testing.T) {
	h, _ := newVendorAccountTestHandler(t)
	rec := reqToken(h, 999)
	if rec.Result().StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404, got %v: %v", rec.Result().StatusCode, rec.Body.String())
	}
}

// TestGetRefreshTokenEmpty 验证没有 refresh_token 的账号返回 400。
func TestGetRefreshTokenEmpty(t *testing.T) {
	h, st := newVendorAccountTestHandler(t)
	id := seedAccount(t, st, "codebuddy", "只有accesstoken", "")

	rec := reqToken(h, id)
	if rec.Result().StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400, got %v: %v", rec.Result().StatusCode, rec.Body.String())
	}
}

// TestListAccountsMasksRefreshToken 回归：列表视图不得泄露 refresh_token 明文。
func TestListAccountsMasksRefreshToken(t *testing.T) {
	h, st := newVendorAccountTestHandler(t)
	_ = seedAccount(t, st, "codebuddy", "绿树", "rt-secret-xyz")

	rec := httptest.NewRecorder()
	h.CodeBuddyAccounts(rec, httptest.NewRequest(http.MethodGet,
		"/admin/vendor-accounts?vendor=codebuddy", nil))
	if rec.Result().StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %v", rec.Result().StatusCode)
	}
	body := rec.Body.String()
	if strings.Contains(body, "rt-secret-xyz") {
		t.Fatalf("list view leaked refresh_token plaintext: %v", body)
	}
	if !strings.Contains(body, `"has_refresh_token":true`) {
		t.Fatalf("list view should expose has_refresh_token flag: %v", body)
	}
}

// TestListAccountsTodayUsedStartsAtMidnight 回归：列表的「今日消耗」必须从当天 00:00 起算。
//
// 旧行为：只在「签到成功后刷新积分」时写当日快照，因此漏建快照的账号会拿整个累计量
// 当今日消耗（2026-09-28 生产实测：账号 1 累计 4275，当天根本没打过那么多，
// 列表却显示 today_used=4275）。
func TestListAccountsTodayUsedStartsAtMidnight(t *testing.T) {
	h, st := newVendorAccountTestHandler(t)
	id := seedAccount(t, st, "codebuddy", "今日没跑过", "rt-1")

	// 累计 4275，但当日从未建过快照（模拟当天没有任何刷新写入）
	if err := st.SetVendorCredit(id, 4035, 8310, 4275, 1789000000000, "[]"); err != nil {
		t.Fatalf("set credit: %v", err)
	}

	rec := httptest.NewRecorder()
	h.CodeBuddyAccounts(rec, httptest.NewRequest(http.MethodGet,
		"/admin/vendor-accounts?vendor=codebuddy", nil))
	if rec.Result().StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %v", rec.Result().StatusCode)
	}
	var d struct {
		Accounts []struct {
			UsageUsed int64 `json:"usage_used"`
			TodayUsed int64 `json:"today_used"`
		} `json:"accounts"`
	}
	decodeBody(t, rec, &d)
	if len(d.Accounts) != 1 {
		t.Fatalf("expected 1 account, got %d", len(d.Accounts))
	}
	if d.Accounts[0].UsageUsed != 4275 {
		t.Fatalf("累计已用应原样返回 4275, got %d", d.Accounts[0].UsageUsed)
	}
	if d.Accounts[0].TodayUsed != 0 {
		t.Fatalf("首见当日基线时今日消耗应为 0, got %d", d.Accounts[0].TodayUsed)
	}

	// 基线已建档：此后累计增长的部分才计入今日
	today := codebuddy.TodayKey(time.Now(), checkinLocation())
	if _, found, _ := st.GetVendorCreditSnapshot(id, today); !found {
		t.Fatal("列表应顺手建当日基线快照，否则刷新前今日消耗会一直缺基线")
	}
	if err := st.SetVendorCredit(id, 4000, 8310, 4310, 1789000600000, "[]"); err != nil {
		t.Fatalf("set credit 2: %v", err)
	}
	rec2 := httptest.NewRecorder()
	h.CodeBuddyAccounts(rec2, httptest.NewRequest(http.MethodGet,
		"/admin/vendor-accounts?vendor=codebuddy", nil))
	decodeBody(t, rec2, &d)
	if d.Accounts[0].TodayUsed != 35 {
		t.Fatalf("基线建档后今日消耗应为增量 35, got %d", d.Accounts[0].TodayUsed)
	}
}

// TestListAccountsTodayCallsIsRealtime 回归：「用量」列取当日转发次数，不依赖积分缓存。
//
// 背景：积分缓存是按需刷新的（定时刷新已移除），几小时内可能一直不动；
// 若「用量」列读积分，用户会看到长时间不变的数字，像坏了一样。
// 次数走 vendor_use_daily，在转发热路径上实时 +1。
func TestListAccountsTodayCallsIsRealtime(t *testing.T) {
	h, st := newVendorAccountTestHandler(t)
	id := seedAccount(t, st, "codebuddy", "实时号", "rt-1")

	// 积分缓存很旧（早上刷的），但当日已经转过 3 次
	if err := st.SetVendorCredit(id, 4035, 8310, 4275, 1789000000000, "[]"); err != nil {
		t.Fatalf("set credit: %v", err)
	}
	today := codebuddy.TodayKey(time.Now(), checkinLocation())
	for i := 0; i < 3; i++ {
		if err := st.MarkVendorAccountUsed(id, time.Now().UnixMilli(), today); err != nil {
			t.Fatalf("mark used: %v", err)
		}
	}
	// 昨天用过 5 次：不得混入今日
	if err := st.MarkVendorAccountUsed(id, time.Now().UnixMilli(), "1999-01-01"); err != nil {
		t.Fatalf("mark used yesterday: %v", err)
	}

	rec := httptest.NewRecorder()
	h.CodeBuddyAccounts(rec, httptest.NewRequest(http.MethodGet,
		"/admin/vendor-accounts?vendor=codebuddy", nil))
	var d struct {
		Accounts []struct {
			TodayCalls      int64 `json:"today_calls"`
			CreditCheckedAt int64 `json:"credit_checked_at"`
			UseCount        int64 `json:"use_count"`
		} `json:"accounts"`
	}
	decodeBody(t, rec, &d)
	if len(d.Accounts) != 1 {
		t.Fatalf("expected 1 account, got %d", len(d.Accounts))
	}
	if d.Accounts[0].TodayCalls != 3 {
		t.Fatalf("今日次数应为 3（当日实时计数）, got %d", d.Accounts[0].TodayCalls)
	}
	if d.Accounts[0].CreditCheckedAt == 0 {
		t.Fatal("应返回积分缓存刷新时刻，供前端提示数据新鲜度")
	}
	if d.Accounts[0].UseCount != 4 {
		t.Fatalf("累计 use_count 应仍为 4, got %d", d.Accounts[0].UseCount)
	}
}

// TestTodayUsedSinceMidnight 覆盖口径函数本身：无快照=0、有快照=增量、回退不出现负数。
func TestTodayUsedSinceMidnight(t *testing.T) {
	_, st := newVendorAccountTestHandler(t)
	id := seedAccount(t, st, "codebuddy", "口径", "rt-2")
	day := "2026-09-28"

	// 无快照：以本次观测建档，今日消耗 0
	if got := todayUsedSinceMidnight(st, id, day, 100, 900, 1000); got != 0 {
		t.Fatalf("首见基线应得 0, got %d", got)
	}
	// 已有快照：取增量
	if got := todayUsedSinceMidnight(st, id, day, 137, 863, 1000); got != 37 {
		t.Fatalf("应得增量 37, got %d", got)
	}
	// 用量回落（换包/重置）：不得给出负数
	if got := todayUsedSinceMidnight(st, id, day, 20, 980, 1000); got != 0 {
		t.Fatalf("用量回落应为 0, got %d", got)
	}
}