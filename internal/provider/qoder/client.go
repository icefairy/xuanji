// Package qoder 把 Qoder（qodercli / api3.qoder.sh）的免费模型接入璇玑的厂商账号池体系。
//
// 逆向来源：2026-09-18 对 qodercli 1.1.55 的实测分析，要点：
//   - 登录态在 ~/.qoder/.auth/user，AES-128-CBC（key/IV = machine_id 前 16 字节）
//   - 推理端点 /algo/api/v2/service/pro/sse/agent_chat_generation（COSY 签名 + 22 个 Cosy-* 头）
//   - 请求体经自定义字母表 Base64 + 外侧三等分交换（可逆编码，非加密）
//   - 响应是明文 SSE 信封，body 内是 OpenAI 格式 chunk 字符串
//
// ⚠️ 与 CodeBuddy / Cline 的关键差异：Qoder 的登录态**与本机 machine_id 绑定**，
// 换机器后令牌无法解密（已实测）。因此本池只承载「本机已登录的那一个账号」，
// 不提供导入他人账号的能力——多账号轮换在这家厂商上不可行。
//
// 有意**不**移植的部分：
//   - 内嵌认证 WASM：其导出的 prepareInferRequest / generate_runtime_auth_fields / model_cache_decrypt
//     全部已在 codec.go 里用标准库复刻（body codec / COSY 签名 / 凭证解密 / 目录解密），
//     引入 wazero + WASM 只增加体积与风险，不增加能力。
//   - 设备流登录（qoder.com 浏览器授权）：需要用户交互且产物与本机 machine_id 绑定，
//     直接复用本机 qodercli 已登录的凭证更简单可靠。
//   - 遥测 / 埋点 / campaign / endpoint 选举等客户端附属逻辑。
package qoder

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// 上游端点与协议常量。
const (
	// DefaultEndpoint 是 Qoder 推理端点基址。
	DefaultEndpoint = "https://api3.qoder.sh"
	// InferPath 是对话端点路径。
	InferPath = "/algo/api/v2/service/pro/sse/agent_chat_generation"
	// inferQuery 是对话端点固定 query（AgentId 是 URL 常量，不读请求体）。
	inferQuery = "?FetchKeys=llm_model_result&AgentId=agent_common&Encode=1"

	// CosyVersion 是客户端版本号，参与签名（Cosy-Version 头与 payload 同步）。
	CosyVersion = "1.1.55"
	// DefaultClientType / BusinessProduct / BusinessType / Scene 是场景标识。
	DefaultClientType      = "5"
	DefaultBusinessProduct = "cli"
	DefaultBusinessType    = "agent"
	DefaultScene           = "assistant"
)

// 本机凭证文件路径（与 qodercli 共用）。
const (
	// DefaultAuthDir 是 qodercli 的认证目录。
	DefaultAuthDir = ".qoder/.auth"
	// credentialFile 是登录态文件名。
	credentialFile = "user"
	// machineIDFile 是机器标识文件名（凭证密钥来源）。
	machineIDFile = "machine_id"
)

// Client 是与 Qoder 上游通信的 HTTP 客户端（与账号无关的部分）。
type Client struct {
	// Endpoint 推理端点基址，空则用 DefaultEndpoint。
	Endpoint string
	// OpenAPIEndpoint 认证/用户信息端点基址，空则用 DefaultOpenAPIEndpoint。
	OpenAPIEndpoint string
	// WebEndpoint 浏览器授权页基址，空则用 DefaultWebEndpoint。
	WebEndpoint string
	// HTTP 用于所有出站请求；nil 则用默认客户端。
	HTTP *http.Client
	// Version COSY 客户端版本号，空则用 CosyVersion。
	Version string
	// Log 可选日志（当前未使用，保留给后续排查）。
	Log func(format string, args ...any)
}

// NewClient 构造客户端。endpoint 为空则用官方端点；timeout<=0 则用 30s。
func NewClient(endpoint string, timeout time.Duration) *Client {
	if strings.TrimSpace(endpoint) == "" {
		endpoint = DefaultEndpoint
	}
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	return &Client{
		Endpoint: strings.TrimRight(endpoint, "/"),
		HTTP:     &http.Client{Timeout: timeout},
		Version:  CosyVersion,
	}
}

// SetHTTPClient 注入自定义 HTTP 客户端（测试/代理用）。
func (c *Client) SetHTTPClient(hc *http.Client) { c.HTTP = hc }

func (c *Client) endpoint() string {
	if c == nil || strings.TrimSpace(c.Endpoint) == "" {
		return DefaultEndpoint
	}
	return strings.TrimRight(c.Endpoint, "/")
}

func (c *Client) version() string {
	if c == nil || strings.TrimSpace(c.Version) == "" {
		return CosyVersion
	}
	return c.Version
}

func (c *Client) httpClient() *http.Client {
	if c == nil || c.HTTP == nil {
		return http.DefaultClient
	}
	return c.HTTP
}

// httpClientForStream 返回用于**流式**请求的客户端：清掉 Client.Timeout。
//
// Qoder 上游**只支持流式**（每个请求都以 SSE 信封返回，非流式由本地聚合），
// 因此推理请求全走此 client。
//
// 为什么必须清（2026-10-14 实测）：Go 的 `http.Client.Timeout` 覆盖整个请求生命周期，
// **包括读取响应体**，会在流式转发期间把长时间输出的 SSE 流硬截断
//（DB 实证：qoder status=502 duration=120023ms 而 ttft 仅 8003ms）。
// 流式时限应由调用方 ctx 与服务器 ReadTimeout 掌控。
//
// 返回浅拷贝（http.Client 可安全复制，共享同一 Transport 连接池）。
func (c *Client) httpClientForStream() *http.Client {
	base := c.httpClient()
	cp := *base
	cp.Timeout = 0
	return &cp
}

// InferURL 返回完整对话端点 URL。
func (c *Client) InferURL() string {
	return c.endpoint() + InferPath + inferQuery
}

// ---------------------------------------------------------------------------
// 本机凭证读取
// ---------------------------------------------------------------------------

// Credential 是本机 qodercli 登录态里本池关心的字段。
type Credential struct {
	UID                    string   `json:"uid"`
	Name                   string   `json:"name"`
	Email                  string   `json:"email"`
	AccessToken            string   `json:"access_token"`
	RefreshToken           string   `json:"refresh_token"`
	ExpireTime             int64    `json:"expire_time"`               // Unix 秒
	RefreshTokenExpireTime int64    `json:"refresh_token_expire_time"` // Unix 秒
	EncryptUserInfo        string   `json:"encrypt_user_info"`
	Key                    string   `json:"key"`
	DataPolicyAgreed       bool     `json:"data_policy_agreed"`
	OrganizationID         string   `json:"organization_id"`
	OrganizationTags       []string `json:"organization_tags"`
	LoginMethod            string   `json:"login_method"`
}

// authDir 解析认证目录。
//
// 空值优先取 $QODER_AUTH_DIR，其次是 $HOME/.qoder/.auth；支持 ~ 展开。
//
// ⚠️ 为什么要显式探 $HOME 而不是直接用 os.UserHomeDir()：后者依赖 HOME 环境变量，
// 而 supervisor 启动的进程**继承不到 HOME**（实测生产环境 /proc/<pid>/environ 里没有
// HOME）。此时 os.UserHomeDir() 返回错误，拼出来就变成相对路径 ".qoder/.auth"，
// 在 cwd 下找不到文件——表现为「明明登录过却说没登录」。这是 2026-09-18
// 部署时的真实故障，因此这里做两段兑底：环境变量 → 常见家目录。
func authDir(dir string) string {
	d := strings.TrimSpace(dir)
	if d == "" {
		d = strings.TrimSpace(os.Getenv("QODER_AUTH_DIR"))
	}
	if d == "" {
		if home := homeDir(); home != "" {
			d = filepath.Join(home, DefaultAuthDir)
		} else {
			d = DefaultAuthDir
		}
	}
	if strings.HasPrefix(d, "~") {
		if home := homeDir(); home != "" {
			d = filepath.Join(home, strings.TrimPrefix(strings.TrimPrefix(d, "~"), "/"))
		}
	}
	return d
}

// homeDir 尽力解析家目录：$HOME → os.UserHomeDir() → /root。
// 逐级兑底而不是只看一个来源，因为 supervisor/systemd 下的环境差异很大。
func homeDir() string {
	if h := strings.TrimSpace(os.Getenv("HOME")); h != "" {
		return h
	}
	if h, err := os.UserHomeDir(); err == nil && strings.TrimSpace(h) != "" {
		return h
	}
	// supervisor 下常见的守护进程家目录；qodercli 也装在这里。
	if st, err := os.Stat("/root"); err == nil && st.IsDir() {
		return "/root"
	}
	return ""
}

// LoadCredential 读取并解密本机 qodercli 的登录态。
//
// 登录态文件本身不含 machine_id（密钥在隔壁 machine_id 文件），两者必须成对使用。
// 任何失败都必须显式上报：静默产出空令牌会让账号在列表里看着正常却用不了。
func (c *Client) LoadCredential(dir string) (*Credential, string, error) {
	d := authDir(dir)
	machine, err := os.ReadFile(filepath.Join(d, machineIDFile))
	if err != nil {
		return nil, "", fmt.Errorf("读取 machine_id 失败（%s）: %w", d, err)
	}
	blob, err := os.ReadFile(filepath.Join(d, credentialFile))
	if err != nil {
		return nil, "", fmt.Errorf("读取 qoder 登录态失败（%s）: %w", d, err)
	}
	plain, err := DecryptCredential(string(blob), strings.TrimSpace(string(machine)))
	if err != nil {
		return nil, "", err
	}
	var cred Credential
	if err := json.Unmarshal(plain, &cred); err != nil {
		return nil, "", fmt.Errorf("解析 qoder 登录态失败: %w", err)
	}
	if strings.TrimSpace(cred.EncryptUserInfo) == "" || strings.TrimSpace(cred.Key) == "" {
		return nil, "", fmt.Errorf("qoder 登录态缺少运行时签名字段（encrypt_user_info / key），请重新执行 qodercli 登录")
	}
	return &cred, strings.TrimSpace(string(machine)), nil
}

// ---------------------------------------------------------------------------
// 额度查询
// ---------------------------------------------------------------------------

// UsageInfo 是 /sash/api/v2/me/usage 的响应（只取本池关心的字段）。
type UsageInfo struct {
	QoderUsage struct {
		UserID               string  `json:"userId"`
		UserType             string  `json:"userType"`
		UsageType            string  `json:"usageType"`
		IsQuotaExceeded      bool    `json:"isQuotaExceeded"`
		TotalUsagePercentage float64 `json:"totalUsagePercentage"`
		ExpiresAt            int64   `json:"expiresAt"`
		UserQuota            struct {
			Total      int64   `json:"total"`
			Used       int64   `json:"used"`
			Remaining  int64   `json:"remaining"`
			Percentage float64 `json:"percentage"`
			Unit       string  `json:"unit"`
		} `json:"userQuota"`
	} `json:"qoderUsage"`
}

// FetchUsage 查询账号当前额度（需要 access token）。
//
// 注意：免费模型（如 Qwen3.8-Flash）在 isQuotaExceeded=true 时依然可用——
// 实测个人免费号的 userQuota 全为 0 且 isQuotaExceeded=true，但 billable=false 的
// 免费模型照常出结果。因此本方法只用于展示，**不参与选号过滤**。
func (c *Client) FetchUsage(ctx context.Context, accessToken string) (*UsageInfo, error) {
	if strings.TrimSpace(accessToken) == "" {
		return nil, fmt.Errorf("缺少 access token")
	}
	url := "https://openapi.qoder.sh/sash/api/v2/me/usage"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "qoder/"+c.version())

	resp, err := c.httpClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("查询 qoder 额度失败: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("查询 qoder 额度失败: HTTP %d %s", resp.StatusCode, truncate(string(body), 200))
	}
	var out UsageInfo
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("解析 qoder 额度响应失败: %w", err)
	}
	return &out, nil
}

// ---------------------------------------------------------------------------
// 模型目录
// ---------------------------------------------------------------------------

// ModelConfig 是上游 model_config 字段的结构（透传给上游，字段名与上游一致）。
//
// 该结构直接序列化进 RemoteChatAsk 的 model_config 字段并参与签名，
// 字段名/顺序改动会导致上游拒绝，因此这里保持与上游目录一致的最小集。
type ModelConfig struct {
	Key            string  `json:"key"`
	Format         string  `json:"format"`
	Source         string  `json:"source"`
	Enable         bool    `json:"enable"`
	DisplayName    string  `json:"display_name,omitempty"`
	IsVL           bool    `json:"is_vl"`
	IsReasoning    bool    `json:"is_reasoning"`
	PriceFactor    float64 `json:"price_factor"`
	MaxInputTokens int     `json:"max_input_tokens"`
	IsFree         bool    `json:"is_free,omitempty"`
}

// ModelKeyToConfig 把客户端/璇玑侧的模型名映射为上游 model_config。
//
// 只做「名字 → 上游 key」的映射，其余字段用安全默认值：
// 上游以 key 为主键选模型，display_name 等仅用于展示。
func ModelKeyToConfig(model string) *ModelConfig {
	key := strings.TrimSpace(model)
	if key == "" {
		key = "qfmodel"
	}
	return &ModelConfig{
		Key:            key,
		Format:         "openai",
		Source:         "system",
		Enable:         true,
		IsVL:           true,
		IsReasoning:    true,
		PriceFactor:    0,
		MaxInputTokens: 180000,
	}
}

// 免费模型实测（2026-09-18）：qfmodel(Qwen3.8-Flash) 与 lite 返回 billable=false；
// 其余模型返回 {"pricingUrl":...} 错误（需付费套餐）。官方随时可能调整，
// 因此不在此硬编码白名单——上游会用自己的方式拒绝付费模型，网关照常透出错误。

// ---------------------------------------------------------------------------
// 小工具
// ---------------------------------------------------------------------------

// truncate 截断字符串用于日志/错误信息。
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

// formatUnixSeconds 把 Unix 秒格式化为十进制字符串（签名与 Cosy-Date 用）。
func formatUnixSeconds(t time.Time) string {
	return strconv.FormatInt(t.Unix(), 10)
}

// cryptoRead 是 crypto/rand.Read 的间接引用（便于测试注入）。
func cryptoRead(b []byte) (int, error) { return rand.Read(b) }

// readMachineID 读取本机 machine_id（旧的「导入本机登录态」兼容路径用）。
func readMachineID(dir string) (string, error) {
	b, err := os.ReadFile(filepath.Join(authDir(dir), machineIDFile))
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(b)), nil
}
