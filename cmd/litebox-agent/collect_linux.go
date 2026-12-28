package main

import (
	"math"
	"os"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/litebox/litebox/internal/agentproto"
	"github.com/litebox/litebox/internal/nodemem"
)

type collector struct {
	cfg                *agentproto.Monitor
	info               agentproto.SystemInfo
	group              containerStats
	frame              agentproto.Frame
	sampled            [12]time.Time
	busy, total, usage int64
	lastCPU            time.Time
	interfaces         []string
	net                network
}

func newCollector(cfg agentproto.Config) *collector {
	c := &collector{cfg: cfg.Monitor}
	if len(c.cfg.Interfaces) == 0 && cfg.Iface != "" {
		c.cfg.Interfaces = []string{cfg.Iface}
	}
	c.group = detect(&c.info, c.cfg)
	return c
}

// 按上次实际采集时间调度。允许 ticker 的轻微抖动，切换模式不重建任务。
func (c *collector) collect(now time.Time, live bool) {
	m, f := c.cfg, &c.frame
	due := func(k, normal, fast int) bool {
		if live {
			normal = min(normal, fast)
		}
		if now.Sub(c.sampled[k]) < seconds(normal)-50*time.Millisecond {
			return false
		}
		c.sampled[k] = now
		return true
	}
	if due(10, m.System, m.System) && c.info.Cores != 0 {
		c.group = detect(&c.info, m)
	}
	var mem []byte
	if due(0, 60, 60) {
		c.capacity()
		limit := nodemem.Parse(nodemem.Collect(func(path string) ([]byte, error) {
			b, err := os.ReadFile(path)
			if path == "/proc/meminfo" {
				mem = b
			}
			return b, err
		}, agentproto.SingBoxService))
		c.info.LimitMB, c.info.LimitSource = limit.MB, limit.Source
		if up := bootMillis(); up > 0 {
			f.Uptime = up / 1000
			f.Degraded &^= agentproto.BadUptime
		} else {
			f.Degraded |= agentproto.BadUptime
		}
	}
	if due(1, m.CPU, 1) {
		c.cpu(now)
	}
	ram, swap := due(2, m.Memory, 1), due(3, 10, 5)
	if ram || swap {
		if mem == nil {
			c.memory(readTrim("/proc/meminfo"), ram, swap)
		} else {
			c.memory(string(mem), ram, swap)
		}
	}
	if due(4, m.Disk, 30) {
		var st syscall.Statfs_t
		if syscall.Statfs(m.Mount, &st) == nil && st.Blocks > 0 && st.Type != 0x9fa0 && st.Type != 0x62656572 && st.Type != 0x1021994 {
			f.Disk = int64(st.Blocks) * st.Bsize / 1024
			f.DiskUsed = int64(st.Blocks-st.Bfree) * st.Bsize / 1024
			f.Degraded &^= agentproto.BadDisk
			if c.group.container {
				f.Degraded |= agentproto.UnverifiedQuota
			}
		} else {
			f.Degraded |= agentproto.BadDisk
		}
	}
	if due(5, m.Load, 5) {
		if n, err := strconv.ParseFloat(first(readTrim("/proc/loadavg")), 64); err == nil {
			f.Load = math.Round(n*100) / 100
			f.Degraded &^= agentproto.BadLoad
		} else {
			f.Degraded |= agentproto.BadLoad
		}
	}
	if due(6, m.Connections, 5) {
		sockets := readTrim("/proc/net/sockstat") + "\n" + readTrim("/proc/net/sockstat6")
		count := func(key string) int64 { return number(first(strings.TrimPrefix(field(sockets, key), "inuse "))) }
		if tcp, udp := count("TCP"), count("UDP"); tcp >= 0 && udp >= 0 {
			f.TCP, f.UDP = tcp+max(0, count("TCP6")), udp+max(0, count("UDP6"))
			f.Degraded &^= agentproto.BadSockets
		} else {
			f.Degraded |= agentproto.BadSockets
		}
	}
	if due(7, 30, 30) {
		f.RSS = stat(readTrim("/proc/self/status"), "VmRSS")
	}
	if due(8, 10, 10) || len(c.interfaces) == 0 {
		c.interfaces = selectIfaces(m)
	}
	if due(9, m.Network, 1) {
		values, key := readNetwork(c.interfaces)
		// 速率分母用读完计数器的单调时间，不使用 ticker 计划时间。
		c.net.update(f, time.Now(), values, key)
		if key != "" {
			c.info.Network = key
		}
	}
	f.Time = now.UnixMilli()
}
func (c *collector) snapshot() agentproto.Frame {
	f := c.frame
	if !enabled(c.cfg.Peak) {
		f.RxPeak, f.TxPeak = 0, 0
	}
	c.net.rx, c.net.tx, c.net.elapsed = 0, 0, 0
	c.frame.RxPeak, c.frame.TxPeak, c.frame.Interval = 0, 0, 0
	c.frame.RxRate, c.frame.TxRate, c.frame.Reset = 0, 0, false
	return f
}

func selectIfaces(m *agentproto.Monitor) []string {
	allowed := func(n string) bool {
		return n != "" && n != "lo" && !strings.ContainsAny(n, "/ \t") && !slices.Contains(m.Exclude, n)
	}
	var out []string
	if len(m.Interfaces) > 0 {
		for _, n := range m.Interfaces {
			if allowed(n) && !slices.Contains(out, n) {
				out = append(out, n)
			}
		}
		return out
	}
	// 双栈相同出口只计一次。按路由优先级各选一个出口，忽略隧道与桥接设备。
	for _, path := range []string{"/proc/net/route", "/proc/net/ipv6_route"} {
		best := ""
		cost := int64(math.MaxInt64)
		for line := range strings.SplitSeq(readTrim(path), "\n") {
			f := strings.Fields(line)
			var n string
			var metric int64
			if len(f) >= 10 && len(f[0]) == 32 && f[0] == strings.Repeat("0", 32) && f[1] == "00" {
				n = f[9]
				metric, _ = strconv.ParseInt(f[5], 16, 64)
			} else if len(f) >= 8 && f[1] == "00000000" && f[7] == "00000000" {
				n = f[0]
				metric = number(f[6])
			} else {
				continue
			}
			if !allowed(n) || metric < 0 || metric >= cost {
				continue
			}
			if strings.HasPrefix(n, "docker") || strings.HasPrefix(n, "veth") || strings.HasPrefix(n, "br-") || strings.HasPrefix(n, "wg") || strings.HasPrefix(n, "tun") || strings.HasPrefix(n, "tailscale") {
				continue
			}
			best, cost = n, metric
		}
		if best != "" && !slices.Contains(out, best) {
			out = append(out, best)
		}
	}
	return out
}

type counters struct{ rx, tx int64 }

func readNetwork(names []string) ([]counters, string) {
	if len(names) == 0 {
		return nil, ""
	}
	data := readTrim("/proc/net/dev")
	vals := make([]counters, len(names))
	var key strings.Builder
	for i, n := range names {
		f := strings.Fields(field(data, n))
		if len(f) < 9 {
			return nil, ""
		}
		rx, tx := number(f[0]), number(f[8])
		if rx < 0 || tx < 0 {
			return nil, ""
		}
		vals[i] = counters{rx, tx}
		if i > 0 {
			key.WriteByte(',')
		}
		key.WriteString(n + "@" + readTrim("/sys/class/net/"+n+"/ifindex"))
	}
	return vals, key.String()
}

type network struct {
	last    time.Time
	key     string
	prev    []counters
	elapsed time.Duration
	rx, tx  int64
}

func (n *network) update(f *agentproto.Frame, now time.Time, values []counters, key string) {
	if len(values) == 0 {
		f.Degraded |= agentproto.BadNetwork
		f.RxRate, f.TxRate, f.RxPeak, f.TxPeak, f.Interval = 0, 0, 0, 0, 0
		n.elapsed, n.rx, n.tx = 0, 0, 0
		n.last = time.Time{}
		return
	}
	f.Degraded &^= agentproto.BadNetwork
	dt := now.Sub(n.last)
	reset := key != n.key || len(values) != len(n.prev)
	var rx, tx int64
	for i, v := range values {
		if !reset && (v.rx < n.prev[i].rx || v.tx < n.prev[i].tx) {
			reset = true
		}
		rx += v.rx
		tx += v.tx
	}
	if reset || n.last.IsZero() || dt <= 0 {
		f.Reset = f.Reset || reset && n.key != ""
		n.elapsed, n.rx, n.tx = 0, 0, 0
		f.RxRate, f.TxRate, f.RxPeak, f.TxPeak, f.Interval = 0, 0, 0, 0, 0
	} else {
		dx, dy := rx-f.Rx, tx-f.Tx
		n.rx += dx
		n.tx += dy
		n.elapsed += dt
		f.RxRate = int64(float64(n.rx) / n.elapsed.Seconds())
		f.TxRate = int64(float64(n.tx) / n.elapsed.Seconds())
		f.RxPeak = max(f.RxPeak, int64(float64(dx)/dt.Seconds()))
		f.TxPeak = max(f.TxPeak, int64(float64(dy)/dt.Seconds()))
		f.Interval = n.elapsed.Milliseconds()
	}
	f.Rx, f.Tx = rx, tx
	n.last, n.prev, n.key = now, values, key
}
