package notify

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestParseQuietHoursMulti(t *testing.T) {
	q, err := ParseQuietHours(" 22:00-08:00,12:00-14:00 ")
	if err != nil {
		t.Fatal(err)
	}
	loc := time.FixedZone("UTC+8", 8*3600)
	q.Location = loc
	at := func(h, m int) time.Time { return time.Date(2026, 12, 15, h, m, 0, 0, loc) }
	for _, c := range []struct {
		h, m int
		want bool
	}{{23, 0, true}, {3, 0, true}, {7, 59, true}, {8, 0, false}, {11, 59, false}, {12, 0, true}, {13, 59, true}, {14, 0, false}, {21, 59, false}} {
		if got := q.Active(at(c.h, c.m)); got != c.want {
			t.Errorf("%02d:%02d Active = %v,期望 %v", c.h, c.m, got, c.want)
		}
	}
	// 按开始时间排好、去重;中文逗号、顿号、分号、空白都能当分隔。
	if q.String() != "12:00-14:00,22:00-08:00" {
		t.Errorf("String = %q", q.String())
	}
	if q2, err := ParseQuietHours("22:00-08:00、12:00-14:00;22:00-08:00\n01:00-02:00"); err != nil || q2.String() != "01:00-02:00,12:00-14:00,22:00-08:00" {
		t.Errorf("分隔符: %q %v", q2.String(), err)
	}
	if q, err := ParseQuietHours(""); err != nil || !q.IsZero() || q.Active(at(3, 0)) {
		t.Error("空串表示不设")
	}
	for _, bad := range []string{"22-7", "8:00-9:00", "10:00-10:00", "25:00-01:00", "22:00~08:00",
		"01:00-02:00,03:00-04:00,05:00-06:00,07:00-08:00,09:00-10:00,11:00-12:00,13:00-14:00"} {
		if _, err := ParseQuietHours(bad); err == nil {
			t.Errorf("%q 应被拒绝", bad)
		}
	}
}

// 同一个持续问题:第一次立刻推,之后按 RepeatAfter 再提醒并写明已持续多久;0 = 不重复;
// 恢复(ResetDedup)之后再来立刻推;很久没再出现的键被忘掉,再来算一件新事。
func TestRepeatReminder(t *testing.T) {
	n := New(stubLoader{}, slog.New(slog.DiscardHandler))
	ev := Event{Kind: KindServiceDown, DedupKey: "node-1:SERVICE_DOWN"}
	at := time.Date(2026, 12, 15, 1, 0, 0, 0, time.UTC)
	step := func(d time.Duration, repeat time.Duration) (string, bool) {
		return n.admit(ev, repeat, time.UTC, at.Add(d))
	}
	if _, ok := step(0, 6*time.Hour); !ok {
		t.Fatal("第一条被压掉了")
	}
	// 原来固定 30 分钟一条:一台连不上几天的机器一天 48 条。
	// 巡检每两分钟来一次;这里隔一两个小时来一次,够说明问题,又不会被当成「很久没再出现」。
	for _, d := range []time.Duration{2 * time.Minute, 30 * time.Minute, 2 * time.Hour, 4 * time.Hour, 5 * time.Hour} {
		if _, ok := step(d, 6*time.Hour); ok {
			t.Fatalf("%v 时不该再推", d)
		}
	}
	note, ok := step(6*time.Hour, 6*time.Hour)
	if !ok || !strings.Contains(note, "仍未恢复") || !strings.Contains(note, "约 6 小时") || !strings.Contains(note, "第 1 次重复提醒") {
		t.Fatalf("6 小时后应提醒一次: %q %v", note, ok)
	}
	if _, ok := step(8*time.Hour, 6*time.Hour); ok {
		t.Fatal("重复提醒之后重新计时")
	}
	// 不重复:之后一直不推。
	for _, d := range []time.Duration{10 * time.Hour, 12 * time.Hour, 14 * time.Hour} {
		if _, ok := step(d, 0); ok {
			t.Fatal("0 表示不重复")
		}
	}
	n.ResetDedup(ev.DedupKey)
	if _, ok := step(14*time.Hour+time.Minute, 0); !ok {
		t.Fatal("恢复之后再来要立刻推")
	}
	// 3 小时以上没再出现:忘掉,再来算一件新事。
	if _, ok := step(17*time.Hour+2*time.Minute, 0); !ok {
		t.Fatal("很久没再出现的键应被忘掉")
	}
	// 按前缀清:巡检按「节点 + 事件类型」分键,恢复时一起清。
	n.admit(Event{Kind: KindRecoverFailed, DedupKey: "node-1:RECOVER_FAILED"}, 0, time.UTC, at.Add(17*time.Hour+3*time.Minute))
	n.admit(Event{Kind: KindServiceDown, DedupKey: "node-12:SERVICE_DOWN"}, 0, time.UTC, at.Add(17*time.Hour+3*time.Minute))
	n.ResetDedupPrefix("node-1:")
	if _, ok := n.sent["node-12:SERVICE_DOWN"]; !ok || len(n.sent) != 1 {
		t.Errorf("前缀清理清错了: %v", n.sent)
	}
}

type capture struct {
	mu   sync.Mutex
	sent []Event
}

func (c *capture) Name() string { return "收集器" }
func (c *capture) Send(_ context.Context, ev Event) error {
	c.mu.Lock()
	c.sent = append(c.sent, ev)
	c.mu.Unlock()
	return nil
}

// 免打扰:时段里一条都不发(测试推送除外),结束时汇总成一条,同一件事合成一行带次数。
func TestQuietHoldsThenDigests(t *testing.T) {
	q, _ := ParseQuietHours("22:00-08:00,12:00-14:00")
	loc := time.FixedZone("UTC+8", 8*3600)
	q.Location = loc
	cfg := Config{Enabled: true, Quiet: q, RepeatAfter: 6 * time.Hour, Location: loc}
	n := New(stubLoader{cfg: cfg}, slog.New(slog.DiscardHandler))
	c := &capture{}
	n.channelsOf = func(Config) []Channel { return []Channel{c} }
	clock := time.Date(2026, 12, 15, 23, 10, 0, 0, loc)
	n.now = func() time.Time { return clock }
	ctx := context.Background()

	n.deliver(ctx, Event{Kind: KindServiceDown, Level: LevelWarning, Title: "节点连不上", Subject: "香港01", DedupKey: "node-1:SERVICE_DOWN"})
	// 下一轮巡检同一个去重键又来:照样去重,不进汇总。
	clock = clock.Add(2 * time.Minute)
	n.deliver(ctx, Event{Kind: KindServiceDown, Level: LevelWarning, Title: "节点连不上", Subject: "香港01", DedupKey: "node-1:SERVICE_DOWN"})
	clock = clock.Add(18 * time.Minute)
	n.deliver(ctx, Event{Kind: KindServiceRecovered, Level: LevelInfo, Title: "服务已恢复", Subject: "香港01"})
	clock = clock.Add(time.Hour)
	n.deliver(ctx, Event{Kind: KindProbeDown, Level: LevelWarning, Title: "节点「东京」出站探测连续失败"})
	clock = clock.Add(time.Hour)
	n.deliver(ctx, Event{Kind: KindProbeDown, Level: LevelWarning, Title: "节点「东京」出站探测连续失败"})
	clock = clock.Add(time.Hour)
	n.deliver(ctx, Event{Kind: KindRecoverFailed, Level: LevelCritical, Title: "sing-box没在跑", Subject: "大阪"})
	// 测试推送不受影响。
	n.deliver(ctx, Event{Kind: KindTest, Title: "测试推送"})
	if len(c.sent) != 1 || c.sent[0].Kind != KindTest {
		t.Fatalf("时段里只有测试推送能发出去: %+v", c.sent)
	}
	if n.HeldCount() != 5 {
		t.Fatalf("暂存 = %d", n.HeldCount())
	}
	if quiet, _ := n.Quiet(ctx); !quiet {
		t.Error("此刻在免打扰里")
	}

	// 还在时段里:定时检查不发。
	n.flushIfDue(ctx)
	if len(c.sent) != 1 {
		t.Fatal("时段没结束就发了汇总")
	}
	// 08:00 结束。
	clock = time.Date(2026, 12, 16, 8, 0, 30, 0, loc)
	n.flushIfDue(ctx)
	if len(c.sent) != 2 || n.HeldCount() != 0 {
		t.Fatalf("时段结束应发一条汇总: %d 条,暂存 %d", len(c.sent), n.HeldCount())
	}
	d := c.sent[1]
	if d.Kind != KindDigest || d.Level != LevelCritical || d.Title != "免打扰期间有 5 条通知" {
		t.Errorf("汇总: %s %s %s", d.Kind, d.Level, d.Title)
	}
	for _, want := range []string{
		"23:10 🟠 香港01:节点连不上",
		"23:30 🟢 香港01:服务已恢复",
		"00:30 🟠 节点「东京」出站探测连续失败(共 2 次,最后一次 01:30)",
		"02:30 🔴 大阪:sing-box没在跑",
		"当前免打扰时段:12:00-14:00、22:00-08:00(UTC+8)",
	} {
		if !strings.Contains(d.Body, want) {
			t.Errorf("汇总里缺「%s」:\n%s", want, d.Body)
		}
	}

	// 时段外:直接发。
	n.deliver(ctx, Event{Kind: KindServiceDown, Title: "节点连不上", Subject: "首尔"})
	if len(c.sent) != 3 || c.sent[2].Title != "节点连不上" {
		t.Fatalf("时段外应直接发: %+v", c.sent)
	}
}

// 时段结束后第一条事件先把汇总带出去,顺序对得上;时段里关掉推送,暂存作废。
func TestDigestBeforeNextEventAndDisable(t *testing.T) {
	q, _ := ParseQuietHours("22:00-08:00")
	cfg := Config{Enabled: true, Quiet: q}
	loader := &mutableLoader{cfg: cfg}
	n := New(loader, slog.New(slog.DiscardHandler))
	c := &capture{}
	n.channelsOf = func(Config) []Channel { return []Channel{c} }
	clock := time.Date(2026, 12, 15, 23, 0, 0, 0, time.UTC)
	n.now = func() time.Time { return clock }
	ctx := context.Background()

	n.deliver(ctx, Event{Kind: KindServiceDown, Title: "甲"})
	clock = time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC)
	n.deliver(ctx, Event{Kind: KindServiceDown, Title: "乙"})
	if len(c.sent) != 2 || c.sent[0].Kind != KindDigest || c.sent[1].Title != "乙" {
		t.Fatalf("汇总要先于下一条: %+v", c.sent)
	}

	clock = time.Date(2026, 12, 16, 23, 0, 0, 0, time.UTC)
	n.deliver(ctx, Event{Kind: KindServiceDown, Title: "丙"})
	loader.set(Config{Enabled: false, Quiet: q})
	clock = time.Date(2026, 12, 17, 9, 0, 0, 0, time.UTC)
	n.flushIfDue(ctx)
	if len(c.sent) != 2 || n.HeldCount() != 0 {
		t.Fatalf("推送关掉之后暂存应作废: %+v", c.sent)
	}

	// 时段里关掉了某一类事件:汇总里不再出现它。
	loader.set(Config{Enabled: true, Quiet: q})
	clock = time.Date(2026, 12, 17, 23, 0, 0, 0, time.UTC)
	n.deliver(ctx, Event{Kind: KindProbeDown, Title: "丁"})
	loader.set(Config{Enabled: true, Quiet: q, Kinds: []Kind{KindServiceDown}})
	clock = time.Date(2026, 12, 18, 9, 0, 0, 0, time.UTC)
	n.flushIfDue(ctx)
	if len(c.sent) != 2 {
		t.Fatalf("关掉的事件类型不该进汇总: %+v", c.sent)
	}
}

// 暂存有上限,超出的只计数并在汇总里说出来;汇总最多列 20 类。
func TestDigestCaps(t *testing.T) {
	q, _ := ParseQuietHours("00:00-23:59")
	n := New(stubLoader{cfg: Config{Enabled: true, Quiet: q}}, slog.New(slog.DiscardHandler))
	at := time.Date(2026, 12, 15, 1, 0, 0, 0, time.UTC)
	for i := 0; i < heldCap+5; i++ {
		n.hold(Event{Kind: KindProbeDown, Title: "目标" + strings.Repeat("x", i%30)}, at)
	}
	if n.HeldCount() != heldCap+5 {
		t.Fatalf("暂存计数 = %d", n.HeldCount())
	}
	d := digestOf(n.held, n.heldDropped, Config{Quiet: q})
	if !strings.Contains(d.Body, "另外还有 10 类") || !strings.Contains(d.Body, "另有 5 条因为太多没有逐条记下") ||
		d.Title != "免打扰期间有 205 条通知" {
		t.Errorf("上限说明不对:%s\n%s", d.Title, d.Body)
	}
	// 免打扰刚被清空时压着的那批照样发,结尾不留一个空的时段。
	if d := digestOf(n.held, 0, Config{}); !strings.Contains(d.Body, "免打扰已关闭,压着的通知一并发出。") ||
		strings.Contains(d.Body, "()") {
		t.Errorf("清空后的说明不对:%s", d.Body)
	}
}

type mutableLoader struct {
	mu  sync.Mutex
	cfg Config
}

func (l *mutableLoader) set(c Config) {
	l.mu.Lock()
	l.cfg = c
	l.mu.Unlock()
}

func (l *mutableLoader) LoadNotifyConfig(context.Context) (Config, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.cfg, nil
}
