package subscription

import (
	"fmt"
	"net/url"

	"github.com/litebox/litebox/internal/singbox"
)

// AnyTLS 的订阅条目(v24)。三种 TLS 模式在三种格式里的样子各不相同,而且**不降级**:
//
//	| 模式        | 分享链接                       | sing-box 出站              | Clash / mihomo                 |
//	|-------------|--------------------------------|----------------------------|--------------------------------|
//	| 正式证书    | anytls://uuid@host:port/?sni=  | server_name,按 CA 校验     | sni,按 CA 校验                 |
//	| 自签证书    | 无(没有通用的固定证书写法)   | 固定证书公钥(1.13+ 客户端)| fingerprint 固定整张证书       |
//	| REALITY     | 无(没有验证过的写法)         | utls + reality             | 无(mihomo 的 anytls 没有 reality-opts)|
//
// 任何一格都不写 insecure / skip-cert-verify:「跳过校验」与「固定一张证书」是两件事,前者谁都能冒充。
// 写不出来的格式让这一条退出那种格式,不造一个看起来能用、实际不安全或连不上的东西。
func anytlsEntry(password string, node Node) (Entry, error) {
	mode := node.TLSMode
	if mode == "" {
		mode = singbox.TLSModeReality
	}
	var pin, fingerprint string
	if mode == singbox.TLSModeSelfSigned {
		var err error
		if pin, err = singbox.CertPublicKeySHA256(node.TLSCertPEM); err != nil {
			return Entry{}, fmt.Errorf("节点 %s:自签证书解析不出来:%w", node.DisplayName, err)
		}
		if fingerprint, err = singbox.CertFingerprintSHA256(node.TLSCertPEM); err != nil {
			return Entry{}, fmt.Errorf("节点 %s:%w", node.DisplayName, err)
		}
	}
	e := Entry{
		DisplayName: node.DisplayName,
		Outbound:    func(o OutboundOptions) any { return anytlsOutbound(o, password, node, mode, pin) },
	}
	if mode == singbox.TLSModeCert {
		e.URI = AnyTLSURI(password, node)
	}
	// 判在赋值处,不靠函数返回 nil(见 Snell 那一支的注释:返回 typed nil 的函数会照常进名单、渲染成 null)。
	if mode != singbox.TLSModeReality {
		e.Proxy = func(name string) any { return anytlsProxy(name, password, node, fingerprint) }
	}
	return e, nil
}

// AnyTLSURI 是正式证书模式的分享链接(anytls-go 的格式):anytls://password@host:port/?sni=...#name。
// 只给正式证书:客户端按 CA 校验、SNI 是证书上的域名,链接里不需要任何私有参数。
func AnyTLSURI(password string, node Node) string {
	query := url.Values{}
	if node.TLSServerName != "" {
		query.Set("sni", node.TLSServerName)
	}
	return fmt.Sprintf("anytls://%s@%s:%d/?%s#%s",
		url.PathEscape(password), hostForURI(node.Host), node.Port, query.Encode(), url.PathEscape(node.DisplayName))
}

type anytlsClientOutbound struct {
	Type        string          `json:"type"`
	Tag         string          `json:"tag"`
	Server      string          `json:"server"`
	ServerPort  int             `json:"server_port"`
	Password    string          `json:"password"`
	TLS         anytlsClientTLS `json:"tls"`
	Detour      string          `json:"detour,omitempty"`
	TCPFastOpen bool            `json:"tcp_fast_open,omitempty"`
}

type anytlsClientTLS struct {
	Enabled    bool           `json:"enabled"`
	ServerName string         `json:"server_name,omitempty"`
	UTLS       clientUTLS     `json:"utls"`
	Reality    *clientReality `json:"reality,omitempty"`
	// CertificatePublicKeySHA256 是自签证书模式下固定的证书公钥(sing-box 1.13 起才认这个字段)。
	CertificatePublicKeySHA256 []string `json:"certificate_public_key_sha256,omitempty"`
}

func anytlsOutbound(o OutboundOptions, password string, node Node, mode singbox.TLSMode, pin string) anytlsClientOutbound {
	out := anytlsClientOutbound{
		Type: "anytls", Tag: o.Tag, Server: node.Host, ServerPort: node.Port, Password: password,
		Detour: o.Detour, TCPFastOpen: node.TCPFastOpen,
		TLS: anytlsClientTLS{Enabled: true, UTLS: clientUTLS{Enabled: true, Fingerprint: "chrome"}},
	}
	switch mode {
	case singbox.TLSModeReality:
		out.TLS.ServerName = node.RealityDest
		out.TLS.Reality = &clientReality{Enabled: true, PublicKey: node.RealityPublicKey, ShortID: node.RealityShortID}
	case singbox.TLSModeSelfSigned:
		out.TLS.ServerName = node.TLSServerName
		out.TLS.CertificatePublicKeySHA256 = []string{pin}
	default:
		out.TLS.ServerName = node.TLSServerName
	}
	return out
}

// clashAnyTLSProxy 是 mihomo 的 anytls proxy。fingerprint 是整张证书 DER 的 sha256(十六进制),
// 不是公钥指纹 —— 两者是同一张证书的两种摘要,各家客户端各认一种。
type clashAnyTLSProxy struct {
	Name        string `yaml:"name"`
	Type        string `yaml:"type"`
	Server      string `yaml:"server"`
	Port        int    `yaml:"port"`
	Password    string `yaml:"password"`
	UDP         bool   `yaml:"udp"`
	SNI         string `yaml:"sni,omitempty"`
	ClientFP    string `yaml:"client-fingerprint"`
	Fingerprint string `yaml:"fingerprint,omitempty"`
	TFO         bool   `yaml:"tfo,omitempty"`
}

func anytlsProxy(name, password string, node Node, fingerprint string) *clashAnyTLSProxy {
	return &clashAnyTLSProxy{
		Name: name, Type: "anytls", Server: node.Host, Port: node.Port, Password: password, UDP: true,
		SNI: node.TLSServerName, ClientFP: "chrome", Fingerprint: fingerprint, TFO: node.TCPFastOpen,
	}
}
