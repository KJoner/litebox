package singbox

import (
	"testing"

	"github.com/litebox/litebox/internal/billing"
)

// Trojan + REALITY 开多出口(v24 S3):每个出口一份派生 UUID 当 password,基础 UUID 在这个入站上不再有效,
// 与 VLESS 走同一套 auth_user 分流与兜底拒绝。
func TestTrojanMultiEgressRender(t *testing.T) {
	tj := v3Params().Inbounds[0]
	tj.ID, tj.Tag, tj.Protocol, tj.MultiEgress = 21, "in-21", ProtocolTrojan, true
	tj.Egresses = []EgressParams{{ID: 1, Seed: "seed-d", Direct: true}, socksEgress(2, 7, 10800)}
	p := NodeParams{APIPort: 28080, Inbounds: []InboundParams{tj}}
	cfg, err := Render(p)
	if err != nil {
		t.Fatal(err)
	}
	in := cfg.Inbounds[0]
	if in.Type != "trojan" || in.TLS == nil || !in.TLS.Reality.Enabled {
		t.Fatalf("入站 = %+v", in)
	}
	if len(in.Users) != 2*2 {
		t.Fatalf("用户行 %d,应为 4", len(in.Users))
	}
	base := map[string]bool{}
	for _, u := range tj.Users {
		base[u.UUID] = true
	}
	seen := map[string]bool{}
	for _, u := range in.Users {
		code, inID, eg, ok := billing.SplitEgressCounter(u.Name)
		if !ok || inID != 21 || eg == 0 {
			t.Fatalf("用户名 %q 不是「代码@入站#出口」", u.Name)
		}
		if u.UUID != "" || u.Flow != "" || ValidateUUID(u.Password) != nil || base[u.Password] || seen[u.Password] {
			t.Fatalf("Trojan 多出口用户 %q 的 password %q 应当是派生的、不重复的 UUID", u.Name, u.Password)
		}
		seen[u.Password] = true
		// 与订阅、拨测同一个派生函数:按用户代码找回基础凭据再派生一遍,必须对得上。
		var bu User
		for _, x := range tj.Users {
			if x.Code == code {
				bu = x
			}
		}
		var seed string
		for _, e := range tj.Egresses {
			if e.ID == eg {
				seed = e.Seed
			}
		}
		d, err := DeriveEgressUser(bu, ProtocolTrojan, 21, seed)
		if err != nil || d.UUID != u.Password {
			t.Fatalf("%s 的派生对不上:%v / %v", u.Name, d.UUID, err)
		}
	}
	if err := AssertChainRouted(cfg); err != nil {
		t.Fatal(err)
	}
}

// Trojan 当链式落地:发起方的出站是 trojan + REALITY,password 是链路 UUID,没有 flow。
func TestTrojanChainOutbound(t *testing.T) {
	c := ChainOutbound{Protocol: ProtocolTrojan, Server: "198.51.100.5", ServerPort: 443,
		UUID: "0e53ec27-4f42-48da-a473-6ada91959d35", RealityDest: "www.example.com",
		RealityPublicKey: "jNXHt1yRo0vDuchQlIP6Z0ZvjT3KtzVI-T4E7RoLJS0", RealityShortID: "abcd1234"}
	vless := v3Params().Inbounds[0]
	vless.Chain = &c
	cfg, err := Render(NodeParams{APIPort: 28080, Inbounds: []InboundParams{vless}})
	if err != nil {
		t.Fatal(err)
	}
	var out *Outbound
	for i := range cfg.Outbounds {
		if cfg.Outbounds[i].Type == "trojan" {
			out = &cfg.Outbounds[i]
		}
	}
	if out == nil || out.Password != c.UUID || out.UUID != "" || out.Flow != "" || out.TLS == nil ||
		out.TLS.Reality == nil || out.TLS.Reality.PublicKey != c.RealityPublicKey || out.TLS.ServerName != c.RealityDest {
		t.Fatalf("链式出站 = %+v", out)
	}
}
