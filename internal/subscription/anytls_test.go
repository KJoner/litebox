package subscription

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/litebox/litebox/internal/singbox"
)

func anytlsTestNode(t *testing.T, mode singbox.TLSMode) Node {
	t.Helper()
	n := Node{DisplayName: "东京 AnyTLS", Host: "203.0.113.1", Port: 8443, Protocol: singbox.ProtocolAnyTLS, TLSMode: mode,
		RealityDest: "www.example.com", RealityPublicKey: "pbk", RealityShortID: "abcd"}
	if mode != singbox.TLSModeReality {
		n.TLSServerName = "cdn.example.com"
	}
	if mode == singbox.TLSModeSelfSigned {
		cert, _, err := singbox.GenerateSelfSignedCert(n.TLSServerName)
		if err != nil {
			t.Fatal(err)
		}
		n.TLSCertPEM = cert
	}
	return n
}

func outboundJSON(t *testing.T, e Entry) map[string]any {
	t.Helper()
	raw, err := json.Marshal(e.Outbound(OutboundOptions{Tag: "x"}))
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func proxyYAML(t *testing.T, e Entry) map[string]any {
	t.Helper()
	raw, err := yaml.Marshal(e.Proxy("x"))
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := yaml.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

// 三种 TLS 模式在三种格式里的样子(见 anytls.go 顶上那张表):任何一格都不出现跳过校验。
func TestAnyTLSSubscriptionPerMode(t *testing.T) {
	cred := Credentials{UUID: "11111111-2222-4333-8444-555555555555", UserCode: "user_000001"}

	t.Run("正式证书", func(t *testing.T) {
		e, err := EntryFor(cred, anytlsTestNode(t, singbox.TLSModeCert))
		if err != nil {
			t.Fatal(err)
		}
		u, err := url.Parse(e.URI)
		if err != nil || u.Scheme != "anytls" || u.User.Username() != cred.UUID || u.Query().Get("sni") != "cdn.example.com" ||
			u.Host != "203.0.113.1:8443" || u.Query().Has("insecure") {
			t.Fatalf("分享链接 %q", e.URI)
		}
		ob := outboundJSON(t, e)
		tls := ob["tls"].(map[string]any)
		if ob["type"] != "anytls" || ob["password"] != cred.UUID || tls["server_name"] != "cdn.example.com" ||
			tls["insecure"] != nil || tls["certificate_public_key_sha256"] != nil || tls["reality"] != nil {
			t.Fatalf("sing-box 出站 %v", ob)
		}
		px := proxyYAML(t, e)
		if px["type"] != "anytls" || px["sni"] != "cdn.example.com" || px["skip-cert-verify"] != nil || px["fingerprint"] != nil {
			t.Fatalf("Clash proxy %v", px)
		}
	})

	t.Run("自签证书", func(t *testing.T) {
		n := anytlsTestNode(t, singbox.TLSModeSelfSigned)
		e, err := EntryFor(cred, n)
		if err != nil {
			t.Fatal(err)
		}
		if e.URI != "" {
			t.Fatalf("自签证书没有通用的固定证书写法,不该有分享链接:%q", e.URI)
		}
		pin, _ := singbox.CertPublicKeySHA256(n.TLSCertPEM)
		fp, _ := singbox.CertFingerprintSHA256(n.TLSCertPEM)
		tls := outboundJSON(t, e)["tls"].(map[string]any)
		pins, _ := tls["certificate_public_key_sha256"].([]any)
		if len(pins) != 1 || pins[0] != pin || tls["insecure"] != nil {
			t.Fatalf("sing-box 出站没有固定证书公钥,或者跳过了校验:%v", tls)
		}
		px := proxyYAML(t, e)
		if px["fingerprint"] != fp || px["skip-cert-verify"] != nil {
			t.Fatalf("Clash proxy 没有固定证书指纹,或者跳过了校验:%v", px)
		}
	})

	t.Run("REALITY", func(t *testing.T) {
		e, err := EntryFor(cred, anytlsTestNode(t, singbox.TLSModeReality))
		if err != nil {
			t.Fatal(err)
		}
		if e.URI != "" || e.Proxy != nil {
			t.Fatalf("REALITY 模式不该有分享链接(%q)或 Clash proxy(mihomo 的 anytls 没有 reality-opts)", e.URI)
		}
		tls := outboundJSON(t, e)["tls"].(map[string]any)
		r, _ := tls["reality"].(map[string]any)
		if r == nil || r["public_key"] != "pbk" || tls["server_name"] != "www.example.com" {
			t.Fatalf("sing-box 出站的 REALITY 段 %v", tls)
		}
	})
}

// P1 四种客户端这一版都跳过 AnyTLS,并写明是 LiteBox 这一侧没有写法。
func TestAnyTLSSkippedByP1Clients(t *testing.T) {
	cred := Credentials{UUID: "11111111-2222-4333-8444-555555555555", UserCode: "user_000001"}
	e, err := EntryFor(cred, anytlsTestNode(t, singbox.TLSModeCert))
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []ClientKind{ClientSurge, ClientLoon, ClientQuanX, ClientStash} {
		r := Compat(k, []Entry{e})
		if len(r.Skipped) != 1 || !strings.Contains(r.Skipped[0].Reason, "AnyTLS") && !strings.Contains(r.Skipped[0].Reason, "ANYTLS") {
			t.Errorf("%s:%+v", k, r)
		}
	}
}

// 多出口:每个出口一条,password 是派生的 UUID;基础 UUID 不出现在订阅里。
func TestAnyTLSMultiEgressSubscription(t *testing.T) {
	env := newMultiEnv(t)
	cert, _, err := singbox.GenerateSelfSignedCert("cdn.example.com")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.db.Exec(`UPDATE node_inbounds SET protocol = 'ANYTLS', deployed_protocol = 'ANYTLS',
		tls_mode = 'SELF_SIGNED', deployed_tls_mode = 'SELF_SIGNED', tls_server_name = 'cdn.example.com',
		deployed_tls_server_name = 'cdn.example.com', tls_cert_pem = ?, deployed_tls_cert_pem = ? WHERE id = ?`,
		cert, cert, env.vless); err != nil {
		t.Fatal(err)
	}
	want, err := singbox.DeriveEgressUser(singbox.User{Code: env.user.UserCode, UUID: env.user.UUID},
		singbox.ProtocolAnyTLS, env.vless, fmt.Sprintf("seed-%d-0", env.vless))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range []Format{FormatSingBox, FormatClash} {
		res, err := env.svc.Build(t.Context(), env.user.SubToken, f)
		if err != nil {
			t.Fatal(err)
		}
		body := string(res.Body)
		if n := strings.Count(body, "anytls"); n < 13 || !strings.Contains(body, want.UUID) || strings.Contains(body, env.user.UUID) {
			t.Errorf("%s:anytls 出现 %d 次,派生凭据在不在 %v,基础 UUID 在不在 %v", f, n,
				strings.Contains(body, want.UUID), strings.Contains(body, env.user.UUID))
		}
	}
}
