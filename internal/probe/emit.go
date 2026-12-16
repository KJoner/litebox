package probe

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	"github.com/litebox/litebox/internal/notify"
)

// emitted 是一条要推的告警或恢复。
type emitted struct {
	t      Target
	u      TargetUpdate
	kind   string
	result Result
}

// emitGroupMax 是合并消息里最多逐条列出几个目标,再多的只报数。
const emitGroupMax = 10

// emitGroupKey 决定哪些告警合成一条:同一台机器、同一个方向(说法)、同一种结局。
//
// 一台机器出口坏了,它的每个出站目标在同一拍里一起失败 —— 生产上一台机器四个出站目标各推一条,
// 网络抖一次就是四条「失败」加四条「恢复」。它们说的是同一件事,合成一条;
// 方向不同(入口 / 出站 / 另一台机器测的 / 外部拨测)要人做的事不同,不合并。
type emitGroupKey struct {
	node int64
	kind string
	cat  string
}

func categoryOf(t Target) string {
	switch {
	case t.Direction == DirOutbound:
		return "OUT"
	case t.Source == SourcePeer:
		return fmt.Sprintf("PEER:%d", t.PeerNodeID)
	case t.Source == SourceBoce:
		return "BOCE"
	}
	return "MASTER"
}

// emitProbes 把这一轮要推的告警按机器、方向与结局分组,每组推一条。四类探测共用。
//
// 正文**不带节点的地址与端口** —— 推送会被截图、转发,管理入口不该跟着出去。
// 出站目标是管理员登记的公共地址,只写名称不写主机,与入口一致。
func emitProbes(ctx context.Context, n Notifier, logger *slog.Logger,
	nodeName func(context.Context, int64) string, baseURL func(context.Context) string, items []emitted) {
	if n == nil || len(items) == 0 {
		return
	}
	var order []emitGroupKey
	groups := map[emitGroupKey][]emitted{}
	for _, m := range items {
		if m.kind != emitDown && m.kind != emitRecovered {
			continue
		}
		k := emitGroupKey{node: m.t.NodeID, kind: m.kind, cat: categoryOf(m.t)}
		if _, ok := groups[k]; !ok {
			order = append(order, k)
		}
		groups[k] = append(groups[k], m)
	}
	for _, k := range order {
		emitGroup(ctx, n, logger, nodeName, baseURL, k, groups[k])
	}
}

// emitGroup 推一组。只有一个目标时说法与原来逐字相同。
//
// 说法按方向与来源分开:入口是「从主控连不上这台机器的这个端口」,自建节点拨测是「从另一台自建机器连不上」,
// 出站是「这台机器连不出去」,外部拨测是「某个地区 / 运营商的拨测点连不上」—— 混成一句的话,
// 管理员会去查一台出口有问题的机器的入口,或者反过来。
func emitGroup(ctx context.Context, n Notifier, logger *slog.Logger,
	nodeName func(context.Context, int64) string, baseURL func(context.Context) string,
	k emitGroupKey, ms []emitted) {
	first := ms[0].t
	name := nodeName(ctx, k.node)
	what, unit := "TCP 探测", "个目标"
	source := SourceLabel(first.Source)
	switch k.cat {
	case "OUT":
		what = "出站探测"
	case "BOCE":
		what, unit, source = "外部拨测", "个拨测点", ""
	case "MASTER":
	default: // PEER
		what = "自建节点拨测"
		source = "自建节点「" + nodeName(ctx, first.PeerNodeID) + "」"
	}

	ev := notify.Event{}
	var b strings.Builder
	switch k.kind {
	case emitDown:
		ev.Kind, ev.Level = notify.KindProbeDown, notify.LevelWarning
		ev.Title = fmt.Sprintf("节点「%s」%s连续失败", name, what)
	case emitRecovered:
		ev.Kind, ev.Level = notify.KindProbeRecovered, notify.LevelInfo
		ev.Title = fmt.Sprintf("节点「%s」%s已恢复", name, what)
	}

	if len(ms) == 1 {
		m := ms[0]
		key := fmt.Sprintf("probe:down:%d", m.t.ID)
		b.WriteString(targetText(m.t))
		if source != "" {
			b.WriteString("\n来源:" + source)
		}
		if d := detailText(m); d != "" {
			b.WriteString("\n" + d)
		}
		if k.kind == emitDown {
			ev.DedupKey = key
		} else {
			// 恢复之后下一次再挂要立刻知道,不被上一次的冷却压掉。
			n.ResetDedup(key)
		}
	} else {
		ev.Title += fmt.Sprintf("(%d %s)", len(ms), unit)
		for i, m := range ms {
			if i == emitGroupMax {
				b.WriteString(fmt.Sprintf("\n……另外 %d %s", len(ms)-emitGroupMax, unit))
				break
			}
			if i > 0 {
				b.WriteString("\n")
			}
			line := "· " + targetText(m.t)
			if d := detailText(m); d != "" {
				line += ":" + d
			}
			b.WriteString(line)
		}
		if source != "" {
			b.WriteString("\n来源:" + source)
		}
		if k.kind == emitRecovered {
			for _, m := range ms {
				n.ResetDedup(fmt.Sprintf("probe:down:%d", m.t.ID))
			}
		}
		// 合并的这条不带去重键:每个目标的状态机本来就保证「进一次失败只推一次」。
	}
	if k.kind == emitDown {
		b.WriteString("\n" + downNote(k.cat, first))
	}
	if base := strings.TrimRight(baseURL(ctx), "/"); base != "" {
		b.WriteString(fmt.Sprintf("\n详情:%s/nodes/%d/network", base, k.node))
	}
	ev.Body = b.String()
	n.Notify(ev)
	for _, m := range ms {
		if k.cat == "BOCE" {
			logger.Info("Boce 探测告警", "node_id", m.t.NodeID, "target_id", m.t.ID, "event", m.kind)
			continue
		}
		logger.Info("探测告警", "node_id", m.t.NodeID, "target_id", m.t.ID, "direction", m.t.Direction, "event", m.kind)
	}
}

// targetText 是「哪一个目标」:名称 + 地址族 + 测法;外部拨测写拨测点。
func targetText(t Target) string {
	if t.Source == SourceBoce {
		return "拨测点:" + t.Label + "(Boce)"
	}
	proto := string(t.Protocol)
	if proto == "" {
		proto = string(ProtoTCP)
	}
	if t.Source == SourcePeer {
		proto = PeerMethodLabel(t.Protocol)
	}
	return "目标:" + t.Label + "(" + familyText(t.Family) + "," + proto + ")"
}

// detailText 是这一个目标这一次的情况:失败写连续几次、最近一次是什么,恢复写最近一轮的耗时。
func detailText(m emitted) string {
	switch m.kind {
	case emitDown:
		if m.t.Source == SourceBoce {
			return fmt.Sprintf("连续 %d 轮 %s 全部失败", m.u.ConsecutiveFailures, boceMethod(m.t))
		}
		s := fmt.Sprintf("连续 %d 次失败", m.u.ConsecutiveFailures)
		if m.result.Status != "" {
			s += ",最近一次:" + m.result.Status.LabelFor(m.t.Metric)
		}
		return s
	case emitRecovered:
		r := m.result
		if m.t.Source == SourceBoce {
			if r.RTT > 0 {
				return fmt.Sprintf("最近一轮平均 %.0f ms", float64(r.RTT.Microseconds())/1000)
			}
			return ""
		}
		if !r.Status.Reachable() {
			return ""
		}
		switch m.t.Protocol {
		case ProtoICMP:
			return fmt.Sprintf("最近一轮平均往返 %.0f ms", float64(r.RTT.Microseconds())/1000)
		case ProtoHTTP:
			if m.t.HTTPMode == HTTPUnified {
				return fmt.Sprintf("最近一轮统一延迟 %.0f ms(HTTP %d)", float64(r.RTT.Microseconds())/1000, r.HTTPStatus)
			}
			return fmt.Sprintf("最近一次 HTTP 响应耗时 %.0f ms(HTTP %d)", float64(r.RTT.Microseconds())/1000, r.HTTPStatus)
		default:
			return fmt.Sprintf("最近一次 TCP 建连 %.0f ms", float64(r.RTT.Microseconds())/1000)
		}
	}
	return ""
}

func boceMethod(t Target) string {
	if t.Metric == MetricBocePing {
		return "Ping"
	}
	return "TCPing"
}

// downNote 是失败那条的说明:这个结果能说明什么、不能说明什么。
func downNote(cat string, t Target) string {
	switch cat {
	case "OUT":
		return "说明:这是这台机器在本机测到的出站结果,说明它到这个公共目标不通(机器出口、线路或目标本身都有可能)," +
			"不代表用户连不上这台机器;面板不会因此自动重启、重新部署或停机。"
	case "BOCE":
		s := "说明:这是 Boce 这个拨测点从外部测到的结果 —— 那个地区 / 运营商到这个入口不通(拨测点自身异常、接口异常不计入);" +
			"不代表所有用户都连不上,面板不会因此自动重启、重新部署或停机。"
		if t.Metric == MetricBocePing {
			s += "\nPing 走 ICMP:很多机器或线路本来就不回 ICMP,ping 不通不等于入口不可用。"
		}
		return s
	case "MASTER":
		return "说明:这只说明从主控连不上这个端口,不等于用户全部断线;面板不会因此自动重启、重新部署或停机。"
	}
	return "说明:这是从另一台自建机器测到的结果,只说明从那台机器连不上这个入口(两台机器之间的线路、这个入口都有可能)," +
		"不等于用户全部断线;面板不会因此自动重启、重新部署或停机。"
}
