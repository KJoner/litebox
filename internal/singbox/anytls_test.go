package singbox

import (
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/litebox/litebox/internal/billing"
)

func anytlsSelfSigned(t *testing.T) InboundParams {
	t.Helper()
	cert, key, err := GenerateSelfSignedCert("cdn.example.com")
	if err != nil {
		t.Fatal(err)
	}
	in := v3Params().Inbounds[0]
	in.ID, in.Tag, in.Protocol = 31, "in-31", ProtocolAnyTLS
	in.TLSMode, in.TLSServerName, in.TLSCertPEM, in.TLSKeyPEM = TLSModeSelfSigned, "cdn.example.com", cert, key
	in.RealityDest, in.RealityPrivateKey, in.ShortID = "", "", ""
	return in
}

// 证书模式:TLS 段是内联的证书与私钥(不另写文件 —— 「配置不落盘」只搬 config.json),没有 reality;
// users 是 {name, password = UUID},与 Trojan 同一份凭据。
func TestAnyTLSCertModeRender(t *testing.T) {
	in := anytlsSelfSigned(t)
	cfg, err := Render(NodeParams{APIPort: 28080, Inbounds: []InboundParams{in}})
	if err != nil {
		t.Fatal(err)
	}
	got := cfg.Inbounds[0]
	if got.Type != "anytls" || got.TLS == nil || got.TLS.Reality != nil || !got.TLS.Enabled {
		t.Fatalf("入站 = %+v", got)
	}
	if strings.Join(got.TLS.Certificate, "\n")+"\n" != in.TLSCertPEM ||
		!strings.HasPrefix(got.TLS.Key[0], "-----BEGIN") || got.TLS.ServerName != "cdn.example.com" {
		t.Fatalf("TLS 段不对:%+v", got.TLS)
	}
	if len(got.Users) != len(in.Users) {
		t.Fatalf("用户 %d,应为 %d", len(got.Users), len(in.Users))
	}
	for i, u := range got.Users {
		if u.Password != in.Users[i].UUID || u.UUID != "" || u.Flow != "" || u.Name != in.Users[i].Code {
			t.Fatalf("用户 %+v", u)
		}
	}
	if err := AssertStatsConsistent(cfg); err != nil {
		t.Fatal(err)
	}
}

// REALITY 模式:TLS 段与 VLESS / Trojan 一字不差(同一个 realityTLS),证书那几项一概不进配置。
func TestAnyTLSRealityModeRender(t *testing.T) {
	in := v3Params().Inbounds[0]
	in.Protocol, in.TLSMode = ProtocolAnyTLS, TLSModeReality
	in.TLSCertPEM, in.TLSKeyPEM = "leftover", "leftover"
	cfg, err := Render(NodeParams{APIPort: 28080, Inbounds: []InboundParams{in}})
	if err != nil {
		t.Fatal(err)
	}
	got := cfg.Inbounds[0]
	if got.Type != "anytls" || got.TLS.Reality == nil || !got.TLS.Reality.Enabled ||
		got.TLS.Certificate != nil || got.TLS.Key != nil {
		t.Fatalf("REALITY 模式的 TLS 段 = %+v", got.TLS)
	}
	vless := v3Params().Inbounds[0]
	want, err := Render(NodeParams{APIPort: 28080, Inbounds: []InboundParams{vless}})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.TLS.Reality, want.Inbounds[0].TLS.Reality) || got.TLS.ServerName != want.Inbounds[0].TLS.ServerName {
		t.Fatalf("AnyTLS 的 REALITY 段与 VLESS 的不一样:\n%+v\n%+v", got.TLS, want.Inbounds[0].TLS)
	}
}

func TestAnyTLSValidation(t *testing.T) {
	in := anytlsSelfSigned(t)
	other, _, err := GenerateSelfSignedCert("")
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		mut  func(*InboundParams)
	}{
		{"证书与私钥不配对", func(p *InboundParams) { p.TLSCertPEM = other }},
		{"没有私钥", func(p *InboundParams) { p.TLSKeyPEM = "" }},
		{"服务器名是 IP", func(p *InboundParams) { p.TLSServerName = "192.0.2.1" }},
		{"正式证书没有服务器名", func(p *InboundParams) { p.TLSMode, p.TLSServerName = TLSModeCert, "" }},
		{"不认识的模式", func(p *InboundParams) { p.TLSMode = "INSECURE" }},
		{"UUID 非法", func(p *InboundParams) { p.Users = append([]User{}, p.Users...); p.Users[0].UUID = "x" }},
	}
	for _, c := range cases {
		p := in
		c.mut(&p)
		if _, err := Render(NodeParams{APIPort: 28080, Inbounds: []InboundParams{p}}); err == nil {
			t.Errorf("%s:应当拒绝渲染", c.name)
		}
	}
	// REALITY 模式照 VLESS 的规矩校验握手目标。
	r := v3Params().Inbounds[0]
	r.Protocol, r.TLSMode, r.RealityDest = ProtocolAnyTLS, TLSModeReality, ""
	if _, err := Render(NodeParams{APIPort: 28080, Inbounds: []InboundParams{r}}); err == nil {
		t.Error("REALITY 模式没有握手目标也渲染出来了")
	}
}

// 保存期的完整校验:自签证书不被系统根证书信任,所以正式证书模式必须拒绝它、并把人指到自签模式;
// 过期的证书拒绝。渲染期不查这两条(一张过期证书不该让整台机器下发不了)。
func TestCheckServerCertStrict(t *testing.T) {
	cert, key, err := GenerateSelfSignedCert("cdn.example.com")
	if err != nil {
		t.Fatal(err)
	}
	if err := CheckServerCert(TLSModeSelfSigned, "cdn.example.com", cert, key, true); err != nil {
		t.Fatalf("自签模式应当收下面板生成的证书:%v", err)
	}
	err = CheckServerCert(TLSModeCert, "cdn.example.com", cert, key, true)
	if !errors.Is(err, ErrBadCert) || !strings.Contains(err.Error(), "自签证书") {
		t.Fatalf("正式证书模式收下了自签证书:%v", err)
	}
	if err := CheckServerCert(TLSModeCert, "cdn.example.com", cert, key, false); err != nil {
		t.Fatalf("渲染期不查证书链:%v", err)
	}
	if err := CheckServerCert(TLSModeCert, "other.example.com", cert, key, true); err == nil ||
		!strings.Contains(err.Error(), "不覆盖") {
		t.Fatalf("证书不覆盖这个域名时应当拒绝:%v", err)
	}
}

// 两种指纹的算法与上游一致:sing-box 要 base64(sha256(SPKI)),mihomo 要 hex(sha256(证书 DER))。
func TestCertFingerprints(t *testing.T) {
	cert, _, err := GenerateSelfSignedCert("cdn.example.com")
	if err != nil {
		t.Fatal(err)
	}
	block, _ := pem.Decode([]byte(cert))
	c, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	spki, _ := x509.MarshalPKIXPublicKey(c.PublicKey)
	sum := sha256.Sum256(spki)
	pin, err := CertPublicKeySHA256(cert)
	if err != nil || pin != base64.StdEncoding.EncodeToString(sum[:]) {
		t.Fatalf("公钥指纹 %q / %v", pin, err)
	}
	fp, err := CertFingerprintSHA256(cert)
	der := sha256.Sum256(c.Raw)
	if err != nil || len(fp) != 64 || fp != strings.ToLower(fp) || fp == "" {
		t.Fatalf("证书指纹 %q / %v", fp, err)
	}
	if fp != strings.ToLower(strings.TrimSpace(hexOf(der[:]))) {
		t.Fatalf("证书指纹 %q 不是证书 DER 的 sha256", fp)
	}
	if c.DNSNames[0] != "cdn.example.com" {
		t.Fatalf("SAN = %v", c.DNSNames)
	}
}

func hexOf(b []byte) string {
	const digits = "0123456789abcdef"
	out := make([]byte, 0, len(b)*2)
	for _, x := range b {
		out = append(out, digits[x>>4], digits[x&15])
	}
	return string(out)
}

// 客户端出站:证书模式固定落地证书的公钥(certificate_public_key_sha256),绝不 insecure;
// REALITY 模式与 VLESS 同一套 utls + reality。
func TestAnyTLSClientOutbound(t *testing.T) {
	in := anytlsSelfSigned(t)
	u := in.Users[0]
	c, err := SelfClient(in, "", u, "198.51.100.5", 443)
	if err != nil {
		t.Fatal(err)
	}
	out, err := ClientOutbound(c, "probe-out")
	if err != nil {
		t.Fatal(err)
	}
	pin, _ := CertPublicKeySHA256(in.TLSCertPEM)
	if out.Type != "anytls" || out.Password != u.UUID || out.TLS == nil || out.TLS.Reality != nil ||
		len(out.TLS.CertificatePublicKeySHA256) != 1 || out.TLS.CertificatePublicKeySHA256[0] != pin ||
		out.TLS.Insecure || out.TLS.ServerName != "cdn.example.com" {
		t.Fatalf("证书模式出站 = %+v / %+v", out, out.TLS)
	}

	r := v3Params().Inbounds[0]
	r.Protocol, r.TLSMode = ProtocolAnyTLS, TLSModeReality
	c, err = SelfClient(r, "jNXHt1yRo0vDuchQlIP6Z0ZvjT3KtzVI-T4E7RoLJS0", r.Users[0], "198.51.100.5", 443)
	if err != nil {
		t.Fatal(err)
	}
	out, err = ClientOutbound(c, "probe-out")
	if err != nil {
		t.Fatal(err)
	}
	if out.Type != "anytls" || out.Password != r.Users[0].UUID || out.TLS.Reality == nil ||
		!out.TLS.Reality.Enabled || out.TLS.UTLS == nil || out.Flow != "" {
		t.Fatalf("REALITY 模式出站 = %+v / %+v", out, out.TLS)
	}
}

// 多出口:每个出口一份派生 UUID 当 password,基础 UUID 在这个入站上不再有效,未匹配一律拒绝。
func TestAnyTLSMultiEgressRender(t *testing.T) {
	in := anytlsSelfSigned(t)
	in.MultiEgress = true
	in.Egresses = []EgressParams{{ID: 1, Seed: "seed-d", Direct: true}, socksEgress(2, 7, 10800)}
	cfg, err := Render(NodeParams{APIPort: 28080, Inbounds: []InboundParams{in}})
	if err != nil {
		t.Fatal(err)
	}
	got := cfg.Inbounds[0]
	if len(got.Users) != len(in.Users)*2 {
		t.Fatalf("用户行 %d", len(got.Users))
	}
	for _, u := range got.Users {
		code, inID, eg, ok := billing.SplitEgressCounter(u.Name)
		if !ok || inID != in.ID || eg == 0 || ValidateUUID(u.Password) != nil {
			t.Fatalf("用户 %+v", u)
		}
		for _, b := range in.Users {
			if b.Code == code && b.UUID == u.Password {
				t.Fatalf("%s 用的是基础 UUID", u.Name)
			}
		}
	}
	if err := AssertChainRouted(cfg); err != nil {
		t.Fatal(err)
	}
	if MultiEgressBlock(ProtocolAnyTLS, false) != "" {
		t.Fatal("AnyTLS 应当能开多出口")
	}
}

func TestParseTLSMode(t *testing.T) {
	for raw, want := range map[string]TLSMode{"": TLSModeReality, "reality": TLSModeReality,
		"CERT": TLSModeCert, " self_signed ": TLSModeSelfSigned} {
		if got, err := ParseTLSMode(raw); err != nil || got != want {
			t.Errorf("ParseTLSMode(%q) = %q, %v", raw, got, err)
		}
	}
	if _, err := ParseTLSMode("NONE"); err == nil {
		t.Error("不收不加密")
	}
	if !UsesRealityWith(ProtocolAnyTLS, "") || UsesRealityWith(ProtocolAnyTLS, "CERT") ||
		!UsesRealityWith(ProtocolTrojan, "CERT") || UsesRealityWith(ProtocolShadowsocks, "") {
		t.Error("UsesRealityWith 判错")
	}
}

// 落地换了证书,发起方链式出站里固定的公钥跟着变 —— 配置哈希变了,比对也必须说出来
// (与 TestEveryRenderedChangeShowsUpInDiff 同一条规矩)。
func TestAnyTLSChainPinChangeShowsUpInDiff(t *testing.T) {
	withPin := func(pin string) NodeParams {
		p := chainedParams()
		p.Inbounds[0].Chain = &ChainOutbound{
			Protocol: ProtocolAnyTLS, Server: "203.0.113.9", ServerPort: 8443,
			UUID: "11111111-2222-4333-8444-555555555555", TLSMode: TLSModeSelfSigned,
			TLSServerName: "cdn.example.com", TLSPin: pin,
		}
		return p
	}
	a, err := RenderJSON(withPin("AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="))
	if err != nil {
		t.Fatal(err)
	}
	b, err := RenderJSON(withPin("BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB="))
	if err != nil {
		t.Fatal(err)
	}
	if a.SHA256 == b.SHA256 {
		t.Fatal("换了固定的公钥却渲染出同一份配置 —— 用例本身写错了")
	}
	if d := Compare(a.Config, b.Config); !d.Changed || !strings.Contains(d.Summary, "证书") {
		t.Errorf("配置哈希变了,比对却说「%s」", d.Summary)
	}
}
