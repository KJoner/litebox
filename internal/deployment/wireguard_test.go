package deployment

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/litebox/litebox/internal/singbox"
)

func wgTestInbound(t *testing.T) singbox.InboundParams {
	t.Helper()
	priv, err := singbox.GenerateWGPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	pub, err := singbox.WGPublicKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return singbox.InboundParams{ID: 5, Tag: "in-5", Protocol: singbox.ProtocolWireGuard, ListenPort: 51820,
		WGPrivateKey: priv, WGPublicKey: pub, WGPSK: true}
}

// 端口监听检查:WireGuard 在 UDP 表里,代理入站在 TCP 表里。查错表的话一个健康的入口每次部署都会被判失败并回滚。
func TestListenPortsSplitUDP(t *testing.T) {
	ss, err := singbox.GenerateSSKey()
	if err != nil {
		t.Fatal(err)
	}
	r, err := singbox.RenderJSON(singbox.NodeParams{APIPort: 48443, Inbounds: []singbox.InboundParams{
		wgTestInbound(t),
		{ID: 6, Tag: "in-6", Protocol: singbox.ProtocolShadowsocks, ListenPort: 8443,
			SSMethod: singbox.SSMethodAES128GCM, SSPassword: ss},
	}})
	if err != nil {
		t.Fatal(err)
	}
	got := map[int]bool{}
	for _, p := range listenPortsOf(r.Config) {
		got[p.port] = p.udp
	}
	if udp, ok := got[51820]; !ok || !udp {
		t.Errorf("WireGuard 端口应当按 UDP 查:%v", got)
	}
	if udp, ok := got[8443]; !ok || udp {
		t.Errorf("Shadowsocks 端口应当按 TCP 查:%v", got)
	}
}

// 探测客户端里 WireGuard 落在 endpoints,而且必须指名 final:只有端点没有出站时 sing-box 会自己补一个 direct,
// 那时拨测从节点本机直接上网、一路全绿,而隧道根本没通过。
func TestWireGuardProbeConfigNamesFinal(t *testing.T) {
	in := wgTestInbound(t)
	u, err := singbox.WGProbeUser(in.WGPrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := buildProbeConfig(in, ProbeTarget{Tag: in.Tag}, u, 20000)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Outbounds []map[string]any `json:"outbounds"`
		Endpoints []map[string]any `json:"endpoints"`
		Route     struct {
			Final string `json:"final"`
		} `json:"route"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Outbounds) != 0 || len(doc.Endpoints) != 1 || doc.Route.Final == "" || doc.Route.Final != doc.Endpoints[0]["tag"] {
		t.Fatalf("探测配置 = %s", raw)
	}
	if strings.Contains(string(raw), in.WGPrivateKey) {
		t.Error("探测客户端里出现了服务端私钥")
	}
}

// 带回节点日志:只认拨测 peer 自己那几行,不能把真实用户的报错或别的入口的行当成原因。
func TestPickWireGuardProbeLogLines(t *testing.T) {
	raw := strings.Join([]string{
		`ERROR[0010] [1 0ms] connection: open connection to 192.0.2.1:80 using outbound/direct[wg:user_000001@5]: i/o timeout`,
		`ERROR[0011] [2 0ms] connection: open connection to 192.0.2.2:80 using outbound/direct[wg:~probe_000000@51]: i/o timeout`,
		`INFO[0012] [3 0ms] outbound/direct[wg:~probe_000000@5]: outbound connection to 192.0.2.3:80`,
		`ERROR[0013] [3 5s] connection: open connection to 192.0.2.3:80 using outbound/direct[wg:~probe_000000@5]: i/o timeout`,
		`ERROR[0014] [4 5s] connection: open connection to 192.0.2.4:80 using outbound/selector[wg:~probe_000000@5#3]: i/o timeout`,
	}, "\n")
	got := pickWGProbeLogLines(raw, 5)
	if strings.Contains(got, "user_000001") || strings.Contains(got, "@51") || strings.Contains(got, "INFO") ||
		!strings.Contains(got, "192.0.2.3") || !strings.Contains(got, "192.0.2.4") {
		t.Errorf("挑出来的行 = %q", got)
	}
}
