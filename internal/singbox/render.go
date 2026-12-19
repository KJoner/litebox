package singbox

import (
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"

	"github.com/litebox/litebox/internal/billing"
)

// 节点配置中固定的标签与地址。
const (
	// LegacyVLESSInboundTag 与 LegacySSInboundTag 是 V8 之前那一版渲染器
	// 按协议现算出来的入站标签。多入站之后 tag 改成建库时分配、一经分配不变
	// (node_inbounds.tag),这两个常量只剩两处用途:迁移 0019 给存量入站
	// 填的就是它们,而 compat_test.go 用它们钉住「升级后逐字节不变」。
	//
	// 不能改:改了会让存量节点在升级后的第一次配置比对里出现差异,
	// 进而触发一次全站重新部署 —— 那次重启换不来任何配置变化。
	LegacyVLESSInboundTag = "vless-in"
	LegacySSInboundTag    = "ss-in"

	OutboundTag = "direct"
	// ChainOutboundPrefix 是链式出站标签的前缀,完整标签由 ChainTagFor 给出。
	//
	// 多入站之后一台机器上可以有多条链路,出站标签必须逐入站唯一 ——
	// 共用一个 chain-out 的话,后定义的那个会覆盖前一个,sing-box 不报错,
	// 表现是两个入站的流量都从同一个落地出去,而管理员在界面上配的是两个。
	ChainOutboundPrefix = "chain-out-"
	// APIListenHost 固定为回环:V2Ray API 无鉴权,绝不能对外监听。
	APIListenHost = "127.0.0.1"
	// ProxyListenAll 为 "::" 时 sing-box 监听全部地址。
	ProxyListenAll = "::"
)

// ChainTagFor 给出某个入站的链式出站标签。
//
// 只此一处:出站的 tag 与 route.rules 里那个 outbound 必须来自同一个实现,
// 各写一个字面量的话,改名时漏掉一处的表现是 sing-box 报 outbound not found
// —— 那还算响亮的;更糟的是两处都改了但规则匹配的入站写错,
// 于是流量静默走 direct 从中转机自己的 IP 出去(见 AssertChainRouted)。
func ChainTagFor(inboundTag string) string { return ChainOutboundPrefix + inboundTag }

// Mieru 出口那一跳的两个前缀。
//
// 与 ChainOutboundPrefix 分开是**必需的**,不是风格问题:两套 tag 一旦
// 撞名,sing-box 不报错 —— 后定义的直接覆盖前一个,表现是两个入口的流量
// 都从同一个落地出去,而配置里看起来一切正常。
const (
	MieruEgressPrefix = "mieru-egress-"
	MieruChainPrefix  = "mieru-out-"
)

// MieruEgressTagFor 是一个 Mieru 入口在 sing-box 里那个 socks 入站的 tag。
//
// 由 id 派生:它只是两个本机进程之间的接头暗号,不出现在任何用户看得到的
// 地方。**前缀不能省** —— 它是 AssertChainRouted 分辨"这个入站该配哪套
// 出站 tag"的唯一依据。
func MieruEgressTagFor(id int64) string {
	return fmt.Sprintf("%s%d", MieruEgressPrefix, id)
}

// MieruChainTagFor 是 Mieru 出口那条链式出站的 tag。
func MieruChainTagFor(egressTag string) string { return MieruChainPrefix + egressTag }

// chainTagForInbound 给出「这个入站如果有链式出站,那个出站该叫什么」。
//
// 两套 tag 方案由入站 tag 的前缀分辨。**这是唯一一处分辨** ——
// AssertChainRouted 与 buildOutbounds 都走它,各判一遍的话,
// 判据分叉的表现是断言把一份完全正确的配置判成错的(部署被拦住),
// 或者更坏:把一份路由写错的配置放行,而那种错误没有任何一层会报。
func chainTagForInbound(inboundTag string) string {
	if strings.HasPrefix(inboundTag, MieruEgressPrefix) {
		return MieruChainTagFor(inboundTag)
	}
	return ChainTagFor(inboundTag)
}

// User 是渲染配置所需的单个用户信息。
//
// UUID 与 SSPassword 各自只在对应协议下使用,渲染时不会互相牵连:
// 一个 VLESS 入站上取不到用户 PSK 也照常渲染,反之亦然。
type User struct {
	Code string // user_000001
	UUID string
	// SSPassword 是库里存的 32 字节 base64 密钥,截取由 SSKeyFor 完成。
	SSPassword string
	// SnellUserKey 是这个用户在 Snell 入站上的身份凭据,原样下发 ——
	// 与 SSPassword 不同,它不参与任何拼接,也不按什么长度截取。
	SnellUserKey string

	// Link 表示这是一条链路凭据(chain_xxxxxx:别的机器链到这个入站用的那一份),不是真实用户。
	// 只在多出口入站上有区别:真实用户按每个出口派生一份凭据,链路凭据原样只出现一次、
	// 去它的发起方选定的那个出口(EgressID)。EgressID 为 0 或不在启用的出口里时不渲染 ——
	// 没有去向的凭据留在多出口入站上只会被兜底规则拒绝,不如不给。
	Link     bool
	EgressID int64

	// WGSlot 是这一份凭据在 WireGuard 入口上的隧道地址槽位:固定出口为 0,多出口为那个出口的 wg_slot。
	// 只有 WGPeerFor 看它。
	WGSlot int
}

// InboundParams 是一个入站的渲染参数。
//
// V8 之前这些字段直接挂在 NodeParams 上 —— 那时一台机器只有一个入站。
type InboundParams struct {
	// ID 是 node_inbounds.id,只用来定序,不进配置。
	//
	// 渲染必须是确定性的,而顺序不能交给调用方:同一组入站换个顺序传进来
	// 就会产出不同的哈希,于是节点凭空变成「待部署」,部署下去什么也没变。
	// 用 id 而不是 sort_order:后者是管理员可改的,改一次展示顺序
	// 会让全部节点重启一遍,而客户端里的条目顺序与节点配置毫无关系。
	ID int64
	// Tag 是 sing-box 里的 inbound.tag,由数据库分配、一经分配不可更改。
	Tag string
	// Protocol 留空按 VLESS_REALITY 处理,与迁移里那一列的默认值一致。
	Protocol Protocol
	// ListenPort 是 sing-box 在节点上监听的端口,不一定等于客户端连接的
	// 公网端口 —— NAT 主机与 nginx 转发时公网端口在转发链路的另一端,
	// 不属于节点配置。
	ListenPort int
	// TCPFastOpen 由管理员按入站决定,默认关。见迁移 0017 的说明。
	TCPFastOpen bool

	// TLS 模式只有 AnyTLS 用(v24 S5):REALITY 时用下面那一组,证书模式时用 TLSServerName / TLSCertPEM / TLSKeyPEM。
	// VLESS 与 Trojan 永远是 REALITY,不看这一列。
	TLSMode       TLSMode
	TLSServerName string
	TLSCertPEM    string
	TLSKeyPEM     string

	// 以下 VLESS_REALITY、Trojan 与 REALITY 模式的 AnyTLS 用。
	RealityDest       string
	RealityPort       int
	RealityPrivateKey string
	ShortID           string

	// 以下只有 SHADOWSOCKS 用。SSPassword 是入站级 PSK(库里存的 32 字节 base64)。
	SSMethod   SSMethod
	SSPassword string

	// 以下只有 SNELL 用。
	//
	// SnellObfsHost 刻意【不在这里】—— 服务端根本没有那个字段
	// (混淆时它不校验客户端伪装的 Host),所以它不进节点配置、
	// 不改配置哈希、也不需要一次部署。它只走订阅。
	SnellVersion  int
	SnellPSK      string
	SnellObfsMode SnellObfsMode
	SnellV6Mode   SnellV6Mode
	// SnellSharedPSK 为真时**不下发 users**,所有人共用顶层那一个 psk。
	//
	// 它把"空用户列表"从一个静默的事故变成一个显式的选择:同样的渲染结果,
	// 一种是管理员看着代价按下去的开关,另一种是谁都没注意到的空列表。
	// 没有它的话,渲染期分辨不出这两者 —— 而后者的后果是
	// 每个拿到过 psk 的人都还连得上,见 ErrSnellNoUsers。
	//
	// 代价:这个入口没有分用户流量、撤销一个人要换 psk(所有人一起断)。
	// 唯一的理由是让 Clash / mihomo 那一支能用 —— 它们发不出 userkey。
	SnellSharedPSK bool

	// 以下只有 WIREGUARD 用(v25)。WGPublicKey 可以留空(由私钥算);链式发起方手上只有落地的公钥,
	// 那时 WGPrivateKey 为空。WGPSK 为真时每个 peer 另有一把预共享密钥(由用户凭据派生)。WGMTU 0 = 默认。
	WGPrivateKey string
	WGPublicKey  string
	WGPSK        bool
	WGMTU        int

	// Unmetered 为真时这个入站的用户**不写 name**(V15「不计流量」)。
	//
	// 凭据一个不少,只是没有计数器:流量不计入任何用户的额度,也不计入
	// 这台机器的周期用量。三种协议都走 userName 那一处,见它的注释。
	Unmetered bool

	// SeparateCounter 为真时这个入站的用户名写成「用户代码@入站 id」(billing.EntryCounterName),
	// 计数器因此与这台机器上别的入站分开 —— 流量倍率不是 1× 的入口要按自己的倍率折算,
	// 而 V2Ray 的用户计数器原本没有入站维度。1× 的入口(存量全部)名字一个字不变,配置逐字节相同。
	// 为真时 ID 必须是这个入站真实的 node_inbounds.id:同步靠它找回倍率。
	SeparateCounter bool

	// Users 是这个入站上的凭据持有者。同一个用户可以同时出现在同一台机器的
	// 多个入站里 —— V2Ray 的用户计数器没有入站维度,他的流量会合并到
	// 同一个计数器上,而那正是 traffic_ledger 需要的口径(某用户在某节点上用了多少)。
	Users []User

	// Chain 非 nil 时【这个入站】的出站指向别处(链式中转)。
	//
	// 它不进订阅:订阅里这个入站还是原来那一条,客户端根本不知道
	// 它后面还有一跳。
	Chain *ChainOutbound

	// MultiEgress 为真时这个入站是多出口的(v23.5):Chain 必须为 nil,去向由 Egresses 给出,
	// 每个真实用户在每个出口上各有一份派生凭据,按认证身份分流,没匹配上的一律拒绝。见 egress.go。
	MultiEgress bool
	// Egresses 只含【启用的】出口。为空时这个入站谁都连不上(兜底规则拒绝一切),而不是退回直连。
	Egresses []EgressParams
}

// SharedCredential 表示这个入站的凭据是**全体共用**的,与用户列表无关。
//
// 只有共享模式的 Snell 是。它影响两件事,而两件事都会被写错:
//
//   - 拨测:凭据是 psk 本身,所以"这个入站上一个用户都没有"不再是
//     "测不了" —— 它照样能测,而且必须测;
//   - 探测客户端不能带 userkey:服务端在单用户模式下根本不读它,
//     带上去虽然也能连,但那验的就不是真实客户端走的那条路了。
func (p InboundParams) SharedCredential() bool {
	return p.Protocol == ProtocolSnell && p.SnellSharedPSK
}

// NodeParams 是渲染一份节点配置所需的全部输入。
// 它是数据库状态的投影 —— 数据库是唯一期望状态,渲染不读取远端现状。
type NodeParams struct {
	APIPort  int
	LogLevel string
	// MemTotalMB 是探测到的节点内存,0 表示还没探测过。
	// 它只用来算 UDPTimeout —— 没探测过就不写那一项,由 sing-box 用默认值。
	//
	// 内存是【机器】的属性而不是入站的属性,所以它留在节点级:
	// 同一台机器上两个入站算出两个不同的 udp_timeout 是没有意义的。
	MemTotalMB int
	// MemLimitMB 是有效的物理内存上限(nodemem.Limit.MB,0 = 没探测过)。只在有 WireGuard 入口或出站时用:
	// 决定 Go 运行时的内存上限与加解密协程数(WGTuneFor)。没有 WireGuard 端点的机器上它不影响配置的任何一个字节。
	MemLimitMB int

	// Inbounds 允许为空:一台落地机器可以暂时没有任何启用的入站
	// (全部停用或全部删掉,还没来得及加新的)。那时 sing-box 照常启动,
	// 只是谁都连不上 —— 渲染不替管理员做判断,但部署的拨测会记 SKIPPED
	// 并写明原因,不会被误读成「三步健康检查全过」。
	Inbounds []InboundParams

	// MieruEgress 是 Mieru 入口借道本机 sing-box 出去的那一跳。
	//
	// mita 的 egress 只认 SOCKS5(上游 ProxyProtocol 枚举里只有这一个值),
	// 拨不出 VLESS 或 Shadowsocks —— 所以每个配了出口的 Mieru 入口在这里
	// 对应一个**只监听回环**的 socks 入站,再由 route.rules 按入站 tag
	// 分流到它自己的链式出站。那正是 V8 已经在做的事,不需要新机制。
	//
	// 它与 Inbounds 分开而不是混进去:socks 入站上没有用户、不进订阅、
	// 也不该被 access tier 管 —— 混进去之后每一处消费 Inbounds 的代码
	// 都要先判断"这一项是不是给人用的"。
	MieruEgress []MieruEgressParams
}

// MieruEgressParams 是一个 Mieru 入口在 sing-box 侧的那一跳。
type MieruEgressParams struct {
	// ID 是 node_mieru_inbounds.id,只用来定序,不进配置 ——
	// 与 InboundParams.ID 同一条道理:渲染必须是确定性的。
	ID int64
	// Tag 是那个 socks 入站的 tag(mieru-egress-<id>)。
	Tag string
	// ListenPort 是回环端口。**一律监听 127.0.0.1** ——
	// 绑到 :: 上等于在公网开了一个无认证的 socks5 代理。
	ListenPort int
	// Chain 是这条链路的落地。为 nil 时这一项根本不该出现在列表里:
	// 一个没有出站去向的 socks 入站会把流量从本机直接送出去,
	// 而管理员在界面上看到的是"出口:某某落地"。
	Chain *ChainOutbound
}

// ChainOutbound 是链式出站的参数,已经与"落地是自建节点还是外部代理"无关。
//
// 上层把两种来源都归一成它,渲染这边就不必知道落地是谁 ——
// 否则每加一种落地来源都要改渲染,而渲染是全项目最不该分叉的地方。
type ChainOutbound struct {
	// Prebuilt 非空时,落地的协议参数已经由上层拼好了,这一层只补 tag。
	//
	// 外部代理走这条路:机场卖的协议(VMess / VLESS / Trojan / ...)由
	// externalproxy.SingBoxOutbound 一处翻译成出站,订阅、链式出口与
	// 中转拨测三个调用方共用同一份结果。**不在这里再照着 Params 拼一遍** ——
	// 那会让"用户客户端里的那份"与"节点上跑的那份"各写各的,
	// 而两者不一致的表现是用户连得上直连、连不上中转,谁都不报错。
	//
	// 自建节点的落地不走它:那边的参数来自 deployed_*,而且 VLESS 那一支
	// 要拼 REALITY,SS 那一支要拼 serverPSK:userPSK,都与外部代理无关。
	Prebuilt *Outbound
	// ShareKey 只有外部 WireGuard 用(ext-<id>):同一把密钥在一台机器上只能有一个端点,几个入口都用它当出口时
	// 共用 egress-<ShareKey> 那一个 —— 各建一个的话,它们会在对端互相顶掉。
	ShareKey string

	// Protocol 留空按 VLESS_REALITY。
	Protocol   Protocol
	Server     string
	ServerPort int
	// TCPFastOpen 跟随落地【已经生效】的 TFO 状态,不是它的期望值。
	TCPFastOpen bool

	// VLESS 专有。
	UUID             string
	RealityDest      string
	RealityPublicKey string
	RealityShortID   string

	// Shadowsocks 专有。Password 是【已经拼好的】客户端密码 ——
	// serverPSK:userPSK 的拼接只有 SSClientPassword 一处实现,
	// 两处各拼一遍的话,某天改了编码方式只改到一处,
	// 表现是"拨测通过但链路连不上",或者反过来。
	SSMethod   SSMethod
	SSPassword string

	// Snell 专有(只在探测客户端里出现:Snell 这一版不能当链式落地)。SnellVersion 是【服务端】版本,
	// 翻成客户端版本只在 ClientOutbound 里做(SnellClientVersion)。SnellShared 为真时不写 userkey ——
	// 服务端在单用户模式下根本不读它,带上去验的就不是真实客户端走的那条路了。
	SnellVersion  int
	SnellPSK      string
	SnellUserKey  string
	SnellObfsMode SnellObfsMode
	SnellObfsHost string
	SnellV6Mode   SnellV6Mode
	SnellShared   bool

	// AnyTLS 专有(v24 S5)。TLSMode 为 REALITY 时用上面 REALITY 那一组;证书模式时 TLSPin 是落地叶子证书的
	// 公钥指纹(CertPublicKeySHA256):节点之间与部署拨测一律固定落地部署的那张证书,不依赖节点上有没有 CA 包,
	// 也绝不跳过校验。用户客户端怎么校验由订阅决定(正式证书走 CA,自签证书固定指纹)。
	TLSMode       TLSMode
	TLSServerName string
	TLSPin        string

	// WireGuard 专有(v25)。
	WG *WGClient
}

// Render 生成节点配置。
//
// 关键不变量:全部入站的 users[].name 并集与 experimental.v2ray_api.stats.users
// 必须完全相等,且 stats.inbounds 必须正好是全部入站的 tag。三者由同一份
// params 渲染,渲染后再断言一次 —— 白名单缺项会导致静默计费失效
// (用户能上网但零流量记录),且 sing-box check 不会报错,只能在这里拦住。
//
// 协议只影响每个入站自己那一块。stats 白名单、出站、日志与一致性断言
// 完全共用 —— 后续加 AnyTLS/Trojan 时只需要补一个 buildXxxInbound。
func Render(params NodeParams) (Config, error) {
	inbounds := normalizeInbounds(params.Inbounds)
	if err := validateParams(params, inbounds); err != nil {
		return Config{}, err
	}

	logLevel := params.LogLevel
	if logLevel == "" {
		logLevel = "info"
	}

	rendered := make([]Inbound, 0, len(inbounds))
	var endpoints []Endpoint
	statsInbounds := make([]string, 0, len(inbounds))
	seenUser := make(map[string]bool)
	statsUsers := make([]string, 0)
	plans := make(map[string][]userEntry, len(inbounds))
	for _, in := range inbounds {
		plan, err := planUsers(in)
		if err != nil {
			return Config{}, err
		}
		plans[in.Tag] = plan
		if in.Protocol == ProtocolWireGuard {
			// WireGuard 不是 inbound 而是 endpoint;它没有 user>>> 计数器,也就不进 stats.inbounds / users
			// (逐 peer 的出站由 buildOutbounds 生成,名字进 stats.outbounds)。
			ep, err := buildWGEndpoint(in, plan, params)
			if err != nil {
				return Config{}, err
			}
			endpoints = append(endpoints, ep)
			continue
		}
		built, err := buildInbound(in, plan, params.MemTotalMB)
		if err != nil {
			return Config{}, err
		}
		rendered = append(rendered, built)
		statsInbounds = append(statsInbounds, built.Tag)
		// 同一个用户出现在多个入站上时,统计白名单里只能有一份 ——
		// 计数器是按用户名建的,重复写进白名单不会翻倍统计,
		// 但会让这份配置看起来像是有两个同名用户。
		// 不计流量入口上的用户没有名字,自然也不进白名单 —— 同一个人
		// 在别的计量入口上有名字的话,由那一份把他带进去。
		// 不计流量的多出口入口上名字带只用于路由的前缀:它要靠名字分流,但不该有计数器。
		for _, u := range built.Users {
			if u.Name == "" || IsRouteOnlyName(u.Name) || seenUser[u.Name] {
				continue
			}
			seenUser[u.Name] = true
			statsUsers = append(statsUsers, u.Name)
		}
	}
	// Mieru 的那几个 socks 入站接在后面,顺序由 ID 定 ——
	// 与用户入站分两段而不是混排:配置读起来一眼能分出"给人用的"和
	// "给本机 mita 用的",而混排之后要逐个看 tag 才认得出来。
	egress := normalizeMieruEgress(params.MieruEgress)
	for _, e := range egress {
		built, err := buildMieruEgressInbound(e)
		if err != nil {
			return Config{}, err
		}
		rendered = append(rendered, built)
		// **它照样进 stats.inbounds。** 那一项的不变量是「正好是全部入站的
		// tag」,给它开一个例外意味着断言要分两条路走,而这是全配置里
		// 最不该有分支的地方。它上面没有用户,所以 stats.users 不受影响 ——
		// 而经它出去的流量本来就已经由 mita 按用户记过一遍了。
		statsInbounds = append(statsInbounds, built.Tag)
	}

	// 白名单排序与入站内的用户排序分开做:入站内按代码排序保证同一组用户
	// 渲染出字节一致的配置,而并集的顺序取决于入站的先后,必须再排一次。
	sort.Strings(statsUsers)

	all, route, err := buildOutbounds(inbounds, plans, endpoints, egress)
	if err != nil {
		return Config{}, err
	}
	// 出站里带 WG 的其实是端点,归到顶层 endpoints;逐 peer 的出站进统计白名单(只用于路由的除外)。
	outbounds := make([]Outbound, 0, len(all))
	var statsOutbounds []string
	for _, o := range all {
		if o.WG != nil {
			ep := *o.WG
			if ep.Workers == 0 {
				ep.Workers = WGTuneFor(params.MemLimitMB).Workers
			}
			endpoints = append(endpoints, ep)
			continue
		}
		outbounds = append(outbounds, o)
		if name, ok := WGUserOf(o.Tag); ok && !IsRouteOnlyName(name) {
			statsOutbounds = append(statsOutbounds, o.Tag)
		}
	}
	sort.Strings(statsOutbounds)
	if err := assertWGKeysUnique(endpoints); err != nil {
		return Config{}, err
	}

	cfg := Config{
		Log:       LogConfig{Level: logLevel, Timestamp: true},
		Endpoints: endpoints,
		Inbounds:  rendered,
		Outbounds: outbounds,
		Route:     route,
		Experimental: ExperimentalConfig{
			V2RayAPI: V2RayAPIConfig{
				Listen: fmt.Sprintf("%s:%d", APIListenHost, params.APIPort),
				Stats: StatsConfig{
					Enabled: true,
					// 与入站取自同一处。写死一串字面量的话,加一个入站时
					// 这里没跟上,那个入站级计数器会静默失效。
					Inbounds:  statsInbounds,
					Users:     statsUsers,
					Outbounds: statsOutbounds,
				},
			},
			Debug: wgDebugFor(endpoints, params.MemLimitMB),
		},
	}

	if err := AssertStatsConsistent(cfg); err != nil {
		return Config{}, err
	}
	if err := AssertChainRouted(cfg); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// normalizeInbounds 按 ID 升序拷贝一份,并把空协议补成默认值。
//
// 排序在渲染这一侧做而不是要求调用方传有序的:确定性不能依赖调用方,
// 否则某条路径忘了排序,那台机器会在两个哈希之间来回抖 ——
// 「已同步」与「待部署」两个状态反复跳,而两次渲染的内容完全一样。
func normalizeInbounds(in []InboundParams) []InboundParams {
	out := make([]InboundParams, len(in))
	copy(out, in)
	sort.SliceStable(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	for i := range out {
		if out[i].Protocol == "" {
			out[i].Protocol = ProtocolVLESSReality
		}
	}
	return out
}

// buildOutbounds 生成出站列表与 route 段。
//
// **direct 出站永远保留。** 删掉它,链路一断整个节点就没有任何可用出站,
// 而保留它至少让"改回直连"是一次纯配置变更;多入站之后它还多了一层作用:
// 没有链式的那些入站正是靠它出网。
//
// 两个返回值必须同生同灭:有链式出站就一定有一条 route 规则指向它。
// 这个不变量由 AssertChainRouted 在渲染的最后一步再断言一次 ——
// 因为它错了的时候没有任何一层会报错,见 Config.Route 的注释。
//
// 没有任何链式入站时 route 整段不渲染,直连节点的配置因此与 V7 之前
// 逐字节相同。**已启用链式的节点不然**:V7 用的是 route.final,
// 这一版一律改成 rules + final=direct,那些机器升级后会被判成待部署一次。
// 刻意不为「只有一条链路」保留旧形状 —— 两种形状意味着断言要分两条路走,
// 而这是全项目唯一一条错了不会有任何报错的不变量。
func buildOutbounds(
	inbounds []InboundParams, plans map[string][]userEntry, endpoints []Endpoint, egress []MieruEgressParams,
) ([]Outbound, *RouteConfig, error) {
	outs := []Outbound{{Type: "direct", Tag: OutboundTag}}
	var rules []RouteRule
	// 多出口的出站按 tag 去重:同一台机器上几个入口都引用同一个外部代理时只生成一份。
	built := map[string]Outbound{OutboundTag: outs[0]}
	servers := make(map[string]Endpoint, len(endpoints))
	for _, ep := range endpoints {
		servers[ep.Tag] = ep
	}
	for _, in := range inbounds {
		if in.Protocol == ProtocolWireGuard {
			r, extra, err := buildWGInboundOutbounds(in, servers[in.Tag], plans[in.Tag], built)
			if err != nil {
				return nil, nil, err
			}
			outs = append(outs, extra...)
			rules = append(rules, r...)
			continue
		}
		if in.MultiEgress {
			r, extra, err := buildEgressRoutes(in, plans[in.Tag], built)
			if err != nil {
				return nil, nil, err
			}
			outs = append(outs, extra...)
			rules = append(rules, r...)
			continue
		}
		if in.Chain == nil {
			continue
		}
		tag := ChainTagFor(in.Tag)
		chain, err := buildSharedChain(*in.Chain, tag, built)
		if err != nil {
			return nil, nil, fmt.Errorf("入站 %s 的%w", in.Tag, err)
		}
		outs = append(outs, chain...)
		rules = append(rules, RouteRule{Inbound: []string{in.Tag}, Outbound: tag})
	}
	// Mieru 的那几条走同一套机制:一个 socks 入站配一条规则指向它自己的出站。
	// **绝不能少写这条规则** —— 少了它,那个 socks 入站会被 final=direct
	// 接住,流量从本机直接出去,而管理员在界面上看到的是"出口:某某落地"。
	// 这正是 V7 里 route.final 缺失那一类静默失败,AssertChainRouted 兜底。
	for _, e := range egress {
		if e.Chain == nil {
			return nil, nil, fmt.Errorf("Mieru 出口 %s 没有落地去向", e.Tag)
		}
		tag := chainTagForInbound(e.Tag)
		chain, err := buildSharedChain(*e.Chain, tag, built)
		if err != nil {
			return nil, nil, fmt.Errorf("Mieru 出口 %s 的%w", e.Tag, err)
		}
		outs = append(outs, chain...)
		rules = append(rules, RouteRule{Inbound: []string{e.Tag}, Outbound: tag})
	}
	if len(rules) == 0 {
		return outs, nil, nil
	}
	// final 必须显式写成 direct,不靠 sing-box「没匹配上就用第一个出站」的
	// 默认行为:那个默认在配置里看不见,而这份配置的读者(半年后排查的人)
	// 需要一眼看出没被规则命中的入站从哪里出去。
	return outs, &RouteConfig{Rules: rules, Final: OutboundTag}, nil
}

func buildChainOutbound(c ChainOutbound, tag string) (Outbound, error) {
	return ClientOutbound(c, tag)
}

// buildSharedChain 生成一个固定出口的出站。绝大多数情况就是一个(tag = chain-out-…);
// 外部 WireGuard 例外:真正的端点全机只有一个(egress-ext-<id>,与多出口共用),这里的 tag 是指向它的 selector。
func buildSharedChain(c ChainOutbound, tag string, built map[string]Outbound) ([]Outbound, error) {
	if c.ShareKey == "" {
		out, err := buildChainOutbound(c, tag)
		if err != nil {
			return nil, err
		}
		return []Outbound{out}, nil
	}
	real := EgressOutboundPrefix + c.ShareKey
	out, err := buildChainOutbound(c, real)
	if err != nil {
		return nil, err
	}
	alias := Outbound{Type: "selector", Tag: tag, Outbounds: []string{real}}
	if prev, ok := built[real]; ok {
		if !reflect.DeepEqual(prev, out) {
			return nil, fmt.Errorf("共用出站 %s 的两份参数不一致", real)
		}
		return []Outbound{alias}, nil
	}
	built[real] = out
	return []Outbound{out, alias}, nil
}

// ClientOutbound 是「连一个自建入站(或外部代理)的客户端出站」唯一的构建函数(v24 S2)。
//
// 三个调用方共用它:节点配置里的链式 / 多出口出站(buildChainOutbound)、部署拨测的探测客户端、
// 透明转发的拨测客户端。原来是三份各写各的(一份结构体、两份 map),加一种协议要改三处,
// 而漏改一处的表现是「拨测用一份与真实配置不一样的参数去测」—— 它会给一份错的配置发绿灯。
// 订阅里的客户端配置仍由 subscription 自己生成:那一份已经在用户的客户端里,字段与顺序要逐字节稳定。
func ClientOutbound(c ChainOutbound, tag string) (Outbound, error) {
	if c.Prebuilt != nil {
		out := *c.Prebuilt
		out.Tag = tag
		if out.WG != nil {
			// WireGuard 的地址与端口写在端点的 peer 上,不在出站的 server 那两栏。
			ep := *out.WG
			ep.Tag = tag
			out.WG = &ep
			return out, nil
		}
		// tag 由这一层给,而且只由这一层给:route.rules 里那个 outbound
		// 取自 ChainTagFor,上层自己填一个的话两者可能对不上,
		// 而对不上的表现是 sing-box 报 outbound not found —— 部署失败。
		if strings.TrimSpace(out.Type) == "" {
			return Outbound{}, errors.New("链式落地的出站类型为空")
		}
		if err := ValidatePort(out.ServerPort, "链式落地"); err != nil {
			return Outbound{}, err
		}
		if strings.TrimSpace(out.Server) == "" {
			return Outbound{}, errors.New("链式落地地址不能为空")
		}
		return out, nil
	}
	if c.Protocol == "" {
		c.Protocol = ProtocolVLESSReality
	}
	if err := ValidatePort(c.ServerPort, "链式落地"); err != nil {
		return Outbound{}, err
	}
	if strings.TrimSpace(c.Server) == "" {
		return Outbound{}, errors.New("链式落地地址不能为空")
	}
	if c.Protocol == ProtocolWireGuard {
		if c.WG == nil {
			return Outbound{}, errors.New("WireGuard 落地缺少密钥参数")
		}
		return WGOutbound(*c.WG, tag, c.Server, c.ServerPort)
	}

	out := Outbound{
		Tag:         tag,
		Server:      c.Server,
		ServerPort:  c.ServerPort,
		TCPFastOpen: c.TCPFastOpen,
	}
	switch c.Protocol {
	case ProtocolShadowsocks:
		// 出站用 ParseOutboundSSMethod 而不是 ParseSSMethod:后者答的是
		// "我们自己愿意跑哪几种",拿它来校验别人的线路会把机场里最常见的
		// chacha20-ietf-poly1305 拦在这里 —— 而拦下来的时机是部署中途,
		// 结果是一次回滚。
		if _, err := ParseOutboundSSMethod(string(c.SSMethod)); err != nil {
			return Outbound{}, fmt.Errorf("链式落地的%w", err)
		}
		if c.SSPassword == "" {
			return Outbound{}, errors.New("链式落地缺少 Shadowsocks 密码")
		}
		out.Type = "shadowsocks"
		out.Method = string(c.SSMethod)
		out.Password = c.SSPassword
		return out, nil

	case ProtocolSnell:
		// **版本要经 SnellClientVersion 翻译。** 服务端的 5 对应客户端的 4,上游刻意不提供 v5 客户端;
		// 照着服务端的数字写 5,客户端会在 decode 阶段拒掉整份配置。翻译只有那一处实现。
		version, err := ParseSnellVersion(c.SnellVersion)
		if err != nil {
			return Outbound{}, err
		}
		if c.SnellPSK == "" {
			return Outbound{}, errors.New("Snell 缺少 psk")
		}
		out.Type = "snell"
		out.Version = SnellClientVersion(version)
		out.PSK = c.SnellPSK
		if !c.SnellShared {
			if c.SnellUserKey == "" {
				return Outbound{}, errors.New("Snell 缺少 userkey")
			}
			out.UserKey = c.SnellUserKey
		}
		// 混淆 / 整形模式两端必须一致,否则第一个记录就解不开;只在非默认值时写(与入站同一规矩)。
		if version == SnellVersion5 {
			mode, err := ParseSnellObfsMode(string(c.SnellObfsMode))
			if err != nil {
				return Outbound{}, err
			}
			if mode != SnellObfsNone {
				out.ObfsMode = string(mode)
				out.ObfsHost = c.SnellObfsHost
			}
		} else {
			mode, err := ParseSnellV6Mode(string(c.SnellV6Mode))
			if err != nil {
				return Outbound{}, err
			}
			if mode != SnellV6Default {
				out.Mode = string(mode)
			}
		}
		return out, nil
	}

	if err := ValidateUUID(c.UUID); err != nil {
		return Outbound{}, fmt.Errorf("链式落地的 %w", err)
	}
	if c.Protocol == ProtocolAnyTLS {
		mode, err := ParseTLSMode(string(c.TLSMode))
		if err != nil {
			return Outbound{}, err
		}
		if mode != TLSModeReality {
			if c.TLSPin == "" {
				return Outbound{}, errors.New("AnyTLS 落地缺少证书指纹")
			}
			out.Type = "anytls"
			out.Password = c.UUID
			out.TLS = &OutboundTLS{
				Enabled:                    true,
				ServerName:                 c.TLSServerName,
				UTLS:                       &OutboundUTLS{Enabled: true, Fingerprint: "chrome"},
				CertificatePublicKeySHA256: []string{c.TLSPin},
			}
			return out, nil
		}
	}
	if err := ValidateHandshakeServer(c.RealityDest); err != nil {
		return Outbound{}, fmt.Errorf("链式落地的握手目标: %w", err)
	}
	if c.RealityPublicKey == "" || c.RealityShortID == "" {
		return Outbound{}, errors.New("链式落地缺少 REALITY 公钥或 short_id")
	}
	switch c.Protocol {
	case ProtocolTrojan:
		// TLS 那一段与 VLESS 一字不差(REALITY),只是出站类型与凭据不同:password 就是用户的 UUID,没有 flow。
		out.Type = "trojan"
		out.Password = c.UUID
	case ProtocolAnyTLS:
		out.Type = "anytls"
		out.Password = c.UUID
	default:
		out.Type = "vless"
		out.UUID = c.UUID
		out.Flow = FlowVision
	}
	out.TLS = &OutboundTLS{
		Enabled:    true,
		ServerName: c.RealityDest,
		// 不带 utls 的 ClientHello 会被 REALITY 服务端直接拒掉。
		UTLS: &OutboundUTLS{Enabled: true, Fingerprint: "chrome"},
		Reality: &OutboundReality{
			Enabled:   true,
			PublicKey: c.RealityPublicKey,
			ShortID:   c.RealityShortID,
		},
	}
	return out, nil
}

// SelfClient 把「一个自建入站 + 一份用户凭据」翻成 ClientOutbound 的输入:地址与端口由调用方给
// (探测客户端连 127.0.0.1:监听端口,链式连落地的对外地址)。SS 的客户端 password 在这里拼
// (SSClientPassword,与订阅同一个实现);共享 psk 的 Snell 不带 userkey。
func SelfClient(in InboundParams, realityPublicKey string, u User, server string, port int) (ChainOutbound, error) {
	c := ChainOutbound{Protocol: in.Protocol, Server: server, ServerPort: port}
	switch in.Protocol {
	case ProtocolWireGuard:
		wg, err := WGClientFor(in, u)
		if err != nil {
			return ChainOutbound{}, err
		}
		c.WG = &wg
	case ProtocolShadowsocks:
		password, err := SSClientPassword(in.SSPassword, u.SSPassword, in.SSMethod)
		if err != nil {
			return ChainOutbound{}, fmt.Errorf("拼接 Shadowsocks 凭据: %w", err)
		}
		c.SSMethod, c.SSPassword = in.SSMethod, password
	case ProtocolSnell:
		c.SnellVersion, c.SnellPSK = in.SnellVersion, in.SnellPSK
		c.SnellObfsMode, c.SnellV6Mode = in.SnellObfsMode, in.SnellV6Mode
		c.SnellShared = in.SharedCredential()
		c.SnellUserKey = u.SnellUserKey
	case ProtocolAnyTLS:
		c.UUID = u.UUID
		mode, err := ParseTLSMode(string(in.TLSMode))
		if err != nil {
			return ChainOutbound{}, err
		}
		c.TLSMode = mode
		if mode == TLSModeReality {
			c.RealityDest, c.RealityPublicKey, c.RealityShortID = in.RealityDest, realityPublicKey, in.ShortID
			break
		}
		pin, err := CertPublicKeySHA256(in.TLSCertPEM)
		if err != nil {
			return ChainOutbound{}, fmt.Errorf("AnyTLS 落地的证书:%w", err)
		}
		c.TLSServerName, c.TLSPin = in.TLSServerName, pin
	default:
		c.UUID = u.UUID
		c.RealityDest, c.RealityPublicKey, c.RealityShortID = in.RealityDest, realityPublicKey, in.ShortID
	}
	return c, nil
}

// ErrChainNotRouted 表示配置里的链式出站与路由规则对不上。
var ErrChainNotRouted = errors.New("链式出站没有被路由规则指向")

// AssertChainRouted 断言「每个入站有链式出站 ⟺ 恰好有一条规则把它指过去」。
//
// 这是整个链式中转仅有的安全网。V7 技术验证 §1 实测:少了路由这一步时
// sing-box check 通过、服务启动、端口监听、客户端握手成功、网页照开,
// 而流量从节点【自己的 IP】出去了 —— 出站定义在配置里,一次都没被用过,
// 没有任何一层报错。部署的三步健康检查也全绿:拨测经 direct 回到本机 sshd,
// 照样吐 SSH 横幅。
//
// 多入站把这件事又放大了一层:规则里的入站 tag 写错(指向同机的另一个入站)
// 时,两个入站的流量会各自走错出口,而两边都通、两边都有网。
// 所以断言是【双向逐入站】的,不是数一数条数。
//
// 反过来也要拦:规则指向一个不存在的出站会让 sing-box 直接启动失败,
// 那虽然不静默,但错误信息落在部署失败上,查起来一样绕。
func AssertChainRouted(cfg Config) error {
	chainOuts := make(map[string]bool)
	egressOuts := make(map[string]bool)
	allOuts := make(map[string]bool)
	// WireGuard 入口自成一套(按源地址分流、逐 peer 出站),先单独断言;它用到的真实出站回到下面一起核对。
	wgUsed, err := assertWGRouted(cfg)
	if err != nil {
		return err
	}
	usedEgress := make(map[string]bool)
	for _, out := range allOutbounds(cfg) {
		for _, member := range out.Outbounds {
			usedEgress[member] = true
		}
		allOuts[out.Tag] = true
		switch {
		case strings.HasPrefix(out.Tag, ChainOutboundPrefix), strings.HasPrefix(out.Tag, MieruChainPrefix):
			chainOuts[out.Tag] = true
		case strings.HasPrefix(out.Tag, EgressOutboundPrefix):
			egressOuts[out.Tag] = true
		}
	}

	routed := make(map[string]string)
	// 多出口入站(v23.5):认证身份 → 出站,以及兜底拒绝规则与最后一条出口规则的位置。
	authRoutes := make(map[string]map[string]string)
	rejectAt := make(map[string]int)
	lastAuthAt := make(map[string]int)
	wgServers := make(map[string]bool)
	for _, ep := range cfg.Endpoints {
		if ep.IsServer() {
			wgServers[ep.Tag] = true
		}
	}
	if cfg.Route != nil {
		for idx, rule := range cfg.Route.Rules {
			// 一条规则只给一个入口用(渲染就是这么写的),WireGuard 入口的规则已经由 assertWGRouted 看过。
			if len(rule.Inbound) == 1 && wgServers[rule.Inbound[0]] {
				continue
			}
			if len(rule.SourceIPCIDR) > 0 || len(rule.IPCIDR) > 0 {
				return fmt.Errorf("%w:按地址匹配的规则只能用在 WireGuard 入口上", ErrChainNotRouted)
			}
			switch {
			case rule.Action != "":
				if rule.Action != RouteActionReject || rule.Outbound != "" || len(rule.AuthUser) > 0 {
					return fmt.Errorf("%w:规则动作 %q 不认识(只有多出口入站的兜底 reject)",
						ErrChainNotRouted, rule.Action)
				}
				for _, in := range rule.Inbound {
					if _, dup := rejectAt[in]; dup {
						return fmt.Errorf("%w:入站 %q 有两条兜底拒绝规则", ErrChainNotRouted, in)
					}
					rejectAt[in] = idx
				}
				continue
			case len(rule.AuthUser) > 0:
				if !allOuts[rule.Outbound] {
					return fmt.Errorf("%w:规则指向出站 %q,但配置里没有这个出站",
						ErrChainNotRouted, rule.Outbound)
				}
				usedEgress[rule.Outbound] = true
				for _, in := range rule.Inbound {
					m := authRoutes[in]
					if m == nil {
						m = make(map[string]string)
						authRoutes[in] = m
					}
					for _, name := range rule.AuthUser {
						if prev, dup := m[name]; dup {
							return fmt.Errorf("%w:入站 %q 的用户 %q 被两条规则认领(%q 与 %q)",
								ErrChainNotRouted, in, name, prev, rule.Outbound)
						}
						m[name] = rule.Outbound
					}
					lastAuthAt[in] = idx
				}
				continue
			}
			for _, in := range rule.Inbound {
				if prev, dup := routed[in]; dup {
					return fmt.Errorf("%w:入站 %q 被两条规则指向(%q 与 %q)",
						ErrChainNotRouted, in, prev, rule.Outbound)
				}
				routed[in] = rule.Outbound
			}
			if !allOuts[rule.Outbound] {
				return fmt.Errorf("%w:规则指向出站 %q,但配置里没有这个出站",
					ErrChainNotRouted, rule.Outbound)
			}
		}
	}

	for _, in := range cfg.Inbounds {
		_, hasReject := rejectAt[in.Tag]
		if MultiEgressOf(in) || authRoutes[in.Tag] != nil || hasReject {
			if err := assertEgressRouted(in, authRoutes[in.Tag], rejectAt, lastAuthAt, routed, chainOuts); err != nil {
				return err
			}
			delete(authRoutes, in.Tag)
			delete(rejectAt, in.Tag)
			continue
		}
		want := chainTagForInbound(in.Tag)
		has, got := chainOuts[want], routed[in.Tag]
		switch {
		case has && got != want:
			return fmt.Errorf("%w:入站 %q 有链式出站 %q,而规则把它指向 %q",
				ErrChainNotRouted, in.Tag, want, orNone(got))
		case !has && got != "":
			return fmt.Errorf("%w:入站 %q 被规则指向 %q,但没有这个链式出站",
				ErrChainNotRouted, in.Tag, got)
		}
		delete(chainOuts, want)
		delete(routed, in.Tag)
	}

	for _, ep := range cfg.Endpoints {
		if !ep.IsServer() {
			continue
		}
		// 固定链式的 WireGuard 入口:chain-out-<tag> 必须真的被它的 peer 用到。
		if want := ChainTagFor(ep.Tag); chainOuts[want] {
			if !wgUsed[want] {
				return fmt.Errorf("%w:WireGuard 入口 %q 有链式出站 %q,但没有 peer 走它", ErrChainNotRouted, ep.Tag, want)
			}
			delete(chainOuts, want)
		}
	}

	// 剩下的链式出站没有任何入站认领 —— 它不会被使用,而配置里看起来
	// 一切正常。留着它等于给下一个读配置的人一个错误的印象。
	for tag := range chainOuts {
		return fmt.Errorf("%w:出站 %q 没有对应的入站", ErrChainNotRouted, tag)
	}
	for in, out := range routed {
		return fmt.Errorf("%w:规则把不存在的入站 %q 指向 %q", ErrChainNotRouted, in, out)
	}
	for in := range authRoutes {
		return fmt.Errorf("%w:规则按认证身份分流不存在的入站 %q", ErrChainNotRouted, in)
	}
	for in := range rejectAt {
		return fmt.Errorf("%w:兜底拒绝规则指向不存在的入站 %q", ErrChainNotRouted, in)
	}
	for tag := range egressOuts {
		if !usedEgress[tag] {
			return fmt.Errorf("%w:出口出站 %q 没有任何规则指向", ErrChainNotRouted, tag)
		}
	}

	// 有规则就必须有显式 final;没有链式出站就不该有 route 段 ——
	// 后者是直连节点与 V7 之前逐字节相同的前提。
	if cfg.Route == nil {
		return nil
	}
	if len(cfg.Route.Rules) == 0 {
		return fmt.Errorf("%w:配置里有 route 段却没有任何规则", ErrChainNotRouted)
	}
	if !allOuts[cfg.Route.Final] {
		return fmt.Errorf("%w:route.final 是 %q,但配置里没有这个出站",
			ErrChainNotRouted, orNone(cfg.Route.Final))
	}
	return nil
}

// assertEgressRouted 断言一个多出口入站的路由是闭合的:
//
//   - 有一条兜底拒绝规则,而且排在它全部出口规则之后(sing-box 按顺序匹配,排在前面就什么都拒了);
//   - 没有固定的链式规则或链式出站(两种模式只能有一种);
//   - 入站上的每一个用户名恰好被一条出口规则认领,规则里的每一个名字都是这个入站的用户。
//
// 少认领一个名字的后果是那个人的连接被兜底拒绝 —— 响亮;但规则里多一个不存在的名字说明两边不是
// 同一处生成的,而那正是分叉的开始。没有兜底规则的后果最坏:没被认领的连接落到 final(direct),
// 从入口机自己的 IP 出去,没有任何一层报错。
func assertEgressRouted(in Inbound, auth map[string]string, rejectAt, lastAuthAt map[string]int,
	routed map[string]string, chainOuts map[string]bool) error {
	reject, ok := rejectAt[in.Tag]
	if !ok {
		return fmt.Errorf("%w:多出口入站 %q 缺少兜底拒绝规则 —— 没被认领的连接会从 direct 出去",
			ErrChainNotRouted, in.Tag)
	}
	if last, any := lastAuthAt[in.Tag]; any && last > reject {
		return fmt.Errorf("%w:多出口入站 %q 的兜底拒绝规则排在出口规则前面", ErrChainNotRouted, in.Tag)
	}
	if got := routed[in.Tag]; got != "" {
		return fmt.Errorf("%w:多出口入站 %q 还被一条固定规则指向 %q", ErrChainNotRouted, in.Tag, got)
	}
	if chainOuts[chainTagForInbound(in.Tag)] {
		return fmt.Errorf("%w:多出口入站 %q 还有固定的链式出站", ErrChainNotRouted, in.Tag)
	}
	users := make(map[string]bool, len(in.Users))
	for _, u := range in.Users {
		if u.Name == "" {
			return fmt.Errorf("%w:多出口入站 %q 上有没有名字的用户,分不出他去哪个出口",
				ErrChainNotRouted, in.Tag)
		}
		users[u.Name] = true
		if _, claimed := auth[u.Name]; !claimed {
			return fmt.Errorf("%w:多出口入站 %q 的用户 %q 没有被任何出口规则认领",
				ErrChainNotRouted, in.Tag, u.Name)
		}
	}
	for name := range auth {
		if !users[name] {
			return fmt.Errorf("%w:多出口入站 %q 的出口规则里有不存在的用户 %q",
				ErrChainNotRouted, in.Tag, name)
		}
	}
	return nil
}

func orNone(s string) string {
	if s == "" {
		return "(无)"
	}
	return s
}

// UDPTimeoutFor 按节点内存给出 UDP NAT 会话的最长驻留时间。
//
// 每条 UDP 会话在超时之前都占着一个出站 socket 与若干 Go 侧结构。QUIC 让
// 现在几乎每个网页都开 UDP,会话数在小内存机器上能堆到四位数 —— 5 分钟的
// 默认值意味着这堆东西要留五分钟。压短它不是为了省下多少 MB,
// 而是给「最多同时存在多少条」定一个更小的上界。
//
// 返回空串表示不写这一项:
//
//	内存 0     没探测过。不猜 —— 与 TCP 调优里"读不到内存就中止"是同一条规矩
//	内存 > 512 算出来就是 sing-box 自己的默认值(5m)
//
// 后一种情况尤其重要:写一个与默认值相同的字段,行为一个字节都不变,
// 却会改掉配置哈希 —— 于是全站每台机器都显示「待部署」,而部署下去什么也没发生。
func UDPTimeoutFor(memMB int) string {
	switch {
	case memMB <= 0:
		return ""
	case memMB <= 256:
		return "2m"
	case memMB <= 512:
		return "3m"
	default:
		return ""
	}
}

// buildInbound 渲染一个入站。plan 是 planUsers 给出的用户行(已按用户代码排好序 ——
// 同一组用户始终渲染出字节一致的配置,否则配置哈希会因 map 遍历顺序变化而抖动,diff 也不可读),
// 名字与凭据都取自它:多出口入站上每行是一份派生凭据,固定出口入站上就是用户本人那一份。
func buildInbound(params InboundParams, plan []userEntry, memTotalMB int) (Inbound, error) {

	base := Inbound{
		Tag:        params.Tag,
		Listen:     ProxyListenAll,
		ListenPort: params.ListenPort,
		// 两种协议都走同一份监听选项:UDP 会话与 TFO 与协议无关,
		// 按协议各写一份的话,加协议时漏掉一处就是"某种入站的调优静默失效"。
		TCPFastOpen: params.TCPFastOpen,
		UDPTimeout:  UDPTimeoutFor(memTotalMB),
	}

	switch params.Protocol {
	case ProtocolSnell:
		version, err := ParseSnellVersion(params.SnellVersion)
		if err != nil {
			return Inbound{}, fmt.Errorf("入站 %s:%w", params.Tag, err)
		}
		// **共享模式下才允许空用户列表,而且那时它必须是空的。**
		//
		// 多用户模式下渲染成空列表会让 sing-box 静默退回单用户模式,
		// 而那个模式的服务端根本不读请求里的 client-id —— 于是每一个
		// 拿到过这个入站 psk 的人(psk 就在他的客户端配置里)照常连得上、
		// 照常上网,计数器一个都不产生,面板上一个字都不说。
		// 见 ErrSnellNoUsers 的注释与 V14 技术验证 §4。
		//
		// 共享模式渲染出来的**是同一份配置**,区别只在"这是不是他要的" ——
		// 那个区别在库里(snell_shared_psk),不在配置里。
		if params.SnellSharedPSK {
			if version != SharedPSKVersion {
				return Inbound{}, fmt.Errorf("%w(%s):实际是 v%d —— "+
					"共享模式唯一的理由是让 mihomo 能用,而它对 v6 是整份配置拒绝",
					ErrSnellSharedVersion, params.Tag, version)
			}
		} else if len(plan) == 0 {
			return Inbound{}, fmt.Errorf("%w(%s):"+
				"渲染成空列表会让它退回单用户模式,那时 psk 就是唯一凭据,"+
				"而 psk 在每个用户的客户端配置里。"+
				"确实想让所有人共用一把的话,去入口设置里打开「共享凭据」",
				ErrSnellNoUsers, params.Tag)
		}
		base.Type = "snell"
		base.Version = version
		base.PSK = params.SnellPSK
		// 两个模式字段按版本二选一渲染,而且只在非默认值时出现。
		//
		// 不按"库里存了什么就写什么":一个从 v6 改成 v5 的入站,
		// 库里那个 v6 模式还留着(与 ss_method 留在 VLESS 入站上同理),
		// 照写下去 sing-box 会拒绝启动 —— 而错误信息说的是模式名非法,
		// 不会提"这一项属于另一个版本"。
		switch version {
		case SnellVersion5:
			mode, err := ParseSnellObfsMode(string(params.SnellObfsMode))
			if err != nil {
				return Inbound{}, fmt.Errorf("入站 %s:%w", params.Tag, err)
			}
			if mode != SnellObfsNone {
				base.ObfsMode = string(mode)
			}
		default:
			mode, err := ParseSnellV6Mode(string(params.SnellV6Mode))
			if err != nil {
				return Inbound{}, fmt.Errorf("入站 %s:%w", params.Tag, err)
			}
			if mode != SnellV6Default {
				base.Mode = string(mode)
			}
		}
		// 共享模式下 users 渲染成空数组而不是整项不写:两种写法 sing-box
		// 都当单用户处理(实测),而空数组在配置里是**看得见的事实** ——
		// 读配置的人一眼看到"这个入口没有逐用户凭据",不必去猜是不是漏了。
		base.Users = make([]InboundUser, 0, len(plan))
		if !params.SnellSharedPSK {
			for _, ue := range plan {
				u := ue.User
				base.Users = append(base.Users, InboundUser{
					Name: ue.Name, UserKey: u.SnellUserKey,
				})
			}
		}

	case ProtocolAnyTLS:
		// TLS 按入口的 TLS 模式:REALITY 与 VLESS 相同;证书模式内联证书与私钥。
		// 用户凭据复用 UUID(当 password),与 Trojan 一样。
		base.Type = "anytls"
		base.TLS = anytlsTLS(params)
		base.Users = make([]InboundUser, 0, len(plan))
		for _, ue := range plan {
			base.Users = append(base.Users, InboundUser{Name: ue.Name, Password: ue.User.UUID})
		}

	case ProtocolTrojan:
		// TLS 与 VLESS 完全相同(REALITY),区别只在入站类型与用户凭据:
		// Trojan 的 password 就是用户的 UUID,没有 flow。
		base.Type = "trojan"
		base.TLS = realityTLS(params)
		base.Users = make([]InboundUser, 0, len(plan))
		for _, ue := range plan {
			u := ue.User
			base.Users = append(base.Users, InboundUser{Name: ue.Name, Password: u.UUID})
		}

	case ProtocolShadowsocks:
		base.Type = "shadowsocks"
		base.Method = string(params.SSMethod)
		if params.SSMethod.IsLegacy() {
			// 传统 AEAD:顶层 password 只在 users 为空、sing-box 退回单用户时才被读,
			// 必须是谁都没拿到过的一串,见 SSLegacyIdlePassword。
			idle, err := SSLegacyIdlePassword(params.SSPassword)
			if err != nil {
				return Inbound{}, fmt.Errorf("入站 %s 的密钥: %w", params.Tag, err)
			}
			base.Password = idle
			base.Users = make([]InboundUser, 0, len(plan))
			for _, ue := range plan {
				u := ue.User
				// 写进 users[].password 的就是客户端拿到的那一串 —— 取自同一个函数,
				// 而不是在这里认定"传统 AEAD 的 password 就是用户密钥"再写一遍。
				password, err := SSClientPassword(params.SSPassword, u.SSPassword, params.SSMethod)
				if err != nil {
					return Inbound{}, fmt.Errorf("用户 %s 的%w", u.Code, err)
				}
				base.Users = append(base.Users, InboundUser{Name: ue.Name, Password: password})
			}
			break
		}
		serverKey, err := SSKeyFor(params.SSPassword, params.SSMethod)
		if err != nil {
			return Inbound{}, fmt.Errorf("入站 %s 的密钥: %w", params.Tag, err)
		}
		base.Password = serverKey
		base.Users = make([]InboundUser, 0, len(plan))
		for _, ue := range plan {
			u := ue.User
			userKey, err := SSKeyFor(u.SSPassword, params.SSMethod)
			if err != nil {
				return Inbound{}, fmt.Errorf("用户 %s 的密钥: %w", u.Code, err)
			}
			base.Users = append(base.Users, InboundUser{Name: ue.Name, Password: userKey})
		}

	default:
		base.Type = "vless"
		base.TLS = realityTLS(params)
		base.Users = make([]InboundUser, 0, len(plan))
		for _, ue := range plan {
			u := ue.User
			base.Users = append(base.Users, InboundUser{
				Name: ue.Name,
				UUID: u.UUID,
				Flow: FlowVision,
			})
		}
	}
	return base, nil
}

// realityTLS 是 VLESS 与 Trojan 共用的那一份 REALITY 入站 TLS。两处各写一份的话,
// 改一个字段只改到一处,表现是一种协议的入口握手失败而另一种照常。
func realityTLS(params InboundParams) *InboundTLS {
	return &InboundTLS{
		Enabled:    true,
		ServerName: params.RealityDest,
		Reality: &RealityConfig{
			Enabled: true,
			Handshake: RealityHandshake{
				Server:     params.RealityDest,
				ServerPort: params.RealityPort,
			},
			PrivateKey: params.RealityPrivateKey,
			ShortID:    []string{params.ShortID},
		},
	}
}

// userName 是渲染进 users[].name 的值:不计流量的入口一律留空。
//
// **不计流量 = 不写 name,而不是去掉用户。** VLESS 没有"无 UUID"的模式,
// Shadowsocks 2022 的客户端密码是 serverPSK:userPSK 拼的 —— 退成单用户
// 之后用户手上那份全部连不上。留着凭据、只去掉名字,认证、撤销
// (把人从列表里去掉)、订阅全部照旧,变的只有"没有计数器"这一件事。
// 三种协议统一走这一处:漏掉其中一种的表现是那种入口"不计流量"开了没用,
// 而管理员看到的是一个打开的开关。
//
// 流量倍率不是 1× 的入口(SeparateCounter)写成「用户代码@入站 id」:计数器按入口分开,同步时拆回用户代码、
// 按这个入口的倍率折算。不计流量优先 —— 没有名字就没有计数器,倍率无从谈起。
func (p InboundParams) userName(u User) string {
	if p.Protocol == ProtocolWireGuard {
		// WireGuard 的名字写在逐 peer 出站的 tag 上,同一个人在同一台机器的两个 WireGuard 入口里必须是两个 tag,
		// 所以永远带入口 id(倍率 1× 时也一样,同步照样拆得回来)。不计流量时名字仍要有 —— 分流靠它 ——
		// 只是带上只用于路由的前缀、不进统计白名单。
		name := billing.EntryCounterName(u.Code, p.ID)
		if p.Unmetered || u.Code == WGProbeCode {
			return billing.RouteOnlyPrefix + name
		}
		return name
	}
	if p.Unmetered {
		return ""
	}
	if p.SeparateCounter {
		return billing.EntryCounterName(u.Code, p.ID)
	}
	return u.Code
}

// SeparateCounterOf 判断一个已渲染的入站是不是单独计数的(流量倍率不是 1×)。
// 判据是"有带入口后缀的用户名" —— 配置里没有别的痕迹。
func SeparateCounterOf(in Inbound) bool {
	for _, u := range in.Users {
		if _, id, ok := billing.SplitEntryCounter(u.Name); ok && id > 0 {
			return true
		}
	}
	return false
}

// UnmeteredOf 判断一个已渲染的入站是不是不计流量的。
//
// 判据是"有用户而且每一个都没有名字"(多出口入口上是"名字只用于路由")—— 配置里没有别的痕迹。
// 空用户列表不算(那是共享 Snell 或者没有用户,两者都另有判据),
// 一个有名字的都算计量:不计流量的入口不会渲染出任何名字。
func UnmeteredOf(in Inbound) bool {
	if len(in.Users) == 0 {
		return false
	}
	for _, u := range in.Users {
		if u.Name != "" && !IsRouteOnlyName(u.Name) {
			return false
		}
	}
	return true
}

// AssertStatsConsistent 断言统计白名单与入站用户列表完全一致。
// 这是配置生成的最后一道闸门,任何路径产出的配置都要过这一关。
//
// V8 之前它还断言「只有一个入站」。那一条随多入站取消,但两边集合相等
// 这条不变量一个字都没松:白名单缺项的表现仍然是用户能正常上网、
// 零流量记录、无任何报错。
func AssertStatsConsistent(cfg Config) error {
	// 入站级白名单必须正好是全部入站的 tag,且顺序一致 —— 顺序不同不影响
	// sing-box,但说明两者不是同一处生成的,而那正是分叉的开始。
	statsInbounds := cfg.Experimental.V2RayAPI.Stats.Inbounds
	if len(statsInbounds) != len(cfg.Inbounds) {
		return fmt.Errorf("%w:统计入站白名单有 %d 项,实际有 %d 个入站",
			ErrStatsMismatch, len(statsInbounds), len(cfg.Inbounds))
	}
	inbound := make(map[string]bool)
	for i, in := range cfg.Inbounds {
		if statsInbounds[i] != in.Tag {
			return fmt.Errorf("%w:统计入站白名单第 %d 项是 %q,入站标签是 %q",
				ErrStatsMismatch, i+1, statsInbounds[i], in.Tag)
		}
		for _, u := range in.Users {
			// 没有名字的用户(不计流量的入口)本来就没有计数器,
			// 白名单里不该有它 —— 有的话反而说明两边不是同一处生成的。
			// 不计流量的多出口入口上名字只用于路由,同理。
			if u.Name == "" || IsRouteOnlyName(u.Name) {
				continue
			}
			inbound[u.Name] = true
		}
	}

	stats := make(map[string]bool, len(cfg.Experimental.V2RayAPI.Stats.Users))
	for _, name := range cfg.Experimental.V2RayAPI.Stats.Users {
		stats[name] = true
	}

	var missingInStats, missingInInbound []string
	for name := range inbound {
		if !stats[name] {
			missingInStats = append(missingInStats, name)
		}
	}
	for name := range stats {
		if !inbound[name] {
			missingInInbound = append(missingInInbound, name)
		}
	}
	if len(missingInStats) == 0 && len(missingInInbound) == 0 {
		return nil
	}

	sort.Strings(missingInStats)
	sort.Strings(missingInInbound)
	return fmt.Errorf("%w:统计白名单缺少 %v,入站用户列表缺少 %v",
		ErrStatsMismatch, missingInStats, missingInInbound)
}

func validateParams(params NodeParams, inbounds []InboundParams) error {
	if err := ValidatePort(params.APIPort, "V2Ray API"); err != nil {
		return err
	}
	if err := validateWGMemory(params, inbounds); err != nil {
		return err
	}

	seenTag := make(map[string]bool, len(inbounds))
	seenPort := make(map[int]string, len(inbounds))
	for _, in := range inbounds {
		if err := ValidateTag(in.Tag); err != nil {
			return fmt.Errorf("入站标签非法: %w", err)
		}
		if seenTag[in.Tag] {
			return fmt.Errorf("入站标签 %q 出现多次", in.Tag)
		}
		seenTag[in.Tag] = true
		if in.SeparateCounter && in.ID <= 0 {
			// 单独计数的用户名里带入站 id,同步靠它找回倍率;0 会让计数器指向一个不存在的入口。
			return fmt.Errorf("入站 %s 要单独计数(流量倍率不是 1×),但没有入站 id", in.Tag)
		}

		if err := ValidatePort(in.ListenPort, "入站 "+in.Tag+" 的监听"); err != nil {
			return err
		}
		if in.ListenPort == params.APIPort {
			return fmt.Errorf("入站 %s 的监听端口与 V2Ray API 端口相同(均为 %d)",
				in.Tag, in.ListenPort)
		}
		// 同机重复监听端口的后果是第二个入站 bind 失败、整个 sing-box 起不来,
		// 而 check 通过 —— 拦在这里,不要拖到部署的健康检查。
		if other, dup := seenPort[in.ListenPort]; dup {
			return fmt.Errorf("入站 %s 与 %s 的监听端口相同(均为 %d)",
				other, in.Tag, in.ListenPort)
		}
		seenPort[in.ListenPort] = in.Tag

		if err := validateInbound(in); err != nil {
			return fmt.Errorf("入站 %s:%w", in.Tag, err)
		}
	}
	return nil
}

func validateInbound(in InboundParams) error {
	if err := validateEgresses(in); err != nil {
		return err
	}
	// 同一个链路代码可以出现多行(多出口入口上各选一个出口,或经两条路认证到这里),
	// 它们是同一份基础凭据:只拿第一行去查格式与重复,其余行的凭据在多出口上是派生的、互不相同。
	in.Users = firstLinkRows(in.Users)
	// 协议分派。两边互不校验对方的字段 —— SS 入站上 REALITY 那几列
	// 本来就是空的,拿 VLESS 的规矩去量它会让一个正常入站保存不了。
	switch in.Protocol {
	case ProtocolSnell:
		if err := validateSnellParams(in); err != nil {
			return err
		}
	case ProtocolShadowsocks:
		if err := validateShadowsocksParams(in); err != nil {
			return err
		}
	case ProtocolAnyTLS:
		if err := validateAnyTLSParams(in); err != nil {
			return err
		}
	case ProtocolWireGuard:
		if err := validateWGParams(in); err != nil {
			return err
		}
	default:
		if err := validateVLESSParams(in); err != nil {
			return err
		}
	}

	seenCode := make(map[string]bool, len(in.Users))
	for _, u := range in.Users {
		if err := ValidateUserCode(u.Code); err != nil {
			return err
		}
		if seenCode[u.Code] {
			return fmt.Errorf("%w:用户代码 %s 出现多次", ErrDuplicateUser, u.Code)
		}
		seenCode[u.Code] = true
	}
	return nil
}

func validateVLESSParams(in InboundParams) error {
	if err := validateRealityParams(in); err != nil {
		return err
	}
	return validateUUIDUsers(in)
}

// validateRealityParams 校验 REALITY 那一组(VLESS、Trojan,以及 REALITY 模式的 AnyTLS)。
func validateRealityParams(in InboundParams) error {
	if err := ValidatePort(in.RealityPort, "握手目标"); err != nil {
		return err
	}
	if err := ValidateHandshakeServer(in.RealityDest); err != nil {
		return err
	}
	if err := ValidateRealityPrivateKey(in.RealityPrivateKey); err != nil {
		return err
	}
	return ValidateShortID(in.ShortID)
}

// validateUUIDUsers 校验以 UUID 为凭据的入站上的用户(VLESS、Trojan、AnyTLS)。
func validateUUIDUsers(in InboundParams) error {
	seenUUID := make(map[string]bool, len(in.Users))
	for _, u := range in.Users {
		if err := ValidateUUID(u.UUID); err != nil {
			return fmt.Errorf("用户 %s 的 %w", u.Code, err)
		}
		// UUID 重复意味着两个用户共用同一凭据,流量无法区分。
		if seenUUID[u.UUID] {
			return fmt.Errorf("%w:UUID 被多个用户共用", ErrDuplicateUser)
		}
		seenUUID[u.UUID] = true
	}
	return nil
}

func validateSnellParams(in InboundParams) error {
	version, err := ParseSnellVersion(in.SnellVersion)
	if err != nil {
		return err
	}
	if err := ValidateSnellKey(in.SnellPSK); err != nil {
		return fmt.Errorf("入站 %w", err)
	}
	// 按版本只校验属于这个版本的那一项。另一项留着不管 ——
	// 它与 VLESS 入站上残留的 ss_method 同类:切版本时不清空是刻意的,
	// 切回去还能用,而拿另一个版本的规矩去量它会让一个正常入站保存不了。
	if version == SnellVersion5 {
		if _, err := ParseSnellObfsMode(string(in.SnellObfsMode)); err != nil {
			return err
		}
	} else if _, err := ParseSnellV6Mode(string(in.SnellV6Mode)); err != nil {
		return err
	}

	// 共享模式不校验用户凭据 —— 它们一个都不会进配置。
	// 拿它们的格式去拦一个共享入口,会让一个与用户凭据完全无关的入口
	// 因为某个存量用户还没 backfill 而保存不了。
	if in.SnellSharedPSK {
		if version != SharedPSKVersion {
			return fmt.Errorf("%w:实际是 v%d", ErrSnellSharedVersion, version)
		}
		return nil
	}

	seenKey := make(map[string]bool, len(in.Users))
	for _, u := range in.Users {
		if err := ValidateSnellKey(u.SnellUserKey); err != nil {
			return fmt.Errorf("用户 %s 的%w", u.Code, err)
		}
		// 上游对重复 userkey 是【启动失败】(snell: duplicate user key),
		// 那算响亮;但仍要在这里拦住 —— 让错误落在保存入站时,
		// 而不是十几秒后的部署失败回滚里。
		if seenKey[u.SnellUserKey] {
			return fmt.Errorf("%w:Snell userkey 被多个用户共用", ErrDuplicateUser)
		}
		seenKey[u.SnellUserKey] = true
	}
	// psk 与某个 userkey 相同不会让 sing-box 报错(实测通过),
	// 但那意味着一个用户的身份凭据等于人人都有的那一串 ——
	// 谁都能冒充他,而他的流量会记在别人的账上。
	if seenKey[in.SnellPSK] {
		return fmt.Errorf("%w:某个用户的 Snell userkey 与入站 psk 相同,"+
			"而 psk 在每个人的客户端配置里", ErrDuplicateUser)
	}
	return nil
}

func validateShadowsocksParams(in InboundParams) error {
	if _, err := ParseSSMethod(string(in.SSMethod)); err != nil {
		return err
	}
	if err := ValidateSSKey(in.SSPassword); err != nil {
		return fmt.Errorf("入站 %w", err)
	}

	seenKey := make(map[string]bool, len(in.Users))
	for _, u := range in.Users {
		if err := ValidateSSKey(u.SSPassword); err != nil {
			return fmt.Errorf("用户 %s 的%w", u.Code, err)
		}
		// 与 UUID 同理:两个用户共用同一 PSK 时流量无法区分,
		// 而 sing-box 只会用第一个匹配上的用户名记账 —— 另一个人永远是 0。
		if seenKey[u.SSPassword] {
			return fmt.Errorf("%w:Shadowsocks 密钥被多个用户共用", ErrDuplicateUser)
		}
		seenKey[u.SSPassword] = true
	}
	return nil
}

// Rendered 是一份渲染完成的配置及其摘要。
type Rendered struct {
	Config Config
	JSON   []byte
	SHA256 string
}

// RenderJSON 渲染配置并计算其 SHA-256,供 revision 记录与幂等判断使用。
func RenderJSON(params NodeParams) (Rendered, error) {
	cfg, err := Render(params)
	if err != nil {
		return Rendered{}, err
	}
	data, err := cfg.MarshalIndent()
	if err != nil {
		return Rendered{}, fmt.Errorf("序列化配置: %w", err)
	}
	return Rendered{Config: cfg, JSON: data, SHA256: SHA256(data)}, nil
}

// ---------- Mieru 出口那一跳 ----------

// normalizeMieruEgress 按 ID 升序拷贝一份。
//
// 与 normalizeInbounds 同一条道理:确定性不能依赖调用方,否则某条路径
// 忘了排序,那台机器会在两个哈希之间来回抖 ——「已同步」与「待部署」
// 反复跳,而两次渲染的内容完全一样。
func normalizeMieruEgress(in []MieruEgressParams) []MieruEgressParams {
	out := make([]MieruEgressParams, len(in))
	copy(out, in)
	sort.SliceStable(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// buildMieruEgressInbound 渲染那个只监听回环的 socks 入站。
//
// 它没有用户 —— socks 入站的空 users 表示不做认证。这在公网上是一个
// 敞开的代理,所以 **listen 硬编码成 127.0.0.1**,不接受调用方指定:
// 那一栏一旦可配,某天有人为了"方便调试"填了 0.0.0.0,
// 而那台机器就此变成一个任何人都能用的开放代理,面板一个字都不会说。
func buildMieruEgressInbound(e MieruEgressParams) (Inbound, error) {
	if strings.TrimSpace(e.Tag) == "" {
		return Inbound{}, errors.New("Mieru 出口的入站 tag 为空")
	}
	if err := ValidatePort(e.ListenPort, "Mieru 出口回环端口"); err != nil {
		return Inbound{}, err
	}
	return Inbound{
		Type:       "socks",
		Tag:        e.Tag,
		Listen:     "127.0.0.1",
		ListenPort: e.ListenPort,
		// 显式空列表而不是 nil:nil 会渲染成 "users": null,
		// 而 sing-box 对 null 与 [] 的处理未必一样 —— 这一条不值得赌。
		Users: []InboundUser{},
	}, nil
}

// firstLinkRows 去掉同一个链路代码的重复行(保留第一行)。
func firstLinkRows(users []User) []User {
	out := make([]User, 0, len(users))
	seen := make(map[string]bool)
	for _, u := range users {
		if u.Link {
			if seen[u.Code] {
				continue
			}
			seen[u.Code] = true
		}
		out = append(out, u)
	}
	return out
}
