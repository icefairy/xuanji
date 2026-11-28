package codebuddy

import (
	"strings"
	"testing"
)

// 本测试锁定「指纹版本常量」与官方 CLI 的对应关系，避免升级 codebuddy 后忘改：
//   - UA 形态：CLI/<v> CodeBuddy/<v>（自 2.158.0 起未变）
//   - x-stainless-package-version：2.158.0 及以前 6.25.0，2.177.x 起 7.39.0
//   - x-stainless-runtime-version：2.151.0 → 2.178.1 一直是 v26.3.0
func TestFingerprintVersionConstants(t *testing.T) {
	if DefaultSDKVersion != "7.39.0" {
		t.Fatalf("stainless SDK 版本应为 7.39.0（实测 codebuddy 2.177.1/2.178.1），got %q", DefaultSDKVersion)
	}
	if DefaultRuntimeVersion != "v26.3.0" {
		t.Fatalf("stainless runtime 版本应为 v26.3.0，got %q", DefaultRuntimeVersion)
	}
	if !isSemver(DefaultCLIVersion) {
		t.Fatalf("DefaultCLIVersion 应是 x.y.z, got %q", DefaultCLIVersion)
	}
	if compareSemver(DefaultCLIVersion, "2.178.1") < 0 {
		t.Fatalf("DefaultCLIVersion 不应落后于 2.178.1, got %q", DefaultCLIVersion)
	}

	c := NewClient("", 0)
	h := c.cliHeaders("conv-v")
	v := c.cliVersion()
	if got, want := h["User-Agent"], "CLI/"+v+" CodeBuddy/"+v; got != want {
		t.Fatalf("User-Agent 形态错误: got %q want %q", got, want)
	}
	if h["X-IDE-Version"] != v || h["X-Product-Version"] != v {
		t.Fatalf("X-IDE-Version / X-Product-Version 应等于 CLI 版本 %q, got %q / %q",
			v, h["X-IDE-Version"], h["X-Product-Version"])
	}
	if h["X-Stainless-Package-Version"] != DefaultSDKVersion {
		t.Fatalf("X-Stainless-Package-Version 应为 %q, got %q", DefaultSDKVersion, h["X-Stainless-Package-Version"])
	}
	if h["X-Stainless-Runtime-Version"] != DefaultRuntimeVersion {
		t.Fatalf("X-Stainless-Runtime-Version 应为 %q, got %q", DefaultRuntimeVersion, h["X-Stainless-Runtime-Version"])
	}
	if h["X-Agent-Runtime"] != "other" {
		t.Fatalf("X-Agent-Runtime 应为 other（网关转发属「其他」形态），got %q", h["X-Agent-Runtime"])
	}
}

// DetectCLIVersion 只在本机装了 codebuddy 时返回目录版本，否则退回默认；
// 两种情况都必须是合法 x.y.z 且不低于默认版本下限判断所需格式。
func TestDetectCLIVersion(t *testing.T) {
	v := DetectCLIVersion()
	t.Logf("DetectCLIVersion() = %q（内置兜底 %q）", v, DefaultCLIVersion)
	if !isSemver(v) {
		t.Fatalf("DetectCLIVersion 应返回 x.y.z, got %q", v)
	}
	if strings.TrimSpace(v) != v {
		t.Fatalf("DetectCLIVersion 返回值不应含空白: %q", v)
	}
}
