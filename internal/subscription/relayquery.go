package subscription

import (
	"context"
	"fmt"

	"github.com/litebox/litebox/internal/access"
	"github.com/litebox/litebox/internal/externalproxy"
	"github.com/litebox/litebox/internal/singbox"
)

// relaysFor 返回该用户订阅中应当出现的中转线路。
//
// 归属关系走 access.EffectiveRelaysView —— 它已经把"用户在落地上确实有凭据"
// 这一层包含进去了(迁移 0018),这里不再重复判断。重复判断迟早分叉,
// 而分叉的表现是用户在订阅里看得见这条线路、连上去握手直接被拒,
// 还跨了两台机器,排查的人会先去查中转主机。
//
// 附加过滤条件:
//   - 线路未被软删除、未被停用(enabled)、subscription_enabled 为真;
//   - 中转主机未被软删除、未被禁用。
//
// **刻意不要求中转主机"至少成功部署过一次"。** 自建节点那一条要求
// deployed_config_sha256 非空,是因为没部署过的机器上没有用户凭据;
// 而中转主机上根本不存放任何凭据 —— 凭据在落地那边,那一层由视图管着。
// 拿部署状态去卡中转线路,会让一台刚配好、nginx 还没下发的机器
// 连订阅条目都生成不出来,而管理员看不出为什么。
//
// 落地是外部代理时的到期与禁用由 user_effective_external_proxies 管,
// 与直连的外部代理条目完全一致。
func (s *Service) relaysFor(ctx context.Context, userID int64) ([]PhysicalRelay, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT a.sort_order, a.id, r.sort_order, r.id,
		       r.display_name,
		       a.host, a.sub_ipv4_address, a.ipv6_address,
		       CASE WHEN r.public_port = 0 THEN r.listen_port ELSE r.public_port END,
		       -- IPv6 条目跟随这条规则的公网端口,不再读 nodes.ipv6_proxy_port:
		       -- 那一列已随多入站(迁移 0019)冻结,值搬去了 node_inbounds,
		       -- 而中转主机上根本没有入站。转发规则本身没有 IPv6 端口字段 ——
		       -- nginx 的 listen 是同一个,两个协议栈到达的是同一个 server 块。
		       0,
		       r.engine, t.target_kind,
		       COALESCE(b.deployed_protocol, ''), COALESCE(b.deployed_ss_method, ''),
		       COALESCE(b.deployed_tcp_fast_open, 0),
		       COALESCE(b.ss_password_encrypted, ''),
		       COALESCE(b.reality_dest, ''), COALESCE(b.reality_pubkey, ''),
		       COALESCE(b.reality_short_id, ''),
		       COALESCE(b.id, 0), COALESCE(b.deployed_egress_mode, 'FIXED'),
		       COALESCE(b.deployed_tls_mode, ''), COALESCE(b.deployed_tls_server_name, ''),
		       COALESCE(b.deployed_tls_cert_pem, ''),
		       COALESCE(b.deployed_wg_public_key, ''), COALESCE(b.deployed_wg_psk, 0),
		       COALESCE(b.deployed_wg_mtu, 0), COALESCE(b.wg_dns, ''), COALESCE(b.wg_ipv6, 0),
		       COALESCE(p.protocol, ''), COALESCE(p.params_encrypted, ''),
		       COALESCE(p.raw_uri_encrypted, ''), COALESCE(p.server, '')
		  FROM node_relays r
		  JOIN `+access.EffectiveRelaysView+` er ON er.relay_id = r.id
		  JOIN nodes a ON a.id = r.node_id
		  -- 级联转发(v23.3):协议参数与凭据取沿 RELAY 走到的那条终点转发的落地,地址仍是这条规则自己的。
		  -- 不级联的规则终点就是它自己,结果与原来逐字节相同。
		  JOIN relay_forward_paths fp ON fp.relay_id = r.id
		  JOIN node_relays t ON t.id = fp.terminal_relay_id
		  LEFT JOIN node_inbounds b    ON b.id = t.target_inbound_id
		  LEFT JOIN external_proxies p ON p.id = t.target_external_id
		 WHERE er.proxy_user_id = ?
		   AND r.deleted_at IS NULL
		   AND r.enabled = 1
		   AND r.subscription_enabled = 1
		   AND a.deleted_at IS NULL
		   AND a.status != 'DISABLED'
		 ORDER BY a.sort_order, a.id, r.sort_order, r.id`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	relays := make([]PhysicalRelay, 0)
	for rows.Next() {
		var (
			p                                  PhysicalRelay
			engine, kind                       string
			protocol, ssMethod, ssKeyEnc       string
			tfo                                bool
			realityDest, realityPub, realitySI string
			extProtocol, extParamsEnc, extURI  string
			extServer                          string
			landingID                          int64
			landingMode                        string
			tlsMode, tlsServerName, tlsCert    string
			wgPub, wgDNS                       string
			wgPSK, wgIPv6                      bool
			wgMTU                              int
		)
		if err := rows.Scan(&p.Order.NodeSort, &p.Order.NodeID, &p.Order.Sort, &p.Order.ID,
			&p.DisplayName, &p.Host, &p.SubIPv4Address, &p.IPv6Address,
			&p.Port, &p.IPv6Port,
			&engine, &kind, &protocol, &ssMethod, &tfo, &ssKeyEnc,
			&realityDest, &realityPub, &realitySI,
			&landingID, &landingMode,
			&tlsMode, &tlsServerName, &tlsCert,
			&wgPub, &wgPSK, &wgMTU, &wgDNS, &wgIPv6,
			&extProtocol, &extParamsEnc, &extURI, &extServer); err != nil {
			return nil, err
		}
		// 种类要在 Scan **之后**定:engine 是扫出来的。原来写在前面,
		// realm 线路一律被当成 nginx 排 —— 同一台机器上 sort_order 相同的
		// nginx 与 realm 线路会按 id 而不是按种类排,与前端的判据分叉。
		p.Order.Kind = OrderRelay
		if engine == "REALM" {
			p.Order.Kind = OrderRealm
		}

		switch kind {
		case "INBOUND":
			landing := &RelayNodeLanding{
				InboundID:        landingID,
				MultiEgress:      singbox.EgressMode(landingMode) == singbox.EgressMulti,
				TCPFastOpen:      tfo,
				RealityDest:      realityDest,
				RealityPublicKey: realityPub,
				RealityShortID:   realitySI,
				TLSMode:          singbox.TLSMode(tlsMode),
				TLSServerName:    tlsServerName,
				TLSCertPEM:       tlsCert,
				WGPublicKey:      wgPub,
				WGPSK:            wgPSK,
				WGMTU:            wgMTU,
				WGDNS:            wgDNS,
				WGIPv6:           wgIPv6,
			}
			// 解析失败回落到 VLESS:这一列只由 MarkDeployed 写入,
			// 出现未知值说明库被人手工改过。回落而不是报错,
			// 是因为报错会让整份订阅失败,把用户客户端里的节点全部清空。
			landing.Protocol, _ = singbox.ParseProtocol(protocol)
			landing.SSMethod = singbox.SSMethod(ssMethod)
			if landing.Protocol == singbox.ProtocolShadowsocks && ssKeyEnc != "" {
				if landing.SSServerKey, err = s.cipher.Decrypt(ssKeyEnc); err != nil {
					return nil, fmt.Errorf("解密中转线路 %s 落地的 Shadowsocks 密钥: %w",
						p.DisplayName, err)
				}
			}
			p.Node = landing

		case "EXTERNAL":
			landing := &RelayExternalLanding{
				Protocol: externalproxy.Protocol(extProtocol),
				Server:   extServer,
			}
			if extParamsEnc != "" {
				raw, err := s.cipher.Decrypt(extParamsEnc)
				if err != nil {
					return nil, fmt.Errorf("解密中转线路 %s 落地的参数: %w", p.DisplayName, err)
				}
				if landing.Params, err = externalproxy.ParseParams(raw); err != nil {
					return nil, fmt.Errorf("中转线路 %s: %w", p.DisplayName, err)
				}
			}
			if extURI != "" {
				if landing.RawURI, err = s.cipher.Decrypt(extURI); err != nil {
					return nil, fmt.Errorf("解密中转线路 %s 落地的分享链接: %w", p.DisplayName, err)
				}
			}
			p.External = landing

		default:
			// 落地种类认不出来时跳过这一条,不让整份订阅失败。
			s.logger.Error("中转线路的落地种类无法识别,已跳过",
				"relay", p.DisplayName, "target_kind", kind)
			continue
		}
		relays = append(relays, p)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// 附上每条中转规则的订阅地址条目(V16)。entry_kind 就是引擎(NGINX / REALM),
	// 一条规则只属于一个引擎,所以两次查询按 id 各取各的、合并即可。
	// 中转 endpoint 的「端口 0 = 跟随」跟的是这条规则解析后的公网端口(p.Port,
	// 已由上面的 CASE 落到 listen_port),不需要另存监听端口。
	ids := make([]int64, len(relays))
	hostFor := make(map[int64]string, len(relays))
	for i, r := range relays {
		ids[i] = r.Order.ID
		hostFor[r.Order.ID] = r.Host
	}
	merged := make(map[int64][]Endpoint)
	for _, kind := range []string{"NGINX", "REALM"} {
		eps, err := s.endpointsByEntry(ctx, kind, ids, hostFor)
		if err != nil {
			return nil, err
		}
		for id, e := range eps {
			merged[id] = e
		}
	}
	for i := range relays {
		if e := merged[relays[i].Order.ID]; len(e) > 0 {
			relays[i].Endpoints = e
		}
	}
	// 落地是多出口入口时,这条转发按落地已生效的出口展开(v23.5)。
	var multi []int64
	for _, r := range relays {
		if r.Node != nil && r.Node.MultiEgress {
			multi = append(multi, r.Node.InboundID)
		}
	}
	if len(multi) > 0 {
		egresses, err := s.deployedEgresses(ctx, multi)
		if err != nil {
			return nil, err
		}
		for i := range relays {
			if relays[i].Node != nil && relays[i].Node.MultiEgress {
				relays[i].Node.Egresses = egresses[relays[i].Node.InboundID]
			}
		}
	}
	return ExpandAllRelays(relays), nil
}

// relayEntries 把中转线路转成订阅条目。
//
// 与 entriesFor 同样的容错:单条失败时跳过并记日志,不让整份订阅失败 ——
// 订阅失败会让客户端把已有节点全部清空,而问题可能只出在一条刚加进来的线路上。
func (s *Service) relayEntries(cred Credentials, relays []PhysicalRelay) []orderedEntry {
	entries := make([]orderedEntry, 0, len(relays))
	for _, r := range relays {
		entry, err := EntryForRelay(cred, r)
		if err != nil {
			s.logger.Error("生成中转订阅条目失败,已跳过该线路",
				"relay", r.DisplayName, "error", err)
			continue
		}
		entries = append(entries, orderedEntry{order: r.Order, entry: entry})
	}
	return entries
}
