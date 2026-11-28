package qoder

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// encryptModelCacheForTest 按 QMC v1 格式加密一份 catalog（仅供测试）。
// 与生产 decryptModelCache 对称，用于验证解密路径而不依赖本机 qodercli。
func encryptModelCacheForTest(t *testing.T, plain []byte, uid string) string {
	t.Helper()
	key, err := hkdf.Key(sha256.New, []byte(uid), []byte(qmcHKDFSalt), qmcHKDFInfo, 32)
	if err != nil {
		t.Fatalf("derive key: %v", err)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatalf("aes: %v", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatalf("gcm: %v", err)
	}
	nonce := make([]byte, qmcNonceSize)
	for i := range nonce {
		nonce[i] = byte(i + 1)
	}
	sealed := gcm.Seal(nil, nonce, plain, nil)
	env := append([]byte(qmcMagic), nonce...)
	env = append(env, sealed...)
	return base64.StdEncoding.EncodeToString(env)
}

// TestDecryptModelCacheRoundTrip 验证 QMC v1 信封可解（格式与官方对齐）。
func TestDecryptModelCacheRoundTrip(t *testing.T) {
	const uid = "uid-abc"
	want := `{"chat":[{"key":"qfmodel"}]}`
	blob := encryptModelCacheForTest(t, []byte(want), uid)

	got, err := decryptModelCache(blob, uid)
	if err != nil {
		t.Fatalf("decryptModelCache: %v", err)
	}
	if string(got) != want {
		t.Fatalf("明文不一致: %s", got)
	}
}

// TestDecryptModelCacheWrongUID 验证 uid 不匹配时 fail closed
// （目录按 uid 派生密钥，用错 uid 必须解不开而不是返回垃圾）。
func TestDecryptModelCacheWrongUID(t *testing.T) {
	blob := encryptModelCacheForTest(t, []byte(`{"chat":[]}`), "uid-right")
	if _, err := decryptModelCache(blob, "uid-wrong"); err == nil {
		t.Fatal("uid 不匹配时应解密失败")
	}
}

func TestDecryptModelCacheBadInput(t *testing.T) {
	cases := map[string]string{
		"非 Base64": "!!!not base64!!!",
		"过短":       base64.StdEncoding.EncodeToString([]byte("QMC\x01short")),
		"魔术串错误":    base64.StdEncoding.EncodeToString(append([]byte("XXX\x01"), make([]byte, 40)...)),
		"密文被篡改":    "",
	}
	// 构造一个「魔术串正确但内容被篡改」的样本
	valid := encryptModelCacheForTest(t, []byte(`{"chat":[{"key":"a"}]}`), "u")
	raw, _ := base64.StdEncoding.DecodeString(valid)
	raw[len(raw)-1] ^= 0xff
	cases["密文被篡改"] = base64.StdEncoding.EncodeToString(raw)

	for name, blob := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := decryptModelCache(blob, "u"); err == nil {
				t.Fatal("期望报错但成功了")
			}
		})
	}
}

// TestLoadCatalogFiltersAndOrders 验证目录解析：按 chat 组取模型、
// key 去重、免费模型排前。
func TestLoadCatalogFiltersAndOrders(t *testing.T) {
	const uid = "u-1"
	content := map[string]any{
		"chat": []map[string]any{
			// enable=false 也必须保留（实测官方 chat 组 17 条全为 false）
			{"key": "ultimate", "display_name": "Ultimate", "enable": false},
			{"key": "qfmodel", "display_name": "Qwen3.8-Flash", "is_free": true},
			{"key": "lite", "display_name": "Lite", "is_free": true},
			{"key": "qfmodel", "display_name": "重复项"}, // 应被去重
			{"key": "", "display_name": "空 key"},      // 应被跳过
		},
		"assistant": []map[string]any{{"key": "assistant-only", "display_name": "A"}},
	}
	plain, _ := json.Marshal(content)
	blob := encryptModelCacheForTest(t, plain, uid)

	// 直接验证解析逻辑（把目录写到临时 authDir 下）
	dir := t.TempDir()
	writeCatalogForTest(t, dir, uid, blob)

	c := NewClient("", 0)
	catalog, err := c.LoadCatalog(uid, dir)
	if err != nil {
		t.Fatalf("LoadCatalog: %v", err)
	}

	keys := make([]string, 0, len(catalog))
	for _, m := range catalog {
		keys = append(keys, m.Key)
	}
	if len(keys) != 3 {
		t.Fatalf("应解析出 3 个模型（去重+去空），实际 %v", keys)
	}
	// 免费模型应排在最前
	if !catalog[0].IsFree || !catalog[1].IsFree {
		t.Fatalf("免费模型应排前，实际顺序 %v", keys)
	}
	if catalog[2].Key != "ultimate" {
		t.Fatalf("非免费模型顺序错误: %v", keys)
	}
}

// TestBuiltinCatalogModels 验证兜底清单可读且含免费模型。
func TestBuiltinCatalogModels(t *testing.T) {
	models := BuiltinCatalogModels()
	if len(models) < 5 {
		t.Fatalf("内置清单过少: %d", len(models))
	}
	hasQF, hasLite := false, false
	for _, m := range models {
		if m == "qfmodel" {
			hasQF = true
		}
		if m == "lite" {
			hasLite = true
		}
	}
	if !hasQF || !hasLite {
		t.Fatalf("内置清单应含免费模型，实际 %v", models)
	}
	// 免费模型应排最前（方便直接选用）。
	if models[0] != "qfmodel" || models[1] != "lite" {
		t.Fatalf("免费模型应排最前，实际 %v", models[:3])
	}
}

// TestLoadCatalogMissingFile 验证读不到目录时报错（调用方据此回退内置清单）。
func TestLoadCatalogMissingFile(t *testing.T) {
	c := NewClient("", 0)
	if _, err := c.LoadCatalog("uid-x", t.TempDir()); err == nil {
		t.Fatal("目录不存在时应报错")
	}
	if _, err := c.LoadCatalog("", t.TempDir()); err == nil {
		t.Fatal("缺 uid 时应报错")
	}
}

// writeCatalogForTest 把加密目录按官方路径布局写入（authDir/../.models/{uid}/catalog-v6）。
func writeCatalogForTest(t *testing.T, authDir, uid, blob string) {
	t.Helper()
	dir := filepath.Join(filepath.Dir(authDir), ".models", strings.TrimSpace(uid))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "catalog-v6"), []byte(blob), 0o600); err != nil {
		t.Fatalf("write catalog: %v", err)
	}
}

// TestAliasFor 验证友好别名生成：用官方显示名而非内部代号。
func TestAliasFor(t *testing.T) {
	cases := []struct {
		key, display, want string
	}{
		{"qfmodel", "Qwen3.8-Flash", "qoder-qwen3.8-flash"},
		{"smodel", "Sonus", "qoder-sonus"},
		{"cmodel", "Cantus", "qoder-cantus"},
		{"performance", "Performance", "qoder-performance"},
		{"qmodel_38max", "Qwen3.8-Max", "qoder-qwen3.8-max"},
		{"kmodel", "Kimi-K2.8-Preview", "qoder-kimi-k2.8-preview"},
		{"dmodel", "DeepSeek-V4-Pro", "qoder-deepseek-v4-pro"},
		// 无显示名时退回 key（仍加前缀，保证可辨识）
		{"mystery", "", "qoder-mystery"},
	}
	for _, c := range cases {
		got := AliasFor(CatalogModel{Key: c.key, DisplayName: c.display})
		if got != c.want {
			t.Errorf("AliasFor(%s,%s) = %q, want %q", c.key, c.display, got, c.want)
		}
	}
}

// TestAliasForKeepsDot 验证版本号里的点被保留（Qwen3.8 不应变成 qwen3-8）。
func TestAliasForKeepsDot(t *testing.T) {
	got := AliasFor(CatalogModel{Key: "x", DisplayName: "Qwen3.8-Flash"})
	if !strings.Contains(got, "3.8") {
		t.Fatalf("版本号里的点应保留，实际 %q", got)
	}
	if AliasFor(CatalogModel{Key: "", DisplayName: ""}) != "" {
		t.Fatal("key 与显示名都为空时应返回空串")
	}
}

// TestSuggestedMappingIsBijective 验证建议映射是双射：
// 一个别名只指向一个 key（否则客户端会莫名路由到另一个模型）。
func TestSuggestedMappingIsBijective(t *testing.T) {
	catalog := []CatalogModel{
		{Key: "a", DisplayName: "Same Name"},
		{Key: "b", DisplayName: "Same Name"}, // 显示名冲突
		{Key: "c", DisplayName: "Same-Name"}, // 归一化后也冲突
		{Key: "d", DisplayName: "Other"},
	}
	m := SuggestedMapping(catalog)

	if len(m) != 4 {
		t.Fatalf("应生成 4 条映射，实际 %d: %v", len(m), m)
	}
	// 别名唯一
	seenAlias := map[string]bool{}
	for alias := range m {
		if seenAlias[alias] {
			t.Fatalf("别名重复: %s", alias)
		}
		seenAlias[alias] = true
	}
	// 每个 key 恰好被指向一次
	seenKey := map[string]int{}
	for _, k := range m {
		seenKey[k]++
	}
	for _, mc := range catalog {
		if seenKey[mc.Key] != 1 {
			t.Fatalf("key %s 被指向 %d 次", mc.Key, seenKey[mc.Key])
		}
	}
	// 值必须是上游真实 key（而不是别名），否则转发会对不上
	for alias, k := range m {
		if alias == k {
			t.Fatalf("别名 %s 不应等于 key", alias)
		}
	}
}

// TestBuiltinCatalogAliases 验证内置清单也能生成可读别名（无本机 CLI 时也要可读）。
func TestBuiltinCatalogAliases(t *testing.T) {
	cat := BuiltinCatalog()
	m := SuggestedMapping(cat)
	if len(m) == 0 {
		t.Fatal("内置清单应能生成映射")
	}
	// qfmodel 必须有可读别名
	found := false
	for alias, k := range m {
		if k == "qfmodel" {
			found = true
			if alias != "qoder-qwen3.8-flash" {
				t.Fatalf("qfmodel 的别名应为 qoder-qwen3.8-flash，实际 %s", alias)
			}
		}
		if strings.HasPrefix(alias, "qoder-") == false {
			t.Fatalf("别名应带 qoder- 前缀: %s", alias)
		}
	}
	if !found {
		t.Fatal("映射里应含 qfmodel")
	}
	// 返回副本：改它不应影响后续调用
	cat[0].Key = "MUTATED"
	if BuiltinCatalog()[0].Key == "MUTATED" {
		t.Fatal("BuiltinCatalog 应返回副本")
	}
}
