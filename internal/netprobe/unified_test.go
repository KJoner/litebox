package netprobe

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// 这些用例全部打本机:httptest 服务、手写的 TCP 服务,以及一个模拟 TUN 透明代理的本机转发。

func unifiedTarget(url string, timeoutMs int) Target {
	return Target{ID: 1, Protocol: ProtoHTTP, HTTPMode: HTTPModeUnified, URL: url, Family: FamilyV4,
		TimeoutMs: timeoutMs, AllowRestricted: true}
}

// connCounter 数一个 httptest 服务上开过几条连接、收到几个请求。
type connCounter struct {
	conns, reqs atomic.Int32
	bad         atomic.Int32
}

func (c *connCounter) server(h http.HandlerFunc) *httptest.Server {
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.reqs.Add(1)
		if r.Method != http.MethodHead || r.ProtoMajor != 1 || !strings.HasPrefix(r.UserAgent(), "litebox-probe/") {
			c.bad.Add(1)
		}
		h(w, r)
	}))
	srv.Config.ConnState = func(_ net.Conn, st http.ConnState) {
		if st == http.StateNew {
			c.conns.Add(1)
		}
	}
	return srv
}

// 正常网络:一条连接、四个 HEAD(预热 + 三次采样),中位数落在最快与最慢之间。
func TestUnifiedReusesOneConnection(t *testing.T) {
	var c connCounter
	srv := c.server(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	srv.Start()
	defer srv.Close()
	res := runHTTP(t, loopbackRunner(), unifiedTarget(fmt.Sprintf("http://web.example.com:%d/generate_204?k=v", portOf(t, srv)), 2000))
	if res.Status != StatusOK || res.HTTPStatus != 204 || res.Sent != 1 || res.Received != 1 || res.Error != "" ||
		res.RTTUs <= 0 || res.MinUs > res.RTTUs || res.MaxUs < res.RTTUs || res.WarmUs <= 0 || res.IP != "127.0.0.1" {
		t.Fatalf("%+v", res)
	}
	if c.conns.Load() != 1 || c.reqs.Load() != 1+UnifiedSamples {
		t.Fatalf("应当一条连接 %d 个请求,实际 %d 条连接 %d 个请求", 1+UnifiedSamples, c.conns.Load(), c.reqs.Load())
	}
	if c.bad.Load() != 0 {
		t.Fatal("请求应当是 HTTP/1.1 的 HEAD,带 litebox-probe 的 User-Agent")
	}
}

// HTTPS:证书照常校验;受信任时同样只有一条连接,而且只说 HTTP/1.1(服务端开着 h2 也一样)。
func TestUnifiedHTTPS(t *testing.T) {
	var c connCounter
	srv := c.server(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()
	port := portOf(t, srv)
	res := runHTTP(t, loopbackRunner(), unifiedTarget(fmt.Sprintf("https://example.com:%d/", port), 2000))
	if res.Status != StatusError || !strings.HasPrefix(res.Error, "预热:") || !strings.Contains(res.Error, "证书不受信任") ||
		res.RTTUs != 0 || res.Sent != 1 || res.Received != 0 {
		t.Fatalf("不受信任: %+v", res)
	}
	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())
	trusted := loopbackRunner()
	trusted.TLS = &tls.Config{RootCAs: pool}
	c.conns.Store(0)
	c.reqs.Store(0)
	res = runHTTP(t, trusted, unifiedTarget(fmt.Sprintf("https://example.com:%d/generate_204", port), 2000))
	if res.Status != StatusOK || res.HTTPStatus != 204 || res.RTTUs <= 0 || res.WarmUs <= 0 {
		t.Fatalf("受信任: %+v", res)
	}
	if c.conns.Load() != 1 || c.reqs.Load() != 1+UnifiedSamples || c.bad.Load() != 0 {
		t.Fatalf("连接 %d、请求 %d、不合规 %d", c.conns.Load(), c.reqs.Load(), c.bad.Load())
	}
	res = runHTTP(t, trusted, unifiedTarget(fmt.Sprintf("https://web.example.net:%d/", port), 2000))
	if res.Status != StatusError || !strings.Contains(res.Error, "主机名不符") {
		t.Fatalf("主机名不符: %+v", res)
	}
}

// tunProxy 模拟商家宿主机上的 TUN 透明代理:握手在本机立刻完成(TCP 建连量到的是假的低延迟),
// 收到连接之后才花 upstreamDial 去连真正的目标,再把字节原样搬过去。
func tunProxy(t *testing.T, backend string, upstreamDial time.Duration) int {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				time.Sleep(upstreamDial)
				up, err := net.Dial("tcp4", backend)
				if err != nil {
					return
				}
				defer up.Close()
				go func() { _, _ = io.Copy(up, c); up.Close() }()
				_, _ = io.Copy(c, up)
			}()
		}
	}()
	_, p, _ := net.SplitHostPort(ln.Addr().String())
	n, _ := strconv.Atoi(p)
	return n
}

// TUN 网络:TCP 建连只量到本机代理(假的低延迟),统一延迟量到每次请求真实的往返,
// 预热那一次还带着代理自己连上游的时间。
func TestUnifiedSeesThroughTransparentProxy(t *testing.T) {
	const rtt = 30 * time.Millisecond
	const upstream = 60 * time.Millisecond
	var c connCounter
	srv := c.server(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(rtt) // 每个请求的真实往返
		w.WriteHeader(http.StatusNoContent)
	})
	srv.Start()
	defer srv.Close()
	port := tunProxy(t, srv.Listener.Addr().String(), upstream)
	r := loopbackRunner()

	tcp := runHTTP(t, r, Target{ID: 2, Protocol: ProtoTCP, Host: "127.0.0.1", Port: port, Family: FamilyV4,
		TimeoutMs: 2000, AllowRestricted: true})
	if tcp.Status != StatusOK || time.Duration(tcp.RTTUs)*time.Microsecond >= rtt {
		t.Fatalf("TCP 建连应当只量到本机代理: %+v", tcp)
	}
	res := runHTTP(t, r, unifiedTarget(fmt.Sprintf("http://web.example.com:%d/generate_204", port), 3000))
	if res.Status != StatusOK {
		t.Fatalf("%+v", res)
	}
	got := time.Duration(res.RTTUs) * time.Microsecond
	warm := time.Duration(res.WarmUs) * time.Microsecond
	if got < rtt || got > rtt+200*time.Millisecond {
		t.Fatalf("统一延迟 %v,应当接近真实往返 %v(TCP 建连 %v)", got, rtt, time.Duration(tcp.RTTUs)*time.Microsecond)
	}
	if warm < rtt+upstream {
		t.Fatalf("预热 %v 应当包含代理连上游的 %v", warm, upstream)
	}
	// 上面那次 TCP 建连也让代理连了一次上游(只连不发请求);四个请求都来自统一延迟那一条。
	if c.reqs.Load() != 1+UnifiedSamples {
		t.Fatalf("上游收到 %d 个请求", c.reqs.Load())
	}
}

// rawServer 起一个手写的 TCP 服务,每条连接交给 handle。
func rawServer(t *testing.T, handle func(net.Conn, *bufio.Reader)) int {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	t.Cleanup(func() { ln.Close(); wg.Wait() })
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer c.Close()
				handle(c, bufio.NewReader(c))
			}()
		}
	}()
	_, p, _ := net.SplitHostPort(ln.Addr().String())
	n, _ := strconv.Atoi(p)
	return n
}

// answer 读掉一个请求并回 reply;读不到请求返回 false。
func answer(c net.Conn, br *bufio.Reader, reply string) bool {
	if _, err := http.ReadRequest(br); err != nil {
		return false
	}
	_, err := io.WriteString(c, reply)
	return err == nil
}

// 目标不支持连接复用:三种样子都要明确说出来,绝不退回成一次普通的请求耗时。
func TestUnifiedNoReuseIsReported(t *testing.T) {
	r := loopbackRunner()
	cases := []struct {
		name   string
		handle func(net.Conn, *bufio.Reader)
		want   []string
	}{
		{"Connection: close", func(c net.Conn, br *bufio.Reader) {
			answer(c, br, "HTTP/1.1 204 No Content\r\nConnection: close\r\n\r\n")
		}, []string{"预热:", "不支持连接复用", "要求关闭连接"}},
		{"HTTP/1.0", func(c net.Conn, br *bufio.Reader) {
			answer(c, br, "HTTP/1.0 200 OK\r\nContent-Length: 0\r\n\r\n")
		}, []string{"预热:", "不支持连接复用"}},
		{"回完第一次就关", func(c net.Conn, br *bufio.Reader) {
			answer(c, br, "HTTP/1.1 204 No Content\r\n\r\n")
		}, []string{"第 1 次采样:", "不支持连接复用", "第一次响应之后关闭了连接"}},
		{"每条连接只给两次", func(c net.Conn, br *bufio.Reader) {
			for i := 0; i < 2; i++ {
				answer(c, br, "HTTP/1.1 204 No Content\r\n\r\n")
			}
		}, []string{"第 2 次采样:", "连接中断"}},
	}
	for _, tc := range cases {
		port := rawServer(t, tc.handle)
		res := runHTTP(t, r, unifiedTarget(fmt.Sprintf("http://web.example.com:%d/", port), 2000))
		if res.Status != StatusError || res.Sent != 1 || res.Received != 0 || res.RTTUs != 0 || res.HTTPStatus != 0 {
			t.Errorf("%s: %+v", tc.name, res)
			continue
		}
		for _, w := range tc.want {
			if !strings.Contains(res.Error, w) {
				t.Errorf("%s: 错误里应当有 %q: %s", tc.name, w, res.Error)
			}
		}
	}
}

// 超时:预热超时与采样超时分开说;失败的一轮没有耗时。
func TestUnifiedTimeouts(t *testing.T) {
	r := loopbackRunner()
	slowFirst := rawServer(t, func(c net.Conn, br *bufio.Reader) {
		if _, err := http.ReadRequest(br); err != nil {
			return
		}
		time.Sleep(1500 * time.Millisecond)
	})
	res := runHTTP(t, r, unifiedTarget(fmt.Sprintf("http://web.example.com:%d/", slowFirst), 500))
	if res.Status != StatusTimeout || !strings.HasPrefix(res.Error, "预热:") || res.RTTUs != 0 || res.Sent != 1 {
		t.Fatalf("预热超时: %+v", res)
	}
	slowSecond := rawServer(t, func(c net.Conn, br *bufio.Reader) {
		answer(c, br, "HTTP/1.1 204 No Content\r\n\r\n")
		if _, err := http.ReadRequest(br); err != nil {
			return
		}
		time.Sleep(1500 * time.Millisecond)
	})
	res = runHTTP(t, r, unifiedTarget(fmt.Sprintf("http://web.example.com:%d/", slowSecond), 500))
	if res.Status != StatusTimeout || !strings.HasPrefix(res.Error, "第 1 次采样:") || res.RTTUs != 0 {
		t.Fatalf("采样超时: %+v", res)
	}
	// 预热连不上:照常归类,统一延迟不能掩盖建连故障。
	ln, _ := net.Listen("tcp4", "127.0.0.1:0")
	_, p, _ := net.SplitHostPort(ln.Addr().String())
	ln.Close()
	res = runHTTP(t, r, unifiedTarget("http://web.example.com:"+p+"/", 1000))
	if res.Status != StatusRefused || !strings.HasPrefix(res.Error, "预热:") || res.Sent != 1 {
		t.Fatalf("连不上: %+v", res)
	}
}

// 不跟随跳转、5xx 照样计时(面板另外标出来)、对端回的不是 HTTP 是协议错误。
func TestUnifiedStatusCodes(t *testing.T) {
	var followed atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/elsewhere", func(http.ResponseWriter, *http.Request) { followed.Add(1) })
	mux.HandleFunc("/moved", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/elsewhere", http.StatusFound) })
	mux.HandleFunc("/down", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) })
	srv := httptest.NewServer(mux)
	defer srv.Close()
	port := portOf(t, srv)
	r := loopbackRunner()
	res := runHTTP(t, r, unifiedTarget(fmt.Sprintf("http://web.example.com:%d/moved", port), 2000))
	if res.Status != StatusOK || res.HTTPStatus != http.StatusFound || followed.Load() != 0 {
		t.Fatalf("跳转: %+v(跟随了 %d 次)", res, followed.Load())
	}
	res = runHTTP(t, r, unifiedTarget(fmt.Sprintf("http://web.example.com:%d/down", port), 2000))
	if res.Status != StatusOK || res.HTTPStatus != http.StatusServiceUnavailable || res.RTTUs <= 0 {
		t.Fatalf("5xx: %+v", res)
	}
	garbage := rawServer(t, func(c net.Conn, br *bufio.Reader) {
		if _, err := http.ReadRequest(br); err == nil {
			_, _ = io.WriteString(c, "SSH-2.0-OpenSSH_9.6\r\n")
		}
	})
	res = runHTTP(t, r, unifiedTarget(fmt.Sprintf("http://web.example.com:%d/", garbage), 1000))
	if res.Status != StatusError || !strings.Contains(res.Error, "协议错误") {
		t.Fatalf("不是 HTTP: %+v", res)
	}
}

// 受限地址照样拦,旧面板(v3)发来的统一延迟不按新语义跑,也不悄悄退回成普通请求。
func TestUnifiedRestrictedAndVersion(t *testing.T) {
	r := loopbackRunner()
	tg := unifiedTarget("http://web.example.com:8080/", 1000)
	tg.AllowRestricted = false
	if res := runHTTP(t, r, tg); res.Status != StatusBlocked {
		t.Fatalf("受限: %+v", res)
	}
	resp := r.RunBatch(context.Background(), Request{Version: 3, Targets: []Target{unifiedTarget("http://web.example.com:8080/", 1000)}})
	if res := resp.Results[0]; res.Status != StatusError || !strings.Contains(res.Error, "HTTP 方式") || resp.Version != 3 {
		t.Fatalf("v3 请求: %+v", resp)
	}
	n := Target{Protocol: ProtoHTTP, URL: "https://example.com/", Family: FamilyV4}
	if err := Normalize(&n); err != nil || n.HTTPMode != HTTPModeRequest {
		t.Fatalf("默认方式: %v %+v", err, n)
	}
	n = Target{Protocol: ProtoTCP, Host: "example.com", Port: 443, Family: FamilyV4, HTTPMode: HTTPModeUnified}
	if err := Normalize(&n); err != nil || n.HTTPMode != "" {
		t.Fatalf("TCP 不该带 HTTP 方式: %v %+v", err, n)
	}
	n = Target{Protocol: ProtoHTTP, URL: "https://example.com/", Family: FamilyV4, HTTPMode: "WHATEVER"}
	if err := Normalize(&n); err == nil {
		t.Fatal("不认识的 HTTP 方式应当被拒绝")
	}
	u := unifiedTarget("https://example.com/", 10000)
	_ = Normalize(&u)
	if b := Budget([]Target{u}); b < 20*time.Second || b > 31*time.Second {
		t.Fatalf("预算 %v", b)
	}
}
