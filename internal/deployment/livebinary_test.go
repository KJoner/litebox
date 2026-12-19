package deployment

// 本机真实二进制实测(LITEBOX_SINGBOX_BIN 指向一个能在本机跑的 sing-box,构建标签与节点上那一份相同)。
//
// 单元测试只能证明「渲染出来的 JSON 长什么样」,证明不了 sing-box 认不认、认了之后流量是不是真的走到了
// 管理员选的那个出口 —— 多出口最怕的正是「连得上,但从别的出口出去了」。这里把三件事接到一起:
//
//   - 服务端:面板渲染出的那份节点配置(只改两处让它在本机跑:入站只听回环、REALITY 握手目标换成本机一个
//     TLS 1.3 服务 —— 后者不改的话测试要依赖外网 DNS,而本机开着 TUN 时那份 DNS 是假的);
//   - 客户端:部署拨测用的同一个函数(buildProbeConfig / buildMultiProbeConfig)生成的探测客户端配置;
//   - 出口:每个外部代理出口背后是一个本地 SOCKS5 替身,它不管 CONNECT 的目的地,一律连到自己的「出口身份」
//     HTTP 服务。于是经出口 k 取回来的正文就是 k 的身份 —— 相当于真机上的「出口 IP」。直连出口直接连目标,
//     取回的是目标自己的身份。
//
// 最后再读一次 V2Ray 计数器,核对流量记在了「用户代码@入口#出口」上、拆回来的用户代码对得上。
//
// 跑法:LITEBOX_SINGBOX_BIN=.build/win/sing-box-v1.14.10.exe go test ./internal/deployment/ -run TestLiveBinary -v

import (
	"bufio"
	"context"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/litebox/litebox/internal/billing"
	"github.com/litebox/litebox/internal/singbox"
	"github.com/litebox/litebox/internal/v2rayapi"
)

func liveBinary(t *testing.T) string {
	t.Helper()
	bin := os.Getenv("LITEBOX_SINGBOX_BIN")
	if bin == "" {
		t.Skip("设 LITEBOX_SINGBOX_BIN 指向本机可执行的 sing-box 才跑")
	}
	abs, err := filepath.Abs(bin)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(abs); err != nil {
		t.Fatalf("LITEBOX_SINGBOX_BIN: %v", err)
	}
	return abs
}

// liveRig 是一次本机实测的环境。
type liveRig struct {
	t   *testing.T
	bin string
	dir string

	destPort   int // REALITY 握手目标(本机 TLS 1.3)
	serverPID  int
	targetPort int // 拨测目标:直连出口取回的身份是 "exit:direct"
	// targetHost 是拨测目标的地址。WireGuard 入口拒绝回环目标(不然用户连得到节点自己的端口),
	// 所以那一组用例换成本机的局域网地址。
	targetHost string
	exits      map[string]int
}

func newLiveRig(t *testing.T) *liveRig {
	r := &liveRig{t: t, bin: liveBinary(t), dir: t.TempDir(), exits: map[string]int{}, targetHost: "127.0.0.1"}
	r.destPort = r.tlsDest()
	r.targetPort = r.identityServer("direct")
	return r
}

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

func selfSignedCert(t *testing.T, names ...string) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: names[0]},
		DNSNames:     names,
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// tlsDest 起一个本机 TLS 1.3 服务当 REALITY 的握手目标。
func (r *liveRig) tlsDest() int {
	cert := selfSignedCert(r.t, "reality.example.com")
	l, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
		Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS13,
	})
	if err != nil {
		r.t.Fatal(err)
	}
	srv := &http.Server{ErrorLog: log.New(io.Discard, "", 0), Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "dest")
	})}
	go func() { _ = srv.Serve(l) }()
	r.t.Cleanup(func() { _ = srv.Close() })
	return l.Addr().(*net.TCPAddr).Port
}

// identityServer 起一个只会回答自己身份的 HTTP 服务。
func (r *liveRig) identityServer(id string) int { return r.identityServerOn("127.0.0.1", id) }

func (r *liveRig) identityServerOn(host, id string) int {
	l, err := net.Listen("tcp", net.JoinHostPort(host, "0"))
	if err != nil {
		r.t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		// 带上请求体的大小,让测试可以造一段确定大小的上行流量。
		n, _ := io.Copy(io.Discard, req.Body)
		size, _ := strconv.Atoi(req.URL.Query().Get("pad"))
		_, _ = io.WriteString(w, "exit:"+id+"|"+strconv.FormatInt(n, 10)+"|")
		if size > 0 {
			_, _ = w.Write(make([]byte, size))
		}
	})}
	go func() { _ = srv.Serve(l) }()
	r.t.Cleanup(func() { _ = srv.Close() })
	return l.Addr().(*net.TCPAddr).Port
}

// socksExit 起一个 SOCKS5 替身:无认证或用户名密码认证都收,不管 CONNECT 的目的地,一律连到自己的身份服务。
// 返回它的端口;身份是 id。
func (r *liveRig) socksExit(id string) int {
	if p, ok := r.exits[id]; ok {
		return p
	}
	upstream := r.identityServer(id)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		r.t.Fatal(err)
	}
	r.t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go serveSocksStub(c, upstream)
		}
	}()
	port := l.Addr().(*net.TCPAddr).Port
	r.exits[id] = port
	return port
}

func serveSocksStub(c net.Conn, upstream int) {
	defer c.Close()
	br := bufio.NewReader(c)
	head := make([]byte, 2)
	if _, err := io.ReadFull(br, head); err != nil || head[0] != 5 {
		return
	}
	methods := make([]byte, head[1])
	if _, err := io.ReadFull(br, methods); err != nil {
		return
	}
	method := byte(0)
	for _, m := range methods {
		if m == 2 {
			method = 2
		}
	}
	_, _ = c.Write([]byte{5, method})
	if method == 2 {
		ver := make([]byte, 2)
		if _, err := io.ReadFull(br, ver); err != nil {
			return
		}
		u := make([]byte, ver[1])
		_, _ = io.ReadFull(br, u)
		pl := make([]byte, 1)
		_, _ = io.ReadFull(br, pl)
		p := make([]byte, pl[0])
		_, _ = io.ReadFull(br, p)
		_, _ = c.Write([]byte{1, 0})
	}
	req := make([]byte, 4)
	if _, err := io.ReadFull(br, req); err != nil {
		return
	}
	switch req[3] {
	case 1:
		_, _ = io.ReadFull(br, make([]byte, 4+2))
	case 4:
		_, _ = io.ReadFull(br, make([]byte, 16+2))
	case 3:
		l := make([]byte, 1)
		_, _ = io.ReadFull(br, l)
		_, _ = io.ReadFull(br, make([]byte, int(l[0])+2))
	}
	up, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(upstream)))
	if err != nil {
		_, _ = c.Write([]byte{5, 5, 0, 1, 0, 0, 0, 0, 0, 0})
		return
	}
	defer up.Close()
	_, _ = c.Write([]byte{5, 0, 0, 1, 127, 0, 0, 1, 0, 0})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); _, _ = io.Copy(up, br); _ = up.(*net.TCPConn).CloseWrite() }()
	_, _ = io.Copy(c, up)
	wg.Wait()
}

// socksEgressOutbound 是指向一个 SOCKS5 替身的外部代理出站参数(与 externalproxy 翻出来的形状一致)。
func (r *liveRig) socksEgressOutbound(id string) *singbox.ChainOutbound {
	port := r.socksExit(id)
	return &singbox.ChainOutbound{Prebuilt: &singbox.Outbound{
		Type: "socks", Server: "127.0.0.1", ServerPort: port, Version: "5",
		Username: "litebox-" + id, Password: "pw-" + id,
	}}
}

// startProcess 写配置并起一个 sing-box 进程;测试结束时按进程号结束它(只结束自己起的)。返回进程号。
func (r *liveRig) startProcess(name string, cfg []byte) int {
	path := filepath.Join(r.dir, name+".json")
	if err := os.WriteFile(path, cfg, 0o600); err != nil {
		r.t.Fatal(err)
	}
	check := exec.Command(r.bin, "check", "-c", path)
	if out, err := check.CombinedOutput(); err != nil {
		r.t.Fatalf("%s: sing-box check 失败: %v\n%s\n配置:\n%s", name, err, out, cfg)
	}
	logf, err := os.Create(filepath.Join(r.dir, name+".log"))
	if err != nil {
		r.t.Fatal(err)
	}
	cmd := exec.Command(r.bin, "run", "-c", path)
	cmd.Stdout, cmd.Stderr = logf, logf
	if err := cmd.Start(); err != nil {
		r.t.Fatal(err)
	}
	r.t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
		_ = logf.Close()
		if r.t.Failed() {
			b, _ := os.ReadFile(filepath.Join(r.dir, name+".log"))
			r.t.Logf("%s 的日志:\n%s", name, b)
		}
	})
	return cmd.Process.Pid
}

func waitTCP(t *testing.T, port int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		c, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), 300*time.Millisecond)
		if err == nil {
			_ = c.Close()
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("端口 %d 没有在 10 秒内开始监听", port)
}

// startServer 渲染节点配置并在本机跑起来。返回渲染结果(供核对)。
func (r *liveRig) startServer(params singbox.NodeParams) singbox.Rendered {
	r.t.Helper()
	rendered, pid := r.startNamed("server", params)
	r.serverPID = pid
	return rendered
}

// startNamed 渲染一台「节点」的配置并跑起来(链式实测要两台:落地与发起方)。
func (r *liveRig) startNamed(name string, params singbox.NodeParams) (singbox.Rendered, int) {
	r.t.Helper()
	rendered, err := singbox.RenderJSON(params)
	if err != nil {
		r.t.Fatalf("渲染节点配置: %v", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(rendered.JSON, &doc); err != nil {
		r.t.Fatal(err)
	}
	inbounds, _ := doc["inbounds"].([]any)
	for _, raw := range inbounds {
		in := raw.(map[string]any)
		in["listen"] = "127.0.0.1"
		if tlsCfg, ok := in["tls"].(map[string]any); ok {
			if reality, ok := tlsCfg["reality"].(map[string]any); ok {
				hs := reality["handshake"].(map[string]any)
				hs["server"] = "127.0.0.1"
			}
		}
	}
	patched, _ := json.MarshalIndent(doc, "", "  ")
	pid := r.startProcess(name, patched)
	for _, in := range params.Inbounds {
		if !in.Protocol.UDPOnly() {
			waitTCP(r.t, in.ListenPort)
		}
	}
	return rendered, pid
}

// fetch 经探测客户端的 SOCKS 端口取一次拨测目标,返回出口身份。
func (r *liveRig) fetch(socksPort int, user, pass string, upload, pad int) (string, error) {
	conn, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(socksPort)), 3*time.Second)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(20 * time.Second))
	if err := socks5ConnectAs(conn, r.targetHost, r.targetPort, user, pass); err != nil {
		return "", err
	}
	body := strings.Repeat("u", upload)
	req := fmt.Sprintf("POST /?pad=%d HTTP/1.1\r\nHost: 127.0.0.1\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s",
		pad, len(body), body)
	if _, err := io.WriteString(conn, req); err != nil {
		return "", err
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}
	parts := strings.SplitN(string(b), "|", 3)
	return parts[0], nil
}

// probeSingle 用部署拨测的那份客户端配置(单用户)取一次。
func (r *liveRig) probeSingle(in singbox.InboundParams, target ProbeTarget, user singbox.User) (string, error) {
	port := freePort(r.t)
	cfg, err := buildProbeConfig(in, target, user, port)
	if err != nil {
		return "", err
	}
	name := fmt.Sprintf("client-%s-%s", in.Tag, user.Code)
	r.startProcess(name, cfg)
	waitTCP(r.t, port)
	return r.fetch(port, "", "", 0, 0)
}

// probeMulti 用部署拨测的那份多出口客户端配置逐出口取一次;返回 出口 id → 出口身份(或错误文本)。
func (r *liveRig) probeMulti(in singbox.InboundParams, target ProbeTarget, user singbox.User, upload, pad int) map[int64]string {
	port := freePort(r.t)
	cfg, dials, err := buildMultiProbeConfig(in, target, user, port)
	if err != nil {
		r.t.Fatalf("多出口探测配置: %v", err)
	}
	r.startProcess(fmt.Sprintf("client-%s-%s-multi", in.Tag, user.Code), cfg)
	waitTCP(r.t, port)
	out := make(map[int64]string, len(dials))
	for _, d := range dials {
		id, err := r.fetch(port, d.user, d.pass, upload, pad)
		if err != nil {
			id = "ERR:" + err.Error()
		}
		out[d.probe.ID] = id
	}
	return out
}

func (r *liveRig) counters(apiPort int) map[string]int64 {
	r.t.Helper()
	c, err := v2rayapi.NewClient(net.JoinHostPort("127.0.0.1", strconv.Itoa(apiPort)),
		func(ctx context.Context, addr string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "tcp", addr)
		})
	if err != nil {
		r.t.Fatal(err)
	}
	defer c.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	snap, err := c.Sample(ctx, nil)
	if err != nil {
		r.t.Fatalf("读计数器: %v", err)
	}
	out := make(map[string]int64, len(snap.Counters))
	for k, v := range snap.Counters {
		out[k.UserCode+"/"+string(k.Direction)] = v
	}
	return out
}

// ---- 测试数据 ----

func liveRealityKeys(t *testing.T) (priv, pub string) {
	t.Helper()
	k, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	enc := base64.RawURLEncoding
	return enc.EncodeToString(k.Bytes()), enc.EncodeToString(k.PublicKey().Bytes())
}

func liveUUID(t *testing.T) string {
	t.Helper()
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func liveUsers(t *testing.T, n int) []singbox.User {
	t.Helper()
	users := make([]singbox.User, 0, n)
	for i := 1; i <= n; i++ {
		ss, err := singbox.GenerateSSKey()
		if err != nil {
			t.Fatal(err)
		}
		snell, err := singbox.GenerateSnellKey()
		if err != nil {
			t.Fatal(err)
		}
		users = append(users, singbox.User{
			Code: fmt.Sprintf("user_%06d", i), UUID: liveUUID(t), SSPassword: ss, SnellUserKey: snell,
		})
	}
	return users
}

func liveShortID(t *testing.T) string {
	t.Helper()
	b := make([]byte, 4)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b)
}

// liveCase 是一个入站与它在本机实测里要验的东西。
type liveCase struct {
	in     singbox.InboundParams
	pub    string
	expect map[int64]string // 多出口:出口 id → 期望的出口身份
}

func (r *liveRig) realityInbound(id int64, proto singbox.Protocol, users []singbox.User) (singbox.InboundParams, string) {
	priv, pub := liveRealityKeys(r.t)
	return singbox.InboundParams{
		ID: id, Tag: fmt.Sprintf("in-%d", id), Protocol: proto, ListenPort: freePort(r.t),
		RealityDest: "reality.example.com", RealityPort: r.destPort,
		RealityPrivateKey: priv, ShortID: liveShortID(r.t), Users: users,
	}, pub
}

// anytlsInbound 是 AnyTLS 入站:REALITY 模式与 VLESS 同一套参数,证书模式用面板生成的自签证书
// (探测客户端按部署时同一个函数固定它的公钥)。
func (r *liveRig) anytlsInbound(id int64, mode singbox.TLSMode, users []singbox.User) (singbox.InboundParams, string) {
	if mode == singbox.TLSModeReality {
		in, pub := r.realityInbound(id, singbox.ProtocolAnyTLS, users)
		in.TLSMode = mode
		return in, pub
	}
	cert, key, err := singbox.GenerateSelfSignedCert("cdn.example.com")
	if err != nil {
		r.t.Fatal(err)
	}
	return singbox.InboundParams{
		ID: id, Tag: fmt.Sprintf("in-%d", id), Protocol: singbox.ProtocolAnyTLS, ListenPort: freePort(r.t),
		TLSMode: mode, TLSServerName: "cdn.example.com", TLSCertPEM: cert, TLSKeyPEM: key, Users: users,
	}, ""
}

func (r *liveRig) ssInbound(id int64, method singbox.SSMethod, users []singbox.User) singbox.InboundParams {
	key, err := singbox.GenerateSSKey()
	if err != nil {
		r.t.Fatal(err)
	}
	return singbox.InboundParams{
		ID: id, Tag: fmt.Sprintf("in-%d", id), Protocol: singbox.ProtocolShadowsocks, ListenPort: freePort(r.t),
		SSMethod: method, SSPassword: key, Users: users,
	}
}

func (r *liveRig) snellInbound(id int64, version int, shared bool, users []singbox.User) singbox.InboundParams {
	psk, err := singbox.GenerateSnellKey()
	if err != nil {
		r.t.Fatal(err)
	}
	in := singbox.InboundParams{
		ID: id, Tag: fmt.Sprintf("in-%d", id), Protocol: singbox.ProtocolSnell, ListenPort: freePort(r.t),
		SnellVersion: version, SnellPSK: psk, SnellSharedPSK: shared, Users: users,
	}
	if shared {
		in.Users = nil
		in.SnellObfsMode = singbox.SnellObfsHTTP
	}
	return in
}

// withEgresses 把一个入站改成多出口:一个直连出口 + 每个替身身份一个外部代理出口。
// 返回出口 id → 期望的出口身份。exitIDs 里同一个身份出现两次时两个出口共用一个出站(ShareKey 相同)。
func (r *liveRig) withEgresses(in *singbox.InboundParams, firstID int64, exitIDs ...string) map[int64]string {
	in.MultiEgress = true
	expect := map[int64]string{}
	id := firstID
	in.Egresses = append(in.Egresses, singbox.EgressParams{ID: id, Seed: "seed-direct-" + in.Tag, Direct: true, WGSlot: 1})
	expect[id] = "exit:direct"
	for _, x := range exitIDs {
		id++
		in.Egresses = append(in.Egresses, singbox.EgressParams{
			ID: id, Seed: fmt.Sprintf("seed-%s-%d", in.Tag, id), Chain: r.socksEgressOutbound(x),
			ShareKey: "ext-" + x, WGSlot: len(in.Egresses) + 1,
		})
		expect[id] = "exit:" + x
	}
	return expect
}

// runLiveCases 起服务端、逐入站逐用户拨,核对出口身份与计数器。
func (r *liveRig) runLiveCases(cases []liveCase) {
	t := r.t
	apiPort := freePort(t)
	params := singbox.NodeParams{APIPort: apiPort, LogLevel: "info"}
	for _, c := range cases {
		params.Inbounds = append(params.Inbounds, c.in)
	}
	rendered := r.startServer(params)
	_ = rendered
	time.Sleep(2 * time.Second)
	idle := procMemory(r.serverPID)

	const upload, pad = 3000, 5000
	for _, c := range cases {
		c := c
		target := ProbeTarget{Tag: c.in.Tag, RealityPublicKey: c.pub}
		if !c.in.MultiEgress {
			users := c.in.Users
			if c.in.SharedCredential() {
				users = []singbox.User{{Code: "shared"}}
			}
			for _, u := range users {
				got, err := r.probeSingle(c.in, target, u)
				if err != nil {
					t.Errorf("%s(%s)用户 %s:%v", c.in.Tag, c.in.Protocol.Label(), u.Code, err)
					continue
				}
				if got != "exit:direct" {
					t.Errorf("%s 用户 %s 取回 %q,想要 exit:direct", c.in.Tag, u.Code, got)
				}
			}
			continue
		}
		for _, e := range c.in.Egresses {
			target.Egresses = append(target.Egresses, EgressProbe{ID: e.ID, Seed: e.Seed, WGSlot: e.WGSlot, Label: strconv.FormatInt(e.ID, 10)})
		}
		for _, u := range c.in.Users {
			if u.Link {
				continue
			}
			got := r.probeMulti(c.in, target, u, upload, pad)
			for eid, want := range c.expect {
				if got[eid] != want {
					t.Errorf("%s(%s)用户 %s 出口 %d:取回 %q,想要 %q",
						c.in.Tag, c.in.Protocol.Label(), u.Code, eid, got[eid], want)
				}
			}
		}
		// 基础凭据直接连多出口入站必须被拒:它不属于任何出口,兜底规则拒绝,不能回落到 direct。
		if got, err := r.probeSingle(c.in, target, c.in.Users[0]); err == nil {
			t.Errorf("%s(%s):用户的基础凭据直接连多出口入站居然通了(取回 %q)—— 应当被拒绝",
				c.in.Tag, c.in.Protocol.Label(), got)
		}
	}

	// 计数器:多出口入站上的流量记在「用户代码@入口#出口」上,拆回来是真实用户代码。
	counters := r.counters(apiPort)
	for _, c := range cases {
		if !c.in.MultiEgress || c.in.Unmetered {
			continue
		}
		for _, u := range c.in.Users {
			for _, e := range c.in.Egresses {
				name := billing.EgressCounterName(u.Code, c.in.ID, e.ID)
				down := counters[name+"/downlink"]
				up := counters[name+"/uplink"]
				if down < pad || up < upload {
					t.Errorf("%s 用户 %s 出口 %d 的计数器 %s:上行 %d / 下行 %d,至少应有 %d / %d",
						c.in.Tag, u.Code, e.ID, name, up, down, upload, pad)
				}
				code, _, eg, ok := billing.SplitEgressCounter(name)
				if !ok || code != u.Code || eg != e.ID {
					t.Errorf("计数器名 %s 拆不回 %s / 出口 %d", name, u.Code, e.ID)
				}
			}
		}
	}
	if t.Failed() {
		t.Logf("计数器:%v", counters)
	}
	if idle != "" {
		t.Logf("服务端内存:启动后 %s;跑完全部拨测后 %s", idle, procMemory(r.serverPID))
	}
}

// procMemory 读一个进程的 VmRSS 与 VmHWM(只在 Linux 上有;别的系统返回空串)。
func procMemory(pid int) string {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		return ""
	}
	var parts []string
	for _, line := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(line, "VmRSS:") || strings.HasPrefix(line, "VmHWM:") {
			parts = append(parts, strings.Join(strings.Fields(line), " "))
		}
	}
	return strings.Join(parts, ", ")
}

// TestLiveBinaryProtocols 是 S1 的协议回归:现有每一种入站形态在真实二进制上都要能连、能分流。
func TestLiveBinaryProtocols(t *testing.T) {
	r := newLiveRig(t)
	users := liveUsers(t, 2)

	vless, vlessPub := r.realityInbound(1, singbox.ProtocolVLESSReality, users)
	trojan, trojanPub := r.realityInbound(2, singbox.ProtocolTrojan, users)
	vlessMulti, vlessMultiPub := r.realityInbound(7, singbox.ProtocolVLESSReality, users)
	vlessExpect := r.withEgresses(&vlessMulti, 70, "hkt", "hinet")
	ssMulti := r.ssInbound(8, singbox.SSMethodAES128GCM, users)
	ssExpect := r.withEgresses(&ssMulti, 80, "hkt", "hinet")
	legacyMulti := r.ssInbound(9, singbox.SSMethodLegacyAES128GCM, users)
	legacyExpect := r.withEgresses(&legacyMulti, 90, "hkt")
	trojanMulti, trojanMultiPub := r.realityInbound(10, singbox.ProtocolTrojan, users)
	trojanExpect := r.withEgresses(&trojanMulti, 100, "hkt", "hinet")
	// Snell 逐用户凭据(v5 与 v6)多出口:不同 userkey 必须被内核认成不同的路由身份(S4 的前置验证)。
	snell6Multi := r.snellInbound(11, singbox.SnellVersion6, false, users)
	snell6Expect := r.withEgresses(&snell6Multi, 110, "hkt", "hinet")
	snell5Multi := r.snellInbound(12, singbox.SnellVersion5, false, users)
	snell5Multi.SnellObfsMode = singbox.SnellObfsHTTP
	snell5Expect := r.withEgresses(&snell5Multi, 120, "hkt")
	// AnyTLS(S5):REALITY 与自签证书两种 TLS 模式,各自单出口与多出口。
	anyReality, anyRealityPub := r.anytlsInbound(13, singbox.TLSModeReality, users)
	anySelf, _ := r.anytlsInbound(14, singbox.TLSModeSelfSigned, users)
	anyRealityMulti, anyRealityMultiPub := r.anytlsInbound(15, singbox.TLSModeReality, users)
	anyRealityExpect := r.withEgresses(&anyRealityMulti, 150, "hkt", "hinet")
	anySelfMulti, _ := r.anytlsInbound(16, singbox.TLSModeSelfSigned, users)
	anySelfExpect := r.withEgresses(&anySelfMulti, 160, "hkt", "hinet")

	r.runLiveCases([]liveCase{
		{in: vless, pub: vlessPub},
		{in: trojan, pub: trojanPub},
		{in: r.ssInbound(3, singbox.SSMethodAES128GCM, users)},
		{in: r.ssInbound(4, singbox.SSMethodLegacyChaCha20, users)},
		{in: r.snellInbound(5, singbox.SnellVersion6, false, users)},
		{in: r.snellInbound(6, singbox.SnellVersion5, true, nil)},
		{in: vlessMulti, pub: vlessMultiPub, expect: vlessExpect},
		{in: ssMulti, expect: ssExpect},
		{in: legacyMulti, expect: legacyExpect},
		{in: trojanMulti, pub: trojanMultiPub, expect: trojanExpect},
		{in: snell6Multi, expect: snell6Expect},
		{in: snell5Multi, expect: snell5Expect},
		{in: anyReality, pub: anyRealityPub},
		{in: anySelf},
		{in: anyRealityMulti, pub: anyRealityMultiPub, expect: anyRealityExpect},
		{in: anySelfMulti, expect: anySelfExpect},
	})
}

// liveLanding 是一台链式落地:它的入站、REALITY 公钥(不是 REALITY 时为空)与链路凭据要挂在哪个出口上(0 = 固定出口)。
type liveLanding struct {
	in     singbox.InboundParams
	pub    string
	pinned int64
	want   string // 经它出去时取回的出口身份
}

// TestLiveBinaryChains 是链式落地的本机实测:两台 sing-box(落地与发起方),发起方的链式出站与部署时同一个函数
// (singbox.SelfClient + ClientOutbound)拼出来。经落地出口取回的身份证明流量真的走到了落地的那个出口;
// 落地上链路代码的计数器证明是落地那一份凭据在认证。
func TestLiveBinaryChains(t *testing.T) {
	r := newLiveRig(t)
	users := liveUsers(t, 1)
	chainUUID := liveUUID(t)

	trojanSingle, trojanSinglePub := r.realityInbound(41, singbox.ProtocolTrojan, nil)
	trojanMulti, trojanMultiPub := r.realityInbound(42, singbox.ProtocolTrojan, nil)
	multiExpect := r.withEgresses(&trojanMulti, 420, "hkt")
	var hkt int64
	for id, want := range multiExpect {
		if want == "exit:hkt" {
			hkt = id
		}
	}
	// AnyTLS 落地(S5):自签证书单出口(发起方固定落地证书的公钥),REALITY 多出口(选定出口)。
	anySelf, _ := r.anytlsInbound(43, singbox.TLSModeSelfSigned, nil)
	anyMulti, anyMultiPub := r.anytlsInbound(44, singbox.TLSModeReality, nil)
	anyExpect := r.withEgresses(&anyMulti, 440, "hinet")
	var hinet int64
	for id, want := range anyExpect {
		if want == "exit:hinet" {
			hinet = id
		}
	}
	landings := []liveLanding{
		{in: trojanSingle, pub: trojanSinglePub, want: "exit:direct"},
		{in: trojanMulti, pub: trojanMultiPub, pinned: hkt, want: "exit:hkt"},
		{in: anySelf, want: "exit:direct"},
		{in: anyMulti, pub: anyMultiPub, pinned: hinet, want: "exit:hinet"},
	}

	landingAPI := freePort(t)
	lp := singbox.NodeParams{APIPort: landingAPI, LogLevel: "info"}
	hp := singbox.NodeParams{APIPort: freePort(t), LogLevel: "info"}
	var hostCases []liveCase
	for i, l := range landings {
		code := fmt.Sprintf("chain_%06d", i+1)
		link := singbox.User{Code: code, UUID: chainUUID, Link: true, EgressID: l.pinned}
		l.in.Users = append(append([]singbox.User{}, users...), link)
		lp.Inbounds = append(lp.Inbounds, l.in)

		// 发起方:按落地派生(多出口落地时按选定的出口),再由统一的客户端出站函数拼出链式出站。
		cred := singbox.User{Code: code, UUID: chainUUID}
		if l.pinned != 0 {
			var seed string
			for _, e := range l.in.Egresses {
				if e.ID == l.pinned {
					seed = e.Seed
				}
			}
			d, err := singbox.ChainEgressCredential(cred, l.in.Protocol, l.in.ID, seed)
			if err != nil {
				t.Fatal(err)
			}
			cred = d
		}
		c, err := singbox.SelfClient(l.in, l.pub, cred, "127.0.0.1", l.in.ListenPort)
		if err != nil {
			t.Fatal(err)
		}
		host, hostPub := r.realityInbound(int64(51+i), singbox.ProtocolVLESSReality, users)
		host.Chain = &c
		hp.Inbounds = append(hp.Inbounds, host)
		hostCases = append(hostCases, liveCase{in: host, pub: hostPub})
	}
	r.startNamed("landing", lp)
	r.startNamed("host", hp)
	time.Sleep(2 * time.Second)

	for i, hc := range hostCases {
		got, err := r.probeSingle(hc.in, ProbeTarget{Tag: hc.in.Tag, RealityPublicKey: hc.pub}, users[0])
		if err != nil {
			t.Errorf("经 %s 链到 %s:%v", hc.in.Tag, landings[i].in.Tag, err)
			continue
		}
		if got != landings[i].want {
			t.Errorf("经 %s 链到 %s 取回 %q,想要 %q", hc.in.Tag, landings[i].in.Tag, got, landings[i].want)
		}
	}
	counters := r.counters(landingAPI)
	for i, l := range landings {
		code := fmt.Sprintf("chain_%06d", i+1)
		name := code
		if l.pinned != 0 {
			name = billing.EgressCounterName(code, l.in.ID, l.pinned)
		}
		if counters[name+"/downlink"] == 0 {
			t.Errorf("落地 %s 上链路凭据 %s 没有流量:链式出站没有用它认证", l.in.Tag, name)
		}
	}
	if t.Failed() {
		t.Logf("落地计数器:%v", counters)
	}
}

// TestLiveBinaryAnyTLSPinEnforced 证明自签证书模式真的在校验:客户端固定的是另一张证书的公钥时必须连不上 ——
// 「固定一张证书」与「跳过校验」只差这一条,不验它的话,一份把 insecure 偷偷写进去的配置会照样全绿。
func TestLiveBinaryAnyTLSPinEnforced(t *testing.T) {
	r := newLiveRig(t)
	users := liveUsers(t, 1)
	in, _ := r.anytlsInbound(61, singbox.TLSModeSelfSigned, users)
	r.startNamed("anytls-pin", singbox.NodeParams{APIPort: freePort(t), LogLevel: "info", Inbounds: []singbox.InboundParams{in}})
	time.Sleep(2 * time.Second)

	target := ProbeTarget{Tag: in.Tag}
	if got, err := r.probeSingle(in, target, users[0]); err != nil || got != "exit:direct" {
		t.Fatalf("固定正确的证书应当连得上:%q / %v", got, err)
	}
	other, _, err := singbox.GenerateSelfSignedCert("cdn.example.com")
	if err != nil {
		t.Fatal(err)
	}
	wrong := in
	wrong.TLSCertPEM = other
	got, err := r.probeSingle(wrong, target, users[0])
	if err == nil {
		t.Fatalf("固定另一张证书的公钥居然也连上了(取回 %q):证书根本没在校验", got)
	}
	// 失败必须出在证书那一步,不然这个用例证明不了任何事。客户端校验失败时会给服务端发一个 bad_certificate 告警,
	// 服务端日志里记的正是这一句(探测客户端自己的日志在它退出时就没了)。
	b, _ := os.ReadFile(filepath.Join(r.dir, "anytls-pin.log"))
	if !strings.Contains(string(b), "bad certificate") {
		t.Fatalf("失败原因不是证书校验(%v),服务端日志:%q", err, b)
	}
}
