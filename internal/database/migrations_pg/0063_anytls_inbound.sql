-- (PostgreSQL 版,与 SQLite 的 0063 同一份逻辑结构)
-- v24 S5:node_inbounds.protocol 多收一个 ANYTLS,加 AnyTLS 的 TLS 模式与证书列。含义见 SQLite 那一份。
-- PG 可以直接换约束、加列,不用重建整张表;约束名是 0052 显式命名的那个。
ALTER TABLE node_inbounds DROP CONSTRAINT IF EXISTS node_inbounds_protocol_check;
ALTER TABLE node_inbounds ADD CONSTRAINT node_inbounds_protocol_check
    CHECK (protocol IN ('VLESS_REALITY', 'SHADOWSOCKS', 'SNELL', 'TROJAN', 'ANYTLS'));
ALTER TABLE node_inbounds ADD COLUMN tls_mode TEXT NOT NULL DEFAULT ''
    CHECK (tls_mode IN ('', 'REALITY', 'CERT', 'SELF_SIGNED'));
ALTER TABLE node_inbounds ADD COLUMN tls_server_name TEXT NOT NULL DEFAULT '';
ALTER TABLE node_inbounds ADD COLUMN tls_cert_pem TEXT NOT NULL DEFAULT '';
ALTER TABLE node_inbounds ADD COLUMN tls_key_encrypted TEXT NOT NULL DEFAULT '';
ALTER TABLE node_inbounds ADD COLUMN deployed_tls_mode TEXT NOT NULL DEFAULT '';
ALTER TABLE node_inbounds ADD COLUMN deployed_tls_server_name TEXT NOT NULL DEFAULT '';
ALTER TABLE node_inbounds ADD COLUMN deployed_tls_cert_pem TEXT NOT NULL DEFAULT '';
