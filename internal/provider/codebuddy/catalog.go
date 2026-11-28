package codebuddy

import (
	"sort"
	"strings"
	"sync"
)

// 本文件实现 CodeBuddy 的模型目录：内置兜底清单（原 workbuddy 包，2026-11-09 合并）。
//
// 为什么要内置清单：CodeBuddy / WorkBuddy 系上游都没有 OpenAI 风格的
// GET /models 端点（实测 404），模型清单只存在于官方客户端内置的产品配置里。
// 下面是国际版 cli/product.json 的权威清单（含免费模型 deepseek-v4.1-flash、
// hy3、hy4free）。国内版由同一后端下发，模型名一致。
//
// 服务器不下发可拉取的模型目录，因此这里把该配置文件里的 models 收敛成内置清单：
//   - cli agent 白名单的 4 个逻辑档位排最前（Fast/Balanced/Primary/Deep）
//   - 随后是具体命名模型（DeepSeek/GPT/Gemini/GLM/Kimi/混元 等）
//
// key 即上游真实模型名（请求体 body.model 原样透传；对齐 forwardOnce 走
// /v2/chat/completions，不额外做映射），DisplayName 供管理页人读。

// CatalogModel 是目录里的一个模型（只取配置路由需要的字段）。
type CatalogModel struct {
	Key         string
	DisplayName string
	Credit      string
	Free        bool
}

// builtinCatalog 是 CodeBuddy 内置模型清单（国际版产品配置，国内版模型名相同）。
// 来源同步自桌面端 cli/product.json 的 "models" + "agents.cli.models"。
var builtinCatalog = []CatalogModel{
	// —— cli agent 逻辑档位 ——
	{Key: "fast-model", DisplayName: "Fast", Credit: "x0.34"},
	{Key: "balanced-model", DisplayName: "Balanced", Credit: "x0.59"},
	{Key: "primary-model", DisplayName: "Primary", Credit: "x1.70"},
	{Key: "deep-model", DisplayName: "Deep", Credit: "x2.20"},

	// —— 具体命名模型 ——
	{Key: "deepseek-v4.1-flash", DisplayName: "Deepseek-V4.1-Flash", Credit: "x0.00", Free: true},
	{Key: "deepseek-v4.1-flash-sg", DisplayName: "Deepseek-V4.1-Flash(SG)", Credit: "x0.03"},
	{Key: "hy3", DisplayName: "Hy3 (Hunyuan)", Credit: "x0.00", Free: true},
	// hy4free 是**唯一**真正的「免费且不受额度限制」的对话模型（2026-11-09 实测：
	// 账户周期 credits 已耗尽时，deepseek-v4.1-flash 回 429 code 14018，
	// 而 hy4free 与 hy3 照常 200）。上游回显模型名为 hy4-free。
	{Key: "hy4free", DisplayName: "Hy4 Free (Hunyuan)", Credit: "x0.00", Free: true},
	{Key: "hy4-preview", DisplayName: "Hy4 preview (Hunyuan)", Credit: "x0.29"},
	{Key: "gemini-3.5-flash", DisplayName: "Gemini-3.5-Flash", Credit: "x0.99"},
	{Key: "glm-5.3-flash", DisplayName: "GLM-5.3-Flash", Credit: "x0.06"},
	{Key: "glm-5.3", DisplayName: "GLM-5.3", Credit: "x0.79"},
	{Key: "glm-5.2", DisplayName: "GLM-5.2", Credit: "x0.79"},
	{Key: "gpt-5.6-luna", DisplayName: "GPT-5.6-Luna", Credit: "x0.14"},
	{Key: "kimi-k2.6", DisplayName: "Kimi-K2.6", Credit: "x0.52"},
	{Key: "kimi-k2.8-preview", DisplayName: "Kimi-K2.8-Preview", Credit: "x0.77"},
	{Key: "kimi-k3", DisplayName: "Kimi-K3", Credit: "x1.62"},
	{Key: "gpt-5.6-terra", DisplayName: "GPT-5.6-Terra", Credit: "x1.39"},
	{Key: "gpt-5.4", DisplayName: "GPT-5.4", Credit: "x1.65"},
	{Key: "gpt-5.6-sol", DisplayName: "GPT-5.6-Sol", Credit: "x3.47"},
	{Key: "gpt-5.5", DisplayName: "GPT-5.5", Credit: "x3.31"},
	{Key: "gpt-6-astra", DisplayName: "GPT-6-Astra", Credit: "x6.67"},
	{Key: "default-model", DisplayName: "Default", Credit: "x2.20"},
}

// 免费模型（credits 为 x0.00）也一并列出：deepseek-v4.1-flash / hy3 / hy4free。
// 注意「标价 x0.00」不等于「不受额度限制」——账户周期额度耗尽时
// deepseek-v4.1-flash 仍会 429（code 14018），而 hy3 / hy4free 不校验额度。

// BuiltinCatalog 返回内置模型清单（副本，按清单顺序）。
func BuiltinCatalog() []CatalogModel {
	out := make([]CatalogModel, len(builtinCatalog))
	copy(out, builtinCatalog)
	return out
}

// BuiltinCatalogModels 返回内置清单的 key 列表。
func BuiltinCatalogModels() []string {
	out := make([]string, 0, len(builtinCatalog))
	for _, m := range builtinCatalog {
		out = append(out, m.Key)
	}
	return out
}

// AliasFor 返回模型的可读别名（没有则返回空串）。
// WorkBuddy 的 key 本身可读，无需映射，统一返回空串。
func AliasFor(_ CatalogModel) string {
	return ""
}

// SuggestedMapping 生成「简单名 → 上游真实模型名」的建议映射。
// key 已可读，直接原样映射。
func SuggestedMapping(catalog []CatalogModel) map[string]string {
	m := make(map[string]string, len(catalog))
	for _, cm := range catalog {
		m[cm.Key] = cm.Key
	}
	return m
}

// quotaExemptBuiltin 是「真正免额度」的内置模型白名单。
//
// 与 catalog 里的 Credit == "x0.00" **不等价**：实测（2026-11-09）账户周期
// credits 耗尽时 deepseek-v4.1-flash（同样标 x0.00）仍回 429 code 14018，
// 而 hy3 / hy4free 照常 200。所以只能逐个实测确认，不能按标价推断。
//
// 这些模型命中时，PickAccount 不因账号「积分耗尽」而排除该账号：
// 免费模型不吃周期额度，已耗尽的账号照样能服务。
var quotaExemptBuiltin = map[string]bool{
	"hy3":     true,
	"hy4free": true,
}

// quotaExemptDynamic 是运行期探测/配置注入的免额度模型（可由
// SetQuotaExemptModels 覆盖）。读写都在 pool 的锁外，用 RWMutex 保护。
var (
	quotaExemptMu      sync.RWMutex
	quotaExemptDynamic map[string]bool
)

// normalizeModelKey 归一模型名，便于比对：
// 去空白、转小写、把上游回显里常见的连字符去掉（hy4-free → hy4free）。
func normalizeModelKey(model string) string {
	s := strings.ToLower(strings.TrimSpace(model))
	s = strings.ReplaceAll(s, "-", "")
	s = strings.ReplaceAll(s, "_", "")
	return s
}

// SetQuotaExemptModels 用探测/配置结果替换动态免额度模型集合。
// 传 nil 表示清空（只保留内置白名单）。内置白名单永远有效，不会被移除。
func SetQuotaExemptModels(models []string) {
	m := make(map[string]bool, len(models))
	for _, x := range models {
		if k := normalizeModelKey(x); k != "" {
			m[k] = true
		}
	}
	quotaExemptMu.Lock()
	quotaExemptDynamic = m
	quotaExemptMu.Unlock()
}

// QuotaExemptModels 返回「内置 + 动态」的免额度模型名（归一后，仅诊断/展示用）。
func QuotaExemptModels() []string {
	out := make([]string, 0, len(quotaExemptBuiltin))
	for k := range quotaExemptBuiltin {
		out = append(out, k)
	}
	quotaExemptMu.RLock()
	for k := range quotaExemptDynamic {
		out = append(out, k)
	}
	quotaExemptMu.RUnlock()
	sort.Strings(out)
	return out
}

// IsQuotaExemptModel 判断该模型是否「真正免额度」——即账户积分耗尽也能调用。
//
// 命中时 PickAccount 会跳过 IsCreditExhausted 判定，让已耗尽账号继续分担流量。
// 空模型名一律返回 false（无法判定时保持保守：照旧排除耗尽账号）。
func IsQuotaExemptModel(model string) bool {
	key := normalizeModelKey(model)
	if key == "" {
		return false
	}
	if quotaExemptBuiltin[key] {
		return true
	}
	quotaExemptMu.RLock()
	ok := quotaExemptDynamic[key]
	quotaExemptMu.RUnlock()
	return ok
}
