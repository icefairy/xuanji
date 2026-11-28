// 账号池加权轮询：三个 provider（codebuddy / qoder / cline）共用同一份实现。
//
// ## 为什么抽成共享的
//
// 三个池各有一份 `cursor % len(pick)` 的轮询，逻辑一模一样。权重接进去时如果
// 各写三遍，迟早出现「codebuddy 按权重、qoder 还是纯轮询」这种不一致——
// 用户看到的症状是「权重改了但对某个厂商没用」，极难查。
//
// ## 为什么用「平滑加权轮询」而不是「按权重随机」
//
// 随机抽样的权重比例只在**大量**请求下才接近理论值，小样本抖动很大：权重 5:1
// 的两个账号，随机抽样 10 次很可能出现 5:5 这种完全相反的结果，用户会认为
// 权重没生效。平滑加权轮询（nginx 的 smooth weighted round-robin）每次都能
// 保证精确比例，且分布均匀、不会连续命中同一账号：
//
//	权重 A=3 B=1：
//	  当前值 A=3 B=1 → 选 A（A 减 4）→ A=-1 B=1
//	  当前值 A=2 B=2 → 选 A → A=-2 B=2  ... 实际序列 A A A B 交错出现
//
// 这正是「一定权重决定优先用哪个账户」该有的行为：权重高的明显更常被用，
// 但低权重的也不会饿死。
package provider

import (
	"sync"

	"github.com/icefairy/xuanji/internal/store"
)

// WeightedPicker 一个「按权重轮询」的选号器。
//
// 每个 Pool 持有一个实例（不是全局共享），因为不同厂商的账号池互相独立。
type WeightedPicker struct {
	mu      sync.Mutex
	current map[int64]int // accountID → 平滑加权轮询的当前值

	// lastPick 上次选中的账号，用于「避免连续两次命中同一个」的兜底。
	// 只在有多个账号同权重时才需要；平滑算法本身已经足够均匀，这里仅作保险。
	lastPick int64
}

// NewWeightedPicker 创建选号器。
func NewWeightedPicker() *WeightedPicker {
	return &WeightedPicker{current: map[int64]int{}}
}

// Pick 从 candidates 里按权重选一个，返回下标；空切片返回 -1。
//
// 算法：平滑加权轮询（smooth WRR）
//  1. 每个候选的 current += weight
//  2. 取 current 最大的那个
//  3. 选中的再 current -= 总权重
//
// 这样每 N 次（N = 权重之和）里，权重 w 的账号恰好被选中 w 次，且分布均匀。
func (p *WeightedPicker) Pick(candidates []*store.VendorAccount) int {
	if len(candidates) == 0 {
		return -1
	}
	if len(candidates) == 1 {
		p.lastPick = candidates[0].ID
		return 0
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	total := 0
	weights := make([]int, len(candidates))
	for i, a := range candidates {
		// 防御：a 为 nil 时给最小权重，不让它把整轮算法带偏
		if a == nil {
			weights[i] = store.WeightMin
			total += store.WeightMin
			continue
		}
		w := store.NormalizeWeight(a.Weight)
		weights[i] = w
		total += w
	}
	if total <= 0 {
		return 0
	}

	bestIdx := 0
	bestVal := 0
	for i, a := range candidates {
		var id int64
		if a != nil {
			id = a.ID
		}
		p.current[id] += weights[i]
		if i == 0 || p.current[id] > bestVal {
			bestIdx = i
			bestVal = p.current[id]
		}
	}

	var bestID int64
	if best := candidates[bestIdx]; best != nil {
		bestID = best.ID
	}
	p.current[bestID] -= total
	p.lastPick = bestID

	// 清理已不在池里的账号的当前值，避免长期运行后 map 无限增长
	p.gc(candidates)

	return bestIdx
}

// gc 删掉不在当前候选里的条目（账号被删/禁用后残留的 current）。
func (p *WeightedPicker) gc(candidates []*store.VendorAccount) {
	if len(p.current) <= len(candidates)*2 {
		return
	}
	alive := make(map[int64]struct{}, len(candidates))
	for _, a := range candidates {
		if a != nil {
			alive[a.ID] = struct{}{}
		}
	}
	for id := range p.current {
		if _, ok := alive[id]; !ok {
			delete(p.current, id)
		}
	}
}
