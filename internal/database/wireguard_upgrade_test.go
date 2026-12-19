package database

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
)

// 0064 为了让 protocol 多收一个 WIREGUARD 重建 node_inbounds,并在表尾加 WireGuard 的列。升级前后:
// 原有的列一个不少、顺序不变,行一个字节不变,四个有效权限视图的定义与结果都不变 ——
// 而且引用它的 inbound_egresses(ON DELETE CASCADE)一行都不能少:外键开着时 DROP TABLE 会把出口级联删光。
func TestWireGuardUpgradeKeepsEverything(t *testing.T) {
	db := openTestDB(t)
	migrateUpTo(t, db, 63)

	const ts = "2026-12-18T00:00:00Z"
	for _, id := range []int{1, 2} {
		mustExec(t, db, `INSERT INTO nodes (id, name, host, ssh_port, proxy_port, reality_dest, reality_privkey_encrypted,
			reality_pubkey, reality_short_id, status, created_at, updated_at)
			VALUES (?, ?, ?, 22, 24443, 'www.example.com', 'e', 'p', 'abcd', 'ONLINE', ?, ?)`,
			id, fmt.Sprintf("n%d", id), fmt.Sprintf("n%d.example.com", id), ts, ts)
	}
	for _, u := range []struct{ id, tier int }{{1, 1}, {2, 2}} {
		mustExec(t, db, `INSERT INTO proxy_users (id, user_code, display_name, uuid_encrypted, sub_token_hash,
			quota_bytes, used_uplink, used_downlink, access_tier_id, created_at, updated_at)
			VALUES (?, ?, ?, 'enc', ?, 0, 0, 0, ?, ?, ?)`,
			u.id, fmt.Sprintf("user_%06d", u.id), fmt.Sprintf("u%d", u.id), fmt.Sprintf("h%d", u.id), u.tier, ts, ts)
	}
	mustExec(t, db, `INSERT INTO user_nodes (proxy_user_id, node_id, created_at) VALUES (1, 2, ?)`, ts)
	mustExec(t, db, `INSERT INTO node_inbounds (id, node_id, tag, display_name, protocol, listen_port, reality_dest,
		reality_privkey_encrypted, reality_pubkey, reality_short_id, deployed_protocol, unmetered, traffic_rate_pct,
		egress_mode, deployed_egress_mode, created_at, updated_at)
		VALUES (1, 1, 'vless-in', '香港01', 'VLESS_REALITY', 24443, 'www.example.com', 'rk', 'rp', 'abcd', 'VLESS_REALITY',
		1, 200, 'MULTI', 'MULTI', ?, ?)`, ts, ts)
	mustExec(t, db, `INSERT INTO node_inbounds (id, node_id, tag, display_name, protocol, listen_port, ss_method,
		ss_password_encrypted, deployed_protocol, restricted, created_at, updated_at)
		VALUES (2, 2, 'in-2', '仅指定', 'SHADOWSOCKS', 28443, 'aes-128-gcm', 'sk', 'SHADOWSOCKS', 1, ?, ?)`, ts, ts)
	mustExec(t, db, `INSERT INTO node_inbounds (id, node_id, tag, display_name, protocol, listen_port, access_tier_id,
		chain_target_kind, chain_target_inbound_id, created_at, updated_at)
		VALUES (3, 2, 'in-3', 'VIP 链式', 'TROJAN', 31443, 2, 'INBOUND', 1, ?, ?)`, ts, ts)
	mustExec(t, db, `INSERT INTO node_inbounds (id, node_id, tag, display_name, protocol, listen_port, tls_mode,
		tls_server_name, tls_cert_pem, tls_key_encrypted, deployed_protocol, deployed_tls_mode, deployed_tls_server_name,
		deployed_tls_cert_pem, created_at, updated_at)
		VALUES (4, 2, 'in-4', 'AnyTLS', 'ANYTLS', 32443, 'SELF_SIGNED', 'a.example.com', 'pem', 'key', 'ANYTLS',
		'SELF_SIGNED', 'b.example.com', 'pem-old', ?, ?)`, ts, ts)
	mustExec(t, db, `INSERT INTO user_inbound_grants (proxy_user_id, entry_kind, entry_id, created_at) VALUES (2, 'SINGBOX', 2, ?)`, ts)
	mustExec(t, db, `INSERT INTO node_relays (id, node_id, display_name, listen_port, target_kind, target_inbound_id,
		created_at, updated_at) VALUES (1, 2, '经 n2 到香港01', 40443, 'INBOUND', 1, ?, ?)`, ts, ts)
	for i, kind := range []string{"DIRECT", "INBOUND"} {
		mustExec(t, db, `INSERT INTO inbound_egresses (inbound_id, kind, target_inbound_id, display_name, sort_order,
			cred_seed, deployed, created_at, updated_at)
			VALUES (1, ?, ?, ?, ?, ?, 1, ?, ?)`,
			kind, map[bool]any{true: 2, false: nil}[kind == "INBOUND"], "出口"+kind, i, fmt.Sprintf("seed-%d", i), ts, ts)
	}

	columnsBefore := tableColumns(t, db, "node_inbounds")
	names := make([]string, 0, len(columnsBefore))
	for _, c := range columnsBefore {
		names = append(names, c.Name)
	}
	selectOld := `SELECT ` + strings.Join(names, ", ") + ` FROM node_inbounds ORDER BY id`
	rowsBefore := dumpRows(t, db, selectOld)
	egressColumns := tableColumns(t, db, "inbound_egresses")
	egressNames := make([]string, 0, len(egressColumns))
	for _, c := range egressColumns {
		egressNames = append(egressNames, c.Name)
	}
	selectEgresses := `SELECT ` + strings.Join(egressNames, ", ") + ` FROM inbound_egresses ORDER BY id`
	egressBefore := dumpRows(t, db, selectEgresses)
	viewsBefore := viewSQL(t, db)
	accessBefore := dumpAccess(t, db)
	for kind, rows := range accessBefore {
		if len(rows) == 0 {
			t.Fatalf("测试数据没有覆盖到 %s 那个视图", kind)
		}
	}
	if len(egressBefore) != 2 {
		t.Fatalf("测试数据里的出口不对:%v", egressBefore)
	}

	migrateRange(t, db, 63, 64)

	after := tableColumns(t, db, "node_inbounds")
	if len(after) < len(columnsBefore) || !reflect.DeepEqual(after[:len(columnsBefore)], columnsBefore) {
		t.Fatalf("原有的列变了(新列只能加在表尾):\n升级前 %v\n升级后 %v", columnsBefore, after)
	}
	var added []string
	for _, c := range after[len(columnsBefore):] {
		added = append(added, c.Name)
	}
	wantAdded := []string{"wg_private_key_encrypted", "wg_public_key", "wg_psk", "wg_mtu", "wg_dns", "wg_ipv6",
		"deployed_wg_public_key", "deployed_wg_psk", "deployed_wg_mtu"}
	if !reflect.DeepEqual(added, wantAdded) {
		t.Fatalf("新加的列 = %v,want %v(顺序要与 PG 的 ADD COLUMN 一致)", added, wantAdded)
	}
	if got := dumpRows(t, db, selectOld); !reflect.DeepEqual(got, rowsBefore) {
		t.Fatalf("行变了:\n升级前 %v\n升级后 %v", rowsBefore, got)
	}
	if got := dumpRows(t, db, selectEgresses); !reflect.DeepEqual(got, egressBefore) {
		t.Fatalf("出口被级联删了或改了 —— 迁移第一行的外键标记没生效:\n升级前 %v\n升级后 %v", egressBefore, got)
	}
	if got := viewSQL(t, db); !reflect.DeepEqual(got, viewsBefore) {
		t.Fatalf("视图定义变了 —— 这次重建不许顺手改规则:\n升级前 %v\n升级后 %v", viewsBefore, got)
	}
	if got := dumpAccess(t, db); !reflect.DeepEqual(got, accessBefore) {
		t.Fatalf("有效入口 / 节点 / 中转变了:\n升级前 %v\n升级后 %v", accessBefore, got)
	}
	var fk int
	if err := db.QueryRow(`PRAGMA foreign_keys`).Scan(&fk); err != nil || fk != 1 {
		t.Fatalf("迁移之后外键没有重新打开:%d %v", fk, err)
	}
	// 存量出口按 id 先后拿到 1、2 两个隧道地址槽位。
	var slots string
	if err := db.QueryRow(`SELECT group_concat(wg_slot) FROM (SELECT wg_slot FROM inbound_egresses ORDER BY id)`).Scan(&slots); err != nil || slots != "1,2" {
		t.Fatalf("存量出口的隧道地址槽位 = %q(%v),应当是 1,2", slots, err)
	}
	var limit, psk int
	if err := db.QueryRow(`SELECT n.mem_limit_mb, i.wg_psk FROM nodes n JOIN node_inbounds i ON i.node_id = n.id WHERE i.id = 1`).
		Scan(&limit, &psk); err != nil || limit != 0 || psk != 1 {
		t.Fatalf("新列的默认值不对:mem_limit_mb=%d wg_psk=%d(%v)", limit, psk, err)
	}
	if _, err := db.Exec(`INSERT INTO node_inbounds (node_id, tag, display_name, protocol, listen_port,
		created_at, updated_at) VALUES (1, 'wg', 'WireGuard', 'WIREGUARD', 51820, ?, ?)`, ts, ts); err != nil {
		t.Fatalf("WIREGUARD 被 CHECK 拒了: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO node_inbounds (node_id, tag, display_name, protocol, listen_port, wg_mtu,
		created_at, updated_at) VALUES (1, 'bad', 'bad', 'WIREGUARD', 51821, 9000, ?, ?)`, ts, ts); err == nil {
		t.Fatal("超出范围的 MTU 不该被收下")
	}
	if _, err := db.Exec(`INSERT INTO node_inbounds (node_id, tag, display_name, protocol, listen_port, created_at, updated_at)
		VALUES (1, 'hy', 'HY2', 'HYSTERIA2', 27443, ?, ?)`, ts, ts); err == nil {
		t.Fatal("没有自建实现的协议不该被收下")
	}
	if _, err := db.Exec(`INSERT INTO node_inbounds (node_id, tag, display_name, listen_port, created_at, updated_at)
		VALUES (1, 'dup', 'dup', 24443, ?, ?)`, ts, ts); err == nil {
		t.Error("同机同端口的第二个入站被收下了 —— idx_node_inbounds_listen 没有重建")
	}
	if _, err := db.Exec(`DELETE FROM node_inbounds WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	var left int
	if err := db.QueryRow(`SELECT COUNT(*) FROM inbound_egresses WHERE inbound_id = 1`).Scan(&left); err != nil || left != 0 {
		t.Fatalf("重建之后 inbound_egresses 的级联不对:还剩 %d 行(%v)", left, err)
	}
}
