package externalproxy

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/litebox/litebox/internal/singbox"
)

// 测试密钥:随手构造的 32 字节,不对应任何真实线路。
func wgKey(fill byte) string {
	return base64.StdEncoding.EncodeToString([]byte(strings.Repeat(string(rune(fill)), 32)))
}

func wgConfText(extra ...string) string {
	return `# 服务商给的配置
[Interface]
PrivateKey = ` + wgKey('a') + `
Address = 10.2.0.2/32, 2001:db8:2::2
DNS = 10.2.0.1
MTU = 1400
PostUp = echo hi

[Peer] ; 对端
PublicKey = ` + wgKey('b') + `
PresharedKey = ` + wgKey('c') + `
AllowedIPs = 0.0.0.0/0, ::/0
Endpoint = vpn.example.net:51820
PersistentKeepalive = 25
` + strings.Join(extra, "\n")
}

func TestParseWireGuardConf(t *testing.T) {
	p, err := ParseWireGuardConf(strings.ReplaceAll(wgConfText("Reserved = 1, 2, 255"), "\n", "\r\n"))
	if err != nil {
		t.Fatal(err)
	}
	wg := p.Params.WireGuard
	if p.Protocol != ProtocolWireGuard || p.Server != "vpn.example.net" || p.Port != 51820 ||
		wg.PrivateKey != wgKey('a') || wg.PeerPublicKey != wgKey('b') || wg.PSK != wgKey('c') || wg.MTU != 1400 ||
		wg.Keepalive != 25 || strings.Join(wg.Addresses, " ") != "10.2.0.2/32 2001:db8:2::2/128" || len(wg.Reserved) != 3 {
		t.Fatalf("解析结果 = %+v / %+v", p, wg)
	}
	// IPv6 的 Endpoint 带方括号,入库时不带。
	p, err = ParseWireGuardConf(strings.Replace(wgConfText(), "vpn.example.net:51820", "[2001:db8::9]:51821", 1))
	if err != nil || p.Server != "2001:db8::9" || p.Port != 51821 {
		t.Fatalf("IPv6 Endpoint = %+v / %v", p, err)
	}
	// 两个半段合起来也是全部。
	if _, err := ParseWireGuardConf(strings.Replace(wgConfText(), "0.0.0.0/0", "0.0.0.0/1, 128.0.0.0/1", 1)); err != nil {
		t.Errorf("0.0.0.0/1 + 128.0.0.0/1 应当算默认路由:%v", err)
	}
}

// 登记得进来、却注定连不上的配置要当场拒绝并说清楚原因 —— 放进来之后的表现是「下发成功、握手永远不完成」。
func TestParseWireGuardConfRejectsUnusable(t *testing.T) {
	base := wgConfText()
	for name, tc := range map[string]struct{ text, want string }{
		"AmneziaWG":   {strings.Replace(base, "MTU = 1400", "Jc = 4", 1), "AmneziaWG"},
		"多个对端":        {base + "\n[Peer]\nPublicKey = " + wgKey('d') + "\n", "多个 [Peer]"},
		"没有对端":        {strings.Split(base, "[Peer]")[0], "没有 [Peer]"},
		"没有 Endpoint": {strings.Replace(base, "Endpoint = vpn.example.net:51820", "", 1), "Endpoint"},
		"只通内网":        {strings.Replace(base, "0.0.0.0/0, ::/0", "10.0.0.0/8", 1), "AllowedIPs"},
		"私钥不对":        {strings.Replace(base, wgKey('a'), "not-a-key", 1), "PrivateKey"},
		"没有地址":        {strings.Replace(base, "Address = 10.2.0.2/32, 2001:db8:2::2", "", 1), "隧道地址"},
		"端口不对":        {strings.Replace(base, ":51820", ":70000", 1), "端口"},
	} {
		if _, err := ParseWireGuardConf(tc.text); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s:%v,期望提到 %q", name, err, tc.want)
		} else if strings.Contains(err.Error(), wgKey('a')) || strings.Contains(err.Error(), wgKey('c')) {
			t.Errorf("%s 的报错里带出了密钥:%v", name, err)
		}
	}
}

// sing-box JSON 的两种写法(1.11 起的 endpoint 与更早的 outbound)落到同一份参数。
func TestWireGuardJSONImport(t *testing.T) {
	endpoint := `{"endpoints":[{"type":"wireguard","tag":"vpn-new","address":["10.2.0.2/32"],"private_key":"` + wgKey('a') + `",
	  "peers":[{"address":"192.0.2.9","port":51820,"public_key":"` + wgKey('b') + `","allowed_ips":["0.0.0.0/0"],"reserved":[1,2,3]}]}]}`
	legacy := `[{"type":"wireguard","tag":"vpn-old","server":"192.0.2.9","server_port":51820,"local_address":"10.2.0.2/32",
	  "private_key":"` + wgKey('a') + `","peer_public_key":"` + wgKey('b') + `","reserved":"AQID"}]`
	var got []JSONCandidate
	for _, raw := range []string{endpoint, legacy} {
		list, err := ParseOutboundsJSON([]byte(raw))
		if err != nil || len(list) != 1 || list[0].Reason != "" {
			t.Fatalf("解析 %s:%+v / %v", raw, list, err)
		}
		got = append(got, list[0])
	}
	if got[0].Protocol != ProtocolWireGuard || got[0].Server != "192.0.2.9" || !got[0].Params.Equal(got[1].Params) {
		t.Fatalf("两种写法应当得到同一份参数:\n%+v\n%+v", got[0].Params.WireGuard, got[1].Params.WireGuard)
	}
	// 服务端那一侧的端点没有对端地址。
	server := `[{"type":"wireguard","address":["10.0.0.1/24"],"private_key":"` + wgKey('a') + `","listen_port":51820,
	  "peers":[{"public_key":"` + wgKey('b') + `","allowed_ips":["10.0.0.2/32"]}]}]`
	if list, err := ParseOutboundsJSON([]byte(server)); err != nil || list[0].Reason == "" {
		t.Errorf("服务端的端点不该被当成出口收下:%+v / %v", list, err)
	}
}

// 只当出口:不进订阅,不能经 nginx;翻成的节点出站是没有监听端口的端点。
func TestWireGuardIsEgressOnly(t *testing.T) {
	p, err := ParseWireGuardConf(wgConfText())
	if err != nil {
		t.Fatal(err)
	}
	if err := CheckSubscribable(ProtocolWireGuard, "", true); err == nil {
		t.Error("外部 WireGuard 不能进订阅:同一把密钥发给几个人会互相顶掉")
	}
	if ProtocolWireGuard.RelayableByNginx() || !ProtocolWireGuard.RelayableByRealm() || !ProtocolWireGuard.DialableByNode() {
		t.Error("WireGuard 只走 UDP:nginx 不行、realm 行、节点拨得动")
	}
	out, err := SingBoxOutbound("x", "", p.Protocol, p.Server, p.Port, p.Params)
	if err != nil || out.WG == nil || out.WG.IsServer() || out.WG.System {
		t.Fatalf("节点出站 = %+v / %v", out, err)
	}
	if _, err := ClashProxy("x", p.Protocol, p.Server, p.Port, p.Params); !errors.Is(err, ErrUnsupported) {
		t.Errorf("外部 WireGuard 不该翻成订阅里的 proxy:%v", err)
	}
	b, _ := json.Marshal(Proxy{Protocol: p.Protocol, Params: p.Params})
	if strings.Contains(string(b), wgKey('a')) || strings.Contains(string(b), wgKey('c')) {
		t.Errorf("接口输出里带出了密钥:%s", b)
	}
}

// 身份键含本端公钥:同一台服务器上的两份配置是两条线路;只换预共享密钥仍是同一条。
func TestWireGuardIdentity(t *testing.T) {
	one, err := ParseWireGuardConf(wgConfText())
	if err != nil {
		t.Fatal(err)
	}
	two, err := ParseWireGuardConf(strings.Replace(wgConfText(), wgKey('a'), wgKey('d'), 1))
	if err != nil {
		t.Fatal(err)
	}
	psk, err := ParseWireGuardConf(strings.Replace(wgConfText(), wgKey('c'), wgKey('e'), 1))
	if err != nil {
		t.Fatal(err)
	}
	id := func(p Parsed) string {
		return ProxyIdentity(p.Protocol, p.Server, p.Port, p.Params.identityUser(p.Protocol))
	}
	if id(one) == id(two) {
		t.Error("不同的本端密钥应当是两条线路")
	}
	if id(one) != id(psk) {
		t.Error("只换预共享密钥应当仍是同一条")
	}
	if _, err := singbox.WGPublicKey(one.Params.WireGuard.PrivateKey); err != nil {
		t.Fatal(err)
	}
}

// 「查看凭据」给回的 .conf 重新粘进来必须是同一条线路 —— 包括 Reserved 这种标准之外的项。
func TestWireGuardConfTextRoundTrip(t *testing.T) {
	for _, extra := range [][]string{nil, {"Reserved = 1, 2, 255"}} {
		a, err := ParseWireGuardConf(wgConfText(extra...))
		if err != nil {
			t.Fatal(err)
		}
		text, err := a.Params.WireGuard.ConfText(a.Server, a.Port)
		if err != nil {
			t.Fatal(err)
		}
		b, err := ParseWireGuardConf(text)
		if err != nil {
			t.Fatalf("自己写出来的 .conf 解析不回去:%v\n%s", err, text)
		}
		if a.Server != b.Server || a.Port != b.Port || !a.Params.Equal(b.Params) {
			t.Errorf("往返之后不一样:\n%+v\n%+v", a.Params.WireGuard, b.Params.WireGuard)
		}
	}
}
