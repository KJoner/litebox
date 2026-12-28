package httpapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/litebox/litebox/internal/audit"
	"github.com/litebox/litebox/internal/deployment"
	"github.com/litebox/litebox/internal/expiry"
	"github.com/litebox/litebox/internal/node"
	"github.com/litebox/litebox/internal/singbox"
	"github.com/litebox/litebox/internal/subscription"
)

// 节点相关的审计动作。
const (
	actionNodeCreate    = "node.create"
	actionNodeUpdate    = "node.update"
	actionNodeDelete    = "node.delete"
	actionNodeEnable    = "node.enable"
	actionNodeDisable   = "node.disable"
	actionNodeProbe     = "node.probe"
	actionNodeDestCheck = "node.dest_check"
	actionNodeInstall   = "node.install"
	actionNodeUninstall = "node.uninstall"
	actionNodeBootstrap = "node.bootstrap"
	actionNodeDeploy    = "node.deploy"
	actionNodeRestart   = "node.restart"
	actionNodeResetKey  = "node.reset_host_key"
)

func (s *Server) nodeIDFromPath(w http.ResponseWriter, r *http.Request) (int64, bool) {
	raw := r.PathValue("id")
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id <= 0 {
		writeError(w, http.StatusBadRequest, "节点 ID 非法")
		return 0, false
	}
	return id, true
}

// writeNodeError 把节点操作的错误映射为合适的状态码。
func (s *Server) writeNodeError(w http.ResponseWriter, err error, what string) {
	switch {
	case errors.Is(err, node.ErrNotFound):
		writeError(w, http.StatusNotFound, "节点不存在")
	case errors.Is(err, node.ErrNameConflict):
		writeError(w, http.StatusConflict, "节点名称已被占用")
	case errors.Is(err, node.ErrHostKeyPinned):
		writeError(w, http.StatusConflict, err.Error())
	default:
		s.logger.Error(what, "error", err)
		writeError(w, http.StatusBadGateway, err.Error())
	}
}

// nodeView 是节点的对外形态:节点本身 + 几个算出来的字段。
//
// 用嵌套而不是往 node.Node 上加字段:那个结构体逐列对应 nodes 表,
// 加两个不落库的字段进去,下一个人写 scanNode 时就得记住"这两个跳过"。
type nodeView struct {
	*node.Node
	node.NodeConfigStatus
	// UDPTimeout 是这台机器按内存算出来的 UDP 会话超时,空串表示用 sing-box 的默认值。
	//
	// 由后端给而不是让前端按 mem_total_mb 自己推:分档边界只能有一处实现,
	// 各算一遍的话,详情页显示的和真正写进配置的会在某个内存刚好卡在边界上的
	// 节点上分叉,而两边都不报错。与「列表里的周期重置日只渲染后端给的
	// next_reset_at」是同一条规矩。
	UDPTimeout string `json:"udp_timeout"`

	// SubscriptionHost 是这台机器【在订阅里】用的 IPv4 地址:填了
	// sub_ipv4_address 就是它,留空就是管理地址。
	//
	// 回落只有 subscription.SubscriptionIPv4 一处实现,前端渲染这个字段、
	// **不自己写那个 ||** —— 与 udp_timeout、next_reset_at 是同一条规矩。
	// 前端各拼一遍的话,某天回落规则变了只改到后端,表现是面板上显示的
	// 地址与用户客户端里那一条对不上,而两边都不报错;而排查"用户连不上"
	// 的人正是照着面板上这个地址去测的。
	SubscriptionHost string `json:"subscription_host"`

	// AvailableProtocols 是这台机器【现在】能建的入站协议(V14)。
	//
	// 由后端给而不是让前端拿 singbox_version 自己比:判据只能有一处实现
	// (node.ProtocolSupported)。前端各比一遍的话,某天多一种要求更新版本的
	// 协议,那个下拉框会漏掉它,而后端明明支持 ——
	// 与 udp_timeout、subscription_host 是同一条规矩。
	AvailableProtocols []protocolOption `json:"available_protocols"`

	// PendingApplies 是持久化下发队列里这台机器欠着的下发(R05,迁移 0054):PENDING 正在排队、
	// RETRY 节点没被动过、等着自动重试(多半是连不上)、BLOCKED 已经回滚过一次、停下来等人处理。
	// 撤权要等它清空才算落到节点上 —— 界面据此不把「已保存」说成「已生效」。
	PendingApplies []deployment.QueuedApply `json:"pending_applies"`

	// Cloud 是这台机器绑定的云实例(V17),没绑定时是 null —— 前端据此决定
	// 要不要显示「云实例」那一块,不显示一个全是空值的卡片。
	Cloud *cloudNodeView `json:"cloud"`

	// UsesCustomKey 为真表示这个节点单配了一把私钥,而不是用面板专用密钥。
	// 私钥内容从不回显,但"用的是哪一把"要让管理员看得见 —— 编辑表单据此
	// 提示"当前:单配私钥",并给出"改用面板专用密钥"的选项。一把误贴、
	// 解不开的私钥同样会让这里是 true(它能解密、只是不是合法私钥),
	// 那恰恰是需要那个选项去救的情形。
	UsesCustomKey bool `json:"uses_custom_key"`

	// Expiry 是这台机器的供应商到期档案(V20),没接入时为 null。
	Expiry *expiry.View `json:"expiry"`
}

// protocolOption 是入站协议下拉框里的一项。
type protocolOption struct {
	Value string `json:"value"`
	Label string `json:"label"`
	// 以下取自 singbox 的协议能力表(protospec.go),前端据此决定出口设置里能选什么,不按协议名自己判。
	MultiEgress   bool   `json:"multi_egress"`
	ChainLandable bool   `json:"chain_landable"`
	Reality       bool   `json:"reality"`
	Credential    string `json:"credential"`
	// Blocked 非空表示这台机器现在建不了这种入口,内容就是给人看的原因(v25,目前只有 WireGuard 会给)。
	// 前端把这一项置灰并把原因写在协议栏下面;保存时后端照样会再判一次。
	Blocked string `json:"blocked,omitempty"`
}

// availableProtocols 按这台机器上装的 sing-box 版本给出可选协议。
//
// **不把不可选的那些也列出来再置灰。** 置灰的选项要配一句解释,
// 而那句解释在下拉框里没有地方放;管理员看到一个灰的 Snell,
// 只会去猜是不是自己权限不够。真正需要说明的是"怎么才能用上它",
// 那句话放在协议这一栏的下面(表单里),而不是塞进选项本身。
//
// **WireGuard 例外:它始终列出来,不能选时带着原因**(v25)。它有两种建不了的原因(内存低于门槛、这份 sing-box
// 没编进 WireGuard),其中内存那一种是这台机器永远做不到的事 —— 只是不列出来的话,管理员会以为面板没有这个功能。
func availableProtocols(n *node.Node) []protocolOption {
	list := []protocolOption{}
	for _, p := range singbox.InboundProtocols() {
		blocked := node.ProtocolBlock(n, p)
		if blocked != "" && p != singbox.ProtocolWireGuard {
			continue
		}
		c := p.Caps()
		list = append(list, protocolOption{
			Value: string(p), Label: c.Label,
			MultiEgress: c.MultiEgress, ChainLandable: c.ChainLandable, Reality: c.Reality,
			Credential: string(c.Credential), Blocked: blocked,
		})
	}
	return list
}

// newNodeView 是 nodeView 的唯一构造入口 —— 列表与详情各拼一遍的话,
// 加字段时漏掉一处的表现是「列表里有、点进详情就没了」。
func newNodeView(n *node.Node, status node.NodeConfigStatus) nodeView {
	return nodeView{
		Node:               n,
		NodeConfigStatus:   status,
		UDPTimeout:         singbox.UDPTimeoutFor(n.MemTotalMB),
		SubscriptionHost:   subscription.SubscriptionIPv4(n.Host, n.SubIPv4Address),
		AvailableProtocols: availableProtocols(n),
		UsesCustomKey:      n.SSHKey != "",
		PendingApplies:     []deployment.QueuedApply{},
	}
}

func (s *Server) handleListNodes(w http.ResponseWriter, r *http.Request) {
	nodes, err := s.nodes.Store().List(r.Context())
	if err != nil {
		s.logger.Error("查询节点列表失败", "error", err)
		writeError(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}

	status := s.nodes.ConfigStatuses(r.Context(), nodes)
	hosts := make(map[int64]string, len(nodes))
	for _, n := range nodes {
		hosts[n.ID] = n.Host
	}
	clouds := s.cloudViews(r, hosts)
	expiries := s.expiryResolver(r.Context())
	applies := s.pendingApplies(r.Context())
	items := make([]nodeView, 0, len(nodes))
	for _, n := range nodes {
		v := newNodeView(n, status[n.ID])
		v.Cloud = clouds[n.ID]
		if list := applies[n.ID]; list != nil {
			v.PendingApplies = list
		}
		if expiries != nil {
			ev := expiries.View(expiry.KindNode, n.ID, nil)
			v.Expiry = &ev
		}
		items = append(items, v)
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (s *Server) handleGetNode(w http.ResponseWriter, r *http.Request) {
	id, ok := s.nodeIDFromPath(w, r)
	if !ok {
		return
	}
	n, err := s.nodes.Store().Get(r.Context(), id)
	if err != nil {
		s.writeNodeError(w, err, "查询节点失败")
		return
	}
	state, needsDeploy := s.nodes.ConfigStatus(r.Context(), n)
	v := newNodeView(n, node.NodeConfigStatus{State: state, NeedsDeploy: needsDeploy})
	v.Cloud = s.cloudViewFor(r, n.ID, n.Host)
	v.Expiry = s.expiryViewFor(r.Context(), expiry.KindNode, n.ID, nil)
	if list := s.pendingApplies(r.Context())[n.ID]; list != nil {
		v.PendingApplies = list
	}
	writeJSON(w, http.StatusOK, v)
}

// pendingApplies 按机器分组读持久化下发队列。读不到时返回空 —— 这一列是补充信息,
// 不让它把整个节点列表拖成 500;读失败记一行日志。
func (s *Server) pendingApplies(ctx context.Context) map[int64][]deployment.QueuedApply {
	out := map[int64][]deployment.QueuedApply{}
	if s.db == nil {
		return out
	}
	all, err := deployment.NewSQLApplyQueue(s.db).All(ctx)
	if err != nil {
		s.logger.Warn("读取下发队列失败", "error", err)
		return out
	}
	for _, a := range all {
		out[a.NodeID] = append(out[a.NodeID], a)
	}
	return out
}

type createNodeRequest struct {
	// Role 留空按 LANDING(落地)。**只有新建能定,之后不可更改** ——
	// 两个方向的切换都等于"删了重建",而重建会丢掉这台机器的全部历史数据。
	Role string `json:"role"`
	Name string `json:"name"`
	// DisplayName 留空表示与内部名称相同。
	DisplayName string `json:"display_name"`
	SortOrder   int    `json:"sort_order"`
	// Host 是管理地址(SSH 走它)。SubIPv4Address 与 IPv6Address 选填,
	// 只影响订阅 —— 前者留空表示 IPv4 条目跟随 Host。
	Host           string `json:"host"`
	SubIPv4Address string `json:"sub_ipv4_address"`
	IPv6Address    string `json:"ipv6_address"`
	SSHPort        int    `json:"ssh_port"`
	SSHUser        string `json:"ssh_user"`
	SSHKey         string `json:"ssh_key"`
	// TrafficQuotaBytes 为 0 表示不限量,按**主机计费口径**填(VPS 商账单上的数字)。
	// TrafficBillingMode 留空按 EGRESS。
	TrafficQuotaBytes  int64  `json:"traffic_quota_bytes"`
	TrafficResetCycle  string `json:"traffic_reset_cycle"`
	TrafficResetDay    int    `json:"traffic_reset_day"`
	TrafficBillingMode string `json:"traffic_billing_mode"`
	// ProxyPort 是客户端连接的公网端口;ListenPort 是节点上 sing-box 的监听端口,
	// 留空表示无转发,与 ProxyPort 相同。
	ProxyPort  int `json:"proxy_port"`
	ListenPort int `json:"listen_port"`
	APIPort    int `json:"api_port"`
	// IPv6ProxyPort 留 0 表示 IPv6 条目跟随 ProxyPort。
	IPv6ProxyPort int `json:"ipv6_proxy_port"`
	// Protocol 留空按 VLESS_REALITY;SSMethod 只在 SHADOWSOCKS 下有意义,
	// 留空取默认方法。Shadowsocks 节点不要求握手目标,下面两项会被忽略。
	Protocol        string `json:"protocol"`
	SSMethod        string `json:"ss_method"`
	RealityDest     string `json:"reality_dest"`
	RealityDestPort int    `json:"reality_dest_port"`
	// TCPFastOpen 默认关。它必须两端一致才有意义,所以这一个开关同时控制
	// 节点入站与订阅里下发给客户端的出站。
	TCPFastOpen bool `json:"tcp_fast_open"`
	// RootPassword 是节点的登录口令,只用于把面板公钥装进节点的那一次连接,
	// 用完即弃,不落库也不写日志。留空则改用主控本机上的私钥去装。
	RootPassword string `json:"root_password"`
	// EnablePasswordLogin 为真时引导顺带确认节点允许口令登录,不允许就打开它
	// (PasswordAuthentication yes,登录用户是 root 时再加 PermitRootLogin yes)。
	// 不传就是不做:这是放宽别人机器的安全策略,默认值落在保守的那一边,
	// 表单上默认勾选。
	EnablePasswordLogin bool `json:"enable_password_login"`
}

func (s *Server) handleCreateNode(w http.ResponseWriter, r *http.Request) {
	var req createNodeRequest
	if err := decodeJSON(r, &req); err != nil {
		badRequest(w, err)
		return
	}
	admin := adminFromContext(r.Context())

	n, err := s.nodes.Store().Create(r.Context(), node.CreateParams{
		Role:               strings.ToUpper(strings.TrimSpace(req.Role)),
		Name:               strings.TrimSpace(req.Name),
		DisplayName:        strings.TrimSpace(req.DisplayName),
		SortOrder:          req.SortOrder,
		Host:               strings.TrimSpace(req.Host),
		SubIPv4Address:     strings.TrimSpace(req.SubIPv4Address),
		IPv6Address:        strings.TrimSpace(req.IPv6Address),
		SSHPort:            req.SSHPort,
		SSHUser:            strings.TrimSpace(req.SSHUser),
		SSHKey:             req.SSHKey,
		ProxyPort:          req.ProxyPort,
		ListenPort:         req.ListenPort,
		APIPort:            req.APIPort,
		IPv6ProxyPort:      req.IPv6ProxyPort,
		Protocol:           strings.TrimSpace(req.Protocol),
		SSMethod:           strings.TrimSpace(req.SSMethod),
		RealityDest:        strings.TrimSpace(req.RealityDest),
		RealityDestPort:    req.RealityDestPort,
		TCPFastOpen:        req.TCPFastOpen,
		TrafficQuotaBytes:  req.TrafficQuotaBytes,
		TrafficResetCycle:  req.TrafficResetCycle,
		TrafficResetDay:    req.TrafficResetDay,
		TrafficBillingMode: req.TrafficBillingMode,
	})
	if err != nil {
		if errors.Is(err, node.ErrNameConflict) {
			writeError(w, http.StatusConflict, "节点名称已被占用")
			return
		}
		// 参数校验错误直接回显给前端。
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	s.audit.Record(r.Context(), audit.Entry{
		AdminUserID: &admin.ID, Action: actionNodeCreate,
		TargetType: "node", TargetID: strconv.FormatInt(n.ID, 10),
		Detail: "新增节点 " + n.Name, ClientIP: clientIP(r, s.trustProxy), Succeeded: true,
	})

	// 没有单独提供私钥时,立即用一次性口令或本机私钥把面板公钥装进节点。
	//
	// 引导失败不回滚节点记录:失败原因几乎都是地址、口令、sshd 配置这类
	// 需要人来看一眼的问题,把记录删掉只会让管理员重填一遍表单。
	// 节点留在 PENDING,详情页可以单独重试引导。
	response := map[string]any{"node": n}
	if req.SSHKey == "" {
		result, bootErr := s.nodes.Bootstrap(r.Context(), n.ID, node.BootstrapOptions{
			Password: req.RootPassword, EnablePasswordLogin: req.EnablePasswordLogin,
		})
		s.audit.Record(r.Context(), audit.Entry{
			AdminUserID: &admin.ID, Action: actionNodeBootstrap,
			TargetType: "node", TargetID: strconv.FormatInt(n.ID, 10),
			Detail:   bootstrapDetail(result, bootErr),
			ClientIP: clientIP(r, s.trustProxy), Succeeded: bootErr == nil,
		})
		response["bootstrap"] = result
		if bootErr != nil {
			response["bootstrap_error"] = bootErr.Error()
		}
	}
	writeJSON(w, http.StatusCreated, response)
}

// bootstrapDetail 生成审计详情。绝不能把口令写进去 —— 审计日志会被导出、备份。
func bootstrapDetail(result node.BootstrapResult, err error) string {
	if err != nil {
		return "引导失败:" + err.Error()
	}
	detail := "认证方式 " + result.Method + ";" + result.Detail
	// 面板改了别人机器上的 sshd_config,这一条要在审计里一眼看得见,
	// 而不是埋在 Detail 那段话中间 —— 那是这次引导里唯一一个
	// 出了这台机器边界、且事后需要有人知道的动作。
	if result.PubkeyAuthFixed {
		detail = "【已为该节点打开 sshd 公钥认证】" + detail
	}
	// 口令登录同理,而且更要紧:那不是面板自己需要的,是放宽了这台机器的策略。
	if result.PasswordAuthFixed {
		detail = "【已为该节点打开 sshd 口令登录】" + detail
	}
	// 没开成时把完整原因(含节点上采到的诊断)一起记进审计:Detail 里只有第一行,
	// 而排查「为什么面板改不动」要的正是后面那十几行 —— 是哪个文件排在我们前面。
	if result.PasswordAuthError != "" {
		detail += "\n口令登录没能打开的完整原因:" + result.PasswordAuthError
	}
	return detail
}

type bootstrapNodeRequest struct {
	RootPassword string `json:"root_password"`
	// EnablePasswordLogin 与 createNodeRequest 里的同名字段含义相同。
	EnablePasswordLogin bool `json:"enable_password_login"`
}

// handleBootstrapNode 单独重试节点接入引导。
func (s *Server) handleBootstrapNode(w http.ResponseWriter, r *http.Request) {
	id, ok := s.nodeIDFromPath(w, r)
	if !ok {
		return
	}
	var req bootstrapNodeRequest
	if err := decodeJSON(r, &req); err != nil {
		badRequest(w, err)
		return
	}
	admin := adminFromContext(r.Context())

	result, err := s.nodes.Bootstrap(r.Context(), id, node.BootstrapOptions{
		Password: req.RootPassword, EnablePasswordLogin: req.EnablePasswordLogin,
	})
	s.audit.Record(r.Context(), audit.Entry{
		AdminUserID: &admin.ID, Action: actionNodeBootstrap,
		TargetType: "node", TargetID: strconv.FormatInt(id, 10),
		Detail:   bootstrapDetail(result, err),
		ClientIP: clientIP(r, s.trustProxy), Succeeded: err == nil,
	})
	if err != nil {
		s.writeNodeError(w, err, "引导节点失败")
		return
	}
	writeJSON(w, http.StatusOK, result)
}

// handlePanelPublicKey 返回面板专用公钥,供管理员手工安装到节点。
func (s *Server) handlePanelPublicKey(w http.ResponseWriter, r *http.Request) {
	key, err := s.nodes.PanelPublicKey(r.Context())
	if err != nil {
		s.logger.Error("读取面板公钥失败", "error", err)
		writeError(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"public_key": key})
}

type updateNodeRequest struct {
	Name        string `json:"name"`
	DisplayName string `json:"display_name"`
	Host        string `json:"host"`
	// 这两栏留空都表示【清空】,不是"保持原值"。
	// 清空 SubIPv4Address 是"IPv4 条目改回跟随管理地址",清空 IPv6Address 是
	// "把 IPv6 条目从订阅撤下来",两者都是管理员的显式动作,必须表达得出来。
	// 代价是前端每次提交都必须回填它们 —— 漏了就是静默清空。
	SubIPv4Address string `json:"sub_ipv4_address"`
	IPv6Address    string `json:"ipv6_address"`
	SSHPort        int    `json:"ssh_port"`
	SSHUser        string `json:"ssh_user"`
	// SSHKey 留空表示不更换私钥。
	SSHKey string `json:"ssh_key"`
	// ClearSSHKey 为真表示清掉本节点单配的私钥、改用面板专用密钥(救急用,
	// 见 store.UpdateParams.ClearSSHKey)。SSHKey 非空时它被忽略。
	ClearSSHKey bool `json:"clear_ssh_key"`
	// APIPort 是这台机器上 V2Ray API 的回环端口,全部入站共用一个。
	// 代理端口、协议、REALITY 与 TFO 已经是【入站】的属性,走 /inbounds 接口改。
	APIPort int `json:"api_port"`

	// TrafficQuotaBytes 为 null 时保持原额度(0 表示改成不限量,不能用零值表达"没传")。
	// 重置周期留空、重置日为 0 同样保持原值。
	TrafficQuotaBytes *int64 `json:"traffic_quota_bytes"`
	TrafficResetCycle string `json:"traffic_reset_cycle"`
	TrafficResetDay   int    `json:"traffic_reset_day"`
	// TrafficBillingMode 留空保持原值。漏传时若回落到 EGRESS,
	// 一台双向计费的机器会悄悄把用量显示成一半 —— 不报任何错。
	TrafficBillingMode string `json:"traffic_billing_mode"`

	// SubscriptionEnabled 为 null 时保持原值 —— 漏传会把节点从所有人的
	// 订阅里摘掉,而那是静默的,不能用零值当"用户的意思"。
	//
	// **访问等级不在这里**:它是入口的属性(迁移 0020),走 /api/inbounds/{id}。
	SortOrder           int    `json:"sort_order"`
	SubscriptionEnabled *bool  `json:"subscription_enabled"`
	PublicRemark        string `json:"public_remark"`
	MaintenanceMessage  string `json:"maintenance_message"`

	// 管理地址 / SSH 参数变了时(V20),保存之前先用新参数真的连一次:
	//   - 连不上 → 409 SSH_UNVERIFIED;管理员确实要先存,带 save_unverified 再提交,
	//     节点标成「待验证」;
	//   - 主机密钥与库里固定的不一致 → 409 HOST_KEY_CHANGED,带新旧指纹;
	//     管理员确认那是重装 / 换了一台机器之后,带 accept_host_key 再提交。
	// 两个标记只对这一次提交有效,不是设置项。
	AcceptHostKey  bool `json:"accept_host_key"`
	SaveUnverified bool `json:"save_unverified"`
}

// nodeUpdateResponse 在节点与 effect 之外,带上地址变更后要做的事。
type nodeUpdateResponse struct {
	Node   *node.Node        `json:"node"`
	Effect node.UpdateEffect `json:"effect"`
	// RecheckRequired 为真表示管理地址 / 端口变了,前端随即调 /recheck 全面重检。
	RecheckRequired bool `json:"recheck_required"`
	// Verified 为假表示这次是带 save_unverified 存下来的,节点标成「待验证」。
	Verified bool `json:"verified"`
	// HostKeyChanged 为真表示管理员这次接受了新的主机密钥(换了 / 重装了机器)。
	HostKeyChanged bool `json:"host_key_changed"`
	// Dependents 是依赖这台机器地址的中转 / 链式主机,它们已被标脏、按依赖顺序重新下发。
	Dependents []node.DependentHost `json:"dependents"`
}

// handleUpdateNode 修改节点配置。
//
// 不自动部署:改端口会重启 sing-box 踢掉全部在线连接,
// 而端口切换通常要与 NAT 规则或 nginx 配置同时生效,时机只有管理员知道。
// 需要重新部署时由 needs_deploy 告知前端。
func (s *Server) handleUpdateNode(w http.ResponseWriter, r *http.Request) {
	id, ok := s.nodeIDFromPath(w, r)
	if !ok {
		return
	}
	var req updateNodeRequest
	if err := decodeJSON(r, &req); err != nil {
		badRequest(w, err)
		return
	}
	admin := adminFromContext(r.Context())

	// sub_ipv4_address / ipv6_address 自 V16 起是地址池首条的镜像,由
	// /api/nodes/{id}/addresses 维护,节点表单不再直接编辑。这里取当前值原样
	// 回填(保持不变),而不是拿请求里的空串去清空 —— 清空会把主地址抹掉,
	// 全部用户的 IPv4 条目改指管理地址。存量前端若仍在传这两栏也一并忽略。
	cur, err := s.nodes.Store().Get(r.Context(), id)
	if err != nil {
		if errors.Is(err, node.ErrNotFound) {
			writeError(w, http.StatusNotFound, "节点不存在")
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	// 管理地址 / SSH 参数变了:先验证候选参数,主机密钥变了要管理员确认。
	candidate := node.CandidateParams{
		Host: strings.TrimSpace(req.Host), SSHPort: req.SSHPort, SSHUser: strings.TrimSpace(req.SSHUser),
		SSHKey: req.SSHKey, ClearSSHKey: req.ClearSSHKey,
	}
	sshParamsChanged := candidate.Host != cur.Host ||
		(candidate.SSHPort != 0 && candidate.SSHPort != cur.SSHPort) ||
		(candidate.SSHUser != "" && candidate.SSHUser != cur.SSHUser) ||
		strings.TrimSpace(req.SSHKey) != "" || req.ClearSSHKey
	hostChanged := candidate.Host != cur.Host || (candidate.SSHPort != 0 && candidate.SSHPort != cur.SSHPort)
	var check node.CandidateCheck
	verified := true
	if sshParamsChanged {
		var err error
		check, err = s.nodes.VerifyCandidate(r.Context(), id, candidate)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		if !check.Reachable {
			if !req.SaveUnverified {
				writeJSON(w, http.StatusConflict, map[string]any{
					"code":  "SSH_UNVERIFIED",
					"error": "用新的连接参数连不上这台机器:" + check.Error,
					"check": check,
				})
				return
			}
			verified = false
		} else if check.HostKeyChanged && !req.AcceptHostKey {
			writeJSON(w, http.StatusConflict, map[string]any{
				"code":  "HOST_KEY_CHANGED",
				"error": "新地址上的机器出示的主机密钥与这个节点固定的不一致 —— 它不是同一台机器(重装过,或换成了另一台)",
				"check": check,
			})
			return
		}
	}

	n, effect, err := s.nodes.Store().Update(r.Context(), id, node.UpdateParams{
		Name:                strings.TrimSpace(req.Name),
		DisplayName:         strings.TrimSpace(req.DisplayName),
		Host:                strings.TrimSpace(req.Host),
		SubIPv4Address:      cur.SubIPv4Address,
		IPv6Address:         cur.IPv6Address,
		TrafficQuotaBytes:   req.TrafficQuotaBytes,
		TrafficResetCycle:   req.TrafficResetCycle,
		TrafficResetDay:     req.TrafficResetDay,
		TrafficBillingMode:  req.TrafficBillingMode,
		SSHPort:             req.SSHPort,
		SSHUser:             strings.TrimSpace(req.SSHUser),
		SSHKey:              req.SSHKey,
		ClearSSHKey:         req.ClearSSHKey,
		APIPort:             req.APIPort,
		SortOrder:           req.SortOrder,
		SubscriptionEnabled: req.SubscriptionEnabled,
		PublicRemark:        strings.TrimSpace(req.PublicRemark),
		MaintenanceMessage:  strings.TrimSpace(req.MaintenanceMessage),
	})
	if err != nil {
		switch {
		case errors.Is(err, node.ErrNotFound):
			writeError(w, http.StatusNotFound, "节点不存在")
		case errors.Is(err, node.ErrNameConflict):
			writeError(w, http.StatusConflict, "节点名称已被占用")
		default:
			writeError(w, http.StatusBadRequest, err.Error())
		}
		return
	}

	// 主机密钥:管理员确认过换了机器就覆盖;首次连接则顺手固定(TOFU)。
	if sshParamsChanged && check.Reachable && (check.HostKeyChanged && req.AcceptHostKey || check.HostKeyNew) {
		if err := s.nodes.Store().SetHostKey(r.Context(), id, check.HostKey); err != nil {
			s.logger.Error("写入节点主机密钥失败", "node_id", id, "error", err)
		}
	}
	if hostChanged {
		if err := s.nodes.Store().MarkHostChanged(r.Context(), id, verified); err != nil {
			s.logger.Error("记录管理地址变更失败", "node_id", id, "error", err)
		}
	} else if sshParamsChanged && verified {
		_ = s.nodes.Store().ClearSSHVerifyPending(r.Context(), id)
	}
	// 连接参数变了就必须丢弃长连接,否则后续操作仍走旧地址与旧密钥。
	if effect.SSHChanged {
		s.pool.Invalidate(id)
	}
	// 这个节点作为【落地】被别人依赖时,把下游的中转主机一并标脏。
	//
	// 判据与 NeedsDeploy 是两套:公网端口与主机地址不进本机配置(改了它们
	// 重启 sing-box 没有意义),但它们正是中转主机 proxy_pass 的目标。
	// 不传播的表现是中转机把流量转到一个没人监听的端口,
	// **而面板上两台机器都显示正常**。
	if effect.RelayTargetChanged {
		s.nodes.PropagateTargetChange(r.Context(), id)
	}

	detail := strings.Join(effect.Changes, ";")
	if detail == "" {
		detail = "无实际变更"
	}
	if sshParamsChanged && check.HostKeyChanged && req.AcceptHostKey {
		detail += fmt.Sprintf(";已接受新的主机密钥 %s(原 %s)", check.Fingerprint, check.OldFingerprint)
	}
	if !verified {
		detail += ";新连接参数未验证通过,按管理员要求保存并标成待验证"
	}
	s.audit.Record(r.Context(), audit.Entry{
		AdminUserID: &admin.ID, Action: actionNodeUpdate,
		TargetType: "node", TargetID: strconv.FormatInt(id, 10),
		Detail: detail, ClientIP: clientIP(r, s.trustProxy), Succeeded: true,
	})
	n, _ = s.nodes.Store().Get(r.Context(), id)
	resp := nodeUpdateResponse{
		Node: n, Effect: effect, RecheckRequired: hostChanged, Verified: verified,
		HostKeyChanged: sshParamsChanged && check.HostKeyChanged && req.AcceptHostKey,
		Dependents:     []node.DependentHost{},
	}
	if effect.RelayTargetChanged {
		resp.Dependents = s.nodes.DependentsOf(r.Context(), id)
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleDeleteNode(w http.ResponseWriter, r *http.Request) {
	id, ok := s.nodeIDFromPath(w, r)
	if !ok {
		return
	}
	admin := adminFromContext(r.Context())

	// **受影响的中转关系必须在打 deleted_at 之前取。**
	// 打上标记之后这些关系就查不出来了,而遗留的后果分两档:
	//   - 这台机器是别人的落地 —— 那些中转主机的配置渲染不出来
	//     (落地查不到),状态一律变成「未知」,而真正在跑的配置
	//     还指着一台已经不存在的机器;
	//   - 这台机器自己链到别处 —— 落地上会永远留着一份没人用、
	//     也没人知道是谁的链路凭据,那就是权限没有真正收回。
	// 与「删除用户时的受影响节点必须在打标记之前取」是同一条。
	// v23.3:别的机器上还有入口以这台机器上的入口为下一跳时**拒绝删除**,并说清是谁 ——
	// 原来这里会把它们悄悄改回直连(ReleaseChainsTargeting),而用户以为走的还是这台机器。
	// 管理员先给它们重选目标或解除关系,再删。
	if err := s.nodes.Store().CheckNodeDeletable(r.Context(), id); err != nil {
		writeReferenceOrBadRequest(w, err)
		return
	}
	orphanedHosts := s.nodes.ReleaseChainsTargeting(r.Context(), id)
	chainTargets := s.nodes.ChainTargetsToRelease(r.Context(), id)
	relayHosts, _ := s.relays.HostIDsTargetingNode(r.Context(), id)

	s.dropExpiry(r.Context(), expiry.KindNode, id)
	if err := s.nodes.Store().Delete(r.Context(), id); err != nil {
		s.writeNodeError(w, err, "删除节点失败")
		return
	}
	s.pool.Invalidate(id)
	if s.agent != nil {
		s.agent.Store().Forget(id)
	}

	// 被解除链式的中转主机要改回本机直连;
	// 曾被这台机器链到的落地要撤掉那份链路凭据;
	// 指向它的转发规则所在的机器要重新下发 nginx / realm(那条线路已经没有落地了)。
	s.nodes.MarkDirty(append(orphanedHosts, chainTargets...)...)
	s.nodes.MarkRelayHostsDirty(relayHosts)
	s.audit.Record(r.Context(), audit.Entry{
		AdminUserID: &admin.ID, Action: actionNodeDelete,
		TargetType: "node", TargetID: strconv.FormatInt(id, 10),
		ClientIP: clientIP(r, s.trustProxy), Succeeded: true,
	})
	writeJSON(w, http.StatusOK, map[string]string{"message": "节点已删除"})
}

type setEnabledRequest struct {
	Enabled bool `json:"enabled"`
}

// handleSetNodeSortOrder 就地改排序号(V20 列表的「编号」列)。只影响订阅与门户里的先后。
func (s *Server) handleSetNodeSortOrder(w http.ResponseWriter, r *http.Request) {
	id, ok := s.nodeIDFromPath(w, r)
	if !ok {
		return
	}
	var req struct {
		SortOrder int `json:"sort_order"`
	}
	if err := decodeJSON(r, &req); err != nil {
		badRequest(w, err)
		return
	}
	if req.SortOrder < 0 || req.SortOrder > 1000000 {
		writeError(w, http.StatusBadRequest, "排序号必须是 0 ~ 1000000 的整数")
		return
	}
	if err := s.nodes.Store().SetSortOrder(r.Context(), id, req.SortOrder); err != nil {
		s.writeNodeError(w, err, "修改排序号失败")
		return
	}
	admin := adminFromContext(r.Context())
	s.audit.Record(r.Context(), audit.Entry{
		AdminUserID: &admin.ID, Action: actionNodeUpdate,
		TargetType: "node", TargetID: strconv.FormatInt(id, 10),
		Detail:   fmt.Sprintf("排序号改为 %d", req.SortOrder),
		ClientIP: clientIP(r, s.trustProxy), Succeeded: true,
	})
	writeJSON(w, http.StatusOK, map[string]any{"sort_order": req.SortOrder})
}

func (s *Server) handleSetNodeEnabled(w http.ResponseWriter, r *http.Request) {
	id, ok := s.nodeIDFromPath(w, r)
	if !ok {
		return
	}
	var req setEnabledRequest
	if err := decodeJSON(r, &req); err != nil {
		badRequest(w, err)
		return
	}
	admin := adminFromContext(r.Context())
	if err := s.nodes.Store().SetEnabled(r.Context(), id, req.Enabled); err != nil {
		s.writeNodeError(w, err, "修改节点启用状态失败")
		return
	}
	action := actionNodeDisable
	if req.Enabled {
		action = actionNodeEnable
	}
	s.audit.Record(r.Context(), audit.Entry{
		AdminUserID: &admin.ID, Action: action,
		TargetType: "node", TargetID: strconv.FormatInt(id, 10),
		ClientIP: clientIP(r, s.trustProxy), Succeeded: true,
	})
	writeJSON(w, http.StatusOK, map[string]string{"message": "已更新"})
}

func (s *Server) handleTestNodeSSH(w http.ResponseWriter, r *http.Request) {
	id, ok := s.nodeIDFromPath(w, r)
	if !ok {
		return
	}
	output, resolvedIP, err := s.nodes.TestConnection(r.Context(), id)
	if err != nil {
		s.writeNodeError(w, err, "测试节点 SSH 失败")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "uname": output, "resolved_ip": resolvedIP,
	})
}

func (s *Server) handleProbeNode(w http.ResponseWriter, r *http.Request) {
	id, ok := s.nodeIDFromPath(w, r)
	if !ok {
		return
	}
	admin := adminFromContext(r.Context())
	result, err := s.nodes.ProbeNode(r.Context(), id)
	if err != nil {
		s.writeNodeError(w, err, "探测节点失败")
		return
	}
	s.audit.Record(r.Context(), audit.Entry{
		AdminUserID: &admin.ID, Action: actionNodeProbe,
		TargetType: "node", TargetID: strconv.FormatInt(id, 10),
		Detail: result.SingBoxVersion, ClientIP: clientIP(r, s.trustProxy),
		Succeeded: result.Usable(),
	})
	writeJSON(w, http.StatusOK, result)
}

type destCheckRequest struct {
	Dest string `json:"dest"`
	Port int    `json:"port"`
	// Apply 为 true 时,检测通过则写入节点配置。
	Apply bool `json:"apply"`
}

func (s *Server) handleCheckNodeDest(w http.ResponseWriter, r *http.Request) {
	id, ok := s.nodeIDFromPath(w, r)
	if !ok {
		return
	}
	var req destCheckRequest
	if err := decodeJSON(r, &req); err != nil {
		badRequest(w, err)
		return
	}
	admin := adminFromContext(r.Context())

	// 这个接口【只检测,不写入】。
	//
	// 写入必须指名道姓地写到某一个入口上(POST /api/inbounds/{id}/dest-check)——
	// 多入站之后一台机器上可以有两个 REALITY 入口,各自指向不同的握手目标,
	// 而"写到这个节点上"已经不再指向一个确定的对象。
	// req.Apply 保留在请求体里只为兼容旧前端,这里显式忽略它:
	// 悄悄挑一个入站写进去,是这类接口最容易出的那种错。
	result, err := s.nodes.CheckHandshakeDest(r.Context(), id, strings.TrimSpace(req.Dest), req.Port)
	if err != nil && !result.Usable && len(result.Problems) > 0 {
		// 检测本身完成了,只是目标不可用:返回 200 带详情,前端好展示原因。
		s.audit.Record(r.Context(), audit.Entry{
			AdminUserID: &admin.ID, Action: actionNodeDestCheck,
			TargetType: "node", TargetID: strconv.FormatInt(id, 10),
			Detail:   result.Server + ":" + strings.Join(result.Problems, ";"),
			ClientIP: clientIP(r, s.trustProxy), Succeeded: false,
		})
		writeJSON(w, http.StatusOK, result)
		return
	}
	if err != nil {
		s.writeNodeError(w, err, "检测握手目标失败")
		return
	}
	s.audit.Record(r.Context(), audit.Entry{
		AdminUserID: &admin.ID, Action: actionNodeDestCheck,
		TargetType: "node", TargetID: strconv.FormatInt(id, 10),
		Detail: result.Server, ClientIP: clientIP(r, s.trustProxy), Succeeded: result.Usable,
	})
	writeJSON(w, http.StatusOK, result)
}

func (s *Server) handleScanNodeDests(w http.ResponseWriter, r *http.Request) {
	id, ok := s.nodeIDFromPath(w, r)
	if !ok {
		return
	}
	results, err := s.nodes.ScanHandshakeDests(r.Context(), id)
	if err != nil {
		s.writeNodeError(w, err, "扫描候选握手目标失败")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": results})
}

func (s *Server) handleInstallNode(w http.ResponseWriter, r *http.Request) {
	id, ok := s.nodeIDFromPath(w, r)
	if !ok {
		return
	}
	admin := adminFromContext(r.Context())

	n, err := s.nodes.Store().Get(r.Context(), id)
	if err != nil {
		s.writeNodeError(w, err, "查询节点失败")
		return
	}
	if n.Arch == "" {
		writeError(w, http.StatusBadRequest, "请先探测节点以确定系统架构")
		return
	}

	// 只有一支可装(V14 的预览版通道已撤掉),请求体里不再有要读的东西。
	// 旧页面仍可能带着 singbox_channel 发上来,不读它就是最稳的兼容。
	result, err := s.nodes.InstallBinary(r.Context(), id)
	if err != nil {
		s.audit.Record(r.Context(), audit.Entry{
			AdminUserID: &admin.ID, Action: actionNodeInstall,
			TargetType: "node", TargetID: strconv.FormatInt(id, 10),
			Detail: err.Error(), ClientIP: clientIP(r, s.trustProxy), Succeeded: false,
		})
		s.writeNodeError(w, err, "安装节点二进制失败")
		return
	}
	// 版本写进审计:几个月后要回答"这台机器是哪天从 1.13 换到 1.14 的",
	// 能查的只有这一行。
	s.audit.Record(r.Context(), audit.Entry{
		AdminUserID: &admin.ID, Action: actionNodeInstall,
		TargetType: "node", TargetID: strconv.FormatInt(id, 10),
		Detail:   strings.TrimPrefix(result.Version+";"+result.Detail, ";"),
		ClientIP: clientIP(r, s.trustProxy), Succeeded: true,
	})
	writeJSON(w, http.StatusOK, result)
}

// handleUninstallNode 卸载节点上的 LiteBox 托管服务。
//
// 只动 litebox- 前缀的单元与 /opt/litebox 目录。节点记录本身保留 ——
// 卸载和"不再管理这台机器"是两件事,后者请删除节点。
func (s *Server) handleUninstallNode(w http.ResponseWriter, r *http.Request) {
	id, ok := s.nodeIDFromPath(w, r)
	if !ok {
		return
	}
	admin := adminFromContext(r.Context())

	err := s.nodes.Uninstall(r.Context(), id)
	s.audit.Record(r.Context(), audit.Entry{
		AdminUserID: &admin.ID, Action: actionNodeUninstall,
		TargetType: "node", TargetID: strconv.FormatInt(id, 10),
		Detail:   "停止并移除节点上的 sing-box 服务与 /opt/litebox",
		ClientIP: clientIP(r, s.trustProxy), Succeeded: err == nil,
	})
	if err != nil {
		s.writeNodeError(w, err, "卸载节点服务失败")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{
		"message": "节点上的 sing-box 服务与配置已移除,节点记录仍保留",
	})
}

func (s *Server) handleDeployNode(w http.ResponseWriter, r *http.Request) {
	id, ok := s.nodeIDFromPath(w, r)
	if !ok {
		return
	}
	admin := adminFromContext(r.Context())
	// 请求体可选:老的调用方不带。force 为真时配置已一致也照样重启;
	// skip_dial 为真时健康检查不做真实拨测(管理员在确认框里关掉的,见 deployment.Request.SkipDial)。
	var req struct {
		Force    bool `json:"force"`
		SkipDial bool `json:"skip_dial"`
	}
	if r.ContentLength > 0 {
		if err := decodeJSON(r, &req); err != nil {
			badRequest(w, err)
			return
		}
	}

	// 管理员点的部署:确认框里写明了会自动补齐前置条件(装 sing-box、打开 sshd 转发)。
	result, deployErr := s.nodes.DeployWith(r.Context(), id,
		node.DeployOptions{Repair: true, Force: req.Force, SkipDial: req.SkipDial})
	detail := "revision=" + strconv.FormatInt(result.Revision, 10)
	if req.SkipDial {
		// 审计要留下这一条:之后有人问"这个入口怎么没验过就上线了",答案在这里。
		detail += " 跳过拨测"
	}
	s.audit.Record(r.Context(), audit.Entry{
		AdminUserID: &admin.ID, Action: actionNodeDeploy,
		TargetType: "node", TargetID: strconv.FormatInt(id, 10),
		Detail:   detail + " " + result.ErrorMessage,
		ClientIP: clientIP(r, s.trustProxy), Succeeded: deployErr == nil,
	})

	if deployErr != nil {
		if errors.Is(deployErr, node.ErrNotFound) {
			writeError(w, http.StatusNotFound, "节点不存在")
			return
		}
		// 部署失败时仍然返回完整的步骤明细 —— 这正是排查最需要的信息。
		writeJSON(w, http.StatusOK, result)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (s *Server) handleRestartNode(w http.ResponseWriter, r *http.Request) {
	id, ok := s.nodeIDFromPath(w, r)
	if !ok {
		return
	}
	admin := adminFromContext(r.Context())
	err := s.nodes.RestartService(r.Context(), id)
	s.audit.Record(r.Context(), audit.Entry{
		AdminUserID: &admin.ID, Action: actionNodeRestart,
		TargetType: "node", TargetID: strconv.FormatInt(id, 10),
		ClientIP: clientIP(r, s.trustProxy), Succeeded: err == nil,
	})
	if err != nil {
		s.writeNodeError(w, err, "重启节点服务失败")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"message": "已重启"})
}

func (s *Server) handleResetNodeHostKey(w http.ResponseWriter, r *http.Request) {
	id, ok := s.nodeIDFromPath(w, r)
	if !ok {
		return
	}
	admin := adminFromContext(r.Context())
	if err := s.nodes.Store().ResetHostKey(r.Context(), id); err != nil {
		s.writeNodeError(w, err, "重置节点主机密钥失败")
		return
	}
	s.pool.Invalidate(id)
	s.audit.Record(r.Context(), audit.Entry{
		AdminUserID: &admin.ID, Action: actionNodeResetKey,
		TargetType: "node", TargetID: strconv.FormatInt(id, 10),
		Detail:   "已清除固定的 SSH 主机密钥,下次连接将重新固定",
		ClientIP: clientIP(r, s.trustProxy), Succeeded: true,
	})
	writeJSON(w, http.StatusOK, map[string]string{"message": "已重置,下次连接将重新固定主机密钥"})
}

func (s *Server) handleNodeDeployments(w http.ResponseWriter, r *http.Request) {
	id, ok := s.nodeIDFromPath(w, r)
	if !ok {
		return
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	records, err := s.nodes.Deployments(r.Context(), id, limit)
	if err != nil {
		s.logger.Error("查询部署记录失败", "error", err)
		writeError(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": records})
}

func (s *Server) handleRecentDeployments(w http.ResponseWriter, r *http.Request) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	records, err := s.nodes.RecentDeployments(r.Context(), limit)
	if err != nil {
		s.logger.Error("查询部署记录失败", "error", err)
		writeError(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": records})
}

// handleDestCandidates 返回内置的候选握手目标清单。
func (s *Server) handleDestCandidates(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"items":           node.DefaultDestCandidates,
		"max_record_size": node.RealityMaxRecordSize,
	})
}
