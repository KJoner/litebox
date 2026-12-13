package traffic

import (
	"testing"
	"time"

	"github.com/litebox/litebox/internal/billing"
	"github.com/litebox/litebox/internal/database"
	"github.com/litebox/litebox/internal/v2rayapi"
)

// addInbound 在测试节点上加一个 sing-box 入口,返回它的 id。
func (e *testEnv) addInbound(t *testing.T, tag string, port, ratePct int) int64 {
	t.Helper()
	id, err := database.InsertID(t.Context(), e.db, `
		INSERT INTO node_inbounds (node_id, tag, display_name, protocol, listen_port,
			reality_dest, reality_privkey_encrypted, reality_pubkey, reality_short_id,
			traffic_rate_pct, created_at, updated_at)
		VALUES (?,?,'入口','VLESS_REALITY',?,'www.apple.com','e','p','abcd',?,'t','t')`,
		e.nodeID, tag, port, ratePct)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func (e *testEnv) rateAdjust(t *testing.T, code string) (up, down int64) {
	t.Helper()
	if err := e.db.QueryRow(`SELECT billing_rate_adjust_up, billing_rate_adjust_down
		FROM proxy_users WHERE user_code = ?`, code).Scan(&up, &down); err != nil {
		t.Fatal(err)
	}
	return up, down
}

// 入口流量倍率:单独计数的计数器(「用户代码@入口 id」)拆回用户代码入账,原始字节进 used_*,
// 折算的差额进 billing_rate_adjust_*;同一个用户在一台机器上的几份计数器各用一个 batch,不撞唯一索引。
func TestSyncAppliesEntryTrafficRate(t *testing.T) {
	env := newTestEnv(t)
	code := env.mkUser(t, "用户", 0)
	double := env.addInbound(t, "in-x2", 8443, 200)
	tenth := env.addInbound(t, "in-x01", 9443, 10)
	now := time.Now()
	env.sampler.set(now, 60, counters(
		code, v2rayapi.Downlink, 1000,
		billing.EntryCounterName(code, double), v2rayapi.Downlink, 1000,
		billing.EntryCounterName(code, tenth), v2rayapi.Downlink, 1000,
		billing.EntryCounterName(code, tenth), v2rayapi.Uplink, 500,
		billing.EntryCounterName(code, 999999), v2rayapi.Uplink, 40, // 不认识的入口:按 1× 计
	))
	if _, err := env.syncer.Sync(t.Context(), env.nodeID); err != nil {
		t.Fatalf("同一个用户的几份计数器不该冲突:%v", err)
	}
	up, down := env.userTotals(t, code)
	if up != 540 || down != 3000 {
		t.Errorf("原始累计 = %d/%d,期望 540/3000(倍率不改「用了多少」)", up, down)
	}
	adjUp, adjDown := env.rateAdjust(t, code)
	// 下行:2× 多计 1000,0.1× 少计 900;上行:0.1× 少计 450。
	if adjUp != -450 || adjDown != 100 {
		t.Errorf("折算差额 = %d/%d,期望 -450/100", adjUp, adjDown)
	}
	var userID int64
	if err := env.db.QueryRow(`SELECT id FROM proxy_users WHERE user_code = ?`, code).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	u, err := env.store.Get(t.Context(), userID)
	if err != nil {
		t.Fatal(err)
	}
	if got := u.BilledBytes(); got != (540-450)+(3000+100) {
		t.Errorf("计费流量 = %d,期望 %d", got, (540-450)+(3000+100))
	}
	// 账本与每日汇总记原始字节、记在用户代码名下(不是「user@id」)。
	var ledger, daily int64
	var codes int
	if err := env.db.QueryRow(`SELECT COALESCE(SUM(delta_bytes),0), COUNT(DISTINCT user_code)
		FROM traffic_ledger WHERE node_id = ?`, env.nodeID).Scan(&ledger, &codes); err != nil {
		t.Fatal(err)
	}
	if err := env.db.QueryRow(`SELECT COALESCE(SUM(uplink + downlink),0) FROM traffic_daily
		WHERE user_code = ?`, code).Scan(&daily); err != nil {
		t.Fatal(err)
	}
	if ledger != 3540 || daily != 3540 || codes != 1 {
		t.Errorf("账本 %d / 每日 %d / 代码数 %d,期望 3540 / 3540 / 1", ledger, daily, codes)
	}

	// 第二轮只入增量,按各自的基线。
	env.sampler.set(now.Add(time.Minute), 120, counters(
		code, v2rayapi.Downlink, 1000,
		billing.EntryCounterName(code, double), v2rayapi.Downlink, 1500,
	))
	if _, err := env.syncer.Sync(t.Context(), env.nodeID); err != nil {
		t.Fatal(err)
	}
	if _, adjDown = env.rateAdjust(t, code); adjDown != 600 {
		t.Errorf("第二轮 2× 入口多计 500,差额应为 600,得到 %d", adjDown)
	}

	// 周期重置时差额与原始累计一起清零。
	if _, err := env.store.ResetTraffic(t.Context(), u.ID); err != nil {
		t.Fatal(err)
	}
	if adjUp, adjDown = env.rateAdjust(t, code); adjUp != 0 || adjDown != 0 {
		t.Errorf("重置之后差额应清零,得到 %d/%d", adjUp, adjDown)
	}
}

// Mieru 每个入口是一个 mita 实例,计数器天然分开:倍率直接取那个入口的。
func TestMieruSyncAppliesEntryTrafficRate(t *testing.T) {
	env := newTestEnv(t)
	code := env.mkUser(t, "用户", 0)
	id, err := database.InsertID(t.Context(), env.db, `
		INSERT INTO node_mieru_inbounds (node_id, display_name, listen_port_start, listen_port_end,
			traffic_rate_pct, created_at, updated_at)
		VALUES (?, 'm', 31000, 31004, 300, 't', 't')`, env.nodeID)
	if err != nil {
		t.Fatal(err)
	}
	env.syncer.WithMieru(&stubMieru{samples: []MieruSample{
		{InboundID: id, Counters: []MieruCounter{{UserCode: code, Uplink: 100, Downlink: 1000}}},
	}})
	if _, err := env.syncer.SyncMieru(t.Context(), env.nodeID); err != nil {
		t.Fatal(err)
	}
	adjUp, adjDown := env.rateAdjust(t, code)
	if adjUp != 200 || adjDown != 2000 {
		t.Errorf("3× 的 Mieru 入口差额 = %d/%d,期望 200/2000", adjUp, adjDown)
	}
}

// 多出口入口(v23.5):同一个用户在一个入口上每个出口一份计数器(「用户代码@入口#出口」),
// 全部拆回用户代码入账、倍率取那个入口的;同一个入口的几个出口各用一个 batch,不撞唯一索引。
func TestSyncAggregatesMultiEgressCounters(t *testing.T) {
	env := newTestEnv(t)
	code := env.mkUser(t, "用户", 0)
	multi := env.addInbound(t, "in-m", 8443, 100)
	half := env.addInbound(t, "in-h", 9443, 50)
	now := time.Now()
	env.sampler.set(now, 60, counters(
		billing.EgressCounterName(code, multi, 1), v2rayapi.Downlink, 1000,
		billing.EgressCounterName(code, multi, 2), v2rayapi.Downlink, 2000,
		billing.EgressCounterName(code, multi, 3), v2rayapi.Uplink, 300,
		billing.EgressCounterName(code, half, 7), v2rayapi.Downlink, 1000,
		billing.EgressCounterName(code, half, 8), v2rayapi.Downlink, 1000,
	))
	if _, err := env.syncer.Sync(t.Context(), env.nodeID); err != nil {
		t.Fatalf("同一个入口的几个出口不该撞唯一索引:%v", err)
	}
	up, down := env.userTotals(t, code)
	if up != 300 || down != 5000 {
		t.Errorf("原始累计 = %d/%d,期望 300/5000", up, down)
	}
	if adjUp, adjDown := env.rateAdjust(t, code); adjUp != 0 || adjDown != -1000 {
		t.Errorf("折算差额 = %d/%d,期望 0/-1000(0.5× 的入口两个出口共 2000 少计 1000)", adjUp, adjDown)
	}
	var codes int
	if err := env.db.QueryRow(`SELECT COUNT(DISTINCT user_code) FROM traffic_ledger WHERE node_id = ?`,
		env.nodeID).Scan(&codes); err != nil {
		t.Fatal(err)
	}
	if codes != 1 {
		t.Errorf("账本里的代码数 = %d,应当全部记在用户代码名下", codes)
	}
}
