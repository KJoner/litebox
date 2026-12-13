package node

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/litebox/litebox/internal/chaingraph"
	"github.com/litebox/litebox/internal/singbox"
)

// 多出口入口上「链到别的入口」的出口(v23.5)。
//
// 这种出口的链路凭据就是这个入口自己的那一份(chain_code,与固定出口链式同一份):凭据是「这个入口的身份」,
// 与它今天连的是谁无关。认证终点上的用户列表从 inbound_egresses 读到它(chainUsersFor 第四个来源)。
// 同一个入口的两个出口链到同一个终点时,终点上是同一份凭据 —— 那没有问题:两条出站带着同一份凭据到同一个地方。

// srcHop 是一个链式发起方的一个去向。
type srcHop struct {
	// egress 是多出口发起方的出口 id;固定出口发起方为 0。
	egress int64
	hop    *chaingraph.Hop
}

// sourceHops 是一个入口全部的「链到别处」的去向:固定出口就是它自己那一跳;多出口是链到入口或经转发的那几个出口
// (启用着的,或节点上还在生效的 —— 停用到下发之间远端还在用)。
func sourceHops(ctx context.Context, q chaingraph.Queryer, e *chaingraph.Entry) ([]srcHop, error) {
	if e.Kind != chaingraph.KindSingBox || !e.Multi {
		if e.Next == nil {
			return nil, nil
		}
		return []srcHop{{hop: e.Next}}, nil
	}
	rows, err := q.QueryContext(ctx, `
		SELECT id FROM inbound_egresses
		 WHERE inbound_id = ? AND kind IN ('INBOUND', 'RELAY') AND (enabled = 1 OR deployed = 1)
		 ORDER BY id`, e.ID)
	if err != nil {
		return nil, err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]srcHop, 0, len(ids))
	for _, id := range ids {
		h, ok, err := chaingraph.LoadEgressHop(ctx, q, e.ID, id)
		if err != nil {
			return nil, err
		}
		if ok && h != nil {
			out = append(out, srcHop{egress: id, hop: h})
		}
	}
	return out, nil
}

// currentSourceHop 重新读一个发起方此刻的那一跳(转发规则改动之后用)。
func currentSourceHop(ctx context.Context, q chaingraph.Queryer, src hookSource) (*chaingraph.Hop, bool, error) {
	if src.egress != 0 {
		h, ok, err := chaingraph.LoadEgressHop(ctx, q, src.ref.ID, src.egress)
		return h, ok && h != nil, err
	}
	e, err := chaingraph.Load(ctx, q, src.ref)
	if errors.Is(err, chaingraph.ErrNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return e.Next, true, nil
}

// egressHopOf 把一个出口(链到入口或经转发)拼成 chaingraph.Hop。
func egressHopOf(e *Egress) *chaingraph.Hop {
	switch e.Kind {
	case EgressInbound:
		return &chaingraph.Hop{To: chaingraph.Ref{Kind: chaingraph.KindSingBox, ID: e.TargetInboundID},
			Addr: e.TargetAddr, Egress: e.TargetEgressID}
	case EgressRelay:
		return &chaingraph.Hop{To: chaingraph.Ref{Kind: chaingraph.KindNginx, ID: e.TargetRelayID},
			Addr: e.TargetAddr, Egress: e.TargetEgressID}
	}
	return nil
}

// validateChainEgress 校验一个链到入口(直连或经转发)的出口,并把选定的地址与终点出口写回 x。
//
// 与固定出口链式走同一个校验(validateProxyNextHop):落地已部署、协议能当落地、启用、不在同一台机器、
// 不成环、经转发的路径完整、多出口终点选了它的出口。保存时缺链路凭据就在同一个事务里分配。
func (s *Store) validateChainEgress(ctx context.Context, tx *sql.Tx, in *Inbound, x *EgressInput) error {
	src, err := chaingraph.Load(ctx, tx, chaingraph.Ref{Kind: chaingraph.KindSingBox, ID: in.ID})
	if errors.Is(err, chaingraph.ErrNotFound) {
		return ErrInboundNotFound
	}
	if err != nil {
		return err
	}
	hop := NextHop{EndpointID: x.TargetEndpointID, EgressID: x.TargetEgressID}
	switch x.Kind {
	case EgressInbound:
		hop.Kind, hop.ID = ChainTargetInbound, x.TargetInboundID
	case EgressRelay:
		hop.Kind, hop.ID = ChainTargetRelay, x.TargetRelayID
	default:
		return fmt.Errorf("出口种类 %q 不是链式出口", x.Kind)
	}
	// 成环检查从 src 出发:src 是多出口入口,它自己的 Next 为空,沿途走到 src 就是环。
	next, err := s.validateProxyNextHop(ctx, tx, src, hop)
	if err != nil {
		return err
	}
	c := hopColumnsOf(next)
	x.TargetEndpointID = 0
	if ep, ok := c.endpoint.(int64); ok {
		x.TargetEndpointID = ep
	}
	x.TargetEgressID = next.Egress
	return s.ensureChainSecretsTx(ctx, tx, in.ID)
}

// ensureChainSecretsTx 给一个入口分配链路凭据(已经有就不动)。
func (s *Store) ensureChainSecretsTx(ctx context.Context, tx *sql.Tx, inboundID int64) error {
	var code string
	if err := tx.QueryRowContext(ctx, `SELECT chain_code FROM node_inbounds WHERE id = ?`, inboundID).Scan(&code); err != nil {
		return err
	}
	if code != "" {
		return nil
	}
	code, err := nextChainCode(ctx, tx)
	if err != nil {
		return err
	}
	uuidEnc, ssEnc, err := s.newChainSecrets()
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE node_inbounds SET chain_code = ?, chain_uuid_encrypted = ?,
		chain_ss_password_encrypted = ? WHERE id = ?`, code, uuidEnc, ssEnc, inboundID)
	return err
}

// chainEgressOutbound 把一个链到入口的出口解析成出站参数,凭据取这个入口自己的链路凭据。
func (s *Service) chainEgressOutbound(ctx context.Context, in *Inbound, e *Egress) (*singbox.ChainOutbound, *ChainTarget, error) {
	if in.ChainCode == "" {
		return nil, nil, fmt.Errorf("%w:这个入口还没有链路凭据,重新保存一次出口列表", ErrMultiEgress)
	}
	target, err := s.store.resolveHop(ctx, egressHopOf(e))
	if err != nil {
		return nil, nil, err
	}
	out, err := chainOutboundFor(target, in.ChainCode, in.ChainUUID, in.ChainSSPassword)
	if err != nil {
		return nil, nil, err
	}
	return out, target, nil
}

// egressCredRow 是多出口入口的一个链式出口给认证终点带去的那份凭据(还没解密)。
type egressCredRow struct {
	target, egress       int64
	code, uuidEnc, ssEnc string
}

// egressChainCreds 读多出口入口的链式出口,按认证终点(直连或经转发)归到 want 里的落地上。
// 停用到下发之间远端还在用,所以「启用着,或节点上还在生效」的都算。
func (s *Store) egressChainCreds(ctx context.Context, want map[int64]bool) ([]egressCredRow, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT e.id, e.inbound_id, a.chain_code, a.chain_uuid_encrypted, a.chain_ss_password_encrypted
		  FROM inbound_egresses e
		  JOIN node_inbounds a ON a.id = e.inbound_id AND a.deleted_at IS NULL
		 WHERE e.kind IN ('INBOUND', 'RELAY') AND (e.enabled = 1 OR e.deployed = 1)
		   AND a.chain_code != '' AND (a.egress_mode = 'MULTI' OR a.deployed_egress_mode = 'MULTI')
		 ORDER BY e.id`)
	if err != nil {
		return nil, err
	}
	type raw struct {
		egressID, inboundID int64
		row                 egressCredRow
	}
	var list []raw
	for rows.Next() {
		var r raw
		if err := rows.Scan(&r.egressID, &r.inboundID, &r.row.code, &r.row.uuidEnc, &r.row.ssEnc); err != nil {
			rows.Close()
			return nil, err
		}
		list = append(list, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]egressCredRow, 0, len(list))
	for _, r := range list {
		hop, ok, err := chaingraph.LoadEgressHop(ctx, s.db, r.inboundID, r.egressID)
		if err != nil {
			return nil, err
		}
		if !ok || hop == nil {
			continue
		}
		landing, err := authLandingOf(ctx, s.db, hop)
		if err != nil {
			return nil, err
		}
		if landing == 0 || !want[landing] {
			continue
		}
		r.row.target, r.row.egress = landing, hop.Egress
		out = append(out, r.row)
	}
	return out, nil
}
