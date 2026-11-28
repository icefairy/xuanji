package qoder

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
)

// 本文件实现「运行时签名字段」的自产算法（encrypt_user_info / key）。
//
// 上游认证靠的是这两个字段，而不是 access_token 本身：
//   - encrypt_user_info：AES-128-CBC 加密的身份 JSON（uid / org / 数据策略）
//   - key：用上游固定 RSA-1024 公钥加密上面那把对称密钥
//
// 关键结论（2026-09-18 实测）：服务端**不校验**这两个字段是否由官方客户端生成，
// 只要能用 pinned 公钥解出对称密钥、再解出合法身份 JSON 即接受。因此璇玑可以
// 自己生成，无需从 qodercli 复制、也不需要内嵌认证 WASM。
//
// 算法细节（与官方实现逐字节对齐，见 docs：runtime auth fields）：
//  1. 读 16 字节随机数 R，逐字节反转得 U
//  2. 按 UUID v4 打掩码：U[6] 高 4 位置 0100，U[8] 高 2 位置 10
//  3. 对称密钥 K = lowercase_hex(U)[:16] 的 16 个 ASCII 字节（**不是** hex 解码）
//  4. AES-128-CBC(key=K, iv=K) + PKCS#7 加密身份 JSON → encrypt_user_info（标准 Base64）
//  5. RSA PKCS#1 v1.5 加密 K（PS 109 字节且每字节非零）→ key（标准 Base64）

// runtimePublicKeyPEM 是上游用于加密对称密钥的 pinned RSA-1024 公钥。
// 它从官方认证 WASM 中提取，是**非秘密公钥**（用于互操作复现）。
//
// 注意：WASM 里还有一个 2048-bit 的 profile 公钥，别混用。
const runtimePublicKeyPEM = `-----BEGIN PUBLIC KEY-----
MIGfMA0GCSqGSIb3DQEBAQUAA4GNADCBiQKBgQDA8iMH5c02LilrsERw9t6Pv5Nc
4k6Pz1EaDicBMpdpxKduSZu5OANqUq8er4GM95omAGIOPOh+Nx0spthYA2BqGz+l
6HRkPJ7S236FZz73In/KVuLnwI8JJ2CbuJap8kvheCCZpmAWpb/cPx/3Vr/J6I17
XcW+ML9FoCI6AOvOzwIDAQAB
-----END PUBLIC KEY-----`

// runtimeKeyLen 是对称密钥长度（AES-128）。
const runtimeKeyLen = 16

// RuntimeFields 是自产的运行时签名字段。
type RuntimeFields struct {
	EncryptUserInfo string `json:"encrypt_user_info"`
	Key             string `json:"key"`
}

// identityPayload 是被加密的身份 JSON。
//
// ⚠️ 字段顺序与序列化方式都会进入 AES 明文（算法对 raw bytes 加密），
// 因此这里用固定顺序的 struct 而非 map，保证每次生成结果稳定可比对。
type identityPayload struct {
	UID              string   `json:"uid"`
	OrganizationID   string   `json:"organization_id"`
	OrganizationTags []string `json:"organization_tags"`
	DataPolicyAgreed bool     `json:"data_policy_agreed"`
}

// GenerateRuntimeFields 为给定账号生成运行时签名字段。
//
// uid/org/tags/dataPolicy 全部来自本地账号记录，因此**完全不依赖 qodercli**
// 或任何其它外部进程。每次调用使用新随机数（与官方行为一致：每个会话一套）。
func GenerateRuntimeFields(uid, orgID string, orgTags []string, dataPolicyAgreed bool) (*RuntimeFields, error) {
	if uid == "" {
		return nil, errors.New("uid 不能为空")
	}
	if orgTags == nil {
		// 官方实现对 nil 与空 slice 不等价：nil 会被拒。这里统一成非 nil 空 slice。
		orgTags = []string{}
	}

	// ① 生成对称密钥 K（16 个 ASCII 字节）。
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return nil, fmt.Errorf("读取随机数失败: %w", err)
	}
	var u [16]byte
	for i := range raw {
		u[i] = raw[len(raw)-1-i]
	}
	u[6] = (u[6] & 0x0f) | 0x40
	u[8] = (u[8] & 0x3f) | 0x80
	key := []byte(hex.EncodeToString(u[:])[:runtimeKeyLen])

	// ② 加密身份 JSON。
	payload, err := json.Marshal(identityPayload{
		UID:              uid,
		OrganizationID:   orgID,
		OrganizationTags: orgTags,
		DataPolicyAgreed: dataPolicyAgreed,
	})
	if err != nil {
		return nil, fmt.Errorf("序列化身份载荷失败: %w", err)
	}
	ciphertext, err := aesCBCEncryptPKCS7(payload, key, key)
	if err != nil {
		return nil, fmt.Errorf("加密身份载荷失败: %w", err)
	}

	// ③ 用 pinned 公钥加密 K。
	pub, err := runtimePublicKey()
	if err != nil {
		return nil, err
	}
	encryptedKey, err := rsa.EncryptPKCS1v15(rand.Reader, pub, key)
	if err != nil {
		return nil, fmt.Errorf("RSA 加密对称密钥失败: %w", err)
	}

	return &RuntimeFields{
		EncryptUserInfo: base64.StdEncoding.EncodeToString(ciphertext),
		Key:             base64.StdEncoding.EncodeToString(encryptedKey),
	}, nil
}

// runtimePublicKey 解析 pinned 公钥（结果被缓存，避免每次转发都解析 PEM）。
var cachedRuntimePubKey *rsa.PublicKey

func runtimePublicKey() (*rsa.PublicKey, error) {
	if cachedRuntimePubKey != nil {
		return cachedRuntimePubKey, nil
	}
	block, rest := pem.Decode([]byte(runtimePublicKeyPEM))
	if block == nil || block.Type != "PUBLIC KEY" || len(rest) != 0 {
		return nil, errors.New("pinned 运行时公钥 PEM 非法")
	}
	parsed, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("解析 pinned 运行时公钥失败: %w", err)
	}
	pub, ok := parsed.(*rsa.PublicKey)
	if !ok {
		return nil, fmt.Errorf("pinned 运行时公钥类型 %T 不是 RSA", parsed)
	}
	if pub.N.BitLen() != 1024 {
		return nil, fmt.Errorf("pinned 运行时公钥应为 1024 位，实际 %d", pub.N.BitLen())
	}
	cachedRuntimePubKey = pub
	return pub, nil
}

// aesCBCEncryptPKCS7 是 AES-CBC + PKCS#7 加密。
func aesCBCEncryptPKCS7(plain, key, iv []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	n := aes.BlockSize - len(plain)%aes.BlockSize
	padded := make([]byte, len(plain)+n)
	copy(padded, plain)
	for i := len(plain); i < len(padded); i++ {
		padded[i] = byte(n)
	}
	out := make([]byte, len(padded))
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(out, padded)
	return out, nil
}

// decryptIdentityForTest 用给定对称密钥解出身份 JSON（**仅供测试**）。
// 它的价值是让测试能独立复核「自产的密文确实可被解开」，而不是只自证加密成功。
func decryptIdentityForTest(ciphertextB64 string, key []byte) ([]byte, error) {
	ct, err := base64.StdEncoding.DecodeString(ciphertextB64)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	if len(ct) == 0 || len(ct)%aes.BlockSize != 0 {
		return nil, errors.New("密文长度非法")
	}
	pt := make([]byte, len(ct))
	cipher.NewCBCDecrypter(block, key).CryptBlocks(pt, ct)
	return pkcs7Unpad(pt, aes.BlockSize)
}

// validateRSACiphertext 校验 RSA 密文的合法性：长度等于模长且小于模数。
func validateRSACiphertext(ctB64 string, pub *rsa.PublicKey) error {
	ct, err := base64.StdEncoding.DecodeString(ctB64)
	if err != nil {
		return err
	}
	if len(ct) != pub.Size() {
		return fmt.Errorf("RSA 密文长度 %d != 模长 %d", len(ct), pub.Size())
	}
	if new(big.Int).SetBytes(ct).Cmp(pub.N) >= 0 {
		return errors.New("RSA 密文不小于模数")
	}
	return nil
}
