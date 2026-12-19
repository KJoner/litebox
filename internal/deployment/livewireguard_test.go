package deployment

import (
	"fmt"
	"net"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/litebox/litebox/internal/billing"
	"github.com/litebox/litebox/internal/singbox"
)

// WireGuard 的本机真实二进制实测(v25)。二进制要带 with_wireguard 与 with_gvisor,不带时跳过。

func wgRig(t *testing.T) *liveRig {
	r := newLiveRig(t)
	if out, err := execVersion(r.bin); err != nil || !strings.Contains(out, "with_wireguard") || !strings.Contains(out, "with_gvisor") {
		t.Skipf("这份二进制没有编进 WireGuard:%v\n%s", err, out)
	}
	// 找一个本机的非回环 IPv4:目标要在这台机器上,又不能是回环。
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range addrs {
		if ipn, ok := a.(*net.IPNet); ok && ipn.IP.To4() != nil && !ipn.IP.IsLoopback() && !ipn.IP.IsLinkLocalUnicast() {
			if l, err := net.Listen("tcp", net.JoinHostPort(ipn.IP.String(), "0")); err == nil {
				_ = l.Close()
				r.targetHost = ipn.IP.String()
				r.targetPort = r.identityServerOn(r.targetHost, "direct")
				return r
			}
		}
	}
	t.Skip("本机没有可用的非回环 IPv4")
	return nil
}

func freeUDPPort(t *testing.T) int {
	t.Helper()
	c, err := net.ListenPacket("udp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	return c.LocalAddr().(*net.UDPAddr).Port
}

func (r *liveRig) wgInbound(id int64, psk bool, users []singbox.User) singbox.InboundParams {
	priv, err := singbox.GenerateWGPrivateKey()
	if err != nil {
		r.t.Fatal(err)
	}
	pub, err := singbox.WGPublicKey(priv)
	if err != nil {
		r.t.Fatal(err)
	}
	return singbox.InboundParams{
		ID: id, Tag: fmt.Sprintf("in-%d", id), Protocol: singbox.ProtocolWireGuard, ListenPort: freeUDPPort(r.t),
		WGPrivateKey: priv, WGPublicKey: pub, WGPSK: psk, Users: users,
	}
}

// 自建 WireGuard 入口:单出口、多出口、与别的协议同机;拨测 peer 与真实用户都连得上,逐人计数,
// 认不出的密钥连不上,回环目标被拒。
func TestLiveBinaryWireGuard(t *testing.T) {
	r := wgRig(t)
	users := liveUsers(t, 2)
	single := r.wgInbound(21, true, users)
	multi := r.wgInbound(22, false, users)
	expect := r.withEgresses(&multi, 220, "hkt", "hinet")
	vless, vlessPub := r.realityInbound(23, singbox.ProtocolVLESSReality, users)
	apiPort := freePort(t)
	r.startServer(singbox.NodeParams{APIPort: apiPort, LogLevel: "info", MemLimitMB: 128,
		Inbounds: []singbox.InboundParams{single, multi, vless}})
	time.Sleep(2 * time.Second)

	probe, err := singbox.WGProbeUser(single.WGPrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	for _, u := range append([]singbox.User{probe}, users...) {
		if got, err := r.probeSingle(single, ProbeTarget{Tag: single.Tag}, u); err != nil || got != "exit:direct" {
			t.Errorf("单出口 %s 取回 %q / %v", u.Code, got, err)
		}
	}
	if got, err := r.probeSingle(vless, ProbeTarget{Tag: vless.Tag, RealityPublicKey: vlessPub}, users[0]); err != nil || got != "exit:direct" {
		t.Errorf("同机的 VLESS 取回 %q / %v", got, err)
	}

	target := ProbeTarget{Tag: multi.Tag}
	for _, e := range multi.Egresses {
		target.Egresses = append(target.Egresses, EgressProbe{ID: e.ID, Seed: e.Seed, WGSlot: e.WGSlot})
	}
	multiProbe, err := singbox.WGProbeUser(multi.WGPrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	const upload, pad = 3000, 5000
	for _, u := range []singbox.User{multiProbe, users[0], users[1]} {
		got := r.probeMulti(multi, target, u, upload, pad)
		for id, want := range expect {
			if got[id] != want {
				t.Errorf("多出口 %s 出口 %d 取回 %q,想要 %q", u.Code, id, got[id], want)
			}
		}
	}
	// 基础凭据不属于任何出口:握手就不完成,更不会回落到 direct。
	if got, err := r.probeSingle(multi, target, users[0]); err == nil {
		t.Errorf("基础凭据直接连多出口入口居然通了(取回 %q)", got)
	}
	// 不在册的人:握手永远不完成。
	if got, err := r.probeSingle(single, ProbeTarget{Tag: single.Tag}, singbox.User{Code: "user_000009", UUID: liveUUID(t)}); err == nil {
		t.Errorf("不在册的密钥居然连上了(取回 %q)", got)
	}
	// 回环目标:用户不能借隧道连到节点自己的端口(API、别的服务)。
	host, port := r.targetHost, r.targetPort
	r.targetHost, r.targetPort = "127.0.0.1", r.identityServer("loopback")
	if got, err := r.probeSingle(single, ProbeTarget{Tag: single.Tag}, users[1]); err == nil {
		t.Errorf("经 WireGuard 连到了节点的回环服务(取回 %q)", got)
	}
	r.targetHost, r.targetPort = host, port

	counters := r.counters(apiPort)
	for _, u := range users {
		if n := counters[billing.EntryCounterName(u.Code, single.ID)+"/downlink"]; n == 0 {
			t.Errorf("单出口 %s 没有流量记录", u.Code)
		}
		for _, e := range multi.Egresses {
			name := billing.EgressCounterName(u.Code, multi.ID, e.ID)
			if up, down := counters[name+"/uplink"], counters[name+"/downlink"]; up < upload || down < pad {
				t.Errorf("%s:上行 %d / 下行 %d,至少应有 %d / %d", name, up, down, upload, pad)
			}
		}
	}
	for name := range counters {
		if strings.Contains(name, singbox.WGProbeCode) {
			t.Errorf("拨测 peer 的流量不该进计数器:%s", name)
		}
	}
	if t.Failed() {
		t.Logf("计数器:%v", counters)
	}
}

// 链式两个方向:别的协议链到 WireGuard 落地(单出口与选定出口)、WireGuard 入口链到别的协议、WireGuard 链到 WireGuard;
// 以及两个入口共用一条外部 WireGuard。
func TestLiveBinaryWireGuardChains(t *testing.T) {
	r := wgRig(t)
	users := liveUsers(t, 1)
	cred := func(code string) singbox.User { return singbox.User{Code: code, UUID: liveUUID(t)} }
	link := func(u singbox.User, egress int64) singbox.User { u.Link, u.EgressID = true, egress; return u }

	a, b, c, d, ext := cred("chain_000001"), cred("chain_000002"), cred("chain_000003"), cred("chain_000004"), cred("user_000777")
	wgLand := r.wgInbound(31, true, []singbox.User{users[0], link(a, 0), link(d, 0), ext})
	wgMulti := r.wgInbound(32, true, nil)
	expect := r.withEgresses(&wgMulti, 320, "hkt")
	var hkt singbox.EgressParams
	for _, e := range wgMulti.Egresses {
		if expect[e.ID] == "exit:hkt" {
			hkt = e
		}
	}
	wgMulti.Users = []singbox.User{users[0], link(b, hkt.ID)}
	tjLand, tjPub := r.realityInbound(33, singbox.ProtocolTrojan, []singbox.User{link(c, 0)})
	landingAPI := freePort(t)
	r.startNamed("landing", singbox.NodeParams{APIPort: landingAPI, LogLevel: "info", MemLimitMB: 256,
		Inbounds: []singbox.InboundParams{wgLand, wgMulti, tjLand}})

	self := func(in singbox.InboundParams, pub string, u singbox.User) *singbox.ChainOutbound {
		t.Helper()
		co, err := singbox.SelfClient(in, pub, u, "127.0.0.1", in.ListenPort)
		if err != nil {
			t.Fatal(err)
		}
		return &co
	}
	derived, err := singbox.ChainEgressCredential(b, wgMulti.Protocol, wgMulti.ID, hkt.Seed)
	if err != nil {
		t.Fatal(err)
	}
	derived.WGSlot = hkt.WGSlot

	h1, p1 := r.realityInbound(51, singbox.ProtocolVLESSReality, users)
	h1.Chain = self(wgLand, "", a)
	h2, p2 := r.realityInbound(52, singbox.ProtocolVLESSReality, users)
	h2.Chain = self(wgMulti, "", derived)
	h3 := r.wgInbound(53, true, users)
	h3.Chain = self(tjLand, tjPub, c)
	h4 := r.wgInbound(54, true, users)
	h4.Chain = self(wgLand, "", d)
	// 外部 WireGuard:拿落地上一个普通用户的配置当「别人给的线路」,两个入口共用(ShareKey 相同)。
	extClient, err := singbox.WGClientFor(wgLand, ext)
	if err != nil {
		t.Fatal(err)
	}
	extOut, err := singbox.WGOutbound(extClient, "", "127.0.0.1", wgLand.ListenPort)
	if err != nil {
		t.Fatal(err)
	}
	h5, p5 := r.realityInbound(55, singbox.ProtocolVLESSReality, users)
	h5.Chain = &singbox.ChainOutbound{Prebuilt: &extOut, ShareKey: "ext-1"}
	h6, p6 := r.realityInbound(56, singbox.ProtocolVLESSReality, users)
	h6.Chain = &singbox.ChainOutbound{Prebuilt: &extOut, ShareKey: "ext-1"}
	rendered, _ := r.startNamed("host", singbox.NodeParams{APIPort: freePort(t), LogLevel: "info", MemLimitMB: 256,
		Inbounds: []singbox.InboundParams{h1, h2, h3, h4, h5, h6}})
	// 入口 h3 / h4 两个服务端 + 出站 wgLand(a)、wgMulti(b)、wgLand(d)、外部 1 个 = 6。
	if n := len(rendered.Config.Endpoints); n != 6 {
		t.Errorf("发起方应有 6 个端点(外部那条只建一个),得到 %d", n)
	}
	time.Sleep(2 * time.Second)

	for _, tc := range []struct {
		name string
		in   singbox.InboundParams
		pub  string
		want string
	}{
		{"VLESS → WireGuard", h1, p1, "exit:direct"},
		{"VLESS → WireGuard 多出口的选定出口", h2, p2, "exit:hkt"},
		{"WireGuard → Trojan", h3, "", "exit:direct"},
		{"WireGuard → WireGuard", h4, "", "exit:direct"},
		{"VLESS → 外部 WireGuard(第一个入口)", h5, p5, "exit:direct"},
		{"VLESS → 外部 WireGuard(第二个入口)", h6, p6, "exit:direct"},
	} {
		got, err := r.probeSingle(tc.in, ProbeTarget{Tag: tc.in.Tag, RealityPublicKey: tc.pub}, users[0])
		if err != nil || got != tc.want {
			t.Errorf("%s:取回 %q / %v,想要 %q", tc.name, got, err, tc.want)
		}
	}
	counters := r.counters(landingAPI)
	for _, name := range []string{
		billing.EntryCounterName(a.Code, wgLand.ID), billing.EgressCounterName(b.Code, wgMulti.ID, hkt.ID), c.Code,
		billing.EntryCounterName(d.Code, wgLand.ID), billing.EntryCounterName(ext.Code, wgLand.ID),
	} {
		if counters[name+"/downlink"] == 0 {
			t.Errorf("落地上 %s 没有流量记录(%v)", name, counters)
		}
	}
}

func execVersion(bin string) (string, error) {
	out, err := exec.Command(bin, "version").CombinedOutput()
	return string(out), err
}
