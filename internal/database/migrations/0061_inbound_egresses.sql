-- 共享入站多出口(v23.5):一个 sing-box 入口可以同时关联多个出口,用不同的认证凭据区分。
--
-- 每个「入口 + 出口」组合是订阅里一个独立的逻辑节点,但只占这个入口自己那一个监听端口。
-- sing-box 按认证身份(auth_user)把每个出口的用户分流到各自的出站;没匹配上任何出口的连接一律拒绝,
-- 不回落到 direct —— 回落的话一条配错的凭据会悄悄从入口机自己的 IP 出去,而用户以为走的是家宽。
--
-- egress_mode 默认 FIXED:存量入口一个字节都不变(节点配置、订阅、流量口径全部逐字节相同)。
-- deployed_egress_mode 由部署成功写入,订阅只按它展开 —— 改成多出口到下发成功之间,节点上还是旧的那一份。
ALTER TABLE node_inbounds ADD COLUMN egress_mode TEXT NOT NULL DEFAULT 'FIXED'
    CHECK (egress_mode IN ('FIXED', 'MULTI'));
ALTER TABLE node_inbounds ADD COLUMN deployed_egress_mode TEXT NOT NULL DEFAULT 'FIXED'
    CHECK (deployed_egress_mode IN ('FIXED', 'MULTI'));
-- 链到一个多出口落地时选的是它的哪一个出口(链路凭据在落地上按它路由)。0 / NULL = 没选。
ALTER TABLE node_inbounds ADD COLUMN chain_target_egress_id INTEGER;
ALTER TABLE node_mieru_inbounds ADD COLUMN chain_target_egress_id INTEGER;
-- 认证终点换走时暂时保留的那份链路凭据,在多出口落地上按它原来选的出口分流(0 / NULL = 没选)。
ALTER TABLE chain_credential_holds ADD COLUMN landing_egress_id INTEGER;

-- 出口。id 用 AUTOINCREMENT,删掉的出口 id 永不复用;客户端凭据另由 cred_seed 派生,
-- 即使 id 被复用也不会让一份旧凭据在新出口上重新生效。
--
-- kind:DIRECT(入口机自己出网)、EXTERNAL(外部代理)、INBOUND / RELAY(链到自建入口或经透明转发,
-- 与 node_inbounds.chain_target_* 同一套含义)。target_egress_id 只在目标是多出口入口时有值。
-- deployed 由部署成功写入:订阅只给已经下发到节点上的出口,新加的出口在下发之前不出现。
CREATE TABLE inbound_egresses (
    id                 INTEGER PRIMARY KEY AUTOINCREMENT,
    inbound_id         INTEGER NOT NULL REFERENCES node_inbounds(id) ON DELETE CASCADE,
    kind               TEXT    NOT NULL CHECK (kind IN ('DIRECT', 'EXTERNAL', 'INBOUND', 'RELAY')),
    target_inbound_id  INTEGER,
    target_external_id INTEGER,
    target_relay_id    INTEGER,
    target_endpoint_id INTEGER,
    target_addr_mode   TEXT    NOT NULL DEFAULT '' CHECK (target_addr_mode IN ('', 'ENDPOINT', 'DEFAULT')),
    target_egress_id   INTEGER,
    display_name       TEXT    NOT NULL DEFAULT '',
    sort_order         INTEGER NOT NULL DEFAULT 0,
    enabled            INTEGER NOT NULL DEFAULT 1,
    cred_seed          TEXT    NOT NULL,
    deployed           INTEGER NOT NULL DEFAULT 0,
    created_at         TEXT    NOT NULL,
    updated_at         TEXT    NOT NULL
);
CREATE INDEX idx_inbound_egresses_inbound  ON inbound_egresses(inbound_id);
CREATE INDEX idx_inbound_egresses_external ON inbound_egresses(target_external_id);
CREATE INDEX idx_inbound_egresses_target   ON inbound_egresses(target_inbound_id);

-- 外部代理的可用范围:只允许这些机器把它当出口(或链式落地、转发落地)。一行都没有 = 不限。
-- 典型用法:只在某台主机内网才连得上的 SOCKS5,其他机器拿去用只会得到一条永远连不上的出口。
CREATE TABLE external_proxy_node_scope (
    external_proxy_id INTEGER NOT NULL REFERENCES external_proxies(id) ON DELETE CASCADE,
    node_id           INTEGER NOT NULL REFERENCES nodes(id) ON DELETE CASCADE,
    PRIMARY KEY (external_proxy_id, node_id)
);
CREATE INDEX idx_external_proxy_node_scope_node ON external_proxy_node_scope(node_id);
