package subscription

import (
	"strconv"

	"github.com/litebox/litebox/internal/externalproxy"
	"github.com/litebox/litebox/internal/nodemem"
	"github.com/litebox/litebox/internal/singbox"
)

// 能力矩阵(VNext §14.1 / PROTO03):把「可以导入」「可以作为出站」「可以安装为自建入站」
// 「可按用户计量」「某客户端能导出」分开列,不用一个支持标记代替。
//
// **客户端那几列不是手写的结论**:每一格都拿一条代表性的线路,走真正下发时那一套转换(EntryFor /
// EntryForExternal)与兼容判据(Compat)现算 —— 手写一张表,改了序列化器忘了改表,
// 矩阵就会说一件不成立的事。自建与外部那几列的判据同样取自代码里唯一的那一处。

// CapabilityCell 是一格:支持与否,不支持时说为什么;Verified 表示这一格经过真实客户端 / 真机验证。
type CapabilityCell struct {
	OK       bool   `json:"ok"`
	Note     string `json:"note,omitempty"`
	Verified bool   `json:"verified"`
	// Evidence 只在客户端那几列上有(R09):可生成 / 已解析 / 已真连,带验证的客户端版本与日期。
	// Verified 在这几列上等于「已真连」。
	Evidence *EvidenceRecord `json:"evidence,omitempty"`
}

// CapabilityRow 是一种协议(或一种协议的一个变体)。
type CapabilityRow struct {
	Key      string                    `json:"key"`
	Label    string                    `json:"label"`
	Kind     string                    `json:"kind"` // SELF / EXTERNAL
	Columns  map[string]CapabilityCell `json:"columns"`
	Comments string                    `json:"comments,omitempty"`
}

// CapabilityColumns 是列的顺序与名字。
var CapabilityColumns = []struct {
	Key   string `json:"key"`
	Label string `json:"label"`
}{
	{"selfhost", "自建入站"},
	{"metering", "按用户计量"},
	{"import", "外部导入"},
	{"outbound", "节点出站 / 链式出口"},
	{"chain_landing", "链式落地"},
	{"multi_egress", "共享入站多出口"},
	{"relay", "nginx / realm 转发落地"},
	{"uri", "分享链接"},
	{"sing-box", "sing-box"},
	{"clash", "Clash / mihomo"},
	{"stash", "Stash"},
	{"surge", "Surge"},
	{"loon", "Loon"},
	{"quanx", "Quantumult X"},
}

func yes(note string, verified bool) CapabilityCell {
	return CapabilityCell{OK: true, Note: note, Verified: verified}
}
func no(note string) CapabilityCell { return CapabilityCell{Note: note} }

// clientCells 拿一条代表性条目,按真正下发的那一套判据算出客户端那几列。
func clientCells(e Entry, cols map[string]CapabilityCell) {
	if e.URI != "" {
		cols["uri"] = yes("", false)
	} else if e.WG != nil {
		cols["uri"] = no("没有通用的分享链接;用标准 .conf 导入 WireGuard 官方客户端")
	} else {
		cols["uri"] = no("没有通用的分享链接")
	}
	for _, k := range []ClientKind{"sing-box", "clash", ClientStash, ClientSurge, ClientLoon, ClientQuanX} {
		r := Compat(k, []Entry{e})
		if len(r.Exported) == 1 {
			// 证据按「客户端 × 协议 × TLS 形态 × 传输层」查(R09),不再按客户端一律记已验证。
			ev := r.Exported[0].Evidence
			c := yes(ev.Note(), ev.Level == EvidenceConnected)
			c.Evidence = ev
			cols[string(k)] = c
		} else {
			cols[string(k)] = no(r.Skipped[0].Reason)
		}
	}
}

// CapabilityMatrix 现算整张矩阵。
func CapabilityMatrix() []CapabilityRow {
	rows := []CapabilityRow{}
	cred := Credentials{UUID: "11111111-2222-4333-8444-555555555555", SSPassword: "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=",
		SnellUserKey: "userkey", MieruPassword: "pw", UserCode: "user_000001"}
	reality := Node{DisplayName: "x", Host: "203.0.113.1", Port: 443, RealityDest: "www.example.com",
		RealityPublicKey: "pbk", RealityShortID: "abcd"}

	self := []struct {
		key, label string
		node       Node
		metering   CapabilityCell
		comments   string
	}{
		{"VLESS_REALITY", "VLESS + REALITY", withProto(reality, singbox.ProtocolVLESSReality), yes("", true), ""},
		{"TROJAN", "Trojan + REALITY", withProto(reality, singbox.ProtocolTrojan), yes("", true),
			"VNext 新增:TLS 复用 REALITY(不需要证书与域名),用户凭据复用 UUID。真机验过部署拨测与 mihomo / sing-box 真实连接"},
		{"SS2022", "Shadowsocks 2022", Node{DisplayName: "x", Host: "203.0.113.1", Port: 8388, Protocol: singbox.ProtocolShadowsocks,
			SSMethod: singbox.SSMethodAES128GCM, SSServerKey: "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY="}, yes("", true),
			"要求节点时钟准确(偏差超过约 30 秒全部用户连不上)"},
		{"SS_LEGACY", "Shadowsocks 传统 AEAD", Node{DisplayName: "x", Host: "203.0.113.1", Port: 8388, Protocol: singbox.ProtocolShadowsocks,
			SSMethod: singbox.SSMethodLegacyAES128GCM, SSServerKey: "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY="}, yes("", false),
			"与时钟无关;没有 replay 防护,多用户逐个试解密"},
		{"SNELL", "Snell(逐用户凭据)", Node{DisplayName: "x", Host: "203.0.113.1", Port: 9000, Protocol: singbox.ProtocolSnell,
			SnellVersion: 6, SnellPSK: "psk"}, yes("", true),
			"要节点上的 sing-box ≥ 1.14;v6 进 Clash 那一份(version 6 + userkey)要 mihomo ≥ 1.19.35,旧版遇到 v6 拒绝整份配置;v5 进不了 Clash"},
		{"ANYTLS_REALITY", "AnyTLS + REALITY", anytlsNode(reality, singbox.TLSModeReality), yes("", false),
			"v24 新增。mihomo 的 anytls 没有 reality-opts,所以进不了 Clash;没有验证过的分享链接写法"},
		{"ANYTLS_CERT", "AnyTLS(正式证书)", anytlsNode(reality, singbox.TLSModeCert), yes("", false),
			"客户端按系统 CA 校验、SNI 是证书上的域名;保存时校验证书链与域名。没有在真机上验证过(测试机没有域名)"},
		{"ANYTLS_SELF_SIGNED", "AnyTLS(自签证书)", anytlsNode(reality, singbox.TLSModeSelfSigned), yes("", false),
			"不跳过校验:sing-box 固定证书公钥(要客户端 ≥ 1.13,旧版遇到这个字段整份配置解析失败),mihomo 固定整张证书的指纹;没有通用的分享链接写法"},
		{"WIREGUARD", "WireGuard", wireguardNode(), yes("逐 peer 计数", true),
			"v25 新增,走 UDP。节点上的 sing-box 要编进 WireGuard,有效内存不低于 " + strconv.Itoa(nodemem.WireGuardInboundMinMB) +
				" MiB。标准 .conf 在门户里逐条下载;一条线路同一时间只能在一台设备上用"},
		{"SNELL_SHARED", "Snell(共享凭据)", Node{DisplayName: "x", Host: "203.0.113.1", Port: 9000, Protocol: singbox.ProtocolSnell,
			SnellVersion: 5, SnellPSK: "psk", SnellSharedPSK: true}, no("共享 psk:没有分用户流量,只有入口整体流量"),
			"撤销一个人 = 换 psk = 所有人一起断;停用、过期、超额的用户照样连得上"},
	}
	// 真机验过的组合(证据,不是能力):能不能由能力表回答,验没验过只能登记。本机真实二进制实测不算真机。
	// v24 真机(djj-ph 入口 + shlii-NY 落地,sing-box 1.14.10):SS2022 入口链到 Trojan / AnyTLS 自签落地,
	// Trojan、逐用户 Snell v5 / v6、AnyTLS REALITY / 自签的多出口,真实客户端逐条取回的出口 IP 与出口一一对上。
	// AnyTLS 的 REALITY 当落地、正式证书两格没有在真机上验过(后者测试机没有域名)。
	realChain := map[string]bool{"VLESS_REALITY": true, "SS2022": true, "SS_LEGACY": true, "TROJAN": true,
		"ANYTLS_SELF_SIGNED": true, "WIREGUARD": true}
	realMulti := map[string]bool{"VLESS_REALITY": true, "SS2022": true, "SS_LEGACY": true, "TROJAN": true,
		"SNELL": true, "ANYTLS_REALITY": true, "ANYTLS_SELF_SIGNED": true, "WIREGUARD": true}
	for _, s := range self {
		cols := map[string]CapabilityCell{
			"selfhost": yes("", true), "metering": s.metering,
			"import":   no("这是自建入站;外部导入见下面外部那几行"),
			"outbound": no("自建入站不是出站"),
		}
		// 两列都由 singbox 的协议能力表回答(protospec.go),不在这里另写一份名单。
		if singbox.Protocol(s.node.Protocol).ChainLandable() {
			cols["chain_landing"] = yes("", realChain[s.key])
		} else {
			cols["chain_landing"] = no("这一版不能当链式落地:发起方拼不出连它的出站")
		}
		if reason := singbox.MultiEgressBlock(s.node.Protocol, s.node.SnellSharedPSK); reason == "" {
			cols["multi_egress"] = yes("同一端口按凭据分出口,未匹配的拒绝", realMulti[s.key])
		} else {
			cols["multi_egress"] = no(reason)
		}
		switch {
		case s.node.Protocol == singbox.ProtocolSnell:
			cols["relay"] = no("Snell 不能当落地(另一台机器的 sing-box 版本要求)")
		case s.node.Protocol.UDPOnly():
			cols["relay"] = yes("只能 realm(UDP)", false)
		default:
			cols["relay"] = yes("TCP 透传", false)
		}
		if e, err := EntryFor(cred, s.node); err == nil {
			clientCells(e, cols)
		}
		rows = append(rows, CapabilityRow{Key: s.key, Label: s.label, Kind: "SELF", Columns: cols, Comments: s.comments})
	}

	// Mieru:另一个进程(mita),端口段。
	mieruCols := map[string]CapabilityCell{
		"selfhost": yes("mita,一个入口一个实例", true), "metering": yes("", true), "import": no(""), "outbound": no(""),
		"chain_landing": no("一条转发只指一个上游端口,而客户端会在整段里跳"), "relay": no("端口段对单端口"),
		"multi_egress": no("mita 的出口是实例级的:一个入口一个出口,多出口要一个出口一个实例(不做)"),
		"uri":          yes("mierus://", false), "sing-box": no("sing-box 没有 mieru 出站"),
		"clash": {OK: true, Note: EvidenceRecord{Level: EvidenceGenerated}.Note(), Evidence: &EvidenceRecord{Level: EvidenceGenerated}},
		// 「没有写法」是 LiteBox 这一侧的适配缺口,不等于客户端没有这个能力(Stash 的文档就列有 Mieru,R09)。
		"stash": no("LiteBox 的 Stash 适配器还没有 Mieru 的写法(未实现、未验证)"),
		"surge": no("LiteBox 的 Surge 适配器还没有 Mieru 的写法(未实现、未验证)"),
		"loon":  no("LiteBox 的 Loon 适配器还没有 Mieru 的写法(未实现、未验证)"),
		"quanx": no("LiteBox 的 Quantumult X 适配器还没有 Mieru 的写法(未实现、未验证)"),
	}
	rows = append(rows, CapabilityRow{Key: "MIERU", Label: "Mieru", Kind: "SELF", Columns: mieruCols,
		Comments: "可以有出口(经本机 sing-box 的回环 socks 入站)"})

	// 外部代理:导入与出站的判据取自 externalproxy。
	ext := []struct {
		p      externalproxy.Protocol
		params externalproxy.Params
	}{
		{externalproxy.ProtocolShadowsocks, externalproxy.Params{Method: "aes-128-gcm", Password: "pw"}},
		{externalproxy.ProtocolVMess, externalproxy.Params{UUID: cred.UUID, TLS: true, SNI: "cdn.example.net", Network: "ws", Path: "/"}},
		{externalproxy.ProtocolVLESS, externalproxy.Params{UUID: cred.UUID, TLS: true, SNI: "cdn.example.net"}},
		{externalproxy.ProtocolTrojan, externalproxy.Params{Password: "pw", TLS: true, SNI: "cdn.example.net"}},
		{externalproxy.ProtocolHysteria2, externalproxy.Params{Password: "pw", TLS: true, SNI: "cdn.example.net"}},
		{externalproxy.ProtocolTUIC, externalproxy.Params{UUID: cred.UUID, Password: "pw", TLS: true, SNI: "cdn.example.net"}},
		{externalproxy.ProtocolAnyTLS, externalproxy.Params{Password: "pw", TLS: true, SNI: "cdn.example.net"}},
		{externalproxy.ProtocolWireGuard, externalproxy.Params{}},
	}
	for _, x := range ext {
		cols := map[string]CapabilityCell{
			"selfhost":      no("外部导入已支持不代表自建安装已支持"),
			"metering":      no("上游给的是整个机场账号的总量,按我们的用户拆不开"),
			"import":        yes("", true),
			"chain_landing": no(""),
			"multi_egress":  no("外部代理只能当别的入口的出口"),
		}
		if x.p.DialableByNode() {
			cols["outbound"] = yes("", true)
		} else {
			cols["outbound"] = no("节点上的 sing-box 是精简构建,不含 QUIC")
		}
		if x.p.RelayableByNginx() {
			cols["relay"] = yes("nginx / realm", false)
		} else if x.p.RelayableByRealm() {
			cols["relay"] = yes("只能 realm(UDP)", false)
		} else {
			cols["relay"] = no("")
		}
		if !x.p.SubscribableAsEntry() {
			for _, k := range []string{"uri", "sing-box", "clash", "stash", "surge", "loon", "quanx"} {
				cols[k] = no("只当节点的出口,不进任何订阅")
			}
			rows = append(rows, CapabilityRow{Key: "EXT_" + string(x.p), Label: "外部 " + x.p.Label(), Kind: "EXTERNAL", Columns: cols})
			continue
		}
		e, err := EntryForExternal(ExternalProxy{DisplayName: "x", Protocol: x.p, Server: "203.0.113.1", Port: 443,
			Params: x.params, RawURI: "x://placeholder"})
		if err == nil {
			clientCells(e, cols)
			cols["uri"] = yes("透传上游的原始链接", true)
		}
		rows = append(rows, CapabilityRow{Key: "EXT_" + string(x.p), Label: "外部 " + x.p.Label(), Kind: "EXTERNAL", Columns: cols})
	}
	return rows
}

// wireguardNode 是 WireGuard 入口的代表性条目。密钥现生成,不写死在代码里。
func wireguardNode() Node {
	priv, _ := singbox.GenerateWGPrivateKey()
	pub, _ := singbox.WGPublicKey(priv)
	return Node{DisplayName: "x", Host: "203.0.113.1", Port: 51820, Protocol: singbox.ProtocolWireGuard,
		WGInboundID: 1, WGPublicKey: pub, WGPSK: true}
}

// anytlsNode 是 AnyTLS 某一种 TLS 模式的代表性条目。自签那一种现生成一张证书:指纹由它算出来,
// 不写死一份证书在代码里(写死的证书会被扫描器当成泄露的私钥)。
func anytlsNode(reality Node, mode singbox.TLSMode) Node {
	n := withProto(reality, singbox.ProtocolAnyTLS)
	n.TLSMode = mode
	if mode != singbox.TLSModeReality {
		n.TLSServerName = "cdn.example.com"
	}
	if mode == singbox.TLSModeSelfSigned {
		n.TLSCertPEM, _, _ = singbox.GenerateSelfSignedCert(n.TLSServerName)
	}
	return n
}

func withProto(n Node, p singbox.Protocol) Node {
	n.Protocol = p
	return n
}
