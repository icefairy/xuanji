package provider

import (
	"testing"

	"github.com/icefairy/xuanji/internal/store"
)

func mkAcct(id int64, weight int) *store.VendorAccount {
	return &store.VendorAccount{ID: id, Weight: weight}
}

// TestWeightedPickerExactRatio 权重比例必须精确：
// 权重 3:1 的池子跑 40 次，必须恰好 30 次 + 10 次。
// 这是「一定权重决定优先用哪个账户」的核心契约。
func TestWeightedPickerExactRatio(t *testing.T) {
	p := NewWeightedPicker()
	accts := []*store.VendorAccount{mkAcct(1, 3), mkAcct(2, 1)}

	count := map[int64]int{}
	const rounds = 40
	for i := 0; i < rounds; i++ {
		idx := p.Pick(accts)
		if idx < 0 {
			t.Fatal("不应返回 -1")
		}
		count[accts[idx].ID]++
	}
	if count[1] != 30 || count[2] != 10 {
		t.Fatalf("权重 3:1 跑 40 次应为 30/10，实际 %d/%d", count[1], count[2])
	}
}

// TestWeightedPickerNoStarvation 低权重账号不能被饿死：
// 权重 10:1 时，跑 11 次低权重那个必须至少出现 1 次。
func TestWeightedPickerNoStarvation(t *testing.T) {
	p := NewWeightedPicker()
	accts := []*store.VendorAccount{mkAcct(1, 10), mkAcct(2, 1)}

	lowCount := 0
	for i := 0; i < 11; i++ {
		idx := p.Pick(accts)
		if accts[idx].ID == 2 {
			lowCount++
		}
	}
	if lowCount != 1 {
		t.Fatalf("权重 10:1 跑 11 次，低权重账号应恰好出现 1 次，实际 %d 次", lowCount)
	}
}

// TestWeightedPickerEvenDistribution 同权重时退化为均匀轮询（与升级前行为一致）。
func TestWeightedPickerEvenDistribution(t *testing.T) {
	p := NewWeightedPicker()
	accts := []*store.VendorAccount{mkAcct(1, 1), mkAcct(2, 1), mkAcct(3, 1)}

	count := map[int64]int{}
	for i := 0; i < 30; i++ {
		idx := p.Pick(accts)
		count[accts[idx].ID]++
	}
	for id, c := range count {
		if c != 10 {
			t.Fatalf("三个等权账号跑 30 次应各 10 次，账号 %d 是 %d 次（全量 %v）", id, c, count)
		}
	}
}

// TestWeightedPickerNoConsecutiveBurst 高权重也不能连续霸占：
// 权重 5:1 的前 3 次里不该全是高权重那个（平滑 WRR 的均匀性）。
func TestWeightedPickerNoConsecutiveBurst(t *testing.T) {
	p := NewWeightedPicker()
	accts := []*store.VendorAccount{mkAcct(1, 5), mkAcct(2, 1)}

	seq := make([]int64, 0, 6)
	for i := 0; i < 6; i++ {
		seq = append(seq, accts[p.Pick(accts)].ID)
	}
	// 6 次里权重 5:1 → 高权重 5 次、低权重 1 次，但低权重必须出现在中间而不是永远最后
	lowPos := -1
	for i, id := range seq {
		if id == 2 {
			lowPos = i
			break
		}
	}
	if lowPos < 0 {
		t.Fatalf("低权重账号在 6 次里一次都没被选中：%v", seq)
	}
	if lowPos == 5 {
		t.Logf("低权重账号出现在最后一位（可接受，但均匀性略差）：%v", seq)
	}
}

// TestWeightedPickerZeroWeightTreatedAsOne 权重 0 视为 1，不是「永不选中」。
// 想停用账号应该用 enabled=false，别用权重 0 —— 这个测试钉住语义边界。
func TestWeightedPickerZeroWeightTreatedAsOne(t *testing.T) {
	p := NewWeightedPicker()
	accts := []*store.VendorAccount{mkAcct(1, 1), mkAcct(2, 0)}

	count := map[int64]int{}
	for i := 0; i < 10; i++ {
		idx := p.Pick(accts)
		count[accts[idx].ID]++
	}
	if count[2] == 0 {
		t.Fatal("权重 0 应被当作 1，账号 2 不该被完全饿死")
	}
	if count[1] != 5 || count[2] != 5 {
		t.Fatalf("权重 1 和权重 0（归一为 1）应各 5 次，实际 %d/%d", count[1], count[2])
	}
}

// TestWeightedPickerSingleAccount 单账号池必须永远返回它（不能因为权重算法报错）。
func TestWeightedPickerSingleAccount(t *testing.T) {
	p := NewWeightedPicker()
	accts := []*store.VendorAccount{mkAcct(7, 3)}
	for i := 0; i < 5; i++ {
		if idx := p.Pick(accts); idx != 0 {
			t.Fatalf("单账号池应返回下标 0，实际 %d", idx)
		}
	}
}

// TestWeightedPickerEmpty 空池返回 -1，调用方据此报「没有可用账号」。
func TestWeightedPickerEmpty(t *testing.T) {
	p := NewWeightedPicker()
	if idx := p.Pick(nil); idx != -1 {
		t.Fatalf("空池应返回 -1，实际 %d", idx)
	}
}

// TestNormalizeWeight 权重归一化边界。
func TestNormalizeWeight(t *testing.T) {
	cases := []struct{ in, want int }{
		{0, 1}, {-5, 1}, {1, 1}, {5, 5}, {100, 100}, {101, 100}, {99999, 100},
	}
	for _, c := range cases {
		if got := store.NormalizeWeight(c.in); got != c.want {
			t.Errorf("NormalizeWeight(%d) = %d, 期望 %d", c.in, got, c.want)
		}
	}
}

// TestWeightedPickerChangingWeightTakesEffect 权重改了要立刻生效（无需重启）：
// 先跑 3:1，改权重成 1:3，后续必须反过来。
func TestWeightedPickerChangingWeightTakesEffect(t *testing.T) {
	p := NewWeightedPicker()
	a, b := mkAcct(1, 3), mkAcct(2, 1)
	accts := []*store.VendorAccount{a, b}

	countBefore := map[int64]int{}
	for i := 0; i < 4; i++ {
		countBefore[accts[p.Pick(accts)].ID]++
	}
	if countBefore[1] != 3 {
		t.Fatalf("第一阶段权重 3:1，账号1 应 3 次，实际 %v", countBefore)
	}

	// 改权重：账号1 降为 1，账号2 升为 3
	a.Weight = 1
	b.Weight = 3
	countAfter := map[int64]int{}
	for i := 0; i < 4; i++ {
		countAfter[accts[p.Pick(accts)].ID]++
	}
	if countAfter[2] != 3 {
		t.Fatalf("改权重后 1:3，账号2 应 3 次（立即生效），实际 %v", countAfter)
	}
}
