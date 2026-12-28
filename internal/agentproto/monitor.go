package agentproto

import "time"

const (
	MetricsType    = "application/vnd.litebox.metrics+json"
	CompactVersion = 1
	NormalSeconds  = 5
	LeaseSeconds   = 30
)

// Monitor 的时间单位均为秒。零值继承默认值，显式配置优先于主控。
type Monitor struct {
	Mode         string   `json:"mode,omitempty"`
	Dynamic      *bool    `json:"dynamic_report,omitempty"`
	Normal       int      `json:"normal_interval,omitempty"`
	Eco          int      `json:"eco_interval,omitempty"`
	Realtime     int      `json:"realtime_interval,omitempty"`
	TTL          int      `json:"realtime_ttl,omitempty"`
	CPU          int      `json:"cpu_interval,omitempty"`
	Memory       int      `json:"memory_interval,omitempty"`
	Network      int      `json:"network_interval,omitempty"`
	Disk         int      `json:"disk_interval,omitempty"`
	Load         int      `json:"load_interval,omitempty"`
	Connections  int      `json:"connection_interval,omitempty"`
	System       int      `json:"system_info_interval,omitempty"`
	Mount        string   `json:"mount,omitempty"`
	Interfaces   []string `json:"interfaces,omitempty"`
	Exclude      []string `json:"exclude_interfaces,omitempty"`
	Peak         *bool    `json:"report_peak,omitempty"`
	PreferCgroup *bool    `json:"prefer_cgroup,omitempty"`
	Connect      int      `json:"connect_timeout,omitempty"`
	Write        int      `json:"write_timeout,omitempty"`
	RetryMin     int      `json:"reconnect_min,omitempty"`
	RetryMax     int      `json:"reconnect_max,omitempty"`
	Jitter       *bool    `json:"reconnect_jitter,omitempty"`
	FileLog      bool     `json:"file_enabled,omitempty"`
	LogMB        int      `json:"max_size_mb,omitempty"`
	LogFiles     int      `json:"max_files,omitempty"`
}

// SystemInfo 在注册和变化时发送。Session 绑定本次进程，网卡标识包含 ifindex。
type SystemInfo struct {
	Base        int     `json:"base,omitempty"`
	Session     int64   `json:"session"`
	OS          string  `json:"os"`
	Kernel      string  `json:"kernel"`
	CPU         string  `json:"cpu"`
	Cores       float64 `json:"cores"`
	Virtual     string  `json:"virtual"`
	Cgroup      int     `json:"cgroup"`
	LXCFS       bool    `json:"lxcfs"`
	Network     string  `json:"network"`
	Mount       string  `json:"mount"`
	LimitMB     int     `json:"limit_mb"`
	LimitSource string  `json:"limit_source"`
}

// Frame 的序号与 v1 共用水位。速率单位 B/s，容量 KiB，时间为 Unix 毫秒。
// Info 只随变更事件发送，其他帧依赖已认证的注册信息。
type Frame struct {
	Node     int64       `json:"n"`
	Session  int64       `json:"s"`
	Seq      int64       `json:"q"`
	Time     int64       `json:"t"`
	Period   int         `json:"p"`
	RSS      int64       `json:"r"`
	CPU      float64     `json:"c"`
	Memory   int64       `json:"m"`
	Used     int64       `json:"u"`
	Swap     int64       `json:"w,omitempty"`
	SwapUsed int64       `json:"z,omitempty"`
	Disk     int64       `json:"d"`
	DiskUsed int64       `json:"e"`
	Load     float64     `json:"l"`
	Uptime   int64       `json:"a"`
	TCP      int64       `json:"tcp"`
	UDP      int64       `json:"udp"`
	Rx       int64       `json:"x"`
	Tx       int64       `json:"y"`
	RxRate   int64       `json:"i"`
	TxRate   int64       `json:"o"`
	RxPeak   int64       `json:"h,omitempty"`
	TxPeak   int64       `json:"j,omitempty"`
	Interval int64       `json:"ms"`
	Degraded int         `json:"err,omitempty"`
	Reset    bool        `json:"reset,omitempty"`
	Info     *SystemInfo `json:"info,omitempty"`
}

const (
	BadCPU = 1 << iota
	BadMemory
	BadNetwork
	BadDisk
	UnverifiedQuota
	BadSockets
	BadLoad
	BadSwap
	BadUptime
)

func (f Frame) Sample(seq int64) Sample {
	return Sample{Seq: seq, CollectedAt: time.UnixMilli(f.Time).UTC().Format(time.RFC3339),
		CPUPercent: f.CPU, MemTotalKB: f.Memory, MemUsedKB: f.Used, NetRxBps: f.RxRate, NetTxBps: f.TxRate, Load1: f.Load,
		UptimeSeconds: f.Uptime, DiskTotalKB: f.Disk, DiskUsedKB: f.DiskUsed}
}
