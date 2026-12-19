package subscription

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/litebox/litebox/internal/crypto"
	"github.com/litebox/litebox/internal/singbox"
	"github.com/litebox/litebox/internal/user"
)

// WireGuard 的订阅条目(v25)。它在各种格式里的样子:
//
//	| 格式             | 写法                                                             |
//	|------------------|------------------------------------------------------------------|
//	| 标准 .conf       | 一条线路一份,门户里下载,WireGuard 官方客户端导入               |
//	| sing-box         | 顶层 endpoints 的一项(1.11 起 WireGuard 不再是出站)            |
//	| Clash / mihomo   | type: wireguard 的 proxy                                         |
//	| 分享链接         | 没有:wireguard:// 各家写法不一,造一个只会导进一条连不上的线路  |
//	| Surge 等 P1 格式 | 没有写法(LiteBox 的适配缺口),跳过并写原因                      |
//
// **一把密钥同一时间只能在一台设备上用**(singbox.WGSingleDeviceNote),所以内置的两份配置里它只进手动选择的分组,
// 不进自动测速:测速会让每台设备都定期拿同一把密钥去握手,把正在用的那一台顶掉。
func wireguardEntry(cred Credentials, node Node) (Entry, error) {
	u := singbox.User{Code: cred.UserCode, UUID: cred.UUID}
	if node.Egress != nil {
		u.WGSlot = node.Egress.WGSlot
	}
	peer, err := singbox.WGPeerFor(u, node.WGInboundID, node.WGPSK)
	if err != nil {
		return Entry{}, fmt.Errorf("节点 %s:%w", node.DisplayName, err)
	}
	dns := node.WGDNS
	if dns == "" {
		dns = singbox.DefaultWGDNS
	}
	c := singbox.WGClient{
		PrivateKey: peer.PrivateKey, PeerPublicKey: node.WGPublicKey, PSK: peer.PSK,
		Addresses: []string{peer.V4.String() + "/32"}, AllowedIPs: []string{"0.0.0.0/0"},
		MTU: singbox.EffectiveWGMTU(node.WGMTU), Keepalive: singbox.WGClientKeepalive,
	}
	if node.WGIPv6 {
		c.Addresses = append(c.Addresses, peer.V6.String()+"/128")
		c.AllowedIPs = append(c.AllowedIPs, "::/0")
	}
	conf, err := singbox.WGConfText(c, node.Host, node.Port, dns, sanitizeTag(node.DisplayName), singbox.WGSingleDeviceNote)
	if err != nil {
		return Entry{}, fmt.Errorf("节点 %s:%w", node.DisplayName, err)
	}
	return Entry{
		DisplayName: node.DisplayName,
		Endpoint:    func(o OutboundOptions) any { return wireguardEndpoint(o, c, node) },
		Proxy:       func(name string) any { return wireguardProxy(name, c, peer, node, dns) },
		WG:          &WGConf{Key: wgEntryKey(node), Text: conf},
	}, nil
}

// WGConf 是一条 WireGuard 线路的标准配置文件。
type WGConf struct {
	// Key 是这条线路的稳定标识,下载链接里用它。由入口、地址条目与出口的 id 组成,改名、排序都不变 ——
	// 用序号的话,前面多一条线路,用户存着的链接就指到别的线路上去了。
	Key  string
	Text string
}

// wgEntryKey:s<入口 id> 或 r<转发 id>,后接 a<地址条目 id> 与 e<出口 id>(没有的不写)。
func wgEntryKey(n Node) string {
	prefix := "s"
	if n.Order.Kind == OrderRelay || n.Order.Kind == OrderRealm {
		prefix = "r"
	}
	key := prefix + strconv.FormatInt(n.Order.ID, 10)
	if n.EndpointID != 0 {
		key += "a" + strconv.FormatInt(n.EndpointID, 10)
	}
	if n.Order.EgressID != 0 {
		key += "e" + strconv.FormatInt(n.Order.EgressID, 10)
	}
	return key
}

// WGConfFilename 是下载时的文件名。Android 与 Linux 把它(去掉 .conf)当成隧道名,只收 15 个以内的
// 字母、数字与几个符号 —— 用展示名的话,中文名的线路在手机上根本导不进去。
func WGConfFilename(key string) string {
	if name := "lb-" + key; len(name) <= 15 {
		return name + ".conf"
	}
	return key + ".conf"
}

// wgClientEndpoint 是 sing-box 客户端配置里的 WireGuard 端点。字段顺序即输出顺序。
type wgClientEndpoint struct {
	Type       string         `json:"type"`
	Tag        string         `json:"tag"`
	System     bool           `json:"system"`
	MTU        int            `json:"mtu"`
	Address    []string       `json:"address"`
	PrivateKey string         `json:"private_key"`
	Peers      []wgClientPeer `json:"peers"`
	Detour     string         `json:"detour,omitempty"`
}

type wgClientPeer struct {
	Address      string   `json:"address"`
	Port         int      `json:"port"`
	PublicKey    string   `json:"public_key"`
	PreSharedKey string   `json:"pre_shared_key,omitempty"`
	AllowedIPs   []string `json:"allowed_ips"`
}

// wireguardEndpoint 刻意不写 keepalive:客户端会把配置里的每条线路都加载起来,保活等于让用户的每台设备
// 一直抢着握手。没有流量时隧道静默,用到时第一个包自己会握手。
func wireguardEndpoint(o OutboundOptions, c singbox.WGClient, node Node) wgClientEndpoint {
	return wgClientEndpoint{
		Type: "wireguard", Tag: o.Tag, MTU: c.MTU, Address: c.Addresses, PrivateKey: c.PrivateKey,
		Peers: []wgClientPeer{{
			Address: node.Host, Port: node.Port, PublicKey: c.PeerPublicKey, PreSharedKey: c.PSK, AllowedIPs: c.AllowedIPs,
		}},
		Detour: o.Detour,
	}
}

// clashWireGuardProxy 是 mihomo 的 wireguard proxy。
type clashWireGuardProxy struct {
	Name         string   `yaml:"name"`
	Type         string   `yaml:"type"`
	Server       string   `yaml:"server"`
	Port         int      `yaml:"port"`
	IP           string   `yaml:"ip"`
	IPv6         string   `yaml:"ipv6,omitempty"`
	PrivateKey   string   `yaml:"private-key"`
	PublicKey    string   `yaml:"public-key"`
	PreSharedKey string   `yaml:"pre-shared-key,omitempty"`
	AllowedIPs   []string `yaml:"allowed-ips"`
	MTU          int      `yaml:"mtu"`
	UDP          bool     `yaml:"udp"`
	// WireGuard 只认 IP 目的地,域名要先解析。不写 remote-dns-resolve 的话 mihomo 拿本机的 DNS 去解析,
	// 解析结果随用户本地的网络走 —— 走了代理却连到一个被污染的地址。
	RemoteDNSResolve bool     `yaml:"remote-dns-resolve"`
	DNS              []string `yaml:"dns"`
}

func wireguardProxy(name string, c singbox.WGClient, peer singbox.WGPeer, node Node, dns string) *clashWireGuardProxy {
	p := &clashWireGuardProxy{
		Name: name, Type: "wireguard", Server: node.Host, Port: node.Port, IP: peer.V4.String(),
		PrivateKey: c.PrivateKey, PublicKey: c.PeerPublicKey, PreSharedKey: c.PSK, AllowedIPs: c.AllowedIPs,
		MTU: c.MTU, UDP: true, RemoteDNSResolve: true, DNS: strings.Split(dns, ", "),
	}
	if node.WGIPv6 {
		p.IPv6 = peer.V6.String()
	}
	return p
}

// ErrWGConfNotFound 表示这个用户的订阅里没有这条 WireGuard 线路(被撤权、停用、删掉,或链接抄错了)。
var ErrWGConfNotFound = errors.New("这条 WireGuard 线路不存在或已经不可用")

// WGConfLink 是一条线路的下载信息。
type WGConfLink struct {
	Name     string `json:"name"`
	Filename string `json:"filename"`
	URL      string `json:"url"`
}

// WGConfURL 拼下载地址。token 等同密码,与订阅地址同级。
func WGConfURL(baseURL, token, key string) string {
	return baseURL + "/sub/" + token + "/wireguard/" + key
}

// WGConfLinks 列出一个用户能用的全部 WireGuard 线路。不可服务或还没有订阅地址时为空。
func (s *Service) WGConfLinks(ctx context.Context, userID int64, baseURL string) ([]WGConfLink, error) {
	out := []WGConfLink{}
	u, err := s.users.Get(ctx, userID)
	if err != nil {
		return nil, err
	}
	if !u.Serviceable(time.Now().UTC()) || u.SubToken == "" {
		return out, nil
	}
	entries, err := s.buildEntries(ctx, u)
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		if e.WG != nil {
			out = append(out, WGConfLink{Name: e.DisplayName, Filename: WGConfFilename(e.WG.Key),
				URL: WGConfURL(baseURL, u.SubToken, e.WG.Key)})
		}
	}
	return out, nil
}

// BuildWGConf 按订阅 Token 与线路标识生成一份 .conf。权限与过滤走与订阅完全相同的那一条路(buildEntries)。
func (s *Service) BuildWGConf(ctx context.Context, token, key string) (Result, error) {
	u, err := s.users.GetBySubTokenHash(ctx, crypto.HashToken(token))
	if err != nil {
		if errors.Is(err, user.ErrNotFound) {
			return Result{}, ErrNotFound
		}
		return Result{}, err
	}
	if !u.Serviceable(time.Now().UTC()) {
		return Result{}, fmt.Errorf("%w:%s", ErrNotServiceable, statusReason(u))
	}
	entries, err := s.buildEntries(ctx, u)
	if err != nil {
		return Result{}, err
	}
	for _, e := range entries {
		if e.WG != nil && e.WG.Key == key {
			return Result{Body: []byte(e.WG.Text), ContentType: "text/plain; charset=utf-8",
				UserCode: u.UserCode, NodeCount: 1, Filename: WGConfFilename(key)}, nil
		}
	}
	return Result{}, ErrWGConfNotFound
}
