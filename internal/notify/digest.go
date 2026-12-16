package notify

import (
	"fmt"
	"strings"
	"time"
)

// digestMaxLines 是汇总最多列几类。再多的只报一个数:手机上一条推送翻不了几屏,
// 而免打扰一夜攒出几十类不同的事,本来就该去面板上看。
const digestMaxLines = 20

// digestOf 把免打扰期间压下来的推送合成一条。
//
// 同一件事(事件类型 + 对象 + 标题都相同)只占一行,写出第一次的时间与次数 ——
// 一台机器夜里反复「连不上 / 恢复」,汇总里是两行带次数,不是几十行。
// 先后按第一次出现的顺序,不按严重程度重排:夜里发生了什么,时间顺序本身就是信息。
func digestOf(held []heldEvent, dropped int, cfg Config) Event {
	loc := cfg.location()
	type group struct {
		first, last time.Time
		count       int
		line        string
	}
	var order []string
	groups := map[string]*group{}
	level := LevelInfo
	for _, h := range held {
		if rank(h.ev.Level) > rank(level) {
			level = h.ev.Level
		}
		key := string(h.ev.Kind) + "\x00" + h.ev.Subject + "\x00" + h.ev.Title
		g, ok := groups[key]
		if !ok {
			line := h.ev.Level.prefix() + h.ev.Title
			if h.ev.Subject != "" {
				line = h.ev.Level.prefix() + h.ev.Subject + ":" + h.ev.Title
			}
			g = &group{first: h.at, line: line}
			groups[key] = g
			order = append(order, key)
		}
		g.count++
		g.last = h.at
	}
	total := len(held) + dropped

	var b strings.Builder
	for i, key := range order {
		if i == digestMaxLines {
			b.WriteString(fmt.Sprintf("\n……另外还有 %d 类,请到面板查看", len(order)-digestMaxLines))
			break
		}
		g := groups[key]
		if i > 0 {
			b.WriteString("\n")
		}
		b.WriteString(g.first.In(loc).Format("15:04") + " " + g.line)
		if g.count > 1 {
			b.WriteString(fmt.Sprintf("(共 %d 次,最后一次 %s)", g.count, g.last.In(loc).Format("15:04")))
		}
	}
	if dropped > 0 {
		b.WriteString(fmt.Sprintf("\n另有 %d 条因为太多没有逐条记下", dropped))
	}
	// 写的是【此刻】的设置:管理员刚把免打扰改掉或清空时,压着的那批照样在这里发出。
	if cfg.Quiet.IsZero() {
		b.WriteString("\n免打扰已关闭,压着的通知一并发出。")
	} else {
		b.WriteString("\n当前免打扰时段:" + cfg.Quiet.Text() + "(" + loc.String() + ")。")
	}
	b.WriteString("这里只列标题;此刻仍未恢复的问题,按「重复提醒」的间隔还会再提醒。")
	return Event{
		Kind:  KindDigest,
		Level: level,
		Title: fmt.Sprintf("免打扰期间有 %d 条通知", total),
		Body:  b.String(),
	}
}

func rank(l Level) int {
	switch l {
	case LevelCritical:
		return 2
	case LevelWarning:
		return 1
	}
	return 0
}

// humanDuration 把一段时长写成「约 N 天 N 小时 / 约 N 小时 / 约 N 分钟」。
func humanDuration(d time.Duration) string {
	switch {
	case d >= 24*time.Hour:
		days := int(d / (24 * time.Hour))
		hours := int((d % (24 * time.Hour)) / time.Hour)
		if hours == 0 {
			return fmt.Sprintf("约 %d 天", days)
		}
		return fmt.Sprintf("约 %d 天 %d 小时", days, hours)
	case d >= time.Hour:
		return fmt.Sprintf("约 %d 小时", int(d/time.Hour))
	default:
		m := int(d / time.Minute)
		if m < 1 {
			m = 1
		}
		return fmt.Sprintf("约 %d 分钟", m)
	}
}

func joinLines(body, line string) string {
	if body == "" {
		return line
	}
	return body + "\n" + line
}
