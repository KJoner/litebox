-- litebox:foreign-keys-off
--
-- v25:自建 WireGuard 入口(sing-box 的原生 WireGuard Endpoint,用户态网络栈,不建 TUN)。
--
-- node_inbounds.protocol 的 CHECK 要多收一个 WIREGUARD,只能重建整张表;做法与 0063 一字不差 ——
-- 第一行的标记让迁移框架关掉外键再执行,否则 DROP TABLE 会把 inbound_egresses 级联删光。
-- 列的顺序与重建前逐列一致,新列放在最后,取值一个都不变:升级之后每台机器的渲染结果逐字节相同。
-- (database/wireguard_upgrade_test.go 逐行比对升级前后的入站、出口与全部有效权限视图。)
--
-- 新列只有 WireGuard 用:
--   wg_private_key_encrypted  服务端私钥(主密钥加密,与 REALITY 私钥同级);wg_public_key 是对应的公钥,发给客户端。
--   wg_psk                    每个用户另有一把预共享密钥(由用户凭据派生,不存库)。
--   wg_mtu                    隧道 MTU,0 = 默认。
--   wg_dns                    只写进客户端配置,不进节点配置。
--   wg_ipv6                   客户端配置里给不给隧道内的 IPv6 地址。同样只影响客户端配置。
--   deployed_wg_*             节点上【当前正在生效】的那一份,由部署成功写入。客户端配置与订阅只看它。
-- 用户没有新的凭据列:每个用户的密钥与隧道地址由他的 UUID 与代码派生,见 singbox/wireguard.go。
--
-- inbound_egresses.wg_slot 是这个出口在隧道地址里的槽位(1~126,同一个入口内不重复)。同一个用户在多出口入口上
-- 每个出口一个 peer,地址必须互不相同;存量出口按 id 先后编号。
--
-- nodes.mem_limit_mb 是有效的物理内存上限(物理内存与各级 cgroup / 容器限制中最小的那个,不含 swap),
-- 0 = 没探测过。它与 mem_total_mb 分开存:后者决定 udp_timeout、进配置哈希,改它的口径会让存量节点变成「待部署」。
CREATE TABLE node_inbounds_new (
    id      INTEGER PRIMARY KEY AUTOINCREMENT,
    node_id INTEGER NOT NULL REFERENCES nodes(id) ON DELETE CASCADE,

    -- 以下各列的含义与迁移 0019 / 0030 / 0031 / 0032 / 0052 / 0059 / 0060 / 0061 / 0063 完全一致,注释不再重复。
    tag          TEXT NOT NULL,
    display_name TEXT NOT NULL,

    -- 这次重建唯一放宽的约束:protocol 多收一个 WIREGUARD。取值必须与 singbox.ParseProtocol 收的一字不差。
    protocol TEXT NOT NULL DEFAULT 'VLESS_REALITY'
        CHECK (protocol IN ('VLESS_REALITY', 'SHADOWSOCKS', 'SNELL', 'TROJAN', 'ANYTLS', 'WIREGUARD')),

    listen_port      INTEGER NOT NULL CHECK (listen_port BETWEEN 1 AND 65535),
    public_port      INTEGER NOT NULL DEFAULT 0
        CHECK (public_port = 0 OR public_port BETWEEN 1 AND 65535),
    ipv6_public_port INTEGER NOT NULL DEFAULT 0
        CHECK (ipv6_public_port = 0 OR ipv6_public_port BETWEEN 1 AND 65535),

    tcp_fast_open INTEGER NOT NULL DEFAULT 0,

    reality_dest              TEXT    NOT NULL DEFAULT '',
    reality_dest_port         INTEGER NOT NULL DEFAULT 443,
    reality_privkey_encrypted TEXT    NOT NULL DEFAULT '',
    reality_pubkey            TEXT    NOT NULL DEFAULT '',
    reality_short_id          TEXT    NOT NULL DEFAULT '',
    handshake_max_record_size INTEGER NOT NULL DEFAULT 0,
    handshake_checked_at      TEXT,

    ss_method TEXT NOT NULL DEFAULT ''
        CHECK (ss_method IN ('', '2022-blake3-aes-128-gcm',
                             '2022-blake3-aes-256-gcm',
                             '2022-blake3-chacha20-poly1305',
                             'aes-128-gcm', 'aes-256-gcm',
                             'chacha20-ietf-poly1305')),
    ss_password_encrypted TEXT NOT NULL DEFAULT '',

    snell_version INTEGER NOT NULL DEFAULT 0
        CHECK (snell_version IN (0, 5, 6)),
    snell_psk_encrypted TEXT NOT NULL DEFAULT '',
    snell_obfs_mode TEXT NOT NULL DEFAULT ''
        CHECK (snell_obfs_mode IN ('', 'none', 'http', 'tls')),
    snell_obfs_host TEXT NOT NULL DEFAULT '',
    snell_v6_mode TEXT NOT NULL DEFAULT ''
        CHECK (snell_v6_mode IN ('', 'default', 'unshaped', 'unsafe-raw')),

    chain_target_kind TEXT NOT NULL DEFAULT ''
        CHECK (chain_target_kind IN ('', 'INBOUND', 'EXTERNAL', 'RELAY')),
    chain_target_inbound_id  INTEGER,
    chain_target_external_id INTEGER,

    chain_code                  TEXT NOT NULL DEFAULT '',
    chain_uuid_encrypted        TEXT NOT NULL DEFAULT '',
    chain_ss_password_encrypted TEXT NOT NULL DEFAULT '',

    access_tier_id INTEGER NOT NULL DEFAULT 1,

    sort_order           INTEGER NOT NULL DEFAULT 0,
    subscription_enabled INTEGER NOT NULL DEFAULT 1,
    public_remark        TEXT    NOT NULL DEFAULT '',
    enabled              INTEGER NOT NULL DEFAULT 1,

    deployed_protocol      TEXT    NOT NULL DEFAULT '',
    deployed_ss_method     TEXT    NOT NULL DEFAULT '',
    deployed_tcp_fast_open INTEGER NOT NULL DEFAULT 0,

    deployed_snell_version   INTEGER NOT NULL DEFAULT 0,
    deployed_snell_obfs_mode TEXT    NOT NULL DEFAULT '',
    deployed_snell_v6_mode   TEXT    NOT NULL DEFAULT '',

    deleted_at TEXT,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,

    ipv6_enabled      INTEGER NOT NULL DEFAULT 1,
    ipv6_display_name TEXT    NOT NULL DEFAULT '',

    snell_shared_psk          INTEGER NOT NULL DEFAULT 0,
    deployed_snell_shared_psk INTEGER NOT NULL DEFAULT 0,
    unmetered                 INTEGER NOT NULL DEFAULT 0,
    deployed_unmetered        INTEGER NOT NULL DEFAULT 0,

    restricted INTEGER NOT NULL DEFAULT 0 CHECK (restricted IN (0, 1)),

    -- v23.3 新列(放在表尾,与 PG 的 ADD COLUMN 顺序一致)。
    chain_target_relay_id    INTEGER,
    chain_target_endpoint_id INTEGER,
    chain_target_addr_mode   TEXT    NOT NULL DEFAULT ''
        CHECK (chain_target_addr_mode IN ('', 'ENDPOINT', 'DEFAULT', 'LEGACY')),
    chain_target_legacy_host TEXT    NOT NULL DEFAULT '',
    chain_target_legacy_port INTEGER NOT NULL DEFAULT 0
        CHECK (chain_target_legacy_port BETWEEN 0 AND 65535),

    -- v23.4 / v23.5 用 ADD COLUMN 加的列,顺序不变。
    traffic_rate_pct        INTEGER NOT NULL DEFAULT 100
        CHECK (traffic_rate_pct BETWEEN 0 AND 10000),
    deployed_rate_separated INTEGER NOT NULL DEFAULT 0,
    egress_mode             TEXT    NOT NULL DEFAULT 'FIXED'
        CHECK (egress_mode IN ('FIXED', 'MULTI')),
    deployed_egress_mode    TEXT    NOT NULL DEFAULT 'FIXED'
        CHECK (deployed_egress_mode IN ('FIXED', 'MULTI')),
    chain_target_egress_id  INTEGER,

    -- v24 新列(放在表尾,与 PG 的 ADD COLUMN 顺序一致),只有 AnyTLS 用。
    tls_mode                 TEXT NOT NULL DEFAULT ''
        CHECK (tls_mode IN ('', 'REALITY', 'CERT', 'SELF_SIGNED')),
    tls_server_name          TEXT NOT NULL DEFAULT '',
    tls_cert_pem             TEXT NOT NULL DEFAULT '',
    tls_key_encrypted        TEXT NOT NULL DEFAULT '',
    deployed_tls_mode        TEXT NOT NULL DEFAULT '',
    deployed_tls_server_name TEXT NOT NULL DEFAULT '',
    deployed_tls_cert_pem    TEXT NOT NULL DEFAULT '',

    -- v25 新列(放在表尾,与 PG 的 ADD COLUMN 顺序一致),只有 WireGuard 用。
    wg_private_key_encrypted TEXT    NOT NULL DEFAULT '',
    wg_public_key            TEXT    NOT NULL DEFAULT '',
    wg_psk                   INTEGER NOT NULL DEFAULT 1,
    wg_mtu                   INTEGER NOT NULL DEFAULT 0
        CHECK (wg_mtu = 0 OR wg_mtu BETWEEN 1280 AND 1440),
    wg_dns                   TEXT    NOT NULL DEFAULT '',
    wg_ipv6                  INTEGER NOT NULL DEFAULT 0,
    deployed_wg_public_key   TEXT    NOT NULL DEFAULT '',
    deployed_wg_psk          INTEGER NOT NULL DEFAULT 0,
    deployed_wg_mtu          INTEGER NOT NULL DEFAULT 0,

    CHECK (
        (chain_target_kind = ''         AND chain_target_inbound_id  IS NULL
                                        AND chain_target_external_id IS NULL
                                        AND chain_target_relay_id    IS NULL) OR
        (chain_target_kind = 'INBOUND'  AND chain_target_inbound_id  IS NOT NULL
                                        AND chain_target_external_id IS NULL
                                        AND chain_target_relay_id    IS NULL) OR
        (chain_target_kind = 'EXTERNAL' AND chain_target_external_id IS NOT NULL
                                        AND chain_target_inbound_id  IS NULL
                                        AND chain_target_relay_id    IS NULL) OR
        (chain_target_kind = 'RELAY'    AND chain_target_relay_id    IS NOT NULL
                                        AND chain_target_inbound_id  IS NULL
                                        AND chain_target_external_id IS NULL)
    )
);

INSERT INTO node_inbounds_new (
    id, node_id, tag, display_name, protocol, listen_port,
    public_port, ipv6_public_port, tcp_fast_open, reality_dest, reality_dest_port, reality_privkey_encrypted,
    reality_pubkey, reality_short_id, handshake_max_record_size, handshake_checked_at, ss_method, ss_password_encrypted,
    snell_version, snell_psk_encrypted, snell_obfs_mode, snell_obfs_host, snell_v6_mode, chain_target_kind,
    chain_target_inbound_id, chain_target_external_id, chain_code, chain_uuid_encrypted, chain_ss_password_encrypted, access_tier_id,
    sort_order, subscription_enabled, public_remark, enabled, deployed_protocol, deployed_ss_method,
    deployed_tcp_fast_open, deployed_snell_version, deployed_snell_obfs_mode, deployed_snell_v6_mode, deleted_at, created_at,
    updated_at, ipv6_enabled, ipv6_display_name, snell_shared_psk, deployed_snell_shared_psk, unmetered,
    deployed_unmetered, restricted, chain_target_relay_id, chain_target_endpoint_id, chain_target_addr_mode, chain_target_legacy_host,
    chain_target_legacy_port, traffic_rate_pct, deployed_rate_separated, egress_mode, deployed_egress_mode, chain_target_egress_id,
    tls_mode, tls_server_name, tls_cert_pem, tls_key_encrypted, deployed_tls_mode, deployed_tls_server_name,
    deployed_tls_cert_pem)
SELECT
    id, node_id, tag, display_name, protocol, listen_port,
    public_port, ipv6_public_port, tcp_fast_open, reality_dest, reality_dest_port, reality_privkey_encrypted,
    reality_pubkey, reality_short_id, handshake_max_record_size, handshake_checked_at, ss_method, ss_password_encrypted,
    snell_version, snell_psk_encrypted, snell_obfs_mode, snell_obfs_host, snell_v6_mode, chain_target_kind,
    chain_target_inbound_id, chain_target_external_id, chain_code, chain_uuid_encrypted, chain_ss_password_encrypted, access_tier_id,
    sort_order, subscription_enabled, public_remark, enabled, deployed_protocol, deployed_ss_method,
    deployed_tcp_fast_open, deployed_snell_version, deployed_snell_obfs_mode, deployed_snell_v6_mode, deleted_at, created_at,
    updated_at, ipv6_enabled, ipv6_display_name, snell_shared_psk, deployed_snell_shared_psk, unmetered,
    deployed_unmetered, restricted, chain_target_relay_id, chain_target_endpoint_id, chain_target_addr_mode, chain_target_legacy_host,
    chain_target_legacy_port, traffic_rate_pct, deployed_rate_separated, egress_mode, deployed_egress_mode, chain_target_egress_id,
    tls_mode, tls_server_name, tls_cert_pem, tls_key_encrypted, deployed_tls_mode, deployed_tls_server_name,
    deployed_tls_cert_pem
  FROM node_inbounds;

DROP TABLE node_inbounds;
ALTER TABLE node_inbounds_new RENAME TO node_inbounds;

CREATE INDEX idx_node_inbounds_chain_endpoint ON node_inbounds(chain_target_endpoint_id)
    WHERE chain_target_endpoint_id IS NOT NULL;
CREATE INDEX idx_node_inbounds_chain_external ON node_inbounds(chain_target_external_id)
    WHERE chain_target_kind = 'EXTERNAL';
CREATE INDEX idx_node_inbounds_chain_inbound  ON node_inbounds(chain_target_inbound_id)
    WHERE chain_target_kind = 'INBOUND';
CREATE INDEX idx_node_inbounds_chain_relay ON node_inbounds(chain_target_relay_id)
    WHERE chain_target_kind = 'RELAY';
CREATE UNIQUE INDEX idx_node_inbounds_listen ON node_inbounds(node_id, listen_port)
    WHERE deleted_at IS NULL;
CREATE INDEX idx_node_inbounds_node ON node_inbounds(node_id) WHERE deleted_at IS NULL;
CREATE UNIQUE INDEX idx_node_inbounds_tag ON node_inbounds(node_id, tag)
    WHERE tag != '';

ALTER TABLE inbound_egresses ADD COLUMN wg_slot INTEGER NOT NULL DEFAULT 0;
UPDATE inbound_egresses SET wg_slot = (
    SELECT COUNT(*) FROM inbound_egresses e
     WHERE e.inbound_id = inbound_egresses.inbound_id AND e.id <= inbound_egresses.id);

ALTER TABLE nodes ADD COLUMN mem_limit_mb INTEGER NOT NULL DEFAULT 0;
ALTER TABLE nodes ADD COLUMN mem_limit_source TEXT NOT NULL DEFAULT '';
