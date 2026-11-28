package admin

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/icefairy/xuanji/internal/config"
	"github.com/icefairy/xuanji/internal/provider/codebuddy"
)

// TestCodebuddyUpstreamModels 验证 CodeBuddy 系上游（含历史 workbuddy 标识）返回内置模型清单。
//
// 2026-11-09：workbuddy 并入 codebuddy，两者共用同一份内置清单与同一个处理函数。
func TestCodebuddyUpstreamModels(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "no", http.StatusNotFound)
	}))
	defer srv.Close()

	cfg := testConfig()
	cfg.Upstreams = append(cfg.Upstreams, config.Upstream{
		// Vendor 用历史标识 workbuddy：应仍返回内置清单（已并入 codebuddy）。
		Name: "wb", Type: "openai", Vendor: "workbuddy", BaseURL: srv.URL,
	})
	h, _ := newTestHandler(t, cfg)

	r := httptest.NewRequest(http.MethodGet, "/admin/upstreams/wb/models", nil)
	r.SetPathValue("name", "wb")
	rr := httptest.NewRecorder()
	h.UpstreamModels(rr, r)

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rr.Code, rr.Body.String())
	}
	var resp struct {
		Status           string            `json:"status"`
		Models           []string          `json:"models"`
		Count            int               `json:"count"`
		Source           string            `json:"source"`
		SuggestedMapping map[string]string `json:"suggested_mapping"`
	}
	decodeBody(t, rr, &resp)

	if resp.Status != "ok" {
		t.Fatalf("status = %q, want ok", resp.Status)
	}
	if resp.Source != "builtin" {
		t.Errorf("source = %q, want builtin", resp.Source)
	}

	want := codebuddy.BuiltinCatalogModels()
	if len(resp.Models) != len(want) {
		t.Fatalf("models count = %d, want %d", len(resp.Models), len(want))
	}
	for i, id := range want {
		if resp.Models[i] != id {
			t.Errorf("models[%d] = %q, want %q", i, resp.Models[i], id)
		}
	}
	for _, id := range want {
		if got := resp.SuggestedMapping[id]; got != id {
			t.Errorf("mapping[%q] = %q, want %q", id, got, id)
		}
	}
}

func TestCodebuddyModelsPayloadShape(t *testing.T) {
	catalog := codebuddy.BuiltinCatalog()
	payload := codebuddyModelsPayload(catalog, "builtin", "note")
	models, _ := payload["models"].([]string)
	if len(models) != len(catalog) {
		t.Fatalf("models len = %d", len(models))
	}
	suggested, _ := payload["suggested_mapping"].(map[string]string)
	if len(suggested) != len(catalog) {
		t.Fatalf("suggested len = %d", len(suggested))
	}
	aliases, _ := payload["aliases"].(map[string]string)
	if len(aliases) != 0 {
		t.Errorf("aliases should be empty, got %d", len(aliases))
	}
}
