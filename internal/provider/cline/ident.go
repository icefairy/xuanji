package cline

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"time"
)

// 本文件移植自 Cline-Proxy 的 internal/kit/ident.go（只取必要部分）。
//
// Cline 用 <毫秒时间戳>_<5位小写字母数字> 作为任务 id（实测真包样例 1789211082603_xsg83），
// 同时放在 X-Task-ID 头和 body.session_id 字段。璇玑每次转发生成一个新的。

const idCharset = "abcdefghijklmnopqrstuvwxyz0123456789"

// randIntn 返回 [0,n) 的随机整数（n<=0 返回 0）。
func randIntn(n int) int {
	if n <= 0 {
		return 0
	}
	b := make([]byte, 4)
	if _, err := rand.Read(b); err != nil {
		return 0
	}
	v := int(b[0])<<24 | int(b[1])<<16 | int(b[2])<<8 | int(b[3])
	if v < 0 {
		v = -v
	}
	return v % n
}

// RandID 生成 n 位随机小写字母数字串（Cline 任务 id 后缀风格）。
func RandID(n int) string {
	if n <= 0 {
		return ""
	}
	b := make([]byte, n)
	for i := range b {
		b[i] = idCharset[randIntn(len(idCharset))]
	}
	return string(b)
}

// ClineTaskID 生成真实 Cline 3.0.61 格式的任务 ID: <毫秒时间戳>_<5位随机>。
func ClineTaskID() string {
	return fmt.Sprintf("%d_%s", time.Now().UnixMilli(), RandID(5))
}

// randHex 生成 n 字节的十六进制串（保留给 session 型标识使用）。
func randHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return ""
	}
	return hex.EncodeToString(b)
}
