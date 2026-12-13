package externalproxy

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
)

// CheckSubscribable 回答「这条外部代理能不能开订阅」(v23.5)。
//
//   - SOCKS5 不能:认证是明文的上游账号,下发给用户等于把账号交出去;
//   - 非 Shadowsocks 的线路没有原始分享链接时不能:面板不按字段拼这类链接(见 Create 里那段),
//     URI / base64 格式下发不出来,用户在不同客户端里看到的节点数会不一样。
//
// 不进订阅时一律放行 —— 当出口用的是解析出来的 Params,不需要链接。
func CheckSubscribable(protocol Protocol, rawURI string, enabled bool) error {
	if !enabled {
		return nil
	}
	if !protocol.SubscribableAsEntry() {
		return fmt.Errorf("%w:%s 只能当出口,不能下发到订阅", ErrNotSubscribable, protocol.Label())
	}
	if protocol != ProtocolShadowsocks && strings.TrimSpace(rawURI) == "" {
		return fmt.Errorf("%w:%s 线路没有分享链接,只能当出口;要进订阅请粘贴它的分享链接添加",
			ErrNotSubscribable, protocol.Label())
	}
	return nil
}

// ErrOutOfScope 表示这条外部代理不允许在这台机器上使用(可用范围不含它)。
var ErrOutOfScope = errors.New("这条外部代理不在这台机器的可用范围内")

// Queryer 是 *sql.DB 与 *sql.Tx 共有的那两个方法。
type Queryer interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// NodeScope 返回一条外部代理的可用机器(空 = 不限)。
func (s *Store) NodeScope(ctx context.Context, id int64) ([]int64, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT node_id FROM external_proxy_node_scope WHERE external_proxy_id = ? ORDER BY node_id`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]int64, 0)
	for rows.Next() {
		var n int64
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// NodeScopes 一次读出全部外部代理的可用范围(列表页用)。
func (s *Store) NodeScopes(ctx context.Context) (map[int64][]int64, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT external_proxy_id, node_id FROM external_proxy_node_scope ORDER BY external_proxy_id, node_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[int64][]int64)
	for rows.Next() {
		var p, n int64
		if err := rows.Scan(&p, &n); err != nil {
			return nil, err
		}
		out[p] = append(out[p], n)
	}
	return out, rows.Err()
}

// SetNodeScope 整体换掉一条外部代理的可用范围。空列表 = 不限。
//
// 收窄范围之前先查有没有范围外的机器正在用它(多出口、链式出口、转发落地)—— 有就拒绝并点名,
// 不悄悄让那些出口在下一次下发时渲染失败:报错会落在另一台机器的部署记录里,而管理员改的是这一行。
func (s *Store) SetNodeScope(ctx context.Context, id int64, nodeIDs []int64) error {
	if _, err := s.Get(ctx, id); err != nil {
		return err
	}
	ids := uniqueSorted(nodeIDs)
	for _, n := range ids {
		var ok int
		err := s.db.QueryRowContext(ctx,
			`SELECT 1 FROM nodes WHERE id = ? AND deleted_at IS NULL`, n).Scan(&ok)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("机器 %d 不存在或已删除", n)
		}
		if err != nil {
			return err
		}
	}
	if len(ids) > 0 {
		users, err := UsersOutsideScope(ctx, s.db, id, ids)
		if err != nil {
			return err
		}
		if len(users) > 0 {
			return fmt.Errorf("%w:范围外还有机器在用它(%s),先改掉那些出口", ErrOutOfScope, strings.Join(users, "、"))
		}
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM external_proxy_node_scope WHERE external_proxy_id = ?`, id); err != nil {
		return err
	}
	for _, n := range ids {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO external_proxy_node_scope (external_proxy_id, node_id) VALUES (?, ?)`, id, n); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// UsableOnNode 回答「这条外部代理能不能在这台机器上用」(当出口、链式落地或转发落地)。
// q 可以是事务:调用方在保存出口的同一个事务里问。
func UsableOnNode(ctx context.Context, q Queryer, externalID, nodeID int64) (bool, error) {
	var total, hit int
	err := q.QueryRowContext(ctx, `
		SELECT COUNT(*), COALESCE(SUM(CASE WHEN node_id = ? THEN 1 ELSE 0 END), 0)
		  FROM external_proxy_node_scope WHERE external_proxy_id = ?`, nodeID, externalID).Scan(&total, &hit)
	if err != nil {
		return false, err
	}
	return total == 0 || hit > 0, nil
}

// UsersOutsideScope 列出在范围外的机器上引用这条外部代理的入口(名字,给报错用)。
func UsersOutsideScope(ctx context.Context, q Queryer, externalID int64, scope []int64) ([]string, error) {
	in := make(map[int64]bool, len(scope))
	for _, n := range scope {
		in[n] = true
	}
	rows, err := q.QueryContext(ctx, `
		SELECT n.id, n.name, i.display_name FROM inbound_egresses e
		  JOIN node_inbounds i ON i.id = e.inbound_id AND i.deleted_at IS NULL
		  JOIN nodes n ON n.id = i.node_id AND n.deleted_at IS NULL
		 WHERE e.kind = 'EXTERNAL' AND e.target_external_id = ?
		UNION ALL
		SELECT n.id, n.name, i.display_name FROM node_inbounds i
		  JOIN nodes n ON n.id = i.node_id AND n.deleted_at IS NULL
		 WHERE i.deleted_at IS NULL AND i.chain_target_kind = 'EXTERNAL' AND i.chain_target_external_id = ?
		UNION ALL
		SELECT n.id, n.name, m.display_name FROM node_mieru_inbounds m
		  JOIN nodes n ON n.id = m.node_id AND n.deleted_at IS NULL
		 WHERE m.deleted_at IS NULL AND m.chain_target_kind = 'EXTERNAL' AND m.chain_target_external_id = ?
		UNION ALL
		SELECT n.id, n.name, r.display_name FROM node_relays r
		  JOIN nodes n ON n.id = r.node_id AND n.deleted_at IS NULL
		 WHERE r.deleted_at IS NULL AND r.target_kind = 'EXTERNAL' AND r.target_external_id = ?`,
		externalID, externalID, externalID, externalID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]string, 0)
	for rows.Next() {
		var nodeID int64
		var nodeName, entry string
		if err := rows.Scan(&nodeID, &nodeName, &entry); err != nil {
			return nil, err
		}
		if !in[nodeID] {
			out = append(out, nodeName+" / "+entry)
		}
	}
	return out, rows.Err()
}

func uniqueSorted(ids []int64) []int64 {
	seen := make(map[int64]bool, len(ids))
	out := make([]int64, 0, len(ids))
	for _, id := range ids {
		if id > 0 && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}
