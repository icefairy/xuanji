package qoder

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/icefairy/xuanji/internal/provider"
	"github.com/icefairy/xuanji/internal/provider/vendor"
	"github.com/icefairy/xuanji/internal/store"
)

// 本文件实现 Qoder 账号池：多账号轮询 + 凭证自持 + 令牌刷新。
//
// 设计要点：**账号凭据完全由璇玑自己保管**（DB 的 vendor_accounts 表），
// 不依赖机器上是否装了 qodercli、也不读 ~/.qoder/.auth。
//   - access_token / refresh_token 存在账号表原有列
//   - 厂商专属信息（machine_id / 组织 / 数据策略 / 自产签名字段）存在 credential_json
//   - 运行时签名字段（encrypt_user_info / key）由 qoder.RuntimeFields 本地生成，
//     无需内嵌认证 WASM（2026-09-18 实测上游接受自产字段）
//
// 因此 Qoder 与 CodeBuddy/Cline 一样是可自由增删的多账号池：
// 用设备码登录添加账号，池内按游标轮询 + 冷却换号。

// errNoMoreAccounts 表示「本次请求已尝试过账号池里的全部账号」。
//
// 与「没有账号」「账号都在冷却」区分开：前者是本请求的终态（不该继续重试），
// 后两者是配置或临时状态。调用方据此立即返回，避免空转换号把上游误判为故障。
var errNoMoreAccounts = errors.New("qoder 账号池已无未尝试的账号")

// 池参数。
const (
	// DefaultCooldown 是账号出问题后的兜底冷却时长。
	DefaultCooldown = 10 * time.Minute
	// AuthErrorCooldown 是认证类错误（401/403）的冷却时长：需要重新登录或刷新失败，
	// 冷却久一些避免整池被无效请求刷穿。
	AuthErrorCooldown = 30 * time.Minute
	// DefaultMaxAccountAttempts 是单次请求最多尝试的账号数。
	DefaultMaxAccountAttempts = 3
	// runtimeFieldsTTL 是自产签名字段的缓存时长。
	//
	// 上游把这两个字段当作「会话级」凭据，但没有公开的有效期。实测同一套字段
	// 长时间可用，因此按小时级轮换（兼顾新鲜度与 RSA 计算开销）。
	runtimeFieldsTTL = 6 * time.Hour
)

// storedCredential 是持久化在 vendor_accounts.credential_json 里的厂商专属信息。
//
// 这些字段无法塞进 access_token/refresh_token/domain 等通用列：
// 它们是 Qoder 特有的身份与签名材料。
type storedCredential struct {
	// MachineID 本账号的机器标识（本地生成，服务端不校验；每账号独立）。
	MachineID string `json:"machine_id"`
	// OrganizationID / OrganizationTags 账号所属组织（参与签名，来自 userinfo）。
	OrganizationID   string   `json:"organization_id,omitempty"`
	OrganizationTags []string `json:"organization_tags,omitempty"`
	// DataPolicyAgreed 是否同意数据策略（决定 Cosy-Data-Policy 头）。
	DataPolicyAgreed bool `json:"data_policy_agreed"`
	// 以下为自产运行时签名字段缓存（见 runtime.go）。
	EncryptUserInfo string `json:"encrypt_user_info,omitempty"`
	Key             string `json:"key,omitempty"`
	// RuntimeFieldsAt 是上述字段的生成时间（决定是否重新生成）。
	RuntimeFieldsAt int64 `json:"runtime_fields_at,omitempty"`
}

// Pool 管理 Qoder 账号池。
type Pool struct {
	store  *store.Store
	client *Client
	vendor string
	log    *slog.Logger

	mu        sync.Mutex
	cooldowns map[int64]time.Time
	// picker 加权轮询选号器（按账号 weight 决定优先用哪个）
	picker *provider.WeightedPicker
	// cached 缓存每个账号当前生效的运行时签名字段（避免每次转发都算 RSA）。
	cached map[int64]*runtimeEntry

	now func() time.Time
}

// runtimeEntry 是一个账号当前生效的签名材料。
type runtimeEntry struct {
	Fields  *RuntimeFields
	Machine string
	At      time.Time
}

// 编译期断言：*Pool 满足共享契约。
var _ vendor.Pool = (*Pool)(nil)

// NewPool 创建账号池。
func NewPool(st *store.Store, client *Client, vendorName string, log *slog.Logger) *Pool {
	if log == nil {
		log = slog.Default()
	}
	if vendorName == "" {
		vendorName = "qoder"
	}
	return &Pool{
		store:     st,
		client:    client,
		vendor:    vendorName,
		log:       log,
		cooldowns: map[int64]time.Time{},
		picker:    provider.NewWeightedPicker(),
		cached:    map[int64]*runtimeEntry{},
	}
}

// SetClock 注入时钟（测试用）。
func (p *Pool) SetClock(now func() time.Time) { p.now = now }

// SetEndpoint 更新推理端点（配置热重载时用）。
func (p *Pool) SetEndpoint(endpoint string) {
	if p.client == nil {
		return
	}
	p.client.Endpoint = strings.TrimRight(endpoint, "/")
}

// Client 返回底层 HTTP 客户端（管理接口用）。
func (p *Pool) Client() *Client { return p.client }

func (p *Pool) nowFunc() time.Time {
	if p.now != nil {
		return p.now()
	}
	return time.Now()
}

// Vendor 返回厂商标识。
func (p *Pool) Vendor() string { return p.vendor }

// ---------------------------------------------------------------------------
// 凭证
// ---------------------------------------------------------------------------

// decodeStoredCredential 解析账号的厂商专属信息（容错：空/非法时返回零值）。
func decodeStoredCredential(a *store.VendorAccount) storedCredential {
	var sc storedCredential
	if a == nil || strings.TrimSpace(a.CredentialJSON) == "" {
		return sc
	}
	// 兼容早期格式：{"credential":{...},"machine_id":"..."}（从 qodercli 导入的快照）。
	var probe struct {
		Credential json.RawMessage `json:"credential"`
		MachineID  string          `json:"machine_id"`
	}
	if err := json.Unmarshal([]byte(a.CredentialJSON), &probe); err == nil && len(probe.Credential) > 0 {
		sc.MachineID = probe.MachineID
		return sc
	}
	_ = json.Unmarshal([]byte(a.CredentialJSON), &sc)
	return sc
}

// encodeStoredCredential 序列化厂商专属信息。
func encodeStoredCredential(sc storedCredential) (string, error) {
	b, err := json.Marshal(sc)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// signingMaterial 返回账号当前可用的签名材料（自产，带缓存）。
//
// 缓存失效时重新生成；machine_id 沿用账号上已存的（缺失则新生成并回写 DB），
// 保证同一账号的机器身份稳定。
func (p *Pool) signingMaterial(a *store.VendorAccount) (*RuntimeFields, string, error) {
	if a == nil {
		return nil, "", fmt.Errorf("账号为空")
	}
	now := p.nowFunc()

	p.mu.Lock()
	if e, ok := p.cached[a.ID]; ok && now.Sub(e.At) < runtimeFieldsTTL {
		p.mu.Unlock()
		return e.Fields, e.Machine, nil
	}
	p.mu.Unlock()

	sc := decodeStoredCredential(a)
	machine := strings.TrimSpace(sc.MachineID)
	if machine == "" {
		machine = newUUID() // 服务端不校验机器身份，本地生成即可
	}
	fields, err := GenerateRuntimeFields(a.UID, sc.OrganizationID, sc.OrganizationTags, sc.DataPolicyAgreed)
	if err != nil {
		return nil, "", err
	}

	sc.MachineID = machine
	sc.EncryptUserInfo = fields.EncryptUserInfo
	sc.Key = fields.Key
	sc.RuntimeFieldsAt = now.Unix()
	p.persistCredential(a, sc) // best-effort 回写（失败不影响本次转发）

	p.mu.Lock()
	p.cached[a.ID] = &runtimeEntry{Fields: fields, Machine: machine, At: now}
	p.mu.Unlock()

	return fields, machine, nil
}

// persistCredential 把厂商专属信息写回 DB（best-effort，失败只记日志）。
func (p *Pool) persistCredential(a *store.VendorAccount, sc storedCredential) {
	if p.store == nil || a == nil {
		return
	}
	blob, err := encodeStoredCredential(sc)
	if err != nil {
		return
	}
	if blob == a.CredentialJSON {
		return
	}
	if err := p.store.UpdateVendorAccountCredential(a.ID, blob); err != nil {
		p.log.Warn("qoder 保存账号凭证失败", "account_id", a.ID, "error", err)
		return
	}
	a.CredentialJSON = blob
}

// credentialFor 组装一次转发所需的上游凭证。
//
// 全部来自 DB + 本地生成，**不读任何外部文件**。
func (p *Pool) credentialFor(a *store.VendorAccount) (*Credential, string, error) {
	if a == nil {
		return nil, "", fmt.Errorf("账号为空")
	}
	if strings.TrimSpace(a.UID) == "" {
		return nil, "", fmt.Errorf("账号 %d 缺少 uid，请重新添加", a.ID)
	}
	fields, machine, err := p.signingMaterial(a)
	if err != nil {
		return nil, "", err
	}
	sc := decodeStoredCredential(a)
	return &Credential{
		UID:              a.UID,
		Name:             a.Name,
		Email:            a.Email,
		AccessToken:      a.AccessToken,
		RefreshToken:     a.RefreshToken,
		ExpireTime:       a.ExpiresAt / 1000,
		EncryptUserInfo:  fields.EncryptUserInfo,
		Key:              fields.Key,
		DataPolicyAgreed: sc.DataPolicyAgreed,
		OrganizationID:   sc.OrganizationID,
		OrganizationTags: sc.OrganizationTags,
	}, machine, nil
}

// ---------------------------------------------------------------------------
// 冷却
// ---------------------------------------------------------------------------

func (p *Pool) markCooldownFor(id int64, d time.Duration) {
	if id <= 0 {
		return
	}
	if d <= 0 {
		d = DefaultCooldown
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	until := p.nowFunc().Add(d)
	if cur, ok := p.cooldowns[id]; !ok || until.After(cur) {
		p.cooldowns[id] = until
	}
}

// ClearCooldown 解除账号冷却（人工确认账号已恢复）。
func (p *Pool) ClearCooldown(id int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.cooldowns, id)
}

// IsCoolingDown 报告账号是否冷却中（已过期的冷却自动清除）。
func (p *Pool) IsCoolingDown(id int64) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	until, ok := p.cooldowns[id]
	if !ok {
		return false
	}
	if !p.nowFunc().Before(until) {
		delete(p.cooldowns, id)
		return false
	}
	return true
}

// CooldownUntil 返回账号冷却到期时间（未冷却为零值）。
func (p *Pool) CooldownUntil(id int64) time.Time {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.cooldowns[id]
}

// applyFailureCooldown 按上游状态码决定冷却时长。
//
// ⚠️ 必须把「付费墙」从认证错误里摘出来（2026-09-18 实测踩坑）：
// Qoder 对未订阅的模型返回 **403 + {"code":"112","pricingUrl":...}**，
// 语义是「这个模型要付费」，**账号本身完全正常**。若按 403 一律冷却账号，
// 请求一个付费模型就会把整池冷却 30 分钟，之后连免费模型也调不动
// （表现为「明明没做错什么，突然所有模型都 all upstreams failed」）。
//
// 因此分三类：
//   - 付费墙 → 不冷却账号（换号也还是要付费，冷却纯属自伤）
//   - 401 → 令牌失效（刷新或重登），长冷却
//   - 429/5xx → 短冷却
//   - 其余 4xx → 请求本身的问题，不冷却
func (p *Pool) applyFailureCooldown(id int64, status int, body string) {
	switch {
	case isPaymentWall(status, body):
		p.log.Info("qoder 模型需要付费套餐，账号本身正常，不冷却",
			"account_id", id, "status", status, "body", truncate(body, 120))
		return
	case status == http.StatusUnauthorized:
		p.markCooldownFor(id, AuthErrorCooldown)
	case status == http.StatusTooManyRequests || status >= 500:
		p.markCooldownFor(id, DefaultCooldown)
	}
	p.log.Warn("qoder 上游请求失败", "account_id", id, "status", status, "body", truncate(body, 200))
}

// isPaymentWall 判断响应是否表示「该模型需要付费套餐」。
//
// 上游用 403 + code 112 + pricingUrl 表达，不是账号问题。
func isPaymentWall(status int, body string) bool {
	if status != http.StatusForbidden && status != http.StatusPaymentRequired {
		return false
	}
	b := strings.ToLower(body)
	return strings.Contains(b, "pricingurl") || strings.Contains(b, `"code":"112"`) ||
		strings.Contains(b, `"code":112`)
}

func (p *Pool) markAccountUsed(id int64) {
	if p.store == nil || id <= 0 {
		return
	}
	if err := p.store.MarkVendorAccountUsed(id, p.nowFunc().UnixMilli(), vendor.DayKey(p.nowFunc())); err != nil {
		p.log.Warn("qoder 更新账号使用记录失败", "account_id", id, "error", err)
	}
}

// ---------------------------------------------------------------------------
// 选号
// ---------------------------------------------------------------------------

// PickAccount 选出一个可用账号：跳过禁用/无令牌/冷却中的，其余按游标轮询。
// exclude 为本请求已尝试过的账号 id。
func (p *Pool) PickAccount(exclude map[int64]bool) (*store.VendorAccount, error) {
	if p.store == nil {
		return nil, fmt.Errorf("qoder 账号池缺少存储层")
	}
	accounts, err := p.store.ListVendorAccounts(p.vendor)
	if err != nil {
		return nil, fmt.Errorf("读取账号池失败: %w", err)
	}
	var avail []*store.VendorAccount
	for _, a := range accounts {
		if a == nil || !a.Enabled || strings.TrimSpace(a.AccessToken) == "" {
			continue
		}
		if exclude != nil && exclude[a.ID] {
			continue
		}
		if p.IsCoolingDown(a.ID) {
			continue
		}
		avail = append(avail, a)
	}
	if len(avail) == 0 {
		// 区分三种情况，提示要准确（否则排查时会看到互相矛盾的线索）：
		//   1. 一个账号都没配
		//   2. 有账号但被本请求的 tried 全排除了（单账号池的必然结果，**不是故障**）
		//   3. 有账号但都在冷却
		if len(accounts) == 0 {
			return nil, fmt.Errorf("没有可用的 qoder 账号：请在管理界面用「添加账号」完成一次设备码登录: %w", vendor.ErrNoAccounts)
		}
		if exclude != nil && len(exclude) > 0 {
			// 本次请求已尝试过全部账号。返回哨兵错误让调用方停止换号，
			// 而不是继续空转（历史上这里会连打 4 次、每次都被误判为上游故障）。
			return nil, fmt.Errorf("%w: %w", errNoMoreAccounts, vendor.ErrNoAccounts)
		}
		return nil, fmt.Errorf("qoder 账号全部不可用（冷却中或未启用）: %w", vendor.ErrNoAccounts)
	}

	// 加权轮询：按账号 weight 分配，权重越高越常被选中；同权重即均匀轮询。
	idx := p.picker.Pick(avail)
	if idx < 0 {
		return nil, fmt.Errorf("qoder 账号全部不可用（冷却中或未启用）: %w", vendor.ErrNoAccounts)
	}
	return avail[idx], nil
}

// ---------------------------------------------------------------------------
// 令牌保鲜
// ---------------------------------------------------------------------------

// EnsureValidToken 确保账号访问令牌可用：临近/已过期则用 refresh token 刷新并写回 DB。
func (p *Pool) EnsureValidToken(ctx context.Context, a *store.VendorAccount) error {
	if a == nil {
		return fmt.Errorf("账号为空")
	}
	if !a.NeedRefresh(p.nowFunc().UnixMilli()) {
		return nil
	}
	if strings.TrimSpace(a.RefreshToken) == "" {
		return fmt.Errorf("账号 %d 缺少 refresh token，无法刷新（请重新添加账号）", a.ID)
	}

	res, err := p.client.RefreshToken(ctx, a.RefreshToken)
	if err != nil {
		// 旧令牌尚未真正过期 → 继续用它，一次刷新抖动不该阻断请求。
		if a.ExpiresAt > p.nowFunc().UnixMilli() {
			p.log.Warn("qoder 刷新令牌失败，暂用旧令牌继续", "account_id", a.ID, "error", err)
			return nil
		}
		p.markCooldownFor(a.ID, AuthErrorCooldown)
		return fmt.Errorf("刷新令牌失败: %w", err)
	}

	expiresAt := res.ExpireTime * 1000
	if expiresAt > 0 {
		expiresAt -= refreshAheadSeconds * 1000 // 提前视为过期，避免边界失效
	}
	refreshExp := res.RefreshTokenExpireTime * 1000

	refresh := res.RefreshToken
	if refresh == "" {
		refresh = a.RefreshToken
	}
	if uerr := p.store.UpdateVendorAccountToken(a.ID, res.AccessToken, refresh, expiresAt, refreshExp, p.nowFunc().UnixMilli()); uerr != nil {
		p.log.Warn("qoder 保存刷新后的令牌失败", "account_id", a.ID, "error", uerr)
	}
	a.AccessToken = res.AccessToken
	a.RefreshToken = refresh
	if expiresAt > 0 {
		a.ExpiresAt = expiresAt
	}
	p.log.Info("qoder 令牌已刷新", "account_id", a.ID, "account", accountLabel(a))
	return nil
}

// RefreshCredits 查询并缓存账号额度。
//
// 注意：Qoder 个人免费号的 userQuota 常为 0 且 isQuotaExceeded=true，但免费模型
// （billable=false）照常可用，因此这里**只回填展示用数据，不参与选号过滤**。
func (p *Pool) RefreshCredits(ctx context.Context, a *store.VendorAccount) (*vendor.Credits, error) {
	if a == nil {
		return nil, fmt.Errorf("账号为空")
	}
	info, err := p.client.FetchUsage(ctx, a.AccessToken)
	if err != nil {
		return nil, err
	}
	q := info.QoderUsage.UserQuota
	out := &vendor.Credits{UsageLeft: q.Remaining, UsageTotal: q.Total, UsageUsed: q.Used}
	if p.store != nil {
		if err := p.store.SetVendorCredit(a.ID, q.Remaining, q.Total, q.Used, p.nowFunc().UnixMilli(), "[]"); err != nil {
			p.log.Warn("qoder 保存额度缓存失败", "account_id", a.ID, "error", err)
		}
	}
	return out, nil
}

// AddAccount 用设备授权结果新建（或更新）一个账号。
//
// 幂等：按 uid 去重，重复添加同一账号即更新其登录态。
// 全部字段落 DB，之后转发不再需要任何外部文件。
func (p *Pool) AddAccount(ctx context.Context, res *DeviceLoginResult, name string) (*store.VendorAccount, bool, error) {
	if p.store == nil {
		return nil, false, fmt.Errorf("qoder 账号池缺少存储层")
	}
	if res == nil || strings.TrimSpace(res.UID) == "" {
		return nil, false, fmt.Errorf("设备授权结果缺少 uid")
	}

	sc := storedCredential{
		MachineID:        newUUID(), // 每账号独立机器身份（服务端不校验）
		OrganizationID:   res.OrganizationID,
		OrganizationTags: res.OrganizationTags,
		DataPolicyAgreed: true,
	}
	blob, err := encodeStoredCredential(sc)
	if err != nil {
		return nil, false, err
	}

	existing, err := p.store.FindVendorAccount(p.vendor, res.UID)
	if err != nil {
		return nil, false, err
	}

	displayName := firstNonEmpty(name, res.Name, res.Email, res.UID)
	acct := &store.VendorAccount{
		Vendor:           p.vendor,
		Name:             displayName,
		UID:              res.UID,
		Nickname:         res.Name,
		Email:            res.Email,
		AccessToken:      res.AccessToken,
		RefreshToken:     res.RefreshToken,
		CredentialJSON:   blob,
		ExpiresAt:        res.ExpireTime * 1000,
		RefreshExpiresAt: res.RefreshTokenExpireTime * 1000,
		Source:           "oauth",
		Enabled:          true,
		// Qoder 没有每日签到概念，置 false 以免被签到调度器误扫。
		AutoCheckin: false,
		Note:        "设备码登录添加",
	}
	if existing != nil {
		acct.ID = existing.ID
		// 保留用户可能改过的显示名与备注。
		if strings.TrimSpace(existing.Name) != "" && existing.Name != existing.UID {
			acct.Name = existing.Name
		}
		acct.Note = firstNonEmpty(existing.Note, acct.Note)
		if err := p.store.UpdateVendorAccount(acct); err != nil {
			return nil, false, err
		}
		// 登录态变了，丢弃旧签名缓存。
		p.mu.Lock()
		delete(p.cached, acct.ID)
		p.mu.Unlock()
		p.ClearCooldown(acct.ID)
		return acct, true, nil
	}

	id, err := p.store.CreateVendorAccount(acct)
	if err != nil {
		return nil, false, err
	}
	acct.ID = id
	return acct, false, nil
}

// accountLabel 返回账号展示名（日志/排查用）。
func accountLabel(a *store.VendorAccount) string {
	if a == nil {
		return ""
	}
	if a.Name != "" {
		return a.Name
	}
	if a.Email != "" {
		return a.Email
	}
	return a.UID
}
