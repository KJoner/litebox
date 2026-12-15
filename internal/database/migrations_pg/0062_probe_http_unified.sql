-- 出站 HTTP(S) 统一延迟(PG)。
--
-- http_mode 是 HTTP 目标的测法,与 protocol、tcp_mode 一样是一条测量的身份,创建后不可改:
--   REQUEST  V22.6 的请求响应:一次 GET,计时到收到完整响应头(含 DNS、建连、TLS)。默认值,存量全是它;
--   UNIFIED  统一延迟(参考 Clash / mihomo 的 Unified Delay):预热一次 HEAD,在同一条连接上再连发三次,
--            取「发出请求 → 收到响应首字节」的中位数。
-- 两者量的不是同一个东西,不进同一条序列;同一个 URL 可以两种各登记一个。非 HTTP 目标恒为 REQUEST。
ALTER TABLE probe_public_targets ADD COLUMN http_mode TEXT NOT NULL DEFAULT 'REQUEST'
    CHECK (http_mode IN ('REQUEST', 'UNIFIED'));
ALTER TABLE probe_public_targets ADD CONSTRAINT probe_public_targets_http_mode_proto
    CHECK (http_mode = 'REQUEST' OR protocol = 'HTTP');
ALTER TABLE probe_targets ADD COLUMN http_mode TEXT NOT NULL DEFAULT 'REQUEST'
    CHECK (http_mode IN ('REQUEST', 'UNIFIED'));
ALTER TABLE probe_targets ADD CONSTRAINT probe_targets_http_mode_proto
    CHECK (http_mode = 'REQUEST' OR protocol = 'HTTP');

DROP INDEX idx_probe_public_targets_key;
CREATE UNIQUE INDEX idx_probe_public_targets_key ON probe_public_targets(host, protocol, tcp_mode, port, family, url, http_mode);
