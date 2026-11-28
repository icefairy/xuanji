package store

import (
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
)

// 本文件提供「厂商账号」（vendor account）的数据层。
//
// 背景：某些上游不是一个 key 就能用的——典型是腾讯 CodeBuddy，需要 OAuth 登录态
// （accessToken + refreshToken），并且要靠每日签到领免费积分。这类账号需要：
// 登录态持久化、到期自动刷新、每日随机签到、积分感知选号（余额耗尽跳过）。
//
// 设计取舍：不把这些字段塞进 upstreams 表。upstreams 描述的是「一个端点 + 一个 key」
// 的无状态路由单元，而厂商账号是有生命周期的实体（可能多个账号共用一个端点）。
// 因此单独建 vendor_accounts 表，上游通过 vendor_accounts.vendor 字段关联。
//
// 存储布局：
//   - vendor_accounts       账号主表（登录态 + 签到/积分状态）
//   - vendor_account_credit 积分缓存（池模式选号据 usage_left<=0 跳过耗尽账号）
//
// 与 CodeBuddy-API-Proxy（Node 版）的对应关系见各字段注释，便于迁移校对。

// VendorAccount 是 vendor_accounts 表的行映射。
type VendorAccount struct {
	ID int64 `json:"id"`
	// Vendor 厂商标识（如 "codebuddy"），一个上游可关联多个账号。
	Vendor string `json:"vendor"`
	// Name 账号显示名（用户可改，如 "绿树"）；空则前端回退显示 UID/Nickname。
	Name string `json:"name"`
	// UID 厂商侧用户 ID（转发时作为 X-User-Id 头）。
	UID string `json:"uid"`
	// Nickname 厂商侧昵称（CodeBuddy 的 account.nickname）。
	Nickname string `json:"nickname"`
	// Email 账号邮箱（部分厂商返回，便于人眼识别）。
	Email string `json:"email"`
	// AccessToken 访问令牌（敏感，禁止出现在日志/API 响应中）。
	AccessToken string `json:"-"`
	// RefreshToken 刷新令牌（敏感，禁止出现在日志/API 响应中）。
	RefreshToken string `json:"-"`
	// CredentialJSON 厂商专属凭证材料（敏感，禁止出现在日志/API 响应中），
	// 存放单一 access_token/refresh_token 覆盖不到的字段。
	// 首个使用者是 Qoder：其运行时签名字段 encrypt_user_info / key 与 access_token
	// 是不同的东西且缺一不可，塞进任何现成列都是语义错配，故单开一列。
	// 其它厂商留空（默认值 ''），既有的导入/转发路径完全不受影响。
	CredentialJSON string `json:"-"`
	// Domain 认证域（转发时作为 X-Domain 头，如 copilot.tencent.com）。
	Domain string `json:"domain"`
	// ExpiresAt 访问令牌过期时间（Unix 毫秒）。
	ExpiresAt int64 `json:"expires_at"`
	// RefreshExpiresAt 刷新令牌过期时间（Unix 毫秒）。
	RefreshExpiresAt int64 `json:"refresh_expires_at"`
	// LastRefreshAt 最近一次成功刷新时间（Unix 毫秒）。
	LastRefreshAt int64 `json:"last_refresh_at"`
	// EnterpriseID 企业 ID（企业版账号转发时作为 X-Enterprise-Id / X-Tenant-Id）。
	EnterpriseID string `json:"enterprise_id"`
	// Source 账号来源：import（从旧服务导入）/ oauth（网页登录）/ manual（手工 refresh_token）。
	Source string `json:"source"`
	// Enabled 是否启用（0 时选号跳过）。
	Enabled bool `json:"enabled"`
	// AutoCheckin 是否参与每日自动签到。
	AutoCheckin bool `json:"auto_checkin"`
	// LastCheckinDate 最近一次签到成功的自然日（签到时区的 YYYY-MM-DD）。
	LastCheckinDate string `json:"last_checkin_date"`
	// NextCheckinAt 下次计划签到时间（Unix 毫秒），0 = 尚未安排。
	NextCheckinAt int64 `json:"next_checkin_at"`
	// LastUsedAt 最近一次被选为转发账号的时间（Unix 毫秒）。
	LastUsedAt int64 `json:"last_used_at"`
	// UseCount 累计被选次数。
	UseCount int64 `json:"use_count"`
	// Note 备注。
	Note string `json:"note"`
	// Weight 选号权重。越大越优先被选中；0 与负数一律按 1 处理（默认等权）。
	//
	// 语义是**加权轮询**：权重 3 的账号在一个调度周期里被选 3 次，权重 1 的被选 1 次，
	// 比例严格保持。不是「永远只用权重最高的那个」——那样其余账号会彻底闲置，
	// 厂商侧还可能因为单账号高频调用触发风控。想让某账号成为主力，把权重调高即可。
	Weight int `json:"weight"`
	// CreatedAt / UpdatedAt 记录时间（RFC3339 文本）。
	CreatedAt string `json:"created_at"`
	UpdatedAt string `json:"updated_at"`

	// Credit 积分缓存（来自 vendor_account_credit，非本表列）。
	// UsageLeft = 剩余积分，UsageTotal = 总量；-1 表示「未知」（尚未查询过）。
	// 判定耗尽要求 usage_total > 0 且 usage_left <= 0：只有「查得到总量」才敢跳过，
	// 从未查询过或总量为 0（空资源包，实测可用）的账号照常参与轮询。
	UsageLeft  int64 `json:"usage_left"`
	UsageTotal int64 `json:"usage_total"`
}

// 积分未知的哨兵值（从未查询过）。
const VendorCreditUnknown int64 = -1

// 权重上下限。上限 100 是为了防止一次手滑输入 99999 把整池的调度比例拉爆；
// 下限 1 表示「至少和其他人一样被轮到一次」——权重 0 会让账号永不被选中，
// 想彻底停用应该用 enabled=false，而不是权重 0（两者语义不同，前者是「关机」，
// 后者是「仍在池里但永远轮不到」，混用会让人排查半天）。
const (
	WeightMin = 1
	WeightMax = 100
)

// NormalizeWeight 把任意权重夹到合法区间。0/负数视为默认 1（兼容老数据与未设置）。
func NormalizeWeight(w int) int {
	if w < WeightMin {
		return WeightMin
	}
	if w > WeightMax {
		return WeightMax
	}
	return w
}

// IsCreditExhausted 判断账号积分是否已耗尽（应跳过选号）。
// 仅在「总量已知且 > 0」且「剩余 <= 0」时判定为耗尽——避免把「未知」当成耗尽。
func (a *VendorAccount) IsCreditExhausted() bool {
	if a == nil {
		return false
	}
	if a.UsageLeft == VendorCreditUnknown || a.UsageTotal <= 0 {
		return false
	}
	return a.UsageLeft <= 0
}

// tokenRefreshAhead 是提前刷新窗口：过期前多久算「即将过期」。
// 取 24 小时：这类令牌有效期通常是 7~30 天，提前 1 天刷新可避免
// 「长时间无请求 → 令牌静默过期 → 下一个请求才发现要刷」的空窗。
const tokenRefreshAhead = 24 * time.Hour

// tokenRefreshAheadShort 是短寿命令牌的窗口（寿命本身不足 24h，如 1 小时级令牌）。
// 这类令牌若也套用 24h 窗口，判定会永远为真，退化成「每个请求都刷新」的刷新风暴，
// 故退回原来的 60s。不按厂商硬编码：寿命由数据推断，换厂商也不会踩这个坑。
const tokenRefreshAheadShort = 60 * time.Second

// NeedRefresh 判断访问令牌是否即将过期或已过期（now 为 Unix 毫秒）。
// 无 expiresAt 时视为需要刷新（与 Node 版 isExpiringAuth 语义一致）。
// 窗口按令牌寿命自适应：长寿命令牌用 24h 提前量，短寿命令牌退回 60s（见常量注释）。
func (a *VendorAccount) NeedRefresh(now int64) bool {
	if a == nil || a.ExpiresAt <= 0 {
		return true
	}
	ahead := tokenRefreshAhead
	if a.usesShortLivedToken() {
		ahead = tokenRefreshAheadShort
	}
	return a.ExpiresAt-now < ahead.Milliseconds()
}

// usesShortLivedToken 判断该账号的 access token 寿命是否短于 24h（不能用 24h 窗口）。
// 寿命 = 上次刷新时刻到过期的跨度；LastRefreshAt 缺失时无法推断，按长寿命处理。
// 比较用毫秒（不用 Duration 相乘，避免远未来时间戳溢出）。
func (a *VendorAccount) usesShortLivedToken() bool {
	if a.LastRefreshAt <= 0 {
		return false
	}
	return a.ExpiresAt-a.LastRefreshAt < tokenRefreshAhead.Milliseconds()
}

// initVendorAccountSchema 建表。在 Store.init() 里调用。
func initVendorAccountSchema(db *sql.DB) error {
	if _, err := db.Exec(`
	CREATE TABLE IF NOT EXISTS vendor_accounts (
		id                 INTEGER PRIMARY KEY AUTOINCREMENT,
		vendor             TEXT    NOT NULL,                             -- 厂商标识，如 codebuddy
		name               TEXT    NOT NULL DEFAULT '',                  -- 显示名（可改）
		uid                TEXT    NOT NULL DEFAULT '',                  -- 厂商侧用户 ID
		nickname           TEXT    NOT NULL DEFAULT '',
		email              TEXT    NOT NULL DEFAULT '',
		access_token       TEXT    NOT NULL DEFAULT '',                  -- 敏感，勿入日志
		refresh_token      TEXT    NOT NULL DEFAULT '',                  -- 敏感，勿入日志
		domain             TEXT    NOT NULL DEFAULT '',
		expires_at         INTEGER NOT NULL DEFAULT 0,                   -- Unix 毫秒
		refresh_expires_at INTEGER NOT NULL DEFAULT 0,
		last_refresh_at    INTEGER NOT NULL DEFAULT 0,
		enterprise_id      TEXT    NOT NULL DEFAULT '',
		source             TEXT    NOT NULL DEFAULT 'manual',            -- import/oauth/manual
		enabled            INTEGER NOT NULL DEFAULT 1,
		auto_checkin       INTEGER NOT NULL DEFAULT 1,
		last_checkin_date  TEXT    NOT NULL DEFAULT '',                  -- 签到时区 YYYY-MM-DD
		next_checkin_at    INTEGER NOT NULL DEFAULT 0,                   -- Unix 毫秒，0=未安排
		last_used_at       INTEGER NOT NULL DEFAULT 0,
		use_count          INTEGER NOT NULL DEFAULT 0,
		note               TEXT    NOT NULL DEFAULT '',
		weight             INTEGER NOT NULL DEFAULT 1,                   -- 选号权重，越大越优先
		created_at         TEXT    NOT NULL DEFAULT (datetime('now')),
		updated_at         TEXT    NOT NULL DEFAULT (datetime('now'))
	);
	CREATE INDEX IF NOT EXISTS idx_vendor_accounts_vendor ON vendor_accounts(vendor);

	CREATE TABLE IF NOT EXISTS vendor_account_credit (
		account_id  INTEGER PRIMARY KEY,                                 -- vendor_accounts.id
		usage_left  INTEGER NOT NULL DEFAULT -1,                         -- 剩余积分，-1=未知
		usage_total INTEGER NOT NULL DEFAULT 0,                          -- 总量，0=未知/空包
		usage_used  INTEGER NOT NULL DEFAULT 0,
		checked_at  INTEGER NOT NULL DEFAULT 0,                          -- 最近查询时间（Unix 毫秒）
		detail      TEXT    NOT NULL DEFAULT '[]'                        -- 资源包明细 JSON
	);
	`); err != nil {
		return err
	}
	// 旧库补列：weight 是后加的（选号权重），CREATE TABLE IF NOT EXISTS 对已存在的表
	// 不会生效，必须显式 ALTER。默认 1 = 与升级前行为完全一致（等权轮询）。
	ensureColumn(db, "vendor_accounts", "weight", "weight INTEGER NOT NULL DEFAULT 1")
	// 积分每日快照：用于算「今日消耗」（与 Node 版 credit_snapshots 表对应）。
	// 今日消耗 = 当前 usage_used - 当日 0 时快照的 usage_used。
	if _, err := db.Exec(`
	CREATE TABLE IF NOT EXISTS vendor_credit_snapshot (
		account_id  INTEGER NOT NULL,
		date_key    TEXT    NOT NULL,                                    -- 签到时区 YYYY-MM-DD
		usage_used  INTEGER NOT NULL DEFAULT 0,
		usage_left  INTEGER NOT NULL DEFAULT 0,
		usage_total INTEGER NOT NULL DEFAULT 0,
		created_at  TEXT    NOT NULL DEFAULT (datetime('now')),
		PRIMARY KEY (account_id, date_key)
	);
	`); err != nil {
		return err
	}
	// credential_json：厂商专属凭证材料（敏感，不出现在任何 API 响应里）。
	// 老库由 ensureColumn 补齐，默认 '' —— 对不使用该列的厂商（CodeBuddy/Cline）无影响。
	ensureColumn(db, "vendor_accounts", "credential_json", "credential_json TEXT NOT NULL DEFAULT ''")
	// vendor_use_daily：按日「被选中转发」次数。
	// 为什么需要它：use_count 是累计总数、没有日期；而积分缓存是按需刷新的
	// （定时刷新已移除），都回答不了「今天用了多少次」。本表在转发热路径上实时 +1。
	if _, err := db.Exec(`
	CREATE TABLE IF NOT EXISTS vendor_use_daily (
		account_id INTEGER NOT NULL,
		date_key   TEXT    NOT NULL,                                    -- 签到时区 YYYY-MM-DD
		calls      INTEGER NOT NULL DEFAULT 0,
		PRIMARY KEY (account_id, date_key)
	);
	`); err != nil {
		return err
	}
	// 历史数据归一：workbuddy 曾是独立厂商（独立账号池）。国内版 WorkBuddy 与国内版
	// CodeBuddy 是同一套账户/积分体系，国际版亦同；厂商池已于 2026-11-09 合并为
	// codebuddy（端点/指纹按账号 domain 自动选），这里把旧记录并入，避免出现
	// 「一个池里查不到 workbuddy 账号」的空池现象。
	//
	// 幂等：没有 workbuddy 记录时这条 UPDATE 影响 0 行。
	// 幂等性边界：只改 vendor 字段，不动令牌/domain；同一个 uid 在两个 vendor 下
	// 各有一条时可能出现两条同 uid 的 codebuddy 账号，属于历史残留（不影响使用，
	// 因为选号按 id 轮询），可在管理页手工删掉多余那条。
	if _, err := db.Exec(`UPDATE vendor_accounts SET vendor = 'codebuddy' WHERE vendor = 'workbuddy'`); err != nil {
		slog.Warn("vendor_accounts: workbuddy → codebuddy 归并失败（不影响启动）", "error", err)
	}
	// 认证域归一：国际版的 www.workbuddy.ai 与 www.codebuddy.ai 是同一套账号/积分体系
	// （2026-11-09 实测：同一 uin；签到/积分/对话接口两边都通；refresh_token 在两个
	// 端点都能换出新令牌）。留下两种写法只会让管理页看起来像两个平台，统一记成
	// codebuddy.ai。只动官方域名，自建反代/本地 mock 原样保留。
	//
	// 幂等：没有 workbuddy.ai 记录时影响 0 行。
	// 令牌无需重换：实测 workbuddy 签发的 token 直接请求 codebuddy.ai 返回 200。
	if _, err := db.Exec(`UPDATE vendor_accounts SET domain = 'www.codebuddy.ai'
		WHERE domain = 'www.workbuddy.ai' OR domain = 'workbuddy.ai'`); err != nil {
		slog.Warn("vendor_accounts: 认证域归一 codebuddy.ai 失败（不影响启动）", "error", err)
	}
	return nil
}

// ---------------------------------------------------------------------------
// 账号 CRUD
// ---------------------------------------------------------------------------

const vendorAccountCols = `id, vendor, name, uid, nickname, email, access_token, refresh_token,
	credential_json,
	domain, expires_at, refresh_expires_at, last_refresh_at, enterprise_id, source,
	enabled, auto_checkin, last_checkin_date, next_checkin_at, last_used_at, use_count,
	note, weight, created_at, updated_at`

func scanVendorAccount(row interface{ Scan(...any) error }) (*VendorAccount, error) {
	var a VendorAccount
	var enabled, autoCheckin int
	err := row.Scan(&a.ID, &a.Vendor, &a.Name, &a.UID, &a.Nickname, &a.Email,
		&a.AccessToken, &a.RefreshToken, &a.CredentialJSON, &a.Domain, &a.ExpiresAt, &a.RefreshExpiresAt,
		&a.LastRefreshAt, &a.EnterpriseID, &a.Source, &enabled, &autoCheckin,
		&a.LastCheckinDate, &a.NextCheckinAt, &a.LastUsedAt, &a.UseCount,
		&a.Note, &a.Weight, &a.CreatedAt, &a.UpdatedAt)
	if err != nil {
		return nil, err
	}
	a.Enabled = enabled != 0
	a.AutoCheckin = autoCheckin != 0
	a.UsageLeft = VendorCreditUnknown // 默认未知，由调用方按需填充
	return &a, nil
}

// ListVendorAccounts 返回指定厂商的全部账号（含积分缓存）。
// vendor 为空时返回所有厂商的账号。
func (s *Store) ListVendorAccounts(vendor string) ([]*VendorAccount, error) {
	q := `SELECT ` + vendorAccountCols + ` FROM vendor_accounts`
	var args []any
	if vendor != "" {
		q += ` WHERE vendor = ?`
		args = append(args, vendor)
	}
	q += ` ORDER BY id`
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []*VendorAccount
	for rows.Next() {
		a, err := scanVendorAccount(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// 填充积分缓存
	for _, a := range out {
		left, total, _, _, _, err := s.GetVendorCredit(a.ID)
		if err == nil && left != VendorCreditUnknown {
			a.UsageLeft = left
			a.UsageTotal = total
		}
	}
	return out, nil
}

// GetVendorAccount 按 id 取单个账号。
func (s *Store) GetVendorAccount(id int64) (*VendorAccount, error) {
	row := s.db.QueryRow(`SELECT `+vendorAccountCols+` FROM vendor_accounts WHERE id = ?`, id)
	a, err := scanVendorAccount(row)
	if err != nil {
		return nil, err
	}
	if left, total, _, _, _, cerr := s.GetVendorCredit(a.ID); cerr == nil && left != VendorCreditUnknown {
		a.UsageLeft = left
		a.UsageTotal = total
	}
	return a, nil
}

// FindVendorAccount 按 (vendor, uid) 查找账号，用于导入去重。
// 返回 (nil, nil) 表示不存在。
func (s *Store) FindVendorAccount(vendor, uid string) (*VendorAccount, error) {
	row := s.db.QueryRow(`SELECT `+vendorAccountCols+` FROM vendor_accounts WHERE vendor = ? AND uid = ?`, vendor, uid)
	a, err := scanVendorAccount(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return a, nil
}

// FindVendorAccountByRefreshToken 按 refresh token 查找账号（找不到返回 nil, nil）。
//
// 用途：某些厂商（如 Cline）不给我们暴露稳定的用户 ID，只能拿 refresh token
// 作为账号的业务主键做幂等导入/更新。
func (s *Store) FindVendorAccountByRefreshToken(vendor, refreshToken string) (*VendorAccount, error) {
	tok := strings.TrimSpace(refreshToken)
	if tok == "" {
		return nil, nil
	}
	row := s.db.QueryRow(`SELECT `+vendorAccountCols+` FROM vendor_accounts WHERE vendor = ? AND refresh_token = ?`, vendor, tok)
	a, err := scanVendorAccount(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return a, nil
}

// CreateVendorAccount 新增账号，返回自增 id。
func (s *Store) CreateVendorAccount(a *VendorAccount) (int64, error) {
	if a.Vendor == "" {
		return 0, fmt.Errorf("vendor 不能为空")
	}
	enabled, autoCheckin := boolToInt(a.Enabled), boolToInt(a.AutoCheckin)
	res, err := s.db.Exec(`INSERT INTO vendor_accounts
		(vendor, name, uid, nickname, email, access_token, refresh_token, credential_json, domain,
		 expires_at, refresh_expires_at, last_refresh_at, enterprise_id, source,
		 enabled, auto_checkin, last_checkin_date, next_checkin_at, last_used_at, use_count, note, weight)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		a.Vendor, a.Name, a.UID, a.Nickname, a.Email, a.AccessToken, a.RefreshToken, a.CredentialJSON, a.Domain,
		a.ExpiresAt, a.RefreshExpiresAt, a.LastRefreshAt, a.EnterpriseID, a.Source,
		enabled, autoCheckin, a.LastCheckinDate, a.NextCheckinAt, a.LastUsedAt, a.UseCount, a.Note,
		NormalizeWeight(a.Weight))
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// UpdateVendorAccount 全量更新账号的业务字段（不含 created_at）。
// 空 RefreshToken / CredentialJSON 不覆盖已有值（OAuth 续期时厂商可能不回新值）。
func (s *Store) UpdateVendorAccount(a *VendorAccount) error {
	q := `UPDATE vendor_accounts SET
		name=?, uid=?, nickname=?, email=?, access_token=?, domain=?,
		expires_at=?, refresh_expires_at=?, last_refresh_at=?, enterprise_id=?,
		source=?, enabled=?, auto_checkin=?, last_checkin_date=?, next_checkin_at=?,
		last_used_at=?, use_count=?, note=?, weight=?, updated_at=datetime('now')
		WHERE id=?`
	args := []any{a.Name, a.UID, a.Nickname, a.Email, a.AccessToken, a.Domain,
		a.ExpiresAt, a.RefreshExpiresAt, a.LastRefreshAt, a.EnterpriseID,
		a.Source, boolToInt(a.Enabled), boolToInt(a.AutoCheckin), a.LastCheckinDate,
		a.NextCheckinAt, a.LastUsedAt, a.UseCount, a.Note, NormalizeWeight(a.Weight), a.ID}
	if a.RefreshToken != "" {
		q = `UPDATE vendor_accounts SET
			name=?, uid=?, nickname=?, email=?, access_token=?, refresh_token=?, domain=?,
			expires_at=?, refresh_expires_at=?, last_refresh_at=?, enterprise_id=?,
			source=?, enabled=?, auto_checkin=?, last_checkin_date=?, next_checkin_at=?,
			last_used_at=?, use_count=?, note=?, weight=?, updated_at=datetime('now')
			WHERE id=?`
		args = []any{a.Name, a.UID, a.Nickname, a.Email, a.AccessToken, a.RefreshToken, a.Domain,
			a.ExpiresAt, a.RefreshExpiresAt, a.LastRefreshAt, a.EnterpriseID,
			a.Source, boolToInt(a.Enabled), boolToInt(a.AutoCheckin), a.LastCheckinDate,
			a.NextCheckinAt, a.LastUsedAt, a.UseCount, a.Note, NormalizeWeight(a.Weight), a.ID}
	}
	if a.CredentialJSON != "" {
		q = strings.Replace(q, "updated_at=datetime('now')", "credential_json=?, updated_at=datetime('now')", 1)
		// credential_json 占位符补在 note 之后、id 之前。
		args = append(args[:len(args)-1], append([]any{a.CredentialJSON}, args[len(args)-1])...)
	}
	_, err := s.db.Exec(q, args...)
	return err
}

// UpdateVendorAccountCredential 只更新厂商专属凭证材料（敏感字段的热路径）。
// 用于 Qoder 这类「重新读取本机登录态后刷新签名字段」的场景。
func (s *Store) UpdateVendorAccountCredential(id int64, credentialJSON string) error {
	_, err := s.db.Exec(`UPDATE vendor_accounts SET credential_json=?, updated_at=datetime('now') WHERE id=?`,
		credentialJSON, id)
	return err
}

// UpdateVendorAccountToken 只更新登录态相关字段（token 刷新的热路径，避免整行覆盖）。
func (s *Store) UpdateVendorAccountToken(id int64, accessToken, refreshToken string, expiresAt, refreshExpiresAt, lastRefreshAt int64) error {
	if refreshToken == "" {
		_, err := s.db.Exec(`UPDATE vendor_accounts SET access_token=?, expires_at=?,
			refresh_expires_at=?, last_refresh_at=?, updated_at=datetime('now') WHERE id=?`,
			accessToken, expiresAt, refreshExpiresAt, lastRefreshAt, id)
		return err
	}
	_, err := s.db.Exec(`UPDATE vendor_accounts SET access_token=?, refresh_token=?, expires_at=?,
		refresh_expires_at=?, last_refresh_at=?, updated_at=datetime('now') WHERE id=?`,
		accessToken, refreshToken, expiresAt, refreshExpiresAt, lastRefreshAt, id)
	return err
}

// UpdateVendorAccountCheckin 只更新签到状态字段（签到调度热路径）。
func (s *Store) UpdateVendorAccountCheckin(id int64, lastDate string, nextAt int64) error {
	_, err := s.db.Exec(`UPDATE vendor_accounts SET last_checkin_date=?, next_checkin_at=?,
		updated_at=datetime('now') WHERE id=?`, lastDate, nextAt, id)
	return err
}

// MarkVendorAccountUsed 记录账号被选中转发（选号热路径）。
//
// dateKey 非空时同时给当日用量计数 +1（vendor_use_daily）。
// 为什么要单独按日计数：use_count 是累计总数、无日期，而积分缓存是按需刷新的
// （定时刷新已移除），二者都无法回答「今天这个账号用了多少」。
func (s *Store) MarkVendorAccountUsed(id int64, at int64, dateKey string) error {
	if _, err := s.db.Exec(`UPDATE vendor_accounts SET last_used_at=?, use_count=use_count+1 WHERE id=?`, at, id); err != nil {
		return err
	}
	if dateKey == "" {
		return nil
	}
	_, err := s.db.Exec(`INSERT INTO vendor_use_daily (account_id, date_key, calls) VALUES (?,?,1)
		ON CONFLICT(account_id, date_key) DO UPDATE SET calls = calls + 1`, id, dateKey)
	return err
}

// GetVendorUseCalls 返回账号在指定自然日（签到时区 YYYY-MM-DD）被选中转发的次数。
// 未使用过返回 0（不报错）。
func (s *Store) GetVendorUseCalls(accountID int64, dateKey string) (int64, error) {
	var n int64
	err := s.db.QueryRow(`SELECT calls FROM vendor_use_daily WHERE account_id = ? AND date_key = ?`,
		accountID, dateKey).Scan(&n)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return n, nil
}

// DeleteVendorAccount 删除账号及其积分缓存/快照/按日用量。
func (s *Store) DeleteVendorAccount(id int64) error {
	for _, q := range []string{
		`DELETE FROM vendor_accounts WHERE id = ?`,
		`DELETE FROM vendor_account_credit WHERE account_id = ?`,
		`DELETE FROM vendor_credit_snapshot WHERE account_id = ?`,
		`DELETE FROM vendor_use_daily WHERE account_id = ?`,
	} {
		if _, err := s.db.Exec(q, id); err != nil {
			return err
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// 积分缓存与快照
// ---------------------------------------------------------------------------

// SetVendorCredit 写入账号积分缓存。
func (s *Store) SetVendorCredit(accountID, usageLeft, usageTotal, usageUsed, checkedAt int64, detail string) error {
	if detail == "" {
		detail = "[]"
	}
	_, err := s.db.Exec(`INSERT INTO vendor_account_credit
		(account_id, usage_left, usage_total, usage_used, checked_at, detail)
		VALUES (?,?,?,?,?,?)
		ON CONFLICT(account_id) DO UPDATE SET
			usage_left=excluded.usage_left, usage_total=excluded.usage_total,
			usage_used=excluded.usage_used, checked_at=excluded.checked_at, detail=excluded.detail`,
		accountID, usageLeft, usageTotal, usageUsed, checkedAt, detail)
	return err
}

// GetVendorCredit 读取账号积分缓存。未查询过时返回
// (VendorCreditUnknown, 0, 0, 0, "[]", nil)。
func (s *Store) GetVendorCredit(accountID int64) (usageLeft, usageTotal, usageUsed, checkedAt int64, detail string, err error) {
	row := s.db.QueryRow(`SELECT usage_left, usage_total, usage_used, checked_at, detail
		FROM vendor_account_credit WHERE account_id = ?`, accountID)
	var l, t, u, c int64
	var d string
	serr := row.Scan(&l, &t, &u, &c, &d)
	if errors.Is(serr, sql.ErrNoRows) {
		return VendorCreditUnknown, 0, 0, 0, "[]", nil
	}
	if serr != nil {
		return VendorCreditUnknown, 0, 0, 0, "[]", serr
	}
	return l, t, u, c, d, nil
}

// SetVendorCreditSnapshot 写入当日积分基线快照（已存在则不覆盖，保留 0 时基线语义）。
func (s *Store) SetVendorCreditSnapshot(accountID int64, dateKey string, usageUsed, usageLeft, usageTotal int64) error {
	_, err := s.db.Exec(`INSERT OR IGNORE INTO vendor_credit_snapshot
		(account_id, date_key, usage_used, usage_left, usage_total) VALUES (?,?,?,?,?)`,
		accountID, dateKey, usageUsed, usageLeft, usageTotal)
	return err
}

// GetVendorCreditSnapshot 读取当日积分基线快照；不存在返回 (0, false, nil)。
func (s *Store) GetVendorCreditSnapshot(accountID int64, dateKey string) (usageUsed int64, found bool, err error) {
	row := s.db.QueryRow(`SELECT usage_used FROM vendor_credit_snapshot
		WHERE account_id = ? AND date_key = ?`, accountID, dateKey)
	serr := row.Scan(&usageUsed)
	if errors.Is(serr, sql.ErrNoRows) {
		return 0, false, nil
	}
	if serr != nil {
		return 0, false, serr
	}
	return usageUsed, true, nil
}

// EnsureVendorCreditSnapshot 保证当日基线快照存在，并返回生效的基线值与是否新建。
//
// 这是「今日消耗」的口径来源：今日消耗 = 当前累计 usage_used - 当日基线。
// 已有快照一律不覆盖（保住 0 点基线语义）；当日尚无快照时用首次观测到的
// usageUsed 建档——宁可把「今日从首次观测那刻起算」，也不能把历史累计
// 当成今日消耗（那会让账号列显示出几千的天文数字）。
//
// 之所以把「读 + 补建」合成一个方法：调用点（管理页列表、积分刷新）只需
// 拿到基线，不该各自复述快照语义；漏建一次就会退回错误口径。
func (s *Store) EnsureVendorCreditSnapshot(accountID int64, dateKey string, usageUsed, usageLeft, usageTotal int64) (base int64, created bool, err error) {
	if existing, found, gerr := s.GetVendorCreditSnapshot(accountID, dateKey); gerr != nil {
		return usageUsed, false, gerr
	} else if found {
		return existing, false, nil
	}
	if werr := s.SetVendorCreditSnapshot(accountID, dateKey, usageUsed, usageLeft, usageTotal); werr != nil {
		return usageUsed, false, werr
	}
	return usageUsed, true, nil
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// UpdateVendorAccountDomain 只更新账号的认证域（归一为平台规范域名时用）。
func (s *Store) UpdateVendorAccountDomain(id int64, domain string) error {
	_, err := s.db.Exec(`UPDATE vendor_accounts SET domain=?, updated_at=datetime('now') WHERE id=?`,
		domain, id)
	return err
}

// ---------------------------------------------------------------------------
// Daily Active 观测（国际版「每日活跃奖励」到账记录）
// ---------------------------------------------------------------------------

// DailyActiveObs 是一条 Daily Active 观测记录（按账号 + 自然日唯一）。
//
// 为什么需要单独一张表：国际版的「每日活跃奖励」没有签到接口可调用
// （/billing/meter/daily-checkin 返回 code=10001 活动未开启），奖励是**次日自动
// 结算**到账的一个独立资源包（实测：Bonus Pack，CapacitySize=30，创建时刻
// 07:31~09:19）。因此唯一可靠的观测手段是「资源包集合是否新增」——
// 需要按天留存快照，才能判断「昨天那笔奖励今天有没有到」。
type DailyActiveObs struct {
	AccountID int64
	DateKey   string // 自然日（签到时区），指「活跃日」
	// ResourceIDs 是当天观测到的资源包 id 集合（JSON 数组字符串）。
	ResourceIDs string
	// BonusCount / BonusCredits 是当天新增的 Bonus Pack 数量与额度合计。
	BonusCount   int64
	BonusCredits int64
	// Calls 是当天该账号被网关选中转发的次数（用于对照「网关调用算不算活跃」）。
	Calls int64
	// CheckedAt 是观测时刻（Unix 毫秒，0=尚未观测）。
	CheckedAt int64
	// Note 是人类可读备注（观测失败原因等）。
	Note string
}

// InitDailyActiveObs 建表（幂等）。
func initDailyActiveObs(db *sql.DB) error {
	_, err := db.Exec(`
	CREATE TABLE IF NOT EXISTS vendor_daily_active_obs (
		account_id   INTEGER NOT NULL,
		date_key     TEXT    NOT NULL,               -- 活跃日（签到时区 YYYY-MM-DD）
		resource_ids TEXT    NOT NULL DEFAULT '[]',  -- 当天资源包 id 集合
		bonus_count  INTEGER NOT NULL DEFAULT 0,     -- 当天新增 Bonus Pack 数
		bonus_credits INTEGER NOT NULL DEFAULT 0,    -- 当天新增额度合计
		calls        INTEGER NOT NULL DEFAULT 0,     -- 当天网关调用次数（对照用）
		checked_at   INTEGER NOT NULL DEFAULT 0,     -- 观测时刻 Unix 毫秒
		note         TEXT    NOT NULL DEFAULT '',
		PRIMARY KEY (account_id, date_key)
	);
	`)
	return err
}

// SaveDailyActiveObs 写入/更新一条观测记录（幂等）。
func (s *Store) SaveDailyActiveObs(o DailyActiveObs) error {
	if o.ResourceIDs == "" {
		o.ResourceIDs = "[]"
	}
	_, err := s.db.Exec(`
	INSERT INTO vendor_daily_active_obs
		(account_id, date_key, resource_ids, bonus_count, bonus_credits, calls, checked_at, note)
	VALUES (?, ?, ?, ?, ?, ?, ?, ?)
	ON CONFLICT(account_id, date_key) DO UPDATE SET
		resource_ids=excluded.resource_ids, bonus_count=excluded.bonus_count,
		bonus_credits=excluded.bonus_credits, calls=excluded.calls,
		checked_at=excluded.checked_at, note=excluded.note`,
		o.AccountID, o.DateKey, o.ResourceIDs, o.BonusCount, o.BonusCredits, o.Calls, o.CheckedAt, o.Note)
	return err
}

// ListDailyActiveObs 返回某账号最近 n 天的观测记录（按日期倒序）。
func (s *Store) ListDailyActiveObs(accountID int64, limit int) ([]DailyActiveObs, error) {
	if limit <= 0 {
		limit = 30
	}
	rows, err := s.db.Query(`
	SELECT account_id, date_key, resource_ids, bonus_count, bonus_credits, calls, checked_at, note
	FROM vendor_daily_active_obs WHERE account_id = ? ORDER BY date_key DESC LIMIT ?`,
		accountID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DailyActiveObs
	for rows.Next() {
		var o DailyActiveObs
		if err := rows.Scan(&o.AccountID, &o.DateKey, &o.ResourceIDs, &o.BonusCount,
			&o.BonusCredits, &o.Calls, &o.CheckedAt, &o.Note); err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

// GetDailyActiveObs 读取某账号某天的观测记录。
func (s *Store) GetDailyActiveObs(accountID int64, dateKey string) (*DailyActiveObs, error) {
	var o DailyActiveObs
	err := s.db.QueryRow(`
	SELECT account_id, date_key, resource_ids, bonus_count, bonus_credits, calls, checked_at, note
	FROM vendor_daily_active_obs WHERE account_id = ? AND date_key = ?`,
		accountID, dateKey).Scan(&o.AccountID, &o.DateKey, &o.ResourceIDs, &o.BonusCount,
		&o.BonusCredits, &o.Calls, &o.CheckedAt, &o.Note)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &o, nil
}
