package cline

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/icefairy/xuanji/internal/provider/vendor"
	"github.com/icefairy/xuanji/internal/store"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// 本文件移植自 Cline-Proxy 的 proxy.go（callClineAPI / buildUpstreamBody / clineHeaders
// / handleNonStreamResponseWithUsage / parseInferenceCapDuration）。
//
// Cline 与 OpenAI 协议的差异全部收敛在本文件：
//   - 端点 /api/v1/chat/completions（不是 /v1/...）
//   - 会话 id 同时出现在 X-Task-ID 头与 body.session_id 字段，格式 <毫秒>_<5位随机>
//   - body 必须有 reasoning_effort（默认 high）与 max_tokens（默认 128000）
//   - 令牌是 workos: 前缀；401 时刷新一次并重试
//   - 429 的额度耗尽用响应体 "Try again in 17h 59m" 表达恢复时间

// 请求体默认值（与 Cline-Proxy 一致）。
const (
	defaultMaxTokens       = 128000
	defaultReasoningEffort = "high"
)

// passThroughKeys 是允许从客户端请求透传到 Cline 的字段。
// 白名单而非黑名单：Cline 对未知字段较敏感，显式列举更安全。
var passThroughKeys = []string{
	"temperature", "top_p", "top_k", "stop", "stop_sequences",
	"frequency_penalty", "presence_penalty", "seed", "tools", "tool_choice",
	"parallel_tool_calls", "response_format", "user", "metadata",
	"stream_options", "logit_bias", "n",
}

// Forward 执行账号感知转发：选号 → 确保令牌有效 → 请求上游 → 失败换号重试。
//
// 换号条件与 Node 版一致：429 / 5xx / 连接层错误才换号；其余 4xx 是请求本身的问题，
// 换号无意义（直接返回给调用方）。
func (p *Pool) Forward(ctx context.Context, opts vendor.ForwardOptions) (*vendor.ForwardResult, error) {
	path := opts.Path
	if path == "" {
		path = ChatPath
	}
	// Cline 部分模型（RequiresStream）只接受流式；Cline-Proxy 的做法是：
	// 客户端要非流式时，仍以流式请求上游，再在本地聚合 SSE → chat.completion。
	// 这里沿用同一策略：非流式统一走「上游流式 + 本地聚合」，避免因模型差异反复试错。
	upstreamStream := opts.Stream || isChatPath(path)

	maxAttempts := opts.MaxAttempts
	if maxAttempts <= 0 {
		maxAttempts = DefaultMaxAccountAttempts
	}
	if opts.ForcedAccountID > 0 {
		maxAttempts = 1
	}

	tried := make(map[int64]bool, maxAttempts)
	var lastStatus int
	var lastErr error

	for attempt := 0; attempt < maxAttempts; attempt++ {
		// 客户端已断连（context canceled）：不再换号，也不冷却账号。
		// 一次断连会把候选账号全试一遍并把它们全部冷却 5 分钟（线上 cline 仅 3 个
		// 账号 → 池直接变空，后续正常请求无号可用，被上层当成上游故障）。
		// 通用转发路径有同样保护（proxy.go 循环开头的 r.Context().Err() 判定）。
		// 2026-09-17 日志实测：一次断连同一秒连打 3 条
		// `上游连接失败，换下一个账号 error="...: context canceled"`。
		if cerr := ctx.Err(); cerr != nil {
			return nil, cerr
		}
		var acct *store.VendorAccount
		var err error
		if opts.ForcedAccountID > 0 {
			acct, err = p.store.GetVendorAccount(opts.ForcedAccountID)
			if err != nil {
				return nil, fmt.Errorf("指定账号不存在: %w", err)
			}
		} else {
			acct, err = p.PickAccount(tried)
			if err != nil {
				if attempt == 0 {
					return nil, err
				}
				break
			}
		}
		tried[acct.ID] = true

		if err := p.EnsureValidToken(ctx, acct); err != nil {
			p.log.Warn("cline 账号令牌不可用，换下一个", "account_id", acct.ID, "error", err)
			lastErr = err
			lastStatus = http.StatusUnauthorized
			continue
		}

		// 记录使用次数与最近使用时间（管理界面「用量」列读的就是它）；
		// 同时累加当日计数（vendor.DayKey 统一时区，与签到口径一致）
		if uerr := p.store.MarkVendorAccountUsed(acct.ID, p.nowFunc().UnixMilli(), vendor.DayKey(p.nowFunc())); uerr != nil {
			p.log.Debug("cline 记录账号使用次数失败", "account_id", acct.ID, "error", uerr)
		}

		res, err := p.forwardOnce(ctx, acct, path, opts, upstreamStream)
		if err != nil {
			lastErr = err
			lastStatus = 0
			p.markCooldownFor(acct.ID, NetworkErrorCooldown)
			p.log.Warn("cline 上游连接失败，换下一个账号", "account_id", acct.ID, "error", err)
			continue
		}

		// 成功或不可重试的 4xx：直接返回
		if res.Status < 400 || !IsRetryableStatus(res.Status) {
			return res, nil
		}

		lastStatus = res.Status
		if res.Stream != nil {
			res.Stream.Close()
			res.Stream = nil
		}
		if res.Status == http.StatusTooManyRequests {
			p.markCooldownFor(acct.ID, cooldownFromBody(string(res.Body)))
		}
		p.log.Warn("cline 上游可重试错误，换下一个账号",
			"account_id", acct.ID, "status", res.Status, "attempt", attempt+1,
			"body", truncate(string(res.Body), 200))
	}

	if lastErr != nil && lastStatus == 0 {
		return nil, lastErr
	}
	// 全部账号耗尽：返回干净的 429，响应体刻意不含欠费关键词，
	// 避免璇玑的 arrears 检测把整条上游标成欠费（账号级额度耗尽可自愈）。
	return &vendor.ForwardResult{
		Status:      http.StatusTooManyRequests,
		Body:        exhaustedBody(),
		ContentType: "application/json",
		Attempts:    len(tried),
	}, nil
}

// IsRetryableStatus 判断上游状态码是否应「换账号重试」。
// 429（额度耗尽/限流）与 5xx（上游故障）换号有意义；其余 4xx 是请求本身的问题。
func IsRetryableStatus(status int) bool {
	if status == http.StatusTooManyRequests {
		return true
	}
	return status >= 500
}

// exhaustedBody 是「全部账号不可用」的中性响应体（避开 arrears 关键词）。
func exhaustedBody() []byte {
	return []byte(`{"error":{"message":"all cline accounts are temporarily unavailable, please retry later","type":"rate_limit_error","code":"upstream_accounts_exhausted"}}`)
}

// cooldownFromBody 从 429 响应体解析恢复时长；解析不出时用默认冷却。
func cooldownFromBody(body string) time.Duration {
	if d := parseInferenceCapDuration(body); d > 0 {
		return d
	}
	return DefaultCooldown
}

// isChatPath 判断是否对话端点（对话端点需要 session_id / max_tokens 等 Cline 专属字段）。
func isChatPath(path string) bool {
	return strings.HasSuffix(path, "/chat/completions")
}

// forwardOnce 用指定账号向 Cline 发起一次请求（不做换号重试）。
func (p *Pool) forwardOnce(
	ctx context.Context,
	acct *store.VendorAccount,
	path string,
	opts vendor.ForwardOptions,
	upstreamStream bool,
) (*vendor.ForwardResult, error) {
	taskID := ClineTaskID()
	body := buildUpstreamBody(opts.Body, taskID, upstreamStream)

	if opts.Timeout > 0 && !opts.Stream {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(opts.Timeout)*time.Second)
		defer cancel()
	}

	res, err := p.doRequest(ctx, acct, path, body, taskID, opts.Stream)
	if err != nil {
		return nil, err
	}

	// 401：刷新令牌后重试一次（Cline 的 access token 有效期较短）
	if res.Status == http.StatusUnauthorized {
		if res.Stream != nil {
			res.Stream.Close()
		}
		if rerr := p.forceRefresh(ctx, acct); rerr != nil {
			return nil, fmt.Errorf("账号 %s 令牌刷新失败: %w", acct.Name, rerr)
		}
		res, err = p.doRequest(ctx, acct, path, body, taskID, opts.Stream)
		if err != nil {
			return nil, err
		}
	}
	return res, nil
}

// forceRefresh 强制刷新账号令牌（忽略 NeedRefresh 判定）。
func (p *Pool) forceRefresh(_ context.Context, acct *store.VendorAccount) error {
	if strings.TrimSpace(acct.RefreshToken) == "" {
		return fmt.Errorf("缺少 refresh token")
	}
	resp, err := p.client.RefreshToken(acct.RefreshToken)
	if err != nil {
		return err
	}
	access := resp.Data.AccessToken
	if access != "" && !strings.HasPrefix(access, AccessTokenPrefix) {
		access = AccessTokenPrefix + access
	}
	refresh := resp.Data.RefreshToken
	if refresh == "" {
		refresh = acct.RefreshToken
	}
	expiresAt := ParseExpiry(resp.Data.ExpiresAt)
	if expiresAt > 0 {
		expiresAt -= 60000
	}
	if uerr := p.store.UpdateVendorAccountToken(acct.ID, access, refresh, expiresAt, 0, p.nowFunc().UnixMilli()); uerr != nil {
		p.log.Warn("cline 保存刷新后的令牌失败", "account_id", acct.ID, "error", uerr)
	}
	acct.AccessToken = access
	acct.RefreshToken = refresh
	if expiresAt > 0 {
		acct.ExpiresAt = expiresAt
	}
	return nil
}

// doRequest 发一次请求并读取响应（非流式时聚合 SSE）。
func (p *Pool) doRequest(
	ctx context.Context,
	acct *store.VendorAccount,
	path string,
	body []byte,
	taskID string,
	wantStream bool,
) (*vendor.ForwardResult, error) {
	url := p.client.endpoint() + path
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+acct.AccessToken)
	req.Header.Set("X-Task-ID", taskID)
	// 官方 CLI 客户端指纹：缺少这些头会被 Cline 判为非官方客户端（403），
	// 与「账号无效」的错误表现相似，极易误诊。详见 ClientHeaders 注释。
	for k, v := range ClientHeaders {
		req.Header.Set(k, v)
	}

	hc := p.client.http
	if wantStream {
		// 流式：不能用带 Timeout 的 client（会截断长时间输出的 SSE 流，见该方法注释）。
		hc = p.client.httpClientForStream()
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}

	label := accountLabel(acct)
	res := &vendor.ForwardResult{
		Status:      resp.StatusCode,
		ContentType: resp.Header.Get("Content-Type"),
		AccountID:   acct.ID,
		AccountName: label,
		Attempts:    1,
	}

	// 客户端要流式且上游为 2xx：直接交出流，由调用方透传
	if wantStream && resp.StatusCode >= 200 && resp.StatusCode < 300 && isSSE(resp.Header.Get("Content-Type")) {
		res.Stream = resp.Body
		return res, nil
	}

	raw, rerr := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	resp.Body.Close()
	if rerr != nil {
		return nil, fmt.Errorf("read upstream body: %w", rerr)
	}

	// 非流式但上游给 SSE：聚合成 chat.completion
	if resp.StatusCode >= 200 && resp.StatusCode < 300 && isSSEBody(raw) {
		completion, usage := vendor.AggregateSSEToCompletion(raw)
		res.Body = completion
		res.Usage = usage
		res.ContentType = "application/json"
		return res, nil
	}

	res.Body = raw
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		res.Usage = usageFromBody(raw)
	}
	return res, nil
}

// ---------------------------------------------------------------------------
// 请求体构造
// ---------------------------------------------------------------------------

// buildUpstreamBody 把客户端请求体改造成 Cline 要求的形式：
// 补 session_id / max_tokens / reasoning_effort，只透传白名单字段。
func buildUpstreamBody(clientBody []byte, taskID string, stream bool) []byte {
	out := []byte(`{}`)
	if len(clientBody) > 0 && json.Valid(clientBody) {
		out = clientBody
	}

	// 模型：Cline 用自己的模型 id，但客户端传什么就转什么（璇玑路由已做映射）
	// 这里不做改写，仅保证字段存在。

	// max_tokens：优先 max_tokens，其次 max_completion_tokens，都没有则用默认
	mt := gjson.GetBytes(out, "max_tokens").Int()
	if mt <= 0 {
		mt = gjson.GetBytes(out, "max_completion_tokens").Int()
	}
	if mt <= 0 {
		mt = defaultMaxTokens
	}
	out, _ = sjson.SetBytes(out, "max_tokens", mt)
	out, _ = sjson.DeleteBytes(out, "max_completion_tokens")

	// 会话 id（头与 body 必须一致，Cline 靠它归并任务）
	out, _ = sjson.SetBytes(out, "session_id", taskID)

	// reasoning_effort：客户端给了就尊重，否则用默认 high
	if !gjson.GetBytes(out, "reasoning_effort").Exists() {
		out, _ = sjson.SetBytes(out, "reasoning_effort", defaultReasoningEffort)
	}

	// 流式标记
	if stream {
		out, _ = sjson.SetBytes(out, "stream", true)
	} else {
		out, _ = sjson.SetBytes(out, "stream", false)
	}

	// 白名单透传：把客户端额外字段搬进来（璇玑的通用转发已做过字段剥离，
	// 这里再收敛一次，确保发给 Cline 的字段集可控）
	src := []byte(`{}`)
	if len(clientBody) > 0 && json.Valid(clientBody) {
		src = clientBody
	}
	for _, k := range passThroughKeys {
		if v := gjson.GetBytes(src, k); v.Exists() {
			out, _ = sjson.SetRawBytes(out, k, []byte(v.Raw))
		}
	}
	return out
}

// ---------------------------------------------------------------------------
// 响应处理
// ---------------------------------------------------------------------------

func isSSE(contentType string) bool {
	return strings.Contains(strings.ToLower(contentType), "text/event-stream")
}

func isSSEBody(body []byte) bool {
	return bytes.Contains(body, []byte("data:")) && bytes.Contains(body, []byte("chat.completion.chunk"))
}

// usageFromBody 从非流式响应体提取 usage。
func usageFromBody(body []byte) *vendor.Usage {
	u := gjson.GetBytes(body, "usage")
	if !u.Exists() {
		return nil
	}
	usage := &vendor.Usage{
		PromptTokens:     u.Get("prompt_tokens").Int(),
		CompletionTokens: u.Get("completion_tokens").Int(),
		TotalTokens:      u.Get("total_tokens").Int(),
		CachedTokens:     u.Get("prompt_cache_hit_tokens").Int(),
	}
	if usage.CachedTokens == 0 {
		usage.CachedTokens = u.Get("prompt_tokens_details.cached_tokens").Int()
	}
	return usage
}

// accountLabel 返回账号的日志标签（优先邮箱，其次名称，最后 id）。
func accountLabel(a *store.VendorAccount) string {
	if a == nil {
		return ""
	}
	if s := strings.TrimSpace(a.Email); s != "" {
		return s
	}
	if s := strings.TrimSpace(a.Name); s != "" {
		return s
	}
	return fmt.Sprintf("account-%d", a.ID)
}

// ---------------------------------------------------------------------------
// 错误体解析：429 的恢复时长
// ---------------------------------------------------------------------------

// parseInferenceCapDuration 从 Cline 错误体里解析 "Try again in 17h 59m" 的时长。
// 解析不出返回 0（调用方用默认冷却兜底）。
func parseInferenceCapDuration(body string) time.Duration {
	idx := strings.Index(body, "Try again in")
	if idx < 0 {
		return 0
	}
	rest := body[idx+len("Try again in"):]
	end := len(rest)
	if i := strings.IndexAny(rest, "\"\n\r}"); i >= 0 {
		end = i
	}
	return parseHumanDuration(strings.TrimSpace(rest[:end]))
}

// parseHumanDuration 解析 "17h 59m" / "2h" / "59m" / "30s" / "1d 2h" 之类的时长。
func parseHumanDuration(s string) time.Duration {
	if s == "" {
		return 0
	}
	var total time.Duration
	num := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= '0' && c <= '9':
			num = num*10 + int(c-'0')
		case c == 'd':
			total += time.Duration(num) * 24 * time.Hour
			num = 0
		case c == 'h':
			total += time.Duration(num) * time.Hour
			num = 0
		case c == 'm' && i+1 < len(s) && s[i+1] == 's':
			total += time.Duration(num) * time.Millisecond
			num = 0
			i++
		case c == 'm':
			total += time.Duration(num) * time.Minute
			num = 0
		case c == 's':
			total += time.Duration(num) * time.Second
			num = 0
		default:
			num = 0
		}
	}
	if total <= 0 {
		return 0
	}
	return total
}

// 确保反射包被使用（reflect 用于潜在的字段类型判定扩展点，当前保留导入会报未使用）
