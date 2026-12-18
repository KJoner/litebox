package singbox

import (
	"encoding/base64"
	"regexp"
	"strings"
	"testing"
)

// 能力表与原来散在各处的判据逐项一致(v24 S2 只改判据的位置,不改结论)。
func TestCapsMatchLegacyAnswers(t *testing.T) {
	for _, tc := range []struct {
		p                                     Protocol
		label                                 string
		reality, uuid, landable, needsVersion bool
	}{
		{ProtocolVLESSReality, "VLESS + REALITY", true, true, true, false},
		{ProtocolShadowsocks, "Shadowsocks", false, false, true, false},
		{ProtocolSnell, "Snell", false, false, false, true},
		{"", "VLESS + REALITY", true, true, true, false},
	} {
		if tc.p.Label() != tc.label || tc.p.UsesReality() != tc.reality || tc.p.UsesUUID() != tc.uuid ||
			tc.p.ChainLandable() != tc.landable {
			t.Errorf("%q 的能力与原来的判据不一致:%+v", tc.p, tc.p.Caps())
		}
		if _, needs := tc.p.MinVersion(); needs != tc.needsVersion {
			t.Errorf("%q 的版本要求不对", tc.p)
		}
	}
	if !ProtocolTrojan.UsesReality() || !ProtocolTrojan.UsesUUID() {
		t.Error("Trojan 用 REALITY 与 UUID")
	}
}

// 每一种协议都在能力表里,凭据种类都有名字 —— 加协议时忘了填表会在这里失败,而不是悄悄按 VLESS 处理。
func TestEveryInboundProtocolHasCaps(t *testing.T) {
	for _, p := range InboundProtocols() {
		c, ok := protocolCaps[p]
		if !ok {
			t.Fatalf("%s 不在能力表里", p)
		}
		if c.Label == "" || (c.Credential != CredentialUUID && c.Credential != CredentialSSKey && c.Credential != CredentialSnellKey) {
			t.Errorf("%s 的名字或凭据种类没填:%+v", p, c)
		}
	}
}

// 重置一份凭据要标脏的协议由能力表现算:UUID 一份要覆盖 VLESS 与 Trojan。
func TestProtocolsUsingCredential(t *testing.T) {
	got := ProtocolsUsingCredential(CredentialUUID)
	has := map[Protocol]bool{}
	for _, p := range got {
		has[p] = true
	}
	if !has[ProtocolVLESSReality] || !has[ProtocolTrojan] || has[ProtocolShadowsocks] {
		t.Fatalf("UUID 的协议:%v", got)
	}
	if ps := ProtocolsUsingCredential(CredentialSnellKey); len(ps) != 1 || ps[0] != ProtocolSnell {
		t.Fatalf("Snell 凭据的协议:%v", ps)
	}
}

// 派生出来的凭据与基础凭据同一种形状,下游完全不必知道它是派生的。
func TestDeriveKeepsCredentialShape(t *testing.T) {
	msg := []byte("litebox-egress-v1|seed|7")
	uuid, err := CredentialUUID.derive("0E53EC27-4F42-48DA-A473-6ADA91959D35", msg)
	if err != nil || ValidateUUID(uuid) != nil {
		t.Fatalf("UUID 派生 %q / %v", uuid, err)
	}
	// 大小写不同的同一个 UUID 派生出同一份(节点与订阅可能拿到不同写法)。
	lower, _ := CredentialUUID.derive("0e53ec27-4f42-48da-a473-6ada91959d35", msg)
	if lower != uuid {
		t.Fatal("UUID 派生应当不区分大小写")
	}
	ss, _ := CredentialSSKey.derive("MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=", msg)
	if ValidateSSKey(ss) != nil {
		t.Fatalf("SS 派生 %q 不是 32 字节标准 base64", ss)
	}
	snell, _ := CredentialSnellKey.derive("abc", msg)
	raw, err := base64.RawURLEncoding.DecodeString(snell)
	if err != nil || len(raw) != SnellKeyBytes || !regexp.MustCompile(`^[A-Za-z0-9_-]+$`).MatchString(snell) {
		t.Fatalf("Snell 派生 %q 应与 GenerateSnellKey 同形状", snell)
	}
}

// 派生只带这个协议用的那一份:别的基础凭据不能顺手跟出去。
func TestDeriveEgressUserCarriesOnlyItsCredential(t *testing.T) {
	u := User{Code: "user_000001", UUID: "0e53ec27-4f42-48da-a473-6ada91959d35",
		SSPassword: "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=", SnellUserKey: "k"}
	d, err := DeriveEgressUser(u, ProtocolVLESSReality, 3, "seed")
	if err != nil || d.UUID == "" || d.UUID == u.UUID || d.SSPassword != "" || d.SnellUserKey != "" || d.Code != u.Code {
		t.Fatalf("VLESS 派生:%+v / %v", d, err)
	}
	d, err = DeriveEgressUser(u, ProtocolShadowsocks, 3, "seed")
	if err != nil || d.SSPassword == "" || d.UUID != "" {
		t.Fatalf("SS 派生:%+v / %v", d, err)
	}
	if _, err := DeriveEgressUser(User{Code: "user_000002"}, ProtocolVLESSReality, 3, "seed"); err == nil ||
		!strings.Contains(err.Error(), "UUID") {
		t.Fatalf("没有基础凭据时应报出缺哪一份:%v", err)
	}
}

// 「能不能开多出口」只有 MultiEgressBlock 一处:协议不支持与共享 psk 各给各的原因。
func TestMultiEgressBlock(t *testing.T) {
	if MultiEgressBlock(ProtocolVLESSReality, false) != "" || MultiEgressBlock(ProtocolShadowsocks, false) != "" {
		t.Fatal("VLESS 与 SS 能开多出口")
	}
	if r := MultiEgressBlock(ProtocolSnell, true); !strings.Contains(r, "共享凭据") && !strings.Contains(r, "不支持") {
		t.Fatalf("共享 Snell 应当被拦:%q", r)
	}
}

// 统一的客户端出站:Trojan 是 trojan + REALITY、没有 flow;Snell 的版本翻成客户端版本,共享时不带 userkey。
func TestClientOutboundProtocols(t *testing.T) {
	base := ChainOutbound{Server: "203.0.113.1", ServerPort: 443, UUID: "0e53ec27-4f42-48da-a473-6ada91959d35",
		RealityDest: "www.example.com", RealityPublicKey: "pbk", RealityShortID: "abcd"}
	tj := base
	tj.Protocol = ProtocolTrojan
	out, err := ClientOutbound(tj, "x")
	if err != nil || out.Type != "trojan" || out.Password != tj.UUID || out.UUID != "" || out.Flow != "" ||
		out.TLS == nil || out.TLS.Reality == nil {
		t.Fatalf("Trojan 出站:%+v / %v", out, err)
	}
	sn := ChainOutbound{Protocol: ProtocolSnell, Server: "203.0.113.1", ServerPort: 9000,
		SnellVersion: SnellVersion5, SnellPSK: "psk", SnellUserKey: "uk", SnellObfsMode: SnellObfsHTTP}
	out, err = ClientOutbound(sn, "x")
	if err != nil || out.Type != "snell" || out.Version != SnellClientVersion(SnellVersion5) || out.UserKey != "uk" ||
		out.ObfsMode != "http" {
		t.Fatalf("Snell v5 出站:%+v / %v", out, err)
	}
	sn.SnellShared, sn.SnellUserKey = true, ""
	out, err = ClientOutbound(sn, "x")
	if err != nil || out.UserKey != "" {
		t.Fatalf("共享 Snell 不该带 userkey:%+v / %v", out, err)
	}
	sn.SnellShared = false
	if _, err := ClientOutbound(sn, "x"); err == nil {
		t.Fatal("逐用户 Snell 缺 userkey 应报错")
	}
}
