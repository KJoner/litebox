-- 入口流量倍率(PG):一个入口上的用户流量按 N 倍计入用户额度(0.1×、1×、2×、10× ……),默认 1×。
--
-- traffic_rate_pct 是百分比(100 = 1×,10 = 0.1×,1000 = 10×),0 表示「计流量但不扣额度」,上限 100 倍。
-- 默认 100:存量入口一个字节都不变 —— 节点配置逐字节相同,用户额度判定逐字节相同。
--
-- sing-box 的用户计数器没有入口维度(user>>>user_000001>>>traffic>>>uplink 是这台机器上全部入口的合计),
-- 所以倍率不是 1× 的入口在下发时把用户名写成「用户代码@入口 id」,让它单独有一份计数器;同步时按这个入口
-- 的倍率折算。Mieru 每个入口本来就是一个独立的 mita 实例,不需要改名。
--
-- 账本(traffic_ledger / traffic_daily)、used_uplink / used_downlink 与节点周期用量仍然是原始字节 ——
-- 倍率只影响用户额度。折算出来的差额 Σ(倍率 − 1) × 原始字节 累计在 proxy_users 的两列里,
-- 计费公式(internal/billing)拿「原始 + 差额」当上行 / 下行合计;周期重置时与封存段一起清零。
-- 差额而不是折算后的总量:零值就是「没有折算」,只读了部分列的地方算出来与升级前一致。
ALTER TABLE node_inbounds ADD COLUMN traffic_rate_pct INTEGER NOT NULL DEFAULT 100
    CHECK (traffic_rate_pct BETWEEN 0 AND 10000);
-- deployed_rate_separated:节点上这个入口的用户名是不是单独计数的写法(由部署成功写入)。
-- 1× 与非 1× 之间切换要下发才生效,而门户要说的是【已经生效】的倍率,与 deployed_unmetered 同一个道理。
ALTER TABLE node_inbounds ADD COLUMN deployed_rate_separated INTEGER NOT NULL DEFAULT 0;
ALTER TABLE node_mieru_inbounds ADD COLUMN traffic_rate_pct INTEGER NOT NULL DEFAULT 100
    CHECK (traffic_rate_pct BETWEEN 0 AND 10000);
ALTER TABLE proxy_users ADD COLUMN billing_rate_adjust_up BIGINT NOT NULL DEFAULT 0;
ALTER TABLE proxy_users ADD COLUMN billing_rate_adjust_down BIGINT NOT NULL DEFAULT 0;
