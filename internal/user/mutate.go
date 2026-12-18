package user

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"github.com/litebox/litebox/internal/billing"
	"strings"
	"time"

	"github.com/litebox/litebox/internal/access"
	"github.com/litebox/litebox/internal/crypto"
	"github.com/litebox/litebox/internal/singbox"

	"github.com/litebox/litebox/internal/database"
)

// UpdateParams 是编辑用户的参数。nil 字段表示不修改。
type UpdateParams struct {
	DisplayName *string
	Remark      *string
	QuotaBytes  *int64
	ExpiresAt   **string // 双层指针:外层 nil 不改,内层 nil 清除到期时间
	ResetCycle  *ResetCycle
	ResetDay    *int
	// 以下三项与上面两项一起组成重置规则(CycleRule),任何一项给了就按合并后的整份规则校验。
	ResetPeriodDays *int
	ResetAnchorAt   *string
	ResetTimezone   *string
	// ResetApply 是规则改动的生效方式(F01):空 / NEXT = 下一周期生效(默认),NOW = 立即生效(不追溯清零)。
	ResetApply string
	// AccessTierID 改变后,该用户继承到的节点集合整体变化,
	// 调用方必须按变更前后的有效节点并集标脏。
	AccessTierID *int64
	// NodeIDs 覆盖额外授权,不影响等级继承来的节点。
	NodeIDs *[]int64
	// ExternalProxyIDs 同理,针对外部代理。nil 表示不改。
	ExternalProxyIDs *[]int64
}

// Update 编辑用户。user_code 与 UUID 不在可编辑字段内。
func (s *Store) Update(ctx context.Context, id int64, p UpdateParams) (*User, error) {
	current, err := s.Get(ctx, id)
	if err != nil {
		return nil, err
	}

	set := []string{}
	args := []any{}
	add := func(clause string, value any) {
		set = append(set, clause)
		args = append(args, value)
	}

	if p.DisplayName != nil {
		name := strings.TrimSpace(*p.DisplayName)
		if name == "" {
			return nil, errors.New("用户名称不能为空")
		}
		if len(name) > 64 {
			return nil, errors.New("用户名称不能超过 64 个字符")
		}
		add("display_name = ?", name)
	}
	if p.Remark != nil {
		if len(*p.Remark) > 256 {
			return nil, errors.New("备注不能超过 256 个字符")
		}
		add("remark = ?", *p.Remark)
	}
	if p.QuotaBytes != nil {
		if *p.QuotaBytes < 0 {
			return nil, errors.New("流量额度不能为负数")
		}
		add("quota_bytes = ?", *p.QuotaBytes)
	}
	if p.ExpiresAt != nil {
		if *p.ExpiresAt == nil || **p.ExpiresAt == "" {
			add("expires_at = ?", nil)
		} else {
			if _, err := time.Parse(time.RFC3339, **p.ExpiresAt); err != nil {
				return nil, fmt.Errorf("到期时间格式非法,应为 RFC3339: %w", err)
			}
			add("expires_at = ?", **p.ExpiresAt)
		}
	}
	if p.resetGiven() {
		rule, err := mergeCycle(current, p)
		if err != nil {
			return nil, err
		}
		cur := current.CycleRule()
		switch {
		case rule.Equal(cur):
			// 改回与当前相同 = 撤销待生效的那一份(与计费规则同一个约定)。
			add("reset_next_cycle = ?", "")
		default:
			plan := PlanCycleChange(cur, rule, p.ResetApply, time.Now().UTC(), current.LastResetAt, current.CreatedAt)
			if plan.Apply == ResetApplyNext {
				// 默认下一周期生效(F01):当前规则不动,本周期的用量不受影响,换规则发生在下一个重置点。
				add("reset_next_cycle = ?", rule.Cycle)
				add("reset_next_day = ?", rule.Day)
				add("reset_next_period_days = ?", rule.PeriodDays)
				add("reset_next_anchor_at = ?", rule.Anchor)
				add("reset_next_timezone = ?", rule.Timezone)
			} else {
				// 立即生效:当场换,但记下此刻 —— 此刻之前的边界不算,不追溯清零。
				add("reset_cycle = ?", rule.Cycle)
				add("reset_day = ?", rule.Day)
				add("reset_period_days = ?", rule.PeriodDays)
				add("reset_anchor_at = ?", rule.Anchor)
				add("reset_timezone = ?", rule.Timezone)
				add("reset_rule_since = ?", plan.EffectiveAt)
				add("reset_next_cycle = ?", "")
			}
		}
	}
	if p.AccessTierID != nil {
		if err := access.NewStore(s.db).Validate(ctx, *p.AccessTierID); err != nil {
			return nil, err
		}
		add("access_tier_id = ?", *p.AccessTierID)
	}

	now := time.Now().UTC().Format(time.RFC3339)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	intent, err := beginUserIntent(ctx, tx, id)
	if err != nil {
		return nil, err
	}

	if len(set) > 0 {
		add("updated_at = ?", now)
		args = append(args, id)
		query := "UPDATE proxy_users SET " + strings.Join(set, ", ") + " WHERE id = ? AND deleted_at IS NULL"
		if _, err := tx.ExecContext(ctx, query, args...); err != nil {
			if isUniqueViolation(err) {
				return nil, ErrNameConflict
			}
			return nil, err
		}
	}
	if p.ExternalProxyIDs != nil {
		if err := replaceExternalProxies(ctx, tx, id, *p.ExternalProxyIDs, now); err != nil {
			return nil, err
		}
	}
	if p.NodeIDs != nil {
		if err := replaceNodes(ctx, tx, id, *p.NodeIDs, now); err != nil {
			return nil, err
		}
	}
	// 额度或到期时间变化后,原本因超额/过期被停的用户可能重新可用,反之亦然。
	if err := refreshStatus(ctx, tx, id, now); err != nil {
		return nil, err
	}
	if err := finishUserIntent(ctx, tx, intent, id); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	_ = current
	return s.Get(ctx, id)
}

// replaceNodes 用给定集合覆盖用户的节点分配。
func replaceNodes(ctx context.Context, tx *sql.Tx, userID int64, nodeIDs []int64, now string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM user_nodes WHERE proxy_user_id = ?`, userID); err != nil {
		return err
	}
	seen := make(map[int64]bool, len(nodeIDs))
	for _, nodeID := range nodeIDs {
		if seen[nodeID] {
			continue
		}
		seen[nodeID] = true

		// 校验节点存在且未删除。外键只保证 nodes 表里有这行,
		// 不会拦住指向已软删除节点的分配。
		var exists int
		err := tx.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM nodes WHERE id = ? AND deleted_at IS NULL`, nodeID).Scan(&exists)
		if err != nil {
			return err
		}
		if exists == 0 {
			return fmt.Errorf("%w: node_id=%d", ErrNodeNotFound, nodeID)
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO user_nodes (proxy_user_id, node_id, created_at) VALUES (?,?,?)`,
			userID, nodeID, now); err != nil {
			return err
		}
	}
	return nil
}

// refreshStatus 依据额度与到期时间校正用户状态。
//
// 只在 ACTIVE / EXPIRED / QUOTA_EXCEEDED 三个状态之间迁移:
// DISABLED 是管理员显式设置的,不能被自动改回;
// DEPLOY_* 由部署流程管理。
func refreshStatus(ctx context.Context, tx *sql.Tx, id int64, now string) error {
	var u User
	var status Status
	err := tx.QueryRowContext(ctx,
		`SELECT u.status, u.quota_bytes, u.used_uplink, u.used_downlink, u.expires_at, `+billingColumns+`
		   FROM proxy_users u WHERE u.id = ?`, id).
		Scan(&status, &u.QuotaBytes, &u.UsedUplink, &u.UsedDownlink, &u.ExpiresAt,
			&u.BillingMode, &u.BillingMultiplierPct, &u.BillingSealedBytes, &u.BillingBaseUplink, &u.BillingBaseDownlink, &u.BillingRateAdjustUp, &u.BillingRateAdjustDown)
	if err != nil {
		return err
	}
	if status != StatusActive && status != StatusExpired && status != StatusQuotaExceeded {
		return nil
	}

	next := StatusActive
	switch {
	case u.Expired(time.Now().UTC()):
		next = StatusExpired
	case u.QuotaExceeded():
		next = StatusQuotaExceeded
	}
	if next == status {
		return nil
	}
	// 带上读到的旧状态(C01):同一行在别处被改成 DISABLED 时这一步落空,而不是把它冲回自动状态。
	_, err = tx.ExecContext(ctx,
		`UPDATE proxy_users SET status = ?, updated_at = ? WHERE id = ? AND status = ?`, next, now, id, status)
	return err
}

// SetEnabled 启用或停用用户。
func (s *Store) SetEnabled(ctx context.Context, id int64, enabled bool) (*User, error) {
	now := time.Now().UTC().Format(time.RFC3339)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	intent, err := beginUserIntent(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	status := StatusDisabled
	if enabled {
		status = StatusActive
	}
	res, err := tx.ExecContext(ctx,
		`UPDATE proxy_users SET status = ?, updated_at = ? WHERE id = ? AND deleted_at IS NULL`,
		status, now, id)
	if err != nil {
		return nil, err
	}
	if affected, _ := res.RowsAffected(); affected == 0 {
		return nil, ErrNotFound
	}
	if enabled {
		// 启用时若仍超额或已过期,状态应立刻回落,不能停在 ACTIVE。
		if err := refreshStatus(ctx, tx, id, now); err != nil {
			return nil, err
		}
	}
	// 停用的意图与停用本身同一个事务提交(G01):提交之后主控立刻退出,重启时队列里也有这一行。
	if err := finishUserIntent(ctx, tx, intent, id); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.Get(ctx, id)
}

// ResetTraffic 清零用户的累计流量。
//
// 只动用户聚合值,不删除 traffic_ledger —— ledger 是审计凭据,
// 且节点计数器基线仍然有效,删除会导致下次同步把历史流量重复入账。
func (s *Store) ResetTraffic(ctx context.Context, id int64) (*User, error) {
	now := time.Now().UTC().Format(time.RFC3339)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	intent, err := beginUserIntent(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	// 手工重置等于开一个新周期:封存段与起点一并清零,待生效的「下一周期」规则在这一刻套用
	// (与 traffic 包的周期重置同一条 SQL 片段,两处不会分叉)。
	res, err := tx.ExecContext(ctx, `
		UPDATE proxy_users SET used_uplink = 0, used_downlink = 0,
			last_reset_at = ?, updated_at = ?, `+billing.ResetSQL+`, `+CycleResetSQL+`
		WHERE id = ? AND deleted_at IS NULL`, now, now, id)
	if err != nil {
		return nil, err
	}
	if affected, _ := res.RowsAffected(); affected == 0 {
		return nil, ErrNotFound
	}
	if err := refreshStatus(ctx, tx, id, now); err != nil {
		return nil, err
	}
	if err := finishUserIntent(ctx, tx, intent, id); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.Get(ctx, id)
}

// RegenerateUUID 重新生成用户的 VLESS UUID,旧 UUID 在下次部署后失效。
func (s *Store) RegenerateUUID(ctx context.Context, id int64) (*User, error) {
	uuid, err := GenerateUUID()
	if err != nil {
		return nil, err
	}
	enc, err := s.cipher.Encrypt(uuid)
	if err != nil {
		return nil, err
	}
	// 用 UUID 的协议不止 VLESS(Trojan 拿它当 password),名单由能力表现算。
	return s.rotateCredential(ctx, id, "uuid_encrypted", enc, false,
		singbox.ProtocolsUsingCredential(singbox.CredentialUUID)...)
}

// RegenerateSubToken 重新生成订阅 Token,旧订阅地址立即失效。
func (s *Store) RegenerateSubToken(ctx context.Context, id int64) (*User, error) {
	token, err := crypto.GenerateToken(24)
	if err != nil {
		return nil, err
	}
	enc, err := s.cipher.Encrypt(token)
	if err != nil {
		return nil, err
	}
	res, err := s.db.ExecContext(ctx, `
		UPDATE proxy_users SET sub_token_hash = ?, sub_token_encrypted = ?, updated_at = ?
		WHERE id = ? AND deleted_at IS NULL`,
		crypto.HashToken(token), enc, time.Now().UTC().Format(time.RFC3339), id)
	if err != nil {
		return nil, err
	}
	if affected, _ := res.RowsAffected(); affected == 0 {
		return nil, ErrNotFound
	}
	return s.Get(ctx, id)
}

// Delete 软删除用户,并清除其额外节点授权。
//
// 额外授权必须真删:用户被软删除后不应再出现在任何节点配置里。
// user_code 不回收,traffic_ledger 保持完整。
//
// 返回的受影响节点必须在删除之前取,而且取的是有效节点而非 user_nodes ——
// 打上 deleted_at 之后视图里就查不到这个用户了,而按等级继承拿到节点的用户
// 在 user_nodes 里本来就一行都没有,漏取会让他的凭据永远留在节点上。
func (s *Store) Delete(ctx context.Context, id int64) ([]int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	affectedNodes, err := access.NodesForUser(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	// 打 deleted_at 之前取(之后视图里查不到他了),与删除同一个事务写进下发队列(G01)。
	intent, err := beginUserIntent(ctx, tx, id)
	if err != nil {
		return nil, err
	}

	now := time.Now().UTC().Format(time.RFC3339)
	res, err := tx.ExecContext(ctx,
		`UPDATE proxy_users SET deleted_at = ?, updated_at = ? WHERE id = ? AND deleted_at IS NULL`,
		now, now, id)
	if err != nil {
		return nil, err
	}
	if affected, _ := res.RowsAffected(); affected == 0 {
		return nil, ErrNotFound
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM user_nodes WHERE proxy_user_id = ?`, id); err != nil {
		return nil, err
	}
	if err := intent.record(ctx, tx); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return affectedNodes, nil
}

func isUniqueViolation(err error) bool {
	// SQLite 认错误文本,PG 认 SQLSTATE 23505 —— 判据只在 database.IsUniqueViolation 一处。
	return database.IsUniqueViolation(err)
}

// rotateCredential 换掉一份凭据,并在同一个事务里把用这份凭据的机器写进下发队列(G01)。
// protocols 是用这份凭据的 sing-box 协议(只标脏跑这几种协议的机器,见 Service.RegenerateUUID);
// mieru 为真时是 Mieru 口令,标的是他有 Mieru 入口的机器。
func (s *Store) rotateCredential(ctx context.Context, id int64, column, enc string, mieru bool, protocols ...singbox.Protocol) (*User, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx,
		`UPDATE proxy_users SET `+column+` = ?, updated_at = ? WHERE id = ? AND deleted_at IS NULL`,
		enc, time.Now().UTC().Format(time.RFC3339), id)
	if err != nil {
		return nil, err
	}
	if affected, _ := res.RowsAffected(); affected == 0 {
		return nil, ErrNotFound
	}
	intent := &userIntent{}
	if err := intent.addProtocols(ctx, tx, id, protocols...); err != nil {
		return nil, err
	}
	if mieru {
		if intent.mi, err = access.MieruNodesForUser(ctx, tx, id); err != nil {
			return nil, err
		}
	}
	if err := intent.record(ctx, tx); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.Get(ctx, id)
}

func (p UpdateParams) resetGiven() bool {
	return p.ResetCycle != nil || p.ResetDay != nil || p.ResetPeriodDays != nil || p.ResetAnchorAt != nil || p.ResetTimezone != nil
}

// mergeCycle 把这次给的几项并进当前规则,合成一整份再校验:单看一项说明不了「改成 DAYS 却没给天数」这种组合。
// 合并的基础是**当前**规则(不是待生效的那份):表单回显的是当前规则。Update 与预览共用这一处。
func mergeCycle(current *User, p UpdateParams) (CycleRule, error) {
	rule := current.CycleRule()
	rule.Since = ""
	if p.ResetCycle != nil {
		rule.Cycle = *p.ResetCycle
	}
	if p.ResetDay != nil {
		rule.Day = *p.ResetDay
	}
	if p.ResetPeriodDays != nil {
		rule.PeriodDays = *p.ResetPeriodDays
	}
	if p.ResetAnchorAt != nil {
		rule.Anchor = *p.ResetAnchorAt
	}
	if p.ResetTimezone != nil {
		rule.Timezone = *p.ResetTimezone
	}
	if rule.Cycle != ResetDays {
		rule.PeriodDays, rule.Anchor = 0, ""
	}
	if err := rule.Validate(); err != nil {
		return rule, err
	}
	if rule.Day == 0 {
		rule.Day = 1
	}
	return rule, nil
}

// PreviewCycleChange 回答「这样改会在什么时候生效、之后头两次重置在哪里」,一个字节都不写(F01)。
// 与 Update 走同一个 mergeCycle 与 PlanCycleChange,预览与保存不会说两样。
func (s *Store) PreviewCycleChange(ctx context.Context, id int64, p UpdateParams) (*CycleChange, error) {
	current, err := s.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	rule, err := mergeCycle(current, p)
	if err != nil {
		return nil, err
	}
	cur := current.CycleRule()
	if rule.Equal(cur) {
		return &CycleChange{Apply: "", KeepsUsage: true, NextResets: []string{}, Note: "规则与当前相同,不会改变任何东西(待生效的那一份会被撤销)"}, nil
	}
	plan := PlanCycleChange(cur, rule, p.ResetApply, time.Now().UTC(), current.LastResetAt, current.CreatedAt)
	return &plan, nil
}
