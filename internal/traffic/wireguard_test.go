package traffic

import (
	"testing"
	"time"

	"github.com/litebox/litebox/internal/billing"
	"github.com/litebox/litebox/internal/v2rayapi"
)

// WireGuard 入口的人没有 user>>> 计数器,流量在逐 peer 的出站计数器里;别的出站(链式、direct)与只用于路由的
// peer(拨测、不计流量)一律不认 —— 它们要么是同一批字节的另一种切法,要么本来就不该入账。
func TestParseWireGuardCounterName(t *testing.T) {
	for name, want := range map[string]string{
		"outbound>>>wg:user_000001@5>>>traffic>>>uplink":     "user_000001@5",
		"outbound>>>wg:user_000001@5#3>>>traffic>>>downlink": "user_000001@5#3",
		"outbound>>>wg:chain_000002@5>>>traffic>>>uplink":    "chain_000002@5",
	} {
		key, ok := v2rayapi.ParseCounterName(name)
		if !ok || key.UserCode != want {
			t.Errorf("%q → %+v(%v),期望 %q", name, key, ok, want)
		}
	}
	for _, name := range []string{
		"outbound>>>direct>>>traffic>>>uplink",
		"outbound>>>chain-out-5>>>traffic>>>uplink",
		"outbound>>>wg:~probe_000000@5>>>traffic>>>uplink",
		"outbound>>>wg:>>>traffic>>>uplink",
	} {
		if _, ok := v2rayapi.ParseCounterName(name); ok {
			t.Errorf("%q 不该当成用户计数器", name)
		}
	}
}

// 同一个用户在 WireGuard 入口与别的入口上的流量合并到他名下;WireGuard 入口的倍率照常生效;
// 多出口时每个出口一份计数器,不撞唯一索引。
func TestSyncAccountsWireGuardPeers(t *testing.T) {
	env := newTestEnv(t)
	code := env.mkUser(t, "用户", 0)
	wg := env.addInbound(t, "in-wg", 51820, 200)
	multi := env.addInbound(t, "in-wg-m", 51821, 100)
	now := time.Now()
	env.sampler.set(now, 60, counters(
		code, v2rayapi.Downlink, 1000,
		billing.EntryCounterName(code, wg), v2rayapi.Downlink, 5000,
		billing.EntryCounterName(code, wg), v2rayapi.Uplink, 400,
		billing.EgressCounterName(code, multi, 1), v2rayapi.Downlink, 70,
		billing.EgressCounterName(code, multi, 2), v2rayapi.Downlink, 30,
	))
	if _, err := env.syncer.Sync(t.Context(), env.nodeID); err != nil {
		t.Fatal(err)
	}
	if up, down := env.userTotals(t, code); up != 400 || down != 6100 {
		t.Errorf("原始累计 = %d/%d,期望 400/6100", up, down)
	}
	if adjUp, adjDown := env.rateAdjust(t, code); adjUp != 400 || adjDown != 5000 {
		t.Errorf("2× 的 WireGuard 入口差额 = %d/%d,期望 400/5000", adjUp, adjDown)
	}
}
