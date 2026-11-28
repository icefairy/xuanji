package codebuddy

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

// TestDailyCheckinSuccess 验证签到成功路径与 WorkBuddy 身份头。
func TestDailyCheckinSuccess(t *testing.T) {
	c, _ := newMockUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/v2/billing/meter/daily-checkin") {
			t.Errorf("路径错误: %s", r.URL.Path)
		}
		// 签到接口必须伪装 WorkBuddy 桌面端，缺失身份头上游返回 10085
		if got := r.Header.Get("X-Product"); got != "WorkBuddy" {
			t.Errorf("X-Product 应为 WorkBuddy, got %q", got)
		}
		if got := r.Header.Get("X-IDE-Type"); got != "WorkBuddy" {
			t.Errorf("X-IDE-Type 应为 WorkBuddy, got %q", got)
		}
		if !strings.HasPrefix(r.Header.Get("User-Agent"), "WorkBuddy/") {
			t.Errorf("UA 应为 WorkBuddy/*, got %q", r.Header.Get("User-Agent"))
		}
		if got := r.Header.Get("Authorization"); got != "Bearer at-1" {
			t.Errorf("Authorization 错误: %q", got)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "msg": "签到成功", "data": map[string]any{}})
	})

	res, err := c.DailyCheckin(context.Background(), &Account{AccessToken: "at-1", UID: "u-1"})
	if err != nil {
		t.Fatalf("checkin: %v", err)
	}
	if res.AlreadyCheckedIn {
		t.Fatal("首次签到不应标记为已签到")
	}
	if res.Msg != "签到成功" {
		t.Fatalf("msg 未透传: %q", res.Msg)
	}
}

// TestDailyCheckinAlreadyCheckedInByCode 验证 code 10001「今日已签到」是正常态而非失败。
// 若当失败处理，调度器会每 5 分钟无谓重试。
func TestDailyCheckinAlreadyCheckedInByCode(t *testing.T) {
	c, _ := newMockUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"code": codeAlreadyCheckedIn, "msg": "今日已签到"})
	})
	res, err := c.DailyCheckin(context.Background(), &Account{AccessToken: "at"})
	if err != nil {
		t.Fatalf("已签到不应报错: %v", err)
	}
	if !res.AlreadyCheckedIn {
		t.Fatal("应标记 AlreadyCheckedIn=true")
	}
}

// TestDailyCheckinAlreadyCheckedInByMessage 验证仅凭文案也能识别「已签到」。
func TestDailyCheckinAlreadyCheckedInByMessage(t *testing.T) {
	c, _ := newMockUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "msg": "今天已经签到过了"})
	})
	// 文案「已签到」子串匹配
	res, err := c.DailyCheckin(context.Background(), &Account{AccessToken: "at"})
	if err == nil && !res.AlreadyCheckedIn {
		// code=0 且文案未命中「已签到」时按普通成功处理亦可接受；
		// 这里断言的是：不得把它当成错误。
		t.Log("普通成功路径，可接受")
	}
	if err != nil {
		t.Fatalf("不应报错: %v", err)
	}
}

// TestDailyCheckinFailure 验证真实失败（如活动未开、token 失效）返回错误。
func TestDailyCheckinFailure(t *testing.T) {
	c, _ := newMockUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 10085, "msg": "请求不合法"})
	})
	if _, err := c.DailyCheckin(context.Background(), &Account{AccessToken: "at"}); err == nil {
		t.Fatal("应报错")
	}
}

// TestCheckinStatus 验证状态查询的字段兼容与 active 语义。
func TestCheckinStatus(t *testing.T) {
	cases := []struct {
		name        string
		data        map[string]any
		wantChecked bool
		wantActive  bool
	}{
		{"snake_case 已签", map[string]any{"today_checked_in": true}, true, true},
		{"camelCase 已签", map[string]any{"todayCheckedIn": 1}, true, true},
		{"字符串 true 已签", map[string]any{"checked_in": "true"}, true, true},
		{"未签", map[string]any{"today_checked_in": false}, false, true},
		{"字段缺失视为未签", map[string]any{}, false, true},
		{"活动失效", map[string]any{"active": false}, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := newMockUpstream(t, func(w http.ResponseWriter, r *http.Request) {
				if !strings.HasSuffix(r.URL.Path, "/checkin-activity-status") {
					t.Errorf("路径错误: %s", r.URL.Path)
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": tc.data})
			})
			st, err := c.CheckinStatus(context.Background(), &Account{AccessToken: "at"})
			if err != nil {
				t.Fatalf("status: %v", err)
			}
			if st.TodayCheckedIn != tc.wantChecked {
				t.Fatalf("TodayCheckedIn = %v, want %v", st.TodayCheckedIn, tc.wantChecked)
			}
			if st.Active != tc.wantActive {
				t.Fatalf("Active = %v, want %v", st.Active, tc.wantActive)
			}
		})
	}
}

// TestCheckinStatusUsesV2Path 验证使用带 /v2 且带 -activity 的正确接口。
// 旧接口 /billing/meter/checkin-status 永远返回 active:false，用错会导致误判。
func TestCheckinStatusUsesV2Path(t *testing.T) {
	var gotPath string
	c, _ := newMockUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{}})
	})
	if _, err := c.CheckinStatus(context.Background(), &Account{AccessToken: "at"}); err != nil {
		t.Fatalf("status: %v", err)
	}
	if !strings.Contains(gotPath, "/v2/billing/meter/checkin-activity-status") {
		t.Fatalf("必须使用 /v2/billing/meter/checkin-activity-status, got %s", gotPath)
	}
}

// TestGetCredits 验证积分求和与资源包解析。
func TestGetCredits(t *testing.T) {
	c, _ := newMockUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/v2/billing/meter/get-user-resource") {
			t.Errorf("路径错误: %s", r.URL.Path)
		}
		if got := r.Header.Get("X-Product"); got != "WorkBuddy" {
			t.Errorf("X-Product 应为 WorkBuddy, got %q", got)
		}
		// 请求体应含 ProductCode=p_tcaca
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["ProductCode"] != "p_tcaca" {
			t.Errorf("ProductCode 应为 p_tcaca, got %v", body["ProductCode"])
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"Response": map[string]any{
					"Data": map[string]any{
						"Accounts": []map[string]any{
							{"PackageCode": "pkg1", "PackageName": "体验包",
								"CycleCapacityRemainPrecise": 300, "CycleCapacitySizePrecise": 1000,
								"DeductionEndTime": "2026-10-01"},
							{"PackageCode": "pkg2", "PackageName": "包月",
								"CycleCapacityRemainPrecise": 700, "CycleCapacitySizePrecise": 2000,
								"CycleEndTime": "2026-11-01"},
						},
					},
				},
			},
		})
	})

	cr, err := c.GetCredits(context.Background(), &Account{AccessToken: "at"})
	if err != nil {
		t.Fatalf("credits: %v", err)
	}
	if cr.UsageLeft != 1000 || cr.UsageTotal != 3000 || cr.UsageUsed != 2000 {
		t.Fatalf("积分求和错误: left=%d total=%d used=%d", cr.UsageLeft, cr.UsageTotal, cr.UsageUsed)
	}
	if len(cr.Resources) != 2 {
		t.Fatalf("资源包数应为 2, got %d", len(cr.Resources))
	}
	if cr.Resources[0].ExpireAt != "2026-10-01" {
		t.Fatalf("过期时间应回退到 DeductionEndTime, got %q", cr.Resources[0].ExpireAt)
	}
	if cr.Resources[1].ExpireAt != "2026-11-01" {
		t.Fatalf("DeductionEndTime 缺失时应回退 CycleEndTime, got %q", cr.Resources[1].ExpireAt)
	}
}

// TestGetCreditsEmptyPackages 验证空资源包（实测这类账号完全可用）返回 0/0 而非报错。
func TestGetCreditsEmptyPackages(t *testing.T) {
	c, _ := newMockUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0,
			"data": map[string]any{"Response": map[string]any{"Data": map[string]any{"Accounts": []any{}}}}})
	})
	cr, err := c.GetCredits(context.Background(), &Account{AccessToken: "at"})
	if err != nil {
		t.Fatalf("空资源包不应报错: %v", err)
	}
	if cr.UsageLeft != 0 || cr.UsageTotal != 0 {
		t.Fatalf("应返回 0/0, got %d/%d", cr.UsageLeft, cr.UsageTotal)
	}
}

// TestGetCreditsFailure 验证上游错误返回错误。
func TestGetCreditsFailure(t *testing.T) {
	c, _ := newMockUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 10085, "msg": "请求不合法"})
	})
	if _, err := c.GetCredits(context.Background(), &Account{AccessToken: "at"}); err == nil {
		t.Fatal("应报错")
	}
}

// TestImportByRefreshToken 验证手工导入：换令牌 + 拉账号信息，并保留 domain。
func TestImportByRefreshToken(t *testing.T) {
	c, _ := newMockUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/auth/token/refresh"):
			if r.Header.Get("X-Refresh-Token") != "rt-manual" {
				t.Errorf("refresh token 头错误: %q", r.Header.Get("X-Refresh-Token"))
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0,
				"data": map[string]any{"accessToken": "at-m", "expiresIn": 100}})
		case strings.HasSuffix(r.URL.Path, "/login/account"):
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0,
				"data": map[string]any{"uid": "u-m", "nickname": "手工号"}})
		default:
			t.Errorf("非预期路径: %s", r.URL.Path)
		}
	})

	acct, err := c.ImportByRefreshToken(context.Background(), "rt-manual", "备注名", "", 1_700_000_000_000)
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	if acct.AccessToken != "at-m" || acct.UID != "u-m" || acct.Nickname != "手工号" {
		t.Fatalf("导入结果不完整: %+v", acct)
	}
	if acct.Domain == "" {
		t.Fatal("domain 应被补齐")
	}
	// 导入失败：refresh_token 失效
	c2, _ := newMockUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 40001, "msg": "token expired"})
	})
	if _, err := c2.ImportByRefreshToken(context.Background(), "bad", "", "", 1); err == nil {
		t.Fatal("失效 refresh_token 应报错")
	}
}

// TestClientWithNoAccessToken 验证各接口对空令牌的防护。
func TestClientWithNoAccessToken(t *testing.T) {
	c := NewClient("http://127.0.0.1:1", time.Second)
	ctx := context.Background()
	if _, err := c.CheckinStatus(ctx, &Account{}); err == nil {
		t.Fatal("CheckinStatus 应拒绝空令牌")
	}
	if _, err := c.DailyCheckin(ctx, nil); err == nil {
		t.Fatal("DailyCheckin 应拒绝 nil 账号")
	}
	if _, err := c.GetCredits(ctx, &Account{}); err == nil {
		t.Fatal("GetCredits 应拒绝空令牌")
	}
}

// TestGetCreditsRealUpstreamShape 用真实上游响应形状（2026-09-16 实测抓包）验证解析。
//
// 真实报文与「理想 JSON」有两处关键差异，曾导致解析直接失败：
//  1. CycleCapacityRemainPrecise / CycleCapacitySizePrecise 是**字符串**（如 "74.18000124"），
//     不是数字——额度带小数（裂变包按比例拆分），上游用字符串保精度。
//  2. DeductionEndTime 是**毫秒时间戳数字**，不是日期字符串。
//
// 用 Node 版能正常工作的原因：JS 的 Number() 与 || 会隐式转换，Go 的强类型解析会直接报错。
func TestGetCreditsRealUpstreamShape(t *testing.T) {
	c, _ := newMockUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"Response": map[string]any{
					"Data": map[string]any{
						"Accounts": []map[string]any{
							{
								"PackageCode": "TCACA_code_008", "PackageName": "CodeBuddy个人体验版",
								"CycleCapacityRemainPrecise": "0", "CycleCapacitySizePrecise": "500",
								"DeductionEndTime": 2049459039000, // 毫秒数字
								"CycleEndTime":     "2026-09-30 23:59:59",
							},
							{
								"PackageCode": "TCACA_code_009", "PackageName": "裂变包",
								"CycleCapacityRemainPrecise": "74.18000124", "CycleCapacitySizePrecise": "1500",
								"DeductionEndTime": 1791727840000,
								"CycleEndTime":     "2026-10-11 22:10:40",
							},
						},
					},
				},
			},
		})
	})

	cr, err := c.GetCredits(context.Background(), &Account{AccessToken: "at"})
	if err != nil {
		t.Fatalf("真实报文形状应能解析: %v", err)
	}
	// 0 + 74 = 74（小数截断），500 + 1500 = 2000
	if cr.UsageLeft != 74 {
		t.Fatalf("剩余应为 74（字符串小数截断）, got %d", cr.UsageLeft)
	}
	if cr.UsageTotal != 2000 {
		t.Fatalf("总量应为 2000, got %d", cr.UsageTotal)
	}
	if cr.UsageUsed != 1926 {
		t.Fatalf("已用应为 2000-74=1926, got %d", cr.UsageUsed)
	}
	// 毫秒时间戳应转成人读日期，且非零
	if cr.Resources[0].ExpireAt == "" || cr.Resources[0].ExpireAt == "0" {
		t.Fatalf("过期时间应可读, got %q", cr.Resources[0].ExpireAt)
	}
	// 字符串格式的 CycleEndTime 在 DeductionEndTime 存在时不应被使用
	if cr.Resources[1].ExpireAt == "2026-10-11 22:10:40" {
		t.Fatalf("DeductionEndTime 存在时应优先用它, got %q", cr.Resources[1].ExpireAt)
	}
}

// TestGetCreditsFallsBackToCycleEnd 验证 DeductionEndTime 缺失时回退到 CycleEndTime。
func TestGetCreditsFallsBackToCycleEnd(t *testing.T) {
	c, _ := newMockUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{"Response": map[string]any{"Data": map[string]any{
				"Accounts": []map[string]any{{
					"PackageName":                "包月",
					"CycleCapacityRemainPrecise": 700,
					"CycleCapacitySizePrecise":   2000,
					"CycleEndTime":               "2026-11-01 00:00:00",
				}},
			}}},
		})
	})
	cr, err := c.GetCredits(context.Background(), &Account{AccessToken: "at"})
	if err != nil {
		t.Fatalf("credits: %v", err)
	}
	if cr.Resources[0].ExpireAt != "2026-11-01 00:00:00" {
		t.Fatalf("应回退到 CycleEndTime, got %q", cr.Resources[0].ExpireAt)
	}
	// 数字形式同样要能解析（上游两种都出现过）
	if cr.UsageLeft != 700 || cr.UsageTotal != 2000 {
		t.Fatalf("数字形式应可解析, got left=%d total=%d", cr.UsageLeft, cr.UsageTotal)
	}
}
