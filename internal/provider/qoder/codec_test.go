package qoder

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/md5"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
)

// fakeMachineID 是 36 字符 UUID 形式的 machine_id（取前 16 字节作 AES 密钥）。
const fakeMachineID = "abcdef01-2345-6789-abcd-ef0123456789"

// encryptCredentialForTest 按 Qoder 的凭证格式加密一份登录态（仅供测试）。
// 与生产 DecryptCredential 对称，用于验证解密路径。
func encryptCredentialForTest(t *testing.T, plain []byte, machineID string) string {
	t.Helper()
	key := []byte(machineID[:credKeyLen])
	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatalf("aes: %v", err)
	}
	pad := aes.BlockSize - len(plain)%aes.BlockSize
	padded := append(append([]byte{}, plain...), make([]byte, pad)...)
	for i := len(plain); i < len(padded); i++ {
		padded[i] = byte(pad)
	}
	out := make([]byte, len(padded))
	cipher.NewCBCEncrypter(block, key).CryptBlocks(out, padded)
	return base64.StdEncoding.EncodeToString(out)
}

// TestDecryptCredential 覆盖真实登录态形态：machine_id 前 16 字节作 key/IV，
// AES-128-CBC + PKCS#7 + 标准 Base64。
func TestDecryptCredential(t *testing.T) {
	want := `{"uid":"019e6272-90cf-7bba-bd9d-ff89f17351bd","email":"a@b.c","access_token":"dt-xxx","expire_time":1792297472}`
	blob := encryptCredentialForTest(t, []byte(want), fakeMachineID)

	got, err := DecryptCredential(blob, fakeMachineID)
	if err != nil {
		t.Fatalf("DecryptCredential: %v", err)
	}
	if string(got) != want {
		t.Fatalf("明文不一致:\n got=%s\nwant=%s", got, want)
	}

	var parsed map[string]any
	if err := json.Unmarshal(got, &parsed); err != nil {
		t.Fatalf("解密结果不是合法 JSON: %v", err)
	}
	if parsed["access_token"] != "dt-xxx" {
		t.Fatalf("access_token = %v", parsed["access_token"])
	}
}

// TestDecryptCredentialWrongMachine 是「令牌与机器绑定」这一关键约束的回归：
// 换机器（machine_id 变化）后必须解密失败，而不是静默产出乱码。
func TestDecryptCredentialWrongMachine(t *testing.T) {
	blob := encryptCredentialForTest(t, []byte(`{"uid":"u","access_token":"t"}`), fakeMachineID)

	other := "99999999-9999-9999-9999-999999999999"
	if _, err := DecryptCredential(blob, other); err == nil {
		t.Fatal("换了 machine_id 仍解密成功，违反机器绑定约束")
	}
}

func TestDecryptCredentialBadInput(t *testing.T) {
	cases := []struct {
		name      string
		blob      string
		machineID string
	}{
		{"machine_id 过短", "AAAA", "short"},
		{"非 Base64", "!!!not-base64!!!", fakeMachineID},
		{"长度不对齐", base64.StdEncoding.EncodeToString([]byte("12345")), fakeMachineID},
		{"空", "", fakeMachineID},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := DecryptCredential(tc.blob, tc.machineID); err == nil {
				t.Fatal("期望报错但成功了")
			}
		})
	}
}

// TestBodyCodecRoundTrip 验证请求体编码可逆。
func TestBodyCodecRoundTrip(t *testing.T) {
	inputs := []string{
		`{"a":1}`,
		`{"messages":[{"role":"user","content":"你好，世界"}],"stream":true}`,
		strings.Repeat("x", 1000),
		``,
		`a`,
		`ab`,
		`abc`,
		`abcd`,
	}
	for _, in := range inputs {
		encoded := EncodeBody([]byte(in))
		decoded, err := DecodeBody(encoded)
		if err != nil {
			t.Fatalf("DecodeBody(%q): %v", in, err)
		}
		if string(decoded) != in {
			t.Fatalf("往返不一致:\n got=%q\nwant=%q", decoded, in)
		}
	}
}

// TestEncodeBodyAlphabet 固化编码细节：padding 映射为 `$`，且输出只用自定义字母表。
func TestEncodeBodyAlphabet(t *testing.T) {
	// "a" 的标准 Base64 是 "YQ=="，应映射为 "YQ$$"（再做 thirds 交换，长度 4 时 q=1）。
	enc := string(EncodeBody([]byte("a")))
	if strings.ContainsAny(enc, "=+/") {
		t.Fatalf("输出仍含标准 Base64 字符: %q", enc)
	}
	for _, r := range enc {
		if !strings.ContainsRune(bodyAlphabet+"$", r) {
			t.Fatalf("输出含字母表外字符 %q: %q", r, enc)
		}
	}
}

// TestSwapOuterThirdsIsInvolution 验证外侧三等分交换是对合运算。
func TestSwapOuterThirdsIsInvolution(t *testing.T) {
	for _, s := range []string{"", "a", "ab", "abc", "abcdef", "abcdefghij"} {
		got := string(swapOuterThirds(swapOuterThirds([]byte(s))))
		if got != s {
			t.Fatalf("两次交换未还原: %q -> %q", s, got)
		}
	}
}

// TestSignCanonical 固化签名算法：五段 + 四个 \n + 末尾无 \n 的 MD5。
func TestSignCanonical(t *testing.T) {
	got := Sign("payload", "key", "1700000000", []byte("body"))

	// 手工按规范拼 canonical 串，独立算出期望值，避免与实现同源错误。
	canonical := "payload\nkey\n1700000000\nbody\n" + signedPath
	want := md5Hex([]byte(canonical))
	if got != want {
		t.Fatalf("签名不一致:\n got=%s\nwant=%s", got, want)
	}
	if len(got) != 32 || strings.ToLower(got) != got {
		t.Fatalf("签名应为 32 字符小写 hex，实际 %q", got)
	}
}

// TestSignSensitiveToEverySegment 证明签名对每个输入段都敏感
// （任何一段变化都必须改变签名，否则签名形同虚设）。
func TestSignSensitiveToEverySegment(t *testing.T) {
	base := Sign("p", "k", "1", []byte("b"))
	variants := map[string]string{
		"payload 变": Sign("p2", "k", "1", []byte("b")),
		"key 变":     Sign("p", "k2", "1", []byte("b")),
		"时间变":       Sign("p", "k", "2", []byte("b")),
		"body 变":    Sign("p", "k", "1", []byte("b2")),
	}
	for name, v := range variants {
		if v == base {
			t.Fatalf("%s 后签名未变化", name)
		}
	}
}

// TestBuildAuthorization 验证 Authorization 头结构：Bearer COSY.<payloadB64>.<签名>。
func TestBuildAuthorization(t *testing.T) {
	body := EncodeBody([]byte(`{"stream":true}`))
	auth, err := BuildAuthorization("req-1", "encrypted-info", "key-material", "1.1.55", 1700000000, body)
	if err != nil {
		t.Fatalf("BuildAuthorization: %v", err)
	}
	if !strings.HasPrefix(auth, "Bearer COSY.") {
		t.Fatalf("前缀不对: %s", auth)
	}
	parts := strings.Split(strings.TrimPrefix(auth, "Bearer COSY."), ".")
	if len(parts) != 2 {
		t.Fatalf("应为 <payload>.<sig> 两段，实际 %d 段", len(parts))
	}
	raw, err := base64.StdEncoding.DecodeString(parts[0])
	if err != nil {
		t.Fatalf("payload 不是标准 Base64: %v", err)
	}
	// payload 必须是固定字段顺序的 JSON（字符串比较，不做 map 归一化）。
	want := `{"version":"v1","requestId":"req-1","info":"encrypted-info","cosyVersion":"1.1.55","ideVersion":""}`
	if string(raw) != want {
		t.Fatalf("payload 字段顺序/内容不符:\n got=%s\nwant=%s", raw, want)
	}
	if parts[1] != Sign(parts[0], "key-material", "1700000000", body) {
		t.Fatal("签名与 Sign() 结果不一致")
	}
}

// TestRequestIDFromEntropy 覆盖「反转 + v4 掩码 + 8-4-4-4-12 格式化」。
func TestRequestIDFromEntropy(t *testing.T) {
	// 输入 0..15，反转后应为 15,14,...,0。
	raw := make([]byte, 16)
	for i := range raw {
		raw[i] = byte(i)
	}
	got, err := requestIDFromEntropy(raw)
	if err != nil {
		t.Fatalf("requestIDFromEntropy: %v", err)
	}
	if len(got) != 36 || got[8] != '-' || got[13] != '-' || got[18] != '-' || got[23] != '-' {
		t.Fatalf("UUID 格式不对: %q", got)
	}
	if got != "0f0e0d0c-0b0a-4908-8706-050403020100" {
		t.Fatalf("UUID 不符: %q", got)
	}
	// 版本位必须是 4，变体位必须是 8/9/a/b。
	if got[14] != '4' {
		t.Fatalf("版本位应为 4，实际 %q", got[14])
	}
	if !strings.ContainsRune("89ab", rune(got[19])) {
		t.Fatalf("变体位非法: %q", got[19])
	}
}

func TestRequestIDFromEntropyBadLength(t *testing.T) {
	if _, err := requestIDFromEntropy(make([]byte, 15)); err == nil {
		t.Fatal("熵长度不足时应当报错")
	}
}

func md5Hex(b []byte) string {
	sum := md5.Sum(b)
	return hex.EncodeToString(sum[:])
}
