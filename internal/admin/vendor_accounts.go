package admin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/icefairy/xuanji/internal/provider/codebuddy"
	"github.com/icefairy/xuanji/internal/provider/vendor"
	"github.com/icefairy/xuanji/internal/store"
)

// 本文件提供 CodeBuddy 厂商账号的管理接口：
// 账号列表/新增/删除、手动签到、积分查询与刷新、OAuth 登录（start + poll）、
// refresh_token 手工导入。
//
// 设计要点：这些接口都**不需要**任何额外常驻进程——
// OAuth 用 state + 轮询（authUrl 可在任意设备浏览器打开），
// 签到是服务内的定时任务（见 provider/codebuddy/scheduler.go）。

// codebuddyVendor 是 CodeBuddy 的厂商标识（与 upstream.<name>.vendor 对应）。
const codebuddyVendor = "codebuddy"

// pendingLoginTTL 是未完成 OAuth 登录的保留时长（超过则清理，避免内存泄漏）。
const pendingLoginTTL = 15 * time.Minute

// pendingLogins 记录进行中的 OAuth 登录：state → 创建时间。
// 仅用于「前端刷新后仍能查询进度」以及过期清理；真正的轮询由前端驱动。
var (
	pendingLoginsMu sync.Mutex
	pendingLogins   = map[string]time.Time{}
)

func rememberPendingLogin(state string, now time.Time) {
	pendingLoginsMu.Lock()
	defer pendingLoginsMu.Unlock()
	// 顺带清理过期项
	for k, t := range pendingLogins {
		if now.Sub(t) > pendingLoginTTL {
			delete(pendingLogins, k)
		}
	}
	pendingLogins[state] = now
}

func forgetPendingLogin(state string) {
	pendingLoginsMu.Lock()
	defer pendingLoginsMu.Unlock()
	delete(pendingLogins, state)
}

// vendorPoolFor 取指定厂商的账号池（未注册返回 nil）。
func (h *Handler) vendorPoolFor(vendorName string) vendor.Pool {
	if h.vendorPool == nil {
		return nil
	}
	return h.vendorPool(vendorName)
}

// codebuddyPoolFor 取 CodeBuddy 账号池并断言到具体类型。
//
// CodeBuddy 独有能力（每日签到、积分查询、OAuth 网页登录、refresh token 导入）
// 不在 vendor.Pool 通用契约里 —— 那是 CodeBuddy 专属业务，Cline 等厂商没有对应概念。
// 与其往通用接口里塞一堆空实现，不如在这些专属端点上做类型断言，
// 断言失败（如对 Cline 调签到）时给出明确提示。
func (h *Handler) codebuddyPoolFor(vendorName string) (*codebuddy.Pool, bool) {
	p := h.vendorPoolFor(vendorName)
	if p == nil {
		return nil, false
	}
	cb, ok := p.(*codebuddy.Pool)
	return cb, ok
}

// errNotCodeBuddy 是「该厂商不支持此专属操作」的统一错误文案。
func notCodeBuddyErr(what string) string {
	return "该厂商不支持" + what + "（此功能仅 CodeBuddy 账号池提供）"
}

// vendorAccountView 是返回给前端的账号视图（敏感字段全部打码/省略）。
type vendorAccountView struct {
	ID       int64  `json:"id"`
	Vendor   string `json:"vendor"`
	Name     string `json:"name"`
	UID      string `json:"uid"`
	Nickname string `json:"nickname"`
	Email    string `json:"email"`
	Domain   string `json:"domain"`
	// Platform 是国内版/国际版的归类（china / international），按 domain 推断。
	// CodeBuddy 国内版与国际版是两套独立部署（token 平台绑定、端点不同），
	// 混装在一个池里时必须能一眼看出某个账号属于哪个平台。
	Platform        string `json:"platform"`
	PlatformName    string `json:"platform_name"`
	EnterpriseID    string `json:"enterprise_id"`
	Source          string `json:"source"`
	Enabled         bool   `json:"enabled"`
	AutoCheckin     bool   `json:"auto_checkin"`
	LastCheckinDate string `json:"last_checkin_date"`
	NextCheckinAt   int64  `json:"next_checkin_at"`
	LastUsedAt      int64  `json:"last_used_at"`
	UseCount        int64  `json:"use_count"`
	Note            string `json:"note"`
	// Weight 选号权重（1~100，越大越优先）。前端列表可原地编辑。
	Weight    int    `json:"weight"`
	CreatedAt string `json:"created_at"`
	// 令牌状态（不打码的只有「是否存在」与时间，避免泄露凭证）
	HasAccessToken  bool  `json:"has_access_token"`
	HasRefreshToken bool  `json:"has_refresh_token"`
	ExpiresAt       int64 `json:"expires_at"`
	// TokenACR 是 access_token 里的 acr（认证上下文等级）claim，仅供诊断展示。
	// **仅国际版平台**填值：被上游限制对话权限的国际版账号实测 acr=1（正常 acr=0），
	// 表现为对话一律 11128 但账号信息/刷新均正常，见 tokenACR 注释。
	// 国内版账号 acr 常态就是 1，不作为告警（否则整张列表亮红灯）。
	// 0 值同时是「正常账号」与「无法解析」的取值，故另用 TokenACRKnown 区分。
	TokenACR      int  `json:"token_acr"`
	TokenACRKnown bool `json:"token_acr_known"`
	// 积分
	UsageLeft  int64 `json:"usage_left"`
	UsageTotal int64 `json:"usage_total"`
	UsageUsed  int64 `json:"usage_used"`
	TodayUsed  int64 `json:"today_used"`
	// TodayCalls 当日被选中转发的次数（vendor_use_daily，实时；与积分缓存新旧无关）。
	// 之所以展示次数而非积分作为「用量」：积分缓存是按需刷新的（定时刷新已移除），
	// 几小时内可能一直不动，看上去像坏了。
	TodayCalls int64 `json:"today_calls"`
	// CreditCheckedAt 积分缓存的最近刷新时刻（Unix 毫秒，0=未查询过）。
	// 前端悬浮提示用：让用户知道积分数字是什么时候的。
	CreditCheckedAt int64 `json:"credit_checked_at"`
	// 到期/冷却状态（前端展示与人工判断用）
	TokenExpiringSoon bool   `json:"token_expiring_soon"`
	CoolingDown       bool   `json:"cooling_down"`
	CooldownUntil     int64  `json:"cooldown_until"`
	CreditExhausted   bool   `json:"credit_exhausted"`
	TodayCheckedIn    bool   `json:"today_checked_in"`
	TodayLabel        string `json:"today_label"`
	// Daily Active（国际版「每日活跃奖励」）观测。
	// 国际版没有签到接口，奖励是次日自动到账的独立资源包（Bonus Pack，30cr），
	// 因此只能靠「资源包集合是否新增」观测。这里给最近 7 天的记录。
	DailyActive []dailyActiveView `json:"daily_active,omitempty"`
}

// dailyActiveView 是 Daily Active 观测的单日记录（前端展示用）。
type dailyActiveView struct {
	DateKey      string `json:"date_key"`
	BonusCount   int64  `json:"bonus_count"`
	BonusCredits int64  `json:"bonus_credits"`
	Calls        int64  `json:"calls"`
	CheckedAt    int64  `json:"checked_at"`
}

// dailyActiveFor 取该账号最近 7 天的 Daily Active 观测（仅国际版）。
func dailyActiveFor(st *store.Store, a *store.VendorAccount) []dailyActiveView {
	if st == nil || a == nil || !codebuddy.IsInternational(a) {
		return nil
	}
	list, err := st.ListDailyActiveObs(a.ID, 7)
	if err != nil || len(list) == 0 {
		return nil
	}
	out := make([]dailyActiveView, 0, len(list))
	for _, o := range list {
		out = append(out, dailyActiveView{
			DateKey: o.DateKey, BonusCount: o.BonusCount,
			BonusCredits: o.BonusCredits, Calls: o.Calls, CheckedAt: o.CheckedAt,
		})
	}
	return out
}

// toAccountView 把存储层账号转成前端视图。
func toAccountView(a *store.VendorAccount, st *store.Store, p vendor.Pool, now time.Time, loc *time.Location) vendorAccountView {
	if loc == nil {
		loc = checkinLocation()
	}
	day := codebuddy.TodayKey(now, loc)
	// 平台归类只对 CodeBuddy 系有意义（其它厂商没有国内/国际两套部署）。
	platform, platformName := "", ""
	if a.Vendor == "codebuddy" {
		platform = codebuddy.PlatformOfDomain(a.Domain)
		platformName = codebuddy.PlatformName(platform)
	}
	// acr 诊断只在**国际版平台**上做。
	//
	// 为什么限定平台（2026-11-09 修）：acr=1 只在 WorkBuddy 国际版被上游限制
	// 对话权限时才是异常信号（当时实测：对话全 11128，但账号信息/刷新都正常）。
	// 国内版账号的 token 常态就是 acr=1（实测 15/16/22/23/24 五个账号 acr=1，
	// 且它们在合并前一直正常跨账号供数、请求 200）——把它当告警会让整张列表
	// 亮红灯，反而掩盖真问题。
	acr, acrOK := 0, false
	if platform == codebuddy.PlatformInternational {
		acr, acrOK = tokenACR(a.AccessToken)
	}
	v := vendorAccountView{
		ID:                a.ID,
		Vendor:            a.Vendor,
		Platform:          platform,
		PlatformName:      platformName,
		Name:              a.Name,
		UID:               a.UID,
		Nickname:          a.Nickname,
		Email:             a.Email,
		Domain:            a.Domain,
		EnterpriseID:      a.EnterpriseID,
		Source:            a.Source,
		Enabled:           a.Enabled,
		AutoCheckin:       a.AutoCheckin,
		LastCheckinDate:   a.LastCheckinDate,
		NextCheckinAt:     a.NextCheckinAt,
		LastUsedAt:        a.LastUsedAt,
		UseCount:          a.UseCount,
		Note:              a.Note,
		Weight:            store.NormalizeWeight(a.Weight),
		CreatedAt:         a.CreatedAt,
		HasAccessToken:    a.AccessToken != "",
		HasRefreshToken:   a.RefreshToken != "",
		ExpiresAt:         a.ExpiresAt,
		TokenACR:          acr,
		TokenACRKnown:     acrOK,
		UsageLeft:         a.UsageLeft,
		UsageTotal:        a.UsageTotal,
		TokenExpiringSoon: a.NeedRefresh(now.UnixMilli()),
		CreditExhausted:   a.IsCreditExhausted(),
		TodayCheckedIn:    a.LastCheckinDate == day,
		DailyActive:       dailyActiveFor(st, a),
	}
	if p != nil {
		if p.IsCoolingDown(a.ID) {
			v.CoolingDown = true
			v.CooldownUntil = p.CooldownUntil(a.ID).UnixMilli()
		}
	}
	// 读取 usage_used（累计）、今日消耗（基线快照差值）与今日转发次数。
	if st != nil {
		_, _, used, checkedAt, _, _ := st.GetVendorCredit(a.ID)
		v.UsageUsed = used
		v.CreditCheckedAt = checkedAt
		v.TodayUsed = todayUsedSinceMidnight(st, a.ID, day, used, a.UsageLeft, a.UsageTotal)
		if n, err := st.GetVendorUseCalls(a.ID, day); err == nil {
			v.TodayCalls = n
		}
	}
	// 人读的签到状态：已签 / 未签（预计时间）。时间按签到时区展示，
	// 避免服务器本地时区与签到时区不一致时前端显示的时刻对不上。
	if v.TodayCheckedIn {
		v.TodayLabel = "今日已签"
	} else if a.NextCheckinAt > 0 {
		v.TodayLabel = "今日未签 · 预计 " + time.UnixMilli(a.NextCheckinAt).In(loc).Format("15:04")
	} else {
		v.TodayLabel = "今日未签"
	}
	return v
}

// todayUsedSinceMidnight 计算「今日消耗」：当前累计已用 - 当日 0 点基线快照。
//
// 口径要点：只算当天 00:00（签到时区）起的增量，且**建档优先**——当日尚无快照时
// 以本次观测的累计值作为基线（今日记为 0），而不是拿历史累计当今日消耗。
// 2026-09-28 实测：快照只在「签到成功后刷新积分」时写入，于是漏建当日快照的账号
// 会在列表里显示 today_used=4275（真实今日消耗只有几十）。
//
// 列表与「积分」动作共用本函数，避免两处口径各自漂移。
func todayUsedSinceMidnight(st *store.Store, accountID int64, day string, usageUsed, usageLeft, usageTotal int64) int64 {
	if st == nil {
		return 0
	}
	base, _, err := st.EnsureVendorCreditSnapshot(accountID, day, usageUsed, usageLeft, usageTotal)
	if err != nil || usageUsed <= base {
		return 0
	}
	return usageUsed - base
}

// CodeBuddyAccounts 处理 /admin/vendor-accounts 的 GET/POST。
//
// GET  ?vendor=codebuddy         列出账号
// POST {vendor,name,refresh_token,domain,auto_checkin}  手工导入（refresh_token 换令牌）
func (h *Handler) CodeBuddyAccounts(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		h.listVendorAccounts(w, r)
	case http.MethodPost:
		h.importVendorAccount(w, r)
	default:
		writeJSONStatus(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
	}
}

func (h *Handler) listVendorAccounts(w http.ResponseWriter, r *http.Request) {
	st := h.store
	if st == nil {
		writeJSONStatus(w, http.StatusServiceUnavailable, map[string]string{"error": "store 不可用"})
		return
	}
	vendor := strings.TrimSpace(r.URL.Query().Get("vendor"))
	if vendor == "" {
		vendor = codebuddyVendor
	}
	accounts, err := st.ListVendorAccounts(vendor)
	if err != nil {
		writeJSONStatus(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	pool := h.vendorPoolFor(vendor)
	now := time.Now()
	views := make([]vendorAccountView, 0, len(accounts))
	for _, a := range accounts {
		views = append(views, toAccountView(a, st, pool, now, checkinLocation()))
	}

	// 附上签到窗口与调度信息，前端直接展示（无需前端算时区）
	// 时区用签到口径（Asia/Shanghai），不用服务器本地时区。
	loc := checkinLocation()
	start, end := codebuddy.WindowBounds(now, loc)
	writeJSONStatus(w, http.StatusOK, map[string]any{
		"accounts": views,
		"count":    len(views),
		"checkin": map[string]any{
			"window_start": start.Format("15:04"),
			"window_end":   end.Format("15:04"),
			"timezone":     loc.String(),
		},
	})
}

// importVendorAccount 用 refresh_token 手工导入账号。
func (h *Handler) importVendorAccount(w http.ResponseWriter, r *http.Request) {
	st := h.store
	if st == nil {
		writeJSONStatus(w, http.StatusServiceUnavailable, map[string]string{"error": "store 不可用"})
		return
	}
	var req struct {
		Vendor       string `json:"vendor"`
		Name         string `json:"name"`
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		Domain       string `json:"domain"`
		AutoCheckin  *bool  `json:"auto_checkin"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONStatus(w, http.StatusBadRequest, map[string]string{"error": "请求体不是合法 JSON: " + err.Error()})
		return
	}
	vendor := strings.TrimSpace(req.Vendor)
	if vendor == "" {
		vendor = codebuddyVendor
	}
	if strings.TrimSpace(req.RefreshToken) == "" {
		writeJSONStatus(w, http.StatusBadRequest, map[string]string{"error": "refresh_token 不能为空"})
		return
	}

	pool := h.vendorPoolFor(vendor)
	if pool == nil {
		writeJSONStatus(w, http.StatusServiceUnavailable,
			map[string]string{"error": "账号池未初始化（请确认已配置 upstream.<name>.vendor=" + vendor + " 并重启服务）"})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()

	cbPool, ok := h.codebuddyPoolFor(vendor)
	if !ok {
		writeJSONStatus(w, http.StatusBadRequest, map[string]string{
			"error": "该厂商不支持 refresh_token 手工导入"})
		return
	}
	acct, err := cbPool.Client().ImportByRefreshToken(ctx, req.RefreshToken, req.Name, req.Domain, time.Now().UnixMilli())
	if err != nil {
		writeJSONStatus(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}

	// 同 uid 已存在 → 更新令牌（幂等导入，避免重复账号）
	if existing, ferr := st.FindVendorAccount(vendor, acct.UID); ferr == nil && existing != nil && acct.UID != "" {
		existing.Name = firstNonEmpty(req.Name, existing.Name)
		existing.AccessToken = acct.AccessToken
		existing.RefreshToken = acct.RefreshToken
		existing.Domain = codebuddy.CanonicalDomain(acct.Domain)
		existing.ExpiresAt = acct.ExpiresAt
		existing.RefreshExpiresAt = acct.RefreshExpiresAt
		existing.LastRefreshAt = acct.LastRefreshAt
		existing.Nickname = firstNonEmpty(acct.Nickname, existing.Nickname)
		if err := st.UpdateVendorAccount(existing); err != nil {
			writeJSONStatus(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		if pool != nil {
			pool.ClearCooldown(existing.ID)
		}
		writeJSONStatus(w, http.StatusOK, map[string]any{"ok": true, "updated": true, "id": existing.ID})
		return
	}

	autoCheckin := true
	if req.AutoCheckin != nil {
		autoCheckin = *req.AutoCheckin
	}
	id, err := st.CreateVendorAccount(&store.VendorAccount{
		Vendor:           vendor,
		Name:             firstNonEmpty(req.Name, acct.Nickname),
		UID:              acct.UID,
		Nickname:         acct.Nickname,
		AccessToken:      acct.AccessToken,
		RefreshToken:     acct.RefreshToken,
		Domain:           codebuddy.CanonicalDomain(acct.Domain),
		ExpiresAt:        acct.ExpiresAt,
		RefreshExpiresAt: acct.RefreshExpiresAt,
		LastRefreshAt:    acct.LastRefreshAt,
		EnterpriseID:     acct.EnterpriseID,
		Source:           "manual",
		Enabled:          true,
		AutoCheckin:      autoCheckin,
	})
	if err != nil {
		writeJSONStatus(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSONStatus(w, http.StatusOK, map[string]any{"ok": true, "created": true, "id": id})
}

// CodeBuddyAccountAction 处理 /admin/vendor-accounts/{id}/{action}。
// action: delete | checkin | status | credits | toggle | test | token
func (h *Handler) CodeBuddyAccountAction(w http.ResponseWriter, r *http.Request) {
	idStr := r.PathValue("id")
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		writeJSONStatus(w, http.StatusBadRequest, map[string]string{"error": "非法的账号 id"})
		return
	}
	action := r.PathValue("action")

	switch action {
	case "delete":
		h.deleteVendorAccount(w, r, id)
	case "checkin":
		h.checkinVendorAccount(w, r, id)
	case "status":
		h.statusVendorAccount(w, r, id)
	case "credits":
		h.creditsVendorAccount(w, r, id)
	case "toggle":
		h.toggleVendorAccount(w, r, id)
	case "test":
		h.testVendorAccount(w, r, id)
	case "token":
		h.getRefreshToken(w, r, id)
	case "daily-active":
		h.observeDailyActive(w, r, id)
	default:
		writeJSONStatus(w, http.StatusNotFound, map[string]string{"error": "未知操作: " + action})
	}
}

func (h *Handler) deleteVendorAccount(w http.ResponseWriter, r *http.Request, id int64) {
	st := h.store
	if st == nil {
		writeJSONStatus(w, http.StatusServiceUnavailable, map[string]string{"error": "store 不可用"})
		return
	}
	if err := st.DeleteVendorAccount(id); err != nil {
		writeJSONStatus(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSONStatus(w, http.StatusOK, map[string]any{"ok": true})
}

// checkinVendorAccount 手动执行一次签到（自动调度之外的补签入口）。
func (h *Handler) checkinVendorAccount(w http.ResponseWriter, r *http.Request, id int64) {
	st := h.store
	if st == nil {
		writeJSONStatus(w, http.StatusServiceUnavailable, map[string]string{"error": "store 不可用"})
		return
	}
	a, err := st.GetVendorAccount(id)
	if err != nil {
		writeJSONStatus(w, http.StatusNotFound, map[string]string{"error": "账号不存在"})
		return
	}
	pool := h.vendorPoolFor(a.Vendor)
	if pool == nil {
		writeJSONStatus(w, http.StatusServiceUnavailable, map[string]string{"error": "账号池未初始化"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()

	if err := pool.EnsureValidToken(ctx, a); err != nil {
		writeJSONStatus(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	res, err := h.dailyCheckinFor(ctx, a)
	if err != nil {
		writeJSONStatus(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	// 成功后记录今日已签到（与调度器口径一致，按签到时区算自然日）
	day := codebuddy.TodayKey(time.Now(), checkinLocation())
	if err := st.UpdateVendorAccountCheckin(id, day, 0); err != nil {
		writeJSONStatus(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSONStatus(w, http.StatusOK, map[string]any{
		"ok":                 true,
		"already_checked_in": res.AlreadyCheckedIn,
		"msg":                res.Msg,
		"date":               day,
	})
}

// statusVendorAccount 查询签到活动状态（不上报签到）。
func (h *Handler) statusVendorAccount(w http.ResponseWriter, r *http.Request, id int64) {
	st := h.store
	if st == nil {
		writeJSONStatus(w, http.StatusServiceUnavailable, map[string]string{"error": "store 不可用"})
		return
	}
	a, err := st.GetVendorAccount(id)
	if err != nil {
		writeJSONStatus(w, http.StatusNotFound, map[string]string{"error": "账号不存在"})
		return
	}
	pool := h.vendorPoolFor(a.Vendor)
	if pool == nil {
		writeJSONStatus(w, http.StatusServiceUnavailable, map[string]string{"error": "账号池未初始化"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	if err := pool.EnsureValidToken(ctx, a); err != nil {
		writeJSONStatus(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	s, err := h.checkinStatusFor(ctx, a)
	if err != nil {
		writeJSONStatus(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	writeJSONStatus(w, http.StatusOK, map[string]any{
		"ok":               true,
		"today_checked_in": s.TodayCheckedIn,
		"active":           s.Active,
	})
}

// creditsVendorAccount 刷新并返回积分余额（同时写入缓存，池模式据此跳过耗尽账号）。
func (h *Handler) creditsVendorAccount(w http.ResponseWriter, r *http.Request, id int64) {
	st := h.store
	if st == nil {
		writeJSONStatus(w, http.StatusServiceUnavailable, map[string]string{"error": "store 不可用"})
		return
	}
	a, err := st.GetVendorAccount(id)
	if err != nil {
		writeJSONStatus(w, http.StatusNotFound, map[string]string{"error": "账号不存在"})
		return
	}
	pool := h.vendorPoolFor(a.Vendor)
	if pool == nil {
		writeJSONStatus(w, http.StatusServiceUnavailable, map[string]string{"error": "账号池未初始化"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()

	cr, err := pool.RefreshCredits(ctx, a)
	if err != nil {
		writeJSONStatus(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}

	// 今日消耗 = 当前已用 - 当日基线快照（缺快照则本次建档，从 0 起算）
	day := codebuddy.TodayKey(time.Now(), checkinLocation())
	todayUsed := todayUsedSinceMidnight(st, id, day, cr.UsageUsed, cr.UsageLeft, cr.UsageTotal)
	writeJSONStatus(w, http.StatusOK, map[string]any{
		"ok":          true,
		"usage_left":  cr.UsageLeft,
		"usage_total": cr.UsageTotal,
		"usage_used":  cr.UsageUsed,
		"today_used":  todayUsed,
		"resources":   cr.Resources,
	})
}

// toggleVendorAccount 切换启用状态或自动签到开关。
// body: {"enabled":bool} 或 {"auto_checkin":bool}
func (h *Handler) toggleVendorAccount(w http.ResponseWriter, r *http.Request, id int64) {
	st := h.store
	if st == nil {
		writeJSONStatus(w, http.StatusServiceUnavailable, map[string]string{"error": "store 不可用"})
		return
	}
	var req struct {
		Enabled     *bool   `json:"enabled"`
		AutoCheckin *bool   `json:"auto_checkin"`
		Name        *string `json:"name"`
		// Weight 选号权重。传了才改（部分更新语义），不传保持原值。
		Weight *int `json:"weight"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONStatus(w, http.StatusBadRequest, map[string]string{"error": "请求体不合法: " + err.Error()})
		return
	}
	a, err := st.GetVendorAccount(id)
	if err != nil {
		writeJSONStatus(w, http.StatusNotFound, map[string]string{"error": "账号不存在"})
		return
	}
	if req.Enabled != nil {
		a.Enabled = *req.Enabled
	}
	if req.AutoCheckin != nil {
		a.AutoCheckin = *req.AutoCheckin
	}
	if req.Name != nil && strings.TrimSpace(*req.Name) != "" {
		a.Name = strings.TrimSpace(*req.Name)
	}
	if req.Weight != nil {
		// 越界不报错，直接夹到 [1,100]：前端滑块/输入框可能是拖动中提交，
		// 与其让用户看到报错，不如静默收敛到合法值（返回值里能看到最终值）。
		a.Weight = store.NormalizeWeight(*req.Weight)
	}
	if err := st.UpdateVendorAccount(a); err != nil {
		writeJSONStatus(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSONStatus(w, http.StatusOK, map[string]any{
		"ok": true, "enabled": a.Enabled, "auto_checkin": a.AutoCheckin,
		"name": a.Name, "weight": a.Weight,
	})
}

// getRefreshToken 返回账号的 refresh_token 明文。
// 列表接口只暴露 has_refresh_token 布尔防泄露；管理员按需取回明文，
// 用于在多套实例之间搬运账号（另一侧的「+ 手工导入」粘贴该值）。
func (h *Handler) getRefreshToken(w http.ResponseWriter, r *http.Request, id int64) {
	st := h.store
	if st == nil {
		writeJSONStatus(w, http.StatusServiceUnavailable, map[string]string{"error": "store 不可用"})
		return
	}
	a, err := st.GetVendorAccount(id)
	if err != nil {
		writeJSONStatus(w, http.StatusNotFound, map[string]string{"error": "账号不存在"})
		return
	}
	if a.RefreshToken == "" {
		writeJSONStatus(w, http.StatusBadRequest, map[string]string{"error": "该账号没有 refresh_token"})
		return
	}
	writeJSONStatus(w, http.StatusOK, map[string]any{
		"ok":            true,
		"vendor":        a.Vendor,
		"name":          a.Name,
		"refresh_token": a.RefreshToken,
	})
}

// testVendorAccount 对账号做一次真实探测。
//
// 两层语义：
//  1. 基础探测（所有厂商）：刷新令牌 + 查积分，证明凭证有效；
//  2. 深度探测（实现 vendor.AccountProber 的厂商，如 codebuddy）：
//     发一次真实对话请求，证明账号**真的能对话**。
//
// 为什么必须深度探测（2026-10-19 实测）：只做第 1 层时，一个对任何对话请求
// 都返回 11128 的封禁账号依然报 ok=true，而上游封禁/429 限流/模型下线全部
// 测不出来。管理员点「测试」看到绿标就去启用，下一条真实请求立刻失败。
//
// 冷却只在**探测确实成功**时清除：探测失败还清冷却，会让被封的账号反复
// 回到轮询队列里白白吃掉请求。
func (h *Handler) testVendorAccount(w http.ResponseWriter, r *http.Request, id int64) {
	st := h.store
	if st == nil {
		writeJSONStatus(w, http.StatusServiceUnavailable, map[string]string{"error": "store 不可用"})
		return
	}
	a, err := st.GetVendorAccount(id)
	if err != nil {
		writeJSONStatus(w, http.StatusNotFound, map[string]string{"error": "账号不存在"})
		return
	}
	pool := h.vendorPoolFor(a.Vendor)
	if pool == nil {
		writeJSONStatus(w, http.StatusServiceUnavailable, map[string]string{"error": "账号池未初始化"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
	defer cancel()

	if err := pool.EnsureValidToken(ctx, a); err != nil {
		writeJSONStatus(w, http.StatusBadGateway, map[string]any{"ok": false, "error": err.Error()})
		return
	}

	// 深度探测：真实对话请求（厂商实现 AccountProber 时）
	if prober, ok := pool.(vendor.AccountProber); ok {
		res, perr := prober.ProbeAccount(ctx, a)
		if perr != nil {
			writeJSONStatus(w, http.StatusBadGateway, map[string]any{"ok": false, "error": perr.Error()})
			return
		}
		if !res.OK {
			// 探测失败：**不**清冷却，并告诉管理员到底卡在哪
			writeJSONStatus(w, http.StatusOK, map[string]any{
				"ok": false, "error": res.Detail, "probed": true,
			})
			return
		}
		pool.ClearCooldown(id)
		view := map[string]any{"ok": true, "probed": true, "probe_model": res.Detail}
		// 探针厂商可选报额度（如 codebuddy）；WorkBuddy 国际版积分接口已下线，
		// RefreshCredits 返回零值，此处不再刷积分也不报「积分查询失败」警告。
		if cr, cerr := pool.RefreshCredits(ctx, a); cerr == nil && cr != nil && cr.UsageTotal > 0 {
			view["usage_left"] = cr.UsageLeft
			view["usage_total"] = cr.UsageTotal
		} else if cerr != nil {
			view["warning"] = "令牌与对话可用，但积分查询失败: " + cerr.Error()
		}
		writeJSONStatus(w, http.StatusOK, view)
		return
	}

	// 无深度探测能力的厂商：退回基础探测（令牌 + 积分）
	cr, cerr := pool.RefreshCredits(ctx, a)
	if cerr != nil {
		writeJSONStatus(w, http.StatusOK, map[string]any{
			"ok": true, "warning": "令牌有效，但积分查询失败: " + cerr.Error(),
		})
		return
	}
	pool.ClearCooldown(id)
	writeJSONStatus(w, http.StatusOK, map[string]any{
		"ok": true, "usage_left": cr.UsageLeft, "usage_total": cr.UsageTotal,
	})
}

// CodeBuddyOAuthStart 发起 OAuth 登录，返回**两个平台**的 authUrl。
//
// 为什么一次给两个平台：CodeBuddy 国内版与国际版是两套独立部署，token 平台绑定
// （国际版 token 打国内端点 401，反之亦然），而平台端点写死在
// internal/provider/codebuddy 里——用户不需要、也不应该填任何地址。
// 前端把两条链接都列出来，用户点自己账号所在平台那条即可，零输入。
//
// 请求可用 ?platform=china|international 只要其中一个（脚本/自动化用）。
func (h *Handler) CodeBuddyOAuthStart(w http.ResponseWriter, r *http.Request) {
	pool, ok := h.codebuddyPoolFor(codebuddyVendor)
	if !ok {
		writeJSONStatus(w, http.StatusBadRequest, map[string]string{
			"error": notCodeBuddyErr("OAuth 网页登录")})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	want := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("platform")))
	platforms := []string{codebuddy.PlatformChina, codebuddy.PlatformInternational}
	if want != "" {
		platforms = []string{want}
	}

	type entry struct {
		Platform string `json:"platform"`
		Label    string `json:"label"`
		State    string `json:"state"`
		AuthURL  string `json:"auth_url"`
	}
	out := make([]entry, 0, 2)
	var firstErr error
	for _, pf := range platforms {
		st, ferr := pool.Client().FetchAuthStateFor(ctx, pf)
		if ferr != nil {
			if firstErr == nil {
				firstErr = ferr
			}
			continue
		}
		rememberPendingLogin(st.State, time.Now())
		out = append(out, entry{
			Platform: pf,
			Label:    platformLabel(pf),
			State:    st.State,
			AuthURL:  st.AuthURL,
		})
	}
	if len(out) == 0 {
		msg := "获取登录 state 失败"
		if firstErr != nil {
			msg = firstErr.Error()
		}
		writeJSONStatus(w, http.StatusBadGateway, map[string]string{"error": msg})
		return
	}
	resp := map[string]any{"ok": true, "platforms": out}
	// 兼容老前端：只有一个平台时同时给出顶层 state/auth_url。
	resp["state"] = out[0].State
	resp["auth_url"] = out[0].AuthURL
	writeJSONStatus(w, http.StatusOK, resp)
}

// platformLabel 返回平台的中文展示名。
func platformLabel(p string) string {
	switch p {
	case codebuddy.PlatformInternational:
		return "国际版（codebuddy.ai）"
	case codebuddy.PlatformChina:
		return "国内版（copilot.tencent.com）"
	}
	return p
}

// CodeBuddyOAuthPoll 轮询一次 OAuth 登录进度。
//
// 关键设计：轮询由**前端驱动**（每次请求查一次），而不是服务端起一个
// 「等待登录完成」的常驻 goroutine。这样即使浏览器关闭，也不会在服务端
// 留下悬挂的等待任务；用户随时可以重新发起。单次轮询很短（一个 HTTP 往返），
// 因此不需要额外进程或后台任务。
func (h *Handler) CodeBuddyOAuthPoll(w http.ResponseWriter, r *http.Request) {
	st := h.store
	if st == nil {
		writeJSONStatus(w, http.StatusServiceUnavailable, map[string]string{"error": "store 不可用"})
		return
	}
	state := strings.TrimSpace(r.URL.Query().Get("state"))
	if state == "" {
		writeJSONStatus(w, http.StatusBadRequest, map[string]string{"error": "缺少 state 参数"})
		return
	}
	// platform 由前端在点击某条 authUrl 时带上（state 与平台一一对应）。
	// 缺省时按「哪个平台能换到 token 就用哪个」逐个试，兼容手工调用。
	platform := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("platform")))

	pool, ok := h.codebuddyPoolFor(codebuddyVendor)
	if !ok {
		writeJSONStatus(w, http.StatusBadRequest, map[string]string{
			"error": notCodeBuddyErr("OAuth 网页登录")})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	tryPlatforms := []string{platform}
	if platform == "" {
		tryPlatforms = []string{codebuddy.PlatformChina, codebuddy.PlatformInternational}
	}

	var acct *codebuddy.Account
	var lastErr error
	for _, pf := range tryPlatforms {
		a, err := pool.Client().CompleteOAuthLoginOnPlatform(ctx, pf, state, time.Now().UnixMilli(), 1, nil,
			func(ctx context.Context, d time.Duration) error { return nil })
		if err != nil {
			lastErr = err
			// 明确「还在等授权」时不必再试其它平台，直接回 pending 让前端继续轮询。
			if errors.Is(err, codebuddy.ErrAuthPending) {
				writeJSONStatus(w, http.StatusOK, map[string]any{
					"ok": false, "pending": true, "error": err.Error(),
				})
				return
			}
			continue
		}
		acct = a
		break
	}
	if acct == nil {
		msg := "登录未完成"
		if lastErr != nil {
			msg = lastErr.Error()
		}
		writeJSONStatus(w, http.StatusOK, map[string]any{"ok": false, "error": msg})
		return
	}

	vendorName := codebuddyVendor
	autoCheckin := true
	if existing, _ := st.FindVendorAccount(vendorName, acct.UID); existing != nil && acct.UID != "" {
		existing.Name = firstNonEmpty(existing.Name, acct.Nickname)
		existing.Nickname = firstNonEmpty(acct.Nickname, existing.Nickname)
		existing.AccessToken = acct.AccessToken
		existing.RefreshToken = acct.RefreshToken
		existing.Domain = codebuddy.CanonicalDomain(acct.Domain)
		existing.ExpiresAt = acct.ExpiresAt
		existing.RefreshExpiresAt = acct.RefreshExpiresAt
		existing.LastRefreshAt = acct.LastRefreshAt
		existing.EnterpriseID = acct.EnterpriseID
		existing.UID = acct.UID
		if uerr := st.UpdateVendorAccount(existing); uerr != nil {
			writeJSONStatus(w, http.StatusInternalServerError, map[string]string{"error": uerr.Error()})
			return
		}
		if pool != nil {
			pool.ClearCooldown(existing.ID)
		}
		forgetPendingLogin(state)
		writeJSONStatus(w, http.StatusOK, map[string]any{"ok": true, "updated": true, "id": existing.ID,
			"name": firstNonEmpty(existing.Name, acct.Nickname)})
		return
	}

	id, cerr := st.CreateVendorAccount(&store.VendorAccount{
		Vendor:           vendorName,
		Name:             firstNonEmpty(acct.Nickname, acct.UID),
		UID:              acct.UID,
		Nickname:         acct.Nickname,
		AccessToken:      acct.AccessToken,
		RefreshToken:     acct.RefreshToken,
		Domain:           codebuddy.CanonicalDomain(acct.Domain),
		ExpiresAt:        acct.ExpiresAt,
		RefreshExpiresAt: acct.RefreshExpiresAt,
		LastRefreshAt:    acct.LastRefreshAt,
		EnterpriseID:     acct.EnterpriseID,
		Source:           "oauth",
		Enabled:          true,
		AutoCheckin:      autoCheckin,
	})
	if cerr != nil {
		writeJSONStatus(w, http.StatusInternalServerError, map[string]string{"error": cerr.Error()})
		return
	}
	forgetPendingLogin(state)
	writeJSONStatus(w, http.StatusOK, map[string]any{"ok": true, "created": true, "id": id, "name": acct.Nickname})
}

// checkinResult 是厂商无关的签到结果（供管理接口展示）。
type checkinResult struct {
	AlreadyCheckedIn bool
	Msg              string
}

// dailyCheckinFor 按账号的 vendor 分派每日签到（CodeBuddy）。
func (h *Handler) dailyCheckinFor(ctx context.Context, a *store.VendorAccount) (*checkinResult, error) {
	cbPool, ok := h.codebuddyPoolFor(a.Vendor)
	if !ok {
		return nil, fmt.Errorf("%s", notCodeBuddyErr("每日签到"))
	}
	res, err := cbPool.Client().DailyCheckin(ctx, codebuddyAccount(a))
	if err != nil {
		return nil, err
	}
	return &checkinResult{AlreadyCheckedIn: res.AlreadyCheckedIn, Msg: res.Msg}, nil
}

// checkinStatus 是厂商无关的签到状态（供管理接口展示）。
type checkinStatus struct {
	TodayCheckedIn bool
	Active         bool
}

// checkinStatusFor 按账号的 vendor 分派签到状态查询（CodeBuddy）。
func (h *Handler) checkinStatusFor(ctx context.Context, a *store.VendorAccount) (*checkinStatus, error) {
	cbPool, ok := h.codebuddyPoolFor(a.Vendor)
	if !ok {
		return nil, fmt.Errorf("%s", notCodeBuddyErr("签到状态查询"))
	}
	s, err := cbPool.Client().CheckinStatus(ctx, codebuddyAccount(a))
	if err != nil {
		return nil, err
	}
	return &checkinStatus{TodayCheckedIn: s.TodayCheckedIn, Active: s.Active}, nil
}

// codebuddyAccount 把存储层账号转成 provider 层的账号视图。
func codebuddyAccount(a *store.VendorAccount) *codebuddy.Account {
	if a == nil {
		return nil
	}
	return &codebuddy.Account{
		AccessToken:      a.AccessToken,
		RefreshToken:     a.RefreshToken,
		Domain:           a.Domain,
		ExpiresAt:        a.ExpiresAt,
		RefreshExpiresAt: a.RefreshExpiresAt,
		LastRefreshAt:    a.LastRefreshAt,
		UID:              a.UID,
		Nickname:         a.Nickname,
		EnterpriseID:     a.EnterpriseID,
	}
}

// checkinLocation 返回签到口径的时区（默认 Asia/Shanghai，解析失败退回 UTC）。
//
// 必须与 Scheduler 用的时区一致，否则「今日已签」在两边判断不同，
// 会出现界面显示未签而调度器认为已签（或反之）的矛盾。
func checkinLocation() *time.Location {
	loc, err := time.LoadLocation(codebuddy.DefaultTimeZone)
	if err != nil || loc == nil {
		return time.UTC
	}
	return loc
}

// firstNonEmpty 返回第一个非空（去除首尾空白后）字符串。
func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// writeJSONStatus 带状态码的 JSON 响应（writeJSON 固定 200，管理接口需要 4xx/5xx）。
func writeJSONStatus(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// observeDailyActive 立即观测一次国际版 Daily Active 奖励到账情况（只读）。
//
// 手动入口的意义：自动观测每天只在 10 点后跑一次，想验证「今天到底有没有
// 拿到奖励」时不必等；同时也便于排查结算延迟。
func (h *Handler) observeDailyActive(w http.ResponseWriter, r *http.Request, id int64) {
	st := h.store
	if st == nil {
		writeJSONStatus(w, http.StatusServiceUnavailable, map[string]string{"error": "store 不可用"})
		return
	}
	a, err := st.GetVendorAccount(id)
	if err != nil {
		writeJSONStatus(w, http.StatusNotFound, map[string]string{"error": "账号不存在"})
		return
	}
	if !codebuddy.IsInternational(a) {
		writeJSONStatus(w, http.StatusBadRequest, map[string]any{
			"ok": false, "error": "Daily Active 只适用于国际版账号（国内版走每日签到）",
		})
		return
	}
	cbPool, ok := h.codebuddyPoolFor(a.Vendor)
	if !ok {
		writeJSONStatus(w, http.StatusServiceUnavailable, map[string]string{"error": "账号池未初始化"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	// 令牌临近过期先刷新，否则观测会因 401 失败
	if err := cbPool.EnsureValidToken(ctx, a); err != nil {
		writeJSONStatus(w, http.StatusBadGateway, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	loc := checkinLocation()
	obs := codebuddy.NewDailyActiveObserver(cbPool.Client(), st, loc, nil)
	res, err := obs.ObserveAccount(ctx, a, time.Now())
	if err != nil {
		writeJSONStatus(w, http.StatusBadGateway, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSONStatus(w, http.StatusOK, map[string]any{
		"ok": true, "day": res.DateKey,
		"new_bonus_count": res.BonusCount, "new_bonus_credits": res.BonusCredits,
		"gateway_calls": res.Calls, "checked_at": res.CheckedAt,
	})
}
