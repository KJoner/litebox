package singbox

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"strings"
)

// 协议能力表(v24 S2)。
//
// 「这种协议能不能开多出口、能不能当链式落地、用户凭据取自哪一份」原来散在各处的 if 里
// (`p == VLESS || p == SS`),加一种协议要把这些地方全部找一遍,而漏掉其中一处的表现各不相同:
// 前端不让开多出口、后端放行;或者渲染派生了凭据、订阅没派生 —— 用户拿到一条认证被拒的线路。
// 现在判据只在这张表里,后端各处与前端(经 available_protocols / 出口接口下发)都问它。
//
// **表只统一「判据」,不统一底层认证机制。** 每种协议的凭据仍按它自己的形状派生(UUID、SS PSK、Snell userkey),
// 渲染、拨测、订阅各自的序列化仍按协议分支 —— 那几处的差异是协议本身的差异,硬合成一份只会让每一处都要
// 再判断一次「这个字段对这种协议有没有意义」。

// CredentialKind 是一种协议的用户凭据取自用户的哪一份基础凭据。
//
// 同一种凭据可以被几种协议共用(VLESS 的 uuid、Trojan 的 password 都是用户的 UUID):重置那一份凭据时,
// 用它的全部协议的入口一起标脏(user.Service 按 CredentialKind 找机器)。
type CredentialKind string

const (
	// CredentialUUID 是用户的 UUID:VLESS 的 uuid、Trojan 的 password。
	CredentialUUID CredentialKind = "UUID"
	// CredentialSSKey 是用户的 Shadowsocks 密钥(32 字节标准 base64)。
	CredentialSSKey CredentialKind = "SS_KEY"
	// CredentialSnellKey 是用户的 Snell userkey(32 字节 base64url 无填充)。
	CredentialSnellKey CredentialKind = "SNELL_KEY"
)

// Of 取用户在这种凭据上的那一份;空串表示他还没有(存量用户等着 backfill)。
func (k CredentialKind) Of(u User) string {
	switch k {
	case CredentialUUID:
		return u.UUID
	case CredentialSSKey:
		return u.SSPassword
	case CredentialSnellKey:
		return u.SnellUserKey
	}
	return ""
}

// with 返回把这种凭据换成 v 之后的用户(别的字段不动)。
func (k CredentialKind) with(u User, v string) User {
	switch k {
	case CredentialUUID:
		u.UUID = v
	case CredentialSSKey:
		u.SSPassword = v
	case CredentialSnellKey:
		u.SnellUserKey = v
	}
	return u
}

// derive 按这种凭据自己的形状派生一份新的:HMAC-SHA256(key = 基础凭据, msg),再编码成与基础凭据同一种形状 ——
// 下游(渲染、校验、客户端)完全不必知道这一份是派生出来的。
func (k CredentialKind) derive(base string, msg []byte) (string, error) {
	switch k {
	case CredentialUUID:
		mac := hmac.New(sha256.New, []byte(strings.ToLower(base)))
		mac.Write(msg)
		b := mac.Sum(nil)[:16]
		// 按 RFC 4122 第 4 版的形状写版本与变体位:有的客户端会校验它。
		b[6] = (b[6] & 0x0f) | 0x40
		b[8] = (b[8] & 0x3f) | 0x80
		return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
	case CredentialSSKey:
		mac := hmac.New(sha256.New, []byte(base))
		mac.Write(msg)
		// 32 字节标准 base64:sing-box 按标准编码解析 PSK,长度与 SSKeyBytes 一致,按方法截取照常。
		return base64.StdEncoding.EncodeToString(mac.Sum(nil)), nil
	case CredentialSnellKey:
		mac := hmac.New(sha256.New, []byte(base))
		mac.Write(msg)
		// 与 GenerateSnellKey 同一种编码:32 字节 base64url 无填充(43 个字符),userkey 的 1–255 字节限制照样满足。
		return base64.RawURLEncoding.EncodeToString(mac.Sum(nil)), nil
	}
	return "", fmt.Errorf("未知的凭据种类 %q", k)
}

// Label 是给人看的凭据名。
func (k CredentialKind) Label() string {
	switch k {
	case CredentialUUID:
		return "UUID"
	case CredentialSSKey:
		return "Shadowsocks 密钥"
	case CredentialSnellKey:
		return "Snell 凭据"
	}
	return string(k)
}

// Capabilities 是一种入站协议在面板里能做的事。
type Capabilities struct {
	Label      string
	Credential CredentialKind
	// MultiEgress:逐用户凭据能被 sing-box 认成独立身份(metadata.User),于是按 auth_user 分流到不同出口可行。
	// 这是【协议】的能力;具体某个入口还要看它有没有逐用户凭据(共享 psk 的 Snell 没有),见 MultiEgressBlock。
	MultiEgress bool
	// ChainLandable:能当链式出口的落地 —— 要求发起方的 sing-box 能拼出连它的出站(buildChainOutbound)。
	ChainLandable bool
	// Reality:TLS 那一层固定是 REALITY(握手目标、密钥对、short_id、8192 字节实测)。
	Reality bool
	// MinVersion 非零时节点上的 sing-box 至少要这么新才认得这个入站。
	MinVersion Version
	// BuildTags 是节点上的 sing-box 必须带的构建标签(v25)。版本号答不了这件事:面板分发过两份同为
	// v1.14.10-litebox 的二进制,一份带 WireGuard、一份不带。
	BuildTags []string
	// UDPOnly:这种入站只听 UDP。监听检查要看 UDP 表,透明转发只能用搬得动 UDP 的引擎(realm)。
	UDPOnly bool
}

// inboundProtocols 是面板能在自建入口上跑的协议,顺序就是表单下拉里的顺序。
var inboundProtocols = []Protocol{
	ProtocolVLESSReality, ProtocolTrojan, ProtocolAnyTLS, ProtocolShadowsocks, ProtocolSnell, ProtocolWireGuard,
}

var protocolCaps = map[Protocol]Capabilities{
	ProtocolVLESSReality: {
		Label: "VLESS + REALITY", Credential: CredentialUUID, MultiEgress: true, ChainLandable: true, Reality: true,
	},
	ProtocolShadowsocks: {
		// 不写「2022」:同一个协议下现在还有传统 AEAD,具体是哪一种看加密方法。
		Label: "Shadowsocks", Credential: CredentialSSKey, MultiEgress: true, ChainLandable: true,
	},
	ProtocolSnell: {
		// 逐用户凭据的 Snell(v5 与 v6)能开多出口(v24 S4):sing-box 的 snell 入站按 users[].name 设 metadata.User,
		// TCP 与 UDP 两条路径都设,auth_user 认得出来 —— 本机真实二进制实测过不同 userkey 分到不同出口。
		// 共享 psk 的不能(没有逐用户身份),见 MultiEgressBlock。
		// 链式落地这一版不开:链路凭据里没有 Snell 那一份(chain_xxxxxx 只有 UUID 与 SS 密钥),
		// 拿 UUID 现编一个 userkey 等于给链路凭据加一种没人管的派生,需求里也没有。
		Label: "Snell", Credential: CredentialSnellKey, MultiEgress: true, ChainLandable: false,
		MinVersion: snellMinVersion,
	},
	ProtocolAnyTLS: {
		// v24 S5:sing-box 核心自带,入站按 users[].name 设 metadata.User(能开多出口);凭据复用 UUID(当 password)。
		// Reality 这一栏是 false:AnyTLS 用不用 REALITY 看入口的 TLS 模式(InboundParams.RealityTLS),
		// 协议这一层答不了。链式落地:发起方的出站由 ClientOutbound 按落地的 TLS 模式拼(REALITY 或固定证书公钥)。
		// MinVersion 1.13:anytls 入站 1.12 就有,但证书模式下部署拨测与链式出站固定证书公钥用的
		// certificate_public_key_sha256 是 1.13 加的 —— 1.12 上那份配置 decode 就失败。
		Label: "AnyTLS", Credential: CredentialUUID, MultiEgress: true, ChainLandable: true,
		MinVersion: Version{Major: 1, Minor: 13},
	},
	ProtocolTrojan: {
		// TLS 那一层直接复用 VLESS 的 REALITY,用户凭据复用 UUID(当作 Trojan 的 password)。
		// v24 S3 起与 VLESS 对齐:能开多出口(出口凭据是派生的 UUID,trojan 入站按 users[].name 设 metadata.User),
		// 能当链式落地(发起方的出站由 ClientOutbound 拼成 trojan + REALITY)。
		Label: "Trojan + REALITY", Credential: CredentialUUID, MultiEgress: true, ChainLandable: true, Reality: true,
	},
	ProtocolWireGuard: {
		// v25:每个用户一个 peer,密钥由 UUID 派生。身份是隧道内的源地址而不是 metadata.User,
		// 多出口因此不靠 auth_user 而靠「每个出口一个 peer」,判据不同、结论相同:凭据不同就能分到不同出口。
		Label: "WireGuard", Credential: CredentialUUID, MultiEgress: true, ChainLandable: true,
		MinVersion: Version{Major: 1, Minor: 11}, BuildTags: WGBuildTags, UDPOnly: true,
	},
}

// Caps 返回这种协议的能力。认不出的协议(空串按 VLESS,与 ParseProtocol 一致)返回 VLESS 那一份 ——
// 存量入口的列在迁移里默认就是它。
func (p Protocol) Caps() Capabilities {
	if c, ok := protocolCaps[p]; ok {
		return c
	}
	return protocolCaps[ProtocolVLESSReality]
}

// InboundProtocols 按固定顺序返回自建入口能用的全部协议。
func InboundProtocols() []Protocol {
	out := make([]Protocol, len(inboundProtocols))
	copy(out, inboundProtocols)
	return out
}

// MultiEgressBlock 回答「这个入口能不能开多出口」,能的话返回空串,不能的话返回给人看的原因。
//
// 判据只有这一处:渲染期的校验、保存出口模式、接口下发给前端的 multi_supported / multi_reason 都问它。
// 协议能不能是一层;共享凭据的 Snell 没有逐用户身份,按凭据分不出该去哪个出口,是另一层。
func MultiEgressBlock(p Protocol, snellSharedPSK bool) string {
	if !p.Caps().MultiEgress {
		return p.Label() + " 入口不支持多出口(" + multiEgressProtocolsText() + ")"
	}
	if p == ProtocolSnell && snellSharedPSK {
		return "共享凭据的 Snell 入口没有逐用户身份,按凭据分不出出口:改成逐用户凭据之后才能开多出口"
	}
	return ""
}

// multiEgressProtocolsText 是「哪些协议能开多出口」的一句话,由能力表现算,不手写名单。
func multiEgressProtocolsText() string {
	var names []string
	for _, p := range inboundProtocols {
		if c := p.Caps(); c.MultiEgress {
			name := c.Label
			if p == ProtocolSnell {
				name = "逐用户凭据的 Snell"
			}
			names = append(names, name)
		}
	}
	return "能开多出口的是 " + strings.Join(names, "、")
}

// ProtocolsUsingCredential 返回用这种凭据的全部入站协议。重置一个用户的某份凭据时,用它的协议的入口所在的机器
// 都要重新下发 —— 名单由能力表现算,不在重置那一处手写(手写的话加一种用 UUID 的协议要记得回来改,
// 漏了的表现是重置 UUID 之后那种协议的入口上旧凭据一直有效)。
func ProtocolsUsingCredential(kind CredentialKind) []Protocol {
	var out []Protocol
	for _, p := range inboundProtocols {
		if p.Caps().Credential == kind {
			out = append(out, p)
		}
	}
	return out
}
