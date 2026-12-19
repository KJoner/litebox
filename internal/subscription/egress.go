package subscription

import (
	"context"
	"strings"
)

// 多出口入口的订阅展开(v23.5)。
//
// 一个多出口入口在订阅里是「地址条目 × 出口」条节点:同一个地址、同一个端口,凭据按出口派生。
// 只展开【已经生效】的出口(inbound_egresses.deployed = 1)且仍启用着的 —— 新加的出口在下发之前,
// 节点上还没有它的凭据,下发出去就是一条认证被拒的线路;停用的出口立刻退出订阅。

// EgressRef 是展开时要用的一个出口。
type EgressRef struct {
	ID   int64
	Sort int
	// Name 是出口的显示名(管理员填的);空串时按去向名拼。
	Name string
	// TargetName 是去向的名字(外部代理的展示名、「直连」……),Name 为空时用它拼。
	TargetName string
	Seed       string
	// WGSlot 见 EgressCred。
	WGSlot int
}

// EgressEntryName 是一个出口条目在订阅里的名字。**只此一处**,门户与入口页的预览也调它。
//
//   - 出口填了显示名:把地址条目名里打头的入口名换成它(「香港01-IPV6」→「HKT-IPV6」);
//     地址条目自己起了别的名字时接在后面(「<条目名>-<出口名>」)。
//   - 没填:「<地址条目名>-<去向名>」。
func EgressEntryName(endpointName, inboundName string, e EgressRef) string {
	if name := strings.TrimSpace(e.Name); name != "" {
		if inboundName != "" && strings.HasPrefix(endpointName, inboundName) {
			return name + strings.TrimPrefix(endpointName, inboundName)
		}
		return endpointName + "-" + name
	}
	target := strings.TrimSpace(e.TargetName)
	if target == "" {
		target = "出口"
	}
	return endpointName + "-" + target
}

// expandEgresses 把一个入口按地址展开出来的条目再按出口展开。顺序:出口在外、地址在内 ——
// 同一个出口的 IPv4 / IPv6 两条挨在一起,与固定出口入口的样子一致。
func expandEgresses(base []Node, inboundID int64, inboundName string, egresses []EgressRef) []Node {
	out := make([]Node, 0, len(base)*len(egresses))
	for _, e := range egresses {
		for _, b := range base {
			n := b
			n.DisplayName = EgressEntryName(b.DisplayName, inboundName, e)
			n.Egress = &EgressCred{InboundID: inboundID, Seed: e.Seed, WGSlot: e.WGSlot}
			n.Order.EgressSort, n.Order.EgressID = e.Sort, e.ID
			out = append(out, n)
		}
	}
	return out
}

// deployedEgresses 读一批多出口入口上已经生效、仍启用着的出口。
func (s *Service) deployedEgresses(ctx context.Context, inboundIDs []int64) (map[int64][]EgressRef, error) {
	out := make(map[int64][]EgressRef, len(inboundIDs))
	if len(inboundIDs) == 0 {
		return out, nil
	}
	ph := strings.TrimSuffix(strings.Repeat("?,", len(inboundIDs)), ",")
	args := make([]any, len(inboundIDs))
	for i, id := range inboundIDs {
		args[i] = id
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT e.inbound_id, e.id, e.sort_order, e.display_name, e.cred_seed, e.wg_slot, e.kind,
		       COALESCE(NULLIF(x.display_name_override, ''), x.display_name, ''),
		       COALESCE(ti.display_name, ''), COALESCE(r.display_name, '')
		  FROM inbound_egresses e
		  LEFT JOIN external_proxies x ON x.id = e.target_external_id
		  LEFT JOIN node_inbounds ti ON ti.id = e.target_inbound_id
		  LEFT JOIN node_relays r ON r.id = e.target_relay_id
		 WHERE e.inbound_id IN (`+ph+`) AND e.enabled = 1 AND e.deployed = 1
		 ORDER BY e.inbound_id, e.sort_order, e.id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var inbound int64
		var e EgressRef
		var kind, ext, in, relay string
		if err := rows.Scan(&inbound, &e.ID, &e.Sort, &e.Name, &e.Seed, &e.WGSlot, &kind, &ext, &in, &relay); err != nil {
			return nil, err
		}
		switch kind {
		case "DIRECT":
			e.TargetName = "直连"
		case "EXTERNAL":
			e.TargetName = ext
		case "INBOUND":
			e.TargetName = in
		case "RELAY":
			e.TargetName = relay
		}
		out[inbound] = append(out[inbound], e)
	}
	return out, rows.Err()
}
