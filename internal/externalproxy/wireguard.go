package externalproxy

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"strings"

	"github.com/litebox/litebox/internal/singbox"
)

// 外部 WireGuard(v25):别人配好的一条 WireGuard 线路(VPN 服务商、朋友的服务器、另一台自己的机器)。
//
// 它与 SOCKS5 一样**只当出口用,不进任何订阅**:WireGuard 按密钥认设备,同一把密钥同一时间只能在一处用 ——
// 发给几个用户等于让他们互相顶掉,而且把上游账号交了出去。节点上的 sing-box 拿它当一个用户态端点(不建 TUN)。

// WireGuardParams 是一条外部 WireGuard 的参数。地址与端口(对端的 Endpoint)仍在 server / port 那两栏。
type WireGuardParams struct {
	PrivateKey    string `json:"private_key"`
	PeerPublicKey string `json:"peer_public_key"`
	PSK           string `json:"pre_shared_key,omitempty"`
	// Addresses 是本端的隧道地址(带前缀长度),由对方分配。
	Addresses []string `json:"addresses"`
	MTU       int      `json:"mtu,omitempty"`
	Keepalive int      `json:"keepalive,omitempty"`
	// Reserved 是报头里那 3 个保留字节(Cloudflare WARP 用它带客户端 id)。
	Reserved []int `json:"reserved,omitempty"`
}

func (w *WireGuardParams) validate() error {
	if w == nil {
		return errors.New("缺少 WireGuard 参数,请粘贴完整的 .conf 配置")
	}
	if err := singbox.ValidateWGKey(w.PrivateKey); err != nil {
		return fmt.Errorf("PrivateKey:%w", err)
	}
	if err := singbox.ValidateWGKey(w.PeerPublicKey); err != nil {
		return fmt.Errorf("PublicKey:%w", err)
	}
	if w.PSK != "" {
		if err := singbox.ValidateWGKey(w.PSK); err != nil {
			return fmt.Errorf("PresharedKey:%w", err)
		}
	}
	if len(w.Addresses) == 0 {
		return errors.New("缺少本端的隧道地址([Interface] 的 Address)")
	}
	if w.MTU != 0 && (w.MTU < 576 || w.MTU > 1500) {
		return fmt.Errorf("MTU %d 超出 576~1500", w.MTU)
	}
	if w.Keepalive < 0 || w.Keepalive > 65535 {
		return fmt.Errorf("PersistentKeepalive %d 超出 0~65535", w.Keepalive)
	}
	if n := len(w.Reserved); n != 0 && n != 3 {
		return errors.New("reserved 要正好 3 个字节")
	}
	for _, b := range w.Reserved {
		if b < 0 || b > 255 {
			return errors.New("reserved 的每个值要在 0~255 之间")
		}
	}
	return nil
}

// wgOutbound 把参数翻成节点上的出站(实际是一个没有监听端口的端点)。
func (w *WireGuardParams) outbound(tag, server string, port int) (singbox.Outbound, error) {
	if err := w.validate(); err != nil {
		return singbox.Outbound{}, err
	}
	return singbox.WGOutbound(singbox.WGClient{
		PrivateKey: w.PrivateKey, PeerPublicKey: w.PeerPublicKey, PSK: w.PSK, Addresses: w.Addresses,
		MTU: w.MTU, Keepalive: w.Keepalive, Reserved: w.Reserved,
	}, tag, server, port)
}

// identityUser 是身份键里「哪个账号」那一段:SOCKS5 是用户名,WireGuard 是【本端的公钥】——
// 同一个服务器上常常有好几份配置(一个账号一份),只按地址端口认会把它们当成同一条。
func (p Params) identityUser(protocol Protocol) string {
	if protocol == ProtocolWireGuard && p.WireGuard != nil {
		if pub, err := singbox.WGPublicKey(p.WireGuard.PrivateKey); err == nil {
			return pub
		}
		return ""
	}
	return p.Username
}

// ParseInput 解析管理员在「粘贴」栏里放的东西:一条分享链接,或一整份 WireGuard 的 .conf。
// 机场订阅的逐行解析不走它(ParseURI)—— 那里一行就是一条线路,不会出现 .conf。
func ParseInput(text string) (Parsed, error) {
	if IsWireGuardConf(text) {
		return ParseWireGuardConf(text)
	}
	return ParseURI(text)
}

// ConfText 把一条外部 WireGuard 写回标准 .conf,给「查看凭据」用。
func (w *WireGuardParams) ConfText(server string, port int) (string, error) {
	if err := w.validate(); err != nil {
		return "", err
	}
	text, err := singbox.WGConfText(singbox.WGClient{
		PrivateKey: w.PrivateKey, PeerPublicKey: w.PeerPublicKey, PSK: w.PSK, Addresses: w.Addresses,
		MTU: w.MTU, Keepalive: w.Keepalive,
	}, server, port, "")
	if err == nil && len(w.Reserved) == 3 {
		// [Peer] 是最后一段,直接接在后面。标准客户端不认这个键,但带它的线路本来就不是给标准客户端用的;
		// 丢掉它的话,照着这份重新登记出来的线路握不了手,而看起来一个字都没错。
		text += fmt.Sprintf("Reserved = %d, %d, %d\n", w.Reserved[0], w.Reserved[1], w.Reserved[2])
	}
	return text, err
}

// ErrCheckNotApplicable 表示连通性检查对这种协议没有意义。
var ErrCheckNotApplicable = errors.New("WireGuard 走 UDP,而且不回应没有认证的包,面板这边测不出通不通 —— " +
	"把它设成某个入口的出口之后,下发时的拨测会真正走一遍这条线路")

// IsWireGuardConf 粗判一段文本是不是 wg-quick 的 .conf(有 [Interface] 段)。
func IsWireGuardConf(text string) bool {
	return strings.Contains(strings.ToLower(text), "[interface]")
}

// amneziaKeys 是 AmneziaWG 的混淆参数:报文头被改过,标准 WireGuard 连不上。认出来要说清楚,
// 不能当成「不认识的键」跳过 —— 跳过之后登记成功、握手永远不完成。
var amneziaKeys = map[string]bool{"jc": true, "jmin": true, "jmax": true, "s1": true, "s2": true, "s3": true, "s4": true,
	"h1": true, "h2": true, "h3": true, "h4": true, "i1": true, "i2": true, "i3": true, "i4": true, "i5": true}

// ParseWireGuardConf 解析一份标准的 wg-quick 配置(客户端那一侧的)。
//
// 不认识的键忽略(PostUp、Table、SaveConfig 之类只与本机网卡有关);但认得出「连不上」的情形一律拒绝并写明原因。
func ParseWireGuardConf(text string) (Parsed, error) {
	out := Parsed{Protocol: ProtocolWireGuard}
	wg := &WireGuardParams{}
	section, peers := "", 0
	var endpoint, allowed string
	for i, raw := range strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n") {
		line := raw
		if at := strings.IndexAny(line, "#;"); at >= 0 {
			line = line[:at]
		}
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section = strings.ToLower(strings.TrimSpace(line[1 : len(line)-1]))
			if section == "peer" {
				peers++
			}
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			return out, fmt.Errorf("第 %d 行不是「键 = 值」的写法", i+1)
		}
		key, value = strings.ToLower(strings.TrimSpace(key)), strings.TrimSpace(value)
		if amneziaKeys[key] {
			return out, errors.New("这是一份 AmneziaWG 配置(带混淆参数),它的报文与标准 WireGuard 不兼容,sing-box 连不上它")
		}
		switch section + "." + key {
		case "interface.privatekey":
			wg.PrivateKey = value
		case "interface.address":
			wg.Addresses = append(wg.Addresses, splitList(value)...)
		case "interface.mtu":
			if wg.MTU, ok = atoiOK(value); !ok {
				return out, fmt.Errorf("第 %d 行的 MTU 不是数字", i+1)
			}
		case "interface.listenport":
			// 客户端配置里偶尔会带一个固定的源端口,连上游用不着。
		case "peer.publickey":
			wg.PeerPublicKey = value
		case "peer.presharedkey":
			wg.PSK = value
		case "peer.endpoint":
			endpoint = value
		case "peer.allowedips":
			allowed += "," + value
		case "peer.persistentkeepalive":
			if strings.EqualFold(value, "off") {
				break
			}
			if wg.Keepalive, ok = atoiOK(value); !ok {
				return out, fmt.Errorf("第 %d 行的 PersistentKeepalive 不是数字", i+1)
			}
		case "peer.reserved", "interface.reserved":
			for _, s := range splitList(strings.Trim(value, "[]")) {
				n, ok := atoiOK(s)
				if !ok {
					return out, fmt.Errorf("第 %d 行的 Reserved 要写成 3 个数字", i+1)
				}
				wg.Reserved = append(wg.Reserved, n)
			}
		}
	}
	switch {
	case peers == 0:
		return out, errors.New("没有 [Peer] 段,这不是一份客户端配置")
	case peers > 1:
		return out, errors.New("有多个 [Peer] 段:当出口用只能有一个对端,请只留要用的那一个")
	case endpoint == "":
		return out, errors.New("[Peer] 里没有 Endpoint,不知道要连哪里(这多半是服务端那一侧的配置)")
	}
	host, portText, err := net.SplitHostPort(endpoint)
	if err != nil {
		return out, fmt.Errorf("Endpoint %q 不是「地址:端口」的写法", endpoint)
	}
	port, ok := atoiOK(portText)
	if !ok || port < 1 || port > 65535 {
		return out, fmt.Errorf("Endpoint 的端口 %q 不对", portText)
	}
	if out.Server, err = NormalizeServer(host); err != nil {
		return out, err
	}
	out.Port = port
	if wg.Addresses, err = normalizeTunnelAddresses(wg.Addresses); err != nil {
		return out, err
	}
	if err := requireDefaultRoute(splitList(allowed)); err != nil {
		return out, err
	}
	out.Params = Params{WireGuard: wg}
	if err := out.Params.Validate(ProtocolWireGuard); err != nil {
		return out, err
	}
	out.Name = CleanName("WireGuard " + out.Server)
	return out, nil
}

// normalizeTunnelAddresses 给没写前缀长度的地址补上 /32 或 /128。
func normalizeTunnelAddresses(list []string) ([]string, error) {
	out := make([]string, 0, len(list))
	for _, a := range list {
		if p, err := netip.ParsePrefix(a); err == nil {
			out = append(out, p.String())
			continue
		}
		ip, err := netip.ParseAddr(a)
		if err != nil {
			return nil, fmt.Errorf("隧道地址 %q 不是合法的 IP", a)
		}
		out = append(out, netip.PrefixFrom(ip, ip.BitLen()).String())
	}
	return out, nil
}

// requireDefaultRoute 确认对端允许把任意 IPv4 目的地送进隧道。
//
// 只放行几个内网网段的配置(公司 VPN 常见)当不了出口:登记、下发、握手都会成功,而访问公网的连接被本端按
// AllowedIPs 丢掉 —— 看起来是「出口通了但上不了网」。没写 AllowedIPs 按放行全部处理(sing-box 的 JSON 里常省略)。
func requireDefaultRoute(allowed []string) error {
	if len(allowed) == 0 {
		return nil
	}
	half := map[string]bool{}
	for _, a := range allowed {
		p, err := netip.ParsePrefix(a)
		if err != nil {
			continue
		}
		switch p.Masked().String() {
		case "0.0.0.0/0":
			return nil
		case "0.0.0.0/1", "128.0.0.0/1":
			half[p.Masked().String()] = true
		}
	}
	if len(half) == 2 {
		return nil
	}
	return errors.New("AllowedIPs 没有包含 0.0.0.0/0:这条线路只通几个指定网段,当不了出口")
}

func splitList(s string) []string {
	var out []string
	for _, f := range strings.Split(s, ",") {
		if f = strings.TrimSpace(f); f != "" {
			out = append(out, f)
		}
	}
	return out
}

func atoiOK(s string) (int, bool) {
	n, err := strconv.Atoi(strings.TrimSpace(s))
	return n, err == nil && n >= 0
}

// ---------- sing-box JSON ----------

// sbWireGuard 是 sing-box 里 WireGuard 的两种写法合在一起:1.11 起的 endpoint(address / peers),
// 以及更早的 outbound(local_address / peer_public_key / server)。
type sbWireGuard struct {
	Server        string          `json:"server"`
	ServerPort    int             `json:"server_port"`
	Address       json.RawMessage `json:"address"`
	LocalAddress  json.RawMessage `json:"local_address"`
	PrivateKey    string          `json:"private_key"`
	PeerPublicKey string          `json:"peer_public_key"`
	PreSharedKey  string          `json:"pre_shared_key"`
	Reserved      json.RawMessage `json:"reserved"`
	MTU           int             `json:"mtu"`
	Peers         []struct {
		Address      string          `json:"address"`
		Port         int             `json:"port"`
		Server       string          `json:"server"`
		ServerPort   int             `json:"server_port"`
		PublicKey    string          `json:"public_key"`
		PreSharedKey string          `json:"pre_shared_key"`
		AllowedIPs   json.RawMessage `json:"allowed_ips"`
		Keepalive    int             `json:"persistent_keepalive_interval"`
		Reserved     json.RawMessage `json:"reserved"`
	} `json:"peers"`
}

// parseSBWireGuard 从一个 sing-box 的 endpoint / outbound 里取出地址、端口与参数。
func parseSBWireGuard(raw json.RawMessage) (server string, port int, params Params, err error) {
	var o sbWireGuard
	if err := json.Unmarshal(raw, &o); err != nil {
		return "", 0, Params{}, errors.New("这一项不是合法的 WireGuard 对象")
	}
	wg := &WireGuardParams{PrivateKey: o.PrivateKey, PeerPublicKey: o.PeerPublicKey, PSK: o.PreSharedKey, MTU: o.MTU}
	server, port = o.Server, o.ServerPort
	reserved := o.Reserved
	addresses := append(stringList(o.Address), stringList(o.LocalAddress)...)
	if len(o.Peers) > 1 {
		return "", 0, Params{}, errors.New("有多个 peer:当出口用只能有一个对端")
	}
	if len(o.Peers) == 1 {
		p := o.Peers[0]
		server, port = p.Address, p.Port
		if server == "" {
			server, port = p.Server, p.ServerPort
		}
		wg.PeerPublicKey, wg.PSK, wg.Keepalive = p.PublicKey, p.PreSharedKey, p.Keepalive
		if len(p.Reserved) > 0 {
			reserved = p.Reserved
		}
		if err := requireDefaultRoute(stringList(p.AllowedIPs)); err != nil {
			return "", 0, Params{}, err
		}
	}
	if server == "" {
		return "", 0, Params{}, errors.New("没有对端地址(这多半是服务端那一侧的端点)")
	}
	if wg.Reserved, err = parseReserved(reserved); err != nil {
		return "", 0, Params{}, err
	}
	if wg.Addresses, err = normalizeTunnelAddresses(addresses); err != nil {
		return "", 0, Params{}, err
	}
	return server, port, Params{WireGuard: wg}, nil
}

// stringList 收 sing-box 的 Listable:单个字符串或字符串数组。
func stringList(raw json.RawMessage) []string {
	var one string
	if json.Unmarshal(raw, &one) == nil && one != "" {
		return []string{one}
	}
	var many []string
	_ = json.Unmarshal(raw, &many)
	return many
}

// parseReserved 收两种写法:数字数组,或 base64 字符串(sing-box 把它当字节串时的写法)。
func parseReserved(raw json.RawMessage) ([]int, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	var nums []int
	if json.Unmarshal(raw, &nums) == nil {
		if len(nums) == 0 {
			return nil, nil
		}
		return nums, nil
	}
	var b []byte
	if err := json.Unmarshal(raw, &b); err != nil {
		return nil, errors.New("reserved 要写成 3 个数字")
	}
	for _, v := range b {
		nums = append(nums, int(v))
	}
	return nums, nil
}
