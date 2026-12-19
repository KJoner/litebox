package singbox

import (
	"encoding/json"
	"fmt"
	"net/netip"
	"strings"
	"testing"

	"github.com/litebox/litebox/internal/billing"
)

// 测试用的服务端私钥:由固定字节算出来的假密钥,不对应任何真实节点。
var testWGServerKey = testClientKey(250)

func wgParams() NodeParams {
	return NodeParams{APIPort: 28080, MemTotalMB: 220, MemLimitMB: 256, Inbounds: []InboundParams{{
		ID: 5, Tag: "in-5", Protocol: ProtocolWireGuard, ListenPort: 51820,
		WGPrivateKey: testWGServerKey, WGPSK: true, WGMTU: 1400,
		Users: []User{
			{Code: "user_000001", UUID: "0e53ec27-4f42-48da-a473-6ada91959d35"},
			{Code: "user_000002", UUID: "1a2b3c4d-5e6f-4a8b-9c0d-1e2f3a4b5c6d"},
		},
	}}}
}

func externalWG(priv string) *ChainOutbound {
	pub, _ := WGPublicKey(testWGServerKey)
	out, err := WGOutbound(WGClient{PrivateKey: priv, PeerPublicKey: pub, Addresses: []string{"10.2.0.2/32"}}, "", "198.51.100.9", 51820)
	if err != nil {
		panic(err)
	}
	return &ChainOutbound{Prebuilt: &out, ShareKey: "ext-7"}
}

func testClientKey(n byte) string {
	var raw [32]byte
	raw[5] = n
	return encodeWGPrivate(raw)
}

func TestWireGuardRenderShape(t *testing.T) {
	cfg, err := Render(wgParams())
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Inbounds) != 0 || len(cfg.Endpoints) != 1 {
		t.Fatalf("WireGuard 应当渲染成 endpoint:%d 个 inbound、%d 个 endpoint", len(cfg.Inbounds), len(cfg.Endpoints))
	}
	ep := cfg.Endpoints[0]
	if ep.System || !ep.IsServer() || ep.MTU != 1400 || ep.UDPTimeout != "2m" {
		t.Errorf("端点参数不对:%+v", ep)
	}
	// 两个用户 + 一个拨测 peer。
	if len(ep.Peers) != 3 {
		t.Fatalf("应当有 3 个 peer(两个用户 + 拨测),实际 %d", len(ep.Peers))
	}
	for _, p := range ep.Peers {
		if len(p.AllowedIPs) != 2 || !strings.HasSuffix(p.AllowedIPs[0], "/32") || !strings.HasSuffix(p.AllowedIPs[1], "/128") {
			t.Errorf("peer 的 allowed_ips 只能是它自己的 /32 与 /128:%v", p.AllowedIPs)
		}
		if p.PreSharedKey == "" || p.Address != "" {
			t.Errorf("peer 参数不对:%+v", p)
		}
	}
	// 计数器:每个用户一个逐 peer 出站,拨测 peer 不计数。
	want := []string{"wg:user_000001@5", "wg:user_000002@5"}
	if got := cfg.Experimental.V2RayAPI.Stats.Outbounds; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("统计白名单 %v,应当是 %v", got, want)
	}
	if n := len(cfg.Experimental.V2RayAPI.Stats.Inbounds) + len(cfg.Experimental.V2RayAPI.Stats.Users); n != 0 {
		t.Errorf("WireGuard 没有 user>>> 计数器,不该进 inbounds / users 白名单")
	}
	rules := cfg.Route.Rules
	if rules[0].Action != RouteActionReject || !containsString(rules[0].IPCIDR, "127.0.0.0/8") ||
		!containsString(rules[0].IPCIDR, "10.64.0.0/10") {
		t.Errorf("第一条规则要拦住本机回环与隧道地址:%+v", rules[0])
	}
	if last := rules[len(rules)-1]; last.Action != RouteActionReject || len(last.SourceIPCIDR) != 0 {
		t.Errorf("最后一条要兜底拒绝:%+v", last)
	}
	raw, _ := json.Marshal(ep)
	if !strings.Contains(string(raw), `"system":false`) {
		t.Errorf("要写明 system=false:%s", raw)
	}
}

// 没有 WireGuard 的配置里不能出现任何与它有关的字段 —— 存量节点升级后逐字节不变,compat_test 钉着整份,
// 这里再说清楚是哪几样。
func TestNoWireGuardLeavesNoTrace(t *testing.T) {
	p := v3Params()
	p.MemLimitMB = 128
	got, err := RenderJSON(p)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"endpoints", "debug", "outbounds\": []", "source_ip_cidr", "wireguard"} {
		if strings.Contains(string(got.JSON), s) {
			t.Errorf("没有 WireGuard 的配置里出现了 %q", s)
		}
	}
	base, _ := RenderJSON(v3Params())
	if base.SHA256 != got.SHA256 {
		t.Error("有效内存上限不该影响没有 WireGuard 的节点的配置")
	}
}

func TestWireGuardPeerDerivation(t *testing.T) {
	u := User{Code: "user_000001", UUID: "0e53ec27-4f42-48da-a473-6ada91959d35"}
	a, err := WGPeerFor(u, 5, true)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := WGPeerFor(u, 5, true)
	if a != b {
		t.Fatal("派生必须是确定的 —— 服务端与订阅各算一遍,对不上就是一条握手不了的线路")
	}
	if pub, _ := WGPublicKey(a.PrivateKey); pub != a.PublicKey {
		t.Error("公钥与私钥不配对")
	}
	other, _ := WGPeerFor(u, 6, true)
	if other.PrivateKey == a.PrivateKey || other.PSK == a.PSK {
		t.Error("不同入口的密钥必须不同")
	}
	u.UUID = "1a2b3c4d-5e6f-4a8b-9c0d-1e2f3a4b5c6d"
	if reset, _ := WGPeerFor(u, 5, true); reset.PrivateKey == a.PrivateKey || reset.V4 != a.V4 {
		t.Error("重置 UUID 要换密钥、不换隧道地址")
	}
	if noPSK, _ := WGPeerFor(u, 5, false); noPSK.PSK != "" {
		t.Error("入口没开预共享密钥时不该有 PSK")
	}
	if a.V4.String() != "10.64.0.1" {
		t.Errorf("user_000001 的隧道地址是 %s", a.V4)
	}
}

// 地址由代码与槽位直接算,任何两个(代码, 槽位)都不能撞,也不能撞上服务端自己的地址。
func TestWireGuardAddressesNeverCollide(t *testing.T) {
	seen := map[netip.Addr]string{wgServer4: "server", wgServer6: "server"}
	for _, kind := range []string{"user", "chain"} {
		for _, n := range []int{1, 2, 255, 256, 999, wgMaxCode} {
			for _, slot := range []int{0, 1, 2, 63, 64, MaxWGSlot} {
				code := fmt.Sprintf("%s_%06d", kind, n)
				v4, v6, err := wgAddresses(code, slot)
				if err != nil {
					t.Fatal(err)
				}
				if !wgNet4.Contains(v4) || !wgNet6.Contains(v6) {
					t.Fatalf("%s/%d 的地址 %s %s 不在隧道网段里", code, slot, v4, v6)
				}
				for _, a := range []netip.Addr{v4, v6} {
					if prev, dup := seen[a]; dup {
						t.Fatalf("%s 槽位 %d 与 %s 的地址 %s 相同", code, slot, prev, a)
					}
					seen[a] = fmt.Sprintf("%s/%d", code, slot)
				}
			}
		}
	}
	for _, bad := range []struct {
		code string
		slot int
	}{{"user_016384", 0}, {"user_000000", 0}, {"shared_000001", 0}, {"user_000001", MaxWGSlot + 1}, {"user_000001", -1}} {
		if _, _, err := wgAddresses(bad.code, bad.slot); err == nil {
			t.Errorf("%s 槽位 %d 应当报错", bad.code, bad.slot)
		}
	}
}

func TestWireGuardChainAndMultiEgress(t *testing.T) {
	p := wgParams()
	wg := p.Inbounds[0]
	wg.MultiEgress = true
	wg.Egresses = []EgressParams{
		{ID: 3, Seed: "seed-direct", Direct: true, WGSlot: 1},
		socksEgress(4, 8, 10801),
		{ID: 6, Seed: "seed-wg", Chain: externalWG(testClientKey(1)), ShareKey: "ext-7", WGSlot: 3},
	}
	wg.Egresses[1].WGSlot = 2
	// 同一台机器上另一个固定出口的 VLESS 入口也用那个外部 WireGuard。
	vless := v3Params().Inbounds[0]
	vless.ID, vless.Tag, vless.Chain = 9, "in-9", externalWG(testClientKey(1))
	p.Inbounds = []InboundParams{wg, vless}
	cfg, err := Render(p)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Endpoints) != 2 {
		t.Fatalf("外部 WireGuard 在一台机器上只能有一个端点,实际 %d 个端点", len(cfg.Endpoints))
	}
	// (2 用户 + 拨测) × 3 出口。
	if n := len(cfg.Endpoints[0].Peers); n != 9 {
		t.Fatalf("多出口入口应当有 9 个 peer,实际 %d", n)
	}
	rt := wgRoutingOf(cfg, cfg.Endpoints[0])
	want := map[int64]string{3: "direct", 4: "egress-ext-8", 6: "egress-ext-7"}
	for i, name := range rt.users {
		_, in, eg, ok := billing.SplitEgressCounter(name)
		if !ok || in != 5 || rt.targets[i] != want[eg] {
			t.Errorf("%q 去了 %q,应当去 %q", name, rt.targets[i], want[eg])
		}
	}
	chain := chainOutboundOf(cfg, "in-9")
	if chain == nil || chain.Server != "198.51.100.9" || chain.ServerPort != 51820 {
		t.Errorf("固定出口应当指向共用的端点:%+v", chain)
	}

	// WireGuard 当链式落地:发起方拼出来的端点必须与落地上那个 peer 对得上。
	landing := wgParams().Inbounds[0]
	link := User{Code: "chain_000003", UUID: "22222222-3333-4444-8555-666666666666", Link: true}
	landing.Users = append(landing.Users, link)
	lcfg, err := Render(NodeParams{APIPort: 28080, MemLimitMB: 256, Inbounds: []InboundParams{landing}})
	if err != nil {
		t.Fatal(err)
	}
	pubOnly := landing
	pubOnly.WGPrivateKey, pubOnly.Users = "", nil
	pubOnly.WGPublicKey, _ = WGPublicKey(testWGServerKey)
	c, err := SelfClient(pubOnly, "", link, "203.0.113.5", 51820)
	if err != nil {
		t.Fatal(err)
	}
	out, err := ClientOutbound(c, "chain-out-in-1")
	if err != nil {
		t.Fatal(err)
	}
	pub, _ := WGPublicKey(out.WG.PrivateKey)
	found := false
	for _, peer := range lcfg.Endpoints[0].Peers {
		if peer.PublicKey == pub {
			found = peer.PreSharedKey == out.WG.Peers[0].PreSharedKey && strings.Join(peer.AllowedIPs, ",") == strings.Join(out.WG.Address, ",")
		}
	}
	if !found {
		t.Error("发起方的密钥、预共享密钥或隧道地址与落地上的 peer 对不上")
	}
}

func TestWireGuardUnmeteredIsRoutedButNotCounted(t *testing.T) {
	p := wgParams()
	p.Inbounds[0].Unmetered = true
	cfg, err := Render(p)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(cfg.Experimental.V2RayAPI.Stats.Outbounds); n != 0 {
		t.Errorf("不计流量的入口不该有计数器,白名单里有 %d 项", n)
	}
	if rt := wgRoutingOf(cfg, cfg.Endpoints[0]); len(rt.users) != 3 || rt.targets[0] != OutboundTag {
		t.Errorf("不计流量不等于不分流:%+v", rt)
	}
}

// 两条出站用同一把密钥会在对端互相顶掉,而 check 与启动都不报错 —— 只能在这里拦。
func TestWireGuardDuplicateKeyRejected(t *testing.T) {
	p := v3Params()
	a := externalWG(testClientKey(1))
	b := externalWG(testClientKey(1))
	b.ShareKey = "ext-8"
	p.Inbounds[0].ID, p.Inbounds[0].Tag, p.Inbounds[0].Chain = 1, "in-1", a
	second := v3Params().Inbounds[0]
	second.ID, second.Tag, second.ListenPort, second.Chain = 2, "in-2", 8443, b
	p.Inbounds = append(p.Inbounds, second)
	if _, err := Render(p); err == nil || !strings.Contains(err.Error(), "同一把 WireGuard 私钥") {
		t.Errorf("应当拒绝两条出站用同一把密钥:%v", err)
	}
}

// 断言必须真的抓得住每一种破坏 —— 它错了的时候 sing-box 一个字都不会说。
func TestAssertWGRoutedCatchesBreakage(t *testing.T) {
	breakages := map[string]func(*Config){
		"少一条规则":  func(c *Config) { c.Route.Rules = append(c.Route.Rules[:1], c.Route.Rules[2:]...) },
		"没有兜底拒绝": func(c *Config) { c.Route.Rules = c.Route.Rules[:len(c.Route.Rules)-1] },
		"没拦本机回环": func(c *Config) { c.Route.Rules = c.Route.Rules[1:] },
		"统计白名单缺一个": func(c *Config) {
			c.Experimental.V2RayAPI.Stats.Outbounds = c.Experimental.V2RayAPI.Stats.Outbounds[1:]
		},
		"两个人共用一个出站":     func(c *Config) { c.Route.Rules[2].Outbound = c.Route.Rules[1].Outbound },
		"规则直接指向 direct": func(c *Config) { c.Route.Rules[1].Outbound = OutboundTag },
		"规则里有别人的地址":     func(c *Config) { c.Route.Rules[1].SourceIPCIDR = []string{"10.64.9.9/32"} },
		"逐 peer 出站指向不存在的出口": func(c *Config) {
			c.Outbounds[1] = Outbound{Type: "selector", Tag: c.Outbounds[1].Tag, Outbounds: []string{"gone"}}
		},
	}
	for name, breakIt := range breakages {
		cfg, err := Render(wgParams())
		if err != nil {
			t.Fatal(err)
		}
		breakIt(&cfg)
		if err := AssertChainRouted(cfg); err == nil {
			t.Errorf("%s:没有被拦住", name)
		}
	}
}

// 只拿 WireGuard 当出口的机器也要有 Go 运行时的内存上限:压测里 64 / 128 MiB 的机器不写它,
// 十几条下行流就把整个 sing-box 停住。它没有内存门槛,所以最小的那一档只有它会用到。
func TestWireGuardOutboundOnlyGetsMemoryLimit(t *testing.T) {
	for mb, want := range map[int]string{0: "84MB", 64: "60MB", 127: "60MB", 128: "84MB", 255: "84MB", 256: "168MB", 512: "336MB", 1024: "672MB", 2048: ""} {
		p := v3Params()
		p.MemLimitMB = mb
		p.Inbounds[0].Chain = externalWG(testClientKey(1))
		cfg, err := Render(p)
		if err != nil {
			t.Fatalf("%d MiB:%v", mb, err)
		}
		if got := memoryLimitOf(cfg); got != want {
			t.Errorf("%d MiB 的内存上限是 %q,应当是 %q", mb, got, want)
		}
		if len(cfg.Endpoints) != 1 || cfg.Endpoints[0].Workers != WGTuneFor(mb).Workers {
			t.Errorf("%d MiB 的出站端点不对:%+v", mb, cfg.Endpoints)
		}
	}
}

func TestWireGuardMemoryGateInRenderer(t *testing.T) {
	p := wgParams()
	p.MemLimitMB = 127
	if _, err := Render(p); err == nil || !strings.Contains(err.Error(), "127 MiB") {
		t.Errorf("低于门槛必须拒绝渲染:%v", err)
	}
	for _, mb := range []int{128, 0} {
		p.MemLimitMB = mb
		if _, err := Render(p); err != nil {
			t.Errorf("%d MiB 应当能渲染:%v", mb, err)
		}
	}
}

func TestEveryWireGuardChangeShowsUpInDiff(t *testing.T) {
	base, err := RenderJSON(wgParams())
	if err != nil {
		t.Fatal(err)
	}
	mutations := map[string]func(*NodeParams){
		"换服务端密钥": func(p *NodeParams) { p.Inbounds[0].WGPrivateKey = testClientKey(9) },
		"改 MTU":  func(p *NodeParams) { p.Inbounds[0].WGMTU = 0 },
		"关预共享密钥": func(p *NodeParams) { p.Inbounds[0].WGPSK = false },
		"改端口":    func(p *NodeParams) { p.Inbounds[0].ListenPort = 51821 },
		"加一个用户": func(p *NodeParams) {
			p.Inbounds[0].Users = append(p.Inbounds[0].Users, User{Code: "user_000003", UUID: "33333333-3333-4333-8333-333333333333"})
		},
		"移除一个用户": func(p *NodeParams) { p.Inbounds[0].Users = p.Inbounds[0].Users[:1] },
		"重置凭据":   func(p *NodeParams) { p.Inbounds[0].Users[0].UUID = "33333333-3333-4333-8333-333333333333" },
		"不计流量":   func(p *NodeParams) { p.Inbounds[0].Unmetered = true },
		"内存换了档":  func(p *NodeParams) { p.MemTotalMB, p.MemLimitMB = 110, 128 },
		"改成链式":   func(p *NodeParams) { p.Inbounds[0].Chain = externalWG(testClientKey(1)) },
		"改成多出口": func(p *NodeParams) {
			p.Inbounds[0].MultiEgress = true
			p.Inbounds[0].Egresses = []EgressParams{{ID: 3, Seed: "s", Direct: true, WGSlot: 1}}
		},
		"换成 VLESS": func(p *NodeParams) { in := v3Params().Inbounds[0]; in.ID, in.Tag = 5, "in-5"; p.Inbounds[0] = in },
	}
	for name, mutate := range mutations {
		p := wgParams()
		mutate(&p)
		m, err := RenderJSON(p)
		if err != nil {
			t.Fatalf("%s:%v", name, err)
		}
		if m.SHA256 == base.SHA256 {
			t.Fatalf("%s 没有改变配置 —— 用例写错了", name)
		}
		d := Compare(base.Config, m.Config)
		if !d.Changed {
			t.Errorf("%s:配置哈希变了,比对却说「%s」", name, d.Summary)
		}
		if strings.Contains(d.Summary, WGProbeCode) {
			t.Errorf("%s:拨测 peer 不该出现在比对里:%s", name, d.Summary)
		}
		if strings.Contains(string(m.JSON), "\"private_key\"") && strings.Contains(d.Summary, p.Inbounds[0].WGPrivateKey) && p.Inbounds[0].WGPrivateKey != "" {
			t.Errorf("%s:比对里出现了私钥", name)
		}
	}
	// 重置一个人的凭据要报成「凭据更换」,不是一增一减。
	p := wgParams()
	p.Inbounds[0].Users[0].UUID = "33333333-3333-4333-8333-333333333333"
	m, _ := RenderJSON(p)
	if d := Compare(base.Config, m.Config); fmt.Sprint(d.Users.UUIDReset) != "[user_000001]" || len(d.Users.Added)+len(d.Users.Removed) != 0 {
		t.Errorf("重置凭据的比对不对:%+v", d.Users)
	}
	// 从节点读回来的那份(JSON 往返)与期望的同一份比,必须是「无变化」。
	parsed, err := Parse(base.JSON)
	if err != nil {
		t.Fatal(err)
	}
	if d := Compare(parsed, base.Config); d.Changed {
		t.Errorf("同一份配置往返之后比对出差异:%s", d.Summary)
	}
}

func TestWireGuardProbeUser(t *testing.T) {
	u, err := WGProbeUser(testWGServerKey)
	if err != nil || u.Code != WGProbeCode || ValidateUUID(u.UUID) != nil {
		t.Fatalf("拨测用户不对:%+v %v", u, err)
	}
	if again, _ := WGProbeUser(testWGServerKey); again != u {
		t.Error("拨测凭据必须是确定的:部署时面板与节点各算一遍")
	}
	if other, _ := WGProbeUser(testClientKey(3)); other.UUID == u.UUID {
		t.Error("不同入口的拨测凭据必须不同")
	}
	if _, err := WGProbeUser("abc"); err == nil {
		t.Error("私钥不合法时要报错")
	}
}
