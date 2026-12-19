package subscription

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"strings"
	"testing"

	"github.com/litebox/litebox/internal/singbox"
	"github.com/litebox/litebox/internal/user"
	"gopkg.in/yaml.v3"
)

// wgFixture 把一个入口改成已生效的 WireGuard 入口,返回服务端私钥。
func wgFixture(t *testing.T, env *subEnv, inbound int64, psk, ipv6 bool, dns string) string {
	t.Helper()
	priv, err := singbox.GenerateWGPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	pub, err := singbox.WGPublicKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	b := func(v bool) int {
		if v {
			return 1
		}
		return 0
	}
	if _, err := env.db.Exec(`UPDATE node_inbounds SET protocol = 'WIREGUARD', deployed_protocol = 'WIREGUARD',
		wg_public_key = 'not-deployed-yet', deployed_wg_public_key = ?, deployed_wg_psk = ?, deployed_wg_mtu = 0,
		wg_dns = ?, wg_ipv6 = ? WHERE id = ?`, pub, b(psk), dns, b(ipv6), inbound); err != nil {
		t.Fatal(err)
	}
	return priv
}

// confValues 把一份 .conf 拆成「段.键 → 值」。
func confValues(t *testing.T, text string) map[string]string {
	t.Helper()
	out, section := map[string]string{}, ""
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case line == "" || strings.HasPrefix(line, "#"):
		case strings.HasPrefix(line, "["):
			section = strings.Trim(line, "[]")
		default:
			k, v, ok := strings.Cut(line, " = ")
			if !ok {
				t.Fatalf("不认识的行 %q", line)
			}
			out[section+"."+k] = v
		}
	}
	return out
}

// serverPeers 渲染节点那一侧的 WireGuard 入口,返回 公钥 → peer。
func serverPeers(t *testing.T, in singbox.InboundParams) map[string]singbox.EndpointPeer {
	t.Helper()
	r, err := singbox.RenderJSON(singbox.NodeParams{APIPort: 48443, Inbounds: []singbox.InboundParams{in}})
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]singbox.EndpointPeer{}
	for _, p := range r.Config.Endpoints[0].Peers {
		out[p.PublicKey] = p
	}
	return out
}

// 用户拿到的那一份与节点上渲染的那一份必须对得上:公钥、隧道地址、预共享密钥三样缺一不可,
// 错任何一样都是「配置导入成功、握手永远不完成」。三种格式说的是同一条线路。
func TestWireGuardFormatsMatchNodeConfig(t *testing.T) {
	env := newSubEnv(t)
	nodeID := env.addNodeFull(t, nodeFixture{Name: "wg", DisplayName: "香港 WG", Status: "ONLINE",
		Deployed: true, SubEnabled: true, TierID: 1, Host: "192.0.2.10"})
	var inbound int64
	if err := env.db.QueryRow(`SELECT id FROM node_inbounds WHERE node_id = ?`, nodeID).Scan(&inbound); err != nil {
		t.Fatal(err)
	}
	priv := wgFixture(t, env, inbound, true, true, "9.9.9.9")
	u, err := env.store.Create(t.Context(), user.CreateParams{DisplayName: "用户", NodeIDs: []int64{nodeID}})
	if err != nil {
		t.Fatal(err)
	}
	peers := serverPeers(t, singbox.InboundParams{ID: inbound, Tag: "in", Protocol: singbox.ProtocolWireGuard, ListenPort: 24443,
		WGPrivateKey: priv, WGPSK: true, Users: []singbox.User{{Code: u.UserCode, UUID: u.UUID}}})
	serverPub, _ := singbox.WGPublicKey(priv)

	links, err := env.svc.WGConfLinks(t.Context(), u.ID, "https://panel.example.com")
	if err != nil || len(links) != 1 || links[0].Name != "香港 WG" {
		t.Fatalf("门户的下载列表 = %+v / %v", links, err)
	}
	key := links[0].URL[strings.LastIndex(links[0].URL, "/")+1:]
	if !regexp.MustCompile(`^[a-zA-Z0-9_=+.-]{1,15}\.conf$`).MatchString(links[0].Filename) {
		t.Errorf("文件名 %q 在手机客户端上导不进去(隧道名限 15 个 ASCII 字符)", links[0].Filename)
	}
	res, err := env.svc.BuildWGConf(t.Context(), u.SubToken, key)
	if err != nil {
		t.Fatal(err)
	}
	conf := confValues(t, string(res.Body))
	myPub, err := singbox.WGPublicKey(conf["Interface.PrivateKey"])
	if err != nil {
		t.Fatal(err)
	}
	peer, ok := peers[myPub]
	if !ok {
		t.Fatal("节点的 peer 列表里没有这把公钥")
	}
	if conf["Peer.PublicKey"] != serverPub || conf["Peer.PresharedKey"] != peer.PreSharedKey || peer.PreSharedKey == "" ||
		conf["Interface.Address"] != strings.Join(peer.AllowedIPs, ", ") || conf["Interface.DNS"] != "9.9.9.9" ||
		conf["Interface.MTU"] != "1408" || conf["Peer.Endpoint"] != "192.0.2.10:24443" ||
		conf["Peer.AllowedIPs"] != "0.0.0.0/0, ::/0" || conf["Peer.PersistentKeepalive"] != "25" {
		t.Fatalf(".conf 与节点配置对不上:\n%s\npeer = %+v", res.Body, peer)
	}

	// sing-box:在 endpoints 里,不在 outbounds 里;只进手动选择,不进自动测速。
	raw, err := env.svc.Build(t.Context(), u.SubToken, FormatSingBox)
	if err != nil {
		t.Fatal(err)
	}
	var sb struct {
		Endpoints []singbox.Endpoint `json:"endpoints"`
		Outbounds []selectorOutbound `json:"outbounds"`
	}
	if err := json.Unmarshal(raw.Body, &sb); err != nil {
		t.Fatal(err)
	}
	if len(sb.Endpoints) != 1 || sb.Endpoints[0].PrivateKey != conf["Interface.PrivateKey"] ||
		sb.Endpoints[0].Peers[0].Address != "192.0.2.10" || sb.Endpoints[0].Peers[0].Keepalive != 0 {
		t.Fatalf("sing-box 端点 = %+v", sb.Endpoints)
	}
	for _, o := range sb.Outbounds {
		if o.Type == "wireguard" || o.Type == "urltest" {
			t.Errorf("只有 WireGuard 的用户不该有 %s 出站:%+v", o.Type, o)
		}
		if o.Type == "selector" && (len(o.Outbounds) != 1 || o.Default != sb.Endpoints[0].Tag) {
			t.Errorf("节点选择 = %+v", o)
		}
	}

	// mihomo。
	raw, err = env.svc.Build(t.Context(), u.SubToken, FormatClash)
	if err != nil {
		t.Fatal(err)
	}
	var cl struct {
		Proxies []map[string]any `yaml:"proxies"`
		Groups  []struct {
			Type    string   `yaml:"type"`
			Proxies []string `yaml:"proxies"`
		} `yaml:"proxy-groups"`
	}
	if err := yaml.Unmarshal(raw.Body, &cl); err != nil {
		t.Fatal(err)
	}
	p := cl.Proxies[0]
	for k, want := range map[string]any{"type": "wireguard", "server": "192.0.2.10", "port": 24443, "mtu": 1408, "udp": true,
		"private-key": conf["Interface.PrivateKey"], "public-key": serverPub, "pre-shared-key": peer.PreSharedKey,
		"ip": strings.TrimSuffix(peer.AllowedIPs[0], "/32"), "ipv6": strings.TrimSuffix(peer.AllowedIPs[1], "/128"),
		"remote-dns-resolve": true} {
		if fmt.Sprint(p[k]) != fmt.Sprint(want) {
			t.Errorf("mihomo 的 %s = %v,期望 %v", k, p[k], want)
		}
	}
	if len(cl.Groups) != 1 || cl.Groups[0].Type != "select" {
		t.Errorf("只有 WireGuard 的用户不该有 url-test 分组:%+v", cl.Groups)
	}

	// 分享链接的那两种格式里没有它,也没有空行。
	if uris := env.uriEntries(t, u.SubToken); len(uris) != 0 {
		t.Errorf("WireGuard 没有分享链接,得到 %v", uris)
	}
	// 撤掉授权之后,旧链接立刻失效。
	if _, err := env.db.Exec(`UPDATE node_inbounds SET enabled = 0 WHERE id = ?`, inbound); err != nil {
		t.Fatal(err)
	}
	if _, err := env.svc.BuildWGConf(t.Context(), u.SubToken, key); !errors.Is(err, ErrWGConfNotFound) {
		t.Errorf("入口停用之后旧链接应当失效:%v", err)
	}
}

// 多出口:每个出口一份密钥与隧道地址,与节点那一侧按出口派生的对得上。
func TestWireGuardMultiEgressEntries(t *testing.T) {
	env := newMultiEnv(t)
	priv := wgFixture(t, env.subEnv, env.vless, false, false, "")
	// 槽位由节点那一侧分配;这里给一组乱序的,证明订阅读的是库里的槽位而不是出口的位置。
	in := singbox.InboundParams{ID: env.vless, Tag: "in", Protocol: singbox.ProtocolWireGuard, ListenPort: 24443,
		WGPrivateKey: priv, MultiEgress: true, Users: []singbox.User{{Code: env.user.UserCode, UUID: env.user.UUID}}}
	for i, id := range env.egresses[env.vless] {
		slot := 100 - i
		if _, err := env.db.Exec(`UPDATE inbound_egresses SET wg_slot = ? WHERE id = ?`, slot, id); err != nil {
			t.Fatal(err)
		}
		var seed string
		if err := env.db.QueryRow(`SELECT cred_seed FROM inbound_egresses WHERE id = ?`, id).Scan(&seed); err != nil {
			t.Fatal(err)
		}
		in.Egresses = append(in.Egresses, singbox.EgressParams{ID: id, Seed: seed, Direct: true, WGSlot: slot})
	}
	peers := serverPeers(t, in)
	entries, err := env.svc.buildEntries(t.Context(), env.user)
	if err != nil {
		t.Fatal(err)
	}
	keys := map[string]bool{}
	n := 0
	for _, e := range entries {
		if e.WG == nil {
			continue
		}
		n++
		conf := confValues(t, e.WG.Text)
		pub, err := singbox.WGPublicKey(conf["Interface.PrivateKey"])
		if err != nil {
			t.Fatal(err)
		}
		peer, ok := peers[pub]
		if !ok || !strings.HasPrefix(strings.Join(peer.AllowedIPs, ","), conf["Interface.Address"]) {
			t.Errorf("%s 的密钥或地址与节点对不上(%v / %s)", e.DisplayName, peer.AllowedIPs, conf["Interface.Address"])
		}
		if conf["Peer.PresharedKey"] != "" || conf["Interface.DNS"] != singbox.DefaultWGDNS || conf["Peer.AllowedIPs"] != "0.0.0.0/0" {
			t.Errorf("%s:没开预共享密钥 / 没填 DNS / 没开 IPv6 时的配置 = %v", e.DisplayName, conf)
		}
		if keys[e.WG.Key] {
			t.Errorf("线路标识 %s 重复", e.WG.Key)
		}
		keys[e.WG.Key] = true
	}
	if n != 13 {
		t.Errorf("WireGuard 条目 = %d,期望 13(每个出口一条)", n)
	}

	// 混着别的协议:WireGuard 只进手动选择,自动测速里一条都没有。
	body, err := SingBoxClientConfig(entries, 0)
	if err != nil {
		t.Fatal(err)
	}
	var sb struct {
		Endpoints []struct {
			Tag string `json:"tag"`
		} `json:"endpoints"`
		Outbounds []selectorOutbound `json:"outbounds"`
	}
	if err := json.Unmarshal(body, &sb); err != nil {
		t.Fatal(err)
	}
	if len(sb.Endpoints) != 13 {
		t.Fatalf("端点数 = %d", len(sb.Endpoints))
	}
	wg := map[string]bool{}
	for _, e := range sb.Endpoints {
		wg[e.Tag] = true
	}
	for _, o := range sb.Outbounds {
		hits := 0
		for _, tag := range o.Outbounds {
			if wg[tag] {
				hits++
			}
		}
		if o.Type == "urltest" && hits != 0 || o.Type == "selector" && hits != 13 {
			t.Errorf("%s 分组里有 %d 条 WireGuard", o.Type, hits)
		}
	}
}

// 经 realm 到 WireGuard 落地:地址是转发机的,密钥按【落地入口】派生 —— 按转发规则的 id 派生就对不上了。
func TestWireGuardThroughRelay(t *testing.T) {
	priv, _ := singbox.GenerateWGPrivateKey()
	pub, _ := singbox.WGPublicKey(priv)
	cred := Credentials{UserCode: "user_000001", UUID: "0f0e0d0c-0b0a-4908-8706-050403020100"}
	e, err := EntryForRelay(cred, PhysicalRelay{Order: EntryOrder{Kind: OrderRealm, ID: 9}, DisplayName: "中转 WG",
		Host: "2001:db8::9", Port: 30000, EndpointID: 4,
		Node: &RelayNodeLanding{InboundID: 5, Protocol: singbox.ProtocolWireGuard, WGPublicKey: pub}})
	if err != nil {
		t.Fatal(err)
	}
	conf := confValues(t, e.WG.Text)
	mine, _ := singbox.WGPublicKey(conf["Interface.PrivateKey"])
	peers := serverPeers(t, singbox.InboundParams{ID: 5, Tag: "in", Protocol: singbox.ProtocolWireGuard, ListenPort: 51820,
		WGPrivateKey: priv, Users: []singbox.User{{Code: cred.UserCode, UUID: cred.UUID}}})
	if _, ok := peers[mine]; !ok || conf["Peer.Endpoint"] != "[2001:db8::9]:30000" || e.WG.Key != "r9a4" {
		t.Errorf("经转发的配置 = %v(key %s)", conf, e.WG.Key)
	}
	if _, err := netip.ParseAddrPort(conf["Peer.Endpoint"]); err != nil {
		t.Errorf("Endpoint 写法不对:%v", err)
	}
}

// 模板:没写 $(singbox_endpoints) 时 WireGuard 一个字都不出现(tag 进了分组而端点不在,客户端起不来);
// 写了就两边都有;没有 WireGuard 的用户展开成空数组,仍是合法 JSON。
func TestWireGuardTemplatePlaceholder(t *testing.T) {
	const plain = `{"outbounds":[$(singbox_outbounds),{"type":"selector","tag":"选","outbounds":[$(singbox_all_tags)]}]}`
	const withWG = `{"endpoints":[$(singbox_endpoints)],"outbounds":[$(singbox_outbounds),{"type":"selector","tag":"选","outbounds":[$(singbox_all_tags)]}]}`
	if err := ValidateTemplate(KindSingBox, withWG, ""); err != nil {
		t.Fatal(err)
	}
	ctx := SampleContext()
	got, err := RenderTemplate(KindSingBox, plain, "", ctx)
	if err != nil || strings.Contains(got, "WireGuard") || strings.Contains(got, "wireguard") {
		t.Errorf("没留位置的模板里出现了 WireGuard:%v\n%s", err, got)
	}
	var doc struct {
		Endpoints []map[string]any `json:"endpoints"`
		Outbounds []struct {
			Type      string   `json:"type"`
			Outbounds []string `json:"outbounds"`
		} `json:"outbounds"`
	}
	if got, err = RenderTemplate(KindSingBox, withWG, "", ctx); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(got), &doc); err != nil {
		t.Fatalf("%v\n%s", err, got)
	}
	tags := doc.Outbounds[len(doc.Outbounds)-1].Outbounds
	if len(doc.Endpoints) != 1 || len(tags) != 4 || tags[3] != doc.Endpoints[0]["tag"] {
		t.Errorf("端点 %v / 分组 %v", doc.Endpoints, tags)
	}
	ctx.Entries = ctx.Entries[:3]
	if got, err = RenderTemplate(KindSingBox, withWG, "", ctx); err != nil {
		t.Fatal(err)
	}
	doc.Endpoints = nil
	if err := json.Unmarshal([]byte(got), &doc); err != nil || len(doc.Endpoints) != 0 {
		t.Errorf("没有 WireGuard 的用户:%v\n%s", err, got)
	}
}

// 名字里的换行不能变成 .conf 里的一行。
func TestWireGuardConfNameIsOneLine(t *testing.T) {
	priv, _ := singbox.GenerateWGPrivateKey()
	text, err := singbox.WGConfText(singbox.WGClient{PrivateKey: priv, PeerPublicKey: priv, Addresses: []string{"10.0.0.2/32"}},
		"192.0.2.1", 1, "", "香港\nPostUp = rm")
	if err != nil || strings.Contains(text, "\nPostUp") {
		t.Errorf("%v\n%s", err, text)
	}
}
