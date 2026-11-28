package codebuddy

import (
	"testing"
	"time"
)


// TestCooldown429Configurable 冷却时长可配置（默认 1 分钟）。
// 60 分钟对「模型繁忙」类 429 过重：单账号场景下整个池会空转一小时。
func TestCooldown429Configurable(t *testing.T) {
	p := &Pool{}
	if got := p.Cooldown429(); got != DefaultCooldown429 {
		t.Errorf("默认冷却 = %v, want %v", got, DefaultCooldown429)
	}
	if DefaultCooldown429 != time.Minute {
		t.Errorf("默认冷却应降到 1 分钟，got %v", DefaultCooldown429)
	}
	p.SetCooldown429(30 * time.Second)
	if got := p.Cooldown429(); got != 30*time.Second {
		t.Errorf("设置后 = %v, want 30s", got)
	}
	p.SetCooldown429(0) // 非法值忽略
	if got := p.Cooldown429(); got != 30*time.Second {
		t.Errorf("非法值不应覆盖，got %v", got)
	}
}
