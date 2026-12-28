# LiteBox Agent 部署与验收

## 部署与升级

1. 备份主控数据库和密钥，先升级主控。0065 增加动态监控列。0066 将 PostgreSQL 的开机去重序号扩为 BIGINT，SQLite 已支持 64 位整数。使用 PostgreSQL 的 v25.1.0 主控可能无法接收已开机约 25 天以上节点的新版上报。升级至 v25.1.1 后 Agent 会自动重试，无需重装或重启节点。回退主控版本时恢复配套备份。
2. 用 `VERSION=你的版本 bash scripts/build-agent.sh` 生成 amd64 和 arm64 静态二进制。发布包使用同一构建流程。主控前置代理须将 `POST /agent/v1/report` 连同 Authorization、Content-Type 原样转发，允许 HTTP/1.1 长连接。无需 WebSocket、额外心跳或入站端口。公网使用有效 HTTPS 证书。
3. 新节点先在概览中探测，再手动启用。可见内存门槛为 96 MiB。容器若有更低的已知有效上限，按更低值检查。64 MB 节点保留 SSH。系统需有 OpenRC 或 systemd。安装服务需要管理员权限，基本指标仅读取内核接口，可用普通用户运行独立进程。
4. 已装节点逐台升级。要保留自定义配置、令牌和旧队列，核对发布清单中的 SHA256 后将对应架构的文件传到 `/opt/litebox/litebox-agent.new`，再在节点运行下列命令。只重启监控服务。可事先备份旧二进制。暂时回退旧 Agent 时应重新签发令牌重建序号水位，避免低序号被当作旧样本。
5. 检查最后上报时间、版本、RSS 和监控来源。卸载会作废令牌，删除 Agent 自有配置、状态、服务与二进制。代理进程继续运行。

```sh
set -eu
cd /opt/litebox
chmod 0755 litebox-agent.new
./litebox-agent.new -version
./litebox-agent.new -once
mv -f litebox-agent.new litebox-agent
if command -v systemctl >/dev/null; then
  systemctl restart litebox-agent
else
  rc-service litebox-agent restart
fi
```

原有 JSON 配置直接可用。文件 `/etc/litebox-agent/agent.json` 权限保持 0600，保留原来的 server、token、node_id、iface。修改后重启监控服务。下例只展示可选的 monitor 对象。

```json
{
  "monitor": {
    "mode": "normal",
    "dynamic_report": true,
    "eco_interval": 10,
    "realtime_interval": 1,
    "realtime_ttl": 30,
    "cpu_interval": 5,
    "memory_interval": 5,
    "network_interval": 1,
    "disk_interval": 60,
    "load_interval": 10,
    "connection_interval": 10,
    "system_info_interval": 21600,
    "mount": "/",
    "interfaces": [],
    "exclude_interfaces": ["lo"],
    "report_peak": true,
    "prefer_cgroup": true,
    "connect_timeout": 10,
    "write_timeout": 5,
    "reconnect_min": 1,
    "reconnect_max": 60,
    "reconnect_jitter": true,
    "file_enabled": false,
    "max_size_mb": 1,
    "max_files": 3
  }
}
```

- 时间单位均为秒。常规周期默认跟随主控系统设置。需要本地固定 15 秒时，使用 `"mode":"normal","normal_interval":15,"dynamic_report":false`。eco 使用本地节能周期，realtime 固定为本地实时周期。三个周期范围均为 1–60 秒。实时周期设为 3 可以拒绝远端每秒上报要求。零值沿用默认值，非法范围拒绝启动。
- 主控每次应答携带最终订阅要求，节点只接受 1 或 3。主控合并多个浏览器的有效租约。页面每 10 秒续租，异常退出 30 秒自动失效，正常退出保留 2 秒缓冲。前端切到后台时暂停轮询，恢复可见时重订。定时收发按单调时钟运行。在途请求只允许一个，下一次应答前沿用当前周期。租约过期、断线或重连恢复本地常规周期。
- 默认网卡每 10 秒重查 IPv4 和 IPv6 路由，每个地址族取优先级最高的可用出口，去重并排除回环及常见虚拟设备。手动列表如 `["eth0","eth1"]` 优先于旧 iface。手动指定时选择同一层的网卡，避免同时选隧道和承载它的接口。网卡名或 ifindex 变化、任意计数器回退时，清掉区间峰值并重建基线。若容器隐藏 ifindex，且同名网卡两次采样之间重建并超过旧计数器，无法可靠识别该次重建。
- CPU 按 cgroup 用量增量除以可用核数和实际时间，v1 读 cpuacct，v2 读 cpu.stat。根 cgroup 与 Agent 所在的服务组分开，避免把 systemd 对本服务的 48 MiB 限额当成整机内存。内存扣除 inactive_file。Swap 单独统计。容器根不可见或权限不足时回退 /proc 并标记不确定性。硬盘只统计一个绝对挂载点，容器显示 statfs 容量并标明配额未核实。
- 主控根据已配置的受信代理策略记录上报请求来源地址，NAT 或反代环境仅代表主控看到的来源，不改变节点管理地址或订阅地址。无需第三方 IP 查询。每分钟复查可用核数、内存门槛和开机时长。
- 常规模式下 CPU 和内存默认每 5 秒，Swap、负载及套接字每 10 秒，磁盘每分钟。实时分别为 1、5、30 秒。网卡默认每秒。套接字数是 sockstat 的 inuse，不等于已建立的 TCP 会话数。
- 日志默认仅标准输出，保留启动、连接和限频异常。显式启用文件日志后写入状态目录下的 agent.log，默认每份 1 MiB，最多三份。认证信息和服务器返回正文不进入日志。

## 协议和历史

默认仍以 v1 注册。旧主控忽略附加字段并返回原有上报间隔。确认对端是旧主控后，后续 v1 样本只附加 cap 能力位，主控在线升级时可重新发起注册。旧 Agent 连接新主控仍执行原来的确认和去重。主控返回 `compact=1` 后，使用相同 HTTPS 路径和令牌发送 `application/vnd.litebox.metrics+json`，不重复静态信息。协议字段见 `internal/agentproto/monitor.go`。主控丢失注册信息时响应 409，下一次重试重新注册。旧磁盘队列每批最多 120 条，确认后清理。新样本仅保留最新状态，永不追加本地历史。

常规时每分钟写一次历史，首包、重启、网卡重置和采样断点单独处理。CPU、内存使用量、负载和速率按实际采样跨度加权。原始计数器基线、流量差和去重序号在同一事务中保存。实时帧的确认表示已被主控接收，之后一分钟内若主控意外退出，未归档的细粒度状态会丢失。同一开机和同一网卡下，断线期间的流量仍可由两端计数器恢复。没有连续计数器时 rx_delta、tx_delta 为 -1，agent_gap 标出时间缺口。与用户计费和主机额度独立。

`-once` 可离线查看当前值。metrics.err 是按位组合的降级标志。

| 位值 | 含义 |
| ---: | --- |
| 1 | CPU 采集失败或容器口径不确定 |
| 2 | 内存采集失败或口径不确定 |
| 4 | 网卡不可用 |
| 8 | 磁盘不可用 |
| 16 | 容器磁盘配额未核实 |
| 32 | 套接字统计不可用 |
| 64 | 负载不可用 |
| 128 | Swap 不可用或口径不确定 |
| 256 | 运行时间不可用 |

## 在 Linux 复测

在开发机仓库根目录编译，按目标修改 GOARCH。只将测试程序放入测试机的独立临时目录。无需安装服务，不读取真实节点令牌。测试主控会在本机回环地址创建临时监听。

```sh
export CGO_ENABLED=0 GOOS=linux GOARCH=amd64
mkdir -p .build
go build -tags nethttpomithttp2 -trimpath -ldflags '-s -w' -o .build/agent ./cmd/litebox-agent
go build -trimpath -ldflags '-s -w' -o .build/bench ./scripts/agentbench
go test -c -tags nethttpomithttp2 -o .build/agent-test ./cmd/litebox-agent
go test -c -ldflags '-s -w' -o .build/panel-test ./internal/httpapi
```

测试机上执行。normal 和 realtime 各运行 30 分钟，recover 前 30 分钟返回 503，最后 90 秒恢复。switch 交替下发 1 秒与 5 秒。长期测试可将秒数改为 86400 或 259200。请分开运行以便核对回环流量。

```sh
set -eu
chmod 700 agent bench agent-test panel-test
./agent -once -config ./unused.json
./agent-test -test.v -test.bench BenchmarkLive -test.benchtime=100x -test.memprofile=heap.out
LITEBOX_TEST_AGENT=./agent ./panel-test -test.run '^TestAgentProcess$' -test.timeout=90s -test.v
./bench -bin ./agent -mode normal -seconds 1800
./bench -bin ./agent -mode realtime -seconds 1800
./bench -bin ./agent -mode recover -seconds 1890
./bench -bin ./agent -mode switch -seconds 320
```

使用 `go test ./scripts/agentbench -bench BenchmarkMetricEncoding -benchmem` 对比合成动态样本的 JSON 编码和手写 Protobuf 线格式。这里只测编码器，不覆盖握手、静态信息和协议升级成本。Protobuf 只由测试导入。

用 `./bench -bin ./before -mode legacy -seconds 1800` 测旧版基线。回环测试使用独立 TLS 测试根证书。CPU 按 Linux amd64/arm64 的 USER_HZ=100 换算，单核满载为 100%。RSS、线程、文件描述符和进程 write_bytes 每秒从 /proc 读取。regularBytes 去掉首包。loIP 是 lo 的 RX 增量，含双向 IP、TCP、TLS、HTTP，可能包含本机其他回环流量。物理网络重传、帧开销和生产证书链的开销需另测。没有观测完整一小时或一月时不要按比例填入实测表。
