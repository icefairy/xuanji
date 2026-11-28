package proxy

import (
	"context"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/icefairy/xuanji/internal/config"
	"github.com/icefairy/xuanji/internal/provider/codebuddy"
	"github.com/icefairy/xuanji/internal/router"
	"github.com/icefairy/xuanji/internal/store"
)

// 本文件覆盖「厂商账号池」流式转发的**日志状态口径**，与通用路径（forwardOnce 内的
// streamCopy 分支）对齐：流中断必须记 499/502 而非 200，并记录 TTFT。
//
// 背景（2026-09-16 实测）：codebuddy 改为内建账号池（提交 92c019d）后，其流式分支
// 把 streamCopy 的返回值丢弃（`_ = interrupted; _ = ttftMS`），只在 streamErr 非
// 客户端取消时打一条 WARN，**不回传状态**。forwardOnce 的 defer 于是拿 statusRecorder
// 的 200 落库：
//   - 100+ 秒后被 client Timeout 截断的流（日志 `codebuddy 流转发中断`）落库成 200
//     → 可用率统计虚高，失败查不出来；
//   - 客户端断连（interrupted）也记成 200，而非 499；
//   - TTFT 恒为 0（DB 实测 codebuddy 当天 2344/3884 条 ttft_ms=0）。
// 通用路径（proxy.go streamCopy 分支）本就有这套语义，账号池路径只是漏了回传。

// vendorStreamBody 按脚本产出数据，最后以指定错误结束读取。
type vendorStreamBody struct {
	chunks []string
	i      int
	err    error
	// delay 在**首个 chunk 之前**阻塞一段时间：用于让 TTFT 明显 > 0
	// （内存读取耗时 < 1ms，被毫秒截断后测不出）。
	delay  time.Duration
	waited bool
}

func (b *vendorStreamBody) Read(p []byte) (int, error) {
	// 首个 chunk 前延迟一次（TTFT 断言用）
	if b.delay > 0 && !b.waited {
		b.waited = true
		time.Sleep(b.delay)
	}
	if b.i < len(b.chunks) {
		n := copy(p, b.chunks[b.i])
		b.i++
		return n, nil
	}
	return 0, b.err
}
func (b *vendorStreamBody) Close() error { return nil }

type vendorFixedTransport struct {
	body   *vendorStreamBody
	status int
}

func (t vendorFixedTransport) RoundTrip(*http.Request) (*http.Response, error) {
	st := t.status
	if st == 0 {
		st = http.StatusOK
	}
	return &http.Response{
		StatusCode: st,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       t.body,
	}, nil
}

// newVendorHandlerWithBody 构造走账号池的 Handler，上游流由给定 body 驱动。
func newVendorHandlerWithBody(t *testing.T, err error, chunks []string, stream bool) (*Handler, *store.Store) {
	return newVendorHandlerWithDelay(t, err, chunks, 0)
}

func newVendorHandlerWithDelay(t *testing.T, err error, chunks []string, delay time.Duration) (*Handler, *store.Store) {
	t.Helper()
	st := newVendorTestStore(t, "at-1")
	cfg := &config.Config{
		Upstreams: []config.Upstream{{
			Name: "codebuddy", Type: "openai", Vendor: "codebuddy",
			BaseURL: "http://127.0.0.1:1/v1", APIKey: "sk-unused", Priority: 10,
			Models: []string{"deepseek-v4-flash"},
		}},
		Routing: config.Routing{
			DefaultStrategy: "primary_backup",
			Rules: []config.Rule{
				{Model: "deepseek-v4-flash", Upstreams: []string{"codebuddy"}, Strategy: "primary_backup"},
			},
		},
	}
	h := New(cfg, router.New(cfg), nil)
	h.SetStore(st)
	h.SetRecorder(store.NewRecorder(st))
	client := &codebuddy.Client{
		Endpoint:   "http://vendor.invalid",
		HTTP:       &http.Client{Transport: vendorFixedTransport{body: &vendorStreamBody{chunks: chunks, err: err, delay: delay}}},
		CLIVersion: "test",
	}
	h.SetVendorPool("codebuddy", codebuddy.NewPool(st, client, "codebuddy", nil))
	return h, st
}

// recordedStatuses 读回落库的状态码列表。
func recordedStatuses(t *testing.T, st *store.Store) ([]int, []int, []string) {
	t.Helper()
	rows, err := st.DB().Query(`SELECT status, ttft_ms, error_detail FROM request_log`)
	if err != nil {
		t.Fatalf("query request_log: %v", err)
	}
	defer rows.Close()
	var statuses, ttfts []int
	var details []string
	for rows.Next() {
		var s, tt int
		var d string
		if err := rows.Scan(&s, &tt, &d); err != nil {
			t.Fatal(err)
		}
		statuses = append(statuses, s)
		ttfts = append(ttfts, tt)
		details = append(details, d)
	}
	return statuses, ttfts, details
}

// TestVendorStream_ReadErrorRecordedAs502 上游流在发出若干 chunk 后读取失败
// （如 120s client Timeout 截断）时，落库状态必须是 502，而不是 200。
func TestVendorStream_ReadErrorRecordedAs502(t *testing.T) {
	h, st := newVendorHandlerWithBody(t, context.DeadlineExceeded,
		[]string{"data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n"}, true)

	doChat(t, h, `{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"hi"}],"stream":true}`)
	h.recorder.Close() // flush

	statuses, _, details := recordedStatuses(t, st)
	if len(statuses) == 0 {
		t.Fatal("no request_log record")
	}
	for i, s := range statuses {
		if s == http.StatusOK {
			t.Errorf("status=200，但上游流读取失败被截断；应为 502（上游故障口径）；detail=%q", details[i])
		}
	}
	if statuses[0] != http.StatusBadGateway {
		t.Errorf("status = %d, want 502（上游流截断不能记成功）", statuses[0])
	}
}

// TestVendorStream_ClientCancelRecordedAs499 客户端断连（写响应失败 / 上游读被取消）
// 应记 499（client closed request），不能被当成上游故障记 502，更不能记 200。
func TestVendorStream_ClientCancelRecordedAs499(t *testing.T) {
	h, st := newVendorHandlerWithBody(t, context.Canceled,
		[]string{"data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n"}, true)

	doChat(t, h, `{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"hi"}],"stream":true}`)
	h.recorder.Close()

	statuses, _, _ := recordedStatuses(t, st)
	if len(statuses) == 0 {
		t.Fatal("no request_log record")
	}
	if statuses[0] != 499 {
		t.Errorf("status = %d, want 499（客户端断连语义，与通用路径一致）", statuses[0])
	}
}

// TestVendorStream_TTFTRecorded 账号池流式转发也必须记录 TTFT
// （此前 ttftMS 被丢弃，DB 里 codebuddy 大量 ttft_ms=0）。
func TestVendorStream_TTFTRecorded(t *testing.T) {
	// 正常结束用 io.EOF（不能返回 (0, nil)：bufio.Scanner 会在 100 次空读后报 io.ErrNoProgress）
	// 首 chunk 前延迟 8ms，保证 TTFT > 0（内存读取 <1ms 会被毫秒截断）
	h, st := newVendorHandlerWithDelay(t, io.EOF, []string{
		"data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n",
		"data: [DONE]\n\n",
	}, 8*time.Millisecond)

	doChat(t, h, `{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"hi"}],"stream":true}`)
	h.recorder.Close()

	statuses, ttfts, _ := recordedStatuses(t, st)
	if len(statuses) == 0 {
		t.Fatal("no request_log record")
	}
	if statuses[0] != http.StatusOK {
		t.Fatalf("status = %d, want 200（正常完成的流）", statuses[0])
	}
	if ttfts[0] <= 0 {
		t.Errorf("ttft_ms = %d, want > 0（账号池流式路径也必须记 TTFT）", ttfts[0])
	}
}
