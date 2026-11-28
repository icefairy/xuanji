package qoder

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// 本文件实现 Qoder 的模型目录：解密官方 catalog + 内置兜底清单。
//
// 背景：Qoder **没有** OpenAI 风格的 GET /models 端点（实测 api2/api3/openapi
// 的 /models、/v1/models 全部 404）。模型清单只存在于客户端本地：qodercli 把
// 服务端下发的目录缓存在 ~/.qoder/.models/{uid}/catalog-v6，用 QMC v1 格式加密。
//
// 因此「获取模型列表」对这家上游要分两步：
//  1. 能读到并解密 catalog-v6 → 用官方真实清单（最准）
//  2. 读不到（例如机器上没装 qodercli）→ 用内置兜底清单（keys 稳定，够配路由）

// QMC v1 加密格式常量。
const (
	// qmcMagic 是 catalog 信封的魔术串（含版本字节）。
	qmcMagic = "QMC\x01"
	// qmcNonceSize / qmcTagSize 是 AES-GCM 的 nonce 与 tag 长度。
	qmcNonceSize = 12
	qmcTagSize   = 16
	// qmcHKDFSalt / qmcHKDFInfo 是密钥派生的固定参数。
	qmcHKDFSalt = "qoder-model-cache-enc"
	qmcHKDFInfo = "model-cache-v1"
)

// CatalogModel 是目录里的一个模型（只取配置路由需要的字段）。
type CatalogModel struct {
	Key         string `json:"key"`
	DisplayName string `json:"display_name"`
	Format      string `json:"format"`
	Source      string `json:"source"`
	// Enable 是上游下发的启用标记。缺失/为 false 时**不能**直接丢弃：
	// 实测官方 chat 组的条目并不都带 enable 字段，按 false 过滤会把 17 个模型
	// 砍到只剩 2 个。因此这里用指针区分「未下发」与「显式 false」。
	Enable         *bool   `json:"enable"`
	IsVL           bool    `json:"is_vl"`
	IsReasoning    bool    `json:"is_reasoning"`
	PriceFactor    float64 `json:"price_factor"`
	MaxInputTokens int     `json:"max_input_tokens"`
	IsFree         bool    `json:"is_free"`
}

// builtinCatalog 是内置兜底模型清单。
//
// 它是「读不到官方目录」时的退路，因此只求 key 稳定可用（key 才是配置路由要用的
// 东西，显示名仅供人读）。免费模型（qfmodel / lite）排在前面，方便直接选用。
var builtinCatalog = []CatalogModel{
	{Key: "qfmodel", DisplayName: "Qwen3.8-Flash", IsVL: true, IsReasoning: true, MaxInputTokens: 180000, IsFree: true},
	{Key: "lite", DisplayName: "Lite", MaxInputTokens: 180000, IsFree: true},
	{Key: "auto", DisplayName: "Auto", IsVL: true, MaxInputTokens: 180000},
	{Key: "efficient", DisplayName: "Efficient", IsVL: true, MaxInputTokens: 180000},
	{Key: "performance", DisplayName: "Performance", IsVL: true, MaxInputTokens: 1000000},
	{Key: "ultimate", DisplayName: "Ultimate", IsVL: true, IsReasoning: true, MaxInputTokens: 1000000},
	{Key: "qmodel_38max", DisplayName: "Qwen3.8-Max", IsVL: true, IsReasoning: true, MaxInputTokens: 1000000},
	{Key: "qmodel_latest", DisplayName: "Qwen3.7-Max", IsVL: true, MaxInputTokens: 1000000},
	{Key: "qmodel", DisplayName: "Qwen3.7-Plus", IsVL: true, MaxInputTokens: 1000000},
	{Key: "kmodel_latest", DisplayName: "Kimi-K3", IsVL: true, MaxInputTokens: 1000000},
	{Key: "kmodel", DisplayName: "Kimi-K2.7-Code", IsVL: true, MaxInputTokens: 256000},
	{Key: "gmodel", DisplayName: "GLM-5.3", IsVL: true, IsReasoning: true, MaxInputTokens: 1000000},
	{Key: "gm51model", DisplayName: "GLM-5.2", IsVL: true, IsReasoning: true, MaxInputTokens: 1000000},
	{Key: "dmodel", DisplayName: "DeepSeek-V4-Pro", IsVL: true, IsReasoning: true, MaxInputTokens: 1000000},
	{Key: "dfmodel", DisplayName: "DeepSeek-V4-Flash", IsVL: true, IsReasoning: true, MaxInputTokens: 1000000},
	{Key: "mmodel", DisplayName: "MiniMax-M3", IsVL: true, MaxInputTokens: 1000000},
	{Key: "cmodel", DisplayName: "Cantus", IsVL: true, IsReasoning: true, MaxInputTokens: 1000000},
}

// BuiltinCatalog 返回内置兜底清单（副本，按清单顺序：免费/通用在前）。
//
// 返回副本而非直接暴露包级切片，避免调用方意外改写它。
func BuiltinCatalog() []CatalogModel {
	out := make([]CatalogModel, len(builtinCatalog))
	copy(out, builtinCatalog)
	return out
}

// BuiltinCatalogModels 返回内置兜底清单的 key 列表。
func BuiltinCatalogModels() []string {
	out := make([]string, 0, len(builtinCatalog))
	for _, m := range builtinCatalog {
		out = append(out, m.Key)
	}
	return out
}

// LoadCatalog 尝试读取并解密本机 qodercli 的模型目录。
//
// 返回 (模型列表, 错误)；读不到或解密失败时错误非 nil，调用方应回退到内置清单。
// uid 用于派生解密密钥（目录按账号隔离）。
func (c *Client) LoadCatalog(uid, dir string) ([]CatalogModel, error) {
	if strings.TrimSpace(uid) == "" {
		return nil, fmt.Errorf("缺少 uid，无法定位模型目录")
	}
	path := filepath.Join(authDir(dir), "..", ".models", uid, "catalog-v6")
	blob, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("读取模型目录失败（%s）: %w", path, err)
	}
	raw, err := decryptModelCache(string(blob), uid)
	if err != nil {
		return nil, err
	}

	// 目录是分组结构，只取对话相关的三组。
	var cat struct {
		Chat           json.RawMessage `json:"chat"`
		BYOKEnterprise json.RawMessage `json:"byok_enterprise"`
		BYOKTeams      json.RawMessage `json:"byok_teams"`
	}
	if err := json.Unmarshal(raw, &cat); err != nil {
		return nil, fmt.Errorf("解析模型目录失败: %w", err)
	}
	var out []CatalogModel
	seen := map[string]bool{}
	for _, group := range []json.RawMessage{cat.Chat, cat.BYOKEnterprise, cat.BYOKTeams} {
		if len(group) == 0 {
			continue
		}
		var entries []CatalogModel
		if json.Unmarshal(group, &entries) != nil {
			continue
		}
		for _, m := range entries {
			k := strings.TrimSpace(m.Key)
			// 只按 key 去重/非空过滤；enable 不参与判定（见字段注释）。
			if k == "" || seen[k] {
				continue
			}
			seen[k] = true
			m.Key = k
			out = append(out, m)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("模型目录里没有可用模型")
	}
	// 免费模型排前面，方便直接选用。
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].IsFree != out[j].IsFree {
			return out[i].IsFree
		}
		return false
	})
	return out, nil
}

// decryptModelCache 解密 QMC v1 信封。
//
// 格式：standard Base64( "QMC\x01" || nonce(12) || ciphertext || tag(16) )
// 密钥：HKDF-SHA256(ikm=uid, salt="qoder-model-cache-enc", info="model-cache-v1") → 32 字节
// 任何校验失败都 fail closed（不返回半个目录，避免把不兼容数据当可用目录）。
func decryptModelCache(blob, uid string) ([]byte, error) {
	envelope, err := base64.StdEncoding.Strict().DecodeString(strings.TrimSpace(blob))
	if err != nil {
		return nil, fmt.Errorf("模型目录信封不是合法 Base64: %w", err)
	}
	minLen := len(qmcMagic) + qmcNonceSize + qmcTagSize
	if len(envelope) < minLen {
		return nil, errors.New("模型目录信封过短")
	}
	if string(envelope[:len(qmcMagic)]) != qmcMagic {
		return nil, errors.New("模型目录魔术串或版本不受支持")
	}
	nonce := envelope[len(qmcMagic) : len(qmcMagic)+qmcNonceSize]
	ciphertext := envelope[len(qmcMagic)+qmcNonceSize:]

	key, err := hkdf.Key(sha256.New, []byte(uid), []byte(qmcHKDFSalt), qmcHKDFInfo, 32)
	if err != nil {
		return nil, fmt.Errorf("派生模型目录密钥失败: %w", err)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	plain, err := gcm.Open(nil, nonce, ciphertext, nil)
	if err != nil {
		return nil, errors.New("模型目录认证失败（uid 不匹配或数据损坏）")
	}
	return plain, nil
}

// ---------------------------------------------------------------------------
// 友好模型名（建议映射）
// ---------------------------------------------------------------------------

// ModelAliasPrefix 是友好模型名的统一前缀。
//
// 为什么加前缀：璇玑是聚合网关，同一个上游可能同时存在多家模型；
// 加 `qoder-` 前缀能一眼看出请求会打到哪家，也避免与其它上游的短名冲突。
const ModelAliasPrefix = "qoder-"

// AliasFor 由官方显示名生成友好模型别名（client 侧使用的名字）。
//
// 上游把模型叫 qfmodel / smodel / cmodel 这类内部代号，人根本看不出是什么；
// 而目录里其实带着真实名称（Qwen3.8-Flash / Sonus / Cantus），所以按它生成别名。
// 没有显示名时退回原始 key（前缀仍然加上，保证可辨识）。
func AliasFor(m CatalogModel) string {
	base := strings.TrimSpace(m.DisplayName)
	if base == "" {
		base = strings.TrimSpace(m.Key)
	}
	if base == "" {
		return ""
	}
	return ModelAliasPrefix + slugify(base)
}

// slugify 把显示名转成合法的模型标识符：小写、保留字母数字与点、其余转连字符。
//
// 保留点是为了让 "Qwen3.8-Flash" 变成 "qwen3.8-flash" 而不是 "qwen3-8-flash"。
func slugify(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	lastDash := false
	for _, r := range strings.ToLower(strings.TrimSpace(s)) {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '.':
			b.WriteRune(r)
			lastDash = false
		default:
			// 空格、连字符、下划线等一律折叠成单个连字符
			if !lastDash && b.Len() > 0 {
				b.WriteByte('-')
				lastDash = true
			}
		}
	}
	return strings.Trim(b.String(), "-")
}

// SuggestedMapping 由目录生成「友好名 → 上游 key」的映射建议。
//
// 管理界面点「获取模型列表」时优先用这个（而不是把 key 原样当模型名），
// 这样客户端里看到的是 qoder-qwen3.8-flash 而不是 qfmodel。
//
// 别名冲突时按出现顺序追加序号（-2、-3…），保证映射是双射（一个别名只指向一个 key）。
func SuggestedMapping(catalog []CatalogModel) map[string]string {
	out := make(map[string]string, len(catalog))
	used := make(map[string]bool, len(catalog))
	for _, m := range catalog {
		key := strings.TrimSpace(m.Key)
		if key == "" {
			continue
		}
		alias := AliasFor(m)
		if alias == "" {
			continue
		}
		if used[alias] {
			// 冲突：找一个没被占用的后缀
			for i := 2; ; i++ {
				cand := fmt.Sprintf("%s-%d", alias, i)
				if !used[cand] {
					alias = cand
					break
				}
			}
		}
		used[alias] = true
		out[alias] = key
	}
	return out
}
