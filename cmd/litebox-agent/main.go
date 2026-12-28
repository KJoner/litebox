//go:build linux

// litebox-agent 只采集和主动上报。没有监听端口或远程命令执行能力。
package main

import (
	"bytes"
	"context"
	cryptorand "crypto/rand"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"syscall"
	"time"

	"github.com/litebox/litebox/internal/agentproto"
)

var Version = "dev"

func main() {
	path := flag.String("config", agentproto.ConfigPath, "配置文件")
	state := flag.String("state", agentproto.StateDir, "升级时读取旧队列，可选日志目录")
	once := flag.Bool("once", false, "采一次并打印，不上报")
	version := flag.Bool("version", false, "打印版本")
	flag.Parse()
	if *version {
		fmt.Println("litebox-agent", Version)
		return
	}
	cfg, err := loadConfig(*path)
	if *once && errors.Is(err, os.ErrNotExist) {
		cfg.Monitor, err = defaults(nil)
	}
	if err != nil {
		log.Fatal(err)
	}
	runtime.GOMAXPROCS(1)
	if os.Getenv("GOGC") == "" {
		debug.SetGCPercent(20)
	}
	c := newCollector(cfg)
	if *once {
		c.collect(time.Now(), true)
		time.Sleep(time.Second)
		c.collect(time.Now(), true)
		f := c.snapshot()
		f.Info = &c.info
		v := f.Sample(1)
		b, _ := json.MarshalIndent(struct {
			agentproto.Sample
			Metrics agentproto.Frame `json:"metrics"`
		}{v, f}, "", "  ")
		fmt.Println(string(b))
		return
	}
	log.SetOutput(os.Stdout)
	if cfg.Monitor.FileLog {
		log.SetOutput(&rotatingLog{dir: *state, limit: int64(cfg.Monitor.LogMB) << 20, files: cfg.Monitor.LogFiles})
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	a := agent{cfg: cfg, col: c, state: *state, http: newClient(*cfg.Monitor)}
	a.run(ctx)
}

func newClient(m agentproto.Monitor) *http.Client {
	connect, write := seconds(m.Connect), seconds(m.Write)
	tr := &http.Transport{
		Proxy:           http.ProxyFromEnvironment,
		DialContext:     (&net.Dialer{Timeout: connect, KeepAlive: 30 * time.Second}).DialContext,
		MaxConnsPerHost: 1, MaxIdleConns: 1, IdleConnTimeout: 90 * time.Second,
		TLSHandshakeTimeout: connect, ResponseHeaderTimeout: write, MaxResponseHeaderBytes: 8192, DisableCompression: true,
	}
	return &http.Client{Transport: tr, Timeout: connect + write, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func loadConfig(path string) (agentproto.Config, error) {
	var cfg agentproto.Config
	b, err := os.ReadFile(path)
	if err != nil {
		return cfg, err
	}
	if err := json.Unmarshal(b, &cfg); err != nil {
		return cfg, err
	}
	if cfg.Server == "" || cfg.Token == "" || cfg.NodeID <= 0 {
		return cfg, errors.New("配置缺少 server / token / node_id")
	}
	cfg.Monitor, err = defaults(cfg.Monitor)
	return cfg, err
}

type agent struct {
	cfg   agentproto.Config
	col   *collector
	state string

	http *http.Client

	bootID  string
	seq     int64
	queue   []agentproto.Sample
	dropped int64
	// droppedCum 是这份本地状态建立以来累计丢掉的样本数,只增不减(R08)。主控按差值累加,
	// 应答丢了重发同一份上报不会把同一批丢弃算两遍。
	droppedCum int64
}

// persisted 只用于导入旧版状态。新样本不写磁盘。
type persisted struct {
	BootID     string              `json:"boot_id"`
	Seq        int64               `json:"seq"`
	Queue      []agentproto.Sample `json:"queue"`
	Dropped    int64               `json:"dropped"`
	DroppedCum int64               `json:"dropped_cum"`
}

func (a *agent) loadState() {
	a.bootID = readTrim("/proc/sys/kernel/random/boot_id")
	if a.bootID == "" {
		a.bootID = cryptorand.Text()
	}
	file, err := os.Open(filepath.Join(a.state, "state.json"))
	if err != nil {
		return
	}
	defer file.Close()
	b, err := io.ReadAll(io.LimitReader(file, 1<<20))
	if err != nil {
		return
	}
	var p persisted
	if json.Unmarshal(b, &p) != nil {
		return
	}
	if len(p.Queue) > agentproto.QueueLimit {
		return
	}
	a.queue, a.dropped, a.droppedCum = p.Queue, p.Dropped, p.DroppedCum
	// 旧版本写的队列里样本不带开机 ID:它们都属于状态文件里记的那一次开机(R08)。
	// 补上之后,宿主重启前没发出去的旧样本跟着新开机的样本一起补发时,不会冒充新开机的序号。
	for i := range a.queue {
		if a.queue[i].BootID == "" {
			a.queue[i].BootID = p.BootID
		}
	}
	// 同一次开机内序号接着往下数;机器重启过就从头来(主控按每个样本的 boot_id 分开两段)。
	if p.BootID == a.bootID {
		a.seq = p.Seq
	}
}

func seconds(n int) time.Duration { return time.Duration(n) * time.Second }

type cadence struct {
	cfg           *agentproto.Monitor
	normal, watch int
	expires       time.Time
}

func (p *cadence) period(now time.Time) int {
	m := p.cfg
	base := p.normal
	if base == 0 {
		base = agentproto.NormalSeconds
	}
	if m.Normal > 0 {
		base = m.Normal
	}
	switch m.Mode {
	case "eco":
		base = m.Eco
	case "realtime":
		return m.Realtime
	}
	if enabled(m.Dynamic) && now.Before(p.expires) && (p.watch == 1 || p.watch == 3) {
		return min(base, max(m.Realtime, p.watch))
	}
	return base
}

type result struct {
	reply agentproto.Reply
	err   error
}

// 采集时钟独立于 HTTP 往返。最多一个请求在途，不积压离线样本。
func (a *agent) run(ctx context.Context) {
	a.loadState()
	defer a.http.CloseIdleConnections()
	log.Print("Agent 启动 ", Version)
	m := a.cfg.Monitor
	// 内核开机毫秒数在进程重启后仍递增，避免每次发送都持久化序号。
	a.seq = max(a.seq, max(1, bootMillis()))
	session := a.seq
	p := cadence{cfg: m}
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	done := make(chan result, 1)
	var sent, next, warn, collectWarn time.Time
	var pending, compact, online, resetPending bool
	var retry, legacy, draining int
	var previous agentproto.SystemInfo
	a.col.collect(time.Now(), true)
	for {
		select {
		case <-ctx.Done():
			return
		case r := <-done:
			pending = false
			now := time.Now()
			if r.err != nil {
				online, compact, legacy = false, false, 0
				a.col.frame.Reset = a.col.frame.Reset || resetPending
				p = cadence{cfg: m}
				retry = min(m.RetryMax, max(m.RetryMin, 2*retry))
				delay := seconds(retry)
				if enabled(m.Jitter) {
					delay = time.Duration(float64(delay) * (0.8 + rand.Float64()*0.4))
				}
				next = now.Add(min(delay, seconds(m.RetryMax)))
				if now.Sub(warn) >= time.Minute {
					log.Printf("上报失败，退避重试 (%v)", r.err)
					warn = now
				}
				continue
			}
			resetPending = false
			if !online {
				log.Print("主控已连接")
			}
			online, retry = true, 0
			if draining > 0 {
				a.queue = a.queue[draining:]
				a.dropped = 0
				if len(a.queue) == 0 {
					a.queue = nil
					_ = os.Remove(filepath.Join(a.state, "state.json"))
				}
				next = now
				continue
			}
			compact = r.reply.Compact == agentproto.CompactVersion
			if compact {
				// 旧主控刚升级，只知道能力位，还没收到当前会话的静态信息。
				if legacy > 0 {
					compact = false
				}
				legacy = 0
				if n := r.reply.IntervalSeconds; n >= 1 && n <= 60 {
					p.normal = n
				}
				p.watch, p.expires = r.reply.Watch, now.Add(seconds(m.TTL))
			} else {
				legacy = agentproto.DefaultInterval
				if n := r.reply.IntervalSeconds; n >= 10 && n <= 3600 {
					legacy = n
				}
			}
			period := p.period(now)
			if legacy > 0 {
				period = legacy
			}
			next = sent.Add(seconds(period))
		case now := <-tick.C:
			period := p.period(now)
			if legacy > 0 {
				period = legacy
			}
			due := !pending && !now.Add(50*time.Millisecond).Before(next)
			if retry > 0 && !due {
				continue
			}
			a.col.collect(now, period == 1 || sent.IsZero())
			if faults := a.col.frame.Degraded &^ agentproto.UnverifiedQuota; faults != 0 && now.Sub(collectWarn) >= time.Minute {
				log.Printf("部分指标降级，标记 %d", faults)
				collectWarn = now
			}
			if !due {
				continue
			}
			draining = min(120, len(a.queue))
			info := a.col.info
			cum := a.droppedCum
			rep := agentproto.Report{Protocol: agentproto.ProtocolVersion, NodeID: a.cfg.NodeID, Version: Version, BootID: a.bootID, DroppedCum: &cum, Dropped: a.dropped,
				RSSKB: a.col.frame.RSS, MemLimitMB: info.LimitMB, MemLimitSource: info.LimitSource}
			var data any
			typ := "application/json"
			if draining > 0 {
				rep.Samples = a.queue[:draining]
				data = rep
			} else {
				a.seq++
				f := a.col.snapshot()
				resetPending = f.Reset
				f.Node, f.Seq, f.Period, f.Session = a.cfg.NodeID, a.seq, period, session
				info.Session = session
				// 本地固定周期也告诉主控，防止从秒级降频后被误判离线。
				info.Base = m.Normal
				if m.Mode == "eco" {
					info.Base = m.Eco
				}
				if m.Mode == "realtime" {
					info.Base = m.Realtime
				}
				if compact {
					if previous != info {
						f.Info = &info
					}
					data, typ = f, agentproto.MetricsType
				} else {
					rep.Samples = []agentproto.Sample{f.Sample(a.seq)}
					if legacy == 0 {
						rep.Info, rep.Frame = &info, &f
					} else {
						rep.Offer = agentproto.CompactVersion
					}
					data = rep
				}
				previous = info
			}
			sent, pending = now, true
			go func(n int) {
				reply, err := a.send(ctx, typ, data, n)
				done <- result{reply, err}
			}(max(1, draining))
		}
	}
}

func (a *agent) send(ctx context.Context, typ string, data any, n int) (agentproto.Reply, error) {
	var empty agentproto.Reply
	body, err := json.Marshal(data)
	if err != nil {
		return empty, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(a.cfg.Server, "/")+agentproto.ReportPath, bytes.NewReader(body))
	if err != nil {
		return empty, errors.New("主控地址无效")
	}
	req.Header.Set("Authorization", "Bearer "+a.cfg.Token)
	req.Header.Set("Content-Type", typ)
	resp, err := a.http.Do(req)
	if err != nil {
		return empty, errors.New("连接或传输失败")
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4097))
	if err != nil || len(raw) > 4096 || resp.StatusCode != http.StatusOK {
		return empty, fmt.Errorf("主控响应异常 HTTP %d", resp.StatusCode)
	}
	return parseReply(raw, n)
}

// parseReply 校验主控的应答(R08):只有能解析、带 accepted 字段、而且处理条数对得上的应答才算确认。
// 反代的出错页、登录页、空响应都可能是 200,把它们当成确认的话,这一批样本就悄悄没了。
// 旧版本主控不带 handled:那时只要求 accepted 在,其余照旧。
func parseReply(raw []byte, sent int) (agentproto.Reply, error) {
	var probe struct {
		Accepted *int `json:"accepted"`
		Handled  *int `json:"handled"`
	}
	if err := json.Unmarshal(raw, &probe); err != nil || probe.Accepted == nil {
		return agentproto.Reply{}, fmt.Errorf("主控的应答不是一份可识别的确认(%d 字节)", len(raw))
	}
	var reply agentproto.Reply
	if json.Unmarshal(raw, &reply) != nil || reply.Accepted < 0 || reply.Accepted > sent {
		return reply, errors.New("确认无效")
	}
	if probe.Handled != nil && *probe.Handled != sent {
		return reply, fmt.Errorf("主控只确认了 %d / %d 条", *probe.Handled, sent)
	}
	return reply, nil
}
