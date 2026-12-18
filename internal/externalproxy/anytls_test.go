package externalproxy

import (
	"errors"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// anytls:// 链接:密码在 userinfo,sni / insecure 照 TLS 那一组收;TLS 永远为真。
func TestParseAnyTLSURI(t *testing.T) {
	p, err := ParseURI("anytls://s3cret@any.example.com:8443/?sni=cdn.example.net&alpn=h2,http%2F1.1#%E4%B8%9C%E4%BA%AC")
	if err != nil {
		t.Fatal(err)
	}
	if p.Protocol != ProtocolAnyTLS || p.Server != "any.example.com" || p.Port != 8443 || p.Name != "东京" ||
		p.Params.Password != "s3cret" || !p.Params.TLS || p.Params.SNI != "cdn.example.net" ||
		len(p.Params.ALPN) != 2 || p.Params.Insecure {
		t.Fatalf("解析结果 %+v", p)
	}
	if _, err := ParseURI("anytls://any.example.com:8443"); err == nil {
		t.Fatal("没有密码的链接应当报错")
	}
	out, err := SingBoxOutbound("t", "", p.Protocol, p.Server, p.Port, p.Params)
	if err != nil || out.Type != "anytls" || out.Password != "s3cret" || out.TLS == nil || !out.TLS.Enabled ||
		out.TLS.ServerName != "cdn.example.net" {
		t.Fatalf("sing-box 出站 %+v / %v", out, err)
	}
	proxy, err := ClashProxy("东京", p.Protocol, p.Server, p.Port, p.Params)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := yaml.Marshal(proxy)
	var m map[string]any
	if err := yaml.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	if m["type"] != "anytls" || m["password"] != "s3cret" || m["sni"] != "cdn.example.net" || m["udp"] != true {
		t.Fatalf("Clash proxy:\n%s", raw)
	}
}

// 两种 Clash 翻不过去的形状:REALITY(mihomo 的 anytls 没有 reality-opts)与固定公钥(mihomo 只能固定整张证书)。
// sing-box 那一侧照样拼得出来 —— 这是刻意的不对称,不是漏写。
func TestAnyTLSClashAsymmetry(t *testing.T) {
	for name, p := range map[string]Params{
		"REALITY": {Password: "pw", TLS: true, SNI: "www.example.com", RealityPublicKey: "jNXHt1yRo0vDuchQlIP6Z0ZvjT3KtzVI-T4E7RoLJS0"},
		"固定公钥":    {Password: "pw", TLS: true, SNI: "cdn.example.com", CertPublicKeySHA256: []string{"AAAA"}},
	} {
		if _, err := SingBoxOutbound("t", "", ProtocolAnyTLS, "any.example.com", 443, p); err != nil {
			t.Errorf("%s:sing-box 应当拼得出:%v", name, err)
		}
		if _, err := ClashProxy("x", ProtocolAnyTLS, "any.example.com", 443, p); !errors.Is(err, ErrUnsupported) {
			t.Errorf("%s:Clash 应当拒绝而不是降级:%v", name, err)
		}
	}
	out, _ := SingBoxOutbound("t", "", ProtocolAnyTLS, "any.example.com", 443,
		Params{Password: "pw", TLS: true, CertPublicKeySHA256: []string{"AAAA"}})
	if len(out.TLS.CertificatePublicKeySHA256) != 1 || out.TLS.Insecure {
		t.Fatalf("固定公钥没带上,或者被换成了跳过校验:%+v", out.TLS)
	}
}

// JSON 导入:anytls 出站照收(含固定公钥);自带 CA 证书的拒绝并说明原因;没开 TLS 的拒绝。
func TestJSONImportAnyTLS(t *testing.T) {
	cands, err := ParseOutboundsJSON([]byte(`[
	 {"type":"anytls","tag":"a1","server":"any.example.com","server_port":443,"password":"pw",
	  "tls":{"enabled":true,"server_name":"cdn.example.com","certificate_public_key_sha256":["AAAA"]}},
	 {"type":"anytls","tag":"a2","server":"any.example.com","server_port":444,"password":"pw",
	  "tls":{"enabled":true,"certificate":["-----BEGIN CERTIFICATE-----"]}},
	 {"type":"anytls","tag":"a3","server":"any.example.com","server_port":445,"password":"pw"}
	]`))
	if err != nil {
		t.Fatal(err)
	}
	if c := cands[0]; c.Reason != "" || c.Protocol != ProtocolAnyTLS || len(c.Params.CertPublicKeySHA256) != 1 {
		t.Fatalf("a1 = %+v", c)
	}
	if c := cands[1]; !strings.Contains(c.Reason, "CA 证书") {
		t.Fatalf("a2 应当因为自带 CA 证书被拒:%q", c.Reason)
	}
	if c := cands[2]; !strings.Contains(c.Reason, "TLS") {
		t.Fatalf("a3 应当因为没开 TLS 被拒:%q", c.Reason)
	}
	if !ProtocolAnyTLS.DialableByNode() || !ProtocolAnyTLS.RelayableByNginx() || !ProtocolAnyTLS.SubscribableAsEntry() {
		t.Fatal("AnyTLS 走 TCP,节点拨得动、nginx 透传得了、能进订阅")
	}
}
