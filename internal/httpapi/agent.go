package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"github.com/litebox/litebox/internal/agent"
	"github.com/litebox/litebox/internal/agentproto"
	"github.com/litebox/litebox/internal/audit"
	"github.com/litebox/litebox/internal/nodemem"
)

// 可选节点 Agent(VNext AGENT01–06)。

const (
	actionAgentInstall   = "node.agent_install"
	actionAgentUninstall = "node.agent_uninstall"
	agentReportMaxBytes  = 256 << 10
)

// handleAgentReport 接收节点 Agent 的上报。令牌错、节点对不上一律 401,不说是哪一种 ——
// 这是一个公网可达的接口,区分错误原因只是在帮猜令牌的人。
func (s *Server) handleAgentReport(w http.ResponseWriter, r *http.Request) {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || token == "" {
		writeError(w, http.StatusUnauthorized, "缺少令牌")
		return
	}
	var rep agentproto.Report
	compact := r.Header.Get("Content-Type") == agentproto.MetricsType
	size := agentReportMaxBytes
	if compact {
		size = 8192
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, int64(size)))
	if err == nil {
		if compact {
			var f agentproto.Frame
			err = json.Unmarshal(raw, &f)
			rep = agentproto.Report{Protocol: agentproto.ProtocolVersion, NodeID: f.Node, Frame: &f}
		} else {
			err = json.Unmarshal(raw, &rep)
			if rep.Frame != nil && (rep.Info == nil || len(rep.Samples) != 1) {
				err = agent.ErrProtocol
			}
		}
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, "上报格式不对")
		return
	}
	policy := s.monitorPolicy()
	if addr, err := netip.ParseAddr(clientIP(r, s.trustProxy)); err == nil {
		rep.ObservedIP = addr.String()
	}
	rep.NormalSeconds = policy.Interval
	res, err := s.agent.Store().Accept(r.Context(), token, rep)
	switch {
	case errors.Is(err, agent.ErrBadToken), errors.Is(err, agent.ErrNodeMismatch):
		writeError(w, http.StatusUnauthorized, "令牌无效")
		return
	case errors.Is(err, agent.ErrRegister):
		writeError(w, http.StatusConflict, err.Error())
		return
	case errors.Is(err, agent.ErrProtocol):
		writeError(w, http.StatusBadRequest, err.Error())
		return
	case err != nil:
		s.logger.Error("接收 Agent 上报失败", "node_id", rep.NodeID, "error", err)
		writeError(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	// 有效内存上限顺带记下来(v25):跨过 WireGuard 入站的门槛时由 node 那一层排队重新下发。
	// 失败不影响这批样本 —— 它们已经入库了,回错误只会让 Agent 白重发一遍。
	if compact && rep.Frame.Info != nil {
		rep.MemLimitMB = rep.Frame.Info.LimitMB
		rep.MemLimitSource = rep.Frame.Info.LimitSource
	}
	if rep.MemLimitMB > 0 && s.nodes != nil && (rep.Frame == nil || res.Accepted > 0) {
		if err := s.nodes.NoteMemLimit(r.Context(), rep.NodeID, nodemem.Limit{MB: rep.MemLimitMB, Source: rep.MemLimitSource}); err != nil {
			s.logger.Error("记录节点内存上限失败", "node_id", rep.NodeID, "error", err)
		}
	}
	reply := agentproto.Reply{Accepted: res.Accepted, Handled: res.Handled, IntervalSeconds: s.agent.Interval}
	if rep.Frame != nil || rep.Offer == agentproto.CompactVersion {
		reply.Compact = agentproto.CompactVersion
		reply.IntervalSeconds = policy.Interval
		if policy.Dynamic {
			reply.Watch = s.agent.Store().Watch(rep.NodeID)
		}
	}
	writeJSON(w, http.StatusOK, reply)
}

func (s *Server) handleNodeAgent(w http.ResponseWriter, r *http.Request) {
	id, ok := s.nodeIDFromPath(w, r)
	if !ok {
		return
	}
	if s.agent == nil {
		writeError(w, http.StatusServiceUnavailable, "Agent 未接入")
		return
	}
	st, installed, err := s.agent.Store().Get(r.Context(), id)
	if err != nil {
		s.writeNodeError(w, err, "读取 Agent 状态失败")
		return
	}
	writer, _ := s.agent.Store().Writer(r.Context(), id, 3*time.Duration(s.agent.Interval)*time.Second)
	writeJSON(w, http.StatusOK, map[string]any{
		"installed": installed && st.State != agent.StateRemoved, "status": st,
		// metrics_writer 回答「资源采集此刻由谁写」:AGENT 或 SSH。
		"metrics_writer": map[bool]string{true: "AGENT", false: "SSH"}[writer],
		"min_memory_mb":  agent.MinMemoryMB,
	})
}

func (s *Server) handleNodeAgentInstall(w http.ResponseWriter, r *http.Request) {
	id, ok := s.nodeIDFromPath(w, r)
	if !ok {
		return
	}
	if s.agent == nil {
		writeError(w, http.StatusServiceUnavailable, "Agent 未接入")
		return
	}
	n, err := s.nodes.Store().Get(r.Context(), id)
	if err != nil {
		s.writeNodeError(w, err, "读取节点失败")
		return
	}
	m := agent.Machine{ID: n.ID, Arch: n.Arch, MemTotalMB: n.MemTotalMB}
	if n.MemLimitMB > 0 {
		m.MemTotalMB = min(m.MemTotalMB, n.MemLimitMB)
	}
	if s.hostTraffic != nil {
		if st, _, err := s.hostTraffic.Store().State(r.Context(), id); err == nil {
			m.HostIfacePin = st.IfacePinned
		}
	}
	// 与订阅地址同一个取法(库里的设置优先,回落到配置文件)—— 只读库的话,没在设置页改过站点根的面板
	// 永远装不上 Agent,而订阅那边明明有地址。
	server := s.baseURL(r.Context())
	admin := adminFromContext(r.Context())
	res, err := s.agent.Install(r.Context(), m, server, 30*time.Second)
	detail := strings.Join(res.Steps, ";")
	if err != nil {
		detail += ";" + err.Error()
	}
	s.audit.Record(r.Context(), audit.Entry{
		AdminUserID: &admin.ID, Action: actionAgentInstall, TargetType: "node", TargetID: strconv.FormatInt(id, 10),
		Detail: detail, ClientIP: clientIP(r, s.trustProxy), Succeeded: err == nil,
	})
	if err != nil {
		switch {
		case errors.Is(err, agent.ErrTooSmall), errors.Is(err, agent.ErrUnknownMachine), errors.Is(err, agent.ErrNoServerURL):
			writeJSON(w, http.StatusConflict, map[string]any{"error": err.Error(), "result": res})
		default:
			writeJSON(w, http.StatusOK, map[string]any{"error": err.Error(), "result": res})
		}
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"result": res})
}

func (s *Server) handleNodeAgentUninstall(w http.ResponseWriter, r *http.Request) {
	id, ok := s.nodeIDFromPath(w, r)
	if !ok {
		return
	}
	if s.agent == nil {
		writeError(w, http.StatusServiceUnavailable, "Agent 未接入")
		return
	}
	admin := adminFromContext(r.Context())
	steps, err := s.agent.Uninstall(r.Context(), id)
	detail := strings.Join(steps, ";")
	if err != nil {
		detail += ";" + err.Error()
	}
	s.audit.Record(r.Context(), audit.Entry{
		AdminUserID: &admin.ID, Action: actionAgentUninstall, TargetType: "node", TargetID: strconv.FormatInt(id, 10),
		Detail: detail, ClientIP: clientIP(r, s.trustProxy), Succeeded: err == nil,
	})
	resp := map[string]any{"steps": steps}
	if err != nil {
		resp["error"] = err.Error()
	}
	writeJSON(w, http.StatusOK, resp)
}

type monitorPolicy struct {
	Interval int  `json:"interval"`
	Dynamic  bool `json:"dynamic"`
}

func (s *Server) monitorPolicy() monitorPolicy {
	if p := s.agentPolicy.Load(); p != nil {
		return *p
	}
	return monitorPolicy{agentproto.NormalSeconds, true}
}
func (s *Server) loadMonitorPolicy() {
	if s.settings == nil {
		return
	}
	raw, err := s.settings.Get(context.Background(), "agent_monitor")
	var p monitorPolicy
	if err == nil && json.Unmarshal([]byte(raw), &p) == nil && p.Interval >= 1 && p.Interval <= 60 {
		s.agentPolicy.Store(&p)
	}
}

// 读内存快照和续租共用一次请求。只接受管理员会话，客户端不能指定任意频率。
func (s *Server) handleAgentLive(w http.ResponseWriter, r *http.Request) {
	if s.agent == nil {
		writeError(w, 503, "Agent 未接入")
		return
	}
	var req struct {
		Viewer string  `json:"viewer"`
		IDs    []int64 `json:"ids"`
		Period int     `json:"period"`
		Renew  bool    `json:"renew"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 8192)
	if decodeJSON(r, &req) != nil || req.Viewer == "" || len(req.Viewer) > 80 || len(req.IDs) > 200 {
		writeError(w, 400, "无效的监控请求")
		return
	}
	store := s.agent.Store()
	viewer := strconv.FormatInt(adminFromContext(r.Context()).ID, 10) + "/" + req.Viewer
	if req.Renew && !store.Subscribe(viewer, req.IDs, req.Period) {
		writeError(w, 400, "无效的监控订阅")
		return
	}
	items := make([]agent.Live, 0, len(req.IDs))
	for _, id := range req.IDs {
		if l, ok := store.Latest(id); ok {
			items = append(items, l)
		}
	}
	writeJSON(w, 200, map[string]any{"items": items})
}
