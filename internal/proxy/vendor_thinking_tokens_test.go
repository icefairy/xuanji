package proxy

import (
	"io"
	"testing"

	"github.com/icefairy/xuanji/internal/store"
)

// 本文件覆盖「厂商账号池」路径的思考 token 落库口径。
//
// 背景（2026-09-24 实测）：codebuddy 改内嵌账号池（92c019d）后，vendor_forward.go
// 把 streamCopy/parseUsage 的 thinkingTokens、thinkingEmbedded 参数传成了
// `new(int64)` / `new(bool)`——new 出来的指针写完即弃，外层 forwardOnce 的落库
// defer 拿到的 thinkingTokens 恒为 0。DB 实证：upstream=codebuddy 的
// deepseek-v4.1-flash 在 09-16 13:08（切换点）之前 thinking_tokens 非零，之后
// 16200 条全为 0；同一上游非流式聚合（走通用路径的时期）命中率高达 94%。
//
// 口径必须与通用路径一致：解析上游 usage 的思考 token 并做 embedded 归一化
// （OpenAI 风格 completion=思考+正文，落库的 completion_tokens 要扣掉思考，
// 否则「输出t + 思考t」会把思考重复计一次）。

// recordedThinkingTokens 读回落库的 (completion_tokens, thinking_tokens, tokens)。
// 取最后一条（本测试只有一个请求）。
func recordedThinkingTokens(t *testing.T, st *store.Store) (completion, thinking, total int64) {
	t.Helper()
	err := st.DB().QueryRow(
		`SELECT completion_tokens, thinking_tokens, tokens FROM request_log ORDER BY id DESC LIMIT 1`,
	).Scan(&completion, &thinking, &total)
	if err != nil {
		t.Fatalf("query request_log: %v", err)
	}
	return completion, thinking, total
}

// TestVendorThinkingTokens_NonStreamRecorded 非流式（上游只给 SSE、池层聚合）
// 必须落库 thinking_tokens，且 completion_tokens 归一化为「不含思考」。
func TestVendorThinkingTokens_NonStreamRecorded(t *testing.T) {
	// OpenAI 风格：total(33) = prompt(10) + completion(23) → 思考已含在 completion 里
	upstreamSSE := []string{
		"data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{\"reasoning_content\":\"想想想\"}}]}\n\n",
		"data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"答案\"}}]}\n\n",
		"data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]," +
			"\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":23,\"total_tokens\":33," +
			"\"completion_tokens_details\":{\"reasoning_tokens\":20}}}\n\n",
		"data: [DONE]\n\n",
	}
	h, st := newVendorHandlerWithBody(t, io.EOF, upstreamSSE, false)

	doChat(t, h, `{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"hi"}],"stream":false}`)
	h.recorder.Close()

	completion, thinking, total := recordedThinkingTokens(t, st)
	if thinking != 20 {
		t.Errorf("thinking_tokens = %d, want 20（上游 completion_tokens_details.reasoning_tokens 必须落库）", thinking)
	}
	if completion != 3 {
		t.Errorf("completion_tokens = %d, want 3（23 含思考 20，归一化后应扣掉思考，与通用路径口径一致）", completion)
	}
	if total != 33 {
		t.Errorf("tokens = %d, want 33（= prompt 10 + completion 3 + thinking 20）", total)
	}
}

// TestVendorThinkingTokens_StreamRecorded 流式透传同样要落库思考 token：
// 上游 usage chunk 里的 reasoning_tokens 不能被丢弃。
func TestVendorThinkingTokens_StreamRecorded(t *testing.T) {
	h, st := newVendorHandlerWithBody(t, io.EOF, []string{
		"data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{\"reasoning_content\":\"想\"}}]}\n\n",
		"data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"答\"}}]}\n\n",
		"data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]," +
			"\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":23,\"total_tokens\":33," +
			"\"completion_tokens_details\":{\"reasoning_tokens\":20}}}\n\n",
		"data: [DONE]\n\n",
	}, true)

	doChat(t, h, `{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"hi"}],"stream":true}`)
	h.recorder.Close()

	completion, thinking, total := recordedThinkingTokens(t, st)
	if thinking != 20 {
		t.Errorf("thinking_tokens = %d, want 20（流式 usage chunk 的思考 token 不能丢）", thinking)
	}
	if completion != 3 {
		t.Errorf("completion_tokens = %d, want 3（归一化后不含思考）", completion)
	}
	if total != 33 {
		t.Errorf("tokens = %d, want 33（= 10 + 3 + 20）", total)
	}
}
