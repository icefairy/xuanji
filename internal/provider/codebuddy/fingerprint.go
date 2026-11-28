package codebuddy

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"
)

// 本文件移植自 Node 版 core/fingerprint.js：把发往腾讯后端的请求头伪装成官方
// codebuddy CLI，避免自报身份（旧版 UA 是 CodeBuddy-Proxy/1.0）被上游审计识别。
//
// 重要局限（务必知悉）：只对齐「请求头」。官方 CLI 每次还携带约 100KB 的
// CodeBuddy 系统提示词与工具定义，请求体特征与用量形态无法通过头部掩盖。
// 因此作用是「降低被识别的显眼度」，不是「隐形」，不能当作规避风控的保证。

// cliUserAgent 生成官方 CLI 风格的 User-Agent。
func cliUserAgent(version string) string {
	return fmt.Sprintf("CLI/%s CodeBuddy/%s", version, version)
}

// DetectCLIVersion 对外暴露本机 CLI 版本探测（main.go 建池时用它覆盖
// DefaultCLIVersion，让网关指纹随本机客户端一起升级）。
//
// 结果取「探测值」与「DefaultCLIVersion」中的较大者：目录名可能滞后于实际
// 二进制版本（实测本机 2.177.1 目录里放的就是 2.178.1 的二进制），也可能
// 因历史残留目录而偏低，取 max 保证不会对外宣称一个明显偏旧的版本。
func DetectCLIVersion() string {
	v := detectCLIVersion()
	if compareSemver(v, DefaultCLIVersion) < 0 {
		return DefaultCLIVersion
	}
	return v
}

// detectCLIVersion 探测本机已安装的 codebuddy CLI 最高版本号，
// 探测不到（未安装/不可读）时返回 DefaultCLIVersion。
// 与 Node 版一致：读 ~/.local/share/codebuddy/versions/ 下形如 x.y.z 的目录名。
func detectCLIVersion() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return DefaultCLIVersion
	}
	root := filepath.Join(home, ".local", "share", "codebuddy", "versions")
	entries, err := os.ReadDir(root)
	if err != nil {
		return DefaultCLIVersion
	}
	var versions []string
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		if isSemver(e.Name()) {
			versions = append(versions, e.Name())
		}
	}
	if len(versions) == 0 {
		return DefaultCLIVersion
	}
	sort.Slice(versions, func(i, j int) bool { return compareSemver(versions[i], versions[j]) < 0 })
	return versions[len(versions)-1]
}

// isSemver 判断是否为 x.y.z 形式的版本号。
func isSemver(s string) bool {
	parts := strings.Split(s, ".")
	if len(parts) != 3 {
		return false
	}
	for _, p := range parts {
		if p == "" {
			return false
		}
		if _, err := strconv.Atoi(p); err != nil {
			return false
		}
	}
	return true
}

// compareSemver 按数值逐段比较版本号，返回 -1/0/1。
func compareSemver(a, b string) int {
	as, bs := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < 3; i++ {
		ai, _ := strconv.Atoi(as[i])
		bi, _ := strconv.Atoi(bs[i])
		if ai != bi {
			if ai < bi {
				return -1
			}
			return 1
		}
	}
	return 0
}

// randomHex 生成 n 字节的十六进制字符串。
func randomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		// 极少见；退化用时间戳填充，保证长度与格式稳定
		for i := range b {
			b[i] = byte(time.Now().UnixNano() >> (i * 8))
		}
	}
	return hex.EncodeToString(b)
}

// uuidv7 生成时间有序的 UUIDv7（与官方 CLI 的会话/请求 id 形态一致）。
func uuidv7() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		for i := range b {
			b[i] = byte(time.Now().UnixNano() >> (i * 8))
		}
	}
	ms := uint64(time.Now().UnixMilli())
	b[0] = byte(ms >> 40)
	b[1] = byte(ms >> 32)
	b[2] = byte(ms >> 24)
	b[3] = byte(ms >> 16)
	b[4] = byte(ms >> 8)
	b[5] = byte(ms)
	b[6] = (b[6] & 0x0f) | 0x70 // version 7
	b[8] = (b[8] & 0x3f) | 0x80 // variant 10
	h := hex.EncodeToString(b)
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

// ConversationIDFromJSON 对外暴露会话 id 派生（转发层用消息内容算 x-conversation-id）。
func ConversationIDFromJSON(messages []byte) string {
	return conversationIDFrom(messages)
}

// conversationIDFrom 由消息内容派生会话 id：同一段对话的连续请求共享
// x-conversation-id，更接近官方行为（官方一次会话内该 id 稳定）。
func conversationIDFrom(messages []byte) string {
	if len(messages) == 0 {
		return uuidv7()
	}
	h := sha256.Sum256(messages)
	s := hex.EncodeToString(h[:])
	return s[0:8] + "-" + s[8:12] + "-7" + s[13:16] + "-8" + s[17:20] + "-" + s[20:32]
}

// stainlessOS 返回官方在 x-stainless-os 上的取值（Linux 首字母大写）。
func stainlessOS() string {
	switch runtime.GOOS {
	case "linux":
		return "Linux"
	case "darwin":
		return "Mac OS X"
	case "windows":
		return "Windows"
	default:
		return runtime.GOOS
	}
}

// stainlessArch 返回官方在 x-stainless-arch 上的取值。
func stainlessArch() string {
	switch runtime.GOARCH {
	case "amd64":
		return "x64"
	case "arm64":
		return "arm64"
	case "386":
		return "ia32"
	default:
		return runtime.GOARCH
	}
}

// cliHeaders 构建官方 CLI 风格的基础请求头（不含 Authorization / Content-Type / Accept）。
// conversationID 为空时每次随机生成。
func (c *Client) cliHeaders(conversationID string) map[string]string {
	v := c.cliVersion()
	traceID := randomHex(16)
	spanID := randomHex(8)
	parentSpanID := randomHex(8)
	requestID := uuidv7()
	if conversationID == "" {
		conversationID = uuidv7()
	}
	return map[string]string{
		"User-Agent":                  cliUserAgent(v),
		"X-Product":                   "SaaS",
		"X-IDE-Name":                  "CLI",
		"X-IDE-Type":                  "CLI",
		"X-IDE-Version":               v,
		"X-Codebuddy-Request":         "1",
		"X-Requested-With":            "XMLHttpRequest",
		"X-Agent-Type":                "main",
		"X-Agent-Intent":              "craft",
		// X-Agent-Runtime 标识对话运行形态（2.176 起官方 CLI 必发）：
		// local-agent（本地对话）/ cloud-agent（云端对话）/ agent-agent（A2A），
		// 未指定或其他值为 other。网关转发属于「普通后端调用」，取 other。
		"X-Agent-Runtime":             "other",
		"X-Agent-Purpose":             "conversation",
		// X-Product-Version 与 X-IDE-Version 同值（官方 CLI 二者一致）。
		// 注意：X-Compaction / X-Context-Compacted 仅在上下文压缩时发送，
		// X-Wb-Uid 仅 WorkBuddy 场景发送，此处均不伪造，避免与真实会话自相矛盾。
		"X-Product-Version":           v,
		"X-Private-Data":              "false",
		"X-Conversation-Id":           conversationID,
		"X-Conversation-Message-Id":   uuidv7(),
		"X-Conversation-Request-Id":   requestID,
		"X-Root-Request-Id":           requestID,
		"X-Request-Id":                requestID,
		"Traceparent":                 "00-" + traceID + "-" + spanID + "-01",
		"X-Trace-Id":                  traceID,
		"B3":                          traceID + "-" + spanID + "-1-" + parentSpanID,
		"X-B3-Traceid":                traceID,
		"X-B3-Spanid":                 spanID,
		"X-B3-Parentspanid":           parentSpanID,
		"X-B3-Sampled":                "1",
		"X-Stainless-Lang":            "js",
		"X-Stainless-Package-Version": c.sdkVersion(),
		"X-Stainless-Runtime":         "node",
		"X-Stainless-Runtime-Version": c.runtimeVersion(),
		"X-Stainless-Os":              stainlessOS(),
		"X-Stainless-Arch":            stainlessArch(),
		"X-Stainless-Retry-Count":     "0",
	}
}

func (c *Client) sdkVersion() string {
	if c == nil || c.SDKVersion == "" {
		return DefaultSDKVersion
	}
	return c.SDKVersion
}

func (c *Client) runtimeVersion() string {
	if c == nil || c.RuntimeVersion == "" {
		return DefaultRuntimeVersion
	}
	return c.RuntimeVersion
}

// withCLIHeaders 把 CLI 指纹头合并进既有 headers，仅在调用方未设置同名头时补齐
// （避免覆盖签到/积分有意使用的 WorkBuddy 身份）。
// 同时剥离代理特有的 X-No-* 头，防止与伪装身份自相矛盾。
func (c *Client) withCLIHeaders(headers map[string]string, conversationID string) map[string]string {
	out := make(map[string]string, len(headers)+32)
	for k, v := range headers {
		if strings.HasPrefix(strings.ToLower(k), "x-no-") {
			continue
		}
		out[k] = v
	}
	for k, v := range c.cliHeaders(conversationID) {
		if !hasHeader(out, k) {
			out[k] = v
		}
	}
	return out
}

// hasHeader 大小写不敏感地判断是否存在某个头。
func hasHeader(headers map[string]string, name string) bool {
	lower := strings.ToLower(name)
	for k := range headers {
		if strings.ToLower(k) == lower {
			return true
		}
	}
	return false
}

// noAuthHeaders 是未鉴权链路（OAuth 申请 state / 轮询 token）的请求头：
// 保留 X-No-* 语义，UA 伪装成官方 CLI。
func (c *Client) noAuthHeaders() map[string]string {
	return noAuthHeadersAt(c.endpoint(), c.cliVersion())
}

// noAuthHeadersAt 在指定端点上构造未鉴权请求头（X-Domain 取该端点 host）。
func noAuthHeadersAt(endpoint, cliVersion string) map[string]string {
	if strings.TrimSpace(cliVersion) == "" {
		cliVersion = DefaultCLIVersion
	}
	return map[string]string{
		"X-No-Authorization":   "true",
		"X-No-User-Id":         "true",
		"X-No-Enterprise-Id":   "true",
		"X-No-Department-Info": "true",
		"X-Domain":             hostOf(endpoint),
		"User-Agent":           cliUserAgent(cliVersion),
	}
}

// platformOfEndpoint 由端点反查平台（未知端点返回空串）。
func platformOfEndpoint(endpoint string) string {
	h := strings.ToLower(hostOf(endpoint))
	for p, ep := range PlatformEndpoints {
		if hostOf(ep) == h {
			return p
		}
	}
	return ""
}

// hostOf 取 URL 的 host 部分（非法 URL 时返回默认后端 host）。
func hostOf(raw string) string {
	s := raw
	if i := strings.Index(s, "://"); i >= 0 {
		s = s[i+3:]
	}
	if i := strings.IndexAny(s, "/?#"); i >= 0 {
		s = s[:i]
	}
	if s == "" {
		return "copilot.tencent.com"
	}
	return s
}
