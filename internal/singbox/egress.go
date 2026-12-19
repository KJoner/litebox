package singbox

import (
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strconv"
	"strings"

	"github.com/litebox/litebox/internal/billing"
)

// 共享入站多出口(v23.5)。
//
// 一个入口可以同时关联多个出口:同一个监听端口、同一份 REALITY / 服务端 PSK,不同出口用不同的认证凭据区分,
// sing-box 按认证身份(route 规则里的 auth_user)把每个出口的用户分到各自的出站。没匹配上任何出口的连接
// 一律拒绝(最后一条 action: reject),**不回落到 direct** —— 回落的话一条配错的凭据会悄悄从入口机自己的
// IP 出去,而用户以为走的是他选的那个出口。

// EgressMode 是一个入口的出口模式。
type EgressMode string

const (
	// EgressFixed 是原来的行为:一个入口一个去向(直连或 chain_target_*)。
	EgressFixed EgressMode = "FIXED"
	// EgressMulti 是多出口:去向由 inbound_egresses 给出,每个出口一份凭据。
	EgressMulti EgressMode = "MULTI"
)

// ParseEgressMode 解析出口模式,空串按 FIXED(迁移里那一列的默认值)。
func ParseEgressMode(raw string) (EgressMode, error) {
	switch EgressMode(strings.ToUpper(strings.TrimSpace(raw))) {
	case "", EgressFixed:
		return EgressFixed, nil
	case EgressMulti:
		return EgressMulti, nil
	}
	return "", fmt.Errorf("未知的出口模式 %q(只有 FIXED 与 MULTI)", raw)
}

// MultiEgressSupported 表示这种协议的入口能不能开多出口(协议这一层;入口那一层见 MultiEgressBlock)。
// 判据在能力表里:sing-box 要能按逐用户凭据认出是谁(metadata.User),出口凭据才能从用户已有的那一份派生。
func (p Protocol) MultiEgressSupported() bool { return p.Caps().MultiEgress }

// EgressOutboundPrefix 是多出口出站 tag 的前缀。与链式的 chain-out- / mieru-out- 分开 ——
// AssertChainRouted 靠前缀分辨"这个出站该被哪一种规则指向"。
const EgressOutboundPrefix = "egress-"

// EgressParams 是多出口入口上一个出口的渲染参数。
type EgressParams struct {
	// ID 是 inbound_egresses.id,进用户名(计数器)与非共享出站的 tag。
	ID int64
	// Seed 是这个出口的凭据种子(inbound_egresses.cred_seed),派生客户端凭据用。
	// 出口改目标、外部代理换地址或认证都不动它,客户端手上的凭据因此不变。
	Seed string
	// Direct 为真时这个出口就是入口机自己出网(direct 出站)。
	Direct bool
	// Chain 是这个出口的出站参数(外部代理、或链到别的入口)。Direct 时为 nil。
	Chain *ChainOutbound
	// WGSlot 是这个出口在 WireGuard 入口上的隧道地址槽位(inbound_egresses.wg_slot,1~126)。别的协议不看它。
	WGSlot int
	// ShareKey 非空时同一台机器上引用同一个目标的出口共用一个出站(tag = egress-<ShareKey>)。
	// 外部代理按 id 共用(ext-<id>);链到自建入口的出口凭据属于这个入口自己,不共用。
	ShareKey string
}

// OutboundTag 是这个出口在配置里的出站 tag。只此一处:出站与规则里的 outbound 必须来自同一个实现。
func (e EgressParams) OutboundTag() string {
	switch {
	case e.Direct:
		return OutboundTag
	case e.ShareKey != "":
		return EgressOutboundPrefix + e.ShareKey
	default:
		return EgressOutboundPrefix + strconv.FormatInt(e.ID, 10)
	}
}

// ExternalEgressShareKey 是引用外部代理的出口共用出站的键。
func ExternalEgressShareKey(externalID int64) string {
	return "ext-" + strconv.FormatInt(externalID, 10)
}

// ErrEgressSeed 表示出口没有凭据种子(数据不完整)。
var ErrEgressSeed = errors.New("出口缺少凭据种子")

// egressCredentialLabel 是派生用的固定前缀。改它等于让全部多出口凭据同时失效。
const egressCredentialLabel = "litebox-egress-v1|"

// DeriveEgressUser 派生一个用户在某个(入口, 出口)上的客户端凭据。
//
// HMAC-SHA256(key = 用户的基础凭据, 消息 = 固定前缀 | 出口种子 | 入口 id)。
//   - 基础凭据一换(重置 UUID / SS 密钥),这个人在全部出口上的凭据一起换 —— 原有的「重置凭据」
//     标脏路径照样覆盖多出口入口(协议没变);
//   - 不同出口、不同入口、不同用户的凭据互不相同,手上的一份推不出另一份,也推不出基础凭据;
//   - 出口改目标、外部代理换地址或认证都不在输入里,客户端凭据保持不变。
//
// 只派生这个协议要用的那一份;用户还没有那一份基础凭据(存量用户等着 backfill)时返回错误,调用方跳过他。
func DeriveEgressUser(u User, protocol Protocol, inboundID int64, seed string) (User, error) {
	if strings.TrimSpace(seed) == "" {
		return User{}, ErrEgressSeed
	}
	if !protocol.Caps().MultiEgress {
		return User{}, fmt.Errorf("%s 入口不支持多出口", protocol.Label())
	}
	kind := protocol.Caps().Credential
	base := kind.Of(u)
	if base == "" {
		return User{}, fmt.Errorf("用户 %s 还没有%s", u.Code, kind.Label())
	}
	msg := []byte(egressCredentialLabel + seed + "|" + strconv.FormatInt(inboundID, 10))
	v, err := kind.derive(base, msg)
	if err != nil {
		return User{}, err
	}
	// 只带这个协议要用的那一份:派生出来的用户不该碰巧带着基础的另外几份凭据,那会让下游误用。
	return kind.with(User{Code: u.Code}, v), nil
}

// userEntry 是一个入站上实际渲染的一行用户:凭据、名字,多出口时还有它去哪个出口。
type userEntry struct {
	User   User
	Name   string
	Egress int64
}

// planUsers 给出一个入站上要渲染的全部用户行。
//
// 固定出口:与原来一字不差(名字由 userName 给)。
// 多出口:每个出口 × 每个真实用户各一行(凭据由 DeriveEgressUser 派生);链路凭据(Link)
// 只在它选定的那个出口上出现一行,凭据同样派生 —— 发起方在渲染自己的出站时用同一个函数算出同一份
// (ChainEgressCredential)。派生而不是原样:同一个发起方可以经两个出口链到这同一个入口(前置机的多出口
// 分别指向落地的 HKT 与 Hinet 出口),原样的话两行凭据相同,sing-box 分不出该去哪个出口。
// 同一个链路代码因此可以出现在多行,各带一个 EgressID。
// 名字一律「代码@入口#出口」,不计流量时加只用于路由的前缀(不进计数器,但 auth_user 要靠它分流)。
//
// WireGuard 入口多带一个拨测 peer(WGProbeUser):它与真实用户走同一条派生与分流的路,只是名字不计数。
func planUsers(p InboundParams) ([]userEntry, error) {
	users := make([]User, len(p.Users))
	copy(users, p.Users)
	if p.Protocol == ProtocolWireGuard {
		probe, err := WGProbeUser(p.WGPrivateKey)
		if err != nil {
			return nil, fmt.Errorf("入站 %s 的服务端私钥:%w", p.Tag, err)
		}
		users = append(users, probe)
	}
	sort.Slice(users, func(i, j int) bool { return users[i].Code < users[j].Code })
	if !p.MultiEgress {
		out := make([]userEntry, 0, len(users))
		seen := make(map[string]bool, len(users))
		for _, u := range users {
			// 链路凭据在固定出口的入口上只要一行:发起方经两条路(直连与经转发)都认证到这里时,
			// 调用方会给出两份同代码的链路用户,它们是同一份凭据。
			if u.Link && seen[u.Code] {
				continue
			}
			seen[u.Code] = true
			out = append(out, userEntry{User: u, Name: p.userName(u)})
		}
		return out, nil
	}
	egresses := normalizeEgresses(p.Egresses)
	out := make([]userEntry, 0, len(users)*len(egresses))
	for _, e := range egresses {
		for _, u := range users {
			if u.Link && u.EgressID != e.ID {
				continue
			}
			d, err := DeriveEgressUser(u, p.Protocol, p.ID, e.Seed)
			if err != nil {
				if errors.Is(err, ErrEgressSeed) {
					return nil, fmt.Errorf("入站 %s 的出口 %d:%w", p.Tag, e.ID, err)
				}
				// 用户缺这一份基础凭据时跳过他,与固定出口入口上"凭据不全的用户整条跳过"同理。
				continue
			}
			d.WGSlot = e.WGSlot
			out = append(out, userEntry{User: d, Name: p.egressName(u.Code, e.ID), Egress: e.ID})
		}
	}
	return out, nil
}

// egressName 是多出口入口上的用户名。
func (p InboundParams) egressName(code string, egressID int64) string {
	name := billing.EgressCounterName(code, p.ID, egressID)
	if p.Unmetered || code == WGProbeCode {
		return billing.RouteOnlyPrefix + name
	}
	return name
}

// normalizeEgresses 按 ID 升序拷贝一份 —— 渲染必须是确定性的,顺序不能交给调用方。
func normalizeEgresses(in []EgressParams) []EgressParams {
	out := make([]EgressParams, len(in))
	copy(out, in)
	sort.SliceStable(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// IsRouteOnlyName 表示这个用户名只用于路由、不计数。
func IsRouteOnlyName(name string) bool { return strings.HasPrefix(name, billing.RouteOnlyPrefix) }

// MultiEgressOf 判断一个已渲染的入站是不是多出口的。判据是"有带出口后缀的用户名" —— 配置里没有别的痕迹,
// 而那正是路由断言要知道的:这种入站上的每一个名字都必须被某条 auth_user 规则认领,否则会落到 final(direct)。
func MultiEgressOf(in Inbound) bool {
	for _, u := range in.Users {
		if _, _, eg, ok := billing.SplitEgressCounter(u.Name); ok && eg > 0 {
			return true
		}
	}
	return false
}

func validateEgresses(in InboundParams) error {
	if !in.MultiEgress {
		if len(in.Egresses) > 0 {
			return errors.New("固定出口的入站不该带多出口列表")
		}
		return nil
	}
	if reason := MultiEgressBlock(in.Protocol, in.SnellSharedPSK); reason != "" {
		return errors.New(reason)
	}
	if in.ID <= 0 {
		return errors.New("多出口入站没有入站 id —— 用户名里要带它,同步靠它找回倍率")
	}
	if in.Chain != nil {
		return errors.New("多出口入站不能同时有固定的链式出口")
	}
	seen := make(map[int64]bool, len(in.Egresses))
	for _, e := range in.Egresses {
		if e.ID <= 0 {
			return errors.New("出口没有 id")
		}
		if seen[e.ID] {
			return fmt.Errorf("出口 %d 出现多次", e.ID)
		}
		seen[e.ID] = true
		if strings.TrimSpace(e.Seed) == "" {
			return fmt.Errorf("出口 %d:%w", e.ID, ErrEgressSeed)
		}
		if e.Direct == (e.Chain != nil) {
			return fmt.Errorf("出口 %d 要么直连、要么有出站参数,二者只能有一个", e.ID)
		}
	}
	return nil
}

// buildEgressRoutes 给一个多出口入站生成路由规则与它要用的出站。
//
// 每个有人能用的出口一条 {inbound, auth_user, outbound},最后一条 {inbound, action: reject}。
// 一个用户都没有的出口不写规则、也不生成出站 —— 没有规则指向的出站会被 AssertChainRouted 判成孤儿。
// 共用的出站(同一个外部代理)按 tag 去重,两份参数不一致时报错而不是挑一份:那说明上游给了两种说法。
func buildEgressRoutes(in InboundParams, plan []userEntry, built map[string]Outbound) ([]RouteRule, []Outbound, error) {
	names := make(map[int64][]string)
	for _, u := range plan {
		names[u.Egress] = append(names[u.Egress], u.Name)
	}
	extra, err := buildEgressOutbounds(in, names, built)
	if err != nil {
		return nil, nil, err
	}
	var rules []RouteRule
	for _, e := range normalizeEgresses(in.Egresses) {
		list := names[e.ID]
		if len(list) == 0 {
			continue
		}
		sort.Strings(list)
		rules = append(rules, RouteRule{Inbound: []string{in.Tag}, AuthUser: list, Outbound: e.OutboundTag()})
	}
	// 兜底:没匹配上任何出口的连接一律拒绝。绝不能省 —— 省了它,没被认领的连接会落到 final(direct),
	// 从入口机自己的 IP 出去,而用户以为走的是他选的那个出口。
	rules = append(rules, RouteRule{Inbound: []string{in.Tag}, Action: RouteActionReject})
	return rules, extra, nil
}

// buildEgressOutbounds 生成一个多出口入站要用的出站(只含有人能用的出口),按 tag 与 built 去重。
func buildEgressOutbounds(in InboundParams, names map[int64][]string, built map[string]Outbound) ([]Outbound, error) {
	var extra []Outbound
	for _, e := range normalizeEgresses(in.Egresses) {
		if len(names[e.ID]) == 0 {
			continue
		}
		tag := e.OutboundTag()
		if !e.Direct {
			out, err := buildChainOutbound(*e.Chain, tag)
			if err != nil {
				return nil, fmt.Errorf("入站 %s 的出口 %d:%w", in.Tag, e.ID, err)
			}
			if prev, ok := built[tag]; ok {
				if !reflect.DeepEqual(prev, out) {
					return nil, fmt.Errorf("入站 %s 的出口 %d:共用出站 %s 的两份参数不一致", in.Tag, e.ID, tag)
				}
			} else {
				built[tag] = out
				extra = append(extra, out)
			}
		}
	}
	return extra, nil
}

// ChainEgressCredential 是发起方链到一个多出口入口的某个出口时要出示的凭据。
// 与落地那一侧 planUsers 里的派生是同一个函数 —— 两边各算一遍才对得上。
func ChainEgressCredential(chain User, landing Protocol, landingInboundID int64, seed string) (User, error) {
	return DeriveEgressUser(chain, landing, landingInboundID, seed)
}
