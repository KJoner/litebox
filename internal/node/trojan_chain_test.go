package node

import (
	"testing"

	"github.com/litebox/litebox/internal/billing"
	"github.com/litebox/litebox/internal/singbox"
)

// trojanPasswords 是落地 Trojan 入站上属于某个链路代码的那几行(名字 → password)。
func trojanPasswords(t *testing.T, svc *Service, nodeID int64, code string) map[string]string {
	t.Helper()
	cfg, err := svc.desiredConfig(t.Context(), nodeID)
	if err != nil {
		t.Fatalf("渲染落地: %v", err)
	}
	in := cfg.Config.Inbounds[0]
	if in.Type != "trojan" {
		t.Fatalf("落地入站类型 %q", in.Type)
	}
	out := map[string]string{}
	for _, u := range in.Users {
		if c, _, _, ok := billing.SplitEgressCounter(u.Name); (ok && c == code) || u.Name == code {
			out[u.Name] = u.Password
		}
	}
	return out
}

// hostChainOutbound 是发起方配置里那条链式出站。
func hostChainOutbound(t *testing.T, svc *Service, nodeID int64) singbox.Outbound {
	t.Helper()
	cfg, err := svc.desiredConfig(t.Context(), nodeID)
	if err != nil {
		t.Fatalf("渲染发起方: %v", err)
	}
	for _, o := range cfg.Config.Outbounds {
		if o.Type == "trojan" {
			return o
		}
	}
	t.Fatalf("发起方没有 trojan 出站:%+v", cfg.Config.Outbounds)
	return singbox.Outbound{}
}

// Trojan + REALITY 当链式落地(v24 S3):发起方的出站是 trojan + REALITY、password 是链路 UUID;
// 落地的 Trojan 入站上多一行链路凭据,password 与之相同。
func TestTrojanLandsChain(t *testing.T) {
	svc, host, landing := chainPair(t)
	ctx := t.Context()
	lin, hin := only(t, landing), only(t, host)
	if _, err := svc.store.db.Exec(`UPDATE node_inbounds SET protocol = 'TROJAN', deployed_protocol = 'TROJAN' WHERE id = ?`,
		lin.ID); err != nil {
		t.Fatal(err)
	}
	if err := svc.store.SetChain(ctx, hin.ID, ChainTargetInbound, lin.ID); err != nil {
		t.Fatalf("Trojan 落地应当可以链:%v", err)
	}
	code := chainCodeOf(t, svc, hin.ID)
	rows := trojanPasswords(t, svc, landing.ID, code)
	out := hostChainOutbound(t, svc, host.ID)
	if len(rows) != 1 || rows[code] == "" || out.Password != rows[code] || out.UUID != "" || out.Flow != "" ||
		out.TLS == nil || out.TLS.Reality == nil {
		t.Fatalf("落地链路凭据 %v,发起方出站 %+v", rows, out)
	}
}

// 链到多出口的 Trojan 落地:凭据按选定的出口派生,两边各算一遍对得上。
func TestTrojanMultiLandingPinsEgress(t *testing.T) {
	svc, host, landing := chainPair(t)
	ctx := t.Context()
	lin, hin := only(t, landing), only(t, host)
	if _, err := svc.store.db.Exec(`UPDATE node_inbounds SET protocol = 'TROJAN', deployed_protocol = 'TROJAN' WHERE id = ?`,
		lin.ID); err != nil {
		t.Fatal(err)
	}
	ext := socksProxy(t, svc, "home-1", 10801)
	if _, err := svc.store.ApplyEgresses(ctx, lin.ID, singbox.EgressMulti, []EgressInput{
		{Kind: EgressDirect}, {Kind: EgressExternal, TargetExternalID: ext, SortOrder: 1}}); err != nil {
		t.Fatal(err)
	}
	egs, err := svc.store.Egresses(ctx, lin.ID)
	if err != nil || len(egs) != 2 {
		t.Fatalf("出口 = %v / %v", egs, err)
	}
	if err := svc.store.SetChainTarget(ctx, hin.ID, NextHop{Kind: ChainTargetInbound, ID: lin.ID, EgressID: egs[1].ID}); err != nil {
		t.Fatal(err)
	}
	code := chainCodeOf(t, svc, hin.ID)
	rows := trojanPasswords(t, svc, landing.ID, code)
	want := billing.EgressCounterName(code, lin.ID, egs[1].ID)
	out := hostChainOutbound(t, svc, host.ID)
	if len(rows) != 1 || rows[want] == "" || out.Password != rows[want] {
		t.Fatalf("落地 %v,发起方 password %q", rows, out.Password)
	}
	if out.Password == only(t, reload(t, svc, host.ID)).ChainUUID {
		t.Fatal("发起方不该拿基础链路凭据去连多出口落地")
	}
}
