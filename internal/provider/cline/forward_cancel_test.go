package cline

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/icefairy/xuanji/internal/provider/vendor"
)

// cancelRT 让请求立刻以 context.Canceled 失败（模拟客户端已断连时上游连接被取消）。
type cancelRT struct{ calls int }

func (c *cancelRT) RoundTrip(*http.Request) (*http.Response, error) {
	c.calls++
	return nil, context.Canceled
}

// TestPoolForward_ClientCancelDoesNotTryMoreAccounts 回归测试（2026-09-17 实测）：
// 客户端断连（context.Canceled）时池内**不应继续换号重试**，也不应把健康账号打入冷却。
//
// 现象（线上日志）：一次客户端断连（stream read error context canceled）后，同一秒连打
// 三条 `codebuddy 上游连接失败，换下一个账号 error="... : context canceled"`，把候选账号
// 全试一遍才返回。cline（今日新增，实现同构）更严重：连接层错误会**无条件**
// markCooldownFor(acct.ID, NetworkErrorCooldown)（5 分钟），而线上 cline 只有 3 个账号
// —— 一次客户端断连即可把 3 个账号全部冷却 5 分钟，池随即变空，后续正常请求无号可用，
// 被上层当成「上游故障」标记 degraded。
//
// 通用转发路径早有此保护（proxy.go 循环开头 `if r.Context().Err() != nil { break }`），
// 池内换号循环漏了同一判断。
func TestPoolForward_ClientCancelDoesNotTryMoreAccounts(t *testing.T) {
	st := newClineTestStore(t)
	ids := make([]int64, 0, 3)
	for _, n := range []string{"acc1", "acc2", "acc3"} {
		ids = append(ids, addClineAccount(t, st, n, "workos:token-"+n))
	}

	rt := &cancelRT{}
	cl := NewClient("http://cline.invalid", 30*time.Second)
	cl.SetHTTPClient(&http.Client{Transport: rt})
	pool := NewPool(st, cl, "cline", nil)

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // 客户端已断开

	_, err := pool.Forward(ctx, vendor.ForwardOptions{
		Body: []byte(`{"model":"glm-5.3-flash","messages":[{"role":"user","content":"hi"}]}`),
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled（应把取消原因透传给上层）", err)
	}

	// 客户端已断连：不该向上游发起任何请求（第一次也不该发），更不该换号。
	if rt.calls != 0 {
		t.Errorf("上游请求次数 = %d, want 0（客户端已断连，不该向上游发起请求或换号）", rt.calls)
	}
	// 关键：健康账号不得因客户端断连被冷却（否则 3 次断连即池空）
	for i, id := range ids {
		if pool.IsCoolingDown(id) {
			t.Errorf("账号 #%d 因客户端断连被冷却 5 分钟——线上仅 3 个账号，"+
				"一次断连即可把池打空（后续正常请求无号可用）", i+1)
		}
	}
}
