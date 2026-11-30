package admin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/icefairy/xuanji/internal/config"
	"github.com/icefairy/xuanji/internal/store"
)

// TestIsDeepSeekBalanceUpstream 验证「查余额」能力只按上游地址判定。
func TestIsDeepSeekBalanceUpstream(t *testing.T) {
	cases := []struct {
		base string
		want bool
	}{
		{"https://api.deepseek.com", true},
		{"https://api.deepseek.com/", true},
		{"https://api.deepseek.com/v1", true},
		{"api.deepseek.com", true},
		{"https://API.DeepSeek.com", true},
		{"https://api.deepseek.ai/v1", true},
		{"https://api.siliconflow.cn/v1", false},
		{"https://api.lwxiaoye.top/v1", false},      // 第三方中转
		{"https://api.deepseek.com.evil.cn", false}, // 后缀伪装
		{"", false},
		{"not a url", false},
	}
	for _, c := range cases {
		if got := isDeepSeekBalanceUpstream(c.base); got != c.want {
			t.Errorf("isDeepSeekBalanceUpstream(%q) = %v, want %v", c.base, got, c.want)
		}
	}
}

// TestFetchDeepSeekBalance 验证解析 + 路径拼接（/v1 剥掉 → /user/balance）。
func TestFetchDeepSeekBalance(t *testing.T) {
	var gotPath, gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{"is_available":true,"balance_infos":[` +
			`{"currency":"USD","total_balance":"5.00","granted_balance":"1.00","topped_up_balance":"4.00"},` +
			`{"currency":"CNY","total_balance":"110.00","granted_balance":"10.00","topped_up_balance":"100.00"}]}`))
	}))
	defer srv.Close()

	h, _ := newTestHandler(t, testConfig())
	up := &config.Upstream{Name: "ds", BaseURL: srv.URL + "/v1", APIKey: "sk-test"}
	b := h.fetchDeepSeekBalance(up)

	if !b.OK || b.Error != "" {
		t.Fatalf("want ok, got ok=%v err=%q", b.OK, b.Error)
	}
	if gotPath != "/user/balance" {
		t.Errorf("path = %q, want /user/balance", gotPath)
	}
	if gotAuth != "Bearer sk-test" {
		t.Errorf("auth = %q", gotAuth)
	}
	// 优先展示 CNY
	if b.Currency != "CNY" || b.Total != "110.00" || b.Granted != "10.00" || b.ToppedUp != "100.00" {
		t.Errorf("unexpected balance: %+v", b)
	}
	if !b.Available || len(b.Details) != 2 || b.CheckedAt == 0 {
		t.Errorf("unexpected balance fields: %+v", b)
	}
}

// TestFetchDeepSeekBalanceError 上游 401 时返回 ok=false + error。
func TestFetchDeepSeekBalanceError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"message":"invalid key"}}`))
	}))
	defer srv.Close()

	h, _ := newTestHandler(t, testConfig())
	b := h.fetchDeepSeekBalance(&config.Upstream{Name: "ds", BaseURL: srv.URL, APIKey: "bad"})
	if b.OK || b.Error == "" {
		t.Fatalf("want failure, got %+v", b)
	}
}

// TestUpstreamBalanceHandler 验证接口：非 DeepSeek 地址 400，DeepSeek 地址成功并落缓存。
func TestUpstreamBalanceHandler(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"is_available":true,"balance_infos":[{"currency":"CNY","total_balance":"8.88","granted_balance":"0.00","topped_up_balance":"8.88"}]}`))
	}))
	defer srv.Close()

	dbPath := filepath.Join(t.TempDir(), "t.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()
	if err := st.CreateUpstream(&store.UpstreamRow{Name: "ds", Type: "openai", BaseURL: "https://api.deepseek.com", APIKey: "k", Enabled: 1}); err != nil {
		t.Fatalf("create upstream: %v", err)
	}
	if err := st.CreateUpstream(&store.UpstreamRow{Name: "sf", Type: "openai", BaseURL: "https://api.siliconflow.cn/v1", Enabled: 1}); err != nil {
		t.Fatalf("create upstream: %v", err)
	}

	h, _ := newTestHandler(t, testConfig())
	h.SetStore(st)

	// 不支持的地址 → 400
	r := httptest.NewRequest(http.MethodGet, "/admin/upstreams/sf/balance", nil)
	r.SetPathValue("name", "sf")
	rr := httptest.NewRecorder()
	h.UpstreamBalance(rr, r)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("non-deepseek status = %d, want 400", rr.Code)
	}

	// DeepSeek 地址 → 200 且写缓存。
	// 测试环境无法真连 api.deepseek.com（handler 按 base_url 主机名鉴权），
	// 这里改验证「支持路径」的其余环节：fetch 解析 + 缓存写入 + 列表回显。
	up := &config.Upstream{Name: "ds", BaseURL: srv.URL, APIKey: "k"}
	b := h.fetchDeepSeekBalance(up)
	if !b.OK || b.Total != "8.88" {
		t.Fatalf("fetch balance failed: %+v", b)
	}
	h.saveBalanceCache("ds", b)

	// 列表接口应带出缓存余额 + balance_supported
	rr2 := httptest.NewRecorder()
	h.Upstreams(rr2, httptest.NewRequest(http.MethodGet, "/admin/upstreams", nil))
	var rows []upstreamResponse
	if err := json.Unmarshal(rr2.Body.Bytes(), &rows); err != nil {
		t.Fatalf("decode upstreams: %v", err)
	}
	var dsRow *upstreamResponse
	for i := range rows {
		if rows[i].Name == "ds" {
			dsRow = &rows[i]
		}
	}
	if dsRow == nil {
		t.Fatal("ds row not found")
	}
	if !dsRow.BalanceSupported || dsRow.Balance == nil || dsRow.Balance.Total != "8.88" {
		t.Fatalf("ds row missing balance: %+v", dsRow)
	}
}

// TestLoadBalanceCacheExpiry 超过 TTL 的缓存不再展示。
func TestLoadBalanceCacheExpiry(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "t.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()
	h, _ := newTestHandler(t, testConfig())
	h.SetStore(st)

	old := &upstreamBalance{OK: true, Total: "1.00", CheckedAt: 1000} // 1970 年，早已过期
	h.saveBalanceCache("ds", old)
	if got := h.loadBalanceCache("ds"); got != nil {
		t.Fatalf("expired cache should be nil, got %+v", got)
	}
	_ = os.Remove(dbPath)
}
