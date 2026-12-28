package main

import (
	"io"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/litebox/litebox/internal/agentproto"
)

// sysfs 小文件经常声明 4096 字节却只含几位数字。栈上缓冲避免每秒按声明长度分配。
func readTrim(path string) string {
	file, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer file.Close()
	var buf [8192]byte
	// 直接调用 File.Read，避免通过 io.Reader 接口让缓冲区逃逸到堆。
	for n := 0; n < len(buf); {
		count, err := file.Read(buf[n:])
		n += count
		if err == io.EOF {
			return strings.TrimSpace(string(buf[:n]))
		}
		if err != nil || count == 0 {
			return ""
		}
	}
	b, _ := os.ReadFile(path)
	return strings.TrimSpace(string(b))
}
func first(s string) string { a, _, _ := strings.Cut(s, " "); return a }
func number(s string) int64 {
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return -1
	}
	return n
}
func bootMillis() int64 {
	up, _ := strconv.ParseFloat(first(readTrim("/proc/uptime")), 64)
	return int64(up * 1000)
}
func exists(path string) bool { _, err := os.Stat(path); return err == nil }
func field(data, key string) string {
	for l := range strings.SplitSeq(data, "\n") {
		k, v, ok := strings.Cut(l, ":")
		if !ok {
			k, v, _ = strings.Cut(l, " ")
		}
		if strings.TrimSpace(k) == key {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
func stat(data, key string) int64 { return number(first(field(data, key))) }

const cg = "/sys/fs/cgroup"

type containerStats struct {
	cpu, acct, mem, cpuset string
	container              bool
}

func detect(info *agentproto.SystemInfo, m *agentproto.Monitor) containerStats {
	info.Mount = m.Mount
	for line := range strings.SplitSeq(readTrim("/etc/os-release"), "\n") {
		if v, ok := strings.CutPrefix(line, "PRETTY_NAME="); ok {
			info.OS = strings.Trim(v, "\x22")
			break
		}
	}
	info.Kernel = readTrim("/proc/sys/kernel/osrelease")
	cpu := readTrim("/proc/cpuinfo")
	info.CPU = strings.Clone(field(cpu, "model name"))
	if info.CPU == "" {
		info.CPU = strings.Clone(field(cpu, "Hardware"))
	}
	if info.CPU == "" {
		info.CPU = runtime.GOARCH
	}
	mounts := readTrim("/proc/self/mountinfo")
	info.LXCFS = strings.Contains(mounts, "lxcfs")
	kind := readTrim("/run/systemd/container")
	if kind == "" {
		for v := range strings.SplitSeq(readTrim("/proc/1/environ"), "\x00") {
			if strings.HasPrefix(v, "container=") {
				kind = strings.TrimPrefix(v, "container=")
				break
			}
		}
	}
	dmi := strings.ToLower(readTrim("/sys/class/dmi/id/product_name") + " " + readTrim("/sys/class/dmi/id/sys_vendor"))
	switch {
	case exists("/.dockerenv") || kind == "docker":
		info.Virtual = "Docker"
	case kind == "podman" || exists("/run/.containerenv"):
		info.Virtual = "Podman"
	case exists("/proc/vz") && !exists("/proc/bc"):
		info.Virtual = "OpenVZ"
	case kind == "lxc" || info.LXCFS || strings.Contains(readTrim("/proc/1/cgroup"), "lxc"):
		info.Virtual = "LXC"
	case strings.Contains(dmi, "kvm") || strings.Contains(dmi, "qemu") || strings.Contains(cpu, "hypervisor"):
		info.Virtual = "KVM/VM"
	default:
		info.Virtual = "物理机或未知"
	}
	c := containerStats{container: info.Virtual == "LXC" || info.Virtual == "Docker" || info.Virtual == "Podman" || info.Virtual == "OpenVZ"}
	// 监控容器根而非 Agent 自己的 systemd 服务组（其 MemoryMax 只有 48 MiB）。
	if exists(cg + "/cgroup.controllers") {
		info.Cgroup = 2
		c.cpu, c.acct, c.mem, c.cpuset = cg, cg, cg, cg
	} else if exists(cg+"/memory") || exists(cg+"/cpu") {
		info.Cgroup = 1
		c.cpu, c.acct, c.mem, c.cpuset = cg+"/cpu", cg+"/cpuacct", cg+"/memory", cg+"/cpuset"
		if !exists(c.cpu) && exists(cg+"/cpu,cpuacct") {
			c.cpu = cg + "/cpu,cpuacct"
			c.acct = c.cpu
		}
	}
	if !enabled(m.PreferCgroup) {
		c.cpu, c.mem, c.acct, c.cpuset = "", "", "", ""
	}
	return c
}

func cpuCount(list string) int {
	n := 0
	for part := range strings.SplitSeq(list, ",") {
		lo, hi, rng := strings.Cut(part, "-")
		a, b := number(lo), number(hi)
		if a < 0 || rng && b < a {
			return 0
		}
		if rng {
			n += int(b - a + 1)
		} else {
			n++
		}
	}
	return n
}
func (c *collector) capacity() {
	cores := float64(runtime.NumCPU())
	if n := cpuCount(field(readTrim("/proc/self/status"), "Cpus_allowed_list")); n > 0 {
		cores = min(cores, float64(n))
	}
	g := c.group
	if g.cpu != "" {
		quota, period := int64(-1), int64(-1)
		list := readTrim(g.cpuset + "/cpuset.cpus.effective")
		if c.info.Cgroup == 2 {
			if f := strings.Fields(readTrim(g.cpu + "/cpu.max")); len(f) == 2 {
				quota, period = number(f[0]), number(f[1])
			}
		} else {
			list = readTrim(g.cpuset + "/cpuset.cpus")
			quota, period = number(readTrim(g.cpu+"/cpu.cfs_quota_us")), number(readTrim(g.cpu+"/cpu.cfs_period_us"))
		}
		if n := cpuCount(list); n > 0 {
			cores = min(cores, float64(n))
		}
		if quota > 0 && period > 0 {
			cores = min(cores, float64(quota)/float64(period))
		}
	}
	if c.info.Cores != cores {
		c.lastCPU = time.Time{}
	}
	c.info.Cores = cores
}
func (c *collector) cpu(now time.Time) {
	f := &c.frame
	usage := int64(-1)
	if c.group.acct != "" && c.group.container {
		if c.info.Cgroup == 2 {
			usage = stat(readTrim(c.group.acct+"/cpu.stat"), "usage_usec")
		} else if n := number(readTrim(c.group.acct + "/cpuacct.usage")); n >= 0 {
			usage = n / 1000
		}
	}
	if usage >= 0 {
		if !c.lastCPU.IsZero() && usage >= c.usage && now.After(c.lastCPU) {
			f.CPU = percent(float64(usage-c.usage), now.Sub(c.lastCPU).Seconds()*1e6*c.info.Cores)
		}
		c.usage, c.lastCPU = usage, now
		f.Degraded &^= agentproto.BadCPU
		c.total = 0
		return
	}
	c.lastCPU = time.Time{}
	line, _, _ := strings.Cut(readTrim("/proc/stat"), "\n")
	fields := strings.Fields(line)
	if len(fields) < 5 || fields[0] != "cpu" {
		f.Degraded |= agentproto.BadCPU
		return
	}
	var total, busy int64
	// guest/guest_nice 已经计在 user/nice 内。
	for i, x := range fields[1:min(9, len(fields))] {
		v := number(x)
		if v < 0 {
			f.Degraded |= agentproto.BadCPU
			return
		}
		total += v
		if i != 3 && i != 4 {
			busy += v
		}
	}
	if total > c.total && c.total > 0 && busy >= c.busy {
		f.CPU = percent(float64(busy-c.busy), float64(total-c.total))
	}
	c.total, c.busy = total, busy
	f.Degraded &^= agentproto.BadCPU
	if c.group.container && !c.info.LXCFS {
		f.Degraded |= agentproto.BadCPU
	}
}
func percent(delta, capacity float64) float64 {
	if capacity <= 0 {
		return 0
	}
	return math.Round(min(100, max(0, 100*delta/capacity))*100) / 100
}

func (c *collector) memory(mem string, ram, swap bool) {
	f := &c.frame
	g := c.group
	limit, used, swapMax, swapUsed := int64(-1), int64(-1), int64(-1), int64(-1)
	if g.mem != "" && g.container {
		get := func(key string) int64 { return number(readTrim(filepath.Join(g.mem, key))) }
		if c.info.Cgroup == 2 {
			if ram {
				limit, used = get("memory.max"), get("memory.current")
			}
			if swap {
				swapMax, swapUsed = get("memory.swap.max"), get("memory.swap.current")
			}
		} else {
			limit, used = get("memory.limit_in_bytes"), get("memory.usage_in_bytes")
			if swap {
				swapMax = get("memory.memsw.limit_in_bytes") - limit
				swapUsed = get("memory.memsw.usage_in_bytes") - used
			}
		}
	}
	if ram {
		total, avail := stat(mem, "MemTotal"), stat(mem, "MemAvailable")
		if avail < 0 && stat(mem, "MemFree") >= 0 {
			avail = stat(mem, "MemFree") + max(0, stat(mem, "Buffers")) + max(0, stat(mem, "Cached"))
		}
		f.Degraded &^= agentproto.BadMemory
		if limit > 0 && limit < 1<<60 && (total <= 0 || limit/1024 <= total) {
			total = limit / 1024
			if used >= 0 {
				stats := readTrim(g.mem + "/memory.stat")
				cache := stat(stats, "total_inactive_file")
				if cache < 0 {
					cache = stat(stats, "inactive_file")
				}
				avail = total - min(total, max(0, used-max(0, cache))/1024)
			} else if !c.info.LXCFS {
				avail = -1
			}
		} else if g.container && !c.info.LXCFS {
			f.Degraded |= agentproto.BadMemory
		}
		if total > 0 && avail >= 0 {
			f.Memory, f.Used = total, max(0, total-avail)
		} else {
			f.Degraded |= agentproto.BadMemory
		}
	}
	if swap {
		total, free := stat(mem, "SwapTotal"), stat(mem, "SwapFree")
		f.Degraded &^= agentproto.BadSwap
		if swapMax >= 0 && swapMax < 1<<60 && swapUsed >= 0 {
			if total < 0 {
				total = swapMax / 1024
			}
			total = min(total, swapMax/1024)
			free = max(0, total-swapUsed/1024)
		} else if g.container && !c.info.LXCFS {
			f.Degraded |= agentproto.BadSwap
		}
		if total >= 0 && free >= 0 {
			f.Swap, f.SwapUsed = total, max(0, total-free)
		} else {
			f.Degraded |= agentproto.BadSwap
		}
	}
}
