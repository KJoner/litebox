package singbox

import (
	"crypto/ecdh"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"regexp"
	"strconv"
	"strings"

	"github.com/litebox/litebox/internal/billing"
	"github.com/litebox/litebox/internal/nodemem"
)

// WireGuard(v25)。
//
// 它在 sing-box 里不是 inbound / outbound,而是顶层的一个 endpoint:一个监听端口、一把服务端私钥、一组 peer,
// 既能收连接(像入站)、又能被路由规则当成出站。system=false 时在用户态跑 gVisor 网络栈 ——
// 不建 TUN 设备、不改系统路由、不要额外权限,代价是内存随流量上涨(见 WGTuneFor)。
//
// ---------- 与代理协议最大的不同:它没有「用户」 ----------
//
// 别的入站按 users[].name 设 metadata.User,计数器、auth_user 分流都靠它。WireGuard 的 peer 没有名字,
// sing-box 也不为它设 metadata.User(上游 protocol/wireguard/endpoint.go 只设 Inbound 与 Source),
// 所以 user>>> 计数器与 auth_user 在它上面【一条都不会出现,而且不报错】。能用的身份只有一个:
// **隧道内的源地址**。每个 peer 的 allowed_ips 只有它自己那一个 /32(和 /128),别的源地址在解密之后
// 就被 WireGuard 自己丢掉(cryptokey routing,实测伪造源地址的包到不了路由),所以按源地址认人是可靠的。
//
// 于是每个 peer 在配置里是三样东西:
//
//	endpoints[].peers[]   公钥、预共享密钥、allowed_ips = 隧道地址
//	route.rules[]         {inbound: 入口 tag, source_ip_cidr: 隧道地址, outbound: "wg:<名字>"}
//	outbounds[]           tag = "wg:<名字>":直连出口是一个 direct,别的出口是只有一个成员的 selector
//
// 那个逐 peer 的出站就是计数器:stats.outbounds 里列上它,outbound>>>wg:<名字>>>>traffic 就是这个人的流量
// (上游自带的统计,不改源码;实测 TCP 与 UDP 都准)。<名字> 与别的协议同一套写法(代码@入口[#出口]),
// 同步时去掉前缀,倍率、出口、账本的逻辑一个字都不用另写。

// ProtocolWireGuard 是 WireGuard 入口。
const ProtocolWireGuard Protocol = "WIREGUARD"

// WGOutboundPrefix 是逐 peer 出站的 tag 前缀。去掉它就是计数器名字。
const WGOutboundPrefix = "wg:"

// WGBuildTags 是 sing-box 认得 WireGuard 所需的构建标签。两个缺一不可:system=false 走 gVisor,
// 只有 with_wireguard 时 check 能过、启动时才失败。
var WGBuildTags = []string{"with_wireguard", "with_gvisor"}

const (
	// DefaultWGMTU 是 sing-box 自己的默认值。
	DefaultWGMTU = 1408
	// MinWGMTU 是 IPv6 要求的下限;MaxWGMTU 是 1500 的以太网减去 IPv4 + UDP + WireGuard 头(60 字节)。
	MinWGMTU = 1280
	MaxWGMTU = 1440
	// WGClientKeepalive 是标准配置文件里的 PersistentKeepalive:客户端多在 NAT 后面,不保活时一两分钟没流量,
	// 服务端发来的包就进不来了。**只写进 .conf**:订阅里的客户端会把每条线路都加载起来,给它们保活等于让
	// 用户的每台设备都一直拿同一把私钥抢着握手(见 WGSingleDeviceNote)。
	WGClientKeepalive = 25
)

// WGSingleDeviceNote 是 WireGuard 与代理协议不同、而且用户一定会撞上的一点。
const WGSingleDeviceNote = "一条 WireGuard 线路同一时间只能在一台设备上用:它按密钥认设备,两台设备用同一把密钥时," +
	"服务端只回给最后说话的那一台,另一台会断。也不要把它放进自动测速的分组 —— 每次测速都会抢一次"

// 隧道网段。地址由用户代码与出口槽位直接算出来,不存分配表:
//
//	10.64.0.0/10 的 22 位主机号 = 1 位种类(用户 / 链路) + 7 位出口槽位 + 14 位编号
//
// 编号取自 user_000001 / chain_000001 —— 它一经分配不复用,所以地址天然不冲突,也不用担心「地址回收给了别人」。
// 不同入口上的同一个人地址相同:每个入口是独立的网络栈,规则都带着入口 tag。
var (
	wgNet4 = netip.MustParsePrefix("10.64.0.0/10")
	wgNet6 = netip.MustParsePrefix("fd4c:6974:6562:6f78::/64")
	// wgServer4 / wgServer6 是服务端自己的隧道地址,取在槽位 127 上(出口槽位只用到 MaxWGSlot),不会分给任何人。
	wgServer4 = netip.MustParseAddr("10.127.255.254")
	wgServer6 = netip.MustParseAddr("fd4c:6974:6562:6f78::3f:fffe")
)

const (
	// MaxWGSlot 是出口槽位的上限(0 = 固定出口,1~126 = 多出口入口上的出口)。
	MaxWGSlot = 126
	wgMaxCode = 1<<14 - 1
)

// WGProbeCode 是部署拨测专用的那个 peer 的代码。
//
// 别的协议用真实用户的凭据拨测;WireGuard 不行 —— 同一把密钥从两处说话时,服务端只认最后那一处,
// 拿用户的密钥拨测会把他正在用的连接顶掉,他的设备一重连又会把拨测顶掉,于是一份好配置被判成失败回滚。
// 所以每个入口固定带一个拨测 peer,密钥由入口私钥派生(只有面板与这台节点算得出),走的是与用户完全相同的
// 派生、规则与出站;它不计数、不进订阅、不在配置比对里出现。
const WGProbeCode = "probe_000000"

var (
	ErrWGKey   = errors.New("WireGuard 密钥非法,应为 32 字节的标准 base64")
	ErrWGMTU   = fmt.Errorf("MTU 只能在 %d~%d 之间(0 = 默认 %d)", MinWGMTU, MaxWGMTU, DefaultWGMTU)
	wgCodeExpr = regexp.MustCompile(`^(user|chain|probe)_([0-9]{6,})$`)
)

// GenerateWGPrivateKey 生成一把 X25519 私钥(标准 base64,与 wg genkey 同一种形状)。
func GenerateWGPrivateKey() (string, error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return encodeWGPrivate(raw), nil
}

func encodeWGPrivate(raw [32]byte) string {
	// RFC 7748 的钳位。X25519 计算时会自己再做一遍,这里做是为了存下来的就是规范形式 ——
	// 有的客户端会原样比对 wg pubkey 的结果。
	raw[0] &= 248
	raw[31] = raw[31]&127 | 64
	return base64.StdEncoding.EncodeToString(raw[:])
}

// ValidateWGKey 校验一把密钥(私钥、公钥、预共享密钥同一种形状)。
func ValidateWGKey(key string) error {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(key))
	if err != nil || len(raw) != 32 {
		return ErrWGKey
	}
	return nil
}

// WGPublicKey 由私钥算公钥。
func WGPublicKey(private string) (string, error) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(private))
	if err != nil || len(raw) != 32 {
		return "", ErrWGKey
	}
	k, err := ecdh.X25519().NewPrivateKey(raw)
	if err != nil {
		return "", ErrWGKey
	}
	return base64.StdEncoding.EncodeToString(k.PublicKey().Bytes()), nil
}

// ValidateWGMTU 校验 MTU;0 表示用默认值。
func ValidateWGMTU(mtu int) error {
	if mtu != 0 && (mtu < MinWGMTU || mtu > MaxWGMTU) {
		return ErrWGMTU
	}
	return nil
}

// EffectiveWGMTU 把 0 解析成默认值。
func EffectiveWGMTU(mtu int) int {
	if mtu == 0 {
		return DefaultWGMTU
	}
	return mtu
}

// WGPeer 是一个用户在一个 WireGuard 入口上的全部参数。
type WGPeer struct {
	PrivateKey string
	PublicKey  string
	PSK        string // 入口没开预共享密钥时为空
	V4         netip.Addr
	V6         netip.Addr
}

// AllowedIPs 是服务端那一侧给这个 peer 的地址:只有它自己的那两个,别的源地址一律被丢掉。
func (p WGPeer) AllowedIPs() []string {
	return []string{p.V4.String() + "/32", p.V6.String() + "/128"}
}

const (
	wgKeyLabel   = "litebox-wg-key-v1|"
	wgPSKLabel   = "litebox-wg-psk-v1|"
	wgProbeLabel = "litebox-wg-probe-v1"
)

// WGPeerFor 派生一个用户在某个入口上的 WireGuard 参数。
//
// 密钥由用户的 UUID 派生(HMAC-SHA256,消息 = 固定前缀 | 入口 id),与 Trojan / AnyTLS 复用 UUID 是同一个决定:
//   - 重置 UUID 时 WireGuard 的密钥一起换,原有的「重置凭据」标脏路径直接覆盖它,不多一份要 backfill 的凭据;
//   - 不同入口密钥不同 —— 同一把公钥出现在两台机器上没有安全问题,但撤销与排查时分不清是哪一条;
//   - 链路凭据(chain_xxxxxx)本来就有 UUID,链式到 WireGuard 入口不需要新的凭据形状;
//   - 多出口入口上传进来的是按出口派生过的 UUID(DeriveEgressUser),每个出口因此是不同的密钥。
//
// u.WGSlot 是出口槽位(inbound_egresses.wg_slot),固定出口为 0。
func WGPeerFor(u User, inboundID int64, psk bool) (WGPeer, error) {
	if u.UUID == "" {
		return WGPeer{}, fmt.Errorf("用户 %s 还没有 UUID", u.Code)
	}
	v4, v6, err := wgAddresses(u.Code, u.WGSlot)
	if err != nil {
		return WGPeer{}, err
	}
	key := []byte(strings.ToLower(u.UUID))
	id := strconv.FormatInt(inboundID, 10)
	priv := encodeWGPrivate(wgMAC(key, wgKeyLabel+id))
	pub, err := WGPublicKey(priv)
	if err != nil {
		return WGPeer{}, err
	}
	p := WGPeer{PrivateKey: priv, PublicKey: pub, V4: v4, V6: v6}
	if psk {
		sum := wgMAC(key, wgPSKLabel+id)
		p.PSK = base64.StdEncoding.EncodeToString(sum[:])
	}
	return p, nil
}

func wgMAC(key []byte, msg string) (out [32]byte) {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(msg))
	copy(out[:], mac.Sum(nil))
	return out
}

// wgAddresses 由用户代码与出口槽位算隧道地址。
func wgAddresses(code string, slot int) (netip.Addr, netip.Addr, error) {
	m := wgCodeExpr.FindStringSubmatch(code)
	if m == nil {
		return netip.Addr{}, netip.Addr{}, fmt.Errorf("用户代码 %q 分配不了 WireGuard 隧道地址", code)
	}
	n, err := strconv.Atoi(m[2])
	if err != nil || n > wgMaxCode || (n == 0) != (m[1] == "probe") {
		return netip.Addr{}, netip.Addr{}, fmt.Errorf("用户代码 %q 的编号超出 WireGuard 隧道网段能容纳的 %d 个", code, wgMaxCode)
	}
	if slot < 0 || slot > MaxWGSlot {
		return netip.Addr{}, netip.Addr{}, fmt.Errorf("出口槽位 %d 超出 WireGuard 隧道网段能容纳的 %d 个", slot, MaxWGSlot)
	}
	host := uint32(n) | uint32(slot)<<14
	if m[1] == "chain" {
		host |= 1 << 21
	}
	b4 := wgNet4.Addr().As4()
	binary.BigEndian.PutUint32(b4[:], binary.BigEndian.Uint32(b4[:])|host)
	b6 := wgNet6.Addr().As16()
	binary.BigEndian.PutUint32(b6[12:], host)
	return netip.AddrFrom4(b4), netip.AddrFrom16(b6), nil
}

// WGProbeUser 是部署拨测用的那个 peer(见 WGProbeCode)。入口私钥不合法时返回错误。
func WGProbeUser(serverPrivate string) (User, error) {
	if err := ValidateWGKey(serverPrivate); err != nil {
		return User{}, err
	}
	sum := wgMAC([]byte(strings.TrimSpace(serverPrivate)), wgProbeLabel)
	id, err := CredentialUUID.derive(base64.StdEncoding.EncodeToString(sum[:]), []byte(wgProbeLabel))
	if err != nil {
		return User{}, err
	}
	return User{Code: WGProbeCode, UUID: id}, nil
}

// WGClient 是连一个 WireGuard 服务端所需的参数(自建入口或外部 WireGuard)。
type WGClient struct {
	PrivateKey    string
	PeerPublicKey string
	PSK           string
	// Addresses 是本端的隧道地址(带前缀长度)。
	Addresses  []string
	MTU        int
	Keepalive  int
	Reserved   []int
	AllowedIPs []string
	// Workers 是收发加解密协程数,0 = 按 CPU 数(上游默认)。
	Workers int
}

// Endpoint 是 sing-box 顶层 endpoints 里的一个 WireGuard 端点。
//
// 有 ListenPort 的是入口(服务端),没有的是出站(客户端)。
type Endpoint struct {
	Type string `json:"type"`
	Tag  string `json:"tag"`
	// System 恒为 false,而且写出来:读配置的人一眼看得到「没有建 TUN 设备」。
	System     bool           `json:"system"`
	MTU        int            `json:"mtu,omitempty"`
	Address    []string       `json:"address"`
	PrivateKey string         `json:"private_key"`
	ListenPort int            `json:"listen_port,omitempty"`
	UDPTimeout string         `json:"udp_timeout,omitempty"`
	Workers    int            `json:"workers,omitempty"`
	Peers      []EndpointPeer `json:"peers"`
}

// EndpointPeer 是端点上的一个 peer。
type EndpointPeer struct {
	Address      string   `json:"address,omitempty"`
	Port         int      `json:"port,omitempty"`
	PublicKey    string   `json:"public_key"`
	PreSharedKey string   `json:"pre_shared_key,omitempty"`
	AllowedIPs   []string `json:"allowed_ips"`
	Keepalive    int      `json:"persistent_keepalive_interval,omitempty"`
	Reserved     []int    `json:"reserved,omitempty"`
}

const endpointTypeWireGuard = "wireguard"

// IsServer 表示这是一个入口(监听端口的那一侧)。
func (e Endpoint) IsServer() bool { return e.ListenPort != 0 }

// wgClientEndpoint 是「连一个 WireGuard 服务端」唯一的构建函数:链式与多出口出站、部署拨测、订阅里的客户端配置共用。
func wgClientEndpoint(c WGClient, tag, server string, port int) (Endpoint, error) {
	if strings.TrimSpace(server) == "" {
		return Endpoint{}, errors.New("WireGuard 服务端地址不能为空")
	}
	if err := ValidatePort(port, "WireGuard 服务端"); err != nil {
		return Endpoint{}, err
	}
	if err := ValidateWGKey(c.PrivateKey); err != nil {
		return Endpoint{}, fmt.Errorf("本端私钥:%w", err)
	}
	if err := ValidateWGKey(c.PeerPublicKey); err != nil {
		return Endpoint{}, fmt.Errorf("对端公钥:%w", err)
	}
	if c.PSK != "" {
		if err := ValidateWGKey(c.PSK); err != nil {
			return Endpoint{}, fmt.Errorf("预共享密钥:%w", err)
		}
	}
	if len(c.Addresses) == 0 {
		return Endpoint{}, errors.New("WireGuard 缺少本端的隧道地址")
	}
	for _, a := range c.Addresses {
		if _, err := netip.ParsePrefix(a); err != nil {
			return Endpoint{}, fmt.Errorf("WireGuard 隧道地址 %q 非法(要带前缀长度,如 10.0.0.2/32)", a)
		}
	}
	allowed := c.AllowedIPs
	if len(allowed) == 0 {
		allowed = []string{"0.0.0.0/0", "::/0"}
	}
	return Endpoint{
		Type: endpointTypeWireGuard, Tag: tag, MTU: c.MTU, Address: c.Addresses, PrivateKey: c.PrivateKey,
		Workers: c.Workers,
		Peers: []EndpointPeer{{
			Address: server, Port: port, PublicKey: c.PeerPublicKey, PreSharedKey: c.PSK,
			AllowedIPs: allowed, Keepalive: c.Keepalive, Reserved: c.Reserved,
		}},
	}, nil
}

// WGClientFor 把「一个自建 WireGuard 入口 + 一个用户」翻成客户端参数。
//
// 两个隧道地址都带上:链式过来的连接目标可能是 IPv6,而出站没有 IPv6 本端地址时那一类连接会直接失败。
// 给最终用户的配置要不要带 IPv6 由订阅那一侧按入口设置决定。
func WGClientFor(in InboundParams, u User) (WGClient, error) {
	pub := in.WGPublicKey
	if pub == "" {
		var err error
		if pub, err = WGPublicKey(in.WGPrivateKey); err != nil {
			return WGClient{}, fmt.Errorf("入口的 WireGuard 密钥:%w", err)
		}
	}
	p, err := WGPeerFor(u, in.ID, in.WGPSK)
	if err != nil {
		return WGClient{}, err
	}
	return WGClient{
		PrivateKey: p.PrivateKey, PeerPublicKey: pub, PSK: p.PSK,
		Addresses: p.AllowedIPs(), MTU: in.WGMTU,
	}, nil
}

// DefaultWGDNS 是入口没填 DNS 时写进客户端配置的服务器。它们从隧道里访问,不经用户本地的网络。
const DefaultWGDNS = "1.1.1.1, 8.8.8.8"

// WGConfText 把一份客户端参数写成标准的 wg-quick 配置(.conf),各平台的 WireGuard 客户端都能导入。
// comments 逐行写在开头;dns 为空时不写那一行。
func WGConfText(c WGClient, server string, port int, dns string, comments ...string) (string, error) {
	// 参数的校验与节点配置同一处:写得出 .conf 的,一定也拨得出去。
	ep, err := wgClientEndpoint(c, "conf", server, port)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	for _, line := range comments {
		// 一行一条:名字里混进换行会把后半截变成一个不认识的键,整份配置导入失败。
		if line = strings.Join(strings.Fields(line), " "); line != "" {
			b.WriteString("# " + line + "\n")
		}
	}
	row := func(key, value string) {
		if value != "" {
			b.WriteString(key + " = " + value + "\n")
		}
	}
	p := ep.Peers[0]
	b.WriteString("[Interface]\n")
	row("PrivateKey", ep.PrivateKey)
	row("Address", strings.Join(ep.Address, ", "))
	row("DNS", dns)
	if ep.MTU > 0 {
		row("MTU", strconv.Itoa(ep.MTU))
	}
	b.WriteString("\n[Peer]\n")
	row("PublicKey", p.PublicKey)
	row("PresharedKey", p.PreSharedKey)
	row("AllowedIPs", strings.Join(p.AllowedIPs, ", "))
	// IPv6 的 Endpoint 要带方括号,地址本身不带(与 nodes.ipv6_address 的约定一致)。
	row("Endpoint", net.JoinHostPort(p.Address, strconv.Itoa(p.Port)))
	if p.Keepalive > 0 {
		row("PersistentKeepalive", strconv.Itoa(p.Keepalive))
	}
	return b.String(), nil
}

// buildWGEndpoint 渲染一个 WireGuard 入口。plan 里已经含有拨测 peer(planUsers 加的)。
func buildWGEndpoint(in InboundParams, plan []userEntry, params NodeParams) (Endpoint, error) {
	ep := Endpoint{
		Type: endpointTypeWireGuard, Tag: in.Tag, MTU: in.WGMTU,
		Address:    []string{wgServer4.String() + "/32", wgServer6.String() + "/128"},
		PrivateKey: in.WGPrivateKey, ListenPort: in.ListenPort,
		UDPTimeout: UDPTimeoutFor(params.MemTotalMB),
		Workers:    WGTuneFor(params.MemLimitMB).Workers,
		Peers:      make([]EndpointPeer, 0, len(plan)),
	}
	seen := make(map[string]string, len(plan))
	for _, ue := range plan {
		p, err := WGPeerFor(ue.User, in.ID, in.WGPSK)
		if err != nil {
			return Endpoint{}, fmt.Errorf("入站 %s:%w", in.Tag, err)
		}
		// 地址撞了意味着两个人的流量分不开、而且后一个 peer 会把前一个的 allowed_ips 抢走 ——
		// WireGuard 不报错,只是前一个人从此收不到任何回包。
		for _, ip := range p.AllowedIPs() {
			if other, dup := seen[ip]; dup {
				return Endpoint{}, fmt.Errorf("入站 %s:%s 与 %s 的隧道地址 %s 相同", in.Tag, other, ue.Name, ip)
			}
			seen[ip] = ue.Name
		}
		ep.Peers = append(ep.Peers, EndpointPeer{
			PublicKey: p.PublicKey, PreSharedKey: p.PSK, AllowedIPs: p.AllowedIPs(),
		})
	}
	return ep, nil
}

// WGOutbound 把一份客户端参数翻成「出站」(实际是端点,见 Outbound.WG)。
func WGOutbound(c WGClient, tag, server string, port int) (Outbound, error) {
	ep, err := wgClientEndpoint(c, tag, server, port)
	if err != nil {
		return Outbound{}, err
	}
	return Outbound{Type: endpointTypeWireGuard, Tag: tag, WG: &ep}, nil
}

// SetDial 把一个出站的连接目标换成别的地址(经透明转发过去)。只换地址与端口,协议参数一个都不动。
func (o *Outbound) SetDial(host string, port int) {
	if o.WG == nil {
		o.Server, o.ServerPort = host, port
		return
	}
	ep := *o.WG
	ep.Peers = append([]EndpointPeer{}, ep.Peers...)
	for i := range ep.Peers {
		ep.Peers[i].Address, ep.Peers[i].Port = host, port
	}
	o.WG = &ep
}

// allOutbounds 是配置里能被路由规则指向的全部东西:出站,加上没有监听端口的 WireGuard 端点。
func allOutbounds(cfg Config) []Outbound {
	out := make([]Outbound, 0, len(cfg.Outbounds)+len(cfg.Endpoints))
	out = append(out, cfg.Outbounds...)
	for i := range cfg.Endpoints {
		if ep := cfg.Endpoints[i]; !ep.IsServer() {
			out = append(out, Outbound{Type: endpointTypeWireGuard, Tag: ep.Tag, WG: &ep})
		}
	}
	return out
}

// assertWGKeysUnique 断言同一台机器上没有两个端点用同一把私钥。
//
// 同一把密钥的两个端点会在对端互相顶掉:两条线路各自都「通」,只是时断时续,而 check 与启动都不报错。
func assertWGKeysUnique(eps []Endpoint) error {
	seen := make(map[string]string, len(eps))
	for _, ep := range eps {
		if other, dup := seen[ep.PrivateKey]; dup {
			return fmt.Errorf("%w:%s 与 %s 用了同一把 WireGuard 私钥,它们会在对端互相顶掉;"+
				"让它们共用同一个出口,或给其中一个换一把密钥", ErrWGRoute, other, ep.Tag)
		}
		seen[ep.PrivateKey] = ep.Tag
	}
	return nil
}

// WGTune 是带 WireGuard 端点(入口或出站)的机器的运行参数,由有效内存算出来,不给管理员填。
type WGTune struct {
	// Workers 是加解密协程数;0 = 不写(上游默认按 CPU 数)。
	Workers int
	// MemoryLimitMB 是写进 experimental.debug.memory_limit 的值;0 = 不写。
	MemoryLimitMB int
}

// WGTuneFor 按有效内存给出运行参数。
//
// **没有 memory_limit 的 WireGuard 在小内存机器上不能用**(压测,1 核、5 个人各 4 条流):下行一跑起来
// sing-box 的内存就顶到上限,之后上行与 UDP 直接停住 —— gVisor 的收发窗口按带宽时延积涨,而 Go 默认等堆翻倍才回收。
// 只调 GC 比例(gc_percent)救不回来,memory_limit 才行:它让回收在接近上限时变勤,代价是多用一些 CPU。
// 上游把这个值除以 1.5 再交给 Go(debug.SetMemoryLimit),它是软上限:不会杀连接,也不会让分配失败。
//
// 它只管 Go 堆,管不住内核替每条连接留的套接字缓冲 —— 同时跑满的连接上百条时,128 MiB 的机器仍会被后者占满。
// 那一半靠构建时把每条连接的初始缓冲调小来减轻(scripts/singbox-overlay),剩下的是这一档内存的真实上限。
//
// 按档取值而不是按公式现算:内存上限每变 1 MiB 就改一次配置哈希的话,一台限额抖动的机器会一直「待部署」。
// 没探测过(0)按入口门槛那一档取。2 GiB 以上不写:那里的上限由窗口本身封顶,用不着它。
func WGTuneFor(limitMB int) WGTune {
	switch {
	case limitMB > 0 && limitMB < nodemem.WireGuardInboundMinMB:
		// 只会有出站(入口被内存门槛拦着)。取得太低(48)时回收本身就把 CPU 吃满,吞吐反而掉一半。
		return WGTune{Workers: 1, MemoryLimitMB: 60}
	case limitMB < 256:
		// 单个加解密协程:1 核机器上默认就是 1,多核的小内存机器上多开几个换不来吞吐,只多占队列。
		return WGTune{Workers: 1, MemoryLimitMB: 84}
	case limitMB < 512:
		return WGTune{MemoryLimitMB: 168}
	case limitMB < 1024:
		return WGTune{MemoryLimitMB: 336}
	case limitMB < 2048:
		return WGTune{MemoryLimitMB: 672}
	}
	return WGTune{}
}

// wgDebugFor 只要配置里有 WireGuard 端点就给出 Go 运行时的内存上限 —— **入口与出站都要**。
//
// 只拿 WireGuard 当出口的机器同样会被拖垮:压测里 64 与 128 MiB 的机器不写它,16 条下行流就把内存顶满,
// 之后 UDP 停住、统计接口不应答,而进程还在、端口还在听;写了就正常。所以出站没有内存门槛,但有这个上限。
// 没有任何端点的机器不写:它们的配置必须逐字节不变。
func wgDebugFor(eps []Endpoint, limitMB int) *DebugConfig {
	if len(eps) == 0 {
		return nil
	}
	if t := WGTuneFor(limitMB); t.MemoryLimitMB > 0 {
		return &DebugConfig{MemoryLimit: strconv.Itoa(t.MemoryLimitMB) + "MB"}
	}
	return nil
}

// validateWGMemory 是内存门槛的最后一道:渲染输入里不该出现这种组合(node 层会先把它摘掉并说明),
// 真的出现了就拒绝渲染,而不是把一份会拖垮整台机器的配置发下去。
func validateWGMemory(params NodeParams, inbounds []InboundParams) error {
	for _, in := range inbounds {
		if in.Protocol != ProtocolWireGuard {
			continue
		}
		if reason := nodemem.WireGuardInboundBlock(params.MemLimitMB); reason != "" {
			return fmt.Errorf("入站 %s:%s", in.Tag, reason)
		}
	}
	return nil
}

// wgBlockedDestinations 是经 WireGuard 入口一律不许访问的目的地址。
//
// **载重。** sing-box 把发往端点自己隧道地址的连接改写成 127.0.0.1(上游为了能访问本机服务),
// 而节点回环上有无认证的 V2Ray API 与 Mieru 出口的 socks —— 不拦的话任何一个用户都能经隧道读到全部用户的
// 流量计数、甚至借道别的入口。实测不加这条规则时 curl 隧道地址:28080 连得上。
func wgBlockedDestinations() []string {
	return []string{"127.0.0.0/8", "::1/128", wgNet4.String(), wgNet6.String()}
}

// buildWGRoutes 给一个 WireGuard 入口生成规则与逐 peer 的出站。
//
// target 给出一行用户该去的真实出站 tag(固定出口、多出口各自解析好)。
func buildWGRoutes(in InboundParams, ep Endpoint, plan []userEntry, target func(userEntry) string) ([]RouteRule, []Outbound) {
	rules := make([]RouteRule, 0, len(plan)+2)
	outs := make([]Outbound, 0, len(plan))
	rules = append(rules, RouteRule{Inbound: []string{in.Tag}, IPCIDR: wgBlockedDestinations(), Action: RouteActionReject})
	for i, ue := range plan {
		tag := WGOutboundPrefix + ue.Name
		real := target(ue)
		if real == "" {
			// 没有去向的 peer 不写规则:它会落到最后那条拒绝上,而不是从 direct 出去。
			continue
		}
		if real == OutboundTag {
			outs = append(outs, Outbound{Type: "direct", Tag: tag})
		} else {
			outs = append(outs, Outbound{Type: "selector", Tag: tag, Outbounds: []string{real}})
		}
		rules = append(rules, RouteRule{Inbound: []string{in.Tag}, SourceIPCIDR: ep.Peers[i].AllowedIPs, Outbound: tag})
	}
	// 兜底拒绝。绝不能省:省了它,没匹配上的流量会落到 final(direct),从入口机自己的 IP 出去。
	rules = append(rules, RouteRule{Inbound: []string{in.Tag}, Action: RouteActionReject})
	return rules, outs
}

// buildWGInboundOutbounds 解析一个 WireGuard 入口的去向(直连 / 固定链式 / 多出口),生成真实出站、
// 逐 peer 的出站与规则。
func buildWGInboundOutbounds(in InboundParams, ep Endpoint, plan []userEntry, built map[string]Outbound) ([]RouteRule, []Outbound, error) {
	var outs []Outbound
	target := func(userEntry) string { return OutboundTag }
	switch {
	case in.MultiEgress:
		names := make(map[int64][]string)
		tags := make(map[int64]string, len(in.Egresses))
		for _, ue := range plan {
			names[ue.Egress] = append(names[ue.Egress], ue.Name)
		}
		for _, e := range in.Egresses {
			tags[e.ID] = e.OutboundTag()
		}
		extra, err := buildEgressOutbounds(in, names, built)
		if err != nil {
			return nil, nil, err
		}
		outs = extra
		target = func(ue userEntry) string { return tags[ue.Egress] }
	case in.Chain != nil:
		tag := ChainTagFor(in.Tag)
		chain, err := buildSharedChain(*in.Chain, tag, built)
		if err != nil {
			return nil, nil, fmt.Errorf("入站 %s 的%w", in.Tag, err)
		}
		outs = chain
		target = func(userEntry) string { return tag }
	}
	rules, perPeer := buildWGRoutes(in, ep, plan, target)
	return rules, append(outs, perPeer...), nil
}

// WGUserOf 把逐 peer 出站的 tag 还原成计数器名字;不是那种 tag 时 ok 为假。
func WGUserOf(tag string) (name string, ok bool) {
	return strings.CutPrefix(tag, WGOutboundPrefix)
}

// isWGProbeName 表示这个名字是拨测 peer。
func isWGProbeName(name string) bool {
	code, _, _ := billing.SplitEntryCounter(name)
	return code == WGProbeCode
}

// ErrWGRoute 表示 WireGuard 入口的 peer、规则、出站与统计白名单对不上。
var ErrWGRoute = errors.New("WireGuard 入口的路由不闭合")

// wgRouting 是一份配置里一个 WireGuard 入口的路由事实,断言与配置比对都从它读。
type wgRouting struct {
	// users[i] 是第 i 个 peer 对应的名字(出站 tag 去掉前缀);没有规则指向的 peer 是空串。
	users []string
	// targets[i] 是第 i 个 peer 的真实出站 tag(direct 或 selector 的那一个成员)。
	targets []string
}

// wgRoutingOf 按规则把 peer 与名字对起来。
func wgRoutingOf(cfg Config, ep Endpoint) wgRouting {
	outs := make(map[string]Outbound, len(cfg.Outbounds))
	for _, o := range cfg.Outbounds {
		outs[o.Tag] = o
	}
	byIP := make(map[string]string)
	if cfg.Route != nil {
		for _, r := range cfg.Route.Rules {
			if len(r.SourceIPCIDR) == 0 || !containsString(r.Inbound, ep.Tag) {
				continue
			}
			for _, ip := range r.SourceIPCIDR {
				byIP[ip] = r.Outbound
			}
		}
	}
	rt := wgRouting{users: make([]string, len(ep.Peers)), targets: make([]string, len(ep.Peers))}
	for i, p := range ep.Peers {
		if len(p.AllowedIPs) == 0 {
			continue
		}
		tag := byIP[p.AllowedIPs[0]]
		name, ok := WGUserOf(tag)
		if !ok {
			continue
		}
		rt.users[i] = name
		if o := outs[tag]; o.Type == "selector" && len(o.Outbounds) == 1 {
			rt.targets[i] = o.Outbounds[0]
		} else if o.Type == "direct" {
			rt.targets[i] = OutboundTag
		}
	}
	return rt
}

// assertWGRouted 断言每个 WireGuard 入口的路由是闭合的,返回被它们用到的真实出站 tag。
//
// 这里错了没有任何一层会报错:少一条规则,那个人的流量被拒绝(还算响亮);规则指错出站,他从别的出口出去;
// 出站没进统计白名单,他能上网而流量恒为零;没拦隧道地址,他能读到节点回环上的 API。
func assertWGRouted(cfg Config) (map[string]bool, error) {
	used := make(map[string]bool)
	all := make(map[string]bool)
	for _, o := range cfg.Outbounds {
		all[o.Tag] = true
	}
	for _, e := range cfg.Endpoints {
		if !e.IsServer() {
			all[e.Tag] = true
		}
	}
	counted := make(map[string]bool)
	for _, tag := range cfg.Experimental.V2RayAPI.Stats.Outbounds {
		if counted[tag] {
			return nil, fmt.Errorf("%w:统计白名单里 %q 出现两次", ErrWGRoute, tag)
		}
		counted[tag] = true
	}
	claimed := make(map[string]bool)
	for _, ep := range cfg.Endpoints {
		if !ep.IsServer() {
			continue
		}
		if err := assertWGRules(cfg, ep); err != nil {
			return nil, err
		}
		rt := wgRoutingOf(cfg, ep)
		for i, name := range rt.users {
			if name == "" {
				return nil, fmt.Errorf("%w:入口 %q 的第 %d 个 peer 没有规则指向", ErrWGRoute, ep.Tag, i+1)
			}
			tag := WGOutboundPrefix + name
			if claimed[tag] {
				return nil, fmt.Errorf("%w:出站 %q 被两个 peer 共用,流量会记到同一个人头上", ErrWGRoute, tag)
			}
			claimed[tag] = true
			if rt.targets[i] == "" || !all[rt.targets[i]] {
				return nil, fmt.Errorf("%w:入口 %q 的 %q 没有可用的出口", ErrWGRoute, ep.Tag, name)
			}
			used[rt.targets[i]] = true
			if counted[tag] == IsRouteOnlyName(name) {
				return nil, fmt.Errorf("%w:%q 在统计白名单里的状态不对", ErrWGRoute, tag)
			}
		}
	}
	for _, o := range cfg.Outbounds {
		if strings.HasPrefix(o.Tag, WGOutboundPrefix) && !claimed[o.Tag] {
			return nil, fmt.Errorf("%w:出站 %q 没有任何 peer 使用", ErrWGRoute, o.Tag)
		}
	}
	for tag := range counted {
		if !claimed[tag] {
			return nil, fmt.Errorf("%w:统计白名单里的 %q 没有对应的 peer", ErrWGRoute, tag)
		}
	}
	return used, nil
}

// assertWGRules 断言一个入口的规则形状:第一条拒绝本机与隧道地址,最后一条兜底拒绝,中间全是按源地址分流。
func assertWGRules(cfg Config, ep Endpoint) error {
	if cfg.Route == nil {
		return fmt.Errorf("%w:入口 %q 没有路由规则", ErrWGRoute, ep.Tag)
	}
	var mine []RouteRule
	for _, r := range cfg.Route.Rules {
		if containsString(r.Inbound, ep.Tag) {
			mine = append(mine, r)
		}
	}
	if len(mine) < 2 {
		return fmt.Errorf("%w:入口 %q 缺少兜底规则", ErrWGRoute, ep.Tag)
	}
	first, last := mine[0], mine[len(mine)-1]
	if first.Action != RouteActionReject || len(first.IPCIDR) < len(wgBlockedDestinations()) {
		return fmt.Errorf("%w:入口 %q 没有先拒绝本机回环与隧道地址 —— 用户能经隧道访问节点本机的服务",
			ErrWGRoute, ep.Tag)
	}
	if last.Action != RouteActionReject || len(last.IPCIDR) > 0 || len(last.SourceIPCIDR) > 0 {
		return fmt.Errorf("%w:入口 %q 缺少兜底拒绝规则 —— 没匹配上的流量会从 direct 出去", ErrWGRoute, ep.Tag)
	}
	peers := make(map[string]bool)
	for _, p := range ep.Peers {
		for _, ip := range p.AllowedIPs {
			peers[ip] = true
		}
	}
	for _, r := range mine[1 : len(mine)-1] {
		if r.Action != "" || len(r.SourceIPCIDR) == 0 || !strings.HasPrefix(r.Outbound, WGOutboundPrefix) {
			return fmt.Errorf("%w:入口 %q 有一条不按源地址分流的规则", ErrWGRoute, ep.Tag)
		}
		for _, ip := range r.SourceIPCIDR {
			if !peers[ip] {
				return fmt.Errorf("%w:入口 %q 的规则里有不属于任何 peer 的地址 %s", ErrWGRoute, ep.Tag, ip)
			}
		}
	}
	return nil
}

func validateWGParams(in InboundParams) error {
	if in.ID <= 0 {
		return errors.New("WireGuard 入站没有入站 id —— 密钥派生与计数器名字都要用它")
	}
	if err := ValidateWGKey(in.WGPrivateKey); err != nil {
		return fmt.Errorf("服务端私钥:%w", err)
	}
	if err := ValidateWGMTU(in.WGMTU); err != nil {
		return err
	}
	slots := make(map[int]int64)
	for _, e := range in.Egresses {
		if e.WGSlot < 1 || e.WGSlot > MaxWGSlot {
			return fmt.Errorf("出口 %d 没有隧道地址槽位", e.ID)
		}
		if other, dup := slots[e.WGSlot]; dup {
			return fmt.Errorf("出口 %d 与 %d 的隧道地址槽位相同", other, e.ID)
		}
		slots[e.WGSlot] = e.ID
	}
	return validateUUIDUsers(in)
}

// ---------- 配置比对 ----------

// withInboundViews 把 WireGuard 入口补成 inbound 的样子接在入站列表后面,只给配置比对用:用户增减、凭据更换、
// 入口增删、出口变化那几段比对因此对它一字不差地生效。读出来的名字与凭据都来自配置本身(peer + 规则),
// 不来自数据库 —— 比对的一边是从节点上读回来的。
func withInboundViews(cfg Config) Config {
	var views []Inbound
	for i := range cfg.Endpoints {
		ep := cfg.Endpoints[i]
		if !ep.IsServer() {
			continue
		}
		v := Inbound{Type: endpointTypeWireGuard, Tag: ep.Tag, ListenPort: ep.ListenPort, UDPTimeout: ep.UDPTimeout, wg: &ep}
		rt := wgRoutingOf(cfg, ep)
		for j, name := range rt.users {
			if name == "" || isWGProbeName(name) {
				continue
			}
			p := ep.Peers[j]
			v.Users = append(v.Users, InboundUser{
				Name: name, Password: p.PublicKey + "|" + p.PreSharedKey + "|" + strings.Join(p.AllowedIPs, ","),
			})
		}
		views = append(views, v)
	}
	if len(views) == 0 {
		return cfg
	}
	cfg.Inbounds = append(append([]Inbound{}, cfg.Inbounds...), views...)
	return cfg
}

// compareWGServer 比较同一个 WireGuard 入口的服务端参数。私钥只说换了,不出现内容。
func compareWGServer(o, n *Endpoint) []string {
	if o == nil || n == nil {
		return nil
	}
	var changes []string
	if o.PrivateKey != n.PrivateKey {
		changes = append(changes, "WireGuard 服务端密钥已更换(所有客户端需要重新导入配置或更新订阅)")
	}
	if o.MTU != n.MTU {
		changes = append(changes, fmt.Sprintf("WireGuard MTU %s → %s", wgMTULabel(o.MTU), wgMTULabel(n.MTU)))
	}
	if o.Workers != n.Workers {
		changes = append(changes, fmt.Sprintf("WireGuard 加解密协程 %s → %s",
			wgWorkersLabel(o.Workers), wgWorkersLabel(n.Workers)))
	}
	if strings.Join(o.Address, ",") != strings.Join(n.Address, ",") {
		changes = append(changes, "WireGuard 隧道网段变了")
	}
	return changes
}

// compareWGClient 比较两个 WireGuard 出站。地址与端口由 compareChainAttrs 那一行说。
func compareWGClient(o, n *Endpoint) []string {
	if o == nil || n == nil || len(o.Peers) == 0 || len(n.Peers) == 0 {
		return nil
	}
	var changes []string
	a, b := o.Peers[0], n.Peers[0]
	if o.PrivateKey != n.PrivateKey || a.PreSharedKey != b.PreSharedKey {
		changes = append(changes, "中转链路凭据已更换")
	}
	if a.PublicKey != b.PublicKey {
		changes = append(changes, "中转落地的 WireGuard 公钥已更换")
	}
	if o.MTU != n.MTU || o.Workers != n.Workers || strings.Join(o.Address, ",") != strings.Join(n.Address, ",") ||
		strings.Join(a.AllowedIPs, ",") != strings.Join(b.AllowedIPs, ",") || a.Keepalive != b.Keepalive ||
		fmt.Sprint(a.Reserved) != fmt.Sprint(b.Reserved) {
		changes = append(changes, "中转落地的 WireGuard 参数(MTU / 隧道地址 / 保活 / 协程数)已更换")
	}
	return changes
}

func wgMTULabel(v int) string {
	if v == 0 {
		return fmt.Sprintf("默认 %d", DefaultWGMTU)
	}
	return strconv.Itoa(v)
}

func wgWorkersLabel(v int) string {
	if v == 0 {
		return "按 CPU 数"
	}
	return strconv.Itoa(v)
}

func memoryLimitOf(cfg Config) string {
	if cfg.Experimental.Debug == nil {
		return ""
	}
	return cfg.Experimental.Debug.MemoryLimit
}
