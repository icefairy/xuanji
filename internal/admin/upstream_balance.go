package admin

// 上游余额查询（DeepSeek 官方 GET /user/balance）。
//
// 只有地址是本机认定的 DeepSeek 官方 API（api.deepseek.com 及其国际站
// api.deepseek.ai）才提供该接口，其它上游没有此能力，前端据此决定是否显示
// 「查余额」按钮（GET /admin/upstreams 的 balance_supported 字段）。
//
// 余额结果按上游缓存到 config 表键 upstream.<name>.balance（JSON），
// 这样上游列表刷新后也能直接显示上次查询到的余额，不必每次打开页面都去打上游。

import (
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/icefairy/xuanji/internal/config"
)

// deepSeekBalanceHosts 是支持 GET /user/balance 的官方主机名集合。
// 注意：不匹配任何第三方 deepseek 中转（如 api.xxx.top），它们不是官方端点，
// 调用 /user/balance 只会得到 404/401。
var deepSeekBalanceHosts = map[string]bool{
	"api.deepseek.com": true, // 官方主站（国内）
	"api.deepseek.ai":  true, // 官方国际站
}

// deepSeekBalanceCacheTTL 余额缓存有效期：过期后列表不再展示（避免显示很久以前的数字）。
// 缓存键带查询时间，超期即视为无值；手动「查余额」不受影响。
const deepSeekBalanceCacheTTL = 24 * time.Hour

// balanceCacheMu 保护余额写库（同上游并发查询时只留最后一次结果）。
var balanceCacheMu sync.Mutex

// isDeepSeekBalanceUpstream 判断上游是否支持官方余额查询接口。
//
// 判定依据只有 base_url 的主机名（用户要求「查余额按钮根据上游地址来决定是否显示」），
// 不看名字/类型：同一个 api.deepseek.com 挂多个 key 的上游（ds / ds-zzs 等）都应支持。
func isDeepSeekBalanceUpstream(baseURL string) bool {
	raw := strings.TrimSpace(baseURL)
	if raw == "" {
		return false
	}
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return false
	}
	if deepSeekBalanceHosts[host] {
		return true
	}
	// 兼容带子域的官方端点（如 api.deepseek.com.cn 之类不存在，仅防御）
	for h := range deepSeekBalanceHosts {
		if strings.HasSuffix(host, "."+h) {
			return true
		}
	}
	return false
}

// balanceInfo 是 DeepSeek /user/balance 返回的单币种余额。
type balanceInfo struct {
	Currency        string `json:"currency"`
	TotalBalance    string `json:"total_balance"`
	GrantedBalance  string `json:"granted_balance"`
	ToppedUpBalance string `json:"topped_up_balance"`
}

// upstreamBalance 是 GET /admin/upstreams 里 balance 字段（缓存 + 查询结果）。
type upstreamBalance struct {
	OK        bool          `json:"ok"`         // 查询是否成功
	Available bool          `json:"available"`  // is_available：账户是否有余额可调用
	Currency  string        `json:"currency"`   // 主币种（CNY/USD）
	Total     string        `json:"total"`      // 总余额（含赠金）
	Granted   string        `json:"granted"`    // 赠金余额
	ToppedUp  string        `json:"topped_up"`  // 充值余额
	Details   []balanceInfo `json:"details"`    // 全部币种明细
	CheckedAt int64         `json:"checked_at"` // 查询时间（Unix 秒）
	Error     string        `json:"error"`      // 失败原因（ok=false 时有值）
}

// balanceConfigKey 返回上游余额缓存的 config 键。
func balanceConfigKey(upstreamName string) string {
	return "upstream." + upstreamName + ".balance"
}

// loadBalanceCache 读取上游余额缓存；不存在/已过期/解析失败返回 nil。
func (h *Handler) loadBalanceCache(name string) *upstreamBalance {
	if h.store == nil {
		return nil
	}
	raw, err := h.store.GetConfig(balanceConfigKey(name))
	if err != nil || strings.TrimSpace(raw) == "" {
		return nil
	}
	var b upstreamBalance
	if json.Unmarshal([]byte(raw), &b) != nil {
		return nil
	}
	if b.CheckedAt <= 0 {
		return nil
	}
	if time.Since(time.Unix(b.CheckedAt, 0)) > deepSeekBalanceCacheTTL {
		return nil
	}
	return &b
}

// saveBalanceCache 写入上游余额缓存（不触发 reload：这只是展示用数据）。
func (h *Handler) saveBalanceCache(name string, b *upstreamBalance) {
	if h.store == nil || b == nil {
		return
	}
	raw, err := json.Marshal(b)
	if err != nil {
		return
	}
	balanceCacheMu.Lock()
	defer balanceCacheMu.Unlock()
	_ = h.store.SetConfig(balanceConfigKey(name), string(raw))
}

// fetchDeepSeekBalance 直连上游 GET /user/balance 并解析结果。
//
// 路径拼接规则与 TestUpstream 一致：base_url 去掉尾部 "/"，但已以 "/v1" 结尾时
// 剥掉 /v1（余额接口在根路径 /user/balance，不在 /v1 下，2026-11-30 实测）。
func (h *Handler) fetchDeepSeekBalance(up *config.Upstream) *upstreamBalance {
	now := time.Now().Unix()
	base := strings.TrimSuffix(strings.TrimSpace(up.BaseURL), "/")
	base = strings.TrimSuffix(base, "/v1")
	target := base + "/user/balance"

	req, err := http.NewRequest(http.MethodGet, target, nil)
	if err != nil {
		return &upstreamBalance{CheckedAt: now, Error: err.Error()}
	}
	req.Header.Set("Accept", "application/json")
	if up.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+up.APIKey)
	}

	timeout := 20 * time.Second
	client := upstreamTestClient(timeout)
	resp, err := client.Do(req)
	if err != nil {
		return &upstreamBalance{CheckedAt: now, Error: "请求失败: " + err.Error()}
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 400 {
		msg := strings.TrimSpace(string(body))
		if len(msg) > 300 {
			msg = msg[:300] + "..."
		}
		return &upstreamBalance{CheckedAt: now, Error: "HTTP " + http.StatusText(resp.StatusCode) + ": " + msg}
	}

	var payload struct {
		IsAvailable  bool          `json:"is_available"`
		BalanceInfos []balanceInfo `json:"balance_infos"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return &upstreamBalance{CheckedAt: now, Error: "响应解析失败: " + err.Error()}
	}
	out := &upstreamBalance{
		OK:        true,
		Available: payload.IsAvailable,
		Details:   payload.BalanceInfos,
		CheckedAt: now,
	}
	if len(payload.BalanceInfos) > 0 {
		// 优先展示 CNY（国内账户），否则取第一条
		pick := payload.BalanceInfos[0]
		for _, bi := range payload.BalanceInfos {
			if strings.EqualFold(bi.Currency, "CNY") {
				pick = bi
				break
			}
		}
		out.Currency = pick.Currency
		out.Total = pick.TotalBalance
		out.Granted = pick.GrantedBalance
		out.ToppedUp = pick.ToppedUpBalance
	}
	return out
}

// UpstreamBalance 查询指定上游的余额（POST/GET /admin/upstreams/{name}/balance）。
//
// 只对 DeepSeek 官方端点开放（与前端按钮显示条件一致）；其它上游返回 400，
// 避免对任意地址发起额外请求。
func (h *Handler) UpstreamBalance(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	up := h.upstreamByName(name)
	if up == nil {
		writeJSONStatus(w, http.StatusNotFound, map[string]string{"error": "upstream not found"})
		return
	}
	if !isDeepSeekBalanceUpstream(up.BaseURL) {
		writeJSONStatus(w, http.StatusBadRequest,
			map[string]string{"error": "该上游地址不支持余额查询（仅 DeepSeek 官方 api.deepseek.com）"})
		return
	}
	b := h.fetchDeepSeekBalance(up)
	h.saveBalanceCache(name, b)
	writeJSON(w, map[string]any{"status": "ok", "balance": b})
}
