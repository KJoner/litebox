package user

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/litebox/litebox/internal/access"
	"github.com/litebox/litebox/internal/mieru"
	"github.com/litebox/litebox/internal/singbox"
)

// UsersForInbound 返回应当出现在该【入站】配置中的用户。
//
// 实现 node.UserProvider。归属关系走 access 的有效入站视图 ——
// 它建立在有效节点视图之上(等级继承 + 额外授权)再按入站等级收一次。
// 少了后半层的表现是:一台机器上的 VIP 入口会把普通用户的凭据也写进去,
// 那是权限凭空放大,而且不报任何错。
//
// 过滤条件是 User.Serviceable:只有 ACTIVE 且未过期未超额的用户才下发。
// 被停用、过期或超额的用户从配置中消失,重启后其 UUID 立即失效 ——
// 这就是"停用即断线"的实现方式。
// 两种协议的凭据一并返回,不看这个入站跑的是哪种。
// 按协议取舍发生在渲染时(singbox.Render 只用它需要的那一份)——
// 在这里按协议分叉的话,查询要多一个参数,而调用方拿到的
// "用户列表"会变成一个依赖入站协议的东西,配置 diff 就没法比了。
func (s *Store) UsersForInbound(ctx context.Context, inboundID int64) ([]singbox.User, error) {
	m, err := s.UsersForInbounds(ctx, []int64{inboundID})
	if err != nil {
		return nil, err
	}
	if users := m[inboundID]; users != nil {
		return users, nil
	}
	return []singbox.User{}, nil
}

// UsersForInbounds 是 UsersForInbound 的批量版(VNext PERF03):节点列表算配置状态时要把每台机器的
// 配置渲染一遍,逐个入口查的话 50 台 × 10 个入口就是 500 条查询,PG 下每条都有一次网络往返。
// **判据与 UsersForInbound 是同一份代码**(单个入口就是只有一个 id 的批量),不会分叉。
func (s *Store) UsersForInbounds(ctx context.Context, inboundIDs []int64) (map[int64][]singbox.User, error) {
	out := make(map[int64][]singbox.User, len(inboundIDs))
	if len(inboundIDs) == 0 {
		return out, nil
	}
	ph := make([]string, len(inboundIDs))
	args := make([]any, len(inboundIDs))
	for i, id := range inboundIDs {
		ph[i], args[i] = "?", id
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT ei.inbound_id, u.user_code, u.uuid_encrypted, u.ss_password_encrypted,
		       u.snell_password_encrypted, u.status, u.quota_bytes,
		       u.used_uplink, u.used_downlink, u.expires_at, `+billingColumns+`
		  FROM proxy_users u
		  JOIN `+access.EffectiveInboundsView+` ei ON ei.proxy_user_id = u.id
		 WHERE ei.inbound_id IN (`+strings.Join(ph, ",")+`) AND u.deleted_at IS NULL
		 ORDER BY ei.inbound_id, u.user_code`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	now := time.Now().UTC()
	for rows.Next() {
		var u User
		var inboundID int64
		var uuidEnc, ssKeyEnc, snellKeyEnc string
		if err := rows.Scan(&inboundID, &u.UserCode, &uuidEnc, &ssKeyEnc, &snellKeyEnc,
			&u.Status, &u.QuotaBytes,
			&u.UsedUplink, &u.UsedDownlink, &u.ExpiresAt,
			&u.BillingMode, &u.BillingMultiplierPct, &u.BillingSealedBytes, &u.BillingBaseUplink, &u.BillingBaseDownlink, &u.BillingRateAdjustUp, &u.BillingRateAdjustDown); err != nil {
			return nil, err
		}
		if !u.Serviceable(now) {
			continue
		}
		uuid, err := s.cipher.Decrypt(uuidEnc)
		if err != nil {
			return nil, err
		}
		// 再校验一次格式。数据库里的值理论上都是本包生成的,
		// 但配置生成是最后一道关口,宁可在这里失败也不能把坏 UUID 下发到节点。
		if err := singbox.ValidateUUID(uuid); err != nil {
			return nil, err
		}
		// Shadowsocks 密钥不在这里校验:VLESS 节点上它可以是空的
		// (存量用户等着 backfill),拿它拦住渲染会让一个与 SS 无关的
		// 节点部署不下去。格式由 singbox.validateShadowsocksParams 在
		// 真正用到它的时候把关。
		ssKey := ""
		if ssKeyEnc != "" {
			if ssKey, err = s.cipher.Decrypt(ssKeyEnc); err != nil {
				return nil, err
			}
		}
		// Snell 的 userkey 同理:存量用户等着 backfill,空的时候不拦 ——
		// 拿它挡住渲染会让一台与 Snell 完全无关的机器部署不下去。
		snellKey := ""
		if snellKeyEnc != "" {
			if snellKey, err = s.cipher.Decrypt(snellKeyEnc); err != nil {
				return nil, err
			}
		}
		out[inboundID] = append(out[inboundID], singbox.User{
			Code: u.UserCode, UUID: uuid, SSPassword: ssKey, SnellUserKey: snellKey})
	}
	return out, rows.Err()
}

// NodesForUser 返回某用户当前可用的节点 ID(等级继承 + 额外授权)。
func (s *Store) NodesForUser(ctx context.Context, userID int64) ([]int64, error) {
	return access.NodesForUser(ctx, s.db, userID)
}

// NodesForUserWithProtocol 返回该用户可用的机器中,【至少有一个入站】跑指定协议的那些。
//
// 用于按协议重置凭据:VLESS 的 UUID 不出现在 Shadowsocks 入站的配置里,
// 反之亦然。不筛的话,重置一种凭据会把另一种协议的机器也标脏,
// 而部署协调器【不跳过无差异部署】—— 它会照常重启 sing-box,
// 把那台机器上全部在线连接踢掉一次,换不来任何配置变化。
//
// 粒度是机器而不是入站:标脏排的是一次部署,而一次部署重写整份配置。
// 一台机器上两个入站一 VLESS 一 SS 时,重置任何一种凭据都要重新部署它 ——
// 那是对的,那份配置里确实有一半变了。
//
// 筛的是期望协议 node_inbounds.protocol 而不是 deployed_protocol:标脏排的是
// 下一次部署,而那一次渲染出来的是期望协议的配置。
func (s *Store) NodesForUserWithProtocol(
	ctx context.Context, userID int64, protocol singbox.Protocol,
) ([]int64, error) {
	return nodesWithProtocol(ctx, s.db, userID, protocol)
}

// nodesWithProtocol 是 NodesForUserWithProtocol 的实现,可以在事务里调(G01 的意图要与改动同一个事务)。
func nodesWithProtocol(ctx context.Context, q access.Queryer, userID int64, protocol singbox.Protocol) ([]int64, error) {
	rows, err := q.QueryContext(ctx, `
		SELECT DISTINCT i.node_id
		  FROM node_inbounds i
		  JOIN `+access.EffectiveInboundsView+` ei ON ei.inbound_id = i.id
		 WHERE ei.proxy_user_id = ? AND i.deleted_at IS NULL AND i.protocol = ?
		 ORDER BY i.node_id`, userID, string(protocol))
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

// AffectedNodes 返回用户变更需要重新部署的节点集合。
// 用于把一次用户操作翻译成"要重新生成配置的节点"。
func (s *Store) AffectedNodes(ctx context.Context, userID int64) ([]int64, error) {
	return access.NodesForUser(ctx, s.db, userID)
}

// ExpiringSoon 返回在给定时间点之前到期且仍处于 ACTIVE 的用户数。
func (s *Store) ExpiringSoon(ctx context.Context, before time.Time) (int, error) {
	var count int
	err := s.db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM proxy_users
		 WHERE deleted_at IS NULL AND status = 'ACTIVE'
		   AND expires_at IS NOT NULL AND expires_at <= ?`,
		before.UTC().Format(time.RFC3339)).Scan(&count)
	return count, err
}

// MieruUsersForInbound 返回一个 Mieru 入口上应有的用户。
//
// 与 UsersForInbound 查的是**两张不同的视图** —— user_effective_inbounds
// 与 user_effective_mieru_inbounds。合成一个方法就必须再传一个"这是哪一类"
// 的参数,而那个参数写漏的表现是把 sing-box 入站的用户下发给了 mita 实例:
// 那些人连不上(mieru 的口令是另一份),而面板显示下发成功。
//
// 名字用 user_code —— 它同时是 mita 那边流量计数器的名字,与 sing-box 侧的
// stats 计数器同名。那正是「同一个用户在同一台机器上的流量合并到一条
// traffic_ledger 记录」的来源。
//
// **口令为空的用户直接跳过并报错**,与 Shadowsocks 那一侧「不校验、
// 让它空着」相反:SS 密钥空着只影响 SS 节点,而这里空着意味着
// 这个用户会以一个空口令被写进 mita 的用户表 —— 那是一个谁都能用的账号。
func (s *Store) MieruUsersForInbound(
	ctx context.Context, mieruInboundID int64,
) ([]mieru.User, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT u.user_code, u.mieru_password_encrypted, u.status, u.quota_bytes,
		       u.used_uplink, u.used_downlink, u.expires_at, `+billingColumns+`
		  FROM proxy_users u
		  JOIN `+access.EffectiveMieruInboundsView+` em ON em.proxy_user_id = u.id
		 WHERE em.mieru_inbound_id = ? AND u.deleted_at IS NULL
		 ORDER BY u.user_code`, mieruInboundID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	now := time.Now().UTC()
	users := make([]mieru.User, 0)
	for rows.Next() {
		var u User
		var enc string
		if err := rows.Scan(&u.UserCode, &enc, &u.Status, &u.QuotaBytes,
			&u.UsedUplink, &u.UsedDownlink, &u.ExpiresAt,
			&u.BillingMode, &u.BillingMultiplierPct, &u.BillingSealedBytes, &u.BillingBaseUplink, &u.BillingBaseDownlink, &u.BillingRateAdjustUp, &u.BillingRateAdjustDown); err != nil {
			return nil, err
		}
		if !u.Serviceable(now) {
			continue
		}
		if enc == "" {
			return nil, fmt.Errorf("用户 %s 还没有 Mieru 口令(等待 backfill 补齐)", u.UserCode)
		}
		password, err := s.cipher.Decrypt(enc)
		if err != nil {
			return nil, fmt.Errorf("解密用户 %s 的 Mieru 口令: %w", u.UserCode, err)
		}
		// 最后一道关口再校验一次格式。库里的值理论上都是本包生成的,
		// 但配置一旦下发就生效 —— 宁可在这里失败,也不能把一个坏口令
		// 写进 mita 的用户表。
		if err := mieru.ValidatePassword(password); err != nil {
			return nil, fmt.Errorf("用户 %s 的 %w", u.UserCode, err)
		}
		users = append(users, mieru.UserFor(u.UserCode, password))
	}
	return users, rows.Err()
}
