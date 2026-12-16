package notify

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
)

// MaxQuietWindows 是免打扰最多几段。一天切成六段以上,多半是填错了,而不是真有这种作息。
const MaxQuietWindows = 6

// QuietWindow 是一天里的一段免打扰,Start / End 是第几分钟;End < Start 表示跨午夜(22:00-08:00)。
type QuietWindow struct {
	Start, End int
}

// QuietHours 是免打扰时段,可以有多段(比如 22:00-08:00 与 12:00-14:00)。一段都没有表示不设。
//
// 它只压推送,不停任何检测、不改任何统计 —— 巡检照常救机器,探测照常记点阵。
// 时段按 Location 解释(设置里取到期提醒的时区),零值按 UTC。
type QuietHours struct {
	Windows  []QuietWindow
	Location *time.Location
}

// ParseQuietHours 解析 "22:00-08:00,12:00-14:00";段与段之间用逗号、分号、顿号或空白隔开都行。
// 空串表示不设。每段两位小时、起止不能相同;重复的段合成一段,按开始时间排好。
func ParseQuietHours(raw string) (QuietHours, error) {
	parts := strings.FieldsFunc(raw, func(r rune) bool {
		switch r {
		case ',', '，', ';', '；', '、', ' ', '\t', '\n', '\r':
			return true
		}
		return false
	})
	var out QuietHours
	seen := map[QuietWindow]bool{}
	for _, p := range parts {
		a, b, ok := strings.Cut(p, "-")
		if !ok {
			return QuietHours{}, fmt.Errorf("免打扰时段 %q 要写成 HH:MM-HH:MM", p)
		}
		start, err1 := parseHHMM(a)
		end, err2 := parseHHMM(b)
		if err1 != nil || err2 != nil {
			return QuietHours{}, fmt.Errorf("免打扰时段 %q 要写成 HH:MM-HH:MM(两位小时,如 08:00)", p)
		}
		if start == end {
			return QuietHours{}, fmt.Errorf("免打扰时段 %q 的起止不能相同", p)
		}
		w := QuietWindow{Start: start, End: end}
		if seen[w] {
			continue
		}
		seen[w] = true
		out.Windows = append(out.Windows, w)
	}
	if len(out.Windows) > MaxQuietWindows {
		return QuietHours{}, fmt.Errorf("免打扰时段最多 %d 段", MaxQuietWindows)
	}
	sort.Slice(out.Windows, func(i, j int) bool { return out.Windows[i].Start < out.Windows[j].Start })
	return out, nil
}

// parseHHMM 只收两位小时:"8:00" 收下来的话,按字符串比较的地方会静默出错(与云实例定时同一条规矩)。
func parseHHMM(s string) (int, error) {
	s = strings.TrimSpace(s)
	if len(s) != 5 || s[2] != ':' {
		return 0, fmt.Errorf("bad")
	}
	h, err1 := strconv.Atoi(s[:2])
	m, err2 := strconv.Atoi(s[3:])
	if err1 != nil || err2 != nil || h < 0 || h > 23 || m < 0 || m > 59 {
		return 0, fmt.Errorf("bad")
	}
	return h*60 + m, nil
}

// IsZero 表示没有设置免打扰。
func (q QuietHours) IsZero() bool { return len(q.Windows) == 0 }

// String 还原成存库的写法 "22:00-08:00,12:00-14:00";没设是空串。
func (q QuietHours) String() string {
	parts := make([]string, 0, len(q.Windows))
	for _, w := range q.Windows {
		parts = append(parts, w.String())
	}
	return strings.Join(parts, ",")
}

// Text 是给人看的写法,进汇总消息。
func (q QuietHours) Text() string {
	parts := make([]string, 0, len(q.Windows))
	for _, w := range q.Windows {
		parts = append(parts, w.String())
	}
	return strings.Join(parts, "、")
}

func (w QuietWindow) String() string {
	return fmt.Sprintf("%02d:%02d-%02d:%02d", w.Start/60, w.Start%60, w.End/60, w.End%60)
}

func (w QuietWindow) contains(m int) bool {
	if w.Start < w.End {
		return m >= w.Start && m < w.End
	}
	return m >= w.Start || m < w.End
}

// Active 判断 t 是否落在任何一段免打扰里。
func (q QuietHours) Active(t time.Time) bool {
	if q.IsZero() {
		return false
	}
	loc := q.Location
	if loc == nil {
		loc = time.UTC
	}
	lt := t.In(loc)
	m := lt.Hour()*60 + lt.Minute()
	for _, w := range q.Windows {
		if w.contains(m) {
			return true
		}
	}
	return false
}
