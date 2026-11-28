// Package vendor 定义「厂商账号池」的共享契约。
//
// 背景：璇玑把原本独立运行的 vendor proxy（CodeBuddy-Proxy、Cline-Proxy 等）
// 内嵌进网关，由 internal/provider/<vendor> 各自实现选号、令牌刷新、换号重试。
// 网关注册表、转发链路、管理接口都只依赖本包的类型与接口，不依赖具体厂商实现。
//
// 以简驭繁：这里只放各厂商**确实共有**的东西。厂商独有能力（CodeBuddy 的每日
// 签到、OAuth 网页登录等）不进接口——那种差异用类型断言在 admin 层处理，
// 避免为了统一而给所有厂商塞一堆空实现。
package vendor

import (
	"context"
	"errors"
	"io"
	"time"

	"github.com/icefairy/xuanji/internal/store"
)

// Usage 是 token 用量（与 OpenAI 字段对齐，额外含缓存命中）。
type Usage struct {
	PromptTokens     int64 `json:"prompt_tokens"`
	CompletionTokens int64 `json:"completion_tokens"`
	TotalTokens      int64 `json:"total_tokens"`
	// CachedTokens 前缀缓存命中（prompt_cache_hit_tokens 或 prompt_tokens_details.cached_tokens）。
	CachedTokens int64 `json:"cached_tokens,omitempty"`
}

// CreditResource 是积分资源包明细（各厂商字段不同，仅 CodeBuddy 填充）。
type CreditResource struct {
	// ResourceID 是上游资源包实例的唯一 id（CodeBuddy 的 ResourceId）。
	// 「同一资源包被消耗」与「新增一个资源包」只能靠它区分——积分总额变动
	// 无法分辨是消耗还是发放，Daily Active 观测因此依赖本字段。
	ResourceID string `json:"resource_id,omitempty"`
	// CreatedAt 是资源包创建时间（上游 CreateTime，Unix 毫秒；0=未知）。
	CreatedAt   int64  `json:"created_at,omitempty"`
	PackageCode string `json:"package_code"`
	PackageName string `json:"package_name"`
	Left        int64  `json:"left"`
	Total       int64  `json:"total"`
	Used        int64  `json:"used"`
	ExpireAt    string `json:"expire_at"`
}

// Credits 是账号额度查询结果。
// 厂商无额度概念时（如 Cline）可只填 UsageLeft/UsageTotal 或全部留 0。
type Credits struct {
	UsageLeft  int64            `json:"usage_left"`
	UsageTotal int64            `json:"usage_total"`
	UsageUsed  int64            `json:"usage_used"`
	Resources  []CreditResource `json:"resources"`
}

// ForwardOptions 是转发参数。
type ForwardOptions struct {
	// Path 上游相对路径；空则用该厂商的默认对话路径。
	Path string
	// Body 请求体（已按上游要求处理过的 JSON 字节）。
	Body []byte
	// Stream 客户端是否要流式。
	Stream bool
	// ConversationID 会话 id（由消息内容派生，同会话内稳定）。
	ConversationID string
	// ForcedAccountID 显式指定账号（>0 时只试该账号，不换号）。
	ForcedAccountID int64
	// MaxAttempts 换号重试上限；0 用厂商默认值。
	MaxAttempts int
	// Timeout 单次上游请求超时（秒）；0 用客户端默认。
	Timeout int
}

// ForwardResult 是一次账号感知转发的产物。
type ForwardResult struct {
	// Status 上游 HTTP 状态码。
	Status int
	// Body 非流式响应体（流式时为空）。
	Body []byte
	// Stream 流式响应体（未开始读时为 nil）；调用方负责 Close。
	Stream io.ReadCloser
	// ContentType 上游响应 Content-Type。
	ContentType string
	// AccountID / AccountName 实际承接本次请求的账号（计费与排查用）。
	AccountID   int64
	AccountName string
	// Attempts 实际尝试的账号数。
	Attempts int
	// LastError 池内换号重试期间最后一次失败原因（成功时为空）。
	//
	// 为什么需要：池对外只返回终态（成功 / 429 exhausted），中间的换号细节
	// 原本只写 INFO 级 stderr（生产未开 debug 等于没有）。上层把它写进
	// request_log.error_detail，管理页才能看到「账号 17 429 冷却中」而不是
	// 一个无信息量的 status=0。
	LastError string
	// Usage 非流式聚合得到的 usage（可能为 nil）。
	Usage *Usage
}

// StreamReformatter 是厂商「流式响应需要重新格式化」时实现的附加能力。
//
// 为什么单开一个可选接口：多数厂商（CodeBuddy/Cline）的 SSE 本身就是 OpenAI chunk
// 的裸流，璇玑可以直接逐行透传；而 Qoder 上游是自带的 SSE 信封
// （data:{"headers":…,"body":"<chunk JSON 字符串>",…} + event:finish），
// 必须先拆信封再交给客户端。用接口而不是给 Pool 加方法：
// 没有该需求的厂商不必写空实现。
type StreamReformatter interface {
	// ReformatStream 从 body 读取上游流，把符合 OpenAI SSE 规范的内容写入 w
	// （逐 chunk 的 data: 行，并以 data: [DONE] 收尾）。
	// model 是应当回写给客户端的模型名（上游常返回自己的内部模型名，需改写）。
	ReformatStream(w io.Writer, body io.Reader, model string) error
}

// ErrNoAccounts 表示「账号池里没有可用账号」（没导入 / 全部禁用 / 全在冷却 /
// 本次请求已把它们都试过）。//
// 为什么要一个共享哨兵：这是**账号侧本地状态**，上游根本没被请求过，不能证明
// 上游不健康。2026-09-18 实测：qoder 池因付费墙请求把账号冷却后返回该错误，
// 上层无条件 MarkFailedWithReason，加上重试循环放大，**1 个客户端请求就记了
// 10 次健康失败**（fails=1..10）把上游判成 dead，而同一时刻健康探测仍是
// healthy——当天此类标记 346 条。各厂商的池应把「无可用账号」错误用 %w 包上
// 本哨兵，转发链路据此跳过故障标记（仍照常 failover 到下一个上游）。
var ErrNoAccounts = errors.New("账号池无可用账号")

// ProbeResult 是一次账号探测的结果。
//
// 为什么不直接用 error 表达：探测失败往往有多种「不是错但不可用」的状态
// （上游 11128 封禁、429 限流、模型下线），调用方需要把 Detail 直接展示给
// 管理员，而不是把它跟「网络错误」混为一谈。
type ProbeResult struct {
	OK bool
	// Detail 是人类可读的结论（成功时为模型名，失败时为上游原因）。
	Detail string
}

// AccountProber 是可选能力：对账号发一次**真实对话请求**验证可用性。
//
// 为什么不放进 Pool 主接口：Cline/Qoder 等厂商的池并没有稳定的「免费探测模型」，
// 强行塞进主接口会让它们被迫写毫无意义的空实现（与 codebuddy 专属能力同为
// 「用类型断言而非空实现」的原则，见 admin 的 codebuddyPoolFor）。
//
// 需求背景（2026-10-19）：旧的「测试」按钮只做「刷新 token + 查积分」，
// 对任何对话请求都返回 11128 的账号依然报 ok=true——封禁/限流/模型下线全都
// 测不出来，还会无条件清掉冷却，比不测更危险。
type AccountProber interface {
	// ProbeAccount 用该账号发一次最小对话请求。
	// 返回的 error 仅表示「探测过程本身失败」（如读不到账号），
	// 上游给出的失败结论放在 ProbeResult.OK/Detail 里。
	ProbeAccount(ctx context.Context, a *store.VendorAccount) (*ProbeResult, error)
}

// Pool 是厂商账号池的通用能力：选号转发 + 令牌保鲜 + 额度查询。
//
// 实现方（internal/provider/codebuddy、internal/provider/cline 等）需保证
// 方法并发安全，并自行处理「换号重试」——对本接口调用方而言一次 Forward 即终态。
type Pool interface {
	// Vendor 返回厂商标识（与上游配置 upstream.<name>.vendor 对应）。
	Vendor() string

	// Forward 执行账号感知转发：选号 → 确保令牌有效 → 请求上游 → 失败换号重试。
	// 成功时返回上游响应（流式未读取，由调用方消费）；全部失败返回上游状态码与响应体。
	Forward(ctx context.Context, opts ForwardOptions) (*ForwardResult, error)

	// EnsureValidToken 确保账号令牌可用（临近过期则先刷新并写回 DB）。
	EnsureValidToken(ctx context.Context, a *store.VendorAccount) error

	// RefreshCredits 查询并缓存账号额度，供池模式跳过已耗尽账号。
	// 厂商无额度概念时返回零值 Credits 与 nil error。
	RefreshCredits(ctx context.Context, a *store.VendorAccount) (*Credits, error)

	// ClearCooldown 手动解除账号冷却（人工确认账号已恢复时调用）。
	ClearCooldown(id int64)

	// IsCoolingDown 报告账号是否处于冷却中。
	IsCoolingDown(id int64) bool

	// CooldownUntil 返回账号冷却到期时间（未冷却为零值）。管理界面展示预计恢复时刻用。
	CooldownUntil(id int64) time.Time
}

// ---------------------------------------------------------------------------
// 按日统计口径
// ---------------------------------------------------------------------------

// StatTimeZone 是「今日」口径统一使用的时区（与 CodeBuddy 签到口径一致）。
//
// 为什么统一放在共享包：按日计数（vendor_use_daily）、今日消耗快照
// （vendor_credit_snapshot）、签到日（last_checkin_date）三者必须用同一个
// 自然日边界，否则同一条记录会在两列里被算到不同的天。
const StatTimeZone = "Asia/Shanghai"

var statLoc = func() *time.Location {
	loc, err := time.LoadLocation(StatTimeZone)
	if err != nil || loc == nil {
		return time.UTC
	}
	return loc
}()

// DayKey 返回 t 在统一统计时区下的自然日 key（YYYY-MM-DD）。
func DayKey(t time.Time) string {
	return t.In(statLoc).Format("2006-01-02")
}

// TodayKey 返回当前时刻的自然日 key（统一统计时区）。
func TodayKey() string {
	return DayKey(time.Now())
}
