package singbox

import (
	"strings"
	"testing"
)

// 流量倍率不是 1× 的入口:用户名写成「用户代码@入站 id」,统计白名单跟着同一份名字走;
// 同机 1× 的入口名字一个字不变。存量入口全部 1×,配置逐字节不变由 compat_test 钉着。
func TestSeparateCounterRendersEntryNames(t *testing.T) {
	p := v3Params()
	p.Inbounds[0].ID = 3
	second := p.Inbounds[0]
	second.ID, second.Tag, second.ListenPort, second.SeparateCounter = 12, "in-12", 8443, true
	p.Inbounds = append(p.Inbounds, second)

	cfg, err := Render(p)
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Inbounds[0].Users[0].Name; got != "user_000001" {
		t.Errorf("1× 入口的用户名应不变,得到 %q", got)
	}
	if got := cfg.Inbounds[1].Users[0].Name; got != "user_000001@12" {
		t.Errorf("单独计数的入口用户名 = %q,期望 user_000001@12", got)
	}
	stats := strings.Join(cfg.Experimental.V2RayAPI.Stats.Users, ",")
	for _, want := range []string{"user_000001", "user_000002", "user_000001@12", "user_000002@12"} {
		if !strings.Contains(","+stats+",", ","+want+",") {
			t.Errorf("统计白名单缺 %s:%s", want, stats)
		}
	}
	if err := AssertStatsConsistent(cfg); err != nil {
		t.Fatal(err)
	}
	if !SeparateCounterOf(cfg.Inbounds[1]) || SeparateCounterOf(cfg.Inbounds[0]) {
		t.Error("SeparateCounterOf 判错")
	}

	// 不计流量优先:没有名字就没有计数器。
	p.Inbounds[1].Unmetered = true
	cfg, err = Render(p)
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Inbounds[1].Users[0].Name; got != "" {
		t.Errorf("不计流量的入口不该有名字,得到 %q", got)
	}

	// 没有入站 id 不能单独计数:同步靠 id 找回倍率。
	bad := v3Params()
	bad.Inbounds[0].SeparateCounter = true
	if _, err := Render(bad); err == nil {
		t.Error("单独计数却没有入站 id,应当拒绝渲染")
	}
}

// 改倍率(1× ↔ 非 1×)只改名字:比对不能报成「用户被移除又新增」,而要单独说一句改为单独计数。
func TestSeparateCounterDiffIsNotUserChurn(t *testing.T) {
	before := v3Params()
	before.Inbounds[0].ID = 5
	after := v3Params()
	after.Inbounds[0].ID, after.Inbounds[0].SeparateCounter = 5, true
	old, err := Render(before)
	if err != nil {
		t.Fatal(err)
	}
	cur, err := Render(after)
	if err != nil {
		t.Fatal(err)
	}
	d := Compare(old, cur)
	if !d.Changed || !d.Users.Empty() {
		t.Fatalf("应当有变化、但用户差异为空:%+v", d.Users)
	}
	if !strings.Contains(d.Summary, "单独计数") {
		t.Errorf("比对要说出改为单独计数:%q", d.Summary)
	}
	if back := Compare(cur, old); !strings.Contains(back.Summary, "合并计数") {
		t.Errorf("改回 1× 要说出改回合并计数:%q", back.Summary)
	}
}
