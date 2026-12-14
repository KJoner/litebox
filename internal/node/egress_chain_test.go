package node

import (
	"errors"
	"strconv"
	"strings"
	"testing"

	"github.com/litebox/litebox/internal/billing"
	"github.com/litebox/litebox/internal/externalproxy"
	"github.com/litebox/litebox/internal/singbox"
)

// socksProxy 登记一条 SOCKS5 外部代理(文档地址段,不连任何东西)。
func socksProxy(t *testing.T, svc *Service, name string, port int) int64 {
	t.Helper()
	p, err := externalproxy.NewStore(svc.store.db, svc.store.cipher).Create(t.Context(), externalproxy.CreateParams{
		Name: name, Protocol: externalproxy.ProtocolSOCKS, Server: "192.0.2.10", Port: port,
		Params: externalproxy.Params{Username: "u", Password: "p-" + name}})
	if err != nil {
		t.Fatal(err)
	}
	return p.ID
}

// chainUserRows 是落地入站上属于某个链路代码的用户名(多出口时带 #出口)。
func chainUserRows(t *testing.T, svc *Service, nodeID int64, code string) map[string]string {
	t.Helper()
	cfg, err := svc.desiredConfig(t.Context(), nodeID)
	if err != nil {
		t.Fatalf("渲染落地: %v", err)
	}
	out := map[string]string{}
	for _, u := range cfg.Config.Inbounds[0].Users {
		if c, _, _, ok := billing.SplitEgressCounter(u.Name); ok && c == code {
			out[u.Name] = u.UUID
		} else if u.Name == code {
			out[u.Name] = u.UUID
		}
	}
	return out
}

func chainCodeOf(t *testing.T, svc *Service, inboundID int64) string {
	t.Helper()
	var code string
	if err := svc.store.db.QueryRow(`SELECT chain_code FROM node_inbounds WHERE id = ?`, inboundID).Scan(&code); err != nil {
		t.Fatal(err)
	}
	return code
}

// 链到多出口落地(v23.5):必须选它的一个出口;落地上那份链路凭据只挂在选定的出口上、按出口派生,
// 发起方出站里的凭据与之相同;换出口时旧出口那一份暂时保留;被选中的出口不能停用、落地不能改回固定出口。
func TestChainToMultiLandingPinsEgress(t *testing.T) {
	svc, host, landing := chainPair(t)
	ctx := t.Context()
	lin, hin := only(t, landing), only(t, host)
	ext := socksProxy(t, svc, "home-1", 10801)
	if _, err := svc.store.ApplyEgresses(ctx, lin.ID, singbox.EgressMulti, []EgressInput{
		{Kind: EgressDirect}, {Kind: EgressExternal, TargetExternalID: ext, SortOrder: 1}}); err != nil {
		t.Fatal(err)
	}
	egs, err := svc.store.Egresses(ctx, lin.ID)
	if err != nil || len(egs) != 2 {
		t.Fatalf("出口 = %v / %v", egs, err)
	}
	direct, home := egs[0], egs[1]

	if err := svc.store.SetChain(ctx, hin.ID, ChainTargetInbound, lin.ID); !errors.Is(err, ErrEgressPinRequired) {
		t.Fatalf("链到多出口落地不选出口应被拒:%v", err)
	}
	if err := svc.store.SetChainTarget(ctx, hin.ID, NextHop{Kind: ChainTargetInbound, ID: lin.ID, EgressID: 999}); !errors.Is(err, ErrEgressNotFound) {
		t.Fatalf("选一个不属于落地的出口应被拒:%v", err)
	}
	if err := svc.store.SetChainTarget(ctx, hin.ID, NextHop{Kind: ChainTargetInbound, ID: lin.ID, EgressID: home.ID}); err != nil {
		t.Fatal(err)
	}
	code := chainCodeOf(t, svc, hin.ID)
	rows := chainUserRows(t, svc, landing.ID, code)
	want := billing.EgressCounterName(code, lin.ID, home.ID)
	if len(rows) != 1 || rows[want] == "" {
		t.Fatalf("落地上的链路凭据应只挂在选定的出口上:%v", rows)
	}
	hostCfg, err := svc.desiredConfig(ctx, host.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(hostCfg.JSON), rows[want]) {
		t.Fatal("发起方出站里的凭据应等于落地上那个出口派生出的凭据")
	}
	base := reload(t, svc, host.ID)
	if strings.Contains(string(hostCfg.JSON), only(t, base).ChainUUID) {
		t.Fatal("发起方不该拿基础链路凭据去连多出口落地")
	}

	// 换到直连出口:旧出口那一份保留到发起方下发成功为止。
	if err := svc.store.SetChainTarget(ctx, hin.ID, NextHop{Kind: ChainTargetInbound, ID: lin.ID, EgressID: direct.ID}); err != nil {
		t.Fatal(err)
	}
	rows = chainUserRows(t, svc, landing.ID, code)
	if len(rows) != 2 || rows[want] == "" || rows[billing.EgressCounterName(code, lin.ID, direct.ID)] == "" {
		t.Fatalf("换出口后新旧两份都应在:%v", rows)
	}

	// 被选中的出口不能停用、不能删;落地不能改回固定出口。
	in := direct.input()
	in.Enabled = boolp(false)
	if _, err := svc.store.SaveEgresses(ctx, lin.ID, []EgressInput{in, home.input()}); !errors.Is(err, ErrEgressInUse) {
		t.Fatalf("停用被选中的出口应被拒:%v", err)
	}
	if _, err := svc.store.SaveEgresses(ctx, lin.ID, []EgressInput{home.input()}); !errors.Is(err, ErrEgressInUse) {
		t.Fatalf("删掉被选中的出口应被拒:%v", err)
	}
	if _, err := svc.store.ApplyEgresses(ctx, lin.ID, singbox.EgressFixed, []EgressInput{direct.input(), home.input()}); !errors.Is(err, ErrEgressInUse) {
		t.Fatalf("有人选了它的出口时改回固定出口应被拒:%v", err)
	}
}

// 已经有人链到一个固定出口入口时,不能把它切成多出口:那些链路没选出口,切过去就会被拒绝。
func TestSwitchToMultiBlockedByUnpinnedSources(t *testing.T) {
	svc, host, landing := chainPair(t)
	ctx := t.Context()
	lin, hin := only(t, landing), only(t, host)
	if err := svc.store.SetChain(ctx, hin.ID, ChainTargetInbound, lin.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.store.ApplyEgresses(ctx, lin.ID, singbox.EgressMulti, []EgressInput{{Kind: EgressDirect}}); !errors.Is(err, ErrMultiEgress) {
		t.Fatalf("有未选出口的链式发起方时切多出口应被拒:%v", err)
	}
}

// 配着固定出口(链式)的入口可以直接切到多出口(合并后的出口设置):不带选项时照旧拒绝;
// 带上 ReplaceFixedChain 时解除链式去向与切模式一起落库,原来的落地上那份链路凭据暂时保留到这台机器下发成功。
func TestReplaceFixedChainWithEgresses(t *testing.T) {
	svc, host, landing := chainPair(t)
	ctx := t.Context()
	lin, hin := only(t, landing), only(t, host)
	if err := svc.store.SetChain(ctx, hin.ID, ChainTargetInbound, lin.ID); err != nil {
		t.Fatal(err)
	}
	inputs := []EgressInput{{Kind: EgressDirect}}
	if _, err := svc.store.ApplyEgresses(ctx, hin.ID, singbox.EgressMulti, inputs); !errors.Is(err, ErrMultiEgress) {
		t.Fatalf("不带选项时配着链式出口的入口切多出口应被拒:%v", err)
	}
	effect, err := svc.store.ApplyEgressesWith(ctx, hin.ID, singbox.EgressMulti, inputs, ApplyEgressOptions{ReplaceFixedChain: true})
	if err != nil {
		t.Fatal(err)
	}
	if !effect.NeedsDeploy {
		t.Fatal("切到多出口要重新下发")
	}
	after, err := svc.store.GetInbound(ctx, hin.ID)
	if err != nil {
		t.Fatal(err)
	}
	if after.ChainTargetKind.Enabled() || after.EgressMode != singbox.EgressMulti {
		t.Fatalf("链式去向应已解除、模式应是多出口:kind=%q mode=%q", after.ChainTargetKind, after.EgressMode)
	}
	var holds int
	if err := svc.store.db.QueryRow(`SELECT COUNT(*) FROM chain_credential_holds WHERE source_id = ? AND landing_inbound_id = ?`,
		hin.ID, lin.ID).Scan(&holds); err != nil {
		t.Fatal(err)
	}
	if holds != 1 {
		t.Fatalf("原来的落地上的链路凭据要暂时保留到发起方下发成功,保留行 = %d", holds)
	}
	code := chainCodeOf(t, svc, hin.ID)
	if rows := chainUserRows(t, svc, landing.ID, code); len(rows) != 1 {
		t.Fatalf("保留期间落地上仍要有那份凭据:%v", rows)
	}
}

// 多出口入口的出口可以链到另一台机器的入口:出站凭据是这个入口自己的链路凭据,落地上有它;
// 落地反过来链回这个入口、并选了那个出口时是环,要拒绝;选直连出口不成环。
func TestMultiEgressChainsToInbound(t *testing.T) {
	svc, host, landing := chainPair(t)
	svc.users.(*stubUsers).users = []singbox.User{{Code: "user_000001", UUID: "0e53ec27-4f42-48da-a473-6ada91959d35"}}
	ctx := t.Context()
	lin, hin := only(t, landing), only(t, host)
	if _, err := svc.store.ApplyEgresses(ctx, hin.ID, singbox.EgressMulti, []EgressInput{
		{Kind: EgressDirect}, {Kind: EgressInbound, TargetInboundID: lin.ID, SortOrder: 1}}); err != nil {
		t.Fatal(err)
	}
	egs, err := svc.store.Egresses(ctx, hin.ID)
	if err != nil || len(egs) != 2 {
		t.Fatalf("出口 = %v / %v", egs, err)
	}
	direct, chained := egs[0], egs[1]
	if chained.TargetAddr.Mode == "" {
		t.Fatalf("链到入口的出口应记下地址选择:%+v", chained.TargetAddr)
	}
	code := chainCodeOf(t, svc, hin.ID)
	if code == "" {
		t.Fatal("加了链式出口应分配链路凭据")
	}
	rows := chainUserRows(t, svc, landing.ID, code)
	if len(rows) != 1 || rows[code] == "" {
		t.Fatalf("落地上应有这个入口的链路凭据:%v", rows)
	}
	hostCfg, err := svc.desiredConfig(ctx, host.ID)
	if err != nil {
		t.Fatal(err)
	}
	tag := "egress-" + strconv.FormatInt(chained.ID, 10)
	raw := string(hostCfg.JSON)
	if !strings.Contains(raw, `"tag": "`+tag+`"`) || !strings.Contains(raw, rows[code]) {
		t.Fatalf("链式出口的出站缺失或凭据不对:%s", raw)
	}

	if err := svc.store.SetChainTarget(ctx, lin.ID, NextHop{Kind: ChainTargetInbound, ID: hin.ID, EgressID: chained.ID}); !errors.Is(err, ErrChainLoop) {
		t.Fatalf("落地经多出口入口的链式出口绕回自己应判成环:%v", err)
	}
	if err := svc.store.SetChainTarget(ctx, lin.ID, NextHop{Kind: ChainTargetInbound, ID: hin.ID, EgressID: direct.ID}); err != nil {
		t.Fatalf("选直连出口不成环:%v", err)
	}

	// 删掉这个链式出口:落地上的凭据保留到这台机器下发成功为止。
	if _, err := svc.store.SaveEgresses(ctx, hin.ID, []EgressInput{direct.input()}); err != nil {
		t.Fatal(err)
	}
	if rows := chainUserRows(t, svc, landing.ID, code); len(rows) != 1 {
		t.Fatalf("删掉链式出口后旧终点上的凭据应暂时保留:%v", rows)
	}
}
