package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/litebox/litebox/internal/agentproto"
)

func TestFirstSampleAndCadence(t *testing.T) {
	m, _ := defaults(nil)
	c := newCollector(agentproto.Config{Monitor: m})
	t0 := time.Now()
	c.collect(t0, false)
	if c.frame.Memory <= 0 || c.info.Cores <= 0 || c.frame.Uptime <= 0 || c.frame.Disk <= 0 {
		t.Fatalf("首次采样缺失 %+v", c)
	}
	c.collect(t0.Add(time.Second), false)
	if c.sampled[1] != t0 || c.sampled[2] != t0 || c.sampled[9] == t0 {
		t.Fatal("常规采集周期错误")
	}
	c.collect(t0.Add(2*time.Second), true)
	if c.sampled[1] == t0 || c.sampled[2] == t0 || c.sampled[4] != t0 {
		t.Fatal("实时采集周期错误")
	}
	c.collect(t0.Add(30*time.Second), true)
	if c.sampled[4] == t0 || c.sampled[0] != t0 {
		t.Fatal("磁盘与配额周期错误")
	}
}

func TestControllerUpgrade(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		var rep agentproto.Report
		ack := agentproto.Reply{Compact: 1, Accepted: 1, Handled: 1, IntervalSeconds: 1}
		if calls < 4 {
			if err := json.NewDecoder(r.Body).Decode(&rep); err != nil {
				t.Error(err)
			}
		}
		switch calls {
		case 1:
			ack.Compact = 0
			ack.IntervalSeconds = 10
		case 2:
			if rep.Offer != 1 || rep.Info != nil || rep.Frame != nil {
				t.Error("兼容模式不应重复注册信息")
			}
		case 3:
			if rep.Frame == nil || rep.Info == nil {
				t.Error("主控升级后需要重新注册")
			}
		case 4:
			if r.Header.Get("Content-Type") != agentproto.MetricsType {
				t.Error("未切换至精简模式")
			}
			cancel()
		}
		json.NewEncoder(w).Encode(ack)
	}))
	m, _ := defaults(nil)
	cfg := agentproto.Config{Monitor: m, Server: srv.URL, Token: "test", NodeID: 1}
	a := agent{cfg: cfg, http: newClient(*m), col: newCollector(cfg), state: t.TempDir()}
	a.run(ctx)
	srv.Close()
	if calls != 4 {
		t.Fatal(calls)
	}
}

func TestLogRotation(t *testing.T) {
	dir := t.TempDir()
	w := rotatingLog{dir: dir, limit: 8, files: 3}
	for i := 0; i < 8; i++ {
		if _, err := w.Write([]byte(fmt.Sprintf("日志%d", i))); err != nil {
			t.Fatal(err)
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 3 {
		t.Fatal(entries, err)
	}
	if readTrim(filepath.Join(dir, "agent.log.2")) != "日志5" {
		t.Fatal("旧日志滚动错误")
	}
}
func TestIntervals(t *testing.T) {
	m, _ := defaults(nil)
	now := time.Now()
	p := cadence{cfg: m}
	if p.period(now) != 5 {
		t.Fatal(p)
	}
	for i := 0; i < 100; i++ {
		p.watch = 1
		p.expires = now.Add(30 * time.Second)
		if p.period(now) != 1 || p.period(p.expires) != 5 {
			t.Fatal("租约失效")
		}
		p.watch = 3
		if p.period(now) != 3 {
			t.Fatal(p)
		}
		p.watch = 2
		if p.period(now) != 5 {
			t.Fatal("非法远程间隔")
		}
	}
	p.watch = 1
	m.Mode = "eco"
	m.Realtime = 3
	if p.period(now) != 3 || p.period(p.expires) != 10 {
		t.Fatal(p)
	}
	no := false
	m.Dynamic = &no
	if p.period(now) != 10 {
		t.Fatal(p)
	}
	if _, err := defaults(&agentproto.Monitor{Normal: -1}); err == nil {
		t.Fatal("配置越界")
	}
}
func TestNetworkWindow(t *testing.T) {
	c := collector{cfg: &agentproto.Monitor{}}
	now := time.Now()
	update := func(ms int, rx, tx int64, key string) {
		c.net.update(&c.frame, now.Add(time.Duration(ms)*time.Millisecond), []counters{{rx, tx}, {1000, 2000}}, key)
	}
	update(0, 10, 30, "eth0@1")
	update(500, 110, 50, "eth0@1")
	update(2000, 260, 90, "eth0@1")
	f := c.snapshot()
	if f.RxRate != 125 || f.RxPeak != 200 || f.Interval != 2000 || f.TxRate != 30 || f.TxPeak != 40 {
		t.Fatal(f)
	}
	update(3000, 1, 100, "eth0@1")
	if f = c.snapshot(); !f.Reset || f.RxRate != 0 || f.TxPeak != 0 {
		t.Fatal(f)
	}
	update(4000, 100000, 200000, "eth0@2")
	if f = c.snapshot(); !f.Reset || f.RxRate != 0 {
		t.Fatal(f)
	}
}

func TestContainerLimits(t *testing.T) {
	if cpuCount("0-2,6,8-10") != 7 {
		t.Fatal("cpuset")
	}
	for _, version := range []int{1, 2} {
		dir := t.TempDir()
		put := func(key, value string) {
			t.Helper()
			if err := os.WriteFile(filepath.Join(dir, key), []byte(value), 0600); err != nil {
				t.Fatal(err)
			}
		}
		c := collector{group: containerStats{cpu: dir, acct: dir, cpuset: dir, mem: dir, container: true}, info: agentproto.SystemInfo{Cgroup: version}}
		put("memory.stat", "inactive_file 1048576\n")
		if version == 2 {
			put("cpu.max", "50000 100000")
			put("cpu.stat", "usage_usec 1000")
			put("memory.max", "134217728")
			put("memory.current", "5242880")
			put("memory.swap.max", "33554432")
			put("memory.swap.current", "1048576")
		} else {
			put("cpu.cfs_quota_us", "50000")
			put("cpu.cfs_period_us", "100000")
			put("cpuacct.usage", "1000000")
			put("memory.limit_in_bytes", "134217728")
			put("memory.usage_in_bytes", "5242880")
			put("memory.memsw.limit_in_bytes", "167772160")
			put("memory.memsw.usage_in_bytes", "6291456")
		}
		c.capacity()
		now := time.Now()
		c.cpu(now)
		put("cpu.stat", "usage_usec 501000")
		put("cpuacct.usage", "501000000")
		c.cpu(now.Add(time.Second))
		c.memory("MemTotal: 134217728 kB\nSwapTotal: 1048576 kB", true, true)
		if c.info.Cores != 0.5 || c.frame.CPU != 100 || c.frame.Memory != 131072 || c.frame.Used != 4096 || c.frame.Swap != 32768 || c.frame.SwapUsed != 1024 {
			t.Fatal(version, c.info, c.frame)
		}
	}
}

func TestTransportNegotiation(t *testing.T) {
	for _, compact := range []int{0, 1} {
		t.Run(fmt.Sprint(compact), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
			defer cancel()
			types := make(chan string, 4)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				types <- r.Header.Get("Content-Type")
				if r.Header.Get("Content-Type") == agentproto.MetricsType {
					if len(raw) > 500 || strings.Contains(string(raw), "info") {
						t.Errorf("精简帧 %s", raw)
					}
					cancel()
				} else {
					var v1 agentproto.Report
					if json.Unmarshal(raw, &v1) != nil || len(v1.Samples) != 1 || v1.Samples[0].MemTotalKB == 0 {
						t.Errorf("旧协议上报错误")
					}
				}
				json.NewEncoder(w).Encode(agentproto.Reply{Accepted: 1, Handled: 1, IntervalSeconds: 60, Compact: compact, Watch: 1})
			}))
			defer srv.Close()
			m, _ := defaults(nil)
			cfg := agentproto.Config{Monitor: m, Server: srv.URL, Token: "test", NodeID: 1}
			a := agent{cfg: cfg, http: newClient(*m), col: newCollector(cfg), state: t.TempDir()}
			if compact == 0 {
				time.AfterFunc(2500*time.Millisecond, cancel)
			}
			a.run(ctx)
			if len(types) != 1+compact || <-types != "application/json" || compact == 1 && <-types != agentproto.MetricsType {
				t.Fatal("协商错误")
			}
			if exists(filepath.Join(a.state, "state.json")) {
				t.Fatal("正常采集不应写状态文件")
			}
		})
	}
}

func BenchmarkLive(b *testing.B) {
	m, _ := defaults(nil)
	c := newCollector(agentproto.Config{Monitor: m})
	start := time.Now()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		c.collect(start.Add(seconds(i)), true)
		_, _ = json.Marshal(c.snapshot())
	}
}
