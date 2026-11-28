package proxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/icefairy/xuanji/internal/config"
	"github.com/icefairy/xuanji/internal/provider/codebuddy"
	"github.com/icefairy/xuanji/internal/provider/vendor"
	"github.com/tidwall/gjson"
)

// 本文件把「厂商账号池」类型上游（type=codebuddy）接进璇玑的转发链路。
//
// 为什么需要单独一条路径：璇玑的通用转发假设「一个上游 = 一个 base_url + 一个 api_key」，
// 而 CodeBuddy 的凭证是一批 OAuth 账号（各自有 accessToken / refreshToken / 有效期 /
// 积分余额），需要选号、刷新令牌、换号重试。这些差异被收敛在 internal/provider/codebuddy，
// 本文件只做「适配到璇玑的 forwardOnce 契约」这一件事。
//
// 契约保持与通用路径一致：返回 (handled, retryable, err, tokens...)，使上层
// 的候选轮询、fastfail 标记、欠费检测、请求日志全部照常工作。

// streamOutcome 回传流式转发的收尾状态，供 forwardOnce 的统一记录 defer 落库。
//
// 为什么需要：账号池路径自己调了 streamCopy，但它的返回值（是否被打断 / TTFT /
// 读取错误）原本被丢弃（`_ = interrupted; _ = ttftMS`），导致 forwardOnce 的 defer
// 只会看到 statusRecorder 的 200——2026-09-16 实测：码流被 120s 超时截断（日志
// `codebuddy 流转发中断`）却落库为 200，可用率虚高，且 TTFT 恒为 0。
type streamOutcome struct {
	interrupted bool
	ttftMS      int64
	readErr     error
	// errDetail 是上游错误响应体摘要（如不可重试 4xx 的 error.message）。
	// 为什么需要：本函数「不可重试 4xx 透传」分支直接 return handled=true，
	// 既不返回 error、也无法给 forwardOnce 的落库 defer 传值，导致该 defer 的
	// errorDetail 恒为空——2026-10-10 实测：codebuddy 当天 28 条 status=400 记录
	// error_detail 全为空，管理页只能看到光秃的 400，无从判断上游说了什么。
	// 通用路径同位置会 `errorDetail = summarizeUpstreamError(respBody)`，此处对齐口径。
	errDetail string
	// lastError 是池内换号重试期间最后一次失败原因（如「429 冷却」）。
	// 与 errDetail 分开：errDetail 是上游响应体摘要，lastError 是池自己的诊断
	// （哪个账号、什么原因被换掉），两者都写进 error_detail，缺一不可。
	lastError string
	// upstreamRequest 是池收到并**即将发往上游**的请求体（池内还会再改 stream/system，
	// 但这是转发链路能拿到的最接近上游实际收到的版本）。仅调试日志使用。
	upstreamRequest []byte
	// upstreamStatus 是本次池转发上游看到的真实 HTTP 状态码（连接失败/无可用账号时为 0）。
	// 只供调试日志归因（upstream_status 字段）：request_log 用的是归一化后的下游状态，
	// 两者回答不同问题。
	upstreamStatus int
}

// forwardViaVendorPool 通过厂商账号池转发一次请求。
//
// 关键行为（与 Node 版 CodeBuddy-API-Proxy 对齐）：
//   - 上游端点用 /v2/chat/completions（CodeBuddy 原生），不套 /v1
//   - 上游只支持流式，非流式请求由账号池层聚合 SSE → chat.completion
//   - 换号重试在池内完成（429/5xx/连接错误才算），故对本函数而言一次调用即终态
//
// thinkingTokens / thinkingEmbedded 由调用方传入（out 参数语义）：账号池路径的
// streamCopy 与 parseUsage 都需要写这两个值。此前传的是 `new(int64)` / `new(bool)`——
// 写完即弃，导致本路径的 thinking_tokens 恒为 0（2026-09-24 实测：codebuddy 切内嵌
// 账号池后 16200 条记录思考 token 全为 0，而切换前高达数千），思考型模型的用量统计
// 与前端「思考t」列直接失真。归一化（normalizeThinking）仍由调用方在本函数返回后
// 统一执行，与通用路径保持一致。
func (h *Handler) forwardViaVendorPool(
	w http.ResponseWriter,
	r *http.Request,
	reqBody []byte,
	up *config.Upstream,
	model, upstreamModel string,
	stream bool,
	last bool,
	start time.Time,
	streamOut *streamOutcome,
	thinkingTokens *int64,
	thinkingEmbedded *bool,
) (handled, retryable bool, err error, promptTokens, completionTokens, promptCacheHitTokens, promptCacheMissTokens int64) {
	vendorName := up.Vendor
	// 历史别名归一：workbuddy 已并入 codebuddy 池（2026-11-09）。
	// 但注册表可能同时登记了别名（main 的 registerVendorPools 会做），
	// 因此下面取池时先按归一名、再回退原名，二者任一命中即可。
	canonicalName := vendorName
	if strings.EqualFold(canonicalName, "workbuddy") {
		canonicalName = "codebuddy"
	}
	// 调试日志：池内换号重试会改写请求体（强制 stream / 补 system 首条），
	// 这里记下发往池前的版本（只存切片头，不复制字节）；开关关闭时 streamOut 为 nil。
	if streamOut != nil && reqBody != nil {
		streamOut.upstreamRequest = reqBody
	}
	if vendorName == "" {
		// 未配置 vendor：无从取账号池。视为上游配置错误（不可重试，避免空转）。
		h.log.Error("账号池上游缺少 vendor 配置（config 表键 upstream.<name>.vendor）",
			"upstream", up.Name)
		writeError(w, http.StatusBadGateway,
			"该上游未配置账号厂商标识（Vendor）", "server_error", "upstream_misconfigured")
		return true, false, nil, 0, 0, 0, 0
	}
	pool := h.vendorPool(canonicalName)
	if pool == nil && canonicalName != vendorName {
		pool = h.vendorPool(vendorName)
	}
	if pool == nil {
		h.log.Error("厂商账号池未注册", "upstream", up.Name, "vendor", vendorName)
		writeError(w, http.StatusBadGateway,
			"厂商账号池不可用（服务未完成初始化）", "server_error", "upstream_misconfigured")
		return true, false, nil, 0, 0, 0, 0
	}

	// 会话 id 由消息内容派生：同一段对话的连续请求共享 x-conversation-id，
	// 更接近官方 CLI 行为（官方一次会话内该 id 稳定）。
	//
	// WorkBuddy 用自家实现：官方 X-Conversation-ID 是客户端会话 uuid，整段对话内
	// 恒定。因此**先看下游客户端自己的会话头**（hook 工具、工具后续步会重复带
	// 同一个 session 头，比内容派生更准），没有再回退到「system + 第一条 user」
	// 派生（而非全部 messages 的哈希，那样每加一轮就变一次）。
	//
	// 2026-11-09：CodeBuddy 系（含国内版/国际版、历史 workbuddy）两个平台合并后，
	// 会话头派生对它们统一启用 —— 客户端带 x-conversation-id 时优先用它，
	// 比内容哈希更接近官方 CLI 行为；其它厂商仍沿用内容哈希。
	convID := ""
	if msgs := gjson.GetBytes(reqBody, "messages"); msgs.Exists() {
		if vendorName == "codebuddy" {
			convID = codebuddy.ConversationIDForRequest(r.Header, []byte(msgs.Raw))
		} else {
			convID = codebuddy.ConversationIDFromJSON([]byte(msgs.Raw))
		}
	}

	timeout := int(upstreamTimeoutForUp(up, h.cfg).Seconds())
	res, ferr := pool.Forward(r.Context(), vendor.ForwardOptions{
		Body:           reqBody,
		Stream:         stream,
		ConversationID: convID,
		Timeout:        timeout,
	})
	if ferr != nil {
		// 池内已换号重试仍失败：对本上游为可重试（让上层切下一个上游）。
		// 与通用路径一致：客户端断连不算上游故障。
		if errors.Is(ferr, context.Canceled) || isClientCanceled(ferr) {
			return false, false, ferr, 0, 0, 0, 0
		}
		// 「池里没有可用账号」（没导入 / 全禁用 / 全在冷却 / 本次已试完）是**账号侧
		// 本地状态**，上游根本没被请求过，不能证明上游不健康——不计入健康失败，
		// 也不进 fastfail 黑名单（仍照常 failover 到下一个上游）。
		// 2026-09-18 实测：qoder 因此类标记被 1 个请求记 10 次失败（fails=1..10）
		// 直接判 dead，而同秒健康探测仍 healthy；当天 346 条这类误标。
		if errors.Is(ferr, vendor.ErrNoAccounts) {
			h.log.Warn("账号池无可用账号（账号侧状态，不计上游故障）",
				"upstream", up.Name, "vendor", vendorName, "error", ferr)
			// 把池内诊断（如「上次失败: 429 冷却」）带给落库 defer，
			// 否则 request_log 只有无信息量的「账号池无可用账号」。
			if streamOut != nil {
				streamOut.lastError = ferr.Error()
			}
			if last {
				writeError(w, http.StatusBadGateway, "该上游暂无可用账号", "server_error", "no_available_accounts")
				return true, false, nil, 0, 0, 0, 0
			}
			return false, true, fmt.Errorf("vendor pool (no accounts): %w", ferr), 0, 0, 0, 0
		}
		if h.fastFail != nil {
			h.fastFail.MarkFailedWithReason(up.Name, upstreamModel, "vendor pool: "+ferr.Error())
		}
		if last {
			h.log.Warn(vendorName+" 账号池转发失败", "upstream", up.Name, "error", ferr)
			writeError(w, http.StatusBadGateway, vendorName+" 上游不可用", "server_error", "upstream_error")
			return true, false, nil, 0, 0, 0, 0
		}
		return false, true, fmt.Errorf("%s forward: %w", vendorName, ferr), 0, 0, 0, 0
	}

	// 流式：直接把上游流交给客户端。
	// 多数厂商（CodeBuddy/Cline）的 SSE 本身就是裸 OpenAI chunk，璇玑逐行透传即可；
	// Qoder 的帧带自有信封，必须先在池层重写成标准 OpenAI SSE（见 StreamReformatter）。
	if res.Stream != nil {
		if streamOut != nil {
			streamOut.upstreamStatus = res.Status
		}
		if h.fastFail != nil {
			h.fastFail.MarkSuccess(up.Name, upstreamModel)
		}
		streamBody := io.ReadCloser(res.Stream)
		if rf, ok := pool.(vendor.StreamReformatter); ok && up.IsQoder() {
			streamBody = newReformatReadCloser(rf, res.Stream, model)
		}
		interrupted, ttftMS, streamErr := h.streamCopyWith(w, &http.Response{
			StatusCode: res.Status,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:       streamBody,
		}, streamBody, reqBody, model, &promptTokens, &completionTokens, &promptCacheHitTokens, &promptCacheMissTokens,
			start, thinkingTokens, thinkingEmbedded, up.IsOfficialGateway())
		// 回传给 forwardOnce 的统一记录 defer：流被打断记 499、上游读失败记 502、
		// 并带上 TTFT（口径与通用转发路径一致，见 proxy.go 的 streamCopy 分支）。
		if streamOut != nil {
			streamOut.interrupted = interrupted
			streamOut.ttftMS = ttftMS
			streamOut.readErr = streamErr
		}
		if streamErr != nil && !isClientCanceled(streamErr) {
			h.log.Warn(vendorName+" 流转发中断", "upstream", up.Name, "error", streamErr)
		}
		h.logCodebuddyUsage(up, model, res, promptTokens, completionTokens, promptCacheHitTokens)
		return true, false, nil, promptTokens, completionTokens, promptCacheHitTokens, promptCacheMissTokens
	}

	// 非流式（含「上游只给 SSE、由池层聚合」的情况）
	if streamOut != nil {
		streamOut.upstreamStatus = res.Status
	}
	if res.Status >= 400 {
		// 上游错误结构化详情入 stderr（请求摘要 + 响应摘要）。
		//
		// 2026-10-29 实测：workbuddy 回 code=11133 「参数被模型 provider 拒绝」，
		// 但 extError.param 为空、extError.message 与外层 msg 同文、Request/Response
		// 都是 null —— 上游**没有给字段级线索**。此时唯一可查的就是我们发了什么，
		// 而之前本路径从不打印 request_summary，只能去 DB 翻 request_log，
		// 复现现场时看不到“到底是哪几条消息被拒”。
		//
		// 口径与通用路径 proxy.go / media.go 完全一致（同一个 LogUpstreamErrorDetail），
		// 保证不同上游的 4xx 日志形状一样，排障时不用换脑子。
		// 注意：池层对非流式会把 SSE 聚合成 JSON，这里 res.Body 已是响应全文，可直接用。
		LogUpstreamErrorDetail(h.log, up, model, upstreamModel, res.Status, reqBody, res.Body)
		// 调试日志/落库用的错误摘要必须在**所有 return 之前**写入：
		// 可重试分支（下一行）会直接 return，若把赋值放在后面，
		// 池内换号原因（如「429 冷却」「11128 被封」）与上游 error.message
		// 就全丢了——而这些恰是排查 400/5xx 归因的关键。
		if streamOut != nil {
			streamOut.errDetail = summarizeUpstreamError(res.Body)
			if res.LastError != "" {
				streamOut.lastError = res.LastError
			}
		}
		// 账号池耗尽等：交给上层决定是否换下一个上游。
		// 关键：池层返回的 429 响应体刻意不含欠费关键词，因此不会被 arrears 机制
		// 误判为「整条上游欠费」而停路由。
		if IsVendorRetryable(res.Status) && !last {
			if h.fastFail != nil && res.Status >= 500 {
				h.fastFail.MarkFailedWithReason(up.Name, upstreamModel,
					fmt.Sprintf("vendor status=%d", res.Status))
			}
			return false, true, fmt.Errorf("%s upstream error: %d", vendorName, res.Status), 0, 0, 0, 0
		}
		// 不可重试或已是最后一个候选：透传给客户端
		if h.fastFail != nil && res.Status >= 500 {
			h.fastFail.MarkFailedWithReason(up.Name, upstreamModel,
				fmt.Sprintf("vendor status=%d", res.Status))
		}
		// 把上游错误摘要带回给 forwardOnce 的落库 defer（否则 error_detail 为空）。
		// 与通用路径 `errorDetail = summarizeUpstreamError(respBody)` 同口径。
		if streamOut != nil {
			streamOut.errDetail = summarizeUpstreamError(res.Body)
			// 池内换号原因（如「429 冷却」「11128 被封」）：池对外只回终态，
			// 不把原因带出来就只能翻 INFO 级 stderr（生产未开 debug）。
			if res.LastError != "" {
				streamOut.lastError = res.LastError
			}
		}
		ct := res.ContentType
		if ct == "" {
			ct = "application/json"
		}
		w.Header().Set("Content-Type", ct)
		w.WriteHeader(res.Status)
		_, _ = w.Write(res.Body)
		return true, false, nil, 0, 0, 0, 0
	}

	if h.fastFail != nil {
		h.fastFail.MarkSuccess(up.Name, upstreamModel)
	}
	// 聚合结果已带 usage，交由通用解析器解析（口径与其它上游一致）
	parseUsage(res.Body, &promptTokens, &completionTokens, &promptCacheHitTokens, &promptCacheMissTokens, thinkingTokens, thinkingEmbedded)
	// 官方网关会漏出 Anthropic 语义的 finish_reason（end_turn / tool_use），
	// 聚合后的整包里同样需要归一化（详见 finish_reason.go）。
	respBody := res.Body
	if up.IsOfficialGateway() {
		if nb, changed := normalizeFinishReasonObject(respBody); changed {
			respBody = nb
		}
	}
	h.logCodebuddyUsage(up, model, res, promptTokens, completionTokens, promptCacheHitTokens)

	ct := res.ContentType
	if ct == "" {
		ct = "application/json"
	}
	w.Header().Set("Content-Type", ct)
	w.WriteHeader(res.Status)
	if _, werr := w.Write(respBody); werr != nil {
		h.log.Debug("write codebuddy body", "error", werr)
	}
	return true, false, nil, promptTokens, completionTokens, promptCacheHitTokens, promptCacheMissTokens
}

// logCodebuddyUsage 记录本次实际承接的账号（排查「哪个账号在承载流量」必需）。
func (h *Handler) logCodebuddyUsage(up *config.Upstream, model string, res *vendor.ForwardResult,
	promptTokens, completionTokens, cacheHit int64) {
	h.log.Debug(up.Vendor+" 转发完成",
		"upstream", up.Name, "model", model,
		"account_id", res.AccountID, "account", res.AccountName,
		"attempts", res.Attempts,
		"prompt_tokens", promptTokens, "completion_tokens", completionTokens, "cache_hit", cacheHit)
}

// reformatReadCloser 把「需要重格式化的厂商流」适配成 io.ReadCloser：
// 后台 goroutine 跑重格式化写入管道，streamCopy 从管道另一端按 OpenAI SSE 读取。
//
// 用管道而不是让 streamCopy 感知厂商差异：streamCopy 的职责是「逐行读、逐行发、
// 抽 usage」，它与厂商无关，不应该被 Qoder 的信封污染。
type reformatReadCloser struct {
	io.Reader
	upstream io.Closer
}

func (r *reformatReadCloser) Close() error {
	if r.upstream != nil {
		return r.upstream.Close()
	}
	return nil
}

// newReformatReadCloser 启动重格式化 goroutine 并返回可读端。
// 调用方负责 Close（会关闭上游 body）。
func newReformatReadCloser(rf vendor.StreamReformatter, upstream io.ReadCloser, model string) io.ReadCloser {
	pr, pw := io.Pipe()
	go func() {
		err := rf.ReformatStream(pw, upstream, model)
		// 无论成败都关管道：失败时让 streamCopy 看到错误而不是永久阻塞。
		_ = pw.CloseWithError(err)
	}()
	return &reformatReadCloser{Reader: pr, upstream: upstream}
}

// IsVendorRetryable 判断厂商上游状态码是否应由上层换下一个上游。
// 与池内的换号判定一致：429/5xx 可重试，其余 4xx 是请求本身问题。
func IsVendorRetryable(status int) bool {
	return status == http.StatusTooManyRequests || status >= 500
}
