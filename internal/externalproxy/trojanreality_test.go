package externalproxy

import (
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// Trojan + REALITY 的外部线路(v24 S3):分享链接与 sing-box 出站 JSON 两种导入都认得出 REALITY,
// 翻成节点上的出站(能当出口)与 Clash proxy 时都带 reality 那一组,不丢成普通 TLS。
func TestTrojanRealityImport(t *testing.T) {
	const pbk = "SDgvSbnZoQMzMs1zLNaVpQ0OoI1U-JCsMbUBQvJHR3M"
	uri := "trojan://pw-1@203.0.113.9:443?security=reality&sni=www.example.com&fp=chrome&pbk=" + pbk + "&sid=ab#tj"
	p, err := ParseURI(uri)
	if err != nil {
		t.Fatal(err)
	}
	cands, err := ParseOutboundsJSON([]byte(`{"outbounds":[{"type":"trojan","tag":"tj","server":"203.0.113.9","server_port":443,
		"password":"pw-1","tls":{"enabled":true,"server_name":"www.example.com","utls":{"enabled":true,"fingerprint":"chrome"},
		"reality":{"enabled":true,"public_key":"` + pbk + `","short_id":"ab"}}}]}`))
	if err != nil || len(cands) != 1 {
		t.Fatalf("JSON 导入:%v / %v", cands, err)
	}
	for name, params := range map[string]Params{"链接": p.Params, "JSON": cands[0].Params} {
		if params.RealityPublicKey != pbk || params.RealityShortID != "ab" || params.Password != "pw-1" {
			t.Fatalf("%s 导入的参数 = %+v", name, params)
		}
		out, err := SingBoxOutbound("x", "", ProtocolTrojan, "203.0.113.9", 443, params)
		if err != nil || out.Type != "trojan" || out.TLS == nil || out.TLS.Reality == nil ||
			out.TLS.Reality.PublicKey != pbk || out.TLS.UTLS == nil {
			t.Fatalf("%s:节点出站 = %+v / %v", name, out, err)
		}
		cp, err := ClashProxy("x", ProtocolTrojan, "203.0.113.9", 443, params)
		if err != nil {
			t.Fatalf("%s:Clash proxy %v", name, err)
		}
		b, _ := yaml.Marshal(cp)
		if !strings.Contains(string(b), "reality-opts:") || !strings.Contains(string(b), pbk) {
			t.Fatalf("%s:Clash proxy 没带 reality-opts:\n%s", name, b)
		}
	}
}
