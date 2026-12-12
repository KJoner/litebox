package expiry

import (
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"
)

// 套餐计费:价格、币种、计费周期、本期起点与实际支付,以及由它们现算的「剩余未摊销价值」。
//
// 三条载重的规矩:
//
//   - **它叫「剩余未摊销价值(估算)」,不叫余额、不叫可退款金额。** 商家没有承诺按比例退款,
//     这个数只回答「已经付出去的钱里,还有多少对应着没用完的时间 / 流量」;
//   - **按时间与按流量是两种口径,分开列,绝不相加。** 一个同时限时限量的套餐,两种估算
//     各有各的分母,加在一起没有任何含义;
//   - **派生量不入库。** 剩余价值、日均、月均成本都随时间变,存下来第二天就是错的。

// Cycle 是计费周期。
type Cycle string

const (
	// CycleUnset 未设置 / 未知。界面显示「未设置」,不猜。
	CycleUnset       Cycle = ""
	CycleMonthly     Cycle = "MONTHLY"
	CycleQuarterly   Cycle = "QUARTERLY"
	CycleSemiannual  Cycle = "SEMIANNUAL"
	CycleYearly      Cycle = "YEARLY"
	CycleCustom      Cycle = "CUSTOM"
	CycleOneTime     Cycle = "ONE_TIME"
	CycleTrafficPack Cycle = "TRAFFIC_PACK"
	CyclePermanent   Cycle = "PERMANENT"
)

// CycleUnit 是自定义周期的单位。
const (
	UnitMonth = "MONTH"
	UnitDay   = "DAY"
)

// ParseCycle 校验计费周期。
func ParseCycle(raw string) (Cycle, error) {
	switch c := Cycle(strings.ToUpper(strings.TrimSpace(raw))); c {
	case CycleUnset, CycleMonthly, CycleQuarterly, CycleSemiannual, CycleYearly,
		CycleCustom, CycleOneTime, CycleTrafficPack, CyclePermanent:
		return c, nil
	}
	return "", fmt.Errorf("不认识的计费周期 %q", raw)
}

// Label 是给人看的周期名。
func (c Cycle) Label() string {
	switch c {
	case CycleMonthly:
		return "月付"
	case CycleQuarterly:
		return "季付"
	case CycleSemiannual:
		return "半年付"
	case CycleYearly:
		return "年付"
	case CycleCustom:
		return "自定义周期"
	case CycleOneTime:
		return "一次性"
	case CycleTrafficPack:
		return "流量包"
	case CyclePermanent:
		return "永久"
	}
	return "未设置"
}

// Billing 是一个对象的套餐计费字段。金额是最小货币单位,-1 表示未填。
type Billing struct {
	PlanName   string `json:"plan_name"`
	Cycle      Cycle  `json:"billing_cycle"`
	CycleCount int    `json:"cycle_count"`
	CycleUnit  string `json:"cycle_unit"`
	Currency   string `json:"currency"`
	// PriceMinor 是套餐标价(每个周期)。0 = 免费,-1 = 未填。
	PriceMinor  int64  `json:"price_minor"`
	PurchasedAt string `json:"purchased_at"`
	// PeriodStart 是本次已付费周期的起点;空串表示按「到期时间往前推一个周期」现算。
	PeriodStart string `json:"period_start"`
	// PeriodPaidMinor 是本次实际支付;-1 表示与标价相同。
	PeriodPaidMinor int64 `json:"period_paid_minor"`
	// PeriodCarryMinor 是提前续费时从上一周期结转过来的估算值,只由续费写入。
	PeriodCarryMinor int64 `json:"period_carry_minor"`
	TrafficUnlimited bool  `json:"traffic_unlimited"`
}

// EmptyBilling 是「什么都没填」的计费字段 —— 与迁移给存量行的默认值一致。
func EmptyBilling() Billing {
	return Billing{PriceMinor: -1, PeriodPaidMinor: -1}
}

// HasAny 表示管理员填过任何一项计费信息。
func (b Billing) HasAny() bool {
	return b.PlanName != "" || b.Cycle != CycleUnset || b.Currency != "" || b.PriceMinor >= 0 ||
		b.PurchasedAt != "" || b.PeriodStart != "" || b.PeriodPaidMinor >= 0 || b.TrafficUnlimited
}

// step 返回周期长度:按日历月推进的返回月数,按天的返回天数。没有固定长度的周期 ok 为假。
func (b Billing) step() (months, days int, ok bool) {
	switch b.Cycle {
	case CycleMonthly:
		return 1, 0, true
	case CycleQuarterly:
		return 3, 0, true
	case CycleSemiannual:
		return 6, 0, true
	case CycleYearly:
		return 12, 0, true
	case CycleCustom:
		if b.CycleCount <= 0 {
			return 0, 0, false
		}
		if b.CycleUnit == UnitDay {
			return 0, b.CycleCount, true
		}
		return b.CycleCount, 0, true
	}
	return 0, 0, false
}

// Recurring 表示这是会周期性续费的套餐(有固定周期长度)。
func (b Billing) Recurring() bool {
	_, _, ok := b.step()
	return ok
}

// CycleText 是带自定义长度的周期名,如「每 2 个月」「每 45 天」。
func (b Billing) CycleText() string {
	if b.Cycle == CycleCustom {
		if months, days, ok := b.step(); ok {
			if days > 0 {
				return fmt.Sprintf("每 %d 天", days)
			}
			return fmt.Sprintf("每 %d 个月", months)
		}
	}
	return b.Cycle.Label()
}

// periodBefore 从周期终点往回推一个周期,算出起点。
func (b Billing) periodBefore(end time.Time, loc *time.Location) (time.Time, bool) {
	return b.cyclesBefore(end, 1, loc)
}

// cyclesBefore 从 end 往回推 n 个整周期。按月的周期**每次都从 end 直接推**,不一步一步地推:
// 3 月 31 日往回一步是 2 月 28 日,再从 2 月 28 日往回一步就成了 1 月 28 日,而不是 1 月 31 日。
func (b Billing) cyclesBefore(end time.Time, n int, loc *time.Location) (time.Time, bool) {
	months, days, ok := b.step()
	if !ok {
		return time.Time{}, false
	}
	if days > 0 {
		return end.Add(-time.Duration(n*days) * 24 * time.Hour), true
	}
	return AddMonthsClamped(end, -n*months, loc), true
}

// unitPrice 是周期性套餐每个周期的价格:标价优先,没填标价时用本次实际支付;都没填是 -1。
//
// 周期性套餐的剩余价值按它乘剩余的周期数算(见 cycleEstimate),**不再用「本次支付 + 结转」**:
// 那个数只对应「本期」这一段,提前续费、一次续好几期之后,它显示成「月付 4.85」、
// 剩余价值也只算到最后一期,而管理员填的是「月付 4」。
func (b Billing) unitPrice() int64 {
	if b.PriceMinor >= 0 {
		return b.PriceMinor
	}
	return b.PeriodPaidMinor
}

// amount 返回本期参与摊销的金额(本次支付 + 结转)与「本次支付是不是按标价估的」。
// 两项都未填时返回 -1。
func (b Billing) amount() (int64, bool) {
	paid, fromPrice := b.PeriodPaidMinor, false
	if paid < 0 {
		paid, fromPrice = b.PriceMinor, true
	}
	if paid < 0 {
		if b.PeriodCarryMinor > 0 {
			return b.PeriodCarryMinor, false
		}
		return -1, false
	}
	return paid + b.PeriodCarryMinor, fromPrice
}

// normalize 校验并规范化计费字段。carry 不在这里处理 —— 它不收表单输入。
func (b *Billing) normalize() error {
	b.PlanName = strings.TrimSpace(b.PlanName)
	if len([]rune(b.PlanName)) > 64 {
		return errors.New("套餐名称最长 64 个字符")
	}
	cycle, err := ParseCycle(string(b.Cycle))
	if err != nil {
		return err
	}
	b.Cycle = cycle
	if b.Cycle == CycleCustom {
		b.CycleUnit = strings.ToUpper(strings.TrimSpace(b.CycleUnit))
		switch b.CycleUnit {
		case UnitMonth:
			if b.CycleCount < 1 || b.CycleCount > 120 {
				return errors.New("自定义周期按月时必须是 1~120 个月")
			}
		case UnitDay:
			if b.CycleCount < 1 || b.CycleCount > 3650 {
				return errors.New("自定义周期按天时必须是 1~3650 天")
			}
		default:
			return errors.New("自定义周期要选单位:按月或按天")
		}
	} else {
		b.CycleCount, b.CycleUnit = 0, ""
	}
	if b.Currency, err = NormalizeCurrency(b.Currency); err != nil {
		return err
	}
	if b.PriceMinor < -1 || b.PeriodPaidMinor < -1 {
		return errors.New("金额不能是负数")
	}
	if b.PriceMinor > maxMinor || b.PeriodPaidMinor > maxMinor {
		return errors.New("金额太大")
	}
	if (b.PriceMinor > 0 || b.PeriodPaidMinor > 0) && b.Currency == "" {
		return errors.New("填了金额就要选币种 —— 不同币种不能放在一起比较")
	}
	if b.PurchasedAt, err = NormalizeTime(b.PurchasedAt); err != nil {
		return err
	}
	if b.PeriodStart, err = NormalizeTime(b.PeriodStart); err != nil {
		return err
	}
	if b.PeriodCarryMinor < 0 {
		b.PeriodCarryMinor = 0
	}
	return nil
}

// ---------- 估值 ----------

// TrafficFacts 是估值用的流量数据,由调用方从已有来源取(节点周期用量、上游订阅信息)。
type TrafficFacts struct {
	// Known 为假表示这个对象根本没有流量数据(外部代理)。
	Known      bool
	TotalBytes int64
	UsedBytes  int64
	// Unlimited 表示数据源明确说不限量(节点额度为 0)。
	Unlimited bool
	// Source 一句话说明数据来自哪里,写进估算依据。
	Source string
}

// Estimate 是一种口径的估算。不可用时 Reason 说明原因;可用时 Basis 是可复核的算式。
type Estimate struct {
	Available  bool   `json:"available"`
	ValueMinor int64  `json:"value_minor"`
	Value      string `json:"value"`
	Reason     string `json:"reason"`
	Basis      string `json:"basis"`
}

// Valuation 是一个对象此刻的计费视图。全部现算,不入库。
type Valuation struct {
	Currency   string `json:"currency"`
	Cycle      Cycle  `json:"billing_cycle"`
	CycleLabel string `json:"cycle_label"`
	// AmountMinor 是参与估值的金额,-1 = 未知:周期性套餐是每个周期的价格(标价,没填标价用本次实付),
	// 卡片上「月付 4.00」就是它;一次性、流量包是本次支付 + 结转。
	AmountMinor int64  `json:"amount_minor"`
	Amount      string `json:"amount"`
	// PaidFromPrice 为真表示本次支付没填,按套餐标价估(只对非周期套餐)。
	PaidFromPrice bool   `json:"paid_from_price"`
	CarryMinor    int64  `json:"carry_minor"`
	Carry         string `json:"carry"`
	// PeriodStart / PeriodEnd 是本次已付费周期;起点是推算出来的时候 PeriodStartDerived 为真。
	PeriodStart        string `json:"period_start"`
	PeriodStartDerived bool   `json:"period_start_derived"`
	PeriodEnd          string `json:"period_end"`
	// NextRenewalAt 是下次续费 / 到期日;永久套餐与未填到期时为空。
	NextRenewalAt string   `json:"next_renewal_at"`
	Time          Estimate `json:"time"`
	Traffic       Estimate `json:"traffic"`
	// MonthlyCostMinor 是按套餐标价折算的月均成本,只对周期性套餐;nil = 不适用。
	MonthlyCostMinor *int64 `json:"monthly_cost_minor"`
	MonthlyCost      string `json:"monthly_cost"`
	// DailyCostMinor 是本期金额 ÷ 本期天数;本期起止不全时为 nil。
	DailyCostMinor *int64 `json:"daily_cost_minor"`
	DailyCost      string `json:"daily_cost"`
}

// Valuate 按当前时间算一个对象的计费视图。loc 决定「月末」按哪个时区判断(与续费一致)。
func Valuate(expiresAt string, b Billing, now time.Time, traffic TrafficFacts, loc *time.Location) Valuation {
	if loc == nil {
		loc = time.UTC
	}
	amount, fromPrice := b.amount()
	carry := b.PeriodCarryMinor
	recurring := b.Recurring()
	if recurring {
		// 周期性套餐:卡片与弹窗上的金额就是每个周期的价格,剩余价值按周期数算,结转不参与。
		amount, fromPrice, carry = b.unitPrice(), false, 0
	}
	v := Valuation{
		Currency:      b.Currency,
		Cycle:         b.Cycle,
		CycleLabel:    b.CycleText(),
		AmountMinor:   amount,
		Amount:        FormatAmount(amount, b.Currency),
		PaidFromPrice: fromPrice,
		CarryMinor:    carry,
		Carry:         FormatAmount(carry, b.Currency),
	}
	end, hasEnd := parseTime(expiresAt)
	if hasEnd && b.Cycle != CyclePermanent {
		v.PeriodEnd = end.UTC().Format(time.RFC3339)
		v.NextRenewalAt = v.PeriodEnd
	}
	start, startOK, derived := b.periodStart(end, hasEnd, loc)
	if startOK {
		v.PeriodStart = start.UTC().Format(time.RFC3339)
		v.PeriodStartDerived = derived
	}

	if recurring {
		var cycleLen time.Duration
		v.Time, cycleLen = cycleEstimate(b, amount, end, hasEnd, start, startOK && !derived, now, loc)
		if amount > 0 && cycleLen > 0 {
			d := mulDiv(amount, 86400, int64(cycleLen/time.Second))
			v.DailyCostMinor = &d
			v.DailyCost = FormatAmount(d, b.Currency)
		}
	} else {
		v.Time = timeEstimate(b, amount, start, startOK, end, hasEnd, now)
		if amount > 0 && startOK && hasEnd && end.After(start) {
			secs := int64(end.Sub(start) / time.Second)
			d := mulDiv(amount, 86400, secs)
			v.DailyCostMinor = &d
			v.DailyCost = FormatAmount(d, b.Currency)
		}
	}
	v.Traffic = trafficEstimate(b, amount, traffic)
	if m := b.monthlyCost(); m != nil {
		v.MonthlyCostMinor = m
		v.MonthlyCost = FormatAmount(*m, b.Currency)
	}
	return v
}

// periodStart 算本期起点:填了就用;没填按到期时间往前推一个周期;一次性与流量包退回购买日期。
func (b Billing) periodStart(end time.Time, hasEnd bool, loc *time.Location) (t time.Time, ok, derived bool) {
	if s, ok := parseTime(b.PeriodStart); ok {
		return s, true, false
	}
	if hasEnd {
		if s, ok := b.periodBefore(end, loc); ok {
			return s, true, true
		}
	}
	if s, ok := parseTime(b.PurchasedAt); ok {
		return s, true, true
	}
	return time.Time{}, false, false
}

func timeEstimate(b Billing, amount int64, start time.Time, startOK bool, end time.Time, hasEnd bool, now time.Time) Estimate {
	cur := b.Currency
	switch {
	case b.Cycle == CyclePermanent:
		return Estimate{Reason: "永久套餐不按时间摊销"}
	case amount < 0:
		return Estimate{Reason: "没有填金额"}
	case amount == 0:
		return Estimate{Reason: "免费套餐,没有可摊销的金额"}
	case !hasEnd:
		return Estimate{Reason: "没有填到期日"}
	case !startOK:
		return Estimate{Reason: "缺少本期起点:一次性与流量包请填购买日期或本期起点"}
	case !end.After(start):
		return Estimate{Reason: "本期起点不早于到期日,无法摊销"}
	}
	total := end.Sub(start)
	switch {
	case !now.Before(end):
		return Estimate{Available: true, ValueMinor: 0, Value: FormatAmount(0, cur), Basis: "已到期,剩余未摊销价值为 0"}
	case !now.After(start):
		return Estimate{Available: true, ValueMinor: amount, Value: FormatAmount(amount, cur),
			Basis: fmt.Sprintf("本期尚未开始,按本期金额 %s %s 全额计", FormatAmount(amount, cur), cur)}
	}
	remain := end.Sub(now)
	value := mulDiv(amount, int64(remain/time.Second), int64(total/time.Second))
	return Estimate{
		Available: true, ValueMinor: value, Value: FormatAmount(value, cur),
		Basis: fmt.Sprintf("本期金额 %s %s × 剩余 %s 天 ÷ 本期 %s 天",
			FormatAmount(amount, cur), cur, daysOf(remain), daysOf(total)),
	}
}

// cycleEstimate 是周期性套餐按时间的剩余价值:从到期时间往回数,剩下几个整周期就算几个周期的价格,
// 不满一个周期的那一截按它所在周期的天数折算 —— 月付 4 元、还剩 2 个月零 10 天,就是 4 × 2 + 4 × 10 ÷ 那个月的天数。
//
// 周期从到期时间往回推(按日历月,不按 30 天),所以「整周期」的边界就是商家每期的续费日。
// 第二个返回值是「不满的那一截」所在周期的长度(日均成本用),算不出时为 0。
//
// 本期起点只在管理员**明确填了、而且还在未来**时参与:那段时间还没开始,价值从起点算起。
// 推算出来的起点不参与 —— 它本来就是从到期时间往回推的。
func cycleEstimate(b Billing, unit int64, end time.Time, hasEnd bool, start time.Time, explicitStart bool,
	now time.Time, loc *time.Location,
) (Estimate, time.Duration) {
	cur := b.Currency
	switch {
	case unit < 0:
		return Estimate{Reason: "没有填金额"}, 0
	case unit == 0:
		return Estimate{Reason: "免费套餐,没有可摊销的金额"}, 0
	case !hasEnd:
		return Estimate{Reason: "没有填到期日"}, 0
	}
	if !now.Before(end) {
		cycleLen := time.Duration(0)
		if s, ok := b.periodBefore(end, loc); ok {
			cycleLen = end.Sub(s)
		}
		return Estimate{Available: true, ValueMinor: 0, Value: FormatAmount(0, cur), Basis: "已到期,剩余未摊销价值为 0"}, cycleLen
	}
	from := now
	if explicitStart && start.After(now) && start.Before(end) {
		from = start
	}
	full, inner, outer, ok := b.cyclesRemaining(end, from, loc)
	if !ok {
		return Estimate{Reason: "算不出周期边界"}, 0
	}
	partial, length := inner.Sub(from), inner.Sub(outer)
	value := satAddMinor(mulInt(unit, int64(full)), mulDiv(unit, int64(partial/time.Second), int64(length/time.Second)))
	price := FormatAmount(unit, cur) + " " + cur
	var basis string
	switch {
	case full == 0:
		basis = fmt.Sprintf("剩余 %s 天:%s × %s ÷ 本周期 %s 天", daysOf(partial), price, daysOf(partial), daysOf(length))
	case partial <= 0:
		basis = fmt.Sprintf("剩余 %s整:%s × %d", b.cycleCountText(full), price, full)
	default:
		basis = fmt.Sprintf("剩余 %s零 %s 天:%s × %d + %s × %s ÷ %s 天",
			b.cycleCountText(full), daysOf(partial), price, full, price, daysOf(partial), daysOf(length))
	}
	if from.After(now) {
		basis += "(本期 " + from.UTC().Format("2006-01-02") + " 才开始,从起点算)"
	}
	return Estimate{Available: true, ValueMinor: value, Value: FormatAmount(value, cur), Basis: basis}, length
}

// cyclesRemaining 从 end 往回数:full 是 [from, end] 里完整的周期数,inner / outer 是 from 所在那个周期的
// 终点与起点(inner = end 往回 full 个周期)。按月的周期先按年月差估一个数,再前后挪到恰好 ——
// 不一个周期一个周期地数,到期时间填在几十年后也不会多转几千圈。
func (b Billing) cyclesRemaining(end, from time.Time, loc *time.Location) (full int, inner, outer time.Time, ok bool) {
	months, days, ok := b.step()
	if !ok || !from.Before(end) {
		return 0, end, end, false
	}
	if days > 0 {
		length := time.Duration(days) * 24 * time.Hour
		full = int(end.Sub(from) / length)
	} else {
		if loc == nil {
			loc = time.UTC
		}
		e, f := end.In(loc), from.In(loc)
		full = ((e.Year()-f.Year())*12 + int(e.Month()) - int(f.Month())) / months
		if full < 0 {
			full = 0
		}
	}
	at := func(n int) time.Time {
		t, _ := b.cyclesBefore(end, n, loc)
		return t
	}
	for full > 0 && at(full).Before(from) {
		full--
	}
	for !at(full + 1).Before(from) {
		full++
	}
	return full, at(full), at(full + 1), true
}

// cycleCountText 是「2 个月」「1 年」「3 个周期(每 45 天)」这样的说法。
func (b Billing) cycleCountText(n int) string {
	switch b.Cycle {
	case CycleMonthly:
		return fmt.Sprintf("%d 个月", n)
	case CycleQuarterly:
		return fmt.Sprintf("%d 个季度", n)
	case CycleSemiannual:
		return fmt.Sprintf("%d 个半年", n)
	case CycleYearly:
		return fmt.Sprintf("%d 年", n)
	}
	return fmt.Sprintf("%d 个周期(%s)", n, b.CycleText())
}

func mulInt(a, n int64) int64 {
	if a <= 0 || n <= 0 {
		return 0
	}
	x := new(big.Int).Mul(big.NewInt(a), big.NewInt(n))
	if !x.IsInt64() {
		return maxMinor * 1000
	}
	return x.Int64()
}

func satAddMinor(a, b int64) int64 {
	if a > (1<<62)-b {
		return 1 << 62
	}
	return a + b
}

func trafficEstimate(b Billing, amount int64, t TrafficFacts) Estimate {
	cur := b.Currency
	switch {
	case b.TrafficUnlimited || t.Unlimited:
		return Estimate{Reason: "不限流量,不按流量估算"}
	case !t.Known:
		return Estimate{Reason: "没有流量数据"}
	case t.TotalBytes <= 0:
		return Estimate{Reason: "流量总量未知"}
	case amount < 0:
		return Estimate{Reason: "没有填金额"}
	case amount == 0:
		return Estimate{Reason: "免费套餐,没有可摊销的金额"}
	}
	src := t.Source
	if src == "" {
		src = "已用流量"
	}
	if t.UsedBytes >= t.TotalBytes {
		return Estimate{Available: true, ValueMinor: 0, Value: FormatAmount(0, cur),
			Basis: fmt.Sprintf("流量已用完(%s),按流量估算为 0", src)}
	}
	used := t.UsedBytes
	if used < 0 {
		used = 0
	}
	value := mulDiv(amount, t.TotalBytes-used, t.TotalBytes)
	return Estimate{
		Available: true, ValueMinor: value, Value: FormatAmount(value, cur),
		Basis: fmt.Sprintf("本期金额 %s %s × 剩余流量 ÷ 总量(%s,%.1f%% 未用)",
			FormatAmount(amount, cur), cur, src, float64(t.TotalBytes-used)*100/float64(t.TotalBytes)),
	}
}

// monthlyCost 按标价折算月均成本。只有固定周期的套餐有意义;按天的周期用平均月长
// (365.2425 / 12 天)折算。
func (b Billing) monthlyCost() *int64 {
	price := b.PriceMinor
	if price < 0 {
		price = b.PeriodPaidMinor
	}
	if price < 0 {
		return nil
	}
	months, days, ok := b.step()
	if !ok {
		return nil
	}
	var m int64
	if days > 0 {
		// price × 365.2425 / 12 / days = price × 3652425 / (120000 × days)
		m = mulDiv(price, 3652425, 120000*int64(days))
	} else {
		m = price / int64(months)
	}
	return &m
}

// mulDiv 算 floor(a × b / c),中间值用大整数,不溢出、不经浮点。结果夹在 [0, a·b/c] 里。
func mulDiv(a, b, c int64) int64 {
	if c <= 0 || a <= 0 || b <= 0 {
		return 0
	}
	x := new(big.Int).Mul(big.NewInt(a), big.NewInt(b))
	x.Quo(x, big.NewInt(c))
	return x.Int64()
}

func daysOf(d time.Duration) string {
	return fmt.Sprintf("%.1f", d.Hours()/24)
}

// ---------- 续费时的周期滚动 ----------

// PeriodUpdate 是一次续费之后的本期字段。
type PeriodUpdate struct {
	Start      string `json:"start"`
	PaidMinor  int64  `json:"paid_minor"`
	CarryMinor int64  `json:"carry_minor"`
}

// RolloverPeriod 算续费之后的本期起点、本次支付与结转。
//
// 规则(写在续费弹窗上,这里是唯一实现):
//
//   - 新周期的起点 = 延长的基准:从原到期时间起算就是原到期时间,从现在起算就是现在;
//     直接指定新到期时间时,有固定周期就从新到期时间往前推一个周期,否则取现在;
//   - **周期性套餐没有结转**:剩余价值按到期前还剩几个周期乘每期价格现算,提前续费时
//     上一期没用完的时间本来就在里面;起点在未来时改成现在;
//   - **非周期套餐提前续费**(上面算出的起点还在未来,也就是上一周期没用完):把上一周期此刻的
//     剩余未摊销价值结转进来,起点改成现在 —— 否则那段已经付过钱、还没用完的时间
//     会在估值里凭空消失,直到旧周期结束;
//   - 本次支付没填时记 -1,估值按套餐标价算并注明。
func RolloverPeriod(old *Profile, plan Plan, now time.Time, amountMinor int64, loc *time.Location) *PeriodUpdate {
	if plan.Method == string(MethodClear) {
		return nil
	}
	newEnd, ok := parseTime(plan.NewExpiresAt)
	if !ok {
		return nil
	}
	b := EmptyBilling()
	if old != nil {
		b = old.Billing
	}
	start, hasStart := parseTime(plan.BaseAt)
	if !hasStart {
		if s, ok := b.periodBefore(newEnd, loc); ok {
			start = s
		} else {
			start = now
		}
	}
	upd := &PeriodUpdate{PaidMinor: -1}
	if amountMinor >= 0 {
		upd.PaidMinor = amountMinor
	}
	if start.After(now) && b.Recurring() {
		// 周期性套餐的剩余价值按「到期前还剩几个周期」现算,提前续费多出来的那一期自然算在里面,
		// 不需要结转;起点记成现在,免得被当成「还没开始」。
		start = now
	}
	if start.After(now) {
		if old != nil {
			cur := Valuate(old.ExpiresAt, old.Billing, now, TrafficFacts{}, loc)
			if cur.Time.Available {
				upd.CarryMinor = cur.Time.ValueMinor
			}
		}
		start = now
	}
	if !start.Before(newEnd) {
		start = now
	}
	upd.Start = start.UTC().Format(time.RFC3339)
	return upd
}

// BillingView 是接口上返回给表单的计费字段:原始值 + 十进制字符串。
// 估值(Valuation)不在这里 —— 它要用到流量数据,由调用方另算。
type BillingView struct {
	Billing
	CycleLabel  string `json:"cycle_label"`
	Price       string `json:"price"`
	PeriodPaid  string `json:"period_paid"`
	PeriodCarry string `json:"period_carry"`
	// HasBilling 表示填过任何一项计费信息。卡片据此决定是简化展示还是展开金额。
	HasBilling bool `json:"has_billing"`
}

// View 把计费字段转成接口视图。
func (b Billing) View() BillingView {
	return BillingView{
		Billing:     b,
		CycleLabel:  b.CycleText(),
		Price:       FormatAmount(b.PriceMinor, b.Currency),
		PeriodPaid:  FormatAmount(b.PeriodPaidMinor, b.Currency),
		PeriodCarry: FormatAmount(b.PeriodCarryMinor, b.Currency),
		HasBilling:  b.HasAny(),
	}
}
