// Package agentproto 是可选节点 Agent(VNext AGENT01–06)与主控之间的上报格式,两边共用。
// 单独成包、只依赖标准库:Agent 仅引用本包和 nodemem,主控那一侧的 node / sshx / 数据库一概不进,
// 否则一个只做采集的常驻进程会带上整个面板的依赖,常驻内存目标(空闲 ≤ 12 MiB)无从谈起。
//
// 这一版的 Agent 只做一件事:**状态采集**(CPU、内存、磁盘、负载、开机时长、网卡速率),
// 由节点主动 HTTPS 推给主控,接替 SSH 那一路的资源采集。配置下发、服务启停、探测仍然走 SSH ——
// 在「写入者切换的世代隔离」做完并验证之前,不让 Agent 碰节点上的任何配置。
//
// 默认关;只有管理员对某台机器显式启用、且探测到的内存足够时才装。随时可以卸载回 SSH,
// 卸载只移除 Agent 本身,不动 sing-box 与它的配置。
package agentproto

// ProtocolVersion 是上报格式的版本。主控认不得更高的版本时拒收,不按猜的去解析。
const ProtocolVersion = 1

// Sample 是一次采样。字段与 node_metrics 一一对应,单位与 SSH 那一路完全相同 ——
// 两条路写进同一张表,口径不同的话曲线会在切换那一刻跳一下,而管理员会以为机器出了事。
type Sample struct {
	// Seq 在同一个 BootID 内严格递增;主控按 (BootID, Seq) 去重,重传不会重复入库。
	Seq int64 `json:"seq"`
	// BootID 是采这个样本时的开机 ID(R08)。宿主重启前没发出去的旧样本跟着新开机的样本一起补发时,
	// 靠它分清各自属于哪一段 —— 按上报时的 BootID 整批算的话,旧样本会冒充新开机的序号。
	// 为空(旧版本 Agent)时按 Report.BootID 算。
	BootID        string  `json:"boot_id,omitempty"`
	CollectedAt   string  `json:"collected_at"` // RFC3339 UTC
	CPUPercent    float64 `json:"cpu_percent"`
	MemTotalKB    int64   `json:"mem_total_kb"`
	MemUsedKB     int64   `json:"mem_used_kb"`
	NetRxBps      int64   `json:"net_rx_bps"`
	NetTxBps      int64   `json:"net_tx_bps"`
	Load1         float64 `json:"load1"`
	UptimeSeconds int64   `json:"uptime_seconds"`
	DiskTotalKB   int64   `json:"disk_total_kb"`
	DiskUsedKB    int64   `json:"disk_used_kb"`
}

// Report 是一次上报。Samples 里可以有之前没发出去、从本地队列补发的旧样本。
type Report struct {
	// 这两个字段由主控接收时填充，禁止从网络反序列化。
	ObservedIP    string `json:"-"`
	NormalSeconds int    `json:"-"`
	// 已确认对端是旧主控后，只带一个能力位，便于在线升级时再次协商。
	Offer int `json:"cap,omitempty"`
	// 首次仍发送完整 v1 样本。旧面板忽略扩展字段，只有明确确认后才发精简帧。
	Info     *SystemInfo `json:"info,omitempty"`
	Frame    *Frame      `json:"metrics,omitempty"`
	Protocol int         `json:"protocol"`
	NodeID   int64       `json:"node_id"`
	Version  string      `json:"version"`
	// BootID 取自 /proc/sys/kernel/random/boot_id;机器重启之后 Seq 按新开机重新计数,靠它分开两段。
	// Agent 进程自己重启不换 BootID,Seq 从本次开机的单调时间构造。
	BootID  string   `json:"boot_id"`
	Samples []Sample `json:"samples"`
	// Dropped 是本地队列满了丢掉的样本数(从上次成功上报起)。主控把它记下来,
	// 曲线上那一段是缺口,不是 0。只给旧版本主控看;新主控用 DroppedCum。
	Dropped int64 `json:"dropped"`
	// DroppedCum 是这份 Agent 状态从建立起累计丢掉的样本数,只增不减(R08)。主控按与上一次的差值累加:
	// 应答丢了、同一份上报重发时差值为 0,不会把同一批丢弃算两遍。nil 表示旧版本 Agent。
	DroppedCum *int64 `json:"dropped_cum,omitempty"`
	// RSSKB 是 Agent 自己此刻的常驻内存(/proc/self/status 的 VmRSS),AGENT06 的资源目标靠它核对。
	RSSKB int64 `json:"rss_kb"`
	// MemLimitMB / MemLimitSource 是此刻有效的物理内存上限(v25,算法与面板走 SSH 时同一份:nodemem)。
	// 机器降配或容器限额改小之后一分钟内主控就知道,不必等下一轮巡检;0 表示读不出来或旧版本 Agent。
	MemLimitMB     int    `json:"mem_limit_mb,omitempty"`
	MemLimitSource string `json:"mem_limit_source,omitempty"`
}

// Reply 是主控的应答。Agent 只有拿到一份能解析、带 accepted 字段的应答才清掉这一批(R08):
// 反代出错页、登录页、空响应都可能是 200,把它们当成确认的话,这一批样本就悄悄没了。
type Reply struct {
	Compact  int `json:"compact,omitempty"`
	Watch    int `json:"watch,omitempty"`
	Accepted int `json:"accepted"`
	// Handled 是这一批里主控已经处理过的样本数(入库 + 重复 + 时间不可信),应当等于发出去的条数。
	Handled int `json:"handled"`
	// IntervalSeconds 是主控希望的采集间隔,Agent 照它调整(主控一处改,不用逐台改配置)。
	IntervalSeconds int `json:"interval_seconds"`
}

// Config 是节点上 /etc/litebox-agent/agent.json 的内容(0600,里面有令牌)。
type Config struct {
	Monitor *Monitor `json:"monitor,omitempty"`
	Server  string   `json:"server"`
	NodeID  int64    `json:"node_id"`
	Token   string   `json:"token"`
	// Iface 是计量网卡;空串 = 默认路由那一块(与主机流量同一个约定)。
	Iface string `json:"iface"`
}

// 节点上的路径。卸载时一起删,别的一概不碰。
const (
	BinaryPath  = "/opt/litebox/litebox-agent"
	ConfigDir   = "/etc/litebox-agent"
	ConfigPath  = "/etc/litebox-agent/agent.json"
	StateDir    = "/var/lib/litebox-agent"
	ServiceName = "litebox-agent"
	// SingBoxService 是 sing-box 的服务名(与 deployment.DefaultLayout 相同,由测试钉着):
	// 给它单独设了 MemoryMax 的机器上,有效内存上限要按它自己的 cgroup 算。
	SingBoxService = "litebox-singbox"
	// ReportPath 是主控上接收上报的路径(不在 /api/ 下:那里是管理员会话认证)。
	ReportPath = "/agent/v1/report"
	// QueueLimit 是升级时允许读入的旧版队列上限，新样本只保留内存快照。
	QueueLimit = 720
	// DefaultInterval 是旧版协议默认上报间隔(秒)。
	DefaultInterval = 60
)
