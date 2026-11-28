package codebuddy

import (
	"log/slog"
	"testing"
	"time"
)

// TestIsQuotaExemptModel 覆盖内置白名单与归一化。
func TestIsQuotaExemptModel(t *testing.T) {
	cases := []struct {
		model string
		want  bool
	}{
		{"hy3", true},
		{"HY3", true},
		{" hy3 ", true},
		{"hy4free", true},
		{"hy4-free", true},             // 上游回显带连字符
		{"hy4Free", true},              // 大小写
		{"deepseek-v4.1-flash", false}, // 标价 0 但仍校验额度
		{"gpt-5.6-sol", false},
		{"", false},
		{"hy3-ioa", false}, // 变体不自动放行
	}
	for _, c := range cases {
		if got := IsQuotaExemptModel(c.model); got != c.want {
			t.Errorf("IsQuotaExemptModel(%q) = %v, want %v", c.model, got, c.want)
		}
	}
}

// TestSetQuotaExemptModels 覆盖动态注入与清空。
func TestSetQuotaExemptModels(t *testing.T) {
	t.Cleanup(func() { SetQuotaExemptModels(nil) })

	SetQuotaExemptModels([]string{"Hy4-Preview-Free", " x "})
	if !IsQuotaExemptModel("hy4-preview-free") {
		t.Fatal("动态注入的模型应命中")
	}
	if !IsQuotaExemptModel("hy3") {
		t.Fatal("内置白名单不应被动态集合覆盖掉")
	}
	SetQuotaExemptModels(nil)
	if IsQuotaExemptModel("hy4-preview-free") {
		t.Fatal("清空后动态模型不应命中")
	}
	if !IsQuotaExemptModel("hy3") {
		t.Fatal("清空后内置白名单仍应命中")
	}
}

// TestPickAccountForModel_FreeModelUsesExhaustedAccount 验证：
// 免费模型时，积分耗尽的账号也会被正常选中（而不是只在 fallback 里）。
func TestPickAccountForModel_FreeModelUsesExhaustedAccount(t *testing.T) {
	st := newTestStore(t)
	// 唯一的账号已耗尽：付费模型拿不到（走 fallback），免费模型能选中。
	exhausted := addAccount(t, st, "exhausted", "at-x", 0, 190)
	p := NewPool(st, NewClient("", 5*time.Second), "codebuddy", slog.Default())

	// 非免费模型：仍进 fallback（原有行为），但因为池里只有它，最终也会退化选中。
	a, err := p.PickAccountForModel(nil, "gpt-5.6-sol")
	if err != nil {
		t.Fatalf("fallback 应仍可选中: %v", err)
	}
	if a.ID != exhausted {
		t.Fatalf("got %d, want %d", a.ID, exhausted)
	}

	// 免费模型：走正常路径（不进 fallback）。用一个可用账号 + 一个耗尽账号验证
	// 轮询能覆盖到耗尽账号。
	healthy := addAccount(t, st, "healthy", "at-h", 100, 1000)
	seen := map[int64]bool{}
	for i := 0; i < 20; i++ {
		got, err := p.PickAccountForModel(nil, "hy4free")
		if err != nil {
			t.Fatalf("pick: %v", err)
		}
		seen[got.ID] = true
	}
	if !seen[exhausted] {
		t.Fatal("免费模型应能轮询到积分耗尽的账号")
	}
	if !seen[healthy] {
		t.Fatal("免费模型也应能轮询到正常账号")
	}
}

// TestPickAccountForModel_PaidModelSkipsExhausted 验证付费模型不会选中耗尽账号（多账号场景）。
func TestPickAccountForModel_PaidModelSkipsExhausted(t *testing.T) {
	st := newTestStore(t)
	addAccount(t, st, "exhausted", "at-x", 0, 190)
	healthy := addAccount(t, st, "healthy", "at-h", 100, 1000)
	p := NewPool(st, NewClient("", 5*time.Second), "codebuddy", slog.Default())

	for i := 0; i < 20; i++ {
		a, err := p.PickAccountForModel(nil, "gpt-5.4")
		if err != nil {
			t.Fatalf("pick: %v", err)
		}
		if a.ID != healthy {
			t.Fatalf("付费模型不应选中耗尽账号，got %d", a.ID)
		}
	}
}

// TestPickAccountForModel_CoolingDownStillExcluded 验证冷却中的账号即使免费模型也被排除在正常路径外。
func TestPickAccountForModel_CoolingDownStillExcluded(t *testing.T) {
	st := newTestStore(t)
	cooled := addAccount(t, st, "cooled", "at-c", 100, 1000)
	healthy := addAccount(t, st, "healthy", "at-h", 100, 1000)
	p := NewPool(st, NewClient("", 5*time.Second), "codebuddy", slog.Default())
	p.MarkCooldown(cooled)

	for i := 0; i < 20; i++ {
		a, err := p.PickAccountForModel(nil, "hy3")
		if err != nil {
			t.Fatalf("pick: %v", err)
		}
		if a.ID != healthy {
			t.Fatalf("冷却账号不应被选中，got %d", a.ID)
		}
	}
}
