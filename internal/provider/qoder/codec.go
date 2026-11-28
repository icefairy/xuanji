package qoder

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/md5"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// 本文件实现 Qoder 上游协议里与「编解码 / 签名」相关的纯函数部分，
// 全部用标准库实现，**不依赖 qodercli 内嵌的认证 WASM**。
//
// 逆向依据（2026-09-18 实测于 qodercli 1.1.55 + api3.qoder.sh）：
//   - 凭证文件 ~/.qoder/.auth/user 是 AES-128-CBC(key=IV=machine_id 前 16 字节)
//   - 请求体是「标准 Base64 → 自定义字母表 → 外侧三等分交换」的确定性可逆编码
//   - 签名是 canonical MD5（五段 + 四个 \n，末尾无 \n）
//   - 响应是明文 SSE 信封，不解密

// ---------------------------------------------------------------------------
// 请求体 codec（非加密，纯确定性可逆编码）
// ---------------------------------------------------------------------------

// bodyAlphabet 是 Qoder 请求体编码使用的自定义 Base64 字母表（64 字符）。
// 顺序敏感：与 qodercli 内嵌实现逐字符对齐。
const bodyAlphabet = "_doRTgHZBKcGVjlvpC,@aFSx#DPuNJme&i*MzLOEn)sUrthbf%Y^w.(kIQyXqWA!"

// bodyBase64 是自定义字母表编码器（padding 用 `$` 而非 `=`）。
var bodyBase64 = base64.NewEncoding(bodyAlphabet).WithPadding('$').Strict()

// EncodeBody 把原始 JSON 字节编码成上游要求的形式。
func EncodeBody(raw []byte) []byte {
	encoded := make([]byte, bodyBase64.EncodedLen(len(raw)))
	bodyBase64.Encode(encoded, raw)
	return swapOuterThirds(encoded)
}

// DecodeBody 把上游编码体还原成原始 JSON 字节（测试与排查用）。
func DecodeBody(encoded []byte) ([]byte, error) {
	if bytes.IndexByte(encoded, '\r') >= 0 || bytes.IndexByte(encoded, '\n') >= 0 {
		return nil, errors.New("编码体含换行符")
	}
	plain, err := bodyBase64.DecodeString(string(swapOuterThirds(encoded)))
	if err != nil {
		return nil, fmt.Errorf("解码请求体失败: %w", err)
	}
	return plain, nil
}

// swapOuterThirds 交换字符串的外侧三等分：C || B || A。
// 这是对合运算（做两次还原），本身不提供任何保密性。
func swapOuterThirds(src []byte) []byte {
	q := len(src) / 3
	out := make([]byte, 0, len(src))
	out = append(out, src[len(src)-q:]...)
	out = append(out, src[q:len(src)-q]...)
	out = append(out, src[:q]...)
	return out
}

// ---------------------------------------------------------------------------
// COSY 认证头
// ---------------------------------------------------------------------------

// signedPath 是参与签名计算的路径：不含 /algo 前缀、不含 query、无尾随换行。
const signedPath = "/api/v2/service/pro/sse/agent_chat_generation"

// authPayload 是 COSY Authorization 里的 payload（字段顺序固定，影响签名）。
type authPayload struct {
	Version     string `json:"version"`
	RequestID   string `json:"requestId"`
	Info        string `json:"info"`
	CosyVersion string `json:"cosyVersion"`
	IDEVersion  string `json:"ideVersion"`
}

// Sign 计算 canonical MD5 签名：
//
//	MD5(payloadB64 + "\n" + key + "\n" + unixSeconds + "\n" + encodedBody + "\n" + signedPath)
//
// 五段、四个 \n，末尾没有 \n。返回 32 字符小写 hex。
func Sign(payloadB64, key, unixSeconds string, encodedBody []byte) string {
	var b strings.Builder
	b.Grow(len(payloadB64) + len(key) + len(unixSeconds) + len(encodedBody) + len(signedPath) + 4)
	b.WriteString(payloadB64)
	b.WriteByte('\n')
	b.WriteString(key)
	b.WriteByte('\n')
	b.WriteString(unixSeconds)
	b.WriteByte('\n')
	b.Write(encodedBody)
	b.WriteByte('\n')
	b.WriteString(signedPath)
	sum := md5.Sum([]byte(b.String()))
	return hex.EncodeToString(sum[:])
}

// BuildAuthorization 组装 `Bearer COSY.<payloadB64>.<签名>`。
func BuildAuthorization(requestID, info, key, cosyVersion string, unixSeconds int64, encodedBody []byte) (string, error) {
	raw, err := json.Marshal(authPayload{
		Version:     "v1",
		RequestID:   requestID,
		Info:        info,
		CosyVersion: cosyVersion,
		IDEVersion:  "",
	})
	if err != nil {
		return "", fmt.Errorf("序列化认证载荷失败: %w", err)
	}
	payloadB64 := base64.StdEncoding.EncodeToString(raw)
	sig := Sign(payloadB64, key, strconv.FormatInt(unixSeconds, 10), encodedBody)
	return "Bearer COSY." + payloadB64 + "." + sig, nil
}

// ---------------------------------------------------------------------------
// 凭证解密（~/.qoder/.auth/user）
// ---------------------------------------------------------------------------

// credKeyLen 是凭证 AES-128 密钥长度（machine_id 前 16 字节）。
const credKeyLen = 16

// DecryptCredential 解密本机 qodercli 的登录态文件内容。
//
// 格式：AES-128-CBC，key = IV = machineID 前 16 字节，明文是 PKCS#7 补齐的 JSON，
// 整体再做标准 Base64。machine_id 在 ~/.qoder/.auth/machine_id。
//
// ⚠️ 该密钥与机器绑定：换机器（machine_id 变化）后令牌无法解密，
// 因此 Qoder 账号池天然只能持有一个本机账号，不做多账号轮换。
func DecryptCredential(blob, machineID string) ([]byte, error) {
	if len(machineID) < credKeyLen {
		return nil, fmt.Errorf("machine_id 长度不足 %d 字节（实际 %d）", credKeyLen, len(machineID))
	}
	key := []byte(machineID[:credKeyLen])
	ciphertext, err := base64.StdEncoding.Strict().DecodeString(strings.TrimSpace(blob))
	if err != nil {
		return nil, fmt.Errorf("凭证 Base64 解码失败: %w", err)
	}
	if len(ciphertext) == 0 || len(ciphertext)%aes.BlockSize != 0 {
		return nil, fmt.Errorf("凭证密文长度非法（%d）", len(ciphertext))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("创建 AES 密码块失败: %w", err)
	}
	plain := make([]byte, len(ciphertext))
	cipher.NewCBCDecrypter(block, key).CryptBlocks(plain, ciphertext)
	out, err := pkcs7Unpad(plain, aes.BlockSize)
	if err != nil {
		return nil, fmt.Errorf("凭证解密失败（key 与 machine_id 不匹配？）: %w", err)
	}
	return out, nil
}

// pkcs7Unpad 去除 PKCS#7 填充。
func pkcs7Unpad(src []byte, blockSize int) ([]byte, error) {
	if len(src) == 0 || len(src)%blockSize != 0 {
		return nil, errors.New("输入长度与分组大小不匹配")
	}
	n := int(src[len(src)-1])
	if n == 0 || n > blockSize || n > len(src) {
		return nil, errors.New("PKCS#7 填充长度非法")
	}
	for _, b := range src[len(src)-n:] {
		if int(b) != n {
			return nil, errors.New("PKCS#7 填充字节不一致")
		}
	}
	return src[:len(src)-n], nil
}

// ---------------------------------------------------------------------------
// 请求 id：反转 + UUID v4 位掩码
// ---------------------------------------------------------------------------

// requestIDFromEntropy 由 16 字节随机数生成上游要求的 request UUID：
// 逐字节反转，再按 UUID v4 规则打掩码（第 7 字节高 4 位置 0100，第 9 字节高 2 位置 10）。
func requestIDFromEntropy(raw []byte) (string, error) {
	if len(raw) != 16 {
		return "", fmt.Errorf("熵长度必须为 16 字节（实际 %d）", len(raw))
	}
	var v [16]byte
	for i := range raw {
		v[i] = raw[len(raw)-1-i]
	}
	v[6] = (v[6] & 0x0f) | 0x40
	v[8] = (v[8] & 0x3f) | 0x80
	return formatUUID(v), nil
}

// formatUUID 把 16 字节按 8-4-4-4-12 小写十六进制格式化。
func formatUUID(v [16]byte) string {
	var buf [36]byte
	hex.Encode(buf[0:8], v[0:4])
	buf[8] = '-'
	hex.Encode(buf[9:13], v[4:6])
	buf[13] = '-'
	hex.Encode(buf[14:18], v[6:8])
	buf[18] = '-'
	hex.Encode(buf[19:23], v[8:10])
	buf[23] = '-'
	hex.Encode(buf[24:36], v[10:16])
	return string(buf[:])
}
