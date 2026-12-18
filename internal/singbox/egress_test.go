package singbox

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/litebox/litebox/internal/billing"
)

// socksEgress 是一个指向外部 SOCKS5 的出口(按外部代理 id 共用出站)。
func socksEgress(id, extID int64, port int) EgressParams {
	return EgressParams{
		ID: id, Seed: "seed-" + string(rune('a'+id)),
		ShareKey: ExternalEgressShareKey(extID),
		Chain: &ChainOutbound{Prebuilt: &Outbound{
			Type: "socks", Server: "10.0.0.1", ServerPort: port, Version: "5",
			Username: "u", Password: "p",
		}},
	}
}

// multiParams:一个 VLESS 入站 + 一个 SS2022 入站,都开多出口,共用同一个外部代理出口。
func multiParams() NodeParams {
	vless := v3Params().Inbounds[0]
	vless.ID, vless.Tag, vless.MultiEgress = 11, "in-11", true
	vless.Egresses = []EgressParams{
		{ID: 3, Seed: "seed-direct", Direct: true},
		socksEgress(5, 7, 10800),
		socksEgress(4, 8, 10801),
	}
	ss := ssParams().Inbounds[0]
	ss.ID, ss.Tag, ss.ListenPort, ss.MultiEgress = 12, "in-12", 8388, true
	ss.SSMethod = SSMethodAES128GCM
	ss.Egresses = []EgressParams{socksEgress(9, 7, 10800), {ID: 10, Seed: "seed-d2", Direct: true}}
	return NodeParams{APIPort: 28080, Inbounds: []InboundParams{vless, ss}}
}

func TestMultiEgressRender(t *testing.T) {
	cfg, err := Render(multiParams())
	if err != nil {
		t.Fatal(err)
	}
	// 每个入站:用户数 × 出口数,名字「代码@入站#出口」。
	if got := len(cfg.Inbounds[0].Users); got != 2*3 {
		t.Fatalf("VLESS 多出口入站有 %d 个用户行,应为 6", got)
	}
	if got := len(cfg.Inbounds[1].Users); got != 2*2 {
		t.Fatalf("SS 多出口入站有 %d 个用户行,应为 4", got)
	}
	seenUUID := map[string]bool{}
	for _, u := range cfg.Inbounds[0].Users {
		code, inID, eg, ok := billing.SplitEgressCounter(u.Name)
		if !ok || inID != 11 || eg == 0 || !strings.HasPrefix(code, "user_") {
			t.Fatalf("用户名 %q 不是「代码@入站#出口」", u.Name)
		}
		if u.UUID == "0e53ec27-4f42-48da-a473-6ada91959d35" || u.UUID == "1a2b3c4d-5e6f-4a8b-9c0d-1e2f3a4b5c6d" {
			t.Fatalf("多出口入站上出现了用户的基础 UUID:基础凭据不该在这里有效")
		}
		if err := ValidateUUID(u.UUID); err != nil || seenUUID[u.UUID] {
			t.Fatalf("派生 UUID %q 非法或重复: %v", u.UUID, err)
		}
		seenUUID[u.UUID] = true
	}
	// 外部代理出口按 id 共用:两个入站都引用外部代理 7,只生成一份 egress-ext-7。
	count := map[string]int{}
	for _, o := range cfg.Outbounds {
		count[o.Tag]++
	}
	if count["egress-ext-7"] != 1 || count["egress-ext-8"] != 1 || count["direct"] != 1 {
		t.Fatalf("出站去重不对:%v", count)
	}
	// 每个多出口入站最后一条是 reject,前面每个出口一条 auth_user 规则。
	if cfg.Route == nil || cfg.Route.Final != OutboundTag {
		t.Fatalf("route = %+v", cfg.Route)
	}
	var rejects []string
	for _, r := range cfg.Route.Rules {
		if r.Action == RouteActionReject {
			rejects = append(rejects, r.Inbound[0])
		}
	}
	if strings.Join(rejects, ",") != "in-11,in-12" {
		t.Fatalf("兜底拒绝规则 = %v", rejects)
	}
	// stats.users 正好是全部计量名字。
	if len(cfg.Experimental.V2RayAPI.Stats.Users) != 10 {
		t.Fatalf("stats.users = %v", cfg.Experimental.V2RayAPI.Stats.Users)
	}
	raw, _ := json.Marshal(cfg.Route)
	if !strings.Contains(string(raw), `"auth_user":["user_000001@11#3","user_000002@11#3"],"outbound":"direct"`) {
		t.Fatalf("规则形状不对:%s", raw)
	}
}

// 派生凭据只取决于基础凭据、种子与入站 id —— 出口改目标、外部代理换地址都不改它。
func TestDeriveEgressUserStable(t *testing.T) {
	u := User{Code: "user_000001", UUID: "0e53ec27-4f42-48da-a473-6ada91959d35", SSPassword: testUserKey}
	a, err := DeriveEgressUser(u, ProtocolVLESSReality, 11, "s1")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := DeriveEgressUser(u, ProtocolVLESSReality, 11, "s1")
	if a.UUID != b.UUID {
		t.Fatal("同样的输入派生出不同的 UUID")
	}
	for _, other := range []struct {
		in   int64
		seed string
	}{{12, "s1"}, {11, "s2"}} {
		c, _ := DeriveEgressUser(u, ProtocolVLESSReality, other.in, other.seed)
		if c.UUID == a.UUID {
			t.Fatalf("入站 %d / 种子 %s 派生出了同一个 UUID", other.in, other.seed)
		}
	}
	u2 := u
	u2.UUID = "1a2b3c4d-5e6f-4a8b-9c0d-1e2f3a4b5c6d"
	if c, _ := DeriveEgressUser(u2, ProtocolVLESSReality, 11, "s1"); c.UUID == a.UUID {
		t.Fatal("基础 UUID 换了,派生的却没变 —— 重置凭据收不回多出口上的那几份")
	}
	ss, err := DeriveEgressUser(u, ProtocolShadowsocks, 11, "s1")
	if err != nil || ValidateSSKey(ss.SSPassword) != nil || ss.SSPassword == u.SSPassword {
		t.Fatalf("SS 派生密钥 %q 不对: %v", ss.SSPassword, err)
	}
	if _, err := DeriveEgressUser(u, ProtocolVLESSReality, 11, ""); !errors.Is(err, ErrEgressSeed) {
		t.Fatalf("没有种子应当报 ErrEgressSeed,实际 %v", err)
	}
}

// 不计流量的多出口入站:名字必须留着(auth_user 要靠它分流),但不进 stats.users。
func TestMultiEgressUnmeteredKeepsRoutingNames(t *testing.T) {
	p := multiParams()
	p.Inbounds[0].Unmetered = true
	cfg, err := Render(p)
	if err != nil {
		t.Fatal(err)
	}
	for _, u := range cfg.Inbounds[0].Users {
		if !IsRouteOnlyName(u.Name) {
			t.Fatalf("不计流量入站的名字 %q 没有只用于路由的前缀", u.Name)
		}
	}
	for _, name := range cfg.Experimental.V2RayAPI.Stats.Users {
		if strings.Contains(name, "@11#") {
			t.Fatalf("不计流量入站的名字 %q 进了 stats.users", name)
		}
	}
	if !UnmeteredOf(cfg.Inbounds[0]) || UnmeteredOf(cfg.Inbounds[1]) {
		t.Fatal("UnmeteredOf 判错")
	}
	// 拆回用户代码时去掉前缀。
	if code, _, eg, ok := billing.SplitEgressCounter(cfg.Inbounds[0].Users[0].Name); !ok || code != "user_000001" || eg == 0 {
		t.Fatalf("拆名字 = %q %d %v", code, eg, ok)
	}
}

// 传统 AEAD 的 SS 多出口:password 就是派生出来的那一串,顶层仍是谁都没拿到过的空闲口令。
func TestMultiEgressLegacyShadowsocks(t *testing.T) {
	p := multiParams()
	p.Inbounds[1].SSMethod = SSMethodLegacyAES128GCM
	cfg, err := Render(p)
	if err != nil {
		t.Fatal(err)
	}
	in := cfg.Inbounds[1]
	idle, _ := SSLegacyIdlePassword(testServerKey)
	if in.Password != idle {
		t.Fatal("传统 AEAD 的顶层 password 不是空闲口令")
	}
	seen := map[string]bool{}
	for _, u := range in.Users {
		if u.Password == testUserKey || u.Password == testUserKey2 || seen[u.Password] {
			t.Fatalf("传统 AEAD 多出口的 password %q 是基础密钥或重复", u.Password)
		}
		seen[u.Password] = true
	}
}

// 链路凭据只在它选定的出口上出现一次、凭据原样;没选或选了不存在的出口时不渲染。
func TestMultiEgressLinkUsers(t *testing.T) {
	p := multiParams()
	p.Inbounds[0].Users = append(p.Inbounds[0].Users,
		User{Code: "chain_000003", UUID: "22222222-3333-4444-8555-666666666666", Link: true, EgressID: 5},
		User{Code: "chain_000004", UUID: "33333333-3333-4444-8555-666666666666", Link: true},
	)
	cfg, err := Render(p)
	if err != nil {
		t.Fatal(err)
	}
	var links []InboundUser
	for _, u := range cfg.Inbounds[0].Users {
		if strings.HasPrefix(u.Name, "chain_") {
			links = append(links, u)
		}
	}
	want, _ := ChainEgressCredential(User{Code: "chain_000003", UUID: "22222222-3333-4444-8555-666666666666"},
		ProtocolVLESSReality, 11, "seed-"+string(rune('a'+5)))
	if len(links) != 1 || links[0].Name != "chain_000003@11#5" || links[0].UUID != want.UUID {
		t.Fatalf("链路凭据 = %+v,应为派生的 %s", links, want.UUID)
	}

	// 同一个发起方经两个出口链到这里:两行,凭据不同。
	p = multiParams()
	p.Inbounds[0].Users = append(p.Inbounds[0].Users,
		User{Code: "chain_000003", UUID: "22222222-3333-4444-8555-666666666666", Link: true, EgressID: 3},
		User{Code: "chain_000003", UUID: "22222222-3333-4444-8555-666666666666", Link: true, EgressID: 5},
	)
	cfg, err = Render(p)
	if err != nil {
		t.Fatal(err)
	}
	links = links[:0]
	for _, u := range cfg.Inbounds[0].Users {
		if strings.HasPrefix(u.Name, "chain_") {
			links = append(links, u)
		}
	}
	if len(links) != 2 || links[0].UUID == links[1].UUID {
		t.Fatalf("两个出口的链路凭据 = %+v", links)
	}
}

// 路由断言:多出口入站少了兜底规则、名字没被认领、兜底排在前面,都要拦下。
func TestAssertEgressRouted(t *testing.T) {
	base, err := Render(multiParams())
	if err != nil {
		t.Fatal(err)
	}
	clone := func() Config {
		var c Config
		raw, _ := json.Marshal(base)
		_ = json.Unmarshal(raw, &c)
		return c
	}
	cases := map[string]func(*Config){
		"缺兜底拒绝": func(c *Config) {
			rules := c.Route.Rules[:0]
			for _, r := range c.Route.Rules {
				if !(r.Action == RouteActionReject && r.Inbound[0] == "in-11") {
					rules = append(rules, r)
				}
			}
			c.Route.Rules = rules
		},
		"名字没被认领": func(c *Config) { c.Route.Rules[0].AuthUser = c.Route.Rules[0].AuthUser[:1] },
		"兜底排在前面": func(c *Config) {
			r := c.Route.Rules
			r[0], r[3] = r[3], r[0]
		},
		"规则里有不存在的名字": func(c *Config) {
			c.Route.Rules[0].AuthUser = append(c.Route.Rules[0].AuthUser, "user_000009@11#3")
		},
		"出口出站没人用": func(c *Config) {
			c.Outbounds = append(c.Outbounds, Outbound{Type: "socks", Tag: "egress-ext-99"})
		},
		"多出口入站上还有固定规则": func(c *Config) {
			c.Route.Rules = append([]RouteRule{{Inbound: []string{"in-11"}, Outbound: "direct"}}, c.Route.Rules...)
		},
	}
	if err := AssertChainRouted(clone()); err != nil {
		t.Fatalf("原样配置被判错: %v", err)
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			c := clone()
			mutate(&c)
			if err := AssertChainRouted(c); !errors.Is(err, ErrChainNotRouted) {
				t.Fatalf("应当被拦下,实际 %v", err)
			}
		})
	}
}

// 没有任何用户的多出口入站:只剩兜底拒绝,照样能渲染(谁都连不上,而不是退回直连)。
func TestMultiEgressWithoutUsers(t *testing.T) {
	p := multiParams()
	p.Inbounds[0].Users = nil
	cfg, err := Render(p)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range cfg.Route.Rules {
		if len(r.AuthUser) > 0 && r.Inbound[0] == "in-11" {
			t.Fatalf("没有用户的入站不该有出口规则:%+v", r)
		}
	}
}

// 加一个出口不是「凭据更换」:比对只报出口增减,用户差异为空。
func TestDiffAddingEgressIsNotCredentialReset(t *testing.T) {
	p := multiParams()
	old, err := Render(p)
	if err != nil {
		t.Fatal(err)
	}
	p.Inbounds[0].Egresses = append(p.Inbounds[0].Egresses, socksEgress(6, 9, 10802))
	cur, err := Render(p)
	if err != nil {
		t.Fatal(err)
	}
	d := Compare(old, cur)
	if !d.Changed || !d.Users.Empty() {
		t.Fatalf("加出口的比对 = %+v", d)
	}
	if !strings.Contains(d.Summary, "新增出口 6") {
		t.Fatalf("比对里没有出口增减:%s", d.Summary)
	}
	// 外部代理换认证:凭据不变,比对说「出站参数变了」。
	p2 := multiParams()
	p2.Inbounds[0].Egresses[1].Chain.Prebuilt.Password = "changed"
	p2.Inbounds[1].Egresses[0].Chain.Prebuilt.Password = "changed"
	cur2, err := Render(p2)
	if err != nil {
		t.Fatal(err)
	}
	d2 := Compare(old, cur2)
	if !d2.Users.Empty() || !strings.Contains(d2.Summary, "出站参数变了") {
		t.Fatalf("换认证的比对 = %+v", d2)
	}
	// 固定 → 多出口要说出来。
	fixed := v3Params()
	fixed.Inbounds[0].ID, fixed.Inbounds[0].Tag = 11, "in-11"
	fr, _ := Render(fixed)
	if d3 := Compare(fr, old); !strings.Contains(d3.Summary, "改为多出口") {
		t.Fatalf("模式切换没出现在比对里:%s", d3.Summary)
	}
}

func TestMultiEgressValidation(t *testing.T) {
	bad := map[string]func(*NodeParams){
		"共享凭据的 Snell 不能多出口": func(p *NodeParams) {
			in := &p.Inbounds[0]
			in.Protocol, in.SnellVersion, in.SnellPSK, in.SnellSharedPSK = ProtocolSnell, SnellVersion5, testSnellPSKV5, true
		},
		"没有种子":     func(p *NodeParams) { p.Inbounds[0].Egresses[0].Seed = "" },
		"出口 id 重复": func(p *NodeParams) { p.Inbounds[0].Egresses[1].ID = 3 },
		"多出口又有固定链式": func(p *NodeParams) {
			p.Inbounds[0].Chain = &ChainOutbound{Protocol: ProtocolShadowsocks}
		},
		"共用出站参数不一致": func(p *NodeParams) { p.Inbounds[1].Egresses[0].Chain.Prebuilt.ServerPort = 1 },
	}
	for name, mutate := range bad {
		t.Run(name, func(t *testing.T) {
			p := multiParams()
			mutate(&p)
			if _, err := Render(p); err == nil {
				t.Fatal("应当失败")
			}
		})
	}
}
