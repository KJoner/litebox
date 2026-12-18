package node

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/litebox/litebox/internal/externalproxy"
	"github.com/litebox/litebox/internal/singbox"
)

func boolp(v bool) *bool { return &v }

// 多出口(v23.5)从保存到渲染:出口列表按 id 增量保存、种子不变;切到多出口之后配置里每个出口一组用户
// 与一条 auth_user 规则,最后一条拒绝;外部代理的出站按 id 共用;改外部代理的认证不改客户端凭据。
func TestMultiEgressSaveAndRender(t *testing.T) {
	svc, n := newConfigStateFixture(t,
		singbox.User{Code: "user_000001", UUID: "0e53ec27-4f42-48da-a473-6ada91959d35"},
		singbox.User{Code: "user_000002", UUID: "1e53ec27-4f42-48da-a473-6ada91959d35"})
	ctx := t.Context()
	in := only(t, n)
	proxies := externalproxy.NewStore(svc.store.db, svc.store.cipher)
	var exts []int64
	for i := 1; i <= 3; i++ {
		p, err := proxies.Create(ctx, externalproxy.CreateParams{Name: fmt.Sprintf("home-%d", i),
			Protocol: externalproxy.ProtocolSOCKS, Server: "192.0.2.10", Port: 10800 + i,
			Params: externalproxy.Params{Username: "u", Password: fmt.Sprintf("p%d", i)}})
		if err != nil {
			t.Fatal(err)
		}
		exts = append(exts, p.ID)
	}

	// 切多出口之前要先有出口。
	if err := svc.store.SetEgressMode(ctx, in.ID, singbox.EgressMulti); !errors.Is(err, ErrMultiEgress) {
		t.Fatalf("一个出口都没有时切多出口应被拒:%v", err)
	}
	inputs := []EgressInput{{Kind: EgressDirect}}
	for i, x := range exts {
		inputs = append(inputs, EgressInput{Kind: EgressExternal, TargetExternalID: x, SortOrder: i + 1})
	}
	effect, err := svc.store.ApplyEgresses(ctx, in.ID, singbox.EgressMulti, inputs)
	if err != nil {
		t.Fatal(err)
	}
	if !effect.NeedsDeploy || len(effect.Created) != 4 {
		t.Fatalf("effect = %+v", effect)
	}
	list, err := svc.store.Egresses(ctx, in.ID)
	if err != nil {
		t.Fatal(err)
	}
	seeds := map[int64]string{}
	for _, e := range list {
		if e.Seed == "" {
			t.Fatal("出口没有凭据种子")
		}
		seeds[e.ID] = e.Seed
	}

	cfg, err := svc.desiredConfig(ctx, n.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got := len(cfg.Config.Inbounds[0].Users); got != 8 {
		t.Fatalf("2 个用户 × 4 个出口 = 8 行,得到 %d", got)
	}
	rules := cfg.Config.Route.Rules
	if last := rules[len(rules)-1]; last.Action != singbox.RouteActionReject {
		t.Fatalf("最后一条应是拒绝:%+v", last)
	}
	raw := string(cfg.JSON)
	if !strings.Contains(raw, `"type": "socks"`) || !strings.Contains(raw, "egress-ext-") {
		t.Fatalf("外部代理出站没有按 id 共用:%s", raw)
	}

	// 外部代理换认证:节点配置里的上游认证变了,入站用户(客户端凭据)一个字不变。
	usersBefore := fmt.Sprint(cfg.Config.Inbounds[0].Users)
	if _, err := proxies.ReplaceDefinition(ctx, exts[0], externalproxy.ProtocolSOCKS, "192.0.2.10", 10801,
		externalproxy.Params{Username: "u", Password: "rotated"}, ""); err != nil {
		t.Fatal(err)
	}
	cfg2, err := svc.desiredConfig(ctx, n.ID)
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(cfg2.Config.Inbounds[0].Users) != usersBefore {
		t.Fatal("换上游认证不该改客户端凭据")
	}
	if !strings.Contains(string(cfg2.JSON), "rotated") {
		t.Fatal("节点配置里应换成新的上游认证")
	}

	// 再保存一次(改名、停用一个),种子不变;删掉一个出口只删那一行。
	list[1].DisplayName = "家宽一号"
	next := []EgressInput{}
	for i, e := range list {
		x := e.input()
		if i == 2 {
			x.Enabled = boolp(false)
		}
		if i == 3 {
			continue
		}
		next = append(next, x)
	}
	effect, err = svc.store.ApplyEgresses(ctx, in.ID, "", next)
	if err != nil {
		t.Fatal(err)
	}
	if !effect.NeedsDeploy || !effect.SubscriptionChanged {
		t.Fatalf("停用与删除要下发、改名影响订阅:%+v", effect)
	}
	again, _ := svc.store.Egresses(ctx, in.ID)
	if len(again) != 3 {
		t.Fatalf("删掉一个之后 = %d", len(again))
	}
	for _, e := range again {
		if seeds[e.ID] != e.Seed {
			t.Fatal("保存出口列表改了凭据种子")
		}
	}
	cfg3, _ := svc.desiredConfig(ctx, n.ID)
	if got := len(cfg3.Config.Inbounds[0].Users); got != 4 {
		t.Fatalf("2 个启用出口 × 2 个用户 = 4,得到 %d", got)
	}

	// 多出口入口不能再设固定链式出口;重复的去向、范围外的外部代理都拒绝。
	if err := svc.store.SetChain(ctx, in.ID, ChainTargetExternal, exts[1]); !errors.Is(err, ErrMultiEgress) {
		t.Fatalf("多出口入口设链式出口应被拒:%v", err)
	}
	dup := append(next, EgressInput{Kind: EgressDirect})
	if _, err := svc.store.SaveEgresses(ctx, in.ID, dup); !errors.Is(err, ErrMultiEgress) {
		t.Fatalf("两个直连出口应被拒:%v", err)
	}
	other, err := svc.store.Create(ctx, func() CreateParams {
		p := defaultCreateParams()
		p.Name, p.Host = "other", "192.0.2.99"
		return p
	}())
	if err != nil {
		t.Fatal(err)
	}
	if err := proxies.SetNodeScope(ctx, exts[2], []int64{other.ID}); err != nil {
		t.Fatal(err)
	}
	scoped := append(next, EgressInput{Kind: EgressExternal, TargetExternalID: exts[2]})
	if _, err := svc.store.SaveEgresses(ctx, in.ID, scoped); !errors.Is(err, externalproxy.ErrOutOfScope) {
		t.Fatalf("范围外的外部代理应被拒:%v", err)
	}

	// 改回固定出口:列表留着,配置回到原来的样子。
	if _, err := svc.store.ApplyEgresses(ctx, in.ID, singbox.EgressFixed, next); err != nil {
		t.Fatal(err)
	}
	fixed, err := svc.desiredConfig(ctx, n.ID)
	if err != nil {
		t.Fatal(err)
	}
	if fixed.Config.Route != nil || len(fixed.Config.Inbounds[0].Users) != 2 {
		t.Fatalf("改回固定出口之后应没有路由段、两个用户:%+v", fixed.Config.Route)
	}
}

// 不支持多出口的协议不能切过去。
func TestMultiEgressProtocolGate(t *testing.T) {
	svc, n := newConfigStateFixture(t, singbox.User{Code: "user_000001", UUID: "0e53ec27-4f42-48da-a473-6ada91959d35"})
	in := only(t, n)
	if err := svc.store.checkEgressMode(t.Context(), in, singbox.ProtocolSnell, true, singbox.EgressMulti); !errors.Is(err, ErrMultiEgress) {
		t.Fatalf("共享凭据的 Snell 开多出口应被拒(没有逐用户身份):%v", err)
	}
}
