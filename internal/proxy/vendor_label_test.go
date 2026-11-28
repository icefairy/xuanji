package proxy

import (
	"context"
	"fmt"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/icefairy/xuanji/internal/config"
	"github.com/icefairy/xuanji/internal/health"
	"github.com/icefairy/xuanji/internal/provider/vendor"
	"github.com/icefairy/xuanji/internal/router"
	"github.com/icefairy/xuanji/internal/store"
)

// 本文件覆盖 vendor 账号池共用路径（vendor_forward.go）里**硬编码「codebuddy」标签**的问题。
//
// 背景（2026-10-31 日志实测）：
//
//	16:53:07 WARN codebuddy 流转发中断 upstream=workbuddy error="read tcp ...: connection reset by peer"
//	17:16:55 WARN codebuddy 流转发中断 upstream=workbuddy error="read tcp ...: connection reset by peer"
//
// vendor_forward.go 被所有厂商池共用（workbuddy / codebuddy / cline / qoder），
// 但日志文案与**写给客户端的错误消息**都写死成 codebuddy。历史日志里该条 65 次
// 全部 upstream=workbuddy，即「一次都不是 codebuddy，却全部标成 codebuddy」。
// 排查时会被直接带偏（本次巡检的原始日志就被误读成 codebuddy 的问题）。
//
// 为什么算网关 bug：同一段代码服务多个厂商，输出里的厂商名必须来自 up.Vendor，
// 否则日志与响应体都在说谎。

// failingVendorPool 是永远转发失败（非 ErrNoAccounts）的池桩。
// 用于走到 vendor_forward.go 的「池内换号重试仍失败」分支。
// 只实现与本次断言相关的方法，其余按「无账号/无冷却」最小实现。
type failingVendorPool struct {
	vendorName string
	err        error
}

func (p *failingVendorPool) Vendor() string { return p.vendorName }

func (p *failingVendorPool) Forward(context.Context, vendor.ForwardOptions) (*vendor.ForwardResult, error) {
	return nil, p.err
}

func (p *failingVendorPool) EnsureValidToken(context.Context, *store.VendorAccount) error {
	return nil
}

func (p *failingVendorPool) RefreshCredits(context.Context, *store.VendorAccount) (*vendor.Credits, error) {
	return &vendor.Credits{}, nil
}

func (p *failingVendorPool) ClearCooldown(int64) {}

func (p *failingVendorPool) IsCoolingDown(int64) bool { return false }

func (p *failingVendorPool) CooldownUntil(int64) time.Time { return time.Time{} }

// newVendorLabelHandler 构造「上游名 ≠ 厂商名」的 Handler，用来验证输出不串厂商标识。
func newVendorLabelHandler(t *testing.T, upName, vendorName string) *Handler {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "xuanji.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { st.Close() })

	cfg := &config.Config{
		Upstreams: []config.Upstream{{
			Name: upName, Type: "openai", Vendor: vendorName,
			BaseURL: "http://127.0.0.1:1/v1", APIKey: "sk-unused", Priority: 10, Weight: 100,
			Models: []string{"m"},
		}},
		Routing: config.Routing{
			DefaultStrategy: "primary_backup",
			Rules:           []config.Rule{{Model: "m", Upstreams: []string{upName}, Strategy: "primary_backup"}},
		},
		Retry: config.Retry{MaxRetries: 1, RetryStatuses: []int{429, 500, 502, 503, 504}},
	}
	hc := health.New(cfg)
	t.Cleanup(hc.Close)
	h := New(cfg, router.New(cfg), hc)
	h.SetStore(st)
	h.SetRecorder(store.NewRecorder(st))
	return h
}

// TestVendorForward_ClientErrorMessageUsesActualVendor 确认「池转发失败」时
// 写回客户端的错误消息里用的是**真实厂商名**，不是写死的 codebuddy。
//
// 修复前：workbuddy 上游失败也给客户端回 "codebuddy 上游不可用"。
func TestVendorForward_ClientErrorMessageUsesActualVendor(t *testing.T) {
	tests := []struct {
		upName, vendorName string
	}{
		{"wb", "workbuddy"},
		{"cb", "codebuddy"},
		{"qd", "qoder"},
	}

	for _, tt := range tests {
		t.Run(tt.upName, func(t *testing.T) {
			h := newVendorLabelHandler(t, tt.upName, tt.vendorName)
			// 非 ErrNoAccounts 的失败 → 走到「池内已换号仍失败」分支
			h.SetVendorPool(tt.vendorName, &failingVendorPool{vendorName: tt.vendorName, err: errors.New("boom")})

			up := &config.Upstream{Name: tt.upName, Vendor: tt.vendorName, Models: []string{"m"}}
			w := httptest.NewRecorder()
			r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader("{}"))
			var out streamOutcome

			// last=true：直接走「已是最后一个候选 → 写错误给客户端」分支（vendor_forward.go:150）
			h.forwardViaVendorPool(
				w, r, []byte(`{"model":"m","messages":[]}`),
				up, "m", "m", false, true, time.Now(), &out, nil, nil,
			)

			body := w.Body.String()
			if w.Code == http.StatusOK {
				t.Fatalf("status = 200, want 非 200; body=%s", body)
			}
			// 客户端看到的错误消息必须指向真实厂商
			if !strings.Contains(body, tt.vendorName) {
				t.Errorf("响应体缺少真实厂商名 %q: %s", tt.vendorName, body)
			}
			// 反向保护：非 codebuddy 上游不得出现 codebuddy 字样
			if tt.vendorName != "codebuddy" && strings.Contains(body, "codebuddy") {
				t.Errorf("上游 vendor=%q，响应体却出现 \"codebuddy\"（硬编码未替换）: %s",
					tt.vendorName, body)
			}
		})
	}
}

// TestVendorForward_ErrorWrapUsesActualVendor 确认返回给上层的 error 文本
// （它会进「upstream failed, trying next ... error="..."」日志）也不串厂商标识。
func TestVendorForward_ErrorWrapUsesActualVendor(t *testing.T) {
	h := newVendorLabelHandler(t, "wb", "workbuddy")
	h.SetVendorPool("workbuddy", &failingVendorPool{vendorName: "workbuddy", err: errors.New("boom")})

	up := &config.Upstream{Name: "wb", Vendor: "workbuddy", Models: []string{"m"}}
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader("{}"))
	var out streamOutcome

	_, retryable, err, _, _, _, _ := h.forwardViaVendorPool(
		w, r, []byte(`{"model":"m","messages":[]}`),
		up, "m", "m", false, false, time.Now(), &out, nil, nil,
	)

	if err == nil {
		t.Fatal("池转发失败时 err 不应为 nil")
	}
	if !retryable {
		t.Error("池转发失败对上上游应可重试（让上层切下一个候选）")
	}
	if strings.Contains(err.Error(), "codebuddy") {
		t.Errorf("vendor=workbuddy 的 error 文本出现 \"codebuddy\"（硬编码未替换）: %v", err)
	}
	if !strings.Contains(err.Error(), "workbuddy") {
		t.Errorf("error 文本应含真实厂商名 workbuddy: %v", err)
	}
}

// 保证 fmt 被引用（不同 Go 版本下若上面用例缩减会编译不过）
var _ = fmt.Sprintf
