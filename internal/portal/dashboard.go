package portal

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/litebox/litebox/internal/access"
	"github.com/litebox/litebox/internal/singbox"
	"github.com/litebox/litebox/internal/user"
)

// Dashboard 是门户首页的全部数据。
//
// 这是一个显式的对外 DTO,不复用管理端的 user.User ——
// 管理端结构体今后加一个运维字段,复用的话就会被自动带到用户眼前,
// 而没有任何一处代码需要改动来促成这件事。
type Dashboard struct {
	DisplayName string `json:"display_name"`
	UserCode    string `json:"user_code"`
	TierName    string `json:"tier_name"`
	TierCode    string `json:"tier_code"`

	Status     string `json:"status"`
	StatusText string `json:"status_text"`
	// Serviceable 为假时代理不可用,前端据此显示订阅区域的不可用原因。
	Serviceable bool   `json:"serviceable"`
	Reason      string `json:"reason"`

	UsedUplink   int64 `json:"used_uplink"`
	UsedDownlink int64 `json:"used_downlink"`
	UsedTotal    int64 `json:"used_total"`
	// BilledBytes 是按计费规则算出的计费流量,与 QuotaBytes 同口径;剩余量与百分比都基于它。
	// BillingLabel 告诉用户额度怎么算(「双向合计 ×1」),否则计费流量与上下行之和对不上时没有解释。
	BilledBytes  int64  `json:"billed_bytes"`
	BillingLabel string `json:"billing_label"`
	QuotaBytes   int64  `json:"quota_bytes"`
	// Remaining 与 UsedPercent 在不限量时分别为 0 与 null,
	// 由前端显示"不限量" —— 不做除零,也不编造一个百分比。
	Remaining   int64    `json:"remaining"`
	UsedPercent *float64 `json:"used_percent"`

	ExpiresAt     *string `json:"expires_at"`
	RemainingDays *int    `json:"remaining_days"`
	LastResetAt   *string `json:"last_reset_at"`
	NextResetAt   *string `json:"next_reset_at"`

	NodeCount int `json:"node_count"`
	// Alerts 是与该用户相关的预警,例如流量将尽或即将到期。
	Alerts []Alert `json:"alerts"`
}

// Alert 是给用户看的一条预警。
type Alert struct {
	Level   string `json:"level"` // info / warning / error
	Message string `json:"message"`
}

// Node 是门户里的一个节点。
//
// 字段是白名单:内部名称、SSH 参数、私钥、API 端口、部署路径与主机资源
// 一律不在这个结构体里。不是"记得别填",而是压根没有位置可填。
type Node struct {
	ID          int64  `json:"id"`
	DisplayName string `json:"display_name"`
	// nodeID 是这一行所属【机器】的 id,不序列化 —— 门户里不出现内部标识。
	//
	// 它只用来查流量:traffic_daily / traffic_ledger 是按机器汇总的
	// (V2Ray 的用户计数器里没有入站维度,所以入站级的用户流量拿不到),
	// 而 ID 那一列装的是入口 id。拿 ID 去查那两张表,在
	// 「入口 id ≠ 机器 id」的那一刻起就会取到**别的机器**的数字,
	// 或者干脆取不到 —— 而两种结果都不报错。
	// 一台机器有多个入口时,它的每一行显示同一个数字:那是这个用户在
	// 这台机器上的总量,也是唯一算得出来的口径。
	nodeID   int64
	TierName string `json:"tier_name"`
	TierCode string `json:"tier_code"`
	// Status 只有三种对用户有意义的取值:normal / maintenance / disabled。
	// 不下发 DEPLOY_FAILED 这类运维状态 —— 用户对它无能为力,
	// 只会平添一次"是不是我的问题"的追问。
	Status             string `json:"status"`
	Protocol           string `json:"protocol"`
	PublicPort         int    `json:"public_port"`
	PublicRemark       string `json:"public_remark"`
	MaintenanceMessage string `json:"maintenance_message"`
	InSubscription     bool   `json:"in_subscription"`
	// SupportsIPv6 只说明订阅里会多出一条 IPv6 条目,不给出地址本身 ——
	// 这个 DTO 是白名单,节点地址从来不在里面。
	//
	// 判据是「机器填了 IPv6 地址」**且**「这个入口开着 IPv6 条目」,两个条件
	// 缺一不可。只看前者的话,管理员关掉某个入口的 IPv6 之后,门户仍然写着
	// 「支持 IPv6」,而用户拉到的订阅里根本没有那一条 —— 他会去查自己的网络。
	SupportsIPv6 bool `json:"supports_ipv6"`
	// Unmetered 为真表示这个入口不计流量(V15):用它的流量不扣用户额度。
	// 取的是节点上【已经生效】的那一份 —— 管理员刚打开开关还没下发时,
	// 节点上仍在计量,门户上说"不计"会让用户按不计去用。
	Unmetered bool `json:"unmetered"`
	// TrafficRatePct 是这个入口的流量倍率(百分比,100 = 1×):用它的流量按这个倍数扣额度。
	// sing-box 入口取【已经生效】的那一份 —— 1× 与非 1× 之间切换要下发才生效,下发之前仍按 1× 扣;
	// 已经不是 1× 的改数值从下一次同步起生效,所以直接取库里的值。不计流量的入口这里没有意义(前端不显示)。
	TrafficRatePct int `json:"traffic_rate_pct"`

	TodayBytes int64   `json:"today_bytes"`
	MonthBytes int64   `json:"month_bytes"`
	TotalBytes int64   `json:"total_bytes"`
	LastSeenAt *string `json:"last_seen_at"`
}

// Querier 组装门户数据。
type Querier struct {
	db    *sql.DB
	users *user.Store
}

func NewQuerier(db *sql.DB, users *user.Store) *Querier {
	return &Querier{db: db, users: users}
}

// statusText 把内部状态翻成用户能直接理解的话。
func statusText(status user.Status) string {
	switch status {
	case user.StatusActive:
		return "正常"
	case user.StatusDisabled:
		return "已停用"
	case user.StatusExpired:
		return "已到期"
	case user.StatusQuotaExceeded:
		return "流量已用完"
	case user.StatusDeployPending:
		return "配置同步中"
	case user.StatusDeployFailed:
		return "配置同步失败,请联系管理员"
	}
	return string(status)
}

func (q *Querier) Dashboard(ctx context.Context, proxyUserID int64) (*Dashboard, error) {
	u, err := q.users.Get(ctx, proxyUserID)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()

	d := &Dashboard{
		DisplayName: u.DisplayName,
		UserCode:    u.UserCode,
		TierName:    u.AccessTierName,
		TierCode:    u.AccessTierCode,
		Status:      string(u.Status),
		StatusText:  statusText(u.Status),
		Serviceable: u.Serviceable(now),

		UsedUplink:   u.UsedUplink,
		UsedDownlink: u.UsedDownlink,
		UsedTotal:    u.UsedTotal(),
		BilledBytes:  u.BilledBytes(),
		BillingLabel: u.BillingSegment().Rule.Label(),
		QuotaBytes:   u.QuotaBytes,
		ExpiresAt:    u.ExpiresAt,
		LastResetAt:  u.LastResetAt,
		Alerts:       make([]Alert, 0),
	}
	if !d.Serviceable {
		d.Reason = unavailableReason(u, now)
	}

	// 额度为 0 表示不限量:不算剩余,也不算百分比。
	if u.QuotaBytes > 0 {
		remaining := u.QuotaBytes - u.BilledBytes()
		if remaining < 0 {
			remaining = 0
		}
		d.Remaining = remaining
		percent := math.Round(float64(u.BilledBytes())/float64(u.QuotaBytes)*1000) / 10
		d.UsedPercent = &percent
	}

	if u.ExpiresAt != nil && *u.ExpiresAt != "" {
		if exp, err := time.Parse(time.RFC3339, *u.ExpiresAt); err == nil {
			days := int(math.Ceil(exp.Sub(now).Hours() / 24))
			if days < 0 {
				days = 0
			}
			d.RemainingDays = &days
		}
	}
	if next := nextResetAt(u, now); next != "" {
		d.NextResetAt = &next
	}

	nodes, err := access.NodesForUser(ctx, q.db, proxyUserID)
	if err != nil {
		return nil, err
	}
	d.NodeCount = len(nodes)
	d.Alerts = buildAlerts(d)
	return d, nil
}

func unavailableReason(u *user.User, now time.Time) string {
	switch {
	case u.Status == user.StatusDisabled:
		return "账号已被管理员停用"
	case u.Expired(now):
		return "账号已到期,请联系管理员续期"
	case u.QuotaExceeded():
		return "本周期流量已用完"
	}
	return "账号当前不可用,请联系管理员"
}

// NextResetAt 返回用户流量的下次重置时刻(RFC3339 UTC),不重置的用户返回空串。
//
// 导出是为了让管理端也读这一份 —— 门户上写「09-01 00:00 UTC 重置」、
// 管理后台自己再算一遍,两边差一天时谁都说不清哪个才算数。边界本身只在 user.CycleRule 里实现
// (每月 1–31 日落到月末、固定 N 天按时区的日历日),自动重置用的也是它(TRAFFIC08)。
func NextResetAt(u *user.User, now time.Time) string { return nextResetAt(u, now) }

func nextResetAt(u *user.User, now time.Time) string {
	_, next, ok := u.CycleRule().Window(now, u.CreatedAt)
	if !ok {
		return ""
	}
	return next.UTC().Format(time.RFC3339)
}

// buildAlerts 生成与该用户相关的预警。
//
// 阈值与管理端一致(80% / 95% / 7 天 / 3 天),两边用不同阈值会让用户
// 收到提醒时管理员那边还是一片正常,谁也说不清哪个才算数。
func buildAlerts(d *Dashboard) []Alert {
	alerts := make([]Alert, 0, 2)
	if d.UsedPercent != nil {
		switch {
		case *d.UsedPercent >= 100:
			alerts = append(alerts, Alert{"error", "流量已用完,代理已停止"})
		case *d.UsedPercent >= 95:
			alerts = append(alerts, Alert{"error",
				fmt.Sprintf("流量已用 %.1f%%,即将用完", *d.UsedPercent)})
		case *d.UsedPercent >= 80:
			alerts = append(alerts, Alert{"warning",
				fmt.Sprintf("流量已用 %.1f%%", *d.UsedPercent)})
		}
	}
	if d.RemainingDays != nil {
		switch {
		case *d.RemainingDays <= 0:
			alerts = append(alerts, Alert{"error", "账号已到期"})
		case *d.RemainingDays <= 3:
			alerts = append(alerts, Alert{"error",
				fmt.Sprintf("还有 %d 天到期", *d.RemainingDays)})
		case *d.RemainingDays <= 7:
			alerts = append(alerts, Alert{"warning",
				fmt.Sprintf("还有 %d 天到期", *d.RemainingDays)})
		}
	}
	return alerts
}

// Nodes 返回该用户实际有权使用的节点及其分节点流量。
//
// 归属关系走 access 的有效节点视图,与配置生成、订阅完全一致。
func (q *Querier) Nodes(ctx context.Context, proxyUserID int64) ([]Node, error) {
	u, err := q.users.Get(ctx, proxyUserID)
	if err != nil {
		return nil, err
	}

	// 门户里一行 = 一个【入口】,不是一台机器。
	//
	// 多入站(V8)之后一台机器可以有好几个入口,协议与端口各不相同 ——
	// 按机器列的话,那些行的协议字段只能填其中一个,而用户在客户端里
	// 看到的是好几条。两边对不上,用户会来问哪一条才是"这台机器"。
	//
	// ID 用的是入站 id:门户 DTO 里它只是个前端 key,而节点 id 在多入站
	// 之后不再唯一标识一行。
	//
	// PublicRemark 取入口自己的,留空回落到机器的 —— 机器级的那句话
	// (比如"晚高峰限速")对它上面每个入口都成立。
	rows, err := q.db.QueryContext(ctx, `
		SELECT i.id, i.node_id, i.display_name, t.name, t.code, n.status,
		       CASE WHEN i.public_port = 0 THEN i.listen_port ELSE i.public_port END,
		       CASE WHEN i.public_remark != '' THEN i.public_remark ELSE n.public_remark END,
		       n.maintenance_message,
		       (n.subscription_enabled = 1 AND i.subscription_enabled = 1 AND i.enabled = 1),
		       n.deployed_config_sha256,
		       (n.ipv6_address != '' AND i.ipv6_enabled = 1), i.deployed_protocol,
		       i.deployed_unmetered,
		       CASE WHEN i.deployed_rate_separated = 1 THEN i.traffic_rate_pct ELSE 100 END
		  FROM node_inbounds i
		  JOIN nodes n ON n.id = i.node_id
		  JOIN access_tiers t ON t.id = i.access_tier_id
		  JOIN `+access.EffectiveInboundsView+` ei ON ei.inbound_id = i.id
		 WHERE ei.proxy_user_id = ? AND i.deleted_at IS NULL AND n.deleted_at IS NULL
		 ORDER BY n.sort_order, n.id, i.sort_order, i.id`, proxyUserID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	nodes := make([]Node, 0)
	for rows.Next() {
		var n Node
		var status, deployedSHA, deployedProtocol string
		var subEnabled bool
		if err := rows.Scan(&n.ID, &n.nodeID, &n.DisplayName, &n.TierName, &n.TierCode, &status,
			&n.PublicPort, &n.PublicRemark, &n.MaintenanceMessage,
			&subEnabled, &deployedSHA, &n.SupportsIPv6, &deployedProtocol,
			&n.Unmetered, &n.TrafficRatePct); err != nil {
			return nil, err
		}
		// 这个入口自己有没有上过节点。机器级的 deployed_config_sha256
		// 答不了这个问题:一台部署过很多次的机器上,刚加的入口还不存在,
		// 而它照样会在门户里显示成"可用"。
		if deployedProtocol == "" {
			deployedSHA = ""
		}
		// 取节点上【已经生效】的协议,与订阅里那条条目是同一个来源。
		// 用数据库里的期望值的话,管理员改完还没部署的那段时间里,
		// 门户说的和用户订阅里拿到的会是两种协议 —— 用户照着门户去查
		// 客户端设置,只会更糊涂。
		protocol, _ := singbox.ParseProtocol(deployedProtocol)
		n.Protocol = protocol.Label()
		n.InSubscription = subEnabled && status != "DISABLED" && deployedSHA != ""
		switch {
		case status == "DISABLED":
			n.Status = "disabled"
		case !subEnabled || deployedSHA == "":
			n.Status = "maintenance"
		default:
			n.Status = "normal"
		}
		nodes = append(nodes, n)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// Mieru 入口接在后面。**不能漏** —— 漏掉的表现是用户订阅里有六条、
	// 门户里只有五条,而他会来问多出来的那一条是什么。
	//
	// 它们与 sing-box 入口在门户里长得一样(同一个 DTO、同一组字段):
	// 用户不需要知道这两类在服务端是两个进程,他只关心"这条线路能不能用"。
	mierus, err := q.mieruNodes(ctx, proxyUserID)
	if err != nil {
		return nil, err
	}
	nodes = append(nodes, mierus...)

	if len(nodes) == 0 {
		return nodes, nil
	}
	return q.attachTraffic(ctx, u.UserCode, nodes)
}

// mieruNodes 是「我的节点」里的 Mieru 入口。
//
// 过滤条件与上面那条查询逐条对应,而且必须逐条对应 —— 两处分叉的表现是
// 一台机器进了维护、它的 sing-box 入口从门户里消失了,而 Mieru 入口还留着。
//
// PublicPort 取段的起始端口:门户 DTO 里那一列是个数字,而 Mieru 的端口
// 是一批。给起始端口而不是留 0 —— 用户照着它去测连通性至少能测出结果来,
// 而 0 会被读成"这条线路没有端口"。
func (q *Querier) mieruNodes(ctx context.Context, proxyUserID int64) ([]Node, error) {
	rows, err := q.db.QueryContext(ctx, `
		SELECT m.id, m.node_id, m.display_name, t.name, t.code, n.status,
		       CASE WHEN m.public_port_start = 0
		            THEN m.deployed_listen_port_start ELSE m.public_port_start END,
		       CASE WHEN m.public_remark != '' THEN m.public_remark ELSE n.public_remark END,
		       n.maintenance_message,
		       (n.subscription_enabled = 1 AND m.subscription_enabled = 1 AND m.enabled = 1),
		       (n.ipv6_address != '' AND m.ipv6_enabled = 1), m.deployed_transport,
		       m.traffic_rate_pct
		  FROM node_mieru_inbounds m
		  JOIN nodes n ON n.id = m.node_id
		  JOIN access_tiers t ON t.id = m.access_tier_id
		  JOIN `+access.EffectiveMieruInboundsView+` em ON em.mieru_inbound_id = m.id
		 WHERE em.proxy_user_id = ? AND m.deleted_at IS NULL AND n.deleted_at IS NULL
		 ORDER BY n.sort_order, n.id, m.sort_order, m.id`, proxyUserID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	nodes := make([]Node, 0)
	for rows.Next() {
		var n Node
		var status, deployedTransport string
		var subEnabled bool
		if err := rows.Scan(&n.ID, &n.nodeID, &n.DisplayName, &n.TierName, &n.TierCode,
			&status, &n.PublicPort, &n.PublicRemark, &n.MaintenanceMessage,
			&subEnabled, &n.SupportsIPv6, &deployedTransport, &n.TrafficRatePct); err != nil {
			return nil, err
		}
		// 判据是这个入口自己有没有上过节点(deployed_transport),
		// 与 sing-box 那边看 deployed_protocol 一字不差:一台下发过很多次的
		// 机器上,刚加的这个入口还不存在,而它照样会在门户里显示成"可用"。
		deployed := deployedTransport != ""
		n.Protocol = "Mieru"
		n.InSubscription = subEnabled && status != "DISABLED" && deployed
		switch {
		case status == "DISABLED":
			n.Status = "disabled"
		case !subEnabled || !deployed:
			n.Status = "maintenance"
		default:
			n.Status = "normal"
		}
		nodes = append(nodes, n)
	}
	return nodes, rows.Err()
}

// attachTraffic 给每个节点补上该用户的今日、本月与累计流量。
func (q *Querier) attachTraffic(ctx context.Context, userCode string, nodes []Node) ([]Node, error) {
	now := time.Now().UTC()
	today := now.Format("2006-01-02")
	monthPrefix := now.Format("2006-01") + "%"

	type totals struct{ today, month, total int64 }
	byNode := make(map[int64]*totals, len(nodes))

	rows, err := q.db.QueryContext(ctx, `
		SELECT node_id,
		       SUM(CASE WHEN day = ?      THEN uplink + downlink ELSE 0 END),
		       SUM(CASE WHEN day LIKE ?   THEN uplink + downlink ELSE 0 END),
		       SUM(uplink + downlink)
		  FROM traffic_daily
		 WHERE user_code = ?
		 GROUP BY node_id`, today, monthPrefix, userCode)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	for rows.Next() {
		var nodeID int64
		var t totals
		if err := rows.Scan(&nodeID, &t.today, &t.month, &t.total); err != nil {
			return nil, err
		}
		byNode[nodeID] = &t
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// 最近一次流量更新时间取自 ledger,它是追加式的,能反映"还在走流量吗"。
	lastSeen, err := q.lastLedgerByNode(ctx, userCode)
	if err != nil {
		return nil, err
	}

	// 按 nodeID 而不是 ID 查:两张表都是按机器汇总的,而 ID 装的是入口 id。
	// 早期一台机器只有一个入口时两者恰好相等,多入站之后就错位了 ——
	// 那种错位不报错,只是数字对不上。
	for i := range nodes {
		if t, ok := byNode[nodes[i].nodeID]; ok {
			nodes[i].TodayBytes = t.today
			nodes[i].MonthBytes = t.month
			nodes[i].TotalBytes = t.total
		}
		if at, ok := lastSeen[nodes[i].nodeID]; ok {
			seen := at
			nodes[i].LastSeenAt = &seen
		}
	}
	return nodes, nil
}

func (q *Querier) lastLedgerByNode(ctx context.Context, userCode string) (map[int64]string, error) {
	rows, err := q.db.QueryContext(ctx, `
		SELECT node_id, MAX(created_at) FROM traffic_ledger
		 WHERE user_code = ? AND delta_bytes > 0
		 GROUP BY node_id`, userCode)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	result := make(map[int64]string)
	for rows.Next() {
		var nodeID int64
		var at sql.NullString
		if err := rows.Scan(&nodeID, &at); err != nil {
			return nil, err
		}
		if at.Valid {
			result[nodeID] = at.String
		}
	}
	return result, rows.Err()
}

// DailyPoint 是一天的流量。
type DailyPoint struct {
	Day      string `json:"day"`
	Uplink   int64  `json:"uplink"`
	Downlink int64  `json:"downlink"`
	Total    int64  `json:"total"`
}

// NodeShare 是某节点在统计区间内的流量占比。
type NodeShare struct {
	NodeID      int64   `json:"node_id"`
	DisplayName string  `json:"display_name"`
	Uplink      int64   `json:"uplink"`
	Downlink    int64   `json:"downlink"`
	Total       int64   `json:"total"`
	Percent     float64 `json:"percent"`
}

// Traffic 是"我的流量"页面的数据。
type Traffic struct {
	Days     int          `json:"days"`
	Daily    []DailyPoint `json:"daily"`
	ByNode   []NodeShare  `json:"by_node"`
	Total    int64        `json:"total"`
	Uplink   int64        `json:"uplink"`
	Downlink int64        `json:"downlink"`
}

func (q *Querier) Traffic(ctx context.Context, proxyUserID int64, days int) (*Traffic, error) {
	if days != 7 && days != 30 {
		days = 30
	}
	u, err := q.users.Get(ctx, proxyUserID)
	if err != nil {
		return nil, err
	}
	// 含今天在内共 days 天,所以往前推 days-1 天。
	since := time.Now().UTC().AddDate(0, 0, -(days - 1)).Format("2006-01-02")

	result := &Traffic{Days: days, Daily: make([]DailyPoint, 0), ByNode: make([]NodeShare, 0)}

	daily, err := q.db.QueryContext(ctx, `
		SELECT day, SUM(uplink), SUM(downlink) FROM traffic_daily
		 WHERE user_code = ? AND day >= ?
		 GROUP BY day ORDER BY day`, u.UserCode, since)
	if err != nil {
		return nil, err
	}
	defer daily.Close()

	// 只返回确实有记录的日子,**不把缺的日子补成 0**。
	//
	// traffic_daily 里没有某一天,可能是那天真的没人用,也可能是同步任务没跑完,
	// 两者在库里长得一模一样。补 0 会把后一种画成「当天没人用」——
	// 那是凭空造出来的结论。缺口由前端画成空心柱 / 灰虚线,明说「未知」。
	//
	// (早先这里补 0 是为了不让折线把相隔一周的两个点连成直线。
	//  现在前端自己按日期轴展开、缺口不参与连线,不需要后端替它铺平。)
	for daily.Next() {
		var p DailyPoint
		if err := daily.Scan(&p.Day, &p.Uplink, &p.Downlink); err != nil {
			return nil, err
		}
		p.Total = p.Uplink + p.Downlink
		result.Daily = append(result.Daily, p)
		result.Uplink += p.Uplink
		result.Downlink += p.Downlink
	}
	if err := daily.Err(); err != nil {
		return nil, err
	}
	result.Total = result.Uplink + result.Downlink

	nodes, err := q.db.QueryContext(ctx, `
		SELECT d.node_id, n.display_name, SUM(d.uplink), SUM(d.downlink)
		  FROM traffic_daily d
		  JOIN nodes n ON n.id = d.node_id
		 WHERE d.user_code = ? AND d.day >= ?
		 GROUP BY d.node_id, n.display_name
		 ORDER BY SUM(d.uplink + d.downlink) DESC`, u.UserCode, since)
	if err != nil {
		return nil, err
	}
	defer nodes.Close()

	for nodes.Next() {
		var s NodeShare
		if err := nodes.Scan(&s.NodeID, &s.DisplayName, &s.Uplink, &s.Downlink); err != nil {
			return nil, err
		}
		s.Total = s.Uplink + s.Downlink
		if result.Total > 0 {
			s.Percent = math.Round(float64(s.Total)/float64(result.Total)*1000) / 10
		}
		result.ByNode = append(result.ByNode, s)
	}
	return result, nodes.Err()
}

// Subscription 是"我的订阅"页面的数据。
type Subscription struct {
	Available bool   `json:"available"`
	Reason    string `json:"reason"`
	// 四种格式的完整地址。不可用时全部为空串,不给一个点了没用的链接。
	BaseURL    string `json:"base_url"`
	URLBase64  string `json:"url_base64"`
	URLURI     string `json:"url_uri"`
	URLSingBox string `json:"url_singbox"`
	// URLClash 是 mihomo(Clash.Meta)的原生 YAML。
	//
	// 与 URLBase64 不是同一份东西的两种包装:通用订阅是分享链接的列表,
	// 而**有些协议没有通用的分享链接**(Snell),只有这一条路能把它们送到
	// Clash 与小火箭用户手上 —— 小火箭认 Clash 格式的订阅,门户上推荐它用这一条。
	// 两条都给出来,并在界面上说清楚差别 —— 只给一条的话,
	// 拿通用订阅的人会看到节点数比管理员说的少,而没有任何提示。
	URLClash string `json:"url_clash"`
	// NodeCount 是物理节点数,与"我的节点"页面的条数一致。
	// EntryCount 是订阅文件里的条目数 —— 配了 IPv6 的节点会多出一条
	// "展示名称-IPV6"。两个数字都给出来,用户导入后数不对才不会来问。
	NodeCount    int     `json:"node_count"`
	IPv6Count    int     `json:"ipv6_count"`
	EntryCount   int     `json:"entry_count"`
	LastAccessAt *string `json:"last_access_at"`
	AccessCount  int64   `json:"access_count"`
}

func (q *Querier) Subscription(ctx context.Context, proxyUserID int64, baseURL string) (*Subscription, error) {
	u, err := q.users.Get(ctx, proxyUserID)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	sub := &Subscription{
		Available:    u.Serviceable(now),
		LastAccessAt: u.SubLastAccessAt,
		AccessCount:  u.SubAccessCount,
	}
	if !sub.Available {
		sub.Reason = unavailableReason(u, now)
		return sub, nil
	}
	if u.SubToken == "" {
		sub.Available = false
		sub.Reason = "订阅地址尚未生成,请联系管理员"
		return sub, nil
	}

	// 条目数按订阅的实际过滤条件算,不能直接用有效入站数 ——
	// 未部署与已下架的入口不会进订阅,数字对不上用户就会来问。
	//
	// 数的是【入口】而不是机器:订阅里一个入口就是一条,
	// 按机器数会比用户在客户端里看到的少一截。
	// IPv6 那一半必须**同时**要求入口开着 ipv6_enabled(V11):
	// 只看机器填没填地址的话,管理员关掉某个入口的 IPv6 之后,
	// 这里仍然把它数进去 —— 门户说有 8 条,用户客户端里只有 7 条。
	//
	// Mieru 入口也要数进来,它们与 sing-box 入口一样会进订阅。
	if err := q.db.QueryRowContext(ctx, `
		SELECT SUM(cnt), SUM(v6) FROM (
			SELECT COUNT(*) AS cnt,
			       COALESCE(SUM(CASE WHEN n.ipv6_address != '' AND i.ipv6_enabled = 1
			                         THEN 1 ELSE 0 END), 0) AS v6
			  FROM node_inbounds i
			  JOIN nodes n ON n.id = i.node_id
			  JOIN `+access.EffectiveInboundsView+` ei ON ei.inbound_id = i.id
			 WHERE ei.proxy_user_id = ? AND i.deleted_at IS NULL AND n.deleted_at IS NULL
			   AND n.status != 'DISABLED' AND n.subscription_enabled = 1
			   AND i.subscription_enabled = 1 AND i.enabled = 1
			   AND i.deployed_protocol != ''
			UNION ALL
			SELECT COUNT(*),
			       COALESCE(SUM(CASE WHEN n.ipv6_address != '' AND m.ipv6_enabled = 1
			                         THEN 1 ELSE 0 END), 0)
			  FROM node_mieru_inbounds m
			  JOIN nodes n ON n.id = m.node_id
			  JOIN `+access.EffectiveMieruInboundsView+` em ON em.mieru_inbound_id = m.id
			 WHERE em.proxy_user_id = ? AND m.deleted_at IS NULL AND n.deleted_at IS NULL
			   AND n.status != 'DISABLED' AND n.subscription_enabled = 1
			   AND m.subscription_enabled = 1 AND m.enabled = 1
			   AND m.deployed_transport != ''
		)`, proxyUserID, proxyUserID).
		Scan(&sub.NodeCount, &sub.IPv6Count); err != nil {
		return nil, err
	}
	sub.EntryCount = sub.NodeCount + sub.IPv6Count

	root := baseURL + "/sub/" + u.SubToken
	sub.BaseURL = root
	sub.URLBase64 = root
	sub.URLURI = root + "?format=uri"
	sub.URLSingBox = root + "?format=sing-box"
	sub.URLClash = root + "?format=clash"
	return sub, nil
}

// ErrNoAccount 表示该代理用户还没有门户登录账号。
var ErrNoAccount = errors.New("尚未开通门户登录")
