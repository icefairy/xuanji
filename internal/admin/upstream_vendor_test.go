package admin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/icefairy/xuanji/internal/store"
)

// vendor/vendor_endpoint 的读写链路测试。
//
// 背景：这两个字段存在 config 表（键 upstream.<name>.vendor[_endpoint]），
// upstreams 表没有对应列。此前管理 API 完全不透传它们 —— 因此网页上无法新建
// 账号池型上游（codebuddy/cline/qoder），只能手工去改数据库。
func TestUpstreamVendorFieldRoundTrip(t *testing.T) {
	s, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer s.Close()

	h, _ := newTestHandler(t, testConfig())
	h.SetStore(s)

	// --- 新增：vendor / vendor_endpoint 必须落到 config 表 ---
	body := `{"name":"codebuddy","type":"codebuddy","base_url":"https://api.codebuddy.cn","api_key":"x",
	          "tier":"free","models":"claude-sonnet-4","vendor":"codebuddy",
	          "vendor_endpoint":"https://api.codebuddy.cn"}`
	req := httptest.NewRequest(http.MethodPost, "/admin/upstreams", strings.NewReader(body))
	rec := httptest.NewRecorder()
	h.CreateUpstream(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("CreateUpstream 状态码 = %d, body=%s", rec.Code, rec.Body.String())
	}
	if got := h.configString("upstream.codebuddy.vendor"); got != "codebuddy" {
		t.Errorf("upstream.codebuddy.vendor = %q, want %q", got, "codebuddy")
	}
	if got := h.configString("upstream.codebuddy.vendor_endpoint"); got != "https://api.codebuddy.cn" {
		t.Errorf("upstream.codebuddy.vendor_endpoint = %q", got)
	}

	// --- 列表：必须回显，否则编辑表单每次打开都是空的 ---
	listReq := httptest.NewRequest(http.MethodGet, "/admin/upstreams", nil)
	listRec := httptest.NewRecorder()
	h.Upstreams(listRec, listReq)
	var rows []upstreamResponse
	if err := json.Unmarshal(listRec.Body.Bytes(), &rows); err != nil {
		t.Fatalf("解析列表失败: %v (body=%s)", err, listRec.Body.String())
	}
	var found *upstreamResponse
	for i := range rows {
		if rows[i].Name == "codebuddy" {
			found = &rows[i]
		}
	}
	if found == nil {
		t.Fatal("列表中找不到 codebuddy 上游")
	}
	if found.Vendor != "codebuddy" {
		t.Errorf("列表回显 Vendor = %q, want codebuddy", found.Vendor)
	}
	if found.VendorEndpoint != "https://api.codebuddy.cn" {
		t.Errorf("列表回显 VendorEndpoint = %q", found.VendorEndpoint)
	}

	// --- 编辑：显式传空串 = 清除该键；未传 = 保持原值 ---
	updBody := `{"vendor":""}`
	updReq := httptest.NewRequest(http.MethodPut, "/admin/upstreams/codebuddy", strings.NewReader(updBody))
	updReq.SetPathValue("name", "codebuddy")
	updRec := httptest.NewRecorder()
	h.UpdateUpstream(updRec, updReq)
	if updRec.Code != http.StatusOK {
		t.Fatalf("UpdateUpstream 状态码 = %d, body=%s", updRec.Code, updRec.Body.String())
	}
	if got := h.configString("upstream.codebuddy.vendor"); got != "" {
		t.Errorf("显式传空串应清除 vendor，实际 = %q", got)
	}
	// vendor_endpoint 未传，必须保持原值（稀疏更新的核心保证）
	if got := h.configString("upstream.codebuddy.vendor_endpoint"); got != "https://api.codebuddy.cn" {
		t.Errorf("未传字段不应被清空，vendor_endpoint = %q", got)
	}
}
