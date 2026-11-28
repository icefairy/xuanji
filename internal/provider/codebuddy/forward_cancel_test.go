package codebuddy

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"
)

// cbCancelRT 让请求立刻以 context.Canceled 失败（模拟客户端已断连时上游连接被取消）。
type cbCancelRT struct{ calls int }

func (c *cbCancelRT) RoundTrip(*http.Request) (*http.Response, error) {
	c.calls++
	return nil, context.Canceled
}

// TestPoolForward_ClientCancelDoesNotTryMoreAccounts 回归测试（2026-09-17 实测）：
// 客户端断连（context.Canceled）时池内不应继续换号重试。
//
// 现象：一次客户端断连后，同一秒连打三条
// `codebuddy 上游连接失败，换下一个账号 error="... : context canceled"`（当天 21 次
// 此类换号，7 组「一次连换 3 个账号」），把候选账号全试一遍才返回 —— 且每个账号都要
// 走一次 EnsureValidToken / MarkVendorAccountUsed，纯属对已断连客户端空转。
//
// 通用转发路径早有此保护（proxy.go 循环开头的 r.Context().Err() 判定），池内循环漏了。
func TestPoolForward_ClientCancelDoesNotTryMoreAccounts(t *testing.T) {
	st := newTestStore(t)
	for _, n := range []string{"c1", "c2", "c3"} {
		addAccount(t, st, n, "at-"+n, 100, 100)
	}

	rt := &cbCancelRT{}
	cl := NewClient("http://cb.invalid", 30*time.Second)
	cl.HTTP = &http.Client{Transport: rt}
	pool := NewPool(st, cl, "codebuddy", nil)

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // 客户端已断开

	_, err := pool.Forward(ctx, ForwardOptions{
		Body: []byte(`{"model":"glm-5.3-flash","messages":[{"role":"user","content":"hi"}]}`),
	})
	if err == nil {
		t.Fatal("err = nil, want context.Canceled（应把取消原因透传给上层）")
	}
	if !errors.Is(err, context.Canceled) && !strings.Contains(err.Error(), "context canceled") {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if rt.calls != 0 {
		t.Errorf("上游请求次数 = %d, want 0（客户端已断连，不该向上游发起请求或换号）", rt.calls)
	}
}
