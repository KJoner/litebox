// Package nodemem 回答「这台机器有效的物理内存上限是多少」,以及由它决定的唯一一道闸:能不能开 WireGuard 入站。
//
// 为什么不直接用 nodes.mem_total_mb:那一列是 /proc/meminfo 的 MemTotal,它在两个方向上都不等于「上限」——
//
//   - KVM 上 MemTotal 已经扣掉了内核自己占的那一块,一台正好 128 MiB 的机器读出来是 100~118 MiB;
//   - 容器里(LXC、Docker、设了 MemoryMax 的 systemd 服务)真正的上限是 cgroup 给的,MemTotal 可能是宿主机的。
//
// 而且 mem_total_mb 参与 udp_timeout 的分档、进配置哈希,改它的含义会让存量节点凭空变成「待部署」。
// 所以有效上限单独存一列(nodes.mem_limit_mb,迁移 0064)。
//
// 判据是【总上限】而不是此刻空闲多少:空闲内存每秒都在变,拿它当闸门,同一个入口会一会儿能开一会儿不能开。
// Swap 不算:WireGuard 的收发缓冲是热数据,落到 swap 上等于不能用。
//
// 这个包只依赖标准库:节点上的可选 Agent 也用它(见 cmd/litebox-agent)。
package nodemem

import (
	"fmt"
	"strconv"
	"strings"
)

// WireGuardInboundMinMB 是开 WireGuard 入站所需的有效内存下限(MiB)。**全仓库只有这一处。**
//
// 数值的来历见 docs/开发计划/v25 的压测报告:WireGuard 端点在用户态跑 gVisor 网络栈,每个端点常驻
// 2 组 × 128 个 64 KiB 的收包缓冲,再加上收发队列与 TCP 窗口 —— 内存占用随流量涨,不像别的协议那样随连接数涨。
const WireGuardInboundMinMB = 128

const mib = 1 << 20

// Limit 是一次判定的结果。
type Limit struct {
	// MB 是有效上限(MiB,向下取整);0 表示读不出来。
	MB int `json:"mb"`
	// Source 说明取的是哪一个:MEMINFO / PHYSICAL / CGROUP / OPENVZ。
	Source string `json:"source"`
	// MemTotalMB 是 /proc/meminfo 的 MemTotal,只用来在界面上解释差异。
	MemTotalMB int `json:"mem_total_mb"`
}

const (
	SourceMemInfo  = "MEMINFO"
	SourcePhysical = "PHYSICAL"
	SourceCgroup   = "CGROUP"
	SourceOpenVZ   = "OPENVZ"
)

// SourceLabel 是给人看的来源。
func (l Limit) SourceLabel() string {
	switch l.Source {
	case SourcePhysical:
		return "物理内存"
	case SourceCgroup:
		return "cgroup 限制"
	case SourceOpenVZ:
		return "OpenVZ 限制"
	case SourceMemInfo:
		return "系统报告的内存"
	}
	return "未知"
}

// WireGuardInboundBlock 回答「有效内存是 limitMB 的机器能不能开 WireGuard 入站」:能返回空串,不能返回给人看的原因。
//
// limitMB 为 0(还没探测过)时返回空串:建入口本来就不需要机器在线,而下发之前一定会现读一次(前置检查),
// 读不出来时由那里拦。接口、渲染、前置检查、启动、巡检与前端(经接口下发的 wireguard_block)都问这一处。
func WireGuardInboundBlock(limitMB int) string {
	if limitMB <= 0 || limitMB >= WireGuardInboundMinMB {
		return ""
	}
	return fmt.Sprintf("这台机器的有效内存是 %d MiB,低于 WireGuard 入站要求的 %d MiB(不含 Swap,容器按它的内存限制算)。"+
		"WireGuard 在用户态收发数据包,内存占用随流量上涨,在更小的机器上会把整个 sing-box 一起拖垮。"+
		"别的协议不受影响;WireGuard 出站(把这台机器的流量从别的 WireGuard 出去)也不受这条限制",
		limitMB, WireGuardInboundMinMB)
}

// cgroupFiles 是可能写着内存上限的位置。容器里第一、二个就是容器自己的上限;后两个是给 sing-box 服务单独设了
// MemoryMax 的情形(systemd 把它放在服务自己的 cgroup 上)。读不到的跳过。
func cgroupFiles(service string) []string {
	files := []string{
		"/sys/fs/cgroup/memory.max",
		"/sys/fs/cgroup/memory/memory.limit_in_bytes",
	}
	if service != "" {
		files = append(files,
			"/sys/fs/cgroup/system.slice/"+service+".service/memory.max",
			"/sys/fs/cgroup/memory/system.slice/"+service+".service/memory.limit_in_bytes")
	}
	return files
}

// Script 是在节点上采原始数据的脚本,输出交给 Parse。sing-box 的服务名作为第一个位置参数传入,不拼进脚本文本。
//
// /proc/iomem 里只取顶格的 System RAM 行(缩进的是它的子区间,加进来会重复算)。非 root 读到的地址全是 0,
// Parse 会因为对不上 MemTotal 而忽略它。
const Script = `awk '/^MemTotal:/{print "memtotal_kb " $2}' /proc/meminfo 2>/dev/null
sed -n 's/^\([0-9a-f]*-[0-9a-f]*\) : System RAM.*/iomem \1/p' /proc/iomem 2>/dev/null
for f in /sys/fs/cgroup/memory.max /sys/fs/cgroup/memory/memory.limit_in_bytes \
  "/sys/fs/cgroup/system.slice/$1.service/memory.max" \
  "/sys/fs/cgroup/memory/system.slice/$1.service/memory.limit_in_bytes"; do
  [ -r "$f" ] && echo "cgroup $(cat "$f" 2>/dev/null)"
done
awk '$1=="physpages"{print "physpages " $5}' /proc/user_beancounters 2>/dev/null
true`

// Collect 在本机读同样的数据(节点上的 Agent 用),输出格式与 Script 一致。read 通常就是 os.ReadFile。
func Collect(read func(path string) ([]byte, error), service string) string {
	var b strings.Builder
	if raw, err := read("/proc/meminfo"); err == nil {
		for _, line := range strings.Split(string(raw), "\n") {
			if f := strings.Fields(line); len(f) >= 2 && f[0] == "MemTotal:" {
				b.WriteString("memtotal_kb " + f[1] + "\n")
			}
		}
	}
	if raw, err := read("/proc/iomem"); err == nil {
		for _, line := range strings.Split(string(raw), "\n") {
			if rng, ok := strings.CutSuffix(strings.TrimRight(line, " \r"), " : System RAM"); ok && !strings.HasPrefix(rng, " ") {
				b.WriteString("iomem " + rng + "\n")
			}
		}
	}
	for _, path := range cgroupFiles(service) {
		if raw, err := read(path); err == nil {
			b.WriteString("cgroup " + strings.TrimSpace(string(raw)) + "\n")
		}
	}
	if raw, err := read("/proc/user_beancounters"); err == nil {
		for _, line := range strings.Split(string(raw), "\n") {
			if f := strings.Fields(line); len(f) >= 5 && f[0] == "physpages" {
				b.WriteString("physpages " + f[4] + "\n")
			}
		}
	}
	return b.String()
}

// Parse 由采到的原始数据算出有效上限。
func Parse(out string) Limit {
	var memTotal, iomem, cgroup, beancounter int64
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) != 2 {
			continue
		}
		switch f[0] {
		case "memtotal_kb":
			memTotal = parseInt(f[1]) * 1024
		case "iomem":
			iomem += rangeSize(f[1])
		case "cgroup":
			// "max" 解析不出来就是没有限制;cgroup v1 没限制时是一个接近 2^63 的数,取最小值时自然被淘汰。
			cgroup = minPositive(cgroup, parseInt(f[1]))
		case "physpages":
			if pages := parseInt(f[1]); pages > 0 && pages < 1<<40 {
				beancounter = pages * 4096
			}
		}
	}
	if memTotal <= 0 {
		return Limit{}
	}
	limit, source := memTotal, SourceMemInfo
	if phys := roundPhysical(iomem); plausiblePhysical(phys, memTotal) {
		limit, source = phys, SourcePhysical
	}
	if cgroup > 0 && cgroup < limit {
		limit, source = cgroup, SourceCgroup
	}
	if beancounter > 0 && beancounter < limit {
		limit, source = beancounter, SourceOpenVZ
	}
	return Limit{MB: int(limit / mib), Source: source, MemTotalMB: int(memTotal / mib)}
}

// roundPhysical 补上 System RAM 里固定缺的那一点(640K~1M 的空洞、ACPI 表):它们加起来不到 3 MiB,
// 而内存条与虚拟机的规格总是 16 MiB 的整数倍。不补的话一台正好 128 MiB 的机器会读成 127。
func roundPhysical(n int64) int64 {
	if n <= 0 {
		return 0
	}
	const step = 16 * mib
	if up := (n + step - 1) / step * step; up-n <= 3*mib {
		return up
	}
	return n
}

// plausiblePhysical 判断 /proc/iomem 加出来的数是不是【这台机器自己的】。
//
// 容器里读到的 iomem 是宿主机的(或者全 0),拿它当上限会把一台 122 MiB 的 LXC 认成 64 GiB。
// 内核自己占的那一块在小机器上是一二十 MiB、大机器上按比例,超出这个范围就不认。
func plausiblePhysical(phys, memTotal int64) bool {
	return phys >= memTotal && phys <= memTotal+memTotal/4+48*mib
}

func parseInt(s string) int64 {
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n < 0 {
		return 0
	}
	return n
}

func minPositive(a, b int64) int64 {
	if b <= 0 {
		return a
	}
	if a <= 0 || b < a {
		return b
	}
	return a
}

// rangeSize 是 "00100000-07fdffff" 这样一段(两端都含)的字节数。
func rangeSize(s string) int64 {
	lo, hi, ok := strings.Cut(s, "-")
	if !ok {
		return 0
	}
	a, err1 := strconv.ParseUint(lo, 16, 63)
	b, err2 := strconv.ParseUint(hi, 16, 63)
	if err1 != nil || err2 != nil || b <= a {
		return 0
	}
	return int64(b - a + 1)
}
