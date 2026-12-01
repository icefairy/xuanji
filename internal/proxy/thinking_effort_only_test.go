package proxy

import (
	"testing"

	"github.com/tidwall/gjson"
)

// TestApplyEffortOnlyThinking 验证「只认标准 reasoning_effort」的上游
// （AMD Radeon 实测 400 `"thinking" is not supported ... Use "reasoning_effort"`）
// 不会被注入任何方言字段，且关思考意图能还原成 reasoning_effort=none。
func TestApplyEffortOnlyThinking(t *testing.T) {
	cases := []struct {
		name        string
		body        string
		wantEffort  string // "" 表示字段应被删除
		wantNoField []string
	}{
		{
			name:        "客户端自带 thinking 被剥离",
			body:        `{"model":"DeepSeek-V4-Flash","thinking":{"type":"enabled"},"messages":[]}`,
			wantNoField: []string{"thinking"},
		},
		{
			name:        "thinking.type=disabled 还原为 effort none",
			body:        `{"model":"DeepSeek-V4-Flash","thinking":{"type":"disabled"},"messages":[]}`,
			wantEffort:  "none",
			wantNoField: []string{"thinking"},
		},
		{
			name:        "thinking disabled 与已有 effort 共存时保留原 effort",
			body:        `{"model":"DeepSeek-V4-Flash","thinking":{"type":"disabled"},"reasoning_effort":"high","messages":[]}`,
			wantEffort:  "high",
			wantNoField: []string{"thinking"},
		},
		{
			name:       "off 收敛为 none",
			body:       `{"model":"DeepSeek-V4-Flash","reasoning_effort":"off","messages":[]}`,
			wantEffort: "none",
		},
		{
			name:       "xhigh/max 原样透传（该上游实测接受）",
			body:       `{"model":"DeepSeek-V4-Flash","reasoning_effort":"xhigh","messages":[]}`,
			wantEffort: "xhigh",
		},
		{
			name:        "qwen 方言字段一并剥离",
			body:        `{"model":"Qwen3.8-Flash-Next","enable_thinking":true,"thinking_budget":4096,"messages":[]}`,
			wantNoField: []string{"enable_thinking", "thinking_budget"},
		},
		{
			name:        "output_config 剥离",
			body:        `{"model":"X","output_config":{"effort":"high"},"messages":[]}`,
			wantNoField: []string{"output_config"},
		},
	}
	for _, c := range cases {
		out, _ := applyEffortOnlyThinking([]byte(c.body))
		if c.wantEffort != "" {
			if got := gjson.GetBytes(out, "reasoning_effort").String(); got != c.wantEffort {
				t.Errorf("%s: reasoning_effort=%q want %q (body=%s)", c.name, got, c.wantEffort, out)
			}
		}
		for _, f := range c.wantNoField {
			if gjson.GetBytes(out, f).Exists() {
				t.Errorf("%s: 字段 %s 未剥离 (body=%s)", c.name, f, out)
			}
		}
	}
}

// TestApplyEffortOnlyThinking_NoChange 无思考字段时零改动（不阻断转发）。
func TestApplyEffortOnlyThinking_NoChange(t *testing.T) {
	body := []byte(`{"model":"DeepSeek-V4-Flash","messages":[{"role":"user","content":"hi"}],"max_tokens":8}`)
	out, changed := applyEffortOnlyThinking(body)
	if changed || string(out) != string(body) {
		t.Fatalf("expect no change, got changed=%v body=%s", changed, out)
	}
}
