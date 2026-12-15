package netprobe

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"sort"
	"strconv"
	"syscall"
	"time"
)

// HTTP(S) 统一延迟(v4),参考 Clash / mihomo 的 Unified Delay。
//
// 有的商家在宿主机上跑 TUN 透明代理,接管 VPS 的全部出站:TCP 握手在宿主机本地就完成了,
// Ping、TCPing、TCP 建连量到的是一个假的低延迟。统一延迟先在一条连接上发一次请求预热
// (建连、TLS、以及代理自己的上游连接都在这一次里建好),再在【同一条连接】上连发几次,
// 量每一次从发出请求到收到响应首字节的耗时 —— 那才是这条链路上应用层的往返。
//
// 三条规矩:
//
//   - 正式采样只在预热那一条连接上发,结构上就不会重新拨号(整轮只调一次 Dialer);
//     服务端不保持连接时如实报「不支持连接复用」,**绝不退回成一次普通的请求响应耗时**;
//   - 预热失败就是这一轮失败(连不上、证书错、超时照常归类),统一延迟不能掩盖建连故障;
//   - 只说 HTTP/1.1(TLS 的 ALPN 只报 http/1.1)、只发 HEAD、不跟随跳转、不读正文。
//     与 curl --http1.1 -I 连发两次是同一件事,手工复核时两边对得上。

const (
	// UnifiedSamples 是预热之后在同一条连接上正式采样的次数,取中位数。
	UnifiedSamples = 3
	// DefaultUnifiedURL 是统一延迟没填地址时用的目标。
	DefaultUnifiedURL = "https://www.gstatic.com/generate_204"
)

// protoError 是 once 自己认定的协议错误,文本原样给人看。
type protoError string

func (e protoError) Error() string { return string(e) }

// headerLimitReader 给每一次响应头限长(HEAD 没有正文,读到的只有响应头)。
// 每发一次请求前重置额度;超出就像对端断开一样读不到东西,由 exhausted 分辨出来。
type headerLimitReader struct {
	r io.Reader
	n int64
}

func (l *headerLimitReader) Read(p []byte) (int, error) {
	if l.n <= 0 {
		return 0, io.ErrUnexpectedEOF
	}
	if int64(len(p)) > l.n {
		p = p[:l.n]
	}
	n, err := l.r.Read(p)
	l.n -= int64(n)
	return n, err
}

func (l *headerLimitReader) exhausted() bool { return l.n <= 0 }

// unifiedRound 在已经查过的地址上测一轮统一延迟。start 是解析之前那一刻。
//
// 超时分两段:预热(DNS + 建连 + TLS + 第一次响应)不超过 TimeoutMs;三次正式采样合计不超过 TimeoutMs。
// 结果:Sent / Received 按轮记(1 / 成功 ? 1 : 0);RTTUs 是三次首字节耗时的中位数,MinUs / MaxUs 是其中最快 / 最慢的一次;
// WarmUs 是预热那一次的耗时(只给人对照,不进统计)。
func (r *Runner) unifiedRound(ctx context.Context, t Target, pu ParsedURL, ip netip.Addr, res Result, start time.Time) Result {
	network := "tcp4"
	if t.Family == FamilyV6 {
		network = "tcp6"
	}
	timeout := time.Duration(t.TimeoutMs) * time.Millisecond
	https := pu.Scheme == "https"
	res.Sent = 1
	// 失败的一轮不带状态码与耗时:没测出统一延迟,中途某一次的数字说明不了这一轮。
	fail := func(phase, status, msg string) Result {
		res.Status, res.Error = status, phase+":"+msg
		res.HTTPStatus, res.RTTUs, res.MinUs, res.MaxUs = 0, 0, 0, 0
		return res
	}

	wctx, cancel := context.WithDeadline(ctx, start.Add(timeout))
	defer cancel()
	conn, err := r.Dialer.DialContext(wctx, network, net.JoinHostPort(ip.String(), strconv.Itoa(pu.Port)))
	if err != nil {
		st, msg := Classify(err)
		return fail("预热", st, msg)
	}
	// 整轮只有这一条连接;外层预算到了(ctx 取消)时直接关掉它,读写立刻返回。
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	ph := httpPhase{connected: true}
	if https {
		var conf *tls.Config
		if r.TLS != nil {
			conf = r.TLS.Clone()
		} else {
			conf = &tls.Config{}
		}
		conf.ServerName = pu.Host
		// 只报 http/1.1:h2 的多路复用会把「同一条连接上的下一次请求」变成另一回事。
		conf.NextProtos = []string{"http/1.1"}
		tc := tls.Client(conn, conf)
		if err := tc.HandshakeContext(wctx); err != nil {
			st, msg := classifyHTTP(err, &ph, true)
			return fail("预热", st, msg)
		}
		ph.tlsDone = true
		conn = tc
	}

	req, err := http.NewRequest(http.MethodHead, pu.URL, nil)
	if err != nil {
		return fail("预热", StatusError, "无法构造请求")
	}
	req.Header.Set("User-Agent", "litebox-probe/"+strconv.Itoa(Version))
	req.Header.Set("Accept", "*/*")
	lr := &headerLimitReader{r: conn}
	br := bufio.NewReaderSize(lr, 4096)
	bw := bufio.NewWriterSize(conn, 1024)

	// sentAt 是最近一次开始写请求的时刻;gotByte 表示这一次收到过响应字节
	// (没收到就被关掉,才是「服务端不保持连接」的样子)。
	var sentAt time.Time
	var gotByte bool
	// once 在这条连接上发一次 HEAD,返回首字节耗时与响应。deadline 管写请求与读完响应头。
	once := func(deadline time.Time) (time.Duration, *http.Response, error) {
		if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
			deadline = d
		}
		_ = conn.SetDeadline(deadline)
		lr.n = maxHeaderBytes
		t0 := time.Now()
		sentAt, gotByte = t0, false
		if err := req.Write(bw); err != nil {
			return 0, nil, err
		}
		if err := bw.Flush(); err != nil {
			return 0, nil, err
		}
		if _, err := br.Peek(1); err != nil {
			return 0, nil, err
		}
		ttfb := time.Since(t0)
		gotByte = true
		resp, err := http.ReadResponse(br, req)
		// 1xx 信息响应(103 Early Hints 之类)后面还跟着真正的响应。
		for err == nil && resp.StatusCode >= 100 && resp.StatusCode < 200 && resp.StatusCode != http.StatusSwitchingProtocols {
			resp, err = http.ReadResponse(br, req)
		}
		if err != nil {
			return ttfb, nil, err
		}
		resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode > 599 {
			return ttfb, nil, protoError(fmt.Sprintf("协议错误:响应状态码 %d 不合法", resp.StatusCode))
		}
		return ttfb, resp, nil
	}

	warm, resp, err := once(start.Add(timeout))
	ph.wrote = true
	if err != nil {
		st, msg := unifiedErr(err, &ph, https, lr)
		return fail("预热", st, msg)
	}
	// 与 curl 的 time_starttransfer 同口径:从开始(含 DNS、建连、TLS)到收到第一个响应字节。
	// Windows 上单调时钟的分辨率只有零点几毫秒,本机回环会量出 0:与别的耗时一样至少记 1 微秒。
	res.WarmUs = max((sentAt.Sub(start) + warm).Microseconds(), 1)
	if resp.Close {
		return fail("预热", StatusError, "目标不支持连接复用:服务端在响应里要求关闭连接(Connection: close 或 HTTP/1.0),"+
			"统一延迟需要在同一条连接上连续发请求")
	}

	samples := make([]time.Duration, 0, UnifiedSamples)
	deadline := time.Now().Add(timeout)
	for i := 1; i <= UnifiedSamples; i++ {
		d, resp, err := once(deadline)
		phase := "第 " + strconv.Itoa(i) + " 次采样"
		if err != nil {
			if !gotByte && isPeerClosed(err) {
				if i == 1 {
					return fail(phase, StatusError, "目标不支持连接复用:服务端在第一次响应之后关闭了连接,"+
						"统一延迟需要在同一条连接上连续发请求")
				}
				return fail(phase, StatusError, "连接中断:对端在采样途中关闭了连接")
			}
			st, msg := unifiedErr(err, &ph, https, lr)
			return fail(phase, st, msg)
		}
		samples = append(samples, d)
		res.HTTPStatus = resp.StatusCode
		if resp.Close && i < UnifiedSamples {
			return fail(phase, StatusError, "连接中断:服务端在采样途中要求关闭连接(可能是每条连接的请求数上限)")
		}
	}
	sorted := append([]time.Duration(nil), samples...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	us := func(d time.Duration) int64 {
		if n := d.Microseconds(); n > 0 {
			return n
		}
		return 1
	}
	res.Received = 1
	res.Status = StatusOK
	res.RTTUs, res.MinUs, res.MaxUs = us(sorted[len(sorted)/2]), us(sorted[0]), us(sorted[len(sorted)-1])
	return res
}

// unifiedErr 把一次没有取得响应的请求归类。lr 用来分辨「响应头太大」与「对端断开」。
func unifiedErr(err error, ph *httpPhase, https bool, lr *headerLimitReader) (string, string) {
	if lr.exhausted() {
		return StatusError, "协议错误:响应头超过 64 KB"
	}
	var ne net.Error
	if errors.Is(err, context.DeadlineExceeded) || errors.As(err, &ne) && ne.Timeout() {
		return StatusTimeout, "等待响应超时"
	}
	if errors.Is(err, net.ErrClosed) {
		return StatusTimeout, "超出这一轮的时间预算"
	}
	var pe protoError
	if errors.As(err, &pe) {
		return StatusError, string(pe)
	}
	return classifyHTTP(err, ph, https)
}

// 对端关闭连接的几种样子。Windows 上 net 包给的是 WinSock 的错误码(10053 / 10054)。
var closedErrnos = []syscall.Errno{syscall.ECONNRESET, syscall.EPIPE, syscall.ECONNABORTED, syscall.Errno(10053), syscall.Errno(10054)}

// isPeerClosed 表示对端在我们收到任何响应字节之前把连接关了(FIN 或 RST)。
func isPeerClosed(err error) bool {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	var errno syscall.Errno
	if errors.As(err, &errno) {
		for _, e := range closedErrnos {
			if errno == e {
				return true
			}
		}
	}
	return false
}
