package httpapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/litebox/litebox/internal/audit"
	"github.com/litebox/litebox/internal/externalproxy"
	"github.com/litebox/litebox/internal/node"
	"github.com/litebox/litebox/internal/singbox"
	"github.com/litebox/litebox/internal/subscription"
)

// 共享入站多出口(v23.5)的接口:入口的出口列表、外部代理的 sing-box 出站 JSON 导入与可用范围。
const (
	actionInboundEgresses = "inbound.egresses"
	actionProxyImportJSON = "external_proxy.import_json"
	actionProxyScope      = "external_proxy.set_scope"
)

func (s *Server) writeEgressError(w http.ResponseWriter, err error, fallback string) {
	switch {
	case errors.Is(err, node.ErrEgressInUse):
		writeError(w, http.StatusConflict, err.Error())
	case errors.Is(err, node.ErrEgressNotFound):
		writeError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, node.ErrMultiEgress), errors.Is(err, externalproxy.ErrOutOfScope):
		writeError(w, http.StatusBadRequest, err.Error())
	default:
		s.writeInboundError(w, err, fallback)
	}
}

func (s *Server) egressesView(ctx context.Context, id int64) (map[string]any, error) {
	in, err := s.nodes.Store().GetInbound(ctx, id)
	if err != nil {
		return nil, err
	}
	items, err := s.nodes.Store().Egresses(ctx, id)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"inbound_id":    in.ID,
		"mode":          in.EgressMode,
		"deployed_mode": in.DeployedEgressMode,
		"protocol":      in.Protocol,
		// 能不能开多出口由 singbox.MultiEgressBlock 一处回答,前端不按协议名自己判。
		"multi_supported": singbox.MultiEgressBlock(in.Protocol, in.SnellSharedPSK) == "",
		"multi_reason":    singbox.MultiEgressBlock(in.Protocol, in.SnellSharedPSK),
		"has_fixed_chain": in.ChainTargetKind.Enabled(),
		"max_egresses":    node.MaxEgressesPerInbound,
		"items":           items,
	}, nil
}

func (s *Server) handleListEgresses(w http.ResponseWriter, r *http.Request) {
	id, ok := s.inboundIDFromPath(w, r)
	if !ok {
		return
	}
	view, err := s.egressesView(r.Context(), id)
	if err != nil {
		s.writeEgressError(w, err, "查询出口失败")
		return
	}
	writeJSON(w, http.StatusOK, view)
}

type egressesRequest struct {
	// Mode 留空表示保持原模式。
	Mode     string             `json:"mode"`
	Egresses []node.EgressInput `json:"egresses"`
	// ReplaceChain 为真时,配着固定出口(链式)的入口可以直接切到多出口(同一个事务里解除链式去向)。
	ReplaceChain bool `json:"replace_chain"`
}

// handleSaveEgresses 整体保存一个入口的出口模式与出口列表。不自动部署 —— 部署会重启 sing-box,
// 踢掉这台机器上全部入口的在线连接,与入口的增删改同档,由管理员挑时机。
func (s *Server) handleSaveEgresses(w http.ResponseWriter, r *http.Request) {
	id, ok := s.inboundIDFromPath(w, r)
	if !ok {
		return
	}
	var req egressesRequest
	if err := decodeJSON(r, &req); err != nil {
		badRequest(w, err)
		return
	}
	var mode singbox.EgressMode
	if strings.TrimSpace(req.Mode) != "" {
		m, err := singbox.ParseEgressMode(req.Mode)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		mode = m
	}
	if req.Egresses == nil {
		req.Egresses = []node.EgressInput{}
	}
	effect, err := s.nodes.Store().ApplyEgressesWith(r.Context(), id, mode, req.Egresses,
		node.ApplyEgressOptions{ReplaceFixedChain: req.ReplaceChain})
	if err != nil {
		s.writeEgressError(w, err, "保存出口失败")
		return
	}
	in, err := s.nodes.Store().GetInbound(r.Context(), id)
	if err != nil {
		s.writeEgressError(w, err, "保存出口失败")
		return
	}
	s.auditEgresses(r, in, effect.Changes)
	view, err := s.egressesView(r.Context(), id)
	if err != nil {
		s.writeEgressError(w, err, "查询出口失败")
		return
	}
	view["needs_deploy"] = effect.NeedsDeploy
	view["changes"] = effect.Changes
	writeJSON(w, http.StatusOK, view)
}

func (s *Server) auditEgresses(r *http.Request, in *node.Inbound, changes []string) {
	detail := "节点 " + in.NodeName + " 的入口 " + in.DisplayName + ":"
	if len(changes) == 0 {
		detail += "无实际变更"
	} else {
		detail += strings.Join(changes, ";")
	}
	admin := adminFromContext(r.Context())
	s.audit.Record(r.Context(), audit.Entry{
		AdminUserID: &admin.ID, Action: actionInboundEgresses,
		TargetType: "inbound", TargetID: strconv.FormatInt(in.ID, 10),
		Detail: detail, ClientIP: clientIP(r, s.trustProxy), Succeeded: true,
	})
}

// importJSONRequest 是 sing-box 出站 JSON 导入的请求。
type importJSONRequest struct {
	Content string `json:"content"`
	// Commit 为假时只预览,一个字节都不写。
	Commit bool  `json:"commit"`
	Select []int `json:"select"`
	// NodeScope 非 null 时把导入(新建与更新)的外部代理的可用范围设成它;空数组 = 不限。
	NodeScope *[]int64 `json:"node_scope"`
	// AttachInboundID 非 0 时导入完把它们加进这个入口的出口列表(direct 行变成直连出口),已有的不重复加。
	AttachInboundID int64 `json:"attach_inbound_id"`
}

// handleImportProxiesJSON 预览或提交 sing-box 出站 JSON 导入。
//
// 预览与提交走同一个解析与比对(服务端重新解析,不信任前端回传的结论)。凭据不进响应、不进审计。
func (s *Server) handleImportProxiesJSON(w http.ResponseWriter, r *http.Request) {
	var req importJSONRequest
	if err := decodeJSON(r, &req); err != nil {
		badRequest(w, err)
		return
	}
	store := s.external.Store()
	if !req.Commit {
		rows, err := store.PreviewJSON(r.Context(), []byte(req.Content))
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"rows": rows})
		return
	}
	var attach *node.Inbound
	if req.AttachInboundID > 0 {
		in, err := s.nodes.Store().GetInbound(r.Context(), req.AttachInboundID)
		if err != nil {
			s.writeEgressError(w, err, "导入失败")
			return
		}
		attach = in
	}
	opts := externalproxy.ImportOptions{Select: req.Select}
	if req.NodeScope != nil {
		opts.NodeScope = *req.NodeScope
		if opts.NodeScope == nil {
			opts.NodeScope = []int64{}
		}
	}
	end, err := s.importEndSort(r)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取排序失败:"+err.Error())
		return
	}
	opts.EndSort = &end
	results, err := store.CommitJSON(r.Context(), []byte(req.Content), opts)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	created, updated, failed := 0, 0, 0
	for _, res := range results {
		switch {
		case res.Error != "":
			failed++
		case res.Action == externalproxy.ImportCreate:
			created++
		case res.Action == externalproxy.ImportUpdate:
			updated++
			// 地址或认证换了:把它当出口、当落地的机器要重新下发(客户端凭据不变)。
			// 只改了名字或排序时一台机器都不用动:出口的 tag 与派生凭据都按 id 走。
			if res.DefinitionChanged {
				s.nodes.PropagateExternalChange(r.Context(), res.ID)
			}
		}
	}
	admin := adminFromContext(r.Context())
	s.audit.Record(r.Context(), audit.Entry{
		AdminUserID: &admin.ID, Action: actionProxyImportJSON, TargetType: "external_proxy",
		Detail:   fmt.Sprintf("sing-box 出站 JSON 导入:新增 %d、更新 %d、失败 %d", created, updated, failed),
		ClientIP: clientIP(r, s.trustProxy), Succeeded: true,
	})
	resp := map[string]any{"results": results, "created": created, "updated": updated, "failed": failed}
	if attach != nil {
		added, effect, err := s.attachImported(r.Context(), attach, results)
		if err != nil {
			resp["attach_error"] = err.Error()
		} else {
			resp["attached"] = added
			if effect != nil {
				resp["needs_deploy"] = effect.NeedsDeploy
				s.auditEgresses(r, attach, effect.Changes)
			}
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

// importEndSort 是导入的条目排到最后时用的第一个排序值:入口管理与订阅里排在现有全部线路之后。
//
// GLOBAL 方案下外部代理的排序值直接参与全局比较,自建入口是「节点排序号 × 1000 + 入口序号」,
// 所以要越过最后一台机器的整个号段;旧方案下外部代理整块放在一侧,只需排在已有外部代理之后。
// 原来导入的条目一律是 0,在 GLOBAL 方案下排到了所有线路的最前面。
func (s *Server) importEndSort(r *http.Request) (int, error) {
	maxExt, err := s.external.Store().MaxSortOrder(r.Context())
	if err != nil {
		return 0, err
	}
	end := maxExt + 1
	if s.orderScheme(r) == subscription.SchemeGlobal {
		maxNode, err := s.nodes.Store().MaxNodeSortOrder(r.Context())
		if err != nil {
			return 0, err
		}
		if v := (maxNode + 1) * subscription.GlobalStride; v > end {
			end = v
		}
	}
	return end, nil
}

// attachImported 把导入结果加进一个入口的出口列表:已有的去向不重复加,原有出口原样保留。
func (s *Server) attachImported(ctx context.Context, in *node.Inbound, results []externalproxy.ImportResult) (int, *node.EgressEffect, error) {
	cur, err := s.nodes.Store().Egresses(ctx, in.ID)
	if err != nil {
		return 0, nil, err
	}
	inputs := make([]node.EgressInput, 0, len(cur)+len(results))
	hasDirect := false
	hasExt := map[int64]bool{}
	maxSort := 0
	for _, e := range cur {
		enabled := e.Enabled
		inputs = append(inputs, node.EgressInput{ID: e.ID, Kind: e.Kind, TargetInboundID: e.TargetInboundID,
			TargetExternalID: e.TargetExternalID, TargetRelayID: e.TargetRelayID,
			TargetEndpointID: e.TargetAddr.EndpointID, TargetEgressID: e.TargetEgressID,
			DisplayName: e.DisplayName, SortOrder: e.SortOrder, Enabled: &enabled})
		if e.Kind == node.EgressDirect {
			hasDirect = true
		}
		if e.Kind == node.EgressExternal {
			hasExt[e.TargetExternalID] = true
		}
		if e.SortOrder > maxSort {
			maxSort = e.SortOrder
		}
	}
	added := 0
	for _, res := range results {
		if res.Error != "" {
			continue
		}
		switch {
		case res.Action == externalproxy.ImportDirect && !hasDirect:
			maxSort++
			inputs = append(inputs, node.EgressInput{Kind: node.EgressDirect, SortOrder: maxSort})
			hasDirect = true
			added++
		case res.ID > 0 && !hasExt[res.ID]:
			maxSort++
			inputs = append(inputs, node.EgressInput{Kind: node.EgressExternal, TargetExternalID: res.ID, SortOrder: maxSort})
			hasExt[res.ID] = true
			added++
		}
	}
	if added == 0 {
		return 0, nil, nil
	}
	effect, err := s.nodes.Store().SaveEgresses(ctx, in.ID, inputs)
	return added, effect, err
}

// handleSetProxyScope 整体换掉一条外部代理的可用机器范围(空数组 = 不限)。
func (s *Server) handleSetProxyScope(w http.ResponseWriter, r *http.Request) {
	id, ok := s.proxyIDFromPath(w, r)
	if !ok {
		return
	}
	var req struct {
		NodeIDs []int64 `json:"node_ids"`
	}
	if err := decodeJSON(r, &req); err != nil {
		badRequest(w, err)
		return
	}
	store := s.external.Store()
	if err := store.SetNodeScope(r.Context(), id, req.NodeIDs); err != nil {
		if errors.Is(err, externalproxy.ErrOutOfScope) {
			writeError(w, http.StatusConflict, err.Error())
			return
		}
		s.writeProxyError(w, err, "设置可用范围失败")
		return
	}
	p, err := store.Get(r.Context(), id)
	if err != nil {
		s.writeProxyError(w, err, "查询外部代理失败")
		return
	}
	scope := "不限"
	if len(p.NodeScope) > 0 {
		parts := make([]string, 0, len(p.NodeScope))
		for _, n := range p.NodeScope {
			parts = append(parts, strconv.FormatInt(n, 10))
		}
		scope = "仅机器 " + strings.Join(parts, "、")
	}
	admin := adminFromContext(r.Context())
	s.audit.Record(r.Context(), audit.Entry{
		AdminUserID: &admin.ID, Action: actionProxyScope, TargetType: "external_proxy", TargetID: p.Name,
		Detail: "可用范围:" + scope, ClientIP: clientIP(r, s.trustProxy), Succeeded: true,
	})
	writeJSON(w, http.StatusOK, newExternalProxyView(p))
}
