package node

import (
	"strings"
	"testing"

	"github.com/litebox/litebox/internal/singbox"
)

func ratePtr(v int) *int { return &v }

// 入口流量倍率:新建默认 1×,编辑时漏传保持原值;只有 1× 与非 1× 之间切换要下发(用户名要换成单独计数的写法),
// 非 1× 之间改数值不进配置。
func TestInboundTrafficRate(t *testing.T) {
	svc, n := newConfigStateFixture(t, singbox.User{Code: "user_000001", UUID: "0e53ec27-4f42-48da-a473-6ada91959d35"})
	ctx := t.Context()
	in := only(t, n)
	if in.TrafficRatePct != 100 {
		t.Fatalf("新建入口应默认 1×,得到 %d", in.TrafficRatePct)
	}
	base, err := svc.desiredConfig(ctx, n.ID)
	if err != nil {
		t.Fatal(err)
	}

	p := inboundParamsOf(in)
	p.TrafficRatePct = ratePtr(200)
	updated, effect, err := svc.store.UpdateInbound(ctx, in.ID, p)
	if err != nil {
		t.Fatal(err)
	}
	if updated.TrafficRatePct != 200 || !effect.NeedsDeploy {
		t.Fatalf("1× → 2× 要下发:rate=%d needsDeploy=%v", updated.TrafficRatePct, effect.NeedsDeploy)
	}
	if !strings.Contains(strings.Join(effect.Changes, ";"), "流量倍率 ×1 → ×2") {
		t.Errorf("审计要写出倍率变化:%v", effect.Changes)
	}
	cfg, err := svc.desiredConfig(ctx, n.ID)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.SHA256 == base.SHA256 || cfg.Config.Inbounds[0].Users[0].Name != "user_000001@"+itoa(in.ID) {
		t.Fatalf("2× 的入口应单独计数,用户名 = %q", cfg.Config.Inbounds[0].Users[0].Name)
	}

	// 2× → 0.5×:还是单独计数,配置不变、不用下发。
	p = inboundParamsOf(updated)
	p.TrafficRatePct = ratePtr(50)
	updated, effect, err = svc.store.UpdateInbound(ctx, in.ID, p)
	if err != nil {
		t.Fatal(err)
	}
	if updated.TrafficRatePct != 50 || effect.NeedsDeploy {
		t.Errorf("2× → 0.5× 不进配置:rate=%d needsDeploy=%v", updated.TrafficRatePct, effect.NeedsDeploy)
	}
	if again, _ := svc.desiredConfig(ctx, n.ID); again.SHA256 != cfg.SHA256 {
		t.Error("非 1× 之间改数值不该改变配置")
	}

	// 漏传(旧页面)保持原值,不是落回 1×。
	p = inboundParamsOf(updated)
	p.TrafficRatePct = nil
	if kept, _, err := svc.store.UpdateInbound(ctx, in.ID, p); err != nil || kept.TrafficRatePct != 50 {
		t.Errorf("漏传应保持原值:%v %+v", err, kept)
	}

	// 改回 1×:用户名恢复,配置回到原值。
	p.TrafficRatePct = ratePtr(100)
	if _, effect, err = svc.store.UpdateInbound(ctx, in.ID, p); err != nil || !effect.NeedsDeploy {
		t.Fatalf("改回 1× 要下发:%v %v", err, effect.NeedsDeploy)
	}
	if back, _ := svc.desiredConfig(ctx, n.ID); back.SHA256 != base.SHA256 {
		t.Error("改回 1× 之后配置应与原来逐字节相同")
	}

	// 范围:0× ~ 100×。
	for _, bad := range []int{-1, 10001} {
		p.TrafficRatePct = ratePtr(bad)
		if _, _, err := svc.store.UpdateInbound(ctx, in.ID, p); err == nil {
			t.Errorf("倍率 %d 应被拒绝", bad)
		}
	}
}

// Mieru 入口的倍率不进 mita 配置,改它不用下发。
func TestMieruInboundTrafficRate(t *testing.T) {
	store, _ := newTestStore(t)
	n, err := store.Create(t.Context(), defaultCreateParams())
	if err != nil {
		t.Fatal(err)
	}
	m, err := store.CreateMieruInbound(t.Context(), n.ID, MieruInboundParams{
		DisplayName: "m", ListenPortStart: 31000, ListenPortEnd: 31004, TrafficRatePct: ratePtr(10)})
	if err != nil {
		t.Fatal(err)
	}
	if m.TrafficRatePct != 10 {
		t.Fatalf("新建时给的倍率没写进去:%d", m.TrafficRatePct)
	}
	updated, effect, err := store.UpdateMieruInbound(t.Context(), m.ID, MieruInboundParams{
		DisplayName: "m", ListenPortStart: 31000, ListenPortEnd: 31004, TrafficRatePct: ratePtr(300)})
	if err != nil {
		t.Fatal(err)
	}
	if updated.TrafficRatePct != 300 || effect.NeedsDeploy {
		t.Errorf("Mieru 改倍率不用下发:rate=%d needsDeploy=%v", updated.TrafficRatePct, effect.NeedsDeploy)
	}
	kept, _, err := store.UpdateMieruInbound(t.Context(), m.ID, MieruInboundParams{
		DisplayName: "m", ListenPortStart: 31000, ListenPortEnd: 31004})
	if err != nil || kept.TrafficRatePct != 300 {
		t.Errorf("漏传应保持原值:%v %d", err, kept.TrafficRatePct)
	}
}
