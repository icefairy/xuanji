package admin

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/icefairy/xuanji/internal/health"
	"github.com/icefairy/xuanji/internal/store"
)

// TestUpdateUpstream_WeightChangeResetsAdaptive 手动改 weight 必须重置该上游的自适应惩罚，
// 否则新 weight 仍乘旧 factor，表现为「改了权重不生效」。
func TestUpdateUpstream_WeightChangeResetsAdaptive(t *testing.T) {
	s, err := store.Open(t.TempDir() + "/xuanji.db")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer s.Close()

	cfg := testConfig()
	hc := health.New(cfg)
	defer hc.Close()
	h := New(cfg, hc)
	h.SetStore(s)

	var resets []string
	h.SetAdaptiveReset(func(name string) { resets = append(resets, name) })

	if err := s.CreateUpstream(&store.UpstreamRow{
		Name: "wup", Type: "openai", BaseURL: "http://unused", APIKey: "k",
		Tier: "payg", Weight: 100, Models: `["m"]`,
	}); err != nil {
		t.Fatalf("create upstream: %v", err)
	}

	// 显式改 weight：应触发一次重置。
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPut, "/admin/upstreams/wup", strings.NewReader(`{"weight":200}`))
	req.SetPathValue("name", "wup")
	h.UpdateUpstream(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("update status = %d: %s", rr.Code, rr.Body.String())
	}
	if len(resets) != 1 || resets[0] != "wup" {
		t.Fatalf("adaptive resets = %v, want [wup]", resets)
	}
	up, err := s.GetUpstream("wup")
	if err != nil || up.Weight != 200 {
		t.Fatalf("weight = %v, err = %v, want 200", up, err)
	}

	// 不带 weight 的更新不应清掉自适应状态。
	rr2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodPut, "/admin/upstreams/wup", strings.NewReader(`{"tier":"payg"}`))
	req2.SetPathValue("name", "wup")
	h.UpdateUpstream(rr2, req2)
	if rr2.Code != http.StatusOK {
		t.Fatalf("second update status = %d: %s", rr2.Code, rr2.Body.String())
	}
	if len(resets) != 1 {
		t.Fatalf("adaptive resets after non-weight update = %v, want still 1", resets)
	}
}
