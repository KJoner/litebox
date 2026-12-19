package deployment

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/litebox/litebox/internal/billing"
	"github.com/litebox/litebox/internal/singbox"
	"github.com/litebox/litebox/internal/sshx"
)

// checkServiceActive 是健康检查第一步:init 系统认为服务在运行。
func (d *Deployer) checkServiceActive(ctx context.Context, client *sshx.Client, init InitSystem) (string, error) {
	active, state, err := init.IsActive(ctx, client, d.layout)
	if err != nil {
		return "", err
	}
	if !active {
		// 附上最近日志,否则排查时还要再连一次机器。
		logs := stripANSI(init.RecentLogs(ctx, client, d.layout, 20))
		if logs == "" {
			logs = "(取不到日志)"
		}
		return "", fmt.Errorf("服务状态为 %q,最近日志:\n%s", state, logs)
	}
	return state, nil
}

// listeningScript 生成"某端口是否在监听"的判断脚本。
//
// 优先 ss、回落 netstat:ss 属于 iproute2,Alpine 这类最小镜像常常不装,
// 而 busybox 自带 netstat。只用 ss 的话,那种节点上每次健康检查都会
// 判定为"端口未监听",部署因此永远失败并回滚 —— 而服务其实是好的。
//
// 两者的输出格式都随版本变化,这里只做存在性判断,不解析字段。
// ListeningScript 是「此刻有没有人在听这个端口」的单次采样脚本(不轮询)。
// 前置检查里用它查端口占用:那里希望的恰恰是没人听,轮询等的却是服务起来。
//
// udp 为真时查 UDP 表:WireGuard 只听 UDP,拿 TCP 表去查会把每一次健康的部署都判成「端口未监听」并回滚。
func ListeningScript(port int, udp bool) string { return listeningScript(port, udp) }

func listeningScript(port int, udp bool) string {
	flag := "-tln"
	if udp {
		flag = "-uln"
	}
	return fmt.Sprintf(
		`if command -v ss >/dev/null 2>&1; then ss %s 2>/dev/null | grep -q ':%d '; `+
			`else netstat %s 2>/dev/null | grep -q ':%d '; fi && echo listening || echo missing`,
		flag, port, flag, port)
}

// portListenTimeout 是等待代理端口进入监听状态的上限。
//
// 取值只需覆盖"进程已起来但还没 bind"这段窗口。sing-box 实测约 100ms 就绑上,
// 给到 15 秒是留给慢盘、冷启动与 DNS 解析卡顿的余量;真绑不上时无非是
// 多等十几秒才报错,而误判的代价是把一个健康的节点回滚掉。
const portListenTimeout = 15 * time.Second

// checkPortListening 是健康检查第二步:代理端口确实在监听。
//
// 必须轮询而不是采一次样。systemd 的 Type=simple 在进程 exec 出来那一刻就算
// "已启动",此时端口还没 bind;OpenRC 的 supervise-daemon 同理。
// 单次瞬时采样在低延迟链路上会稳定失败 —— 主控离节点越近,从重启返回到发出
// 这次检查的间隔越短,越容易抢在 bind 之前。实测主控与节点同区域时,
// 两者相距不到 100ms,而 bind 恰好也要 100ms 左右,于是每次部署都判失败并回滚。
//
// 轮询在节点上一次完成,不是每秒一个往返 —— 跨洲链路上后者本身就要几百毫秒。
// CheckPortListening 是给部署事务之外的调用方用的同一份判据。
//
// 导出它而不是让别处自己拼一句 ss/netstat:那个脚本里有两件必须写对的事
// —— 回落 netstat(Alpine 这类最小镜像不装 iproute2),以及**轮询而不是
// 单次采样**(服务刚起来时端口还没 bind,主控离节点越近越容易抢在前面,
// 实测同区域时每次都判失败)。各写一遍的话,漏掉后者的那一处会
// 稳定地把一个健康的服务判成没起来。
func CheckPortListening(ctx context.Context, client *sshx.Client, port int, udp bool) (string, error) {
	return (&Deployer{}).checkPortListeningOn(ctx, client, port, udp)
}

func (d *Deployer) checkPortListening(ctx context.Context, client *sshx.Client, port int) (string, error) {
	return d.checkPortListeningOn(ctx, client, port, false)
}

func (d *Deployer) checkPortListeningOn(ctx context.Context, client *sshx.Client, port int, udp bool) (string, error) {
	attempts := int(portListenTimeout / time.Second)
	script := fmt.Sprintf(`i=0
while [ $i -lt %d ]; do
  if [ "$(%s)" = listening ]; then echo "listening $i"; exit 0; fi
  i=$((i+1)); sleep 1
done
echo missing`, attempts, listeningScript(port, udp))

	// 远端要循环等待,超时必须留出余量,否则命令自己先被掐断。
	runCtx, cancel := context.WithTimeout(ctx, portListenTimeout+20*time.Second)
	defer cancel()

	result, err := client.Run(runCtx, sshx.NewCommand("sh", "-c", script))
	if err != nil {
		return "", err
	}
	detail, err := parseListenResult(result.Stdout, port)
	if udp && err == nil {
		detail = "UDP " + detail
	} else if udp {
		err = fmt.Errorf("UDP %w", err)
	}
	return detail, err
}

// parseListenResult 解析轮询脚本的输出:"listening <等待秒数>" 或 "missing"。
func parseListenResult(out string, port int) (string, error) {
	fields := strings.Fields(out)
	if len(fields) == 0 || fields[0] != "listening" {
		return "", fmt.Errorf("端口 %d 在 %s 内未进入监听状态", port, portListenTimeout)
	}
	// 等待秒数不为零时写进详情:部署记录里看到"等待 8 秒"就该去查节点为什么起得慢,
	// 而不是等它某天真的超过 15 秒变成部署失败才反应过来。
	if len(fields) > 1 && fields[1] != "0" {
		return fmt.Sprintf("端口 %d 正在监听(等待 %s 秒)", port, fields[1]), nil
	}
	return fmt.Sprintf("端口 %d 正在监听", port), nil
}

// dialLabel 是拨测步骤名里的协议部分。
func dialLabel(p singbox.Protocol) string {
	switch p {
	case singbox.ProtocolShadowsocks:
		return "Shadowsocks"
	case singbox.ProtocolSnell:
		return "Snell"
	case singbox.ProtocolTrojan:
		return "Trojan"
	case singbox.ProtocolAnyTLS:
		return "AnyTLS"
	case singbox.ProtocolWireGuard:
		return "WireGuard"
	default:
		return "VLESS"
	}
}

// checkDial 是健康检查第三步:用真实用户凭据发起一次真实连接。
//
// 这一步不可省略。Phase 0 实测:把 flow 写成非法值后,sing-box check 通过、
// systemd active、端口正常监听,但所有用户连接全部失败 —— 前两步检查会把
// 一个完全不可用的节点判定为健康。
//
// 做法:在节点上临时起一个 sing-box 客户端进程,主控经 SSH 通道连它的 SOCKS 端口,
// 通过代理 CONNECT 到设置里的拨测目标,**在隧道里真的取一次 HTTP 响应**
// (默认 gstatic 的 generate_204,见 httpprobe.go)。终点在外面而不是本机 sshd,
// 于是它验的是「用户连上之后能不能上网」,而且四种链路形态打的是同一个东西。
//
// 协议只影响探测配置里的那一个出站 —— 客户端是节点上已有的 sing-box 二进制,
// 主控侧不需要实现任何协议。
//
// 【它测不出什么】:客户端与服务端在同一台机器上,共用同一个时钟,
// 所以 Shadowsocks 2022 的时间戳窗口问题在这里恒定通过。那一类失效
// 由部署事务开头的 checkClockSkew 负责。
func (d *Deployer) checkDial(
	ctx context.Context, client *sshx.Client, req Request,
	inbound singbox.InboundParams, target ProbeTarget, init InitSystem,
) (string, error) {
	if len(inbound.Users) == 0 && !inbound.SharedCredential() && !wgInbound(inbound) {
		return "", errNoProbeUser
	}
	// 共享凭据的入站没有"这次用谁的凭据"这个问题 —— 凭据是 psk 本身。
	// 取一个零值 User 传下去,probeOutbound 在共享模式下不会碰它。
	var probeUser singbox.User
	if len(inbound.Users) > 0 {
		probeUser = inbound.Users[0]
	}
	if wgInbound(inbound) {
		// WireGuard 用入口自带的拨测 peer,不借用户的密钥(见 singbox.WGProbeCode)。
		var err error
		if probeUser, err = singbox.WGProbeUser(inbound.WGPrivateKey); err != nil {
			return "", err
		}
	}

	probePort, err := d.pickProbePort(ctx, client)
	if err != nil {
		return "", err
	}

	probeConfig, err := buildProbeConfig(inbound, target, probeUser, probePort)
	if err != nil {
		return "", err
	}
	probePath := d.layout.probeConfigPath()
	if err := singbox.ValidateRemotePath(probePath); err != nil {
		return "", err
	}
	if err := client.Upload(ctx, probePath, probeConfig, 0o600); err != nil {
		return "", fmt.Errorf("上传探测配置: %w", err)
	}
	// 探测配置含明文 UUID,用完立即删除。
	defer client.Run(context.WithoutCancel(ctx), sshx.NewCommand("rm", "-f", probePath))

	start, err := client.Run(ctx, sshx.NewCommand("sh", "-c",
		fmt.Sprintf("nohup %s run -c %s >/dev/null 2>&1 & echo $!", d.layout.BinaryPath, probePath)))
	if err != nil {
		return "", fmt.Errorf("启动探测客户端: %w", err)
	}
	pid := strings.TrimSpace(start.Stdout)
	if pid == "" {
		return "", errors.New("启动探测客户端失败:未取得进程号")
	}
	defer client.Run(context.WithoutCancel(ctx), sshx.NewCommand("kill", pid))

	// 等待探测客户端把 SOCKS 端口拉起来。
	if err := waitPortReady(ctx, client, probePort); err != nil {
		return "", err
	}

	probeURL, err := d.probeURL(ctx)
	if err != nil {
		return "", err
	}
	banner, retries, err := dialWithRetry(ctx, client, probePort, probeURL)
	if err != nil {
		// **拨测失败时把服务端日志带上。**
		//
		// 拨测只能看到"连不通"这个结果,而原因全在节点那一侧的 sing-box
		// 日志里,一行就写清楚了。不带上的话,管理员拿到的是
		// 「SOCKS5 CONNECT 被拒绝(应答码 1)」—— 那句话准确但没有方向,
		// 而真正的原因可能是 REALITY 握手目标解析不了、凭据不匹配、
		// 或者 flow 写错,三件事要做的处置完全不同。
		//
		// 已经踩过一次:一台节点的 DNS 挂了,sing-box 日志里明明白白写着
		// "REALITY: failed to dial dest: lookup www.fastly.com ... connection refused",
		// 而面板只报了"VLESS 链路不通",于是排查从节点日志开始绕了一大圈。
		//
		// **链式入站还要多一步。** 那条链路有三跳,断在哪一跳报出来都是同一句
		// 「未取到 HTTP 响应: EOF」,而它们要人做的事在两台不同的机器上 ——
		// 见 chaindial.go。二分诊断打的仍然是本机 sshd(靠主机密钥分辨
		// "到没到落地"),所以只有这一处还需要本机 sshd 的端口。
		chainNote := ""
		if target.Chain != nil {
			// 第一跳就没通时不做二分 —— 那一跳是后两跳的前提,
			// 诊断只会以同样的方式再失败一次,白等一轮。
			verdict := chainHopUnknown
			localSSHPort := 0
			firstHopOK := firstHopReached(err)
			// WireGuard 入口与 WireGuard 落地都不放行回环目标(否则用户连得到节点自己的端口),二分诊断打的正是
			// 回环 —— 那一下必然不通,拿它下结论就是错的。
			if firstHopOK && !wgInbound(inbound) && !target.Chain.NoLoopback {
				localSSHPort = probeTargetPort(ctx, client, req.SSHPort)
				verdict = d.diagnoseChainHop(ctx, client, req.NodeID, probePort, localSSHPort)
			}
			chainNote = chainDialNote(inbound, target.Chain, probeURL.Raw, localSSHPort, verdict, firstHopOK)
		}
		hint := dialFailureHint(
			chainNote,
			nodeLogNote(ctx, client, init, d.layout, inbound),
		)
		if hint != "" {
			return "", fmt.Errorf("%w;%s", err, hint)
		}
		return "", err
	}
	who := "用户 " + probeUser.Code
	if inbound.SharedCredential() {
		// 说"共享凭据"而不是某个用户代码:这一次拨测用的确实不是任何人的
		// 凭据,写一个用户名进去会让部署记录说一件不成立的事。
		who = "共享凭据"
	}
	if wgInbound(inbound) {
		who = "拨测专用 peer"
	}
	detail := fmt.Sprintf("%s 拨测成功(目标 %s,%s)", who, probeURL.Raw, banner)
	if retries > 0 {
		// 重试过就要说出来。第一次就成功与"等了 18 秒才成功"是两种健康度,
		// 而后者说明这台机器上有东西在拦拨测 —— 不写出来没人会去查。
		detail += fmt.Sprintf(",第 %d 次尝试才通过", retries+1)
	}
	return detail, nil
}

// prefixIfSet 只在内容非空时加前缀 —— 否则会产出一个只有标题没有内容的段落。
func prefixIfSet(prefix, body string) string {
	if strings.TrimSpace(body) == "" {
		return ""
	}
	return prefix + body
}

// nodeLogNote 把节点上与这个入站有关的错误行整理成一段。
//
// **一行都没挑到的时候也要说话,而且这一句本身就是结论。** 拨测失败而入站
// 一条错都没报,说明入站根本没有拒绝这次连接 —— 问题在它后面那一跳
// (链式出站,或者目标那一侧)。静默省略的话,管理员看到的是"日志那一段
// 不见了",于是先怀疑日志没取到,然后去查一个根本没坏的地方。
//
// 所以「取不到日志」与「取到了但没有相关行」必须分开:前者说明不了任何事,
// 后者是一条真正的线索。
func nodeLogNote(
	ctx context.Context, client *sshx.Client, init InitSystem, layout Layout, in singbox.InboundParams,
) string {
	lines, ok := recentInboundLogs(ctx, client, init, layout, in)
	if wgInbound(in) && ok && strings.TrimSpace(lines) == "" {
		// 别的协议「一行都没有」说明入站收下了这次连接;WireGuard 握手失败时服务端一个字都不写
		// (协议本身就不回应认不出的包),所以这里没有日志什么都说明不了,不能照着那句结论说。
		return "节点上的 sing-box 日志里没有这次拨测的错误行 —— WireGuard 握手不成功时服务端不写日志," +
			"所以这说明不了断在哪一跳。先看 UDP 端口在这台机器上有没有被别的程序或防火墙规则截走。"
	}
	return logNoteFrom(lines, ok, in.Tag)
}

// logNoteFrom 决定这一段日志该怎么说。
//
// 拆成纯函数才好写测试 —— 这三档的差别不在"多一句少一句",而在它把人
// 送去查哪里:两种空的形状长得一模一样,而其中一种是结论、另一种什么都
// 不是。与 penaltyNoteFrom 拆出来是同一条道理。
func logNoteFrom(lines string, gotLogs bool, tag string) string {
	if !gotLogs {
		return ""
	}
	if strings.TrimSpace(lines) == "" {
		return "节点上的 sing-box 日志里没有「" + tag + "」的错误行 —— " +
			"入站本身没有拒绝这次连接,问题在它之后的那一跳。"
	}
	return "节点上的 sing-box 日志:\n" + lines
}

// firstHopReached 回答「隧道到底建起来了没有」。
//
// **这个判断是载重的**:归因里那句"① 这次是通的"直接靠它,而说反了会把
// 排查送到另一台机器上。所以它只有这一处实现,判据是 errProxyLegFailed
// 这个哨兵而不是错误文本 —— 那些措辞有一半不在我们手里。
func firstHopReached(err error) bool {
	return !errors.Is(err, errProxyLegFailed)
}

// recentInboundLogs 取最近日志里与这个入站有关的几行。
//
// 只挑相关行:一次部署会重启服务,日志里前面全是启动信息,而真正有用的
// 是拨测那一刻那个入站报的错。
//
// 第二个返回值是**日志本身取到了没有**,它与"取到了但一行都不相关"是两回事
// —— 后者说明入站没有拒绝这次连接,而那是一条线索,不是"没材料"。
func recentInboundLogs(
	ctx context.Context, client *sshx.Client, init InitSystem, layout Layout, in singbox.InboundParams,
) (string, bool) {
	if init == nil {
		return "", false
	}
	raw := stripANSI(init.RecentLogs(ctx, client, layout, 40))
	if strings.TrimSpace(raw) == "" {
		return "", false
	}
	if wgInbound(in) {
		return pickWGProbeLogLines(raw, in.ID), true
	}
	return pickInboundLogLines(raw, in.Tag), true
}

// wgInbound 表示这个入站是 WireGuard:它的拨测凭据、日志形状与回环规则都和代理协议不同。
func wgInbound(in singbox.InboundParams) bool { return in.Protocol == singbox.ProtocolWireGuard }

// pickWGProbeLogLines 挑出拨测 peer 那几行。WireGuard 端点的错误行不带入站 tag、来源是隧道地址,
// 认得出是谁的只有逐 peer 的出站名(wg:~probe_000000@<入口>)。真实用户的行同样不能带回去。
func pickWGProbeLogLines(raw string, inboundID int64) string {
	mark := singbox.WGOutboundPrefix + billing.RouteOnlyPrefix + singbox.WGProbeCode + "@" + strconv.FormatInt(inboundID, 10)
	return lastLines(raw, func(line string) bool {
		i := strings.Index(line, mark)
		if i < 0 || !strings.Contains(line, "ERROR") {
			return false
		}
		// @5 不能匹配到 @51。
		rest := line[i+len(mark):]
		return rest == "" || rest[0] < '0' || rest[0] > '9'
	})
}

// pickInboundLogLines 从日志里挑出与某个入站有关的错误行。
//
// 拆成纯函数是为了能对着**真机上抓到的那几行**写测试 —— 挑错行的代价
// 不是"少一点信息",而是把排查引向另一个入口,或者一堆无关的启动信息。
func pickInboundLogLines(raw, tag string) string {
	if raw == "" || tag == "" {
		return ""
	}
	return lastLines(raw, func(line string) bool {
		if !strings.Contains(line, tag) || !strings.Contains(line, "ERROR") {
			return false
		}
		// **只要探测客户端自己那几条。**
		//
		// 探测客户端跑在节点本机、连的是 127.0.0.1:<入站端口>,所以它的连接
		// 一定记成 "from 127.0.0.1:xxxxx"。不加这一条的话,同一个入站上
		// 真实用户的报错会被当成这次拨测的原因带回去 —— 已经发生过一次:
		// 带回了三行【用户】的连接(时长 10m10s、7m57s),而那与拨测毫无关系,
		// 只会把排查引向完全错误的方向。宁可什么都不带,也不能带错的。
		return strings.Contains(line, "from 127.0.0.1:")
	})
}

// lastLines 取符合条件的最后三行。
func lastLines(raw string, keep func(line string) bool) string {
	var picked []string
	for _, line := range strings.Split(raw, "\n") {
		if keep(line) {
			picked = append(picked, strings.TrimSpace(line))
		}
	}
	if len(picked) == 0 {
		return ""
	}
	// 最多三行:同一个错误通常会连着出现好几次,而重复的行没有信息量。
	// 留最后几条 —— 最近的那次才是这次拨测触发的。
	if len(picked) > 3 {
		picked = picked[len(picked)-3:]
	}
	return strings.Join(picked, "\n")
}

// stripANSI 去掉日志里的终端颜色转义。
//
// sing-box 的日志带颜色码,而这些日志会进部署记录、进推送、进浏览器 ——
// 那几个地方都不认它们,渲染出来是一串 [31m 之类的垃圾,把真正的错误
// 挤在中间更难看清。节点上的原始日志一个字节不动,只在往回带的时候擦掉。
func stripANSI(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] != 0x1b {
			b.WriteByte(s[i])
			continue
		}
		// CSI 序列:ESC [ 参数… 终止字母。
		j := i + 1
		if j < len(s) && s[j] == '[' {
			j++
			for j < len(s) && (s[j] == ';' || (s[j] >= '0' && s[j] <= '9')) {
				j++
			}
			if j < len(s) {
				i = j // 跳到终止字母,由循环的 i++ 越过它
				continue
			}
			// 没有终止字母:日志被截断了,后面没有正文可留。
			break
		}
		// 孤立的 ESC:**只丢它自己**。这里不能跳过下一个字节 ——
		// 那会把紧跟其后的正文一起吃掉,而日志被截断时正好会出现这种形状。
	}
	return b.String()
}

// probeTargetPort 返回节点本机可连的 sshd 端口。
//
// 不能直接用面板连节点时填的那个 SSH 端口:NAT 小鸡上它是服务商映射出来的
// 外部端口,节点自己的 127.0.0.1 上没有任何东西监听它。拿它当拨测目标会一律
// 读到 EOF —— 而那看起来完全就是"VLESS 链路不通",于是一个健康的节点被判为
// 部署失败并回滚,且每次重试都一样。
//
// sshd 会在会话环境里给出 "客户端IP 客户端端口 服务端IP 服务端端口",
// 第四段就是节点本机真正监听的那个端口。取不到时回落到调用方给的值:
// 直连节点上两者本来就相同。
func probeTargetPort(ctx context.Context, client *sshx.Client, fallback int) int {
	result, err := client.Run(ctx, sshx.NewCommand("sh", "-c", `printf %s "$SSH_CONNECTION"`))
	if err != nil {
		return fallback
	}
	fields := strings.Fields(result.Stdout)
	if len(fields) < 4 {
		return fallback
	}
	port, err := strconv.Atoi(fields[3])
	if err != nil || port < 1 || port > 65535 {
		return fallback
	}
	return port
}

var errNoProbeUser = errors.New("配置中没有用户,无法进行拨测")

// errProxyLegFailed 标记「失败发生在进入隧道之前」——
// 也就是探测客户端到目标那一跳(SOCKS 握手 / CONNECT)就没通。
//
// 反过来(没有这个标记)说明隧道建起来了:那一跳的握手、TLS/REALITY 与
// 入站凭据全都成立,因为 sing 的 LazyConn 要等出站真的建立起来才写
// 成功应答。这句话对刚改过握手目标的人尤其要紧 —— 不说出来的话,
// 他第一个怀疑的一定是刚动过的那一栏。
var errProxyLegFailed = errors.New("拨测未能进入隧道")

// proxyLegError 给上面那个标记做载体,而且**一个字都不改错误文本**。
//
// dialThroughProxy 同时服务三条链路(自建入站的拨测、nginx 透传、Mieru),
// 措辞在三处的含义并不一样 —— "入站"在中转那条链路上根本不存在。
// 用 fmt.Errorf("%w:%w", ...) 会把标记的文本一起拼进去,于是加一个内部判据
// 顺带改掉了另外两条链路给管理员看的那句话。标记只给 errors.Is 看。
type proxyLegError struct{ err error }

func (e proxyLegError) Error() string   { return e.err.Error() }
func (e proxyLegError) Unwrap() []error { return []error{errProxyLegFailed, e.err} }

// pickProbePort 在节点上找一个空闲的回环端口给探测客户端用。
func (d *Deployer) pickProbePort(ctx context.Context, client *sshx.Client) (int, error) {
	// 在 39000~39050 中挑一个当前没被监听的端口。
	// 同样要兼容没有 ss 的最小镜像,监听表只取一次以免每个端口都起一个进程。
	script := `listen=$(if command -v ss >/dev/null 2>&1; then ss -tln 2>/dev/null; ` +
		`else netstat -tln 2>/dev/null; fi)
for p in $(seq 39000 39050); do
  echo "$listen" | grep -q ":$p " || { echo $p; exit 0; }
done
exit 1`
	result, err := client.Run(ctx, sshx.NewCommand("sh", "-c", script))
	if err != nil {
		return 0, err
	}
	if result.ExitCode != 0 {
		return 0, errors.New("节点上找不到可用的探测端口")
	}
	port, err := strconv.Atoi(strings.TrimSpace(result.Stdout))
	if err != nil {
		return 0, fmt.Errorf("解析探测端口: %w", err)
	}
	return port, nil
}

func waitPortReady(ctx context.Context, client *sshx.Client, port int) error {
	// busybox 的 sleep 支持小数,但为稳妥起见这里退到整秒轮询。
	script := fmt.Sprintf(
		`for i in $(seq 1 15); do [ "$(%s)" = listening ] && exit 0; sleep 1; done; exit 1`,
		listeningScript(port, false))
	result, err := client.Run(ctx, sshx.NewCommand("sh", "-c", script))
	if err != nil {
		return err
	}
	if result.ExitCode != 0 {
		return fmt.Errorf("探测客户端未能在超时内监听 %d 端口", port)
	}
	return nil
}

// buildProbeConfig 生成探测用的 sing-box 客户端配置。
func buildProbeConfig(
	inbound singbox.InboundParams, target ProbeTarget, user singbox.User, probePort int,
) ([]byte, error) {
	out, err := probeOutbound(inbound, target, user)
	if err != nil {
		return nil, err
	}
	cfg := map[string]any{
		"log": map[string]any{"level": "error", "timestamp": true},
		"inbounds": []any{map[string]any{
			"type":        "mixed",
			"tag":         "probe-in",
			"listen":      "127.0.0.1",
			"listen_port": probePort,
		}},
	}
	addProbeOutbounds(cfg, out)
	return json.MarshalIndent(cfg, "", "  ")
}

// addProbeOutbounds 把出站放进探测配置。WireGuard 在 sing-box 里是顶层的 endpoint 而不是 outbound;
// 只有端点时要显式写明默认去向 —— 不写的话 sing-box 会自己补一个 direct 当默认出站,拨测就变成了
// 「节点直连那个网址」,对一条根本不通的 WireGuard 线路报成功。
func addProbeOutbounds(cfg map[string]any, outs ...map[string]any) {
	outbounds, endpoints := []any{}, []any{}
	for _, o := range outs {
		if o["type"] == "wireguard" {
			endpoints = append(endpoints, o)
		} else {
			outbounds = append(outbounds, o)
		}
	}
	if len(outbounds) > 0 {
		cfg["outbounds"] = outbounds
	}
	if len(endpoints) == 0 {
		return
	}
	cfg["endpoints"] = endpoints
	if _, ok := cfg["route"]; !ok {
		cfg["route"] = map[string]any{"final": endpoints[0].(map[string]any)["tag"]}
	}
}

// probeOutbound 生成探测出站。
//
// 参数一律取自【本次即将部署的那份配置】里这个入站的输入,而不是数据库里的
// 当前值 —— 拨测要验证的正是刚刚写上去的那一份。
//
// 协议细节(Snell 的客户端版本翻译、SS 的 password 拼接、REALITY 那一段)全在 singbox.ClientOutbound 里,
// 与节点配置里的链式出站、透明转发的拨测客户端是同一个函数 —— 三处各拼一份的话,
// 某天改了一处,拨测就会用一份与真实客户端不一样的参数去测。
func probeOutbound(
	inbound singbox.InboundParams, target ProbeTarget, user singbox.User,
) (map[string]any, error) {
	c, err := singbox.SelfClient(inbound, target.RealityPublicKey, user, "127.0.0.1", inbound.ListenPort)
	if err != nil {
		return nil, fmt.Errorf("探测客户端:%w", err)
	}
	out, err := singbox.ClientOutbound(c, "probe-out")
	if err != nil {
		return nil, fmt.Errorf("探测客户端:%w", err)
	}
	return out.AsMap()
}

// socksReplyMeaning 把 RFC 1928 的应答码翻译成人话。
//
// 光给一个数字等于让人去查 RFC。而这几个码指向的排查方向完全不同:
// "连接被拒绝"说明那一跳真的到了目标而目标不听,"不允许"说明是被
// 某一跳的策略挡下来的 —— 后者在机场线路上很常见。
func socksReplyMeaning(code byte) string {
	switch code {
	case 0x01:
		return "代理端内部错误"
	case 0x02:
		return "被规则拒绝(这一跳不允许连到那个目标)"
	case 0x03:
		return "网络不可达"
	case 0x04:
		return "主机不可达"
	case 0x05:
		return "目标拒绝连接"
	case 0x06:
		return "TTL 过期"
	case 0x07:
		return "不支持的命令"
	case 0x08:
		return "不支持的地址类型"
	}
	return "未知原因"
}

// dialThroughProxy 经 SSH 通道连到节点上的 SOCKS5 端口,CONNECT 到拨测目标后
// **在隧道里取一次 HTTP 响应**(见 httpprobe.go)。
//
// 连接是这样叠起来的:面板 → SSH direct-tcpip → 节点上探测客户端的 socks
// 入站 → 被测的那个入站 / 转发 → 出口 → 拨测目标。TLS 与 HTTP 都在面板
// 这一侧做,节点上跑的只是一个普通的 sing-box 客户端。
func dialThroughProxy(
	ctx context.Context, client *sshx.Client, socksPort int, target ProbeURL,
) (string, error) {
	return dialThroughProxyAs(ctx, client, socksPort, target, "", "")
}

// dialThroughProxyAs 与 dialThroughProxy 相同,带 SOCKS5 用户名密码(多出口拨测用)。
func dialThroughProxyAs(
	ctx context.Context, client *sshx.Client, socksPort int, target ProbeURL, username, password string,
) (string, error) {
	conn, err := client.DialThrough("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(socksPort)))
	if err != nil {
		return "", fmt.Errorf("连接探测客户端的 SOCKS 端口: %w", err)
	}
	defer conn.Close()

	deadline := time.Now().Add(25 * time.Second)
	if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
		deadline = dl
	}
	_ = conn.SetDeadline(deadline)

	if err := socks5ConnectAs(conn, target.Host, target.Port, username, password); err != nil {
		// **打上标记:失败发生在【进入隧道之前】。**
		//
		// 链式入站的归因全靠这一条区分「第一跳就没通」与「隧道通了、
		// 后面某一跳断了」—— 两者要人做的事在两台不同的机器上。
		// 用哨兵而不是让上层去匹配错误文本:判断只能有一处,而这些措辞
		// 有一半不在我们手里(SOCKS 应答码的含义、net 包的错误)。
		//
		// 包装**不改文本**:这个函数还服务着 nginx 透传与 Mieru 两条链路,
		// 加一个内部判据不该顺带改掉它们给管理员看的那句话。
		return "", proxyLegError{err}
	}

	return fetchOverConn(ctx, conn, target)
}

// socks5Connect 执行 SOCKS5 的无认证握手与 CONNECT 请求。
//
// 目标既收 IPv4 字面量也收域名:拨测目标是一个 URL,而链式入站的二分诊断
// 打的是 127.0.0.1。域名走 ATYP=3 交给探测客户端去解析 —— 主控这边解析
// 再发 IP 的话,解析结果与节点看到的可能不是同一个,而"节点自己解析得了"
// 正是这次拨测要验证的一部分。
func socks5Connect(conn net.Conn, host string, port int) error {
	return socks5ConnectAs(conn, host, port, "", "")
}

// socks5ConnectAs 与 socks5Connect 相同,username 非空时走 RFC 1929 用户名密码认证 ——
// 多出口拨测用它在同一个探测客户端里挑出口(探测客户端按 auth_user 分流)。
func socks5ConnectAs(conn net.Conn, host string, port int, username, password string) error {
	// 参数校验必须先于任何 I/O:握手一旦开始就无法干净地中止。
	if host == "" {
		return errors.New("探测目标为空")
	}
	if port < 1 || port > 65535 {
		return fmt.Errorf("探测目标端口 %d 非法", port)
	}
	ip4 := net.ParseIP(host).To4()
	if ip4 == nil && len(host) > 255 {
		return fmt.Errorf("探测目标 %q 过长", host)
	}

	// 握手:版本 5,一种方法,无认证(或用户名密码)。
	method := byte(0x00)
	if username != "" {
		method = 0x02
	}
	if _, err := conn.Write([]byte{0x05, 0x01, method}); err != nil {
		return fmt.Errorf("SOCKS5 握手写入失败: %w", err)
	}
	resp := make([]byte, 2)
	if _, err := io.ReadFull(conn, resp); err != nil {
		return fmt.Errorf("SOCKS5 握手响应读取失败: %w", err)
	}
	if resp[0] != 0x05 || resp[1] != method {
		return fmt.Errorf("SOCKS5 握手被拒绝(版本 %d,方法 %d)", resp[0], resp[1])
	}
	if username != "" {
		if len(username) > 255 || len(password) > 255 {
			return errors.New("SOCKS5 用户名或密码过长")
		}
		auth := append([]byte{0x01, byte(len(username))}, username...)
		auth = append(auth, byte(len(password)))
		auth = append(auth, password...)
		if _, err := conn.Write(auth); err != nil {
			return fmt.Errorf("SOCKS5 认证写入失败: %w", err)
		}
		if _, err := io.ReadFull(conn, resp); err != nil {
			return fmt.Errorf("SOCKS5 认证响应读取失败: %w", err)
		}
		if resp[1] != 0x00 {
			return fmt.Errorf("SOCKS5 认证被拒绝(状态 %d)", resp[1])
		}
	}

	req := make([]byte, 0, 262)
	if ip4 != nil {
		req = append(req, 0x05, 0x01, 0x00, 0x01) // CONNECT,IPv4
		req = append(req, ip4...)
	} else {
		// ATYP=3:域名由探测客户端解析。长度是一个字节,所以上面卡了 255。
		req = append(req, 0x05, 0x01, 0x00, 0x03)
		req = append(req, byte(len(host)))
		req = append(req, host...)
	}
	req = binary.BigEndian.AppendUint16(req, uint16(port))
	if _, err := conn.Write(req); err != nil {
		return fmt.Errorf("SOCKS5 CONNECT 写入失败: %w", err)
	}

	head := make([]byte, 4)
	if _, err := io.ReadFull(conn, head); err != nil {
		return fmt.Errorf("SOCKS5 CONNECT 响应读取失败: %w", err)
	}
	if head[1] != 0x00 {
		// **不要在这里断言原因。** 这个函数同时服务于三条完全不同的链路
		// (自建入站的 VLESS、自建入站的 Shadowsocks、经 nginx 到落地),
		// 原来那句写死的"说明 VLESS 链路不通"在后两种情况下是错的 ——
		// 而一句错误的归因比没有归因更糟:它会把排查引向另一个方向。
		// 这里只如实翻译应答码,原因由调用方按自己那条链路补充。
		return fmt.Errorf("SOCKS5 CONNECT 被拒绝:%s(应答码 %d)",
			socksReplyMeaning(head[1]), head[1])
	}
	// 跳过绑定地址与端口。
	var skip int
	switch head[3] {
	case 0x01:
		skip = 4 + 2
	case 0x03:
		lenBuf := make([]byte, 1)
		if _, err := io.ReadFull(conn, lenBuf); err != nil {
			return err
		}
		skip = int(lenBuf[0]) + 2
	case 0x04:
		skip = 16 + 2
	default:
		return fmt.Errorf("SOCKS5 响应中出现未知地址类型 %d", head[3])
	}
	if _, err := io.CopyN(io.Discard, conn, int64(skip)); err != nil {
		return fmt.Errorf("读取 SOCKS5 绑定地址失败: %w", err)
	}
	return nil
}

// StripANSI 是 stripANSI 的导出形式,给别的包往回带节点日志时用 ——
// 启停服务失败时带回的 init 日志同样要进部署记录与浏览器。
func StripANSI(s string) string { return stripANSI(s) }
