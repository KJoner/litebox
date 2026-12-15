-- 出站 HTTP(S) 统一延迟。
--
-- http_mode 是 HTTP 目标的测法,与 protocol、tcp_mode 一样是一条测量的身份,创建后不可改:
--   REQUEST  V22.6 的请求响应:一次 GET,计时到收到完整响应头(含 DNS、建连、TLS)。默认值,存量全是它;
--   UNIFIED  统一延迟(参考 Clash / mihomo 的 Unified Delay):预热一次 HEAD,在同一条连接上再连发三次,
--            取「发出请求 → 收到响应首字节」的中位数。宿主机上有 TUN 透明代理时 Ping / TCPing / 建连量到的是
--            本地握手的假延迟,统一延迟量到的是这条链路上应用层真实的往返。
-- 两者量的不是同一个东西,不进同一条序列;同一个 URL 可以两种各登记一个。非 HTTP 目标恒为 REQUEST。
--
-- 只加列、换唯一索引,不重建表:存量行逐字节不变,旧的 HTTP 目标照旧按请求响应测。
ALTER TABLE probe_public_targets ADD COLUMN http_mode TEXT NOT NULL DEFAULT 'REQUEST'
    CHECK (http_mode IN ('REQUEST', 'UNIFIED') AND (http_mode = 'REQUEST' OR protocol = 'HTTP'));
ALTER TABLE probe_targets ADD COLUMN http_mode TEXT NOT NULL DEFAULT 'REQUEST'
    CHECK (http_mode IN ('REQUEST', 'UNIFIED') AND (http_mode = 'REQUEST' OR protocol = 'HTTP'));

DROP INDEX idx_probe_public_targets_key;
CREATE UNIQUE INDEX idx_probe_public_targets_key ON probe_public_targets(host, protocol, tcp_mode, port, family, url, http_mode);
