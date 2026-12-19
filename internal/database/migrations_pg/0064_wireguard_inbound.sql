-- (PostgreSQL 版,与 SQLite 的 0064 同一份逻辑结构)
-- v25:node_inbounds.protocol 多收一个 WIREGUARD,加 WireGuard 的密钥与参数列;出口的隧道地址槽位;节点的有效内存上限。
-- 含义见 SQLite 那一份。
ALTER TABLE node_inbounds DROP CONSTRAINT IF EXISTS node_inbounds_protocol_check;
ALTER TABLE node_inbounds ADD CONSTRAINT node_inbounds_protocol_check
    CHECK (protocol IN ('VLESS_REALITY', 'SHADOWSOCKS', 'SNELL', 'TROJAN', 'ANYTLS', 'WIREGUARD'));
ALTER TABLE node_inbounds ADD COLUMN wg_private_key_encrypted TEXT NOT NULL DEFAULT '';
ALTER TABLE node_inbounds ADD COLUMN wg_public_key TEXT NOT NULL DEFAULT '';
ALTER TABLE node_inbounds ADD COLUMN wg_psk BIGINT NOT NULL DEFAULT 1;
ALTER TABLE node_inbounds ADD COLUMN wg_mtu BIGINT NOT NULL DEFAULT 0
    CHECK (wg_mtu = 0 OR wg_mtu BETWEEN 1280 AND 1440);
ALTER TABLE node_inbounds ADD COLUMN wg_dns TEXT NOT NULL DEFAULT '';
ALTER TABLE node_inbounds ADD COLUMN wg_ipv6 BIGINT NOT NULL DEFAULT 0;
ALTER TABLE node_inbounds ADD COLUMN deployed_wg_public_key TEXT NOT NULL DEFAULT '';
ALTER TABLE node_inbounds ADD COLUMN deployed_wg_psk BIGINT NOT NULL DEFAULT 0;
ALTER TABLE node_inbounds ADD COLUMN deployed_wg_mtu BIGINT NOT NULL DEFAULT 0;

ALTER TABLE inbound_egresses ADD COLUMN wg_slot BIGINT NOT NULL DEFAULT 0;
UPDATE inbound_egresses SET wg_slot = (
    SELECT COUNT(*) FROM inbound_egresses e
     WHERE e.inbound_id = inbound_egresses.inbound_id AND e.id <= inbound_egresses.id);

ALTER TABLE nodes ADD COLUMN mem_limit_mb BIGINT NOT NULL DEFAULT 0;
ALTER TABLE nodes ADD COLUMN mem_limit_source TEXT NOT NULL DEFAULT '';
