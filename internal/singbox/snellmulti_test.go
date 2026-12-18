package singbox

import (
	"encoding/base64"
	"strings"
	"testing"

	"github.com/litebox/litebox/internal/billing"
)

// 逐用户凭据的 Snell 开多出口(v24 S4):v5 与 v6 都行。每个出口一份派生 userkey(与 GenerateSnellKey 同形状),
// 用户的基础 userkey 在这个入站上不再有效;共享 psk 的入口被拦下,原因单独写。
func TestSnellMultiEgressRender(t *testing.T) {
	for _, v := range []int{SnellVersion5, SnellVersion6} {
		p := snellParams()
		in := &p.Inbounds[0]
		in.SnellVersion, in.MultiEgress = v, true
		in.Egresses = []EgressParams{{ID: 1, Seed: "seed-d", Direct: true}, socksEgress(2, 7, 10800)}
		cfg, err := Render(p)
		if err != nil {
			t.Fatalf("v%d: %v", v, err)
		}
		got := cfg.Inbounds[0]
		if got.Type != "snell" || len(got.Users) != 4 {
			t.Fatalf("v%d 入站 = %+v", v, got)
		}
		seen := map[string]bool{}
		for _, u := range got.Users {
			code, inID, eg, ok := billing.SplitEgressCounter(u.Name)
			if !ok || inID != 1 || eg == 0 {
				t.Fatalf("用户名 %q 不是「代码@入站#出口」", u.Name)
			}
			raw, err := base64.RawURLEncoding.DecodeString(u.UserKey)
			if err != nil || len(raw) != SnellKeyBytes || seen[u.UserKey] ||
				u.UserKey == testSnellKey1 || u.UserKey == testSnellKey2 || u.UserKey == testSnellPSK {
				t.Fatalf("v%d %s 的 userkey %q 应当是派生的、不重复、与 psk 不同", v, u.Name, u.UserKey)
			}
			seen[u.UserKey] = true
			base := testSnellKey1
			if code == "user_000002" {
				base = testSnellKey2
			}
			seed := "seed-d"
			if eg == 2 {
				seed = in.Egresses[1].Seed
			}
			d, err := DeriveEgressUser(User{Code: code, SnellUserKey: base}, ProtocolSnell, 1, seed)
			if err != nil || d.SnellUserKey != u.UserKey {
				t.Fatalf("%s 的派生对不上", u.Name)
			}
		}
		if err := AssertChainRouted(cfg); err != nil {
			t.Fatal(err)
		}
	}

	// 共享 psk:没有逐用户身份,按凭据分不出出口。
	p := snellParams()
	in := &p.Inbounds[0]
	in.SnellVersion, in.SnellPSK, in.SnellSharedPSK, in.Users = SnellVersion5, testSnellPSKV5, true, nil
	in.MultiEgress = true
	in.Egresses = []EgressParams{{ID: 1, Seed: "seed-d", Direct: true}}
	if _, err := Render(p); err == nil || !strings.Contains(err.Error(), "共享凭据") {
		t.Fatalf("共享 Snell 开多出口应被拒并说明原因:%v", err)
	}
}
