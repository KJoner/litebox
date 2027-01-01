package httpapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/litebox/litebox/internal/audit"
	"github.com/litebox/litebox/internal/chaingraph"
	"github.com/litebox/litebox/internal/node"
	"github.com/litebox/litebox/internal/singbox"
)

// 入站相关的审计动作。
//
// target_type 用 "inbound" 而不是沿用 "node":审计日志要能回答
// 「谁在什么时候动了哪一个入口」,而一台机器上可以有好几个。
const (
	actionInboundCreate = "inbound.create"
	actionInboundUpdate = "inbound.update"
	actionInboundDelete = "inbound.delete"
	actionInboundDest   = "inbound.dest_check"
	actionInboundPSK    = "inbound.rotate_psk"
	actionInboundWGKey  = "inbound.rotate_wg_key"
)

func (s *Server) inboundIDFromPath(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeError(w, http.StatusBadRequest, "入口 ID 非法")
		return 0, false
	}
	return id, true
}

func (s *Server) writeInboundError(w http.ResponseWriter, err error, fallback string) {
	switch {
	case errors.Is(err, node.ErrInboundNotFound):
		writeError(w, http.StatusNotFound, "入口不存在")
	case errors.Is(err, node.ErrNotFound):
		writeError(w, http.StatusNotFound, "节点不存在")
	case errors.Is(err, node.ErrInboundPortConflict):
		writeError(w, http.StatusConflict, err.Error())
	case errors.Is(err, node.ErrInboundNotOnLanding):
		writeError(w, http.StatusBadRequest, err.Error())
	case errors.As(err, new(*node.ReferencedError)):
		writeReferenceOrBadRequest(w, err)
	case errors.Is(err, node.ErrEgressInUse):
		writeError(w, http.StatusConflict, err.Error())
	default:
		writeError(w, http.StatusBadRequest, fallback+":"+err.Error())
	}
}

// inboundRequest 是新增与编辑一个入站的请求体。
//
// 新增与编辑收同一个结构体:两边各写一份的话,某天加了一项只改到一处,
// 表现是"这个值编辑得进去、新建填不进去"这种谁都解释不了的怪事。
type inboundRequest struct {
	DisplayName string `json:"display_name"`
	// Protocol 留空按 VLESS_REALITY;SSMethod 只在 SHADOWSOCKS 下有意义。
	Protocol string `json:"protocol"`
	SSMethod string `json:"ss_method"`
	// 以下四项只在 SNELL 下有意义(V14)。
	//
	// SnellVersion 留 0:新增时用默认版本,编辑时**保持原值** ——
	// 与 AccessTierID 同一个约定。版本没有"跟随"这种状态,
	// 而漏传时归零意味着"这不是 Snell 入站",那会把一个正在服务用户的
	// 入口渲染成另一种东西。
	SnellVersion int `json:"snell_version"`
	// SnellObfsMode 仅版本 5,空串按 none。
	SnellObfsMode string `json:"snell_obfs_mode"`
	// SnellObfsHost 只进客户端配置 —— 服务端没有这个字段,改它不用部署。
	SnellObfsHost string `json:"snell_obfs_host"`
	// SnellV6Mode 仅版本 6,空串按 default。
	SnellV6Mode string `json:"snell_v6_mode"`
	// SnellSharedPSK 为真时这个入口不下发逐用户凭据,所有人共用 psk。
	//
	// 唯一的理由是让 Clash / mihomo 能用 —— 它们的 snell proxy 没有
	// userkey 那一栏。代价:没有分用户流量、撤销一个人要换 psk
	// (所有人一起断)、用户额度对它不生效。共享模式强制版本 5。
	SnellSharedPSK bool `json:"snell_shared_psk"`
	// Unmetered 为真时这个入口的流量不计(V15):用户凭据照旧下发,只是不写
	// name,于是没有计数器 —— 不计入用户额度,也不计入这台机器的周期用量。
	// 与 SnellSharedPSK 同一种约定:漏传 = 关掉,而关掉(计量)是更严的那一档。
	Unmetered bool `json:"unmetered"`
	// TrafficRatePct 是流量倍率(百分比,100 = 1×),null:新增 1×,编辑时保持原值(迁移 0060)。
	TrafficRatePct *int `json:"traffic_rate_pct"`
	// EgressMode 留空:新增 FIXED,编辑时保持原值(v23.5)。出口列表走 /api/inbounds/{id}/egresses。
	EgressMode string `json:"egress_mode"`
	// ListenPort 是节点上 sing-box 真正 bind 的端口;
	// PublicPort 留 0 表示跟随 ListenPort;IPv6PublicPort 留 0 表示跟随 PublicPort。
	ListenPort     int `json:"listen_port"`
	PublicPort     int `json:"public_port"`
	IPv6PublicPort int `json:"ipv6_public_port"`

	// IPv6Enabled 为 null:新增默认开,编辑时保持原值。它决定这个入口在订阅里
	// 要不要多出一条 IPv6 条目 —— 机器没填 IPv6 地址时它没有意义。
	IPv6Enabled *bool `json:"ipv6_enabled"`
	// IPv6DisplayName **空串表示「跟随 IPv4 名字 + -IPV6」,不是「保持原值」**。
	// 清空覆盖值是管理员表达「改回跟随」的唯一方式。
	IPv6DisplayName string `json:"ipv6_display_name"`
	// TCPFastOpen 默认关。它必须两端一致才有意义,所以这一个开关同时控制
	// 入站与订阅里下发给客户端的出站。
	TCPFastOpen bool `json:"tcp_fast_open"`
	// RealityDest 为空时用默认候选目标的第一个(仅 VLESS)。
	RealityDest     string `json:"reality_dest"`
	RealityDestPort int    `json:"reality_dest_port"`
	// 以下五项只在 ANYTLS 下有意义(v24)。tls_mode 留空按 REALITY;证书与私钥留空表示保持原来的
	// (私钥从不回显),自签模式下原来没有证书或 tls_regenerate 为真时由面板生成。
	TLSMode       string `json:"tls_mode"`
	TLSServerName string `json:"tls_server_name"`
	TLSCertPEM    string `json:"tls_cert_pem"`
	TLSKeyPEM     string `json:"tls_key_pem"`
	TLSRegenerate bool   `json:"tls_regenerate"`
	// 以下四项只在 WIREGUARD 下有意义(v25)。null:新增取默认(预共享密钥开、MTU 自动、内置 DNS、不下发 IPv6 隧道地址),
	// 编辑时保持原值。服务端密钥对由面板生成,不收上传,换钥走 /rotate-wg-key。
	WGPSK  *bool   `json:"wg_psk"`
	WGMTU  *int    `json:"wg_mtu"`
	WGDNS  *string `json:"wg_dns"`
	WGIPv6 *bool   `json:"wg_ipv6"`
	// AccessTierID 为 0:新增落到普通组,编辑时**保持原值** ——
	// 漏传把 VIP 入口降成普通组等于给全体用户开门,而且不报错。
	AccessTierID int64 `json:"access_tier_id"`
	SortOrder    int   `json:"sort_order"`
	// SubscriptionEnabled / Enabled 为 null:新增默认开,编辑时保持原值。
	SubscriptionEnabled *bool  `json:"subscription_enabled"`
	Enabled             *bool  `json:"enabled"`
	PublicRemark        string `json:"public_remark"`
}

func (req inboundRequest) params() node.InboundParams {
	return node.InboundParams{
		DisplayName:         strings.TrimSpace(req.DisplayName),
		Protocol:            strings.TrimSpace(req.Protocol),
		SSMethod:            strings.TrimSpace(req.SSMethod),
		SnellVersion:        req.SnellVersion,
		SnellObfsMode:       strings.TrimSpace(req.SnellObfsMode),
		SnellObfsHost:       strings.TrimSpace(req.SnellObfsHost),
		SnellV6Mode:         strings.TrimSpace(req.SnellV6Mode),
		SnellSharedPSK:      req.SnellSharedPSK,
		Unmetered:           req.Unmetered,
		TrafficRatePct:      req.TrafficRatePct,
		EgressMode:          strings.TrimSpace(req.EgressMode),
		ListenPort:          req.ListenPort,
		PublicPort:          req.PublicPort,
		IPv6PublicPort:      req.IPv6PublicPort,
		IPv6Enabled:         req.IPv6Enabled,
		IPv6DisplayName:     strings.TrimSpace(req.IPv6DisplayName),
		TCPFastOpen:         req.TCPFastOpen,
		RealityDest:         strings.TrimSpace(req.RealityDest),
		RealityDestPort:     req.RealityDestPort,
		TLSMode:             strings.TrimSpace(req.TLSMode),
		TLSServerName:       strings.TrimSpace(req.TLSServerName),
		TLSCertPEM:          req.TLSCertPEM,
		TLSKeyPEM:           req.TLSKeyPEM,
		TLSRegenerate:       req.TLSRegenerate,
		WGPSK:               req.WGPSK,
		WGMTU:               req.WGMTU,
		WGDNS:               req.WGDNS,
		WGIPv6:              req.WGIPv6,
		AccessTierID:        req.AccessTierID,
		SortOrder:           req.SortOrder,
		SubscriptionEnabled: req.SubscriptionEnabled,
		Enabled:             req.Enabled,
		PublicRemark:        strings.TrimSpace(req.PublicRemark),
	}
}

func (s *Server) handleListNodeInbounds(w http.ResponseWriter, r *http.Request) {
	id, ok := s.nodeIDFromPath(w, r)
	if !ok {
		return
	}
	items, err := s.nodes.Store().InboundsForNode(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "查询入口失败")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

// inboundExitRequest 是新增入口时一并写入的出口(入口表单的「出口设置」)。
//
// 出口在建入口的同一步写进库,不先建成直连再改:中间那段时间里任何一次顺带触发的下发都会把新入口
// 按直连推上节点,而管理员以为它走的是他选的出口(CHAIN05 禁止的静默回退,与快速组链同一条规矩)。
// 只写库、不下发;写不进去就把刚建的入口删掉,整个新增失败。
type inboundExitRequest struct {
	// Mode:DIRECT(或空)/ NEXT_HOP(单出口,链到一个下一跳)/ MULTI(多出口)/ LINEAR(多跳)。
	Mode     string             `json:"mode"`
	NextHop  *node.NextHop      `json:"next_hop"`
	Egresses []node.EgressInput `json:"egresses"`
	// Linear 与 /api/chains/linear 的请求体相同,只是 hops[0] 留 0 —— 那是正在新建的这个入口。
	Linear *node.LinearChain `json:"linear"`
}

// createInboundRequest 是新增入口的请求:入口参数(与编辑同一个结构体)加可选的出口。
type createInboundRequest struct {
	singbox.SnellPSKOptions
	inboundRequest
	Exit *inboundExitRequest `json:"exit"`
}

// applyCreateExit 把新入口的出口写进库;返回 LINEAR 的路径计划(只在多跳时有)。
func (s *Server) applyCreateExit(ctx context.Context, in *node.Inbound, x *inboundExitRequest) (*node.LinearPlan, string, error) {
	switch strings.ToUpper(strings.TrimSpace(x.Mode)) {
	case "", "DIRECT":
		return nil, "", nil
	case "NEXT_HOP":
		if x.NextHop == nil || !x.NextHop.Kind.Enabled() || x.NextHop.ID <= 0 {
			return nil, "", errors.New("请选择出口的下一跳")
		}
		if err := s.nodes.Store().SetChainTarget(ctx, in.ID, *x.NextHop); err != nil {
			return nil, "", err
		}
		return nil, "出口 " + string(x.NextHop.Kind) + "#" + strconv.FormatInt(x.NextHop.ID, 10), nil
	case "MULTI":
		if x.Egresses == nil {
			x.Egresses = []node.EgressInput{}
		}
		if _, err := s.nodes.Store().ApplyEgresses(ctx, in.ID, singbox.EgressMulti, x.Egresses); err != nil {
			return nil, "", err
		}
		return nil, "多出口 " + strconv.Itoa(len(x.Egresses)) + " 个", nil
	case "LINEAR":
		if x.Linear == nil || len(x.Linear.Hops) == 0 || x.Linear.Hops[0] != 0 {
			return nil, "", errors.New("多跳路径的第一跳必须留给新建的入口(hops[0] = 0)")
		}
		c := *x.Linear
		c.EntryKind = "SINGBOX"
		c.Hops = append([]int64{in.ID}, c.Hops[1:]...)
		plan, err := s.nodes.Store().SetChainPath(ctx, c)
		if err != nil {
			return plan, "", err
		}
		return plan, fmt.Sprintf("多跳 %d 跳,落地 %s #%d", len(c.Hops), c.LandingKind, c.LandingID), nil
	default:
		return nil, "", fmt.Errorf("未知的出口模式 %q", x.Mode)
	}
}

func (s *Server) handleCreateInbound(w http.ResponseWriter, r *http.Request) {
	nodeID, ok := s.nodeIDFromPath(w, r)
	if !ok {
		return
	}
	var req createInboundRequest
	if err := decodeJSON(r, &req); err != nil {
		badRequest(w, err)
		return
	}
	admin := adminFromContext(r.Context())

	in, err := s.nodes.Store().CreateInboundWithPSK(r.Context(), nodeID, req.params(), req.SnellPSKOptions)
	if err != nil {
		s.writeInboundError(w, err, "新增入口失败")
		return
	}
	exitDetail := ""
	var plan *node.LinearPlan
	if req.Exit != nil {
		var exitErr error
		plan, exitDetail, exitErr = s.applyCreateExit(r.Context(), in, req.Exit)
		if exitErr != nil {
			if delErr := s.nodes.Store().DeleteInbound(r.Context(), in.ID); delErr != nil {
				s.logger.Error("新增入口:写出口失败后删除刚建的入口也失败", "inbound", in.ID, "error", delErr)
			}
			if errors.Is(exitErr, node.ErrLinearInvalid) && plan != nil {
				writeJSON(w, http.StatusConflict, map[string]any{
					"error": "多跳路径通不过,入口没有建:" + strings.Join(plan.Problems, ";"), "plan": plan})
				return
			}
			s.writeEgressError(w, exitErr, "出口没写进去,入口没有建")
			return
		}
		// 新入口的出口里可能链到别的入口:那几台机器上的链路凭据要等它们下发才有,与快速组链一样由
		// 「按顺序下发」(或管理员逐台下发、就绪检查拦住顺序反了的)完成,这里不自动下发。
		if in, err = s.nodes.Store().GetInbound(r.Context(), in.ID); err != nil {
			s.writeInboundError(w, err, "新增入口失败")
			return
		}
	}
	// 新增入站【不自动部署】:它会重启 sing-box 踢掉这台机器上全部在线连接,
	// 而管理员刚做的事情是"加一个入口",他多半还要接着配等级与握手目标。
	// 与协议变更同档 —— 可用性问题交给管理员挑时机,安全问题才自动下发。
	detail := "节点 " + in.NodeName + " 新增入口 " + in.DisplayName +
		"(" + string(in.Protocol) + ",主机端口 " + strconv.Itoa(in.ListenPort) + ")"
	if exitDetail != "" {
		detail += "," + exitDetail
	}
	s.audit.Record(r.Context(), audit.Entry{
		AdminUserID: &admin.ID, Action: actionInboundCreate,
		TargetType: "inbound", TargetID: strconv.FormatInt(in.ID, 10),
		Detail: detail, ClientIP: clientIP(r, s.trustProxy), Succeeded: true,
	})
	resp := map[string]any{"inbound": in, "needs_deploy": true}
	if plan != nil {
		resp["linear_plan"] = plan
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleUpdateInbound(w http.ResponseWriter, r *http.Request) {
	id, ok := s.inboundIDFromPath(w, r)
	if !ok {
		return
	}
	var req inboundRequest
	if err := decodeJSON(r, &req); err != nil {
		badRequest(w, err)
		return
	}
	admin := adminFromContext(r.Context())

	in, effect, err := s.nodes.Store().UpdateInbound(r.Context(), id, req.params())
	if err != nil {
		s.writeInboundError(w, err, "修改入口失败")
		return
	}

	// 等级变了意味着这个入口上该有的用户集合变了,立刻标脏。
	// 与端口/协议变更不同,这里没有任何需要管理员挑时机的外部依赖,
	// 而拖着不部署等于权限没真正收回 —— 被移出的用户凭据还留在节点上。
	if effect.TierChanged && s.users != nil {
		s.users.SyncNode(in.NodeID)
	}
	// 这个入口作为【落地】被别人依赖时,把下游的中转主机一并标脏。
	//
	// 判据比 NeedsDeploy 宽:公网端口不进本机配置(改了它重启 sing-box
	// 没有意义),但它正是中转主机 proxy_pass 的目标。
	// 不传播的表现是中转机把流量转到一个没人监听的端口,
	// **而面板上两台机器都显示正常**。
	if effect.NeedsDeploy || effect.SubscriptionChanged {
		s.nodes.PropagateInboundChange(r.Context(), in.ID)
	}

	detail := "节点 " + in.NodeName + " 的入口 " + in.DisplayName + ":" +
		strings.Join(effect.Changes, ";")
	if len(effect.Changes) == 0 {
		detail = "节点 " + in.NodeName + " 的入口 " + in.DisplayName + ":无实际变更"
	}
	s.audit.Record(r.Context(), audit.Entry{
		AdminUserID: &admin.ID, Action: actionInboundUpdate,
		TargetType: "inbound", TargetID: strconv.FormatInt(id, 10),
		Detail:   detail,
		ClientIP: clientIP(r, s.trustProxy), Succeeded: true,
	})
	writeJSON(w, http.StatusOK, map[string]any{
		"inbound":      in,
		"needs_deploy": effect.NeedsDeploy || effect.TierChanged,
	})
}

// handleRotateInboundPSK 给 Snell 入口换一把新 psk 并立刻标脏下发(R04)。
//
// 这是共享凭据入口上真正收回凭据的办法,所以与改等级同档:立刻下发,不等管理员挑时机 ——
// 拖着不下发,被移出的人手里的旧 psk 就一直能用。审计只写「换了」,不写 psk 本身。
func (s *Server) handleRotateInboundPSK(w http.ResponseWriter, r *http.Request) {
	id, ok := s.inboundIDFromPath(w, r)
	if !ok {
		return
	}
	var options singbox.SnellPSKOptions
	if !decodeOptionalJSON(w, r, &options) {
		return
	}
	in, err := s.nodes.Store().RotateSnellPSKWithOptions(r.Context(), id, options)
	if err != nil {
		switch {
		case errors.Is(err, node.ErrNotSnellInbound):
			writeError(w, http.StatusBadRequest, err.Error())
		default:
			s.writeInboundError(w, err, "轮换 psk 失败")
		}
		return
	}
	if s.users != nil {
		s.users.SyncNode(in.NodeID)
	}
	s.nodes.PropagateInboundChange(r.Context(), in.ID)
	admin := adminFromContext(r.Context())
	mode := "逐用户凭据"
	if in.SnellSharedPSK {
		mode = "共享凭据"
	}
	s.audit.Record(r.Context(), audit.Entry{
		AdminUserID: &admin.ID, Action: actionInboundPSK,
		TargetType: "inbound", TargetID: strconv.FormatInt(id, 10),
		Detail:   "节点 " + in.NodeName + " 的 Snell 入口 " + in.DisplayName + "(" + mode + ")换了新 psk,旧 psk 下发后作废",
		ClientIP: clientIP(r, s.trustProxy), Succeeded: true,
	})
	writeJSON(w, http.StatusOK, map[string]any{"inbound": in, "auto_deploy": true})
}

// handleRotateInboundWGKey 给 WireGuard 入口换一对服务端密钥并立刻标脏下发(v25)。
//
// 用户各自的密钥与预共享密钥由用户凭据和入口 id 派生,不跟着变;变的是每份配置里的服务端公钥 ——
// 所以换了之后这个入口的全部用户都要重新拉一次配置。与轮换 Snell psk 同档:这是收回凭据的动作,不等管理员挑时机。
func (s *Server) handleRotateInboundWGKey(w http.ResponseWriter, r *http.Request) {
	id, ok := s.inboundIDFromPath(w, r)
	if !ok {
		return
	}
	in, err := s.nodes.Store().RotateWGKey(r.Context(), id)
	if err != nil {
		if errors.Is(err, node.ErrNotWireGuardInbound) {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		s.writeInboundError(w, err, "更换服务端密钥失败")
		return
	}
	if s.users != nil {
		s.users.SyncNode(in.NodeID)
	}
	s.nodes.PropagateInboundChange(r.Context(), in.ID)
	admin := adminFromContext(r.Context())
	s.audit.Record(r.Context(), audit.Entry{
		AdminUserID: &admin.ID, Action: actionInboundWGKey,
		TargetType: "inbound", TargetID: strconv.FormatInt(id, 10),
		Detail:   "节点 " + in.NodeName + " 的 WireGuard 入口 " + in.DisplayName + " 换了服务端密钥,下发后旧配置全部作废",
		ClientIP: clientIP(r, s.trustProxy), Succeeded: true,
	})
	writeJSON(w, http.StatusOK, map[string]any{"inbound": in, "auto_deploy": true})
}

// handleDeleteInbound 软删除一个入口。
//
// **不自动部署。** 删掉这一行之后,那个入站在节点上仍然跑着,用户照常能连 ——
// 直到下一次部署。这是刻意的:自动部署会重启 sing-box,把这台机器上
// 【全部入口】的在线连接一起踢掉,而管理员做的只是撤掉其中一个。
// 界面上要写明"下次部署后生效"。
func (s *Server) handleDeleteInbound(w http.ResponseWriter, r *http.Request) {
	id, ok := s.inboundIDFromPath(w, r)
	if !ok {
		return
	}
	in, err := s.nodes.Store().GetInbound(r.Context(), id)
	if err != nil {
		s.writeInboundError(w, err, "删除入口失败")
		return
	}
	admin := adminFromContext(r.Context())

	// 还有入口把它当下一跳:拒绝并说清是谁(v23.3)。删掉之后它们要么渲染不出来,要么被悄悄改成直连。
	if err := s.nodes.Store().CheckEntryDeletable(r.Context(), chaingraph.Ref{Kind: chaingraph.KindSingBox, ID: id}); err != nil {
		s.writeInboundError(w, err, "删除入口失败")
		return
	}
	if err := s.nodes.Store().DeleteInbound(r.Context(), id); err != nil {
		s.writeInboundError(w, err, "删除入口失败")
		return
	}
	// 指向它的中转主机现在指着一个不存在的落地,必须一并标脏 ——
	// 不做的话它们的配置渲染不出来,状态一律变「未知」,
	// 而管理员看不出跟刚才删的那个入口有什么关系。
	s.nodes.PropagateInboundChange(r.Context(), id)

	s.audit.Record(r.Context(), audit.Entry{
		AdminUserID: &admin.ID, Action: actionInboundDelete,
		TargetType: "inbound", TargetID: strconv.FormatInt(id, 10),
		Detail:   "节点 " + in.NodeName + " 删除入口 " + in.DisplayName,
		ClientIP: clientIP(r, s.trustProxy), Succeeded: true,
	})
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true, "needs_deploy": true})
}

// handleApplyInboundDest 实测握手目标并在通过后写入这个入口。
//
// 不通过时拒绝保存:把一个用不了的目标固化进配置,表现是客户端连不上
// 而节点上一切正常(REALITY 要求目标返回的每个 TLS 记录 ≤ 8192 字节,
// 超限时握手静默失败)。
func (s *Server) handleApplyInboundDest(w http.ResponseWriter, r *http.Request) {
	id, ok := s.inboundIDFromPath(w, r)
	if !ok {
		return
	}
	var req struct {
		Dest string `json:"dest"`
		Port int    `json:"port"`
	}
	if err := decodeJSON(r, &req); err != nil {
		badRequest(w, err)
		return
	}
	admin := adminFromContext(r.Context())

	result, err := s.nodes.ApplyHandshakeDest(r.Context(), id, strings.TrimSpace(req.Dest), req.Port)
	detail := result.Server
	if err != nil {
		detail += ";" + err.Error()
	}
	s.audit.Record(r.Context(), audit.Entry{
		AdminUserID: &admin.ID, Action: actionInboundDest,
		TargetType: "inbound", TargetID: strconv.FormatInt(id, 10),
		Detail: detail, ClientIP: clientIP(r, s.trustProxy), Succeeded: err == nil,
	})
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"result": result, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"result": result})
}
