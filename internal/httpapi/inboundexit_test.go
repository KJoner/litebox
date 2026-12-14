package httpapi

import (
	"net/http"
	"testing"
)

// 新增入口时一并写出口(合并后的入口表单):单出口、多出口、多跳都在建入口的同一步写进库、不下发;
// 出口写不进去时刚建的入口删掉,整个新增失败 —— 不留下一个按直连部署得出去的入口。
func TestCreateInboundWithExit(t *testing.T) {
	env := newTestEnv(t)
	env.login(t)
	entry := env.mustNode(t, "entry", "192.0.2.21")
	mid := env.mustNode(t, "mid", "192.0.2.22")
	landing := env.mustNode(t, "landing", "192.0.2.23")
	inboundOf := func(nodeID int64) int64 {
		var id int64
		if err := env.db.QueryRow(`SELECT id FROM node_inbounds WHERE node_id = ? AND deleted_at IS NULL ORDER BY id`, nodeID).Scan(&id); err != nil {
			t.Fatal(err)
		}
		if _, err := env.db.Exec(`UPDATE node_inbounds SET deployed_protocol = protocol WHERE id = ?`, id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	midIn, landIn := inboundOf(mid), inboundOf(landing)
	count := func(nodeID int64) int {
		var n int
		env.db.QueryRow(`SELECT COUNT(*) FROM node_inbounds WHERE node_id = ? AND deleted_at IS NULL`, nodeID).Scan(&n)
		return n
	}
	create := func(port int, exit map[string]any) (*http.Response, int64) {
		t.Helper()
		resp := env.do(t, http.MethodPost, "/api/nodes/"+itoa(entry)+"/inbounds", map[string]any{
			"display_name": "新入口-" + itoa(int64(port)), "protocol": "SHADOWSOCKS", "listen_port": port, "exit": exit,
		})
		if resp.StatusCode != http.StatusOK {
			return resp, 0
		}
		var out struct {
			Inbound struct {
				ID int64 `json:"id"`
			} `json:"inbound"`
		}
		decodeInto(t, resp, &out)
		return resp, out.Inbound.ID
	}
	before := count(entry)

	// 单出口:链到另一台机器的入口。
	_, id := create(31601, map[string]any{"mode": "NEXT_HOP", "next_hop": map[string]any{"target_kind": "INBOUND", "target_id": landIn}})
	var kind string
	var tgt int64
	env.db.QueryRow(`SELECT chain_target_kind, COALESCE(chain_target_inbound_id, 0) FROM node_inbounds WHERE id = ?`, id).Scan(&kind, &tgt)
	if id == 0 || kind != "INBOUND" || tgt != landIn {
		t.Fatalf("单出口应在创建时写进库:id=%d kind=%q target=%d", id, kind, tgt)
	}

	// 多出口:直连 + 链到另一台机器的入口。
	_, id = create(31602, map[string]any{"mode": "MULTI", "egresses": []map[string]any{
		{"kind": "DIRECT", "enabled": true, "sort_order": 1},
		{"kind": "INBOUND", "target_inbound_id": landIn, "enabled": true, "sort_order": 2},
	}})
	var mode string
	var n int
	env.db.QueryRow(`SELECT egress_mode FROM node_inbounds WHERE id = ?`, id).Scan(&mode)
	env.db.QueryRow(`SELECT COUNT(*) FROM inbound_egresses WHERE inbound_id = ?`, id).Scan(&n)
	if id == 0 || mode != "MULTI" || n != 2 {
		t.Fatalf("多出口应在创建时写进库:id=%d mode=%q 出口 %d 个", id, mode, n)
	}

	// 多跳:新入口 → mid → landing,整条路径在建入口的同一步写进库。
	_, id = create(31603, map[string]any{"mode": "LINEAR", "linear": map[string]any{
		"hops": []int64{0, midIn}, "landing_kind": "INBOUND", "landing_id": landIn,
	}})
	var midTarget int64
	env.db.QueryRow(`SELECT COALESCE(chain_target_inbound_id, 0) FROM node_inbounds WHERE id = ?`, id).Scan(&tgt)
	env.db.QueryRow(`SELECT COALESCE(chain_target_inbound_id, 0) FROM node_inbounds WHERE id = ?`, midIn).Scan(&midTarget)
	if id == 0 || tgt != midIn || midTarget != landIn {
		t.Fatalf("多跳路径应整条写进库:入口→%d(应为 %d),中间跳→%d(应为 %d)", tgt, midIn, midTarget, landIn)
	}
	if count(entry) != before+3 {
		t.Fatalf("三个入口都应建好,现在 %d 个(原来 %d)", count(entry), before)
	}

	// 写不进去:链到同一台机器上的入口 —— 整个新增失败,不留入口。
	sameMachine := inboundOf(entry)
	resp, id := create(31604, map[string]any{"mode": "NEXT_HOP", "next_hop": map[string]any{"target_kind": "INBOUND", "target_id": sameMachine}})
	resp.Body.Close()
	if id != 0 || resp.StatusCode == http.StatusOK || count(entry) != before+3 {
		t.Fatalf("出口写不进去时入口不该留下:status=%d 入口 %d 个", resp.StatusCode, count(entry))
	}
	// 多跳通不过:409 + 路径计划,同样不留入口。
	resp, _ = create(31605, map[string]any{"mode": "LINEAR", "linear": map[string]any{
		"hops": []int64{0, landIn}, "landing_kind": "INBOUND", "landing_id": landIn,
	}})
	resp.Body.Close()
	if resp.StatusCode != http.StatusConflict || count(entry) != before+3 {
		t.Fatalf("多跳通不过应 409 且不留入口:status=%d 入口 %d 个", resp.StatusCode, count(entry))
	}
}
