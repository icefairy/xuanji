package codebuddy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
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

// 本文件移植自 Node 版 core/openai.js：账号感知转发 + 非流式聚合 + 换号重试。
//
// 与 Node 版对齐的关键行为：
//   - 上游端点用 /v2/chat/completions（CodeBuddy 原生路径，不再套 /v1）
//   - 上游只支持流式，非流式请求由本层聚合 SSE → chat.completion
//   - 每次尝试用不同账号；429/5xx/连接错误才换号
//
// 重要设计约束（Node 版踩过的坑）：
//   - 「全部账号耗尽」时返回干净 429，响应体**刻意不含** quota/余额不足/套餐用完了
//     等欠费关键词。璇玑自身（internal/proxy/arrears.go）会对上游错误体做欠费关键词
//     匹配，命中就把整条上游标记 arrears 并停路由——账号级额度耗尽绝不能升级成
//     「整条通道欠费」。
//   - 流式请求必须等上游确认 200 + text/event-stream 后才向客户端写响应头，
//     否则上游 429 会变成「HTTP 200 + 错误事件」，网关完全看不出被限流而无法 failover。

// UpstreamChatPath 是 CodeBuddy 原生的对话端点路径（注意是 /v2/ 而非 /v1/）。
const UpstreamChatPath = "/v2/chat/completions"

// ForwardResult / Usage / ForwardOptions 等类型的定义见 pool.go 的别名块
// （指向共享契约 internal/provider/vendor，使本包实现 vendor.Pool）。

// Forward 执行账号感知转发：选号 → 确保令牌有效 → 请求上游 → 失败则换号重试。
//
// 成功时返回上游响应（流式未读取，由调用方消费）；全部失败返回上游状态码与响应体。
func (p *Pool) Forward(ctx context.Context, opts ForwardOptions) (*ForwardResult, error) {
	path := opts.Path
	if path == "" {
		path = UpstreamChatPath
	}
	// 上游只支持流式对话：非流式请求先强制 stream=true 发上游，再在本地聚合 SSE。
	// 必须改请求体（上游看的是 body 里的 stream 字段，不是 Accept 头）：
	// 实测直接发非流式会得到 `{"code":11101,"msg":"Non-stream chat request is not supported"}`。
	body := opts.Body
	if path == UpstreamChatPath && !opts.Stream {
		body = forceStreamTrue(body)
	}
	// 渠道校验：首条必须是 system，否则上游返回 11128（见 ensureSystemFirst）。
	// 只对对话端点生效：鉴权/签到等其它路径没有 messages 语义。
	if path == UpstreamChatPath {
		body = ensureSystemFirst(body)
	}
	maxAttempts := opts.MaxAttempts
	if maxAttempts <= 0 {
		maxAttempts = DefaultMaxAccountAttempts
	}
	if opts.ForcedAccountID > 0 {
		maxAttempts = 1 // 指定账号时只试一次
	}

	tried := make(map[int64]bool, maxAttempts)
	var lastStatus int
	var lastErr error

	for attempt := 0; attempt < maxAttempts; attempt++ {
		// 客户端已断连（context canceled）：不再换号重试（换号必然同样失败）。
		// 2026-09-17 日志实测：一次断连同一秒连打 3 条
		// `codebuddy 上游连接失败，换下一个账号 error="...: context canceled"`。
		// 通用转发路径有同样保护（proxy.go 循环开头的 r.Context().Err() 判定）。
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
			// 取本次请求的模型：免费模型（hy3/hy4free 等）不吃周期额度，
			// 选号时不应因「积分耗尽」排除账号（见 PickAccountForModel）。
			model := gjson.GetBytes(body, "model").String()
			acct, err = p.PickAccountForModel(tried, model)
			if err != nil {
				// 池空：没有可用账号。
				// 把本次请求最后一次失败原因附上（如「429 冷却」），
				// 否则 request_log 只有无信息量的「账号池无可用账号」。
				if attempt == 0 {
					if lastErr != nil && errors.Is(err, vendor.ErrNoAccounts) {
						return nil, fmt.Errorf("%w；上次失败: %v", err, lastErr)
					}
					return nil, err
				}
				break
			}
		}
		tried[acct.ID] = true

		if err := p.EnsureValidToken(ctx, acct); err != nil {
			p.log.Warn("codebuddy 账号令牌不可用，换下一个", "account_id", acct.ID, "error", err)
			lastErr = err
			lastStatus = http.StatusUnauthorized
			continue
		}

		// 记录使用次数与最近使用时间：管理界面「用量」列读的就是它。
		// dateKey 一并传入，同时累加当日计数（列表的「今日 N 次」靠它，实时不依赖积分缓存）。
		// 失败只告警不影响转发（统计用途，不值得因此让请求失败）。
		day := TodayKey(p.nowFunc(), locOf(p))
		if err := p.store.MarkVendorAccountUsed(acct.ID, p.nowFunc().UnixMilli(), day); err != nil {
			p.log.Debug("codebuddy 记录账号使用次数失败", "account_id", acct.ID, "error", err)
		}

		res, err := p.forwardOnce(ctx, acct, path, body, opts)
		if err != nil {
			lastErr = err
			lastStatus = 0
			// 连接层错误（网络/超时）→ 换号重试
			p.log.Warn("codebuddy 上游连接失败，换下一个账号", "account_id", acct.ID, "error", err)
			continue
		}

		// 400 自愈（原 workbuddy 池的能力，2026-11-09 合并进来）。
		//
		// 官方网关自己就是权威协议转换方：官方 CLI 对自家 host 会跳过全部兼容改写
		// （prepareCompatibleModelRequest 的 skippedProductGateway）。网关侧若在上游
		// 拿到 400，很可能是本层或上层的改写引入了非法字段（典型：reasoning_effort
		// 被改成上游枚举不含的档位）。这里用「原始未改写的 body」重发一次：成功即
		// 走正常成功路径，仍失败则把原始 400 透传，不掩盖真实错误。
		//
		// 只在「body 确实被改过」且「错误看着像参数/字段校验失败」时重试，
		// 避免对必然 400 的请求白打两次（如 401/配额/纯 bad request）。
		if res.Status == http.StatusBadRequest && len(opts.Body) > 0 &&
			!bytes.Equal(opts.Body, body) && looksLikeParamRejection(res.Body) {
			if r2, rerr := p.forwardOnce(ctx, acct, path, opts.Body, opts); rerr == nil && r2.Status < 400 {
				p.log.Warn("codebuddy 改写后的请求被上游 400 拒绝，已用原始 body 重发成功",
					"account_id", acct.ID, "account_name", accountLabel(acct),
					"code", gjson.GetBytes(res.Body, "code").String(),
					"msg", gjson.GetBytes(res.Body, "msg").String())
				return r2, nil
			}
		}

		// 渠道校验拦截（11128）：账号对话权限被限制，自动禁用并换下一个账号。
		// 必须在通用 early-return 之前判断，否则 400 会直接返回调用方，永远走不到这里。
		if res.Status == http.StatusBadRequest && gjson.GetBytes(res.Body, "code").Int() == 11128 {
			p.log.Warn("codebuddy 账号渠道校验拦截(11128)，自动禁用",
				"account_id", acct.ID, "account_name", accountLabel(acct))
			acct.Enabled = false
			if uerr := p.store.UpdateVendorAccount(acct); uerr != nil {
				p.log.Debug("codebuddy 禁用账号失败", "account_id", acct.ID, "error", uerr)
			}
			lastErr = fmt.Errorf("codebuddy account %d blocked (11128)", acct.ID)
			lastStatus = 0
			continue
		}

		// 成功或不可重试的 4xx：直接返回
		if res.Status < 400 || !IsRetryableStatus(res.Status) {
			return res, nil
		}

		// 可重试错误：先按需刷新该账号积分，再决定是否冷却
		if res.Status == http.StatusTooManyRequests {
			if _, cerr := p.RefreshCredits(ctx, acct); cerr == nil {
				if !acct.IsCreditExhausted() {
					// 积分实际未耗尽，只标记短冷却；避免误杀可用账号
					p.markCooldownFor(acct.ID, 5*time.Minute)
					p.log.Info("codebuddy 429 但积分未耗尽，短冷却后重试", "account_id", acct.ID)
					continue
				}
			}
			p.MarkCooldown(acct.ID)
		}
		p.log.Warn("codebuddy 上游可重试错误，换下一个账号",
			"account_id", acct.ID, "status", res.Status, "attempt", attempt+1,
			"body", truncate(string(res.Body), 200))
	}

	// 全部尝试失败
	if lastErr != nil && lastStatus == 0 {
		return nil, lastErr
	}
	// 统一返回干净 429（响应体不含欠费关键词，避免璇玑把整条上游标 arrears）
	return &ForwardResult{
		Status:      http.StatusTooManyRequests,
		Body:        exhaustedBody(),
		ContentType: "application/json",
		Attempts:    len(tried),
	}, nil
}

// exhaustedBody 是「全部账号耗尽」的中性响应体。
//
// 措辞刻意避开 quota / 余额不足 / 套餐用完了 / insufficient 等词：
// 璇玑的 arrears 检测命中这些词会把整条上游停路由，而账号级额度耗尽是
// 可自愈的（次日签到补积分），不应升级为通道级欠费。
func exhaustedBody() []byte {
	return []byte(`{"error":{"message":"all upstream accounts are temporarily unavailable, please retry later","type":"rate_limit_error","code":"upstream_accounts_exhausted"}}`)
}

// forceStreamTrue 把请求体里的 stream 设为 true（失败则原样返回）。
//
// 上游明确拒绝非流式对话（code 11101），必须始终以流式调用，非流式需求由
// 本层聚合 SSE 满足。用 sjson 而非重新序列化：只在必要时改一个字段，
// 其余字节（包括客户端传入的未知字段）保持原样透传。
func forceStreamTrue(body []byte) []byte {
	if len(body) == 0 {
		return body
	}
	out, err := sjson.SetBytes(body, "stream", true)
	if err != nil {
		return body
	}
	return out
}

// ensureSystemFirst 保证 messages[0] 是 system（上游渠道校验硬性要求）。
//
// 上游对「首条消息不是 system」的请求返回
// {"code":11128,"msg":"Illegal API invocation from an unapproved channel"}
// （194 真库 2026-11-09 的 7 条 400 即此形：首条是 developer/user）。
// 实测 system 内容可以为空，因此只需在缺 system 时前插一条空 system：
// 客户端消息顺序与其余字段原样保留，developer 与历史消息都不删除。
//
// 与 WorkBuddy 实现同口径：空 body / 非法 JSON 原样返回，
// 无 messages 或 messages 非数组时也不改动（不因坏输入篡改 body）。
func ensureSystemFirst(body []byte) []byte {
	if len(body) == 0 || !gjson.ValidBytes(body) {
		return body
	}
	msgs := gjson.GetBytes(body, "messages")
	if !msgs.Exists() || !msgs.IsArray() {
		return body
	}
	arr := msgs.Array()
	if len(arr) > 0 && arr[0].Get("role").String() == "system" {
		return body
	}
	// 逐个元素按 Raw 收集，避免反序列化改变客户端字段（数字精度/未知字段）。
	existing := make([]any, 0, len(arr)+1)
	for _, m := range arr {
		existing = append(existing, json.RawMessage(m.Raw))
	}
	newMsgs := append([]any{map[string]any{"role": "system", "content": ""}}, existing...)
	out, err := sjson.SetBytes(body, "messages", newMsgs)
	if err != nil {
		return body
	}
	return out
}

// forwardOnce 用指定账号向 CodeBuddy 发起一次请求（不做重试）。
// body 由调用方按上游要求处理过（非流式已强制 stream=true）。
func (p *Pool) forwardOnce(ctx context.Context, acct *store.VendorAccount, path string, body []byte, opts ForwardOptions) (*ForwardResult, error) {
	// 请求级超时只用于非流式（整体一次读完）。
	//
	// 流式**不能**在这里加超时：用 defer cancel() 会在函数返回（即将流交给调用方）
	// 时立即取消上游响应体的读取，流只输出一两块就断（实测 2026-09-16：
	// 流式仅撑 650ms 即报 `upstream stream read error error="context canceled"`）。
	// 流式的时限由客户端请求 context 与服务器 ReadTimeout 掌控，与通用转发路径一致。
	if opts.Timeout > 0 && !opts.Stream {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(opts.Timeout)*time.Second)
		defer cancel()
	}
	// 端点跟着账号走：国际版账号必须打 www.codebuddy.ai，国内账号打
	// copilot.tencent.com（token 平台绑定，打错直接 401）。
	url := p.client.endpointFor(acct.Domain) + path
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}

	// 账号身份 + 官方 CLI 指纹
	hdrs := p.client.authenticatedHeaders(&Account{
		AccessToken: acct.AccessToken, RefreshToken: acct.RefreshToken, Domain: acct.Domain,
		UID: acct.UID, Nickname: acct.Nickname, EnterpriseID: acct.EnterpriseID,
	}, opts.ConversationID)
	req.Header.Set("Content-Type", "application/json")
	// 上游只支持流式：非流式请求也让上游走流式，由本层聚合。
	req.Header.Set("Accept", "text/event-stream")
	for k, v := range hdrs {
		req.Header.Set(k, v)
	}

	client := p.client.httpClient()
	if opts.Stream {
		// 流式：不能用带 Timeout 的 client（会截断长时间输出的 SSE 流，见该方法注释）。
		client = p.client.httpClientForStream()
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}

	res := &ForwardResult{
		Status:      resp.StatusCode,
		ContentType: resp.Header.Get("Content-Type"),
		AccountID:   acct.ID,
		AccountName: accountLabel(acct),
		Attempts:    1,
	}

	// 2xx 且客户端要流式：直接交出流，由调用方透传（不在这里读，避免缓冲整条流）
	if opts.Stream && resp.StatusCode >= 200 && resp.StatusCode < 300 {
		res.Stream = resp.Body
		return res, nil
	}

	body, rerr := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	resp.Body.Close()
	if rerr != nil {
		return nil, fmt.Errorf("read upstream body: %w", rerr)
	}

	// 非流式但上游只给 SSE：聚合成 chat.completion
	if resp.StatusCode >= 200 && resp.StatusCode < 300 && isSSE(res.ContentType, body) {
		completion, usage := AggregateSSEToCompletion(body)
		res.Body = completion
		res.Usage = usage
		res.ContentType = "application/json"
		return res, nil
	}

	res.Body = body
	return res, nil
}

// isSSE 判断响应是否为 SSE 流（按 Content-Type 或内容特征）。
func isSSE(contentType string, body []byte) bool {
	if strings.Contains(strings.ToLower(contentType), "text/event-stream") {
		return true
	}
	return bytes.Contains(body, []byte("chat.completion.chunk"))
}

// AggregateSSEToCompletion / parseUsage / SortInts 已上提到 internal/provider/vendor
// （Cline 等厂商同样需要「上游只给流式」的聚合能力），此处以薄封装保持本包调用不变。

// AggregateSSEToCompletion 把 CodeBuddy 的 SSE 流聚合成 OpenAI 非流式 chat.completion。
func AggregateSSEToCompletion(sseText []byte) ([]byte, *Usage) {
	return vendor.AggregateSSEToCompletion(sseText)
}

// parseUsage 从 usage 映射里提取 token 用量（含缓存命中）。
func parseUsage(u map[string]any) *Usage {
	return vendor.ParseUsage(u)
}

// sortInts 升序排序（小切片，避免引入 sort 依赖到热路径之外）。
// accountLabel 生成账号展示名。
func accountLabel(a *store.VendorAccount) string {
	if a == nil {
		return ""
	}
	if a.Name != "" {
		return a.Name
	}
	if a.Nickname != "" {
		return a.Nickname
	}
	if a.UID != "" {
		return a.UID
	}
	return fmt.Sprintf("#%d", a.ID)
}

// looksLikeParamRejection 判断上游 400 是否像「请求参数/字段被拒」，
// 用于决定要不要用原始 body 重试一次。
//
// 为什么需要区分：官方网关自己会做协议转换，若网关侧的多余改写引入了非法字段
// （reasoning_effort 档位越界、多塞 thinking 等），上游回的 400 通常带
// code（10000/10816…）或 msg 含 illegal/invalid/param/unsupported/unknown 等词。
// 而鉴权、配额、体裁不匹配类 400 换 body 也没用，重发只是浪费额度。
//
// 纯 "bad request" / 空响应不算（信息量不足，重试价值低）。
func looksLikeParamRejection(body []byte) bool {
	if len(body) == 0 {
		return false
	}
	if code := gjson.GetBytes(body, "code"); code.Exists() && code.String() != "" && code.String() != "0" {
		return true
	}
	msg := strings.ToLower(strings.Join([]string{
		gjson.GetBytes(body, "msg").String(),
		gjson.GetBytes(body, "message").String(),
		gjson.GetBytes(body, "error.message").String(),
		gjson.GetBytes(body, "error.param").String(),
	}, " "))
	for _, kw := range []string{
		"illegal", "invalid", "unsupported", "not supported", "unknown",
		"param", "field", "reasoning", "thinking", "max_tokens", "unmarshal", "schema",
	} {
		if strings.Contains(msg, kw) {
			return true
		}
	}
	return false
}

// ProbeAccount 用该账号发一次最小对话请求，验证账号**真的能对话**。
//
// 与旧「测试」的差别（2026-10-19，原 workbuddy 池实现，2026-11-09 合并）：
// 旧实现只做「刷新 token + 查积分」，对任何对话请求都返回 11128 的账号依然报
// ok=true——上游封禁、429 限流、模型下线全都测不出来，还会无条件清掉冷却，
// 比不测更危险。
//
// 探测用免费模型 hy3：不消耗付费额度（国内版与国际版都实测 200）。
// 请求体带 stream=true（上游只支持流式），并补空 system 首条（渠道校验要求），
// 与正常转发路径一致，否则探出来的结论不代表真实可用性。
func (p *Pool) ProbeAccount(ctx context.Context, a *store.VendorAccount) (*vendor.ProbeResult, error) {
	if a == nil {
		return nil, fmt.Errorf("codebuddy: nil account")
	}
	// 令牌临近过期先刷新，否则探测只是测「旧 token 失效」而非账号可用性
	if err := p.EnsureValidToken(ctx, a); err != nil {
		return &vendor.ProbeResult{OK: false, Detail: "令牌刷新失败: " + err.Error()}, nil
	}

	const probeModel = "hy3"
	body := []byte(`{"model":"` + probeModel + `","messages":[{"role":"system","content":""},{"role":"user","content":"hi"}],"stream":true,"max_tokens":8}`)
	body = ensureSystemFirst(body)

	// 每次探测用一个全新的合法会话 id（探测不是真实对话，不需要跨次稳定）：
	// 上游缺这个头会回 11128，让「测试」按钮永远红叉（2026-10-21 实测）。
	conversationID := uuidv7()

	// 单次探测给 45s：足够拿到响应头，不必等流结束
	pctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()

	res, err := p.forwardOnce(pctx, a, UpstreamChatPath, body, ForwardOptions{Stream: true, ConversationID: conversationID})
	if err != nil {
		return &vendor.ProbeResult{OK: false, Detail: "连接上游失败: " + err.Error()}, nil
	}
	if res.Stream != nil {
		defer res.Stream.Close()
	}

	// 上游错误：把 code + msg 原样带出，管理员一眼能认出 11128/429
	if res.Status >= 400 {
		detail := fmt.Sprintf("上游返回 HTTP %d", res.Status)
		if code := gjson.GetBytes(res.Body, "code"); code.Exists() {
			detail += fmt.Sprintf("，code=%s", code.Raw)
		}
		if msg := gjson.GetBytes(res.Body, "msg"); msg.Exists() {
			detail += "，" + msg.String()
		}
		return &vendor.ProbeResult{OK: false, Detail: detail}, nil
	}
	return &vendor.ProbeResult{OK: true, Detail: probeModel}, nil
}

// 编译期断言：Pool 实现 vendor.AccountProber（管理页「测试」按钮用）。
var _ vendor.AccountProber = (*Pool)(nil)
