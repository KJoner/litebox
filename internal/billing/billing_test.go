package billing

import (
	"math"
	"strings"
	"testing"
)

// 固定夹具:上行 30、下行 100(TRAFFIC02 验收的 upload / download / sum / max 与倍率)。
func TestBilledModes(t *testing.T) {
	for _, tc := range []struct {
		rule Rule
		want int64
	}{
		{Rule{ModeSum, 100}, 130},
		{Rule{ModeUp, 100}, 30},
		{Rule{ModeDown, 100}, 100},
		{Rule{ModeMax, 100}, 100},
		{Rule{ModeSum, 150}, 195},
		{Rule{ModeMax, 50}, 50},
	} {
		if got := Billed(Segment{Rule: tc.rule}, 30, 100); got != tc.want {
			t.Errorf("%s:得到 %d,期望 %d", tc.rule.Label(), got, tc.want)
		}
	}
}

// 默认规则对任何数据都等于 U + D:存量用户升级后额度判定逐字节不变。
func TestDefaultEqualsLegacySum(t *testing.T) {
	for _, c := range [][2]int64{{0, 0}, {1, 2}, {1 << 40, 3 << 40}, {123456789, 987654321}} {
		if got := Billed(Segment{Rule: Default()}, c[0], c[1]); got != c[0]+c[1] {
			t.Errorf("默认规则 %v → %d,期望 %d", c, got, c[0]+c[1])
		}
	}
}

// 取大是对【本段合计】取大,不是逐样本取大再相加:两次采样 (10,0) 与 (0,10) 的取大是 10,不是 20。
func TestMaxIsOverAggregates(t *testing.T) {
	up, down := int64(10), int64(10) // 两次采样合计之后
	if got := Billed(Segment{Rule: Rule{ModeMax, 100}}, up, down); got != 10 {
		t.Fatalf("取大应当对合计取,得到 %d", got)
	}
}

// 周期中途立即换规则:旧段封存,新段从切换时的 U / D 起算;合计 = 旧段 + 新段,原始字节不变。
func TestSwitchSealsOldSegment(t *testing.T) {
	seg := Segment{Rule: Default()}
	// 切换时 U=30 D=100,旧规则合计 130 封存;之后又来了 U+10 D+40。
	seg = Switch(seg, Rule{ModeMax, 200}, 30, 100)
	if seg.Sealed != 130 || seg.BaseUp != 30 || seg.BaseDown != 100 {
		t.Fatalf("封存 = %+v", seg)
	}
	if got := Billed(seg, 40, 140); got != 130+2*40 {
		t.Fatalf("分段合计 = %d,期望 %d", got, 130+80)
	}
}

func TestValidateAndOverflow(t *testing.T) {
	if err := (Rule{"BOTH", 100}).Validate(); err == nil {
		t.Error("不认识的方向应当被拒绝")
	}
	if err := (Rule{ModeSum, 0}).Validate(); err == nil {
		t.Error("倍率 0 应当被拒绝")
	}
	if got := Billed(Segment{Rule: Rule{ModeSum, 10000}}, 1<<62, 1<<62); got <= 0 {
		t.Errorf("溢出时应当封顶在最大值,得到 %d", got)
	}
	if l := (Rule{ModeMax, 150}).Label(); l != "双向取大 ×1.5" {
		t.Errorf("Label = %q", l)
	}
}

// 入口倍率:差额 = 原始 × (倍率 − 1),1× 为 0;折算后的累计不小于 0;周期重置把差额一起清零。
func TestEntryRate(t *testing.T) {
	for _, c := range []struct {
		delta int64
		pct   int
		want  int64
	}{
		{1000, 100, 0}, {1000, 200, 1000}, {1000, 10, -900}, {1000, 0, -1000}, {1000, 1000, 9000},
		{3, 150, 1}, {0, 200, 0}, {-5, 200, 0},
	} {
		if got := RateAdjust(c.delta, c.pct); got != c.want {
			t.Errorf("RateAdjust(%d, %d) = %d,期望 %d", c.delta, c.pct, got, c.want)
		}
	}
	if Metered(1000, -900) != 100 || Metered(1000, -2000) != 0 || Metered(1000, 500) != 1500 {
		t.Error("Metered 算错")
	}
	if Metered(math.MaxInt64, 10) != math.MaxInt64 || Metered(10, math.MinInt64) != 0 {
		t.Error("Metered 要饱和,不能溢出")
	}
	for _, bad := range []int{-1, RateMax + 1} {
		if ValidateRate(bad) == nil {
			t.Errorf("倍率 %d 应被拒绝", bad)
		}
	}
	if ValidateRate(0) != nil || ValidateRate(10) != nil || ValidateRate(RateMax) != nil {
		t.Error("0×、0.1×、100× 都应合法")
	}
	if RateLabel(10) != "×0.1" || RateLabel(200) != "×2" || RateLabel(125) != "×1.25" {
		t.Errorf("RateLabel: %s %s %s", RateLabel(10), RateLabel(200), RateLabel(125))
	}
	if RateSeparated(100) || !RateSeparated(0) || !RateSeparated(250) {
		t.Error("只有 1× 合用计数器")
	}

	name := EntryCounterName("user_000001", 12)
	if code, id, ok := SplitEntryCounter(name); name != "user_000001@12" || code != "user_000001" || id != 12 || !ok {
		t.Errorf("拆不回来:%s → %s %d %v", name, code, id, ok)
	}
	if code, id, ok := SplitEntryCounter("chain_000003"); code != "chain_000003" || id != 0 || !ok {
		t.Error("没有后缀时原样返回")
	}
	for _, bad := range []string{"user_000001@", "user_000001@x", "@12", "user_000001@-3"} {
		if code, _, ok := SplitEntryCounter(bad); ok || code != bad {
			t.Errorf("%q 应认不出并原样返回", bad)
		}
	}
	if !strings.Contains(ResetSQL, "billing_rate_adjust_up = 0") || !strings.Contains(ResetSQL, "billing_rate_adjust_down = 0") {
		t.Error("周期重置要把入口倍率的差额一起清零")
	}
}
