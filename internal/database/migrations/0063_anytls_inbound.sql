-- litebox:foreign-keys-off
--
-- v24 S5:自建 AnyTLS 入站。
--
-- node_inbounds.protocol 的 CHECK 只收 VLESS_REALITY / SHADOWSOCKS / SNELL / TROJAN,要加 ANYTLS 只能重建整张表。
-- 这张表从 0061 起被 inbound_egresses 引用(ON DELETE CASCADE),所以按 0056 的做法走通用改表流程:
-- 迁移框架看到第一行的标记,在专用连接上关掉外键、打开 legacy_alter_table 再执行,提交之前跑 foreign_key_check。
-- **外键开着的话,DROP TABLE 会把全部出口一起级联删光**,而多出口入口的凭据种子就在那张表里。
--
-- 列的顺序与重建前逐列一致(包括 0060 / 0061 ADD COLUMN 加的那几列),新列放在最后;取值一个都不变,
-- 升级之后每台机器的渲染结果逐字节相同,不会有任何一台被判成「待部署」。依赖这张表的视图按表名引用它、
-- 新表是旧表的超集,不需要重建(database/anytls_upgrade_test.go 逐行比对升级前后的 node_inbounds、
-- inbound_egresses 与全部有效权限视图)。
--
-- 新列只有 AnyTLS 用(TLS 层有三种模式,不像 VLESS / Trojan 永远是 REALITY):
--   tls_mode           REALITY(与 VLESS 同一套握手目标与密钥对)/ CERT(正式证书)/ SELF_SIGNED(面板生成的自签证书,
--                      客户端固定指纹)。别的协议为空串。
--   tls_server_name    证书模式的 SNI。
--   tls_cert_pem       证书链(公开信息,明文存);tls_key_encrypted 是私钥(主密钥加密,与 REALITY 私钥同级)。
--   deployed_tls_*     节点上【当前正在生效】的那一份,由部署成功写入。订阅只看它 —— 自签证书的指纹必须与
--                      节点上跑着的那张一致,改了证书还没下发时订阅仍按旧证书固定。
CREATE TABLE node_inbounds_new (
    id      INTEGER PRIMARY KEY AUTOINCREMENT,
    node_id INTEGER NOT NULL REFERENCES nodes(id) ON DELETE CASCADE,

    -- 以下各列的含义与迁移 0019 / 0030 / 0031 / 0032 / 0052 / 0059 / 0060 / 0061 完全一致,注释不再重复。
    tag          TEXT NOT NULL,
    display_name TEXT NOT NULL,

    -- 这次重建唯一放宽的约束:protocol 多收一个 ANYTLS。取值必须与 singbox.ParseProtocol 收的一字不差。
    protocol TEXT NOT NULL DEFAULT 'VLESS_REALITY'
        CHECK (protocol IN ('VLESS_REALITY', 'SHADOWSOCKS', 'SNELL', 'TROJAN', 'ANYTLS')),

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

    -- 这次重建放宽的约束之一:多收一个 RELAY。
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
    chain_target_legacy_port, traffic_rate_pct, deployed_rate_separated, egress_mode, deployed_egress_mode, chain_target_egress_id)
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
    chain_target_legacy_port, traffic_rate_pct, deployed_rate_separated, egress_mode, deployed_egress_mode, chain_target_egress_id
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
