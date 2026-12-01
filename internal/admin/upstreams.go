package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/icefairy/xuanji/internal/config"
	"github.com/icefairy/xuanji/internal/provider/codebuddy"
	"github.com/icefairy/xuanji/internal/provider/qoder"
	"github.com/icefairy/xuanji/internal/provider/vendor"
	"github.com/icefairy/xuanji/internal/proxy"
	"github.com/icefairy/xuanji/internal/store"
)

// Upstreams 返回上游列表。优先从数据库读取（h.store 非 nil），否则从配置读取。
func (h *Handler) Upstreams(w http.ResponseWriter, _ *http.Request) {
	if h.store != nil {
		rows, err := h.store.ListUpstreams()
		if err == nil {
			resp := make([]upstreamResponse, 0, len(rows))
			for _, u := range rows {
				models := parseStringSlice(u.Models)
				resp = append(resp, upstreamResponse{
					Name:                u.Name,
					Type:                u.Type,
					Kind:                u.Kind,
					BaseURL:             u.BaseURL,
					APIKey:              u.APIKey,
					Tier:                u.Tier,
					Priority:            u.Priority,
					Weight:              u.Weight,
					Enabled:             u.Enabled == 1,
					BillingExempt:       u.BillingExempt == 1,
					Arrears:             u.Arrears == 1,
					PerModelBilling:     h.configBool("upstream." + u.Name + ".per_model_billing"),
					ReasoningEffortOnly: h.configBool("upstream." + u.Name + ".reasoning_effort_only"),
					Vendor:              h.configString("upstream." + u.Name + ".vendor"),
					VendorEndpoint:      h.configString("upstream." + u.Name + ".vendor_endpoint"),
					FastFail:            h.fastFailState(u.Name),
					State:               string(h.hc.Status(u.Name)),
					LatencyMS:           h.hc.Latency(u.Name).Milliseconds(),
					Models:              models,
					ModelCount:          len(models),
					ModelMapping:        u.ModelMapping,
					RequestOverride:     u.RequestOverride,
					Timeout:             u.Timeout,

					BalanceSupported: isDeepSeekBalanceUpstream(u.BaseURL),
					Balance:          h.loadBalanceCache(u.Name),
				})
			}
			writeJSON(w, resp)
			return
		}
	}
	// fallback: 从静态配置读取
	resp := make([]upstreamResponse, 0, len(h.cfg.Upstreams))
	for _, up := range h.cfg.Upstreams {
		mm, _ := json.Marshal(up.ModelMapping)
		resp = append(resp, upstreamResponse{
			Name:                up.Name,
			Type:                up.Type,
			Kind:                up.Kind,
			BaseURL:             up.BaseURL,
			APIKey:              up.APIKey,
			Tier:                up.Tier,
			Priority:            up.Priority,
			Weight:              up.Weight,
			Enabled:             up.Enabled,
			BillingExempt:       false,
			Arrears:             false,
			PerModelBilling:     up.PerModelBilling,
			ReasoningEffortOnly: up.ReasoningEffortOnly,
			Vendor:              up.Vendor,
			VendorEndpoint:      up.VendorEndpoint,
			FastFail:            h.fastFailState(up.Name),
			State:               string(h.hc.Status(up.Name)),
			LatencyMS:           h.hc.Latency(up.Name).Milliseconds(),
			Models:              up.Models,
			ModelCount:          len(up.Models),
			ModelMapping:        string(mm),

			BalanceSupported: isDeepSeekBalanceUpstream(up.BaseURL),
			Balance:          h.loadBalanceCache(up.Name),
		})
	}
	writeJSON(w, resp)
}

// upstreamEnabled 返回上游是否启用；未找到时返回 false（视为异常）。
func (h *Handler) upstreamEnabled(name string) bool {
	if h.cfg == nil {
		return false
	}
	for i := range h.cfg.Upstreams {
		if h.cfg.Upstreams[i].Name == name {
			return h.cfg.Upstreams[i].Enabled
		}
	}
	return false
}

// upstreamTierWeight 返回上游的 tier 权重（0=free, 1=subscription, 2=payg）；未找到时返回 3（最低优先级）。
func (h *Handler) upstreamTierWeight(name string) int {
	if h.cfg == nil {
		return 3
	}
	for i := range h.cfg.Upstreams {
		if h.cfg.Upstreams[i].Name == name {
			return h.cfg.Upstreams[i].TierWeight()
		}
	}
	return 3
}

// upstreamWeight 返回上游的 weight；未找到时返回 0。
func (h *Handler) upstreamWeight(name string) int {
	if h.cfg == nil {
		return 0
	}
	for i := range h.cfg.Upstreams {
		if h.cfg.Upstreams[i].Name == name {
			return h.cfg.Upstreams[i].Weight
		}
	}
	return 0
}

// ruleFastFail 返回 rule 每个上游在指定模型下的黑名单状态（nil 表示未启用 fastfail）。
func (h *Handler) ruleFastFail(model string, upstreams []string) []bool {
	if h.ff == nil {
		return nil
	}
	out := make([]bool, len(upstreams))
	for i, name := range upstreams {
		out[i] = h.ff.IsBlacklisted(name, model)
	}
	return out
}

// ruleEnabled 返回 rule 每个上游的启用状态（nil 表示配置缺失，前端按未知处理）。
func (h *Handler) ruleEnabled(upstreams []string) []bool {
	if h.cfg == nil {
		return nil
	}
	out := make([]bool, len(upstreams))
	for i, name := range upstreams {
		out[i] = h.upstreamEnabled(name)
	}
	return out
}

// CreateUpstream 添加上游（POST /admin/upstreams）。
func (h *Handler) CreateUpstream(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		writeJSON(w, map[string]string{"error": "invalid request: " + err.Error()})
		return
	}
	var req store.UpstreamRow
	if err := json.Unmarshal(body, &req); err != nil {
		writeJSON(w, map[string]string{"error": "invalid request: " + err.Error()})
		return
	}
	// enabled 显式传入时按传入值，未传默认启用（CreateUpstream 内部处理）
	var raw map[string]json.RawMessage
	if json.Unmarshal(body, &raw) == nil {
		if v, ok := raw["enabled"]; ok {
			var e int
			if json.Unmarshal(v, &e) == nil {
				req.EnabledPtr = &e
			}
		}
		if v, ok := raw["billing_exempt"]; ok {
			var b int
			if json.Unmarshal(v, &b) == nil {
				req.BillingExemptPtr = &b
			}
		}
	}
	if err := validateModelMappingJSON(req.ModelMapping); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		writeJSON(w, map[string]string{"error": err.Error()})
		return
	}
	if err := h.store.CreateUpstream(&req); err != nil {
		writeJSON(w, map[string]string{"error": err.Error()})
		return
	}
	// vendor / vendor_endpoint（config 表键，upstreams 表无此列）：新增时一并落库，
	// 否则新建账号池型上游（codebuddy/cline/qoder）时无从配置厂商标识。
	if h.store != nil {
		if s := strings.TrimSpace(req.Vendor); s != "" {
			_ = h.store.SetConfig("upstream."+req.Name+".vendor", s)
		}
		if s := strings.TrimSpace(req.VendorEndpoint); s != "" {
			_ = h.store.SetConfig("upstream."+req.Name+".vendor_endpoint", s)
		}
	}
	if h.reload != nil {
		h.reload()
	}
	writeJSON(w, req)
}

// validateModelMappingJSON 校验 model_mapping 是否为合法 JSON 对象（空串=允许清空）。
//
// 为什么必须在写入前拦截（2026-09-14 实测事故）：admin 表单把 model_mapping 当自由
// 文本框（placeholder='{"简单名":"上游真实模型名"}'），后端原本把它当不透明字符串直接
// 落库。用户漏写一个逗号（`"chat":"X""asr":"Y"`）就把映射表写坏；config.LoadFromDB
// 的 json.Unmarshal 在语法错误时 **不会部分填充**（实测 err != nil 且 len(map)==0），
// 该上游全部模型映射静默丢失 → 请求把客户端短名原样透传 → 上游回 400
// "Model does not exist"（当天 87 例，且被误当成上游故障拉黑）。
func validateModelMappingJSON(mm string) error {
	mm = strings.TrimSpace(mm)
	if mm == "" {
		return nil
	}
	var obj map[string]string
	if err := json.Unmarshal([]byte(mm), &obj); err != nil {
		return fmt.Errorf("model_mapping 不是合法 JSON 对象，已拒绝保存（请检查引号/逗号）: %w", err)
	}
	return nil
}

// UpdateUpstream 更新上游（PUT /admin/upstreams/{name}）。
func (h *Handler) UpdateUpstream(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	body, err := io.ReadAll(r.Body)
	if err != nil {
		writeJSON(w, map[string]string{"error": "invalid request: " + err.Error()})
		return
	}
	var req store.UpstreamRow
	if err := json.Unmarshal(body, &req); err != nil {
		writeJSON(w, map[string]string{"error": "invalid request: " + err.Error()})
		return
	}
	// 名称保护：body 未带 name 时用路径里的 name，避免被空串清空
	if strings.TrimSpace(req.Name) == "" {
		req.Name = name
	}
	// enabled 字段显式传入（含 false/0）时才允许改启停状态；
	// 未传时保持原值，避免编辑表单漏传导致上游被误禁用。
	var raw map[string]json.RawMessage
	if json.Unmarshal(body, &raw) == nil {
		if v, ok := raw["enabled"]; ok {
			var e int
			if json.Unmarshal(v, &e) == nil {
				req.EnabledPtr = &e
			}
		}
		// billing_exempt 同样：显式传入（含 false/0）才允许改，未传保持原值。
		if v, ok := raw["billing_exempt"]; ok {
			var b int
			if json.Unmarshal(v, &b) == nil {
				req.BillingExemptPtr = &b
			}
		}
		// timeout 同样：显式传入（含 0=跟随全局）才允许改，未传（旧客户端）保持原值。
		if v, ok := raw["timeout"]; ok {
			var t int
			if json.Unmarshal(v, &t) == nil {
				req.TimeoutPtr = &t
				req.Timeout = t
			}
		}
		// kind 同样：显式传入（含空串=回默认 chat）才允许改，未传（旧客户端）保持原值。
		if v, ok := raw["kind"]; ok {
			var k string
			if json.Unmarshal(v, &k) == nil {
				req.KindPtr = &k
				req.Kind = k
			}
		}
		// 部分更新语义：store.UpdateUpstream 是全列覆盖 UPDATE，raw 未出现的字段
		// 必须以 DB 旧行回填，否则稀疏 PUT（如只传 per_model_billing 开关）会把
		// base_url/api_key/models/model_mapping 等核心配置清成零值
		// （2026-08-27 实测清空硅基流动上游的事故）。显式传入新值仍可正常修改。
		if h.store != nil {
			if old, gerr := h.store.GetUpstream(name); gerr == nil {
				has := func(k string) bool { _, ok := raw[k]; return ok }
				if !has("type") {
					req.Type = old.Type
				}
				if !has("kind") {
					req.Kind = old.Kind
				}
				if !has("base_url") {
					req.BaseURL = old.BaseURL
				}
				if !has("api_key") {
					req.APIKey = old.APIKey
				}
				if !has("tier") {
					req.Tier = old.Tier
				}
				if !has("priority") {
					req.Priority = old.Priority
				}
				if !has("weight") {
					req.Weight = old.Weight
				}
				if !has("models") {
					req.Models = old.Models
				}
				if !has("model_mapping") {
					req.ModelMapping = old.ModelMapping
				}
				if !has("request_override") {
					req.RequestOverride = old.RequestOverride
				}
				if !has("enabled") {
					req.EnabledPtr = &old.Enabled
				}
				if !has("billing_exempt") {
					req.BillingExemptPtr = &old.BillingExempt
				}
				if !has("timeout") {
					req.TimeoutPtr = &old.Timeout
					req.Timeout = old.Timeout
				}
			}
		}
		// vendor / vendor_endpoint 厂商账号池标识与后端地址（upstreams 表无此列，
		// 存 config 表键 upstream.<name>.vendor[_endpoint]）。
		// 与 per_model_billing 同模式：显式传入才改，未传保持原值（空串表示清空该键）。
		if h.store != nil {
			if v, ok := raw["vendor"]; ok {
				var s string
				_ = json.Unmarshal(v, &s)
				s = strings.TrimSpace(s)
				if s == "" {
					_ = h.store.DeleteConfig("upstream." + name + ".vendor")
				} else {
					_ = h.store.SetConfig("upstream."+name+".vendor", s)
				}
			}
			if v, ok := raw["vendor_endpoint"]; ok {
				var s string
				_ = json.Unmarshal(v, &s)
				s = strings.TrimSpace(s)
				if s == "" {
					_ = h.store.DeleteConfig("upstream." + name + ".vendor_endpoint")
				} else {
					_ = h.store.SetConfig("upstream."+name+".vendor_endpoint", s)
				}
			}
		}
		// per_model_billing 模型独立计费开关：存 config 表键 upstream.<name>.per_model_billing
		// （upstreams 表无此列）。显式传入才改；兼容 bool 与 0/1 数字（Vue 表单传 1/0）；
		// 未传保持原值。
		if v, ok := raw["per_model_billing"]; ok && h.store != nil {
			var bb bool
			if err := json.Unmarshal(v, &bb); err != nil {
				var n int
				if err2 := json.Unmarshal(v, &n); err2 == nil {
					bb = n != 0
				}
			}
			val := "0"
			if bb {
				val = "1"
			}
			_ = h.store.SetConfig("upstream."+name+".per_model_billing", val)
		}
		// reasoning_effort_only：上游只认标准 reasoning_effort、不认 thinking 等方言字段
		// （AMD Radeon 等严格校验端点）。存 config 表键，显式传入才改。
		if v, ok := raw["reasoning_effort_only"]; ok && h.store != nil {
			var bb bool
			if err := json.Unmarshal(v, &bb); err != nil {
				var n int
				if err2 := json.Unmarshal(v, &n); err2 == nil {
					bb = n != 0
				}
			}
			val := "0"
			if bb {
				val = "1"
			}
			_ = h.store.SetConfig("upstream."+name+".reasoning_effort_only", val)
		}
	}
	// model_mapping 必须是合法 JSON 对象才能落库（拒绝必须早于 UPDATE，否则会把 DB 中
	// 已有的好配置覆盖成坏值）。2026-09-14 实测事故：admin 表单是自由文本框，用户漏写一个
	// 逗号（`"chat":"X""asr":"Y"`）就把映射表写坏；config.LoadFromDB 的 json.Unmarshal
	// 语法错误时整个 map 为空（非部分填充），该上游**全部**模型映射静默丢失，
	// 请求随后把客户端短名原样透传，上游回 400 "Model does not exist"。
	if mm := strings.TrimSpace(req.ModelMapping); mm != "" {
		if err := validateModelMappingJSON(mm); err != nil {
			// 非 200 才会让前端 api() 弹出「请求失败: ...」（前端 catch 分支）
			w.WriteHeader(http.StatusBadRequest)
			writeJSON(w, map[string]string{"error": err.Error()})
			return
		}
	}
	if err := h.store.UpdateUpstream(name, &req); err != nil {
		writeJSON(w, map[string]string{"error": err.Error()})
		return
	}
	if h.reload != nil {
		h.reload()
	}
	writeJSON(w, req)
}

// ToggleUpstream 切换上游启用/禁用（PUT /admin/upstreams/{name}/toggle）。
// 禁用的上游不参与转发路由（selectCandidates 过滤），立即生效（触发 reload）。
func (h *Handler) ToggleUpstream(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if h.store == nil {
		writeJSON(w, map[string]string{"error": "store not available"})
		return
	}
	up, err := h.store.GetUpstream(name)
	if err != nil {
		writeJSON(w, map[string]string{"error": "upstream not found"})
		return
	}
	enabled := 1
	if up.Enabled == 1 {
		enabled = 0
	}
	if err := h.store.SetUpstreamEnabled(name, enabled); err != nil {
		writeJSON(w, map[string]string{"error": err.Error()})
		return
	}
	if h.reload != nil {
		if err := h.reload(); err != nil {
			writeJSON(w, map[string]string{"error": err.Error()})
			return
		}
	}
	writeJSON(w, map[string]any{"status": "ok", "enabled": enabled == 1})
}

// DeleteUpstream 删除上游（DELETE /admin/upstreams/{name}）。
func (h *Handler) DeleteUpstream(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if h.store == nil {
		writeJSONStatus(w, http.StatusServiceUnavailable, map[string]string{"error": "store 不可用"})
		return
	}
	if err := h.store.DeleteUpstream(name); err != nil {
		writeJSON(w, map[string]string{"error": err.Error()})
		return
	}
	if h.reload != nil {
		h.reload()
	}
	writeJSON(w, map[string]string{"status": "deleted"})
}

// batchDeleteRequest 是批量删除的请求体（上游名或配置键列表）。
type batchDeleteRequest struct {
	Names []string `json:"names"`
}

// BatchDeleteUpstreams 批量删除上游（POST /admin/upstreams/batch-delete）。
// 单事务完成，级联清理与单条删除一致（见 store.DeleteUpstreams），统计只重算一次。
// 删除前要求调用方确认，删除后触发一次热重载。
func (h *Handler) BatchDeleteUpstreams(w http.ResponseWriter, r *http.Request) {
	if h.store == nil {
		writeJSONStatus(w, http.StatusServiceUnavailable, map[string]string{"error": "store 不可用"})
		return
	}
	var req batchDeleteRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONStatus(w, http.StatusBadRequest, map[string]string{"error": "invalid request"})
		return
	}
	if len(req.Names) == 0 {
		writeJSONStatus(w, http.StatusBadRequest, map[string]string{"error": "names 不能为空"})
		return
	}
	n, err := h.store.DeleteUpstreams(req.Names)
	if err != nil {
		writeJSONStatus(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if n > 0 && h.reload != nil {
		if err := h.reload(); err != nil {
			slog.Warn("批量删除上游后热重载失败", "deleted", n, "error", err)
		}
	}
	writeJSON(w, map[string]any{"status": "deleted", "deleted": n, "requested": len(req.Names)})
}

// ruleHealthState 返回 rule 每个上游的健康检查状态（nil 表示未启用健康检查）。
func (h *Handler) ruleHealthState(upstreams []string) []string {
	if h.hc == nil {
		return nil
	}
	out := make([]string, len(upstreams))
	for i, name := range upstreams {
		out[i] = string(h.hc.Status(name))
	}
	return out
}

// sortUpstreamsJSON 解析规则上游列表（JSON 数组字符串），按路由优先级排序后重新序列化。
// 排序规则与 selectCandidates 一致：tier 升序（free→subscription→payg）→ 同 tier 内 weight 降序。
// 兼容两种输入：JSON 数组字符串（"[\"a\",\"b\"]"）与逗号分隔字符串（"a,b"），
// 逗号串会先转成 JSON 数组再排序入库，避免 DB 存入非法 JSON 导致加载时规则失效（404）。
// 解析失败时原样返回，不阻断保存。
func (h *Handler) sortUpstreamsJSON(s string) string {
	var ups []string
	if err := json.Unmarshal([]byte(s), &ups); err != nil {
		// 非 JSON 数组：尝试按逗号拆分（兼容 "a,b" 旧式/直觉式输入）
		trimmed := strings.TrimSpace(s)
		if trimmed != "" {
			parts := strings.Split(trimmed, ",")
			ups = make([]string, 0, len(parts))
			for _, p := range parts {
				if p = strings.TrimSpace(p); p != "" {
					ups = append(ups, p)
				}
			}
		}
		if len(ups) == 0 {
			return s
		}
	}
	sorted, _, _, _ := sortRuleUpstreams(ups, nil, nil, nil, h)
	out, err := json.Marshal(sorted)
	if err != nil {
		return s
	}
	return string(out)
}

// CloneUpstream 克隆上游：读取原上游配置，改名称和 API key 后创建（POST /admin/upstreams/{name}/clone）。
func (h *Handler) CloneUpstream(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if h.store == nil {
		writeJSON(w, map[string]string{"error": "store not available"})
		return
	}
	orig, err := h.store.GetUpstream(name)
	if err != nil {
		writeJSON(w, map[string]string{"error": "upstream not found: " + err.Error()})
		return
	}
	var req struct {
		Name   string `json:"name"`
		APIKey string `json:"api_key"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, map[string]string{"error": "invalid request: " + err.Error()})
		return
	}
	if req.Name == "" {
		writeJSON(w, map[string]string{"error": "new name is required"})
		return
	}
	clone := *orig
	clone.Name = req.Name
	if req.APIKey != "" {
		clone.APIKey = req.APIKey
	}
	// 保留原上游的启用状态与计费豁免状态（克隆语义）
	clone.EnabledPtr = &clone.Enabled
	clone.BillingExemptPtr = &clone.BillingExempt
	if err := h.store.CreateUpstream(&clone); err != nil {
		writeJSON(w, map[string]string{"error": err.Error()})
		return
	}
	if h.reload != nil {
		h.reload()
	}
	writeJSON(w, clone)
}

// UpstreamModels 从上游拉取全部模型（GET /admin/upstreams/{name}/models）。
// 用该上游自己的 api_key 调用 {base_url}/models，返回原始模型名列表。
//
// 例外：Qoder 类账号池上游没有 /models 端点（实测 404），模型清单只存在于
// 客户端本地目录，因此走专门的目录路径（见 qoderUpstreamModels）。
func (h *Handler) UpstreamModels(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	up := h.upstreamByName(name)
	if up == nil {
		writeJSON(w, map[string]string{"error": "upstream not found"})
		return
	}

	// Qoder 没有标准 /models 端点，用官方目录（或内置兑底清单）。
	if up.IsQoder() {
		h.qoderUpstreamModels(w, up)
		return
	}
	// CodeBuddy 系（含国内版/国际版、历史 workbuddy 标识）也没有 /models 端点
	// （实测 404），模型清单只存在于官方客户端内置产品配置，用内置兜底清单。
	if up.IsWorkbuddy() || up.IsCodeBuddy() {
		h.codebuddyUpstreamModels(w, up)
		return
	}

	base := strings.TrimSuffix(up.BaseURL, "/")
	target := base + "/models"

	httpReq, err := http.NewRequest(http.MethodGet, target, nil)
	if err != nil {
		writeJSON(w, map[string]string{"error": err.Error()})
		return
	}
	// 鉴权头按上游协议区分：Gemini 用 x-goog-api-key，其余用 Bearer。
	if up.IsGemini() {
		httpReq.Header.Set("x-goog-api-key", up.APIKey)
	} else if up.APIKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+up.APIKey)
	}

	client := upstreamTestClient(upstreamTestTimeoutFor(up, h.cfg))
	resp, err := client.Do(httpReq)
	if err != nil {
		writeJSON(w, map[string]string{"error": "请求失败: " + err.Error()})
		return
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 400 {
		writeJSON(w, map[string]any{"error": fmt.Sprintf("上游返回 HTTP %d: %s", resp.StatusCode, truncateStr(string(respBody), 200))})
		return
	}

	var models []string
	if up.IsGemini() {
		// Gemini 格式：{"models":[{"name":"models/gemini-2.0-flash",...}]}，name 带 models/ 前缀。
		var gdata struct {
			Models []struct {
				Name string `json:"name"`
			} `json:"models"`
		}
		if err := json.Unmarshal(respBody, &gdata); err != nil {
			writeJSON(w, map[string]string{"error": "解析响应失败: " + err.Error()})
			return
		}
		for _, m := range gdata.Models {
			id := strings.TrimPrefix(m.Name, "models/")
			if id != "" {
				models = append(models, id)
			}
		}
	} else {
		// OpenAI 兼容格式：{"data":[{"id":"...",...}]}
		var data struct {
			Data []struct {
				ID string `json:"id"`
			} `json:"data"`
		}
		if err := json.Unmarshal(respBody, &data); err != nil {
			writeJSON(w, map[string]string{"error": "解析响应失败: " + err.Error()})
			return
		}
		for _, m := range data.Data {
			if m.ID != "" {
				models = append(models, m.ID)
			}
		}
	}
	writeJSON(w, map[string]any{"status": "ok", "models": models, "count": len(models)})
}

// qoderUpstreamModels 处理 Qoder 上游的「获取模型列表」。
//
// 为什么要单独一条路径：Qoder 没有 OpenAI 风格的 GET /models（api2/api3/openapi
// 实测全部 404），模型清单只存在于客户端本地目录：qodercli 把服务端下发的目录缓存在
// ~/.qoder/.models/{uid}/catalog-v6（QMC v1 加密）。因此分两级：
//  1. 能读到并解密目录 → 返回官方真实清单（最准，含显示名与是否免费）
//  2. 读不到（如机器上没装 qodercli）→ 返回内置兑底清单（key 稳定，够配路由）
//
// 注意：本接口供管理界面选模型用，**不是转发路径**；账号池里有账号不代表本机装了
// qodercli，所以第 2 级兑底是必需而不是可选项。
func (h *Handler) qoderUpstreamModels(w http.ResponseWriter, up *config.Upstream) {
	pool, _ := h.vendorPoolFor(up.Vendor).(*qoder.Pool)
	if pool != nil {
		// 本机已登录时，用目录里的 uid 解密（目录按 uid 隔离）。
		if cred, _, err := pool.Client().LoadCredential(""); err == nil && cred.UID != "" {
			if catalog, cerr := pool.Client().LoadCatalog(cred.UID, ""); cerr == nil {
				writeJSONStatus(w, http.StatusOK, qoderModelsPayload(catalog, "catalog",
					"来自本机 qodercli 的官方模型目录"))
				return
			}
		}
	}

	catalog := qoder.BuiltinCatalog()
	writeJSONStatus(w, http.StatusOK, qoderModelsPayload(catalog, "builtin",
		"Qoder 无 /models 端点，本机读不到官方目录，已回退内置清单"))
}

// qoderModelsPayload 组装模型列表响应。
//
// 除了 models（上游真实 key），还返回 aliases 与 suggested_mapping：
// 上游的 model key 是 qfmodel/smodel 这类内部代号，直接拿去做模型名没法看；
// 目录里其实带着真实名称（Qwen3.8-Flash/Sonus），因此给出「友好名 → key」的建议映射，
// 前端优先用它填充 model_mapping，客户端里看到的便是 qoder-qwen3.8-flash。
func qoderModelsPayload(catalog []qoder.CatalogModel, source, note string) map[string]any {
	models := make([]string, 0, len(catalog))
	aliases := make(map[string]string, len(catalog))
	for _, m := range catalog {
		models = append(models, m.Key)
		if a := qoder.AliasFor(m); a != "" {
			aliases[m.Key] = a
		}
	}
	return map[string]any{
		"status": "ok", "models": models, "count": len(models),
		"aliases":           aliases,
		"suggested_mapping": qoder.SuggestedMapping(catalog),
		"source":            source, "note": note,
	}
}

// codebuddyUpstreamModels 处理 CodeBuddy 系上游的「获取模型列表」。
//
// CodeBuddy（国内版/国际版同源）没有 OpenAI 风格的 GET /models（实测 404），
// 模型清单只存在于官方客户端内置的产品配置，服务器不下发可拉取的目录。
// 因此直接返回内置兜底清单（key 即上游真实模型名，稳定可配路由）。
func (h *Handler) codebuddyUpstreamModels(w http.ResponseWriter, up *config.Upstream) {
	catalog := codebuddy.BuiltinCatalog()
	writeJSONStatus(w, http.StatusOK, codebuddyModelsPayload(catalog, "builtin",
		"CodeBuddy 无 /models 端点，按官方客户端内置产品配置返回模型清单"))
}

// codebuddyModelsPayload 组装 CodeBuddy 模型列表响应。
//
// 模型 key 本身就是可读名（gpt-5.6-luna / glm-5.3 等），无需像 Qoder
// 那样做代号→真名映射；但仍返回 models/aliases/suggested_mapping 同构结构，兼容
// 前端「按建议映射填充 model_mapping」的现有逻辑。
func codebuddyModelsPayload(catalog []codebuddy.CatalogModel, source, note string) map[string]any {
	models := make([]string, 0, len(catalog))
	aliases := make(map[string]string, len(catalog))
	for _, m := range catalog {
		models = append(models, m.Key)
		if a := codebuddy.AliasFor(m); a != "" {
			aliases[m.Key] = a
		}
	}
	return map[string]any{
		"status": "ok", "models": models, "count": len(models),
		"aliases":           aliases,
		"suggested_mapping": codebuddy.SuggestedMapping(catalog),
		"source":            source, "note": note,
	}
}

// TestUpstream 直接使用上游自己的 API Key 测试（POST /admin/upstreams/{name}/test）。
// 绕过网关路由，直连该上游的 /v1/chat/completions，验证 key 与模型可用性。
//
// 例外：账号池类型上游（CodeBuddy 等，up.UsesVendorPool()）的凭证不是单个 API Key，
// 而是池里各账号的 OAuth accessToken。这类上游必须走 pool.Forward() 复用真实转发链路，
// 否则用 up.APIKey 直连官方端点只会被拦成 401（2026-09-17 实测）。
func (h *Handler) TestUpstream(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	up := h.upstreamByName(name)
	if up == nil {
		writeJSON(w, map[string]string{"error": "upstream not found"})
		return
	}

	var req struct {
		Model           string `json:"model"`
		Content         string `json:"content"`
		MaxTokens       int    `json:"max_tokens"`
		ReasoningEffort string `json:"reasoning_effort"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	if req.Model == "" {
		req.Model = "deepseek-v4-flash"
	}
	if req.Content == "" {
		req.Content = "你好，请用一句话回复"
	}
	if req.MaxTokens <= 0 {
		req.MaxTokens = 512
	}

	// 应用 model_mapping：把客户端简单名还原为上游真实模型名
	realModel := req.Model
	if len(up.ModelMapping) > 0 {
		if v, ok := up.ModelMapping[req.Model]; ok && v != "" {
			realModel = v
			// 竖线多模型映射(如 "mimo-v2.5-free|hy3-free")：测试仅取第一个真实模型，
			// 与真实转发路径 router.MapModel 的随机选择保持语义一致，避免把含 "|" 的串发给上游。
			if i := strings.Index(realModel, "|"); i >= 0 {
				realModel = realModel[:i]
			}
		}
	}

	// 构造直连请求体（用还原后的真实模型名）
	body := map[string]any{
		"model":      realModel,
		"messages":   []map[string]string{{"role": "user", "content": req.Content}},
		"max_tokens": req.MaxTokens,
	}
	// 思考等级：非空时随测试请求带上（auto/自动=不传；none 也透传以便关闭思考）
	if req.ReasoningEffort != "" && req.ReasoningEffort != "auto" {
		body["reasoning_effort"] = req.ReasoningEffort
	}
	payload, _ := json.Marshal(body)

	// 账号池类型上游：凭证在池里，不能走下面的 APIKey 直连。
	if up.UsesVendorPool() {
		h.testUpstreamViaVendorPool(w, r, up, req.Model, payload)
		return
	}

	// opencode（Zen）上游：免费层有客户端身份闸门（stream + tools 声明 + opencode
	// 身份头，见 proxy/opencode.go）。通用直连路径只设 Authorization，必然被
	// 403 FreeTierError —— 与线上转发路径行为不一致，会误导成「key 失效」。
	// 这里复用转发路径的同一组闸门函数补齐，并把上游 SSE 聚合回非流式响应
	// （闸门要求 stream=true，而上游返回的是 SSE 流）。
	if proxy.IsOpencode(up) {
		h.testUpstreamOpencode(w, r, up, payload, req.Model)
		return
	}

	base := strings.TrimSuffix(up.BaseURL, "/")
	target := base + "/chat/completions"

	httpReq, err := http.NewRequest(http.MethodPost, target, bytes.NewReader(payload))
	if err != nil {
		writeJSON(w, map[string]string{"error": err.Error()})
		return
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if up.APIKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+up.APIKey)
	}

	client := upstreamTestClient(upstreamTestTimeoutFor(up, h.cfg))
	started := time.Now()
	resp, err := client.Do(httpReq)
	if err != nil {
		writeJSON(w, map[string]any{
			"error":       "请求失败: " + err.Error(),
			"duration_ms": time.Since(started).Milliseconds(),
		})
		return
	}
	defer resp.Body.Close()
	// 首字节时间（Do 返回即收到响应头）
	ttfbMs := time.Since(started).Milliseconds()
	respBody, _ := io.ReadAll(resp.Body)
	totalMs := time.Since(started).Milliseconds()

	if resp.StatusCode >= 400 {
		writeJSON(w, map[string]any{
			"status":      "fail",
			"code":        resp.StatusCode,
			"error":       string(respBody),
			"duration_ms": totalMs,
			"ttfb_ms":     ttfbMs,
		})
		return
	}
	// 200 但内容是空完成（思考型模型 max_tokens 不足被截断）：HTTP 正常不代表响应有效
	warning := ""
	if proxy.IsEmptyCompletion(respBody) {
		warning = "⚠ 响应内容为空：疑似思考型模型（商汤日日新等默认开启思考）max_tokens 不足，思考未完成即被截断（finish_reason=length）。请调大 max_tokens（如 512+）或检查模型思考模式。"
	}
	// 欠费恢复：测试通过（HTTP <400，含空完成警告——模型可达性已验证）时清除欠费标记。
	// 粒度与标记一致：per_model_billing 上游仅清该模型的模型级欠费记录；
	// 其它上游清上游级 arrears。用户充值后无需重启/改库：标记清除 + 热重载立即恢复。
	if h.store != nil {
		cleared := false
		if up.PerModelBilling && h.store.IsModelArrearRecorded(name, req.Model) {
			if err := h.store.ClearModelArrears(name, req.Model); err == nil {
				cleared = true
				if h.px != nil {
					h.px.ClearModelArrearCache(name, req.Model)
				}
			}
		} else if up.Arrears {
			if err := h.store.SetUpstreamArrears(name, 0); err == nil {
				cleared = true
			}
		}
		if cleared {
			slog.Info("upstream arrear cleared via test", "upstream", name, "model", req.Model)
			if h.reload != nil {
				_ = h.reload()
			}
		}
	}
	writeJSON(w, map[string]any{
		"status":      "ok",
		"body":        json.RawMessage(respBody),
		"warning":     warning,
		"duration_ms": totalMs,
		"ttfb_ms":     ttfbMs,
	})
}

// testUpstreamOpencode 测试 opencode（Zen）上游。
//
// 为什么不能走上面的通用直连路径：opencode 免费层有「客户端身份」闸门
// （stream=true + tools 声明 read/shell + opencode 身份头，见 proxy/opencode.go），
// 缺一即 403 FreeTierError。转发路径由 applyOpencodeGate/setOpencodeHeaders 补齐，
// 通用测试路径漏了，于是同一个 key 转发正常、测试却 403（2026-09-28 用户报告）。
//
// 这里复用转发路径的同一组函数，闸门规则只维护一处；上游只接受流式，
// 因此把返回的 SSE 聚合回 chat.completion 供前端展示。
func (h *Handler) testUpstreamOpencode(
	w http.ResponseWriter,
	r *http.Request,
	up *config.Upstream,
	payload []byte,
	clientModel string,
) {
	name := up.Name
	target := strings.TrimSuffix(up.BaseURL, "/") + "/chat/completions"

	// 闸门条件①②：强制 stream=true 并补齐 tools 桩（客户端要的是非流式，
	// 但上游只认流式，响应在下面聚合回非流式）。
	body, _ := proxy.ApplyOpencodeGate(payload, false)

	httpReq, err := http.NewRequestWithContext(r.Context(), http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		writeJSON(w, map[string]string{"error": err.Error()})
		return
	}
	httpReq.Header.Set("Content-Type", "application/json")
	// 闸门条件③：身份头（UA + x-opencode-session），并设置凭证（未配 key 时匿名 public）。
	proxy.SetOpencodeAuth(httpReq, up)
	proxy.SetOpencodeHeaders(httpReq, proxy.OpencodeSessionID(r))

	client := upstreamTestClient(upstreamTestTimeoutFor(up, h.cfg))
	started := time.Now()
	resp, err := client.Do(httpReq)
	if err != nil {
		writeJSON(w, map[string]any{
			"error":       "请求失败: " + err.Error(),
			"duration_ms": time.Since(started).Milliseconds(),
		})
		return
	}
	defer resp.Body.Close()
	ttfbMs := time.Since(started).Milliseconds()
	respBody, _ := io.ReadAll(resp.Body)
	totalMs := time.Since(started).Milliseconds()

	if resp.StatusCode >= 400 {
		writeJSON(w, map[string]any{
			"status":      "fail",
			"code":        resp.StatusCode,
			"error":       string(respBody),
			"duration_ms": totalMs,
			"ttfb_ms":     ttfbMs,
		})
		return
	}

	// SSE → chat.completion：前端 testUpstream 解析 choices[0].message.content。
	if agg, _ := vendor.AggregateSSEToCompletion(respBody); len(agg) > 0 {
		respBody = agg
	}

	// 欠费恢复：与通用测试路径语义一致（测试可达即清标记）。
	if h.store != nil && up.Arrears {
		if err := h.store.SetUpstreamArrears(name, 0); err == nil {
			slog.Info("upstream arrear cleared via test", "upstream", name, "model", clientModel)
			if h.reload != nil {
				_ = h.reload()
			}
		}
	}

	writeJSON(w, map[string]any{
		"status":      "ok",
		"body":        json.RawMessage(respBody),
		"warning":     "",
		"duration_ms": totalMs,
		"ttfb_ms":     ttfbMs,
	})
}

// testUpstreamViaVendorPool 测试账号池类型上游（CodeBuddy 等）。
//
// 与上面的 APIKey 直连路径的区别：凭证来自账号池（每个账号各自的 OAuth accessToken），
// 端点是厂商原生路径（CodeBuddy 为 /v2/chat/completions）。因此直接复用
// pool.Forward()，让测试与线上转发走完全相同的链路（含选号、令牌刷新、换号重试）。
//
// payload 是已应用 model_mapping 的请求体；clientModel 用于欠费标记清除（与转发路径一致）。
func (h *Handler) testUpstreamViaVendorPool(
	w http.ResponseWriter,
	r *http.Request,
	up *config.Upstream,
	clientModel string,
	payload []byte,
) {
	name := up.Name
	vendor := up.Vendor
	if vendor == "" && up.IsCodeBuddy() {
		vendor = "codebuddy" // 与 registerVendorPools 的兜底保持一致
	}

	pool := h.vendorPoolFor(vendor)
	if pool == nil {
		// 不退化用 APIKey 裸直连：那只会拿回误导性的 401，让人以为是账号失效。
		hint := fmt.Sprintf("账号池未初始化：请确认已配置 upstream.%s.vendor=%s，然后重启服务（账号池在启动时建立，热重载不会重建）", name, vendor)
		writeJSON(w, map[string]any{"status": "fail", "error": hint})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), upstreamTestTimeoutFor(up, h.cfg))
	defer cancel()

	started := time.Now()
	res, ferr := pool.Forward(ctx, codebuddy.ForwardOptions{
		Body:    payload,
		Stream:  false, // 非流式：由池内聚合 SSE → chat.completion，便于前端直接展示
		Timeout: int(upstreamTestTimeoutFor(up, h.cfg).Seconds()),
	})
	if ferr != nil {
		writeJSON(w, map[string]any{
			"status":      "fail",
			"error":       "账号池转发失败: " + ferr.Error(),
			"duration_ms": time.Since(started).Milliseconds(),
		})
		return
	}
	if res.Stream != nil {
		defer res.Stream.Close()
	}
	totalMs := time.Since(started).Milliseconds()
	via := fmt.Sprintf("%s（第 %d 次尝试）", res.AccountName, res.Attempts)

	if res.Status >= 400 {
		writeJSON(w, map[string]any{
			"status":      "fail",
			"code":        res.Status,
			"error":       string(res.Body),
			"via_account": via,
			"duration_ms": totalMs,
			"ttfb_ms":     totalMs,
		})
		return
	}

	// 账号池会返回聚合好的标准 chat.completion（可能为空完成：thinking 吃光 max_tokens）
	warning := ""
	if proxy.IsEmptyCompletion(res.Body) {
		warning = "⚠ 响应内容为空：疑似思考型模型 max_tokens 不足，思考未完成即被截断（finish_reason=length）。请调大 max_tokens（如 512+）。"
	}

	// 欠费恢复：与 APIKey 路径一致，测试成功后清除欠费标记。
	// 账号池上游按厂商整体计费，故按上游级 arrears 处理。
	if h.store != nil {
		cleared := false
		if up.PerModelBilling && h.store.IsModelArrearRecorded(name, clientModel) {
			if err := h.store.ClearModelArrears(name, clientModel); err == nil {
				cleared = true
				if h.px != nil {
					h.px.ClearModelArrearCache(name, clientModel)
				}
			}
		} else if up.Arrears {
			if err := h.store.SetUpstreamArrears(name, 0); err == nil {
				cleared = true
			}
		}
		if cleared {
			slog.Info("upstream arrear cleared via vendor pool test", "upstream", name, "model", clientModel)
			if h.reload != nil {
				_ = h.reload()
			}
		}
	}

	// body 可能为空（上游未返回内容）：json.RawMessage 传空 slice 会写出畸形 JSON
	// （MarshalJSON 对非 nil 空 slice 返回空字节），导致响应体为空/非法。统一用合法 JSON。
	bodyField := json.RawMessage("{}")
	if len(res.Body) > 0 {
		bodyField = res.Body
	}

	writeJSON(w, map[string]any{
		"status":      "ok",
		"body":        bodyField,
		"warning":     warning,
		"via_account": via,
		"duration_ms": totalMs,
		"ttfb_ms":     totalMs,
	})
}
