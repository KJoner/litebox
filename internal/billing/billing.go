// Package billing 是用户计费流量的公式(VNext TRAFFIC02),全站只有这一处实现。
//
// 计费流量 = 已封存段 + 倍率 × f(本段上行, 本段下行),f 是上行 / 下行 / 双向合计 / 双向取大之一。
// 三条规矩:
//   - 先按同一计费对象、同一周期、同一规则段把 U / D 各自合计,再套 f,最后乘倍率 ——
//     取大不能对每次采样、每天或每一跳各取一次再相加(那会系统性地多算);
//   - 立即改规则时把旧段按旧规则算好封存(Sealed),新段从切换那一刻的 U / D 起算(BaseUp / BaseDown),
//     不把分段结果伪称为全周期同一规则;原始方向字节一个不动;
//   - 默认规则(双向合计 × 100%)对任何数据都等于 U + D —— 存量用户升级后额度判定逐字节不变。
//
// 用户额度(quota_bytes)判定、门户剩余量、预警百分比、traffic 包的自动迁移全部调 Billed,
// 谁都不再自己写 used_uplink + used_downlink —— 两处各算一遍,表现是面板说没超额、节点上却把人停了。
package billing

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
)

// Mode 是方向函数。
type Mode string

const (
	ModeSum  Mode = "SUM"  // 上行 + 下行(默认,也是 VNext 之前唯一的口径)
	ModeUp   Mode = "UP"   // 只算上行(用户 → 节点)
	ModeDown Mode = "DOWN" // 只算下行(节点 → 用户)
	ModeMax  Mode = "MAX"  // 本段上行合计与下行合计取大
)

// MultiplierMin / Max 是倍率的范围(百分比)。上限 100 倍:再大就该改额度,而且乘法要防溢出。
const (
	MultiplierMin = 1
	MultiplierMax = 10000
	// DefaultMultiplier = 100 即 ×1。
	DefaultMultiplier = 100
)

// ErrBadRule 表示规则取值不合法。
var ErrBadRule = errors.New("计费规则不合法")

// Rule 是一条计费规则。
type Rule struct {
	Mode          Mode `json:"mode"`
	MultiplierPct int  `json:"multiplier_pct"`
}

// Default 是升级前的口径。
func Default() Rule { return Rule{Mode: ModeSum, MultiplierPct: DefaultMultiplier} }

// Validate 检查取值。
func (r Rule) Validate() error {
	switch r.Mode {
	case ModeSum, ModeUp, ModeDown, ModeMax:
	default:
		return fmt.Errorf("%w:方向只能是 SUM / UP / DOWN / MAX,收到 %q", ErrBadRule, r.Mode)
	}
	if r.MultiplierPct < MultiplierMin || r.MultiplierPct > MultiplierMax {
		return fmt.Errorf("%w:倍率要在 %d%% ~ %d%% 之间", ErrBadRule, MultiplierMin, MultiplierMax)
	}
	return nil
}

// Label 是给人看的说法,例如「双向合计 ×1」「取大 ×1.5」。
func (r Rule) Label() string {
	name := map[Mode]string{ModeSum: "双向合计", ModeUp: "只算上行", ModeDown: "只算下行", ModeMax: "双向取大"}[r.Mode]
	if name == "" {
		name = string(r.Mode)
	}
	return fmt.Sprintf("%s ×%s", name, multiplierText(r.MultiplierPct))
}

func multiplierText(pct int) string {
	if pct%100 == 0 {
		return fmt.Sprintf("%d", pct/100)
	}
	if pct%10 == 0 {
		return fmt.Sprintf("%d.%d", pct/100, (pct%100)/10)
	}
	return fmt.Sprintf("%d.%02d", pct/100, pct%100)
}

// Segment 是一个用户在本周期里的计费状态。
type Segment struct {
	Rule     Rule
	Sealed   int64 // 之前各段按各自规则算好的计费字节
	BaseUp   int64 // 本段起点时的上行累计
	BaseDown int64 // 本段起点时的下行累计
}

// Billed 返回本周期的计费字节。up / down 是本周期按入口倍率折算之后的上下行合计
// (used_* + billing_rate_adjust_*,见 Metered);没有任何非 1× 入口时就是原始累计。
// 本段的差值为负(数据被人工改小过)时按 0 算,不让计费字节倒退成负数。
func Billed(s Segment, up, down int64) int64 {
	u, d := up-s.BaseUp, down-s.BaseDown
	if u < 0 {
		u = 0
	}
	if d < 0 {
		d = 0
	}
	var raw int64
	switch s.Rule.Mode {
	case ModeUp:
		raw = u
	case ModeDown:
		raw = d
	case ModeMax:
		raw = max(u, d)
	default:
		raw = satAdd(u, d)
	}
	return satAdd(s.Sealed, scale(raw, s.Rule.MultiplierPct))
}

func scale(v int64, pct int) int64 {
	if pct <= 0 {
		pct = DefaultMultiplier
	}
	if pct == DefaultMultiplier {
		return v
	}
	if v > math.MaxInt64/int64(pct) {
		return math.MaxInt64
	}
	return v * int64(pct) / 100
}

func satAdd(a, b int64) int64 {
	if a > math.MaxInt64-b {
		return math.MaxInt64
	}
	return a + b
}

// Switch 在本周期中途立即换规则:旧段按旧规则算好封存,新段从此刻的 U / D 起算。
func Switch(cur Segment, next Rule, up, down int64) Segment {
	return Segment{Rule: next, Sealed: Billed(cur, up, down), BaseUp: up, BaseDown: down}
}

// ResetSQL 是周期重置时要一起做的那几列(UPDATE proxy_users SET ... 的片段):封存段与起点清零,
// 有待生效的「下一周期」规则就在这一刻套用并把规则版本加一。周期重置只有两条路(traffic 的自动重置、
// 用户的手工重置),两处都拼这一段 —— 各写一遍的话,迟早一处忘了套用待生效规则,
// 而那个用户的新周期会悄悄按旧规则计费。
const ResetSQL = `billing_sealed_bytes = 0, billing_base_uplink = 0, billing_base_downlink = 0,
	billing_rate_adjust_up = 0, billing_rate_adjust_down = 0,
	billing_mode = CASE WHEN billing_next_mode <> '' THEN billing_next_mode ELSE billing_mode END,
	billing_multiplier_pct = CASE WHEN billing_next_mode <> '' THEN billing_next_multiplier_pct ELSE billing_multiplier_pct END,
	billing_rule_version = CASE WHEN billing_next_mode <> '' THEN billing_rule_version + 1 ELSE billing_rule_version END,
	billing_next_mode = '', billing_next_multiplier_pct = 0`

// ---------- 入口流量倍率 ----------
//
// 一个入口上的用户流量按 N 倍计入用户额度(0.1×、1×、2×、10× ……)。它只改「计多少」,不改「用了多少」:
// 账本、used_uplink / used_downlink、节点周期用量都是原始字节。折算的差额 Σ(倍率 − 1) × 原始字节
// 累计在 proxy_users.billing_rate_adjust_up / _down,Metered 把两者加起来交给 Billed ——
// 先按入口折算、再按用户的方向函数与用户倍率算,两层倍率相乘。

// RateMin / RateMax 是入口倍率的范围(百分比)。0 = 计流量但不扣额度;上限与用户倍率相同,100 倍。
const (
	RateMin     = 0
	RateMax     = MultiplierMax
	DefaultRate = 100
)

// ErrBadRate 表示入口倍率不合法。
var ErrBadRate = errors.New("入口流量倍率不合法")

// ValidateRate 检查入口倍率。
func ValidateRate(pct int) error {
	if pct < RateMin || pct > RateMax {
		return fmt.Errorf("%w:要在 0× ~ %s× 之间(最小单位 0.01×)", ErrBadRate, multiplierText(RateMax))
	}
	return nil
}

// RateLabel 是「×2」「×0.1」这样的说法。
func RateLabel(pct int) string { return "×" + multiplierText(pct) }

// RateAdjust 是一段原始字节在这个倍率下比 1× 多(或少)计的字节数:delta × (pct − 100) ÷ 100。
// 1× 时为 0;向零取整 —— 一次同步的增量至多差 1 字节。
func RateAdjust(delta int64, pct int) int64 {
	if pct == DefaultRate || delta <= 0 {
		return 0
	}
	extra := int64(pct - DefaultRate)
	if extra > 0 && delta > math.MaxInt64/extra {
		return math.MaxInt64 / 100
	}
	return delta * extra / 100
}

// Metered 是按入口倍率折算之后的累计:原始 + 差额,不小于 0(差额只会让它变小到 0,不会是负数)。
func Metered(raw, adjust int64) int64 {
	if raw < 0 {
		raw = 0
	}
	if adjust >= 0 {
		return satAdd(raw, adjust)
	}
	if v := raw + adjust; v > 0 { // raw ≥ 0、adjust < 0,不会溢出
		return v
	}
	return 0
}

// RateSeparated 表示一个倍率需要单独计数:只有 1× 的入口与机器上别的入口合用同一份用户计数器。
func RateSeparated(pct int) bool { return pct != DefaultRate }

// EntryCounterSep 分开用户代码与入口 id。用户代码、链路代码里都不会有它。
const EntryCounterSep = "@"

// EntryCounterName 是倍率不是 1× 的 sing-box 入站上渲染进 users[].name 的值:「用户代码@入口 id」。
// 计数器因此按入口分开(user>>>user_000001@12>>>traffic>>>uplink),同步时由 SplitEntryCounter 拆回去。
func EntryCounterName(code string, inboundID int64) string {
	return code + EntryCounterSep + strconv.FormatInt(inboundID, 10)
}

// EgressCounterSep 分开入口 id 与出口 id(多出口入口,v23.5)。用户代码、链路代码里都不会有它。
const EgressCounterSep = "#"

// RouteOnlyPrefix 开头的用户名只用于路由、不建计数器:不计流量的多出口入口仍然要靠名字分流
// (auth_user),但它们不进 stats.users,于是没有计数器 —— 名字本身带着「不计流量」这件事。
const RouteOnlyPrefix = "~"

// EgressCounterName 是多出口入口上渲染进 users[].name 的值:「用户代码@入口 id#出口 id」。
// 每个(入口, 出口)各有一份计数器,同步时拆回用户代码并按入口的倍率折算 —— 流量聚合回这个用户,
// 本期不按出口计费。
func EgressCounterName(code string, inboundID, egressID int64) string {
	return EntryCounterName(code, inboundID) + EgressCounterSep + strconv.FormatInt(egressID, 10)
}

// SplitEntryCounter 拆开计数器里的用户名:没有入口后缀时 inboundID 为 0、ok 为真;
// 后缀不是正整数时 ok 为假(不认识的形状,调用方按原样处理并记日志,不猜)。
// 多出口的「@入口#出口」形状同样认得,出口 id 由 SplitEgressCounter 给出。
func SplitEntryCounter(name string) (code string, inboundID int64, ok bool) {
	code, inboundID, _, ok = SplitEgressCounter(name)
	return code, inboundID, ok
}

// SplitEgressCounter 与 SplitEntryCounter 相同,另外给出出口 id(没有出口后缀时为 0)。
// 只用于路由的前缀(RouteOnlyPrefix)在这里去掉:它说的是「这个名字不计数」,不是用户代码的一部分。
func SplitEgressCounter(name string) (code string, inboundID, egressID int64, ok bool) {
	base := strings.TrimPrefix(name, RouteOnlyPrefix)
	i := strings.LastIndex(base, EntryCounterSep)
	if i < 0 {
		return base, 0, 0, true
	}
	suffix := base[i+1:]
	if j := strings.Index(suffix, EgressCounterSep); j >= 0 {
		eg, err := strconv.ParseInt(suffix[j+1:], 10, 64)
		if err != nil || eg <= 0 {
			return name, 0, 0, false
		}
		egressID, suffix = eg, suffix[:j]
	}
	id, err := strconv.ParseInt(suffix, 10, 64)
	if err != nil || id <= 0 || base[:i] == "" {
		return name, 0, 0, false
	}
	return base[:i], id, egressID, true
}
