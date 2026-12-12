// Package user 管理代理用户及其节点分配。
//
// 两条贯穿全包的约束:
//   - user_code 是流量统计的唯一标识,一经分配不可变更、不可复用;
//   - UUID 必须通过 singbox.ValidateUUID,不能依赖 sing-box 自己校验
//     (它会把任意字符串哈希成合法 UUID 而不报错)。
package user

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"github.com/litebox/litebox/internal/billing"
	"strconv"
	"strings"
	"time"

	"github.com/litebox/litebox/internal/access"
	"github.com/litebox/litebox/internal/crypto"
	"github.com/litebox/litebox/internal/mieru"
	"github.com/litebox/litebox/internal/singbox"

	"github.com/litebox/litebox/internal/database"
)

var (
	ErrNotFound     = errors.New("用户不存在")
	ErrNameConflict = errors.New("用户名称已被占用")
	ErrNodeNotFound = errors.New("节点不存在或已删除")
)

// Status 是用户状态。
type Status string

const (
	StatusActive        Status = "ACTIVE"
	StatusDisabled      Status = "DISABLED"
	StatusExpired       Status = "EXPIRED"
	StatusQuotaExceeded Status = "QUOTA_EXCEEDED"
	StatusDeployPending Status = "DEPLOY_PENDING"
	StatusDeployFailed  Status = "DEPLOY_FAILED"
)

// ResetCycle 是流量重置周期。
type ResetCycle string

const (
	ResetNone    ResetCycle = "NONE"
	ResetMonthly ResetCycle = "MONTHLY"
)

// User 是一个代理用户。敏感字段在这里已是明文。
type User struct {
	ID          int64  `json:"id"`
	UserCode    string `json:"user_code"`
	DisplayName string `json:"display_name"`
	Remark      string `json:"remark"`
	// UUID 只在需要下发配置或展示订阅时使用,不随列表接口返回。
	UUID string `json:"-"`
	// SSPassword 是该用户的 Shadowsocks 密钥(32 字节 base64),
	// 与 UUID 平级:一份凭据对应一种协议,互不替代。
	// 全站共用一把 —— 2022 入站上不同节点的 server PSK 不同,拼出来的 password 本来就不同;
	// 传统 AEAD 入站(V22.8)上它原样就是 password,于是同一个人在每个传统 AEAD 入口上
	// 用的是同一串,与 VLESS 的 UUID 一样。重置它会连带换掉两种方法下的密码。
	SSPassword string `json:"-"`
	// MieruPassword 是该用户在 mita 上的口令,与上面两份平级。
	//
	// mieru 没有 Shadowsocks 那样的服务端 PSK —— 客户端用的就是这一串本身,
	// 所以它是三份凭据里唯一**原样**下发到用户设备上的。
	MieruPassword string `json:"-"`
	// SnellPassword 是该用户在 Snell 入站上的 userkey,与上面三份平级(V14)。
	//
	// 它与 MieruPassword 一样原样下发,但客户端配置里还有一个与它并列的
	// psk(入站级、人人相同)—— 两者都要有才连得上,而 psk 不在这里,
	// 它是入站的属性。
	SnellPassword string `json:"-"`
	// SubToken 同上,只在详情与订阅接口按需返回。
	SubToken string `json:"-"`

	Status       Status     `json:"status"`
	QuotaBytes   int64      `json:"quota_bytes"`
	UsedUplink   int64      `json:"used_uplink"`
	UsedDownlink int64      `json:"used_downlink"`
	ExpiresAt    *string    `json:"expires_at"`
	ResetCycle   ResetCycle `json:"reset_cycle"`
	ResetDay     int        `json:"reset_day"`
	LastResetAt  *string    `json:"last_reset_at"`
	// ResetPeriodDays / ResetAnchorAt / ResetTimezone 见 CycleRule(迁移 0056)。
	ResetPeriodDays int    `json:"reset_period_days"`
	ResetAnchorAt   string `json:"reset_anchor_at"`
	ResetTimezone   string `json:"reset_timezone"`
	// ResetNext* 是「下一周期生效」的待生效规则(F01,迁移 0057);ResetNextCycle 为空表示没有。
	// 当前规则跑到它自己的下一个重置点,那一刻重置并换成这一份。
	ResetNextCycle      ResetCycle `json:"reset_next_cycle"`
	ResetNextDay        int        `json:"reset_next_day"`
	ResetNextPeriodDays int        `json:"reset_next_period_days"`
	ResetNextAnchorAt   string     `json:"reset_next_anchor_at"`
	ResetNextTimezone   string     `json:"reset_next_timezone"`
	// ResetRuleSince 是当前规则从何时起算(立即生效换上时记下);那之前的边界不触发重置。
	ResetRuleSince string `json:"reset_rule_since"`

	// AccessTier* 是该用户的访问等级。等级决定他自动继承哪些节点。
	AccessTierID    int64  `json:"access_tier_id"`
	AccessTierCode  string `json:"access_tier_code"`
	AccessTierName  string `json:"access_tier_name"`
	AccessTierLevel int    `json:"access_tier_level"`
	// AccessMode 是入口授权模式(VNext AUTH03):INHERIT = 等级继承 + 整机授权 + 直接授权;
	// DIRECT_ONLY = 只有直接授权的入口。改它走 SetAccess,不走 Update。
	AccessMode string `json:"access_mode"`

	// 计费规则(VNext TRAFFIC02,迁移 0050)。改它走 SetBilling。
	BillingMode          string `json:"billing_mode"`
	BillingMultiplierPct int    `json:"billing_multiplier_pct"`
	BillingRuleVersion   int    `json:"billing_rule_version"`
	// BillingNext* 是「下一周期生效」的待生效规则,空串表示没有。
	BillingNextMode          string `json:"billing_next_mode"`
	BillingNextMultiplierPct int    `json:"billing_next_multiplier_pct"`
	// 本周期中途立即改过规则时:旧段封存的计费字节与新段起点。
	BillingSealedBytes  int64  `json:"billing_sealed_bytes"`
	BillingBaseUplink   int64  `json:"billing_base_uplink"`
	BillingBaseDownlink int64  `json:"billing_base_downlink"`
	BillingChangedAt    string `json:"billing_changed_at"`
	// BillingRateAdjust* 是入口流量倍率折算出来的差额(迁移 0060):Σ(入口倍率 − 1) × 原始字节,
	// 本周期累计,周期重置时清零。计费公式拿 used_* + 它当上下行合计(MeteredUplink / MeteredDownlink);
	// 没走过非 1× 入口时为 0,与升级前逐字节相同。
	BillingRateAdjustUp   int64 `json:"billing_rate_adjust_up"`
	BillingRateAdjustDown int64 `json:"billing_rate_adjust_down"`

	// NodeIDs 是管理员单独追加的节点(user_nodes),编辑页面改的就是它。
	NodeIDs []int64 `json:"node_ids"`
	// EffectiveNodeIDs 是等级继承与额外授权合并后的实际可用节点。
	// 配置生成、订阅与部署脏标记一律看这个,不看 NodeIDs ——
	// 只按额外授权标脏会漏掉"改等级"带来的全部变化。
	EffectiveNodeIDs []int64 `json:"effective_node_ids"`
	// EffectiveMieruNodeIDs 是他有 Mieru 入口的机器(R05)。只有单个用户的读取(Get 等)会填,
	// 列表里恒为空数组 —— 它只给标脏用,不给界面展示。
	EffectiveMieruNodeIDs []int64 `json:"effective_mieru_node_ids"`

	// 外部代理的两个集合,与上面两个逐条对应。
	//
	// 与节点分开是因为 ID 空间不同:nodes.id = 3 与 external_proxies.id = 3
	// 是两个东西。合成一个列表必须加类型标记,而所有既有查询都得跟着改;
	// 更要命的是部署脏标记会拿到一批不存在的「节点 ID」,
	// 然后对它们发起 SSH 连接 —— 那是往别人家的机器上发命令。
	ExternalProxyIDs          []int64 `json:"external_proxy_ids"`
	EffectiveExternalProxyIDs []int64 `json:"effective_external_proxy_ids"`

	CreatedAt string `json:"created_at"`
	UpdatedAt string `json:"updated_at"`

	// 订阅访问情况,用于回答"用户到底导入订阅了没有"。
	SubLastAccessAt  *string `json:"sub_last_access_at"`
	SubLastAccessIP  string  `json:"sub_last_access_ip"`
	SubLastUserAgent string  `json:"sub_last_user_agent"`
	SubAccessCount   int64   `json:"sub_access_count"`
}

// UsedTotal 返回本周期的原始流量(上行 + 下行),不套计费规则。额度比较用 BilledBytes。
func (u User) UsedTotal() int64 { return u.UsedUplink + u.UsedDownlink }

// BillingSegment 是这个用户本周期的计费状态。零值的规则按默认(双向合计 ×1)算 ——
// 只扫了部分列的 User(测试、旧调用点)因此与升级前的口径一致,不会凭空变成别的规则。
func (u User) BillingSegment() billing.Segment {
	rule := billing.Rule{Mode: billing.Mode(u.BillingMode), MultiplierPct: u.BillingMultiplierPct}
	if rule.Mode == "" {
		rule.Mode = billing.ModeSum
	}
	if rule.MultiplierPct == 0 {
		rule.MultiplierPct = billing.DefaultMultiplier
	}
	return billing.Segment{Rule: rule, Sealed: u.BillingSealedBytes, BaseUp: u.BillingBaseUplink, BaseDown: u.BillingBaseDownlink}
}

// MeteredUplink / MeteredDownlink 是按入口倍率折算之后的本周期上下行合计 —— 计费公式的输入。
// 立即改计费规则时的新段起点(BillingBase*)也按它记,两边同一个口径。
func (u User) MeteredUplink() int64 { return billing.Metered(u.UsedUplink, u.BillingRateAdjustUp) }
func (u User) MeteredDownlink() int64 {
	return billing.Metered(u.UsedDownlink, u.BillingRateAdjustDown)
}

// BilledBytes 是本周期按计费规则算出的计费流量,与 quota_bytes 同口径。
func (u User) BilledBytes() int64 {
	return billing.Billed(u.BillingSegment(), u.MeteredUplink(), u.MeteredDownlink())
}

// QuotaExceeded 判断是否已超额。额度为 0 表示不限量。比较的是计费流量,不是原始 U + D。
func (u User) QuotaExceeded() bool {
	return u.QuotaBytes > 0 && u.BilledBytes() >= u.QuotaBytes
}

// Expired 判断是否已过期。
func (u User) Expired(now time.Time) bool {
	if u.ExpiresAt == nil || *u.ExpiresAt == "" {
		return false
	}
	exp, err := time.Parse(time.RFC3339, *u.ExpiresAt)
	if err != nil {
		return false
	}
	return now.After(exp)
}

// Serviceable 表示该用户当前应当出现在节点配置中。
// 只有 ACTIVE 且未过期未超额的用户才下发到节点。
func (u User) Serviceable(now time.Time) bool {
	return u.Status == StatusActive && !u.Expired(now) && !u.QuotaExceeded()
}

// Store 负责用户的持久化与敏感字段加解密。
type Store struct {
	db     *sql.DB
	cipher *crypto.Cipher
}

func NewStore(db *sql.DB, cipher *crypto.Cipher) *Store {
	return &Store{db: db, cipher: cipher}
}

const userColumns = `u.id, u.user_code, u.display_name, u.remark, u.uuid_encrypted,
	u.ss_password_encrypted, u.mieru_password_encrypted,
	u.snell_password_encrypted, u.sub_token_encrypted,
	u.status, u.quota_bytes, u.used_uplink, u.used_downlink, u.expires_at,
	u.reset_cycle, u.reset_day, u.last_reset_at, u.reset_period_days, u.reset_anchor_at, u.reset_timezone,
	u.reset_next_cycle, u.reset_next_day, u.reset_next_period_days, u.reset_next_anchor_at, u.reset_next_timezone,
	u.reset_rule_since,
	u.created_at, u.updated_at,
	u.sub_last_access_at, u.sub_last_access_ip, u.sub_last_user_agent, u.sub_access_count,
	u.access_tier_id, t.code, t.name, t.level, u.access_mode,
	` + billingColumns + `, u.billing_rule_version, u.billing_next_mode, u.billing_next_multiplier_pct, u.billing_changed_at`

// billingColumns 是判定「超没超额」必须一起读的计费列。凡是要调 Serviceable / QuotaExceeded 的查询
// 都带上它(scanBilling 一处扫描):少读一列,那一处就按默认规则算,与面板上显示的结论分叉 ——
// 面板说没超额,节点上却已经把人停了(或者反过来)。
const billingColumns = `u.billing_mode, u.billing_multiplier_pct, u.billing_sealed_bytes,
	u.billing_base_uplink, u.billing_base_downlink, u.billing_rate_adjust_up, u.billing_rate_adjust_down`

// userFrom 固定带上等级表:等级是用户的必备属性,分两次查会出现
// "列表里有等级、详情里没有"这种前端只能靠猜的差异。
const userFrom = ` FROM proxy_users u JOIN access_tiers t ON t.id = u.access_tier_id `

func (s *Store) scanUser(scan func(dest ...any) error) (*User, error) {
	var u User
	var uuidEnc, ssKeyEnc, mieruEnc, snellEnc, tokenEnc string
	err := scan(&u.ID, &u.UserCode, &u.DisplayName, &u.Remark, &uuidEnc, &ssKeyEnc,
		&mieruEnc, &snellEnc, &tokenEnc,
		&u.Status, &u.QuotaBytes, &u.UsedUplink, &u.UsedDownlink, &u.ExpiresAt,
		&u.ResetCycle, &u.ResetDay, &u.LastResetAt, &u.ResetPeriodDays, &u.ResetAnchorAt, &u.ResetTimezone,
		&u.ResetNextCycle, &u.ResetNextDay, &u.ResetNextPeriodDays, &u.ResetNextAnchorAt, &u.ResetNextTimezone,
		&u.ResetRuleSince,
		&u.CreatedAt, &u.UpdatedAt,
		&u.SubLastAccessAt, &u.SubLastAccessIP, &u.SubLastUserAgent, &u.SubAccessCount,
		&u.AccessTierID, &u.AccessTierCode, &u.AccessTierName, &u.AccessTierLevel, &u.AccessMode,
		&u.BillingMode, &u.BillingMultiplierPct, &u.BillingSealedBytes, &u.BillingBaseUplink, &u.BillingBaseDownlink, &u.BillingRateAdjustUp, &u.BillingRateAdjustDown,
		&u.BillingRuleVersion, &u.BillingNextMode, &u.BillingNextMultiplierPct, &u.BillingChangedAt)
	if err != nil {
		return nil, err
	}
	if u.UUID, err = s.cipher.Decrypt(uuidEnc); err != nil {
		return nil, fmt.Errorf("解密用户 %s 的 UUID: %w", u.UserCode, err)
	}
	// 空串表示这个用户还没被 backfill 补齐 Shadowsocks 密钥。
	// 空私钥存空串而不是加密后的空串:后者不为空,会被当成一把解不开的密钥。
	if ssKeyEnc != "" {
		if u.SSPassword, err = s.cipher.Decrypt(ssKeyEnc); err != nil {
			return nil, fmt.Errorf("解密用户 %s 的 Shadowsocks 密钥: %w", u.UserCode, err)
		}
	}
	// 同上:空串表示还没被 backfill 补齐 Mieru 口令。
	// **不在这里校验格式** —— 与 Shadowsocks 密钥同理,一个与 Mieru 完全
	// 无关的操作不该因为这一列还没补上而失败。
	if mieruEnc != "" {
		if u.MieruPassword, err = s.cipher.Decrypt(mieruEnc); err != nil {
			return nil, fmt.Errorf("解密用户 %s 的 Mieru 口令: %w", u.UserCode, err)
		}
	}
	// 同上:空串表示还没被 backfill 补齐 Snell userkey。
	if snellEnc != "" {
		if u.SnellPassword, err = s.cipher.Decrypt(snellEnc); err != nil {
			return nil, fmt.Errorf("解密用户 %s 的 Snell 凭据: %w", u.UserCode, err)
		}
	}
	if tokenEnc != "" {
		if u.SubToken, err = s.cipher.Decrypt(tokenEnc); err != nil {
			return nil, fmt.Errorf("解密用户 %s 的订阅 Token: %w", u.UserCode, err)
		}
	}
	return &u, nil
}

// CreateParams 是新增用户的参数。
type CreateParams struct {
	DisplayName string
	Remark      string
	QuotaBytes  int64
	ExpiresAt   *string
	ResetCycle  ResetCycle
	ResetDay    int
	// ResetPeriodDays / ResetAnchorAt / ResetTimezone 见 CycleRule。
	ResetPeriodDays int
	ResetAnchorAt   string
	ResetTimezone   string
	// AccessTierID 留 0 表示普通组。
	AccessTierID int64
	// NodeIDs 是额外授权节点,不含等级继承来的那些。
	NodeIDs []int64
	// ExternalProxyIDs 同理,针对外部代理。
	ExternalProxyIDs []int64
}

// Create 新增用户,自动分配 user_code、UUID 与订阅 Token。
func (s *Store) Create(ctx context.Context, p CreateParams) (*User, error) {
	if err := validateCreate(&p); err != nil {
		return nil, err
	}
	// 迁移里没给 access_tier_id 写外键(SQLite 的 ADD COLUMN 限制),
	// 这道校验就是唯一的拦截点 —— 指向不存在的等级会让用户从有效节点视图里
	// 整个消失(INNER JOIN),表现为他一个节点都拿不到而系统不报错。
	if err := access.NewStore(s.db).Validate(ctx, p.AccessTierID); err != nil {
		return nil, err
	}

	uuid, err := GenerateUUID()
	if err != nil {
		return nil, err
	}
	// **四种协议的凭据一起签发**,与本站现有节点跑什么协议无关:
	// 缺一份的话,管理员把某个节点切成那种协议的那一刻起,
	// 全部存量用户都渲染不进配置,而他改的只是一个节点。
	// 凭据都是纯本地随机数,签发的代价是零。
	ssKey, err := singbox.GenerateSSKey()
	if err != nil {
		return nil, err
	}
	mieruPassword, err := mieru.GeneratePassword()
	if err != nil {
		return nil, err
	}
	snellKey, err := singbox.GenerateSnellKey()
	if err != nil {
		return nil, err
	}
	token, err := crypto.GenerateToken(24)
	if err != nil {
		return nil, err
	}
	uuidEnc, err := s.cipher.Encrypt(uuid)
	if err != nil {
		return nil, err
	}
	ssKeyEnc, err := s.cipher.Encrypt(ssKey)
	if err != nil {
		return nil, err
	}
	mieruEnc, err := s.cipher.Encrypt(mieruPassword)
	if err != nil {
		return nil, err
	}
	snellEnc, err := s.cipher.Encrypt(snellKey)
	if err != nil {
		return nil, err
	}
	tokenEnc, err := s.cipher.Encrypt(token)
	if err != nil {
		return nil, err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	userCode, err := nextUserCode(ctx, tx)
	if err != nil {
		return nil, err
	}

	now := time.Now().UTC().Format(time.RFC3339)
	id, err := database.InsertID(ctx, tx, `
		INSERT INTO proxy_users
		  (user_code, display_name, remark, uuid_encrypted, ss_password_encrypted,
		   mieru_password_encrypted, snell_password_encrypted,
		   sub_token_encrypted, sub_token_hash,
		   status, quota_bytes, expires_at, reset_cycle, reset_day, reset_period_days, reset_anchor_at, reset_timezone,
		   access_tier_id, created_at, updated_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		userCode, p.DisplayName, p.Remark, uuidEnc, ssKeyEnc, mieruEnc, snellEnc,
		tokenEnc, crypto.HashToken(token),
		StatusActive, p.QuotaBytes, p.ExpiresAt, p.ResetCycle, p.ResetDay, p.ResetPeriodDays, p.ResetAnchorAt, p.ResetTimezone,
		p.AccessTierID, now, now)
	if err != nil {
		if isUniqueViolation(err) {
			return nil, ErrNameConflict
		}
		return nil, err
	}

	if err := replaceNodes(ctx, tx, id, p.NodeIDs, now); err != nil {
		return nil, err
	}
	if err := replaceExternalProxies(ctx, tx, id, p.ExternalProxyIDs, now); err != nil {
		return nil, err
	}
	if err := finishUserIntent(ctx, tx, &userIntent{}, id); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.Get(ctx, id)
}

// nextUserCode 从独立计数器分配下一个用户代码。
// 不从现存行推导,保证删除后的代码不会被复用。
func nextUserCode(ctx context.Context, tx *sql.Tx) (string, error) {
	var raw string
	err := tx.QueryRowContext(ctx,
		`SELECT value FROM system_settings WHERE key = 'user_code_sequence'`).Scan(&raw)
	if err != nil {
		return "", fmt.Errorf("读取用户代码计数器: %w", err)
	}
	seq, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return "", fmt.Errorf("用户代码计数器损坏: %q", raw)
	}
	seq++
	if seq > 999999 {
		return "", errors.New("用户代码已用尽(上限 999999)")
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE system_settings SET value = ?, updated_at = ? WHERE key = 'user_code_sequence'`,
		strconv.FormatInt(seq, 10), time.Now().UTC().Format(time.RFC3339)); err != nil {
		return "", err
	}
	return fmt.Sprintf("user_%06d", seq), nil
}

func validateCreate(p *CreateParams) error {
	p.DisplayName = strings.TrimSpace(p.DisplayName)
	if p.DisplayName == "" {
		return errors.New("用户名称不能为空")
	}
	if len(p.DisplayName) > 64 {
		return errors.New("用户名称不能超过 64 个字符")
	}
	if len(p.Remark) > 256 {
		return errors.New("备注不能超过 256 个字符")
	}
	if p.QuotaBytes < 0 {
		return errors.New("流量额度不能为负数")
	}
	// 周期规则整体校验(TRAFFIC08):1–31 日(超出当月天数落到月末)、固定 N 天、时区与锚点。
	rule := CycleRule{Cycle: p.ResetCycle, Day: p.ResetDay, PeriodDays: p.ResetPeriodDays,
		Anchor: p.ResetAnchorAt, Timezone: p.ResetTimezone}
	if err := rule.Validate(); err != nil {
		return err
	}
	p.ResetCycle, p.ResetDay, p.ResetPeriodDays, p.ResetAnchorAt, p.ResetTimezone =
		rule.Cycle, rule.Day, rule.PeriodDays, rule.Anchor, rule.Timezone
	if p.ResetDay == 0 {
		p.ResetDay = 1
	}
	if p.ExpiresAt != nil && *p.ExpiresAt != "" {
		if _, err := time.Parse(time.RFC3339, *p.ExpiresAt); err != nil {
			return fmt.Errorf("到期时间格式非法,应为 RFC3339: %w", err)
		}
	}
	if p.AccessTierID == 0 {
		p.AccessTierID = access.TierNormalID
	}
	return nil
}

func (s *Store) Get(ctx context.Context, id int64) (*User, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT `+userColumns+userFrom+`WHERE u.id = ? AND u.deleted_at IS NULL`, id)
	u, err := s.scanUser(row.Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if err := s.loadNodes(ctx, u); err != nil {
		return nil, err
	}
	return u, nil
}

// loadNodes 填充额外授权与有效集合,节点与外部代理各两组。
func (s *Store) loadNodes(ctx context.Context, u *User) error {
	var err error
	if u.ExternalProxyIDs, err = s.externalProxyIDs(ctx, u.ID); err != nil {
		return err
	}
	if u.EffectiveExternalProxyIDs, err = s.EffectiveExternalProxyIDs(ctx, u.ID); err != nil {
		return err
	}
	if u.NodeIDs, err = s.nodeIDs(ctx, u.ID); err != nil {
		return err
	}
	if u.EffectiveNodeIDs, err = access.NodesForUser(ctx, s.db, u.ID); err != nil {
		return err
	}
	u.EffectiveMieruNodeIDs, err = access.MieruNodesForUser(ctx, s.db, u.ID)
	return err
}

// MieruNodesForUser 是 access.MieruNodesForUser 的包装。
func (s *Store) MieruNodesForUser(ctx context.Context, userID int64) ([]int64, error) {
	return access.MieruNodesForUser(ctx, s.db, userID)
}

// GetBySubTokenHash 按订阅 Token 的哈希查找用户,供公开订阅路由使用。
// 该路径不解密任何字段,只做哈希比对。
func (s *Store) GetBySubTokenHash(ctx context.Context, tokenHash string) (*User, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT `+userColumns+userFrom+`WHERE u.sub_token_hash = ? AND u.deleted_at IS NULL`,
		tokenHash)
	u, err := s.scanUser(row.Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if err := s.loadNodes(ctx, u); err != nil {
		return nil, err
	}
	return u, nil
}

func (s *Store) List(ctx context.Context) ([]*User, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+userColumns+userFrom+`WHERE u.deleted_at IS NULL ORDER BY u.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	users := make([]*User, 0)
	for rows.Next() {
		u, err := s.scanUser(rows.Scan)
		if err != nil {
			return nil, err
		}
		users = append(users, u)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// 一次查出全部分配关系,避免每个用户一次查询。
	assignments, err := s.allNodeIDs(ctx)
	if err != nil {
		return nil, err
	}
	effective, err := access.NodesByUser(ctx, s.db)
	if err != nil {
		return nil, err
	}
	extAssignments, err := s.allExternalProxyIDs(ctx)
	if err != nil {
		return nil, err
	}
	extEffective, err := s.allEffectiveExternalProxyIDs(ctx)
	if err != nil {
		return nil, err
	}
	for _, u := range users {
		// 四处都要兜底成空切片:nil 切片序列化成 JSON null,
		// 而前端把这些字段当数组用(.length / .includes)。
		if u.ExternalProxyIDs = extAssignments[u.ID]; u.ExternalProxyIDs == nil {
			u.ExternalProxyIDs = []int64{}
		}
		if u.EffectiveExternalProxyIDs = extEffective[u.ID]; u.EffectiveExternalProxyIDs == nil {
			u.EffectiveExternalProxyIDs = []int64{}
		}
		u.NodeIDs = assignments[u.ID]
		if u.NodeIDs == nil {
			u.NodeIDs = []int64{}
		}
		u.EffectiveNodeIDs = effective[u.ID]
		if u.EffectiveNodeIDs == nil {
			u.EffectiveNodeIDs = []int64{}
		}
		u.EffectiveMieruNodeIDs = []int64{}
	}
	return users, nil
}

// nodeIDs 只返回额外授权(user_nodes),不含等级继承来的节点。
func (s *Store) nodeIDs(ctx context.Context, userID int64) ([]int64, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT un.node_id FROM user_nodes un
		  JOIN nodes n ON n.id = un.node_id AND n.deleted_at IS NULL
		 WHERE un.proxy_user_id = ? ORDER BY un.node_id`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	ids := make([]int64, 0)
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (s *Store) allNodeIDs(ctx context.Context) (map[int64][]int64, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT un.proxy_user_id, un.node_id FROM user_nodes un
		  JOIN nodes n ON n.id = un.node_id AND n.deleted_at IS NULL
		 ORDER BY un.proxy_user_id, un.node_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	result := make(map[int64][]int64)
	for rows.Next() {
		var userID, nodeID int64
		if err := rows.Scan(&userID, &nodeID); err != nil {
			return nil, err
		}
		result[userID] = append(result[userID], nodeID)
	}
	return result, rows.Err()
}
