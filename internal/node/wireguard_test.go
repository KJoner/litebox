package node

import (
	"errors"
	"strings"
	"testing"

	"github.com/litebox/litebox/internal/applyintent"
	"github.com/litebox/litebox/internal/externalproxy"
	"github.com/litebox/litebox/internal/nodemem"
	"github.com/litebox/litebox/internal/relay"
	"github.com/litebox/litebox/internal/singbox"
)

const wgTagsInstalled = "with_utls,with_v2ray_api,with_wireguard,with_gvisor"

func intp(v int) *int       { return &v }
func strp(v string) *string { return &v }

func newWGInbound(t *testing.T, store *Store, nodeID int64, port int) *Inbound {
	t.Helper()
	in, err := store.CreateInbound(t.Context(), nodeID, InboundParams{
		DisplayName: "WG 入口", Protocol: string(singbox.ProtocolWireGuard), ListenPort: port})
	if err != nil {
		t.Fatalf("新建 WireGuard 入口: %v", err)
	}
	return in
}

// setWGNode 把一个节点标成「装着认得 WireGuard 的 sing-box、有效内存是 mb」。
func setWGNode(t *testing.T, store *Store, nodeID int64, tags string, mb int) {
	t.Helper()
	if err := store.SaveProbe(t.Context(), nodeID, "amd64", "v1.14.10-litebox", tags, mb, true); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SaveMemLimit(t.Context(), nodeID, nodemem.Limit{MB: mb, Source: nodemem.SourceCgroup}); err != nil {
		t.Fatal(err)
	}
}

// 新建时面板生成服务端密钥对、预共享密钥默认开;编辑时没传的保持原值;换密钥与撤权同一条路(意图同一个事务)。
func TestWireGuardInboundLifecycle(t *testing.T) {
	store, db := newTestStore(t)
	n := mustCreateNode(t, store)
	in := newWGInbound(t, store, n.ID, 51820)
	pub, err := singbox.WGPublicKey(in.WGPrivateKey)
	if err != nil || pub != in.WGPublicKey || !in.WGPSK || in.WGMTU != 0 || in.TCPFastOpen || in.RealityDest != "" {
		t.Fatalf("新建的 WireGuard 入口 = %+v(公钥 %q / %v)", in, pub, err)
	}

	p := inboundParamsOf(in)
	p.WGMTU, p.WGDNS, p.TCPFastOpen = intp(1380), strp("1.1.1.1,2606:4700:4700::1111"), true
	got, eff, err := store.UpdateInbound(t.Context(), in.ID, p)
	if err != nil {
		t.Fatal(err)
	}
	if got.WGMTU != 1380 || got.WGDNS != "1.1.1.1, 2606:4700:4700::1111" || got.TCPFastOpen || !eff.NeedsDeploy ||
		got.WGPrivateKey != in.WGPrivateKey {
		t.Fatalf("编辑之后 = %+v,effect %+v", got, eff)
	}
	// DNS 只进客户端配置,单独改它不要求下发。
	p = inboundParamsOf(got)
	p.WGDNS = strp("9.9.9.9")
	if got, eff, err = store.UpdateInbound(t.Context(), in.ID, p); err != nil || eff.NeedsDeploy || got.WGMTU != 1380 {
		t.Fatalf("只改 DNS:%+v / %+v / %v", got, eff, err)
	}
	for name, bad := range map[string]InboundParams{
		"DNS 填了域名": {WGDNS: strp("dns.example.com")},
		"MTU 太大":   {WGMTU: intp(1500)},
		"MTU 太小":   {WGMTU: intp(576)},
	} {
		p := inboundParamsOf(got)
		p.WGDNS, p.WGMTU = bad.WGDNS, bad.WGMTU
		if _, _, err := store.UpdateInbound(t.Context(), in.ID, p); err == nil {
			t.Errorf("%s 应当被拒", name)
		}
	}

	if _, err := db.Exec(`DELETE FROM apply_queue`); err != nil {
		t.Fatal(err)
	}
	rotated, err := store.RotateWGKey(t.Context(), in.ID)
	if err != nil || rotated.WGPublicKey == in.WGPublicKey || rotated.WGPrivateKey == in.WGPrivateKey {
		t.Fatalf("换密钥之后 = %+v / %v", rotated, err)
	}
	if !queuedKind(t, db, n.ID, applyintent.SingBox) {
		t.Error("换服务端密钥没有记下发意图:旧配置会一直连得上")
	}
	if _, err := store.RotateWGKey(t.Context(), only(t, n).ID); !errors.Is(err, ErrNotWireGuardInbound) {
		t.Errorf("给 VLESS 入口换 WireGuard 密钥应当被拒:%v", err)
	}
}

// 内存门槛:低于 128 MiB 的机器建不了 WireGuard 入口,别的协议照建;没探测过时放行(下发之前会现读)。
func TestWireGuardMemoryGateOnSave(t *testing.T) {
	store, _ := newTestStore(t)
	n := mustCreateNode(t, store)
	setWGNode(t, store, n.ID, wgTagsInstalled, 127)
	_, err := store.CreateInbound(t.Context(), n.ID, InboundParams{
		DisplayName: "WG", Protocol: "WIREGUARD", ListenPort: 51820})
	if !errors.Is(err, ErrWireGuardMemory) || !strings.Contains(err.Error(), "127 MiB") || !strings.Contains(err.Error(), "128 MiB") {
		t.Fatalf("127 MiB 的机器上建 WireGuard 入口应当被拒并写明数值:%v", err)
	}
	if _, err := store.CreateInbound(t.Context(), n.ID, InboundParams{
		DisplayName: "SS", Protocol: "SHADOWSOCKS", ListenPort: 28443}); err != nil {
		t.Fatalf("别的协议不该受影响:%v", err)
	}
	setWGNode(t, store, n.ID, wgTagsInstalled, 128)
	in := newWGInbound(t, store, n.ID, 51820)

	// 机器降配之后:改名、停用、改协议都改得动;重新启用才拦。
	setWGNode(t, store, n.ID, wgTagsInstalled, 64)
	in = mustInbound(t, store, in.ID)
	if in.BlockedReason == "" {
		t.Fatal("降配之后入口应当带着不能运行的原因")
	}
	p := inboundParamsOf(in)
	p.DisplayName, p.Enabled = "改名", boolp(false)
	if in, _, err = store.UpdateInbound(t.Context(), in.ID, p); err != nil {
		t.Fatalf("停用一个内存不够的 WireGuard 入口应当允许:%v", err)
	}
	p = inboundParamsOf(in)
	p.Enabled = boolp(true)
	if _, _, err := store.UpdateInbound(t.Context(), in.ID, p); !errors.Is(err, ErrWireGuardMemory) {
		t.Fatalf("内存不够时重新启用应当被拒:%v", err)
	}
	p.Protocol, p.Enabled = "SHADOWSOCKS", boolp(true)
	if _, _, err := store.UpdateInbound(t.Context(), in.ID, p); err != nil {
		t.Fatalf("改成别的协议应当允许:%v", err)
	}
}

// 构建标签:装着没编 WireGuard 的 sing-box 的机器建不了,报错指到「重新安装」。
func TestWireGuardNeedsBuildTags(t *testing.T) {
	store, _ := newTestStore(t)
	n := mustCreateNode(t, store)
	setWGNode(t, store, n.ID, "with_utls,with_v2ray_api", 512)
	_, err := store.CreateInbound(t.Context(), n.ID, InboundParams{DisplayName: "WG", Protocol: "WIREGUARD", ListenPort: 51820})
	if !errors.Is(err, ErrSingBoxTooOld) || !strings.Contains(err.Error(), "with_wireguard") || !strings.Contains(err.Error(), "重新安装") {
		t.Fatalf("没编 WireGuard 的二进制应当被拒:%v", err)
	}
}

// 降配的机器:只摘掉 WireGuard 入口,别的照常渲染;下发之后它退出「已生效」;跨过门槛时两个方向都记下发意图。
func TestWireGuardBlockedInboundIsSkippedNotFatal(t *testing.T) {
	svc, _, landing := chainPair(t)
	ctx := t.Context()
	setWGNode(t, svc.store, landing.ID, wgTagsInstalled, 256)
	wg := newWGInbound(t, svc.store, landing.ID, 51820)
	markDeployedWithCurrent(t, svc, landing.ID)
	if got := mustInbound(t, svc.store, wg.ID); got.DeployedProtocol != singbox.ProtocolWireGuard || got.DeployedWGPublicKey != wg.WGPublicKey {
		t.Fatalf("部署之后 deployed_wg_* 没写:%+v", got)
	}
	before, err := svc.desiredConfig(ctx, landing.ID)
	if err != nil || len(before.Config.Endpoints) != 1 || len(before.Config.Inbounds) != 1 {
		t.Fatalf("应有 1 个端点 + 1 个入站:%v / %v", before.Config.Endpoints, err)
	}

	trig := &recordingNodeTrigger{}
	svc.trigger = trig
	if _, err := svc.store.db.Exec(`DELETE FROM apply_queue`); err != nil {
		t.Fatal(err)
	}
	crossed, err := svc.saveMemLimit(ctx, landing.ID, nodemem.Limit{MB: 64, Source: nodemem.SourceCgroup})
	if err != nil || !crossed || len(trig.dirty) != 1 || !queuedKind(t, svc.store.db, landing.ID, applyintent.SingBox) {
		t.Fatalf("降到 64 MiB 应当触发重新下发:crossed %v dirty %v err %v", crossed, trig.dirty, err)
	}
	if crossed, _ = svc.saveMemLimit(ctx, landing.ID, nodemem.Limit{MB: 64, Source: nodemem.SourceCgroup}); crossed {
		t.Error("没有跨过门槛时不该再触发")
	}
	if crossed, _ = svc.saveMemLimit(ctx, landing.ID, nodemem.Limit{}); crossed || reload(t, svc, landing.ID).MemLimitMB != 64 {
		t.Error("读不出内存上限时不该动已有的值")
	}

	after, err := svc.desiredConfig(ctx, landing.ID)
	if err != nil {
		t.Fatalf("内存不够不该让整份配置渲染失败:%v", err)
	}
	if len(after.Config.Endpoints) != 0 || len(after.Config.Inbounds) != 1 || after.Config.Experimental.Debug != nil {
		t.Fatalf("应当只剩别的入口:%+v", after.Config)
	}
	if state, needs := svc.ConfigStatus(ctx, reload(t, svc, landing.ID)); !needs {
		t.Errorf("降配之后应当待部署,得到 %s", state)
	}
	markDeployedWithCurrent(t, svc, landing.ID)
	if got := mustInbound(t, svc.store, wg.ID); got.DeployedProtocol != "" || got.DeployedWGPublicKey != "" {
		t.Errorf("下发之后 WireGuard 入口应当退出已生效状态:%q", got.DeployedProtocol)
	}

	// 升配:重新下发、重新上线。
	if crossed, err = svc.saveMemLimit(ctx, landing.ID, nodemem.Limit{MB: 512, Source: nodemem.SourceMemInfo}); err != nil || !crossed {
		t.Errorf("升回门槛以上也要重新下发:%v %v", crossed, err)
	}
}

func wgClientEndpointOf(t *testing.T, svc *Service, nodeID int64) singbox.Endpoint {
	t.Helper()
	cfg, err := svc.desiredConfig(t.Context(), nodeID)
	if err != nil {
		t.Fatalf("渲染发起方: %v", err)
	}
	for _, e := range cfg.Config.Endpoints {
		if !e.IsServer() {
			return e
		}
	}
	t.Fatalf("发起方没有 WireGuard 出站:%+v", cfg.Config.Endpoints)
	return singbox.Endpoint{}
}

func wgServerOf(t *testing.T, svc *Service, nodeID int64) singbox.Endpoint {
	t.Helper()
	cfg, err := svc.desiredConfig(t.Context(), nodeID)
	if err != nil {
		t.Fatalf("渲染落地: %v", err)
	}
	for _, e := range cfg.Config.Endpoints {
		if e.IsServer() {
			return e
		}
	}
	t.Fatal("落地没有 WireGuard 入口")
	return singbox.Endpoint{}
}

func peerKeyOf(t *testing.T, private string) string {
	t.Helper()
	pub, err := singbox.WGPublicKey(private)
	if err != nil {
		t.Fatal(err)
	}
	return pub
}

func hasPeer(e singbox.Endpoint, pub string) bool {
	for _, p := range e.Peers {
		if p.PublicKey == pub {
			return true
		}
	}
	return false
}

// WireGuard 当链式落地:发起方的端点用落地此刻生效的公钥,落地的 peer 列表里有这条链路;
// 落地是多出口入口时按选定的出口派生。
func TestWireGuardLandsChain(t *testing.T) {
	svc, host, landing := chainPair(t)
	ctx := t.Context()
	setWGNode(t, svc.store, landing.ID, wgTagsInstalled, 256)
	wg := newWGInbound(t, svc.store, landing.ID, 51820)
	markDeployedWithCurrent(t, svc, landing.ID)
	hin := only(t, host)

	// 发起方的二进制没编 WireGuard:保存时就拦,不等到下发。
	setWGNode(t, svc.store, host.ID, "with_utls,with_v2ray_api", 64)
	if err := svc.store.SetChain(ctx, hin.ID, ChainTargetInbound, wg.ID); !errors.Is(err, ErrSingBoxTooOld) {
		t.Fatalf("发起方的 sing-box 不会说 WireGuard,应当被拒:%v", err)
	}
	// 64 MiB 的发起方拿 WireGuard 当出口:不受内存门槛限制。
	setWGNode(t, svc.store, host.ID, wgTagsInstalled, 64)
	if err := svc.store.SetChain(ctx, hin.ID, ChainTargetInbound, wg.ID); err != nil {
		t.Fatalf("WireGuard 落地应当可以链:%v", err)
	}
	ep := wgClientEndpointOf(t, svc, host.ID)
	if ep.Peers[0].PublicKey != wg.WGPublicKey || ep.Peers[0].Address != "192.0.2.20" || ep.Peers[0].Port != 51820 || ep.Peers[0].PreSharedKey == "" {
		t.Fatalf("发起方的端点 = %+v", ep)
	}
	if !hasPeer(wgServerOf(t, svc, landing.ID), peerKeyOf(t, ep.PrivateKey)) {
		t.Fatal("落地的 peer 列表里没有这条链路:发起方下发之后握手永远不完成")
	}

	// 多出口落地:先解除再切换,凭据按出口派生。
	if err := svc.store.ClearChain(ctx, hin.ID); err != nil {
		t.Fatal(err)
	}
	ext := socksProxy(t, svc, "home-1", 10801)
	if _, err := svc.store.ApplyEgresses(ctx, wg.ID, singbox.EgressMulti, []EgressInput{
		{Kind: EgressDirect}, {Kind: EgressExternal, TargetExternalID: ext, SortOrder: 1}}); err != nil {
		t.Fatalf("WireGuard 入口应当能开多出口:%v", err)
	}
	egs, err := svc.store.Egresses(ctx, wg.ID)
	if err != nil || len(egs) != 2 || egs[0].WGSlot != 1 || egs[1].WGSlot != 2 {
		t.Fatalf("出口槽位 = %+v / %v", egs, err)
	}
	if err := svc.store.SetChainTarget(ctx, hin.ID, NextHop{Kind: ChainTargetInbound, ID: wg.ID, EgressID: egs[1].ID}); err != nil {
		t.Fatal(err)
	}
	multi := wgClientEndpointOf(t, svc, host.ID)
	if multi.PrivateKey == ep.PrivateKey || multi.Address[0] == ep.Address[0] {
		t.Fatal("链到多出口落地时应当用按出口派生的密钥与地址")
	}
	if !hasPeer(wgServerOf(t, svc, landing.ID), peerKeyOf(t, multi.PrivateKey)) {
		t.Fatal("多出口落地上没有这条链路的 peer")
	}
}

// 出口槽位:改名、排序、重新保存都不变(变了等于换掉所有人手上的隧道地址);删掉的槽位可以给新出口用。
func TestWireGuardEgressSlotsAreStable(t *testing.T) {
	svc, _, landing := chainPair(t)
	ctx := t.Context()
	wg := newWGInbound(t, svc.store, landing.ID, 51820)
	a, b := socksProxy(t, svc, "home-1", 10801), socksProxy(t, svc, "home-2", 10802)
	apply := func(list ...EgressInput) []*Egress {
		t.Helper()
		if _, err := svc.store.ApplyEgresses(ctx, wg.ID, singbox.EgressMulti, list); err != nil {
			t.Fatal(err)
		}
		egs, err := svc.store.Egresses(ctx, wg.ID)
		if err != nil {
			t.Fatal(err)
		}
		return egs
	}
	slots := func(egs []*Egress) map[int64]int {
		out := map[int64]int{}
		for _, e := range egs {
			out[e.ID] = e.WGSlot
		}
		return out
	}
	first := apply(EgressInput{Kind: EgressDirect}, EgressInput{Kind: EgressExternal, TargetExternalID: a, SortOrder: 1})
	want := slots(first)
	reordered := apply(
		EgressInput{ID: first[0].ID, Kind: EgressDirect, SortOrder: 9, DisplayName: "本机"},
		EgressInput{ID: first[1].ID, Kind: EgressExternal, TargetExternalID: b, SortOrder: 1})
	for id, slot := range slots(reordered) {
		if want[id] != slot {
			t.Errorf("出口 %d 的槽位 %d → %d:改名、排序、换目标都不该动它", id, want[id], slot)
		}
	}
	third := apply(EgressInput{ID: first[1].ID, Kind: EgressExternal, TargetExternalID: b},
		EgressInput{Kind: EgressExternal, TargetExternalID: a, SortOrder: 2})
	got := slots(third)
	if len(got) != 2 || got[first[1].ID] != 2 {
		t.Fatalf("删掉直连之后的槽位 = %v", got)
	}
	for id, slot := range got {
		if id != first[1].ID && slot != 1 {
			t.Errorf("新出口应当用最小的空闲槽位 1,得到 %d", slot)
		}
	}
}

// 只走 UDP:nginx 转发指不过来(两个方向都拦),realm 可以,拨测用落地自带的 peer 而不借用户的密钥。
func TestWireGuardBehindRelay(t *testing.T) {
	svc, host, landing := chainPair(t)
	ctx := t.Context()
	rs := relay.NewStore(svc.store.db)
	wg := newWGInbound(t, svc.store, landing.ID, 51820)
	setWGNode(t, svc.store, landing.ID, wgTagsInstalled, 256)
	setWGNode(t, svc.store, host.ID, wgTagsInstalled, 256)
	markDeployedWithCurrent(t, svc, landing.ID)

	cp := defaultCreateParams()
	cp.Name, cp.DisplayName, cp.Host, cp.Role = "relay-u", "转发机", "203.0.113.40", string(RoleRelay)
	rn, err := svc.store.Create(ctx, cp)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rs.Create(ctx, relay.CreateParams{NodeID: rn.ID, DisplayName: "经 nginx", ListenPort: 30443,
		TargetKind: "INBOUND", TargetInboundID: wg.ID}); err == nil || !strings.Contains(err.Error(), "realm") {
		t.Fatalf("nginx 转发到 WireGuard 入口应当被拒并指到 realm:%v", err)
	}
	r, err := rs.Create(ctx, relay.CreateParams{NodeID: rn.ID, DisplayName: "经 realm", ListenPort: 30444,
		Engine: string(relay.EngineRealm), TargetKind: "INBOUND", TargetInboundID: wg.ID})
	if err != nil {
		t.Fatalf("realm 转发到 WireGuard 入口应当可以:%v", err)
	}
	h, p, probe, err := svc.relayTarget(ctx, r)
	if err != nil || h != "192.0.2.20" || p != 51820 || probe.SkipReason != "" || probe.Outbound["type"] != "wireguard" {
		t.Fatalf("realm 的落地 = %s:%d,拨测 %v / %q / %v", h, p, probe.Outbound, probe.SkipReason, err)
	}
	u, err := singbox.WGProbeUser(wg.WGPrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	peer, err := singbox.WGPeerFor(u, wg.ID, true)
	if err != nil || probe.Outbound["private_key"] != peer.PrivateKey {
		t.Fatal("转发拨测应当用落地自带的拨测 peer")
	}

	old := &Node{SingBoxVersion: "v1.14.10-litebox", BuildTags: "with_utls,with_v2ray_api"}
	if got := probeOnHost(old, probe); got.Outbound != nil || !strings.Contains(got.SkipReason, "重新安装") {
		t.Errorf("中转机的 sing-box 没编 WireGuard 时应当跳过拨测:%+v", got)
	}

	// 经 realm 链过去:拨的是转发的地址,密钥是自己那条链路的。
	if err := svc.store.SetChain(ctx, only(t, host).ID, ChainTargetRelay, r.ID); err != nil {
		t.Fatalf("经 realm 链到 WireGuard 落地应当可以:%v", err)
	}
	if ep := wgClientEndpointOf(t, svc, host.ID); ep.Peers[0].Address != "203.0.113.40" || ep.Peers[0].Port != 30444 {
		t.Fatalf("发起方拨的是 %+v", ep.Peers[0])
	}

	// 反方向:被 nginx 指着的 VLESS 入口改不成 WireGuard。
	vless := only(t, &Node{Inbounds: reload(t, svc, landing.ID).Inbounds[:1]})
	if _, err := rs.Create(ctx, relay.CreateParams{NodeID: rn.ID, DisplayName: "经 nginx", ListenPort: 30445,
		TargetKind: "INBOUND", TargetInboundID: vless.ID}); err != nil {
		t.Fatal(err)
	}
	up := inboundParamsOf(vless)
	up.Protocol = "WIREGUARD"
	if _, _, err := svc.store.UpdateInbound(ctx, vless.ID, up); err == nil || !strings.Contains(err.Error(), "经 nginx") {
		t.Fatalf("被 nginx 转发指着的入口改成 WireGuard 应当被拒:%v", err)
	}
}

const wgConf = `[Interface]
PrivateKey = %KEY%
Address = 10.2.0.2/32, 2001:db8:2::2
DNS = 10.2.0.1

[Peer]
PublicKey = %PUB%
PresharedKey = %PSK%
AllowedIPs = 0.0.0.0/0, ::/0
Endpoint = vpn.example.net:51820
PersistentKeepalive = 25
`

func externalWGProxy(t *testing.T, svc *Service, name string) int64 {
	t.Helper()
	keys := make([]string, 2)
	for i := range keys {
		var err error
		if keys[i], err = singbox.GenerateWGPrivateKey(); err != nil {
			t.Fatal(err)
		}
	}
	conf := strings.NewReplacer("%KEY%", keys[0], "%PUB%", peerKeyOf(t, keys[1]), "%PSK%", keys[1]).Replace(wgConf)
	parsed, err := externalproxy.ParseWireGuardConf(conf)
	if err != nil {
		t.Fatal(err)
	}
	p, err := externalproxy.NewStore(svc.store.db, svc.store.cipher).Create(t.Context(), externalproxy.CreateParams{
		Name: name, Protocol: parsed.Protocol, Server: parsed.Server, Port: parsed.Port, Params: parsed.Params})
	if err != nil {
		t.Fatal(err)
	}
	return p.ID
}

// 外部 WireGuard 当出口:两个入口用同一条时只建一个端点 —— 两个端点拿同一把密钥会互相顶掉。
func TestExternalWireGuardSharedByTwoInbounds(t *testing.T) {
	svc, host, _ := chainPair(t)
	ctx := t.Context()
	setWGNode(t, svc.store, host.ID, wgTagsInstalled, 64)
	ext := externalWGProxy(t, svc, "vpn-1")
	first := only(t, host)
	second, err := svc.store.CreateInbound(ctx, host.ID, InboundParams{
		DisplayName: "SS", Protocol: "SHADOWSOCKS", ListenPort: 28443})
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []int64{first.ID, second.ID} {
		if err := svc.store.SetChain(ctx, id, ChainTargetExternal, ext); err != nil {
			t.Fatalf("外部 WireGuard 应当能当出口:%v", err)
		}
	}
	cfg, err := svc.desiredConfig(ctx, host.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Config.Endpoints) != 1 {
		t.Fatalf("两个入口共用一条外部 WireGuard,应当只有一个端点,得到 %d", len(cfg.Config.Endpoints))
	}
	if cfg.Config.Experimental.Debug != nil {
		t.Log("只有出站的机器也写了内存上限")
	}

	// 二进制没编 WireGuard 的机器:选的时候就拦。
	setWGNode(t, svc.store, host.ID, "with_utls,with_v2ray_api", 64)
	if err := svc.store.ClearChain(ctx, first.ID); err != nil {
		t.Fatal(err)
	}
	if err := svc.store.SetChain(ctx, first.ID, ChainTargetExternal, ext); !errors.Is(err, ErrSingBoxTooOld) {
		t.Fatalf("旧二进制拿外部 WireGuard 当出口应当被拒:%v", err)
	}
}
