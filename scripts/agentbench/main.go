//go:build linux

// agentbench 只在回环地址启动临时 HTTPS 应答器，测量独立 Agent 子进程。
// 在没有其它回环流量时，lo 的 RX 增量就是两个方向实际传输的 IP 字节之和。
package main

import (
	"encoding/json"
	"encoding/pem"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

func read(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		panic(err)
	}
	return string(b)
}
func value(data, key string) int64 {
	for line := range strings.SplitSeq(data, "\n") {
		f := strings.Fields(line)
		if len(f) > 1 && f[0] == key+":" {
			n, _ := strconv.ParseInt(f[1], 10, 64)
			return n
		}
	}
	return -1
}
func ticks(path string) int64 {
	f := strings.Fields(read(path + "/stat"))
	a, _ := strconv.ParseInt(f[13], 10, 64)
	b, _ := strconv.ParseInt(f[14], 10, 64)
	return a + b
}
func check(err error) {
	if err != nil {
		log.Fatal(err)
	}
}
func main() {
	binary := flag.String("bin", "./litebox-agent", "待测 Linux 二进制")
	seconds := flag.Int("seconds", 1800, "测试秒数")
	mode := flag.String("mode", "normal", "legacy / normal / realtime / switch / recover")
	flag.Parse()
	dir, err := os.MkdirTemp("", "agentbench")
	check(err)
	defer os.RemoveAll(dir)
	var mu sync.Mutex
	var requests, body, regular, regularBytes int
	peers := map[string]bool{}
	start := time.Now()
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		mu.Lock()
		defer mu.Unlock()
		peers[r.RemoteAddr] = true
		requests++
		if *mode == "recover" && time.Since(start) < time.Duration(*seconds-90)*time.Second {
			w.WriteHeader(503)
			return
		}
		body += len(b)
		if requests > 1 {
			regular++
			regularBytes += len(b)
		}
		reply := map[string]int{"accepted": 1, "handled": 1, "interval_seconds": 60}
		if *mode != "legacy" {
			reply["compact"] = 1
			reply["interval_seconds"] = 5
			if *mode == "realtime" || *mode == "switch" && requests%2 == 1 {
				reply["watch"] = 1
			}
		}
		json.NewEncoder(w).Encode(reply)
	}))
	defer server.Close()
	check(os.WriteFile(dir+"/ca", pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0600))
	cfg, _ := json.Marshal(map[string]any{"server": server.URL, "token": "benchmark", "node_id": 1})
	check(os.WriteFile(dir+"/config", cfg, 0600))
	cmd := exec.Command(*binary, "-config", dir+"/config", "-state", dir)
	cmd.Env = append(os.Environ(), "SSL_CERT_FILE="+dir+"/ca", "SSL_CERT_DIR="+dir)
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	info, err := os.Stat(*binary)
	check(err)
	lo := value(read("/proc/net/dev"), "lo")
	start = time.Now()
	check(cmd.Start())
	defer cmd.Process.Kill()
	path := fmt.Sprintf("/proc/%d", cmd.Process.Pid)
	var sum, peak, prev, peakTicks, initial, threads, writes int64
	var fd, fdPeak int
	for i := 1; i <= *seconds; i++ {
		time.Sleep(time.Until(start.Add(time.Duration(i) * time.Second)))
		status := read(path + "/status")
		rss := value(status, "VmRSS")
		if i == 1 {
			initial = rss
		}
		sum += rss
		peak = max(peak, rss)
		t := ticks(path)
		peakTicks = max(peakTicks, t-prev)
		prev = t
		threads = max(threads, value(status, "Threads"))
		f, _ := filepath.Glob(path + "/fd/*")
		fd = len(f)
		fdPeak = max(fd, fdPeak)
		writes = value(read(path+"/io"), "write_bytes")
	}
	elapsed := time.Since(start).Seconds()
	wire := value(read("/proc/net/dev"), "lo") - lo
	cmd.Process.Signal(syscall.SIGTERM)
	check(cmd.Wait())
	mu.Lock()
	defer mu.Unlock()
	fmt.Printf("mode=%s seconds=%.3f size=%d CPU=%.4f%% peakTicks/s=%d RSS_KiB(start/avg/max)=%d/%.1f/%d threadsMax=%d fd(last/max)=%d/%d write_bytes=%d requests=%d peers=%d body=%d regularBytes=%.1f loIP=%d\n", *mode, elapsed, info.Size(), float64(prev)/elapsed, peakTicks, initial, float64(sum)/float64(*seconds), peak, threads, fd, fdPeak, writes, requests, len(peers), body, float64(regularBytes)/float64(max(regular, 1)), wire)
}
