package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

// TestWebEmbed_NoDiskWeb 验证无磁盘 web/ 目录时（单二进制发布/Docker 场景），
// go:embed 嵌入的资源能正常提供管理页。
func TestWebEmbed_NoDiskWeb(t *testing.T) {
	// 临时目录模拟无 web 的 CWD
	tmp, err := os.MkdirTemp("", "xuanji-no-web-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(tmp)

	oldWD, _ := os.Getwd()
	if err := os.Chdir(tmp); err != nil {
		t.Fatal(err)
	}
	defer os.Chdir(oldWD)

	fsys := webFileSystem()
	if fsys == nil {
		t.Fatal("webFileSystem() 返回 nil")
	}

	// 1. 首页 HTML 可从嵌入 FS 打开
	f, err := fsys.Open("admin_vue.html")
	if err != nil {
		t.Fatalf("嵌入的 admin_vue.html 无法打开: %v", err)
	}
	b, _ := io.ReadAll(f)
	f.Close()
	if !strings.Contains(string(b), "<html") && !strings.Contains(string(b), "html") {
		t.Errorf("admin_vue.html 内容异常，长度=%d", len(b))
	}
	t.Logf("admin_vue.html 嵌入 OK，大小=%d", len(b))

	// 2. /vue/ 静态资源（vue2.min.js）可访问
	req := httptest.NewRequest(http.MethodGet, "/vue/vue2.min.js", nil)
	rec := httptest.NewRecorder()
	http.StripPrefix("/vue/", http.FileServer(webVueFileSystem())).ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /vue/vue2.min.js status=%d", rec.Code)
	}
	if rec.Body.Len() < 1000 {
		t.Errorf("vue2.min.js 内容过短: %d", rec.Body.Len())
	}
	t.Logf("/vue/vue2.min.js 嵌入 OK，大小=%d", rec.Body.Len())
}

// TestWebEmbed_DiskPriority 验证磁盘 web/ 目录存在时优先走磁盘（开发模式）。
func TestWebEmbed_DiskPriority(t *testing.T) {
	tmp, err := os.MkdirTemp("", "xuanji-with-web-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(tmp)

	// 创建磁盘 web/admin_vue.html
	if err := os.MkdirAll(tmp+"/web", 0o755); err != nil {
		t.Fatal(err)
	}
	diskMarker := "<html>disk-version</html>"
	if err := os.WriteFile(tmp+"/web/admin_vue.html", []byte(diskMarker), 0o644); err != nil {
		t.Fatal(err)
	}

	oldWD, _ := os.Getwd()
	if err := os.Chdir(tmp); err != nil {
		t.Fatal(err)
	}
	defer os.Chdir(oldWD)

	fsys := webFileSystem()
	f, err := fsys.Open("admin_vue.html")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(f)
	f.Close()
	if string(b) != diskMarker {
		t.Errorf("应优先返回磁盘 web 版本, got=%q", string(b))
	}
	t.Log("磁盘 web 优先 OK")
}

// TestWebEmbed_CodebuddyVendorProfile 校验厂商账号页的厂商清单与差异配置。
//
// 2026-11-09 变更：WorkBuddy 并入 CodeBuddy（国内版/国际版各自同一套账户体系，
// 上游后端同源）。因此 pages 的下拉里只剩 codebuddy / qoder，
// 且 codebuddy 带签到与积分（签到可赚积分，是保留的核心能力）。
func TestWebEmbed_CodebuddyVendorProfile(t *testing.T) {
	f, err := webFileSystem().Open("admin_vue.html")
	if err != nil {
		t.Fatalf("打开 admin_vue.html: %v", err)
	}
	defer f.Close()
	b, err := io.ReadAll(f)
	if err != nil {
		t.Fatal(err)
	}
	html := string(b)
	for _, want := range []string{
		`vendorList: ["codebuddy", "qoder"]`,
		`codebuddy: { signin: true, importMode: "manual", checkinKey: "vendor.codebuddy.auto_checkin" }`,
		"vendorHasCredits",
		// OAuth 一次给出国内版/国际版两条链接（端点写死，用户零输入）
		"oauthPickPlatform",
	} {
		if !strings.Contains(html, want) {
			t.Errorf("admin_vue.html 缺少 %q", want)
		}
	}
	// 下拉里不应再出现独立的 workbuddy 厂商（已合并）。
	if strings.Contains(html, `"codebuddy", "qoder", "workbuddy"`) {
		t.Error("admin_vue.html 的 vendorList 仍包含 workbuddy（应已合并进 codebuddy）")
	}
	// 积分按钮仍由 vendorHasCredits 控制（codebuddy 等有积分厂商仍显示）
	if !strings.Contains(html, `v-else-if="vendorHasCredits" @click="accountAction(a, 'credits')"`) {
		t.Error("admin_vue.html 缺少积分按钮（vendorHasCredits 分支）")
	}
}

// TestWebEmbed_DailyActiveSummaryIsMethod 防止 dailyActiveSummary 再被放进 computed。
//
// 2026-11-09 事故：该函数被误放到 `computed:` 块里，而模板按 `dailyActiveSummary(a)`
// 调用 —— Vue 的 computed 是属性（不是函数），带参数调用会抛
// `TypeError: dailyActiveSummary is not a function`，整个账号页白屏。
// 这里用结构化断言（在 methods 块内、不在 computed 块内）锁死位置。
func TestWebEmbed_DailyActiveSummaryIsMethod(t *testing.T) {
	f, err := webFileSystem().Open("admin_vue.html")
	if err != nil {
		t.Fatalf("打开 admin_vue.html: %v", err)
	}
	defer f.Close()
	b, err := io.ReadAll(f)
	if err != nil {
		t.Fatal(err)
	}
	html := string(b)

	methodsIdx := strings.Index(html, "\n          methods: {")
	computedIdx := strings.Index(html, "\n          computed: {")
	watchIdx := strings.Index(html, "\n          watch: {")
	if methodsIdx < 0 || computedIdx < 0 || watchIdx < 0 || !(methodsIdx < computedIdx && computedIdx < watchIdx) {
		t.Fatalf("未找到 methods/computed/watch 块（idx: %d/%d/%d）", methodsIdx, computedIdx, watchIdx)
	}
	fnIdx := strings.Index(html, "dailyActiveSummary: function")
	if fnIdx < 0 {
		t.Fatal("admin_vue.html 缺少 dailyActiveSummary 定义")
	}
	if fnIdx < methodsIdx || fnIdx > computedIdx {
		t.Errorf("dailyActiveSummary 必须定义在 methods 块内（当前 idx=%d，methods=%d..%d）",
			fnIdx, methodsIdx, computedIdx)
	}
	// 模板必须是函数调用形式
	if !strings.Contains(html, "dailyActiveSummary(a)") {
		t.Error("模板应通过 dailyActiveSummary(a) 调用（带参数 → 必须是 method）")
	}
}

// TestWebEmbed_OAuthPanelVisibleWhenPlatforms 防止 OAuth 面板在多平台场景下不显示。
//
// 2026-11-09 事故：面板 v-if 只判断 `oauthLogin.url || oauthLogin.error`，而 CodeBuddy
// 的 start 接口返回 platforms（url 为空、不自动打开浏览器），于是两块都是空值 →
// 整个面板不渲染，用户点「OAuth 登录」后界面**毫无反应**（接口其实已成功）。
// platforms / status 必须参与 v-if。
func TestWebEmbed_OAuthPanelVisibleWhenPlatforms(t *testing.T) {
	html := readEmbedFile(t, "admin_vue.html")

	idx := strings.Index(html, `v-if="oauthLogin.url || oauthLogin.error`)
	if idx < 0 {
		t.Fatal("未找到 OAuth 面板的 v-if")
	}
	// v-if 表达式可能换行书写，取到最近的 `>` 或 `style=` 为止
	expr := html[idx : idx+400]
	for _, stop := range []string{"\n          style=", ">"} {
		if i := strings.Index(expr, stop); i > 0 {
			expr = expr[:i]
		}
	}
	for _, want := range []string{"oauthLogin.platforms.length", "oauthLogin.status"} {
		if !strings.Contains(expr, want) {
			t.Errorf("OAuth 面板 v-if 必须包含 %s（否则多平台/等待中状态下面板不可见）：%q",
				want, expr)
		}
	}

	// 状态字段必须初始化，否则 Vue 未声明的属性不会响应
	if !strings.Contains(html, `oauthLogin: {`) || !strings.Contains(html, `status: ""`) {
		t.Error("data.oauthLogin 需初始化 status 字段")
	}

	// 多平台分支必须给出可见提示，而不是静默 return
	if strings.Contains(html, "self.oauthLogin.pending = false;\n                    return;") {
		t.Error("多平台分支不应静默 return，必须设置可见提示文案")
	}
}

// readEmbedFile 读取 go:embed 的 web 文件内容。
func readEmbedFile(t *testing.T, name string) string {
	t.Helper()
	f, err := webFileSystem().Open(name)
	if err != nil {
		t.Fatalf("打开 %s: %v", name, err)
	}
	defer f.Close()
	b, err := io.ReadAll(f)
	if err != nil {
		t.Fatalf("读取 %s: %v", name, err)
	}
	return string(b)
}
