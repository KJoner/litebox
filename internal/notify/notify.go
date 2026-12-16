// Package notify 把面板里「你需要知道」的事发到 Bark 与 Telegram。
//
// 它只做一件事:把一条消息送出去。**不判断该不该发** —— 那是调用方的事,
// 因为只有调用方知道这件事发生在哪台机器上、是不是同一个问题的第 N 次。
// 唯一的例外是去重冷却,那属于"同一条消息不要发十遍",与业务无关。
//
// 三条硬规矩:
//
//   - **推送失败绝不影响主流程**。巡检发现节点挂了要去救它,推送不通
//     不能让救援中止 —— 那会把一个通知故障放大成一个可用性故障;
//   - **凭据不进任何错误信息**。Bark 的整条 URL 就是凭据(设备 key 在路径里),
//     而 net/http 的错误默认带完整 URL。原样往日志、界面、审计里写一遍,
//     等于把推送地址散布到所有能看到日志的地方;
//   - **发送不阻塞调用方**。走一个有界队列,满了就丢并记一行日志 ——
//     宁可少一条通知,也不能让巡检卡在一个连不上的推送服务上。
package notify

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"
)

// Kind 是事件类型。每一种在设置里可以单独关掉。
//
// 刻意做得少:通知多到需要过滤的时候,人就不看了。加一种之前先问
// 「收到它我会做什么」——答不上来就不该加。
type Kind string

const (
	// KindServiceDown 巡检发现节点上的服务没在跑。
	KindServiceDown Kind = "SERVICE_DOWN"
	// KindServiceRecovered 自动恢复成功。
	//
	// 这一条必须有:只报警不报恢复的话,你半夜看到告警爬起来,
	// 打开面板发现一切正常,下次就不会再爬起来了。
	KindServiceRecovered Kind = "SERVICE_RECOVERED"
	// KindRecoverFailed 自动恢复试过了但没救回来 —— 这条才是真的要人。
	KindRecoverFailed Kind = "RECOVER_FAILED"
	// KindDeployFailed 部署失败(含自动回滚的结果)。
	KindDeployFailed Kind = "DEPLOY_FAILED"
	// KindNodeQuota 节点流量额度告警。
	KindNodeQuota Kind = "NODE_QUOTA"
	// KindCloudThreshold 云账号的 CDT 用量达到阈值(V17)。正文写明有没有停机。
	KindCloudThreshold Kind = "CLOUD_THRESHOLD"
	// KindCloudPower 云实例的定时 / 保活开关机结果,含失败与开机后换 IP(V17)。
	// 每天两条不是人人都想收,所以它单独一种,可以关掉。
	KindCloudPower Kind = "CLOUD_POWER"
	// KindCloudQueryFailed CDT 流量连续几轮查不到(V17)。
	//
	// 这条不能省:**查不到的那一刻起阈值保护就没了**,而面板上那台机器仍然
	// 显示着上一次采样的用量。与「连不上要两轮才推」同理,一轮抖动不推。
	KindCloudQueryFailed Kind = "CLOUD_QUERY_FAILED"
	// KindExpirySoon 商家到期提醒:节点 / 外部代理 / 代理源将在 N 天后到期(V20)。
	KindExpirySoon Kind = "EXPIRY_SOON"
	// KindExpiryAutoRenew 同上,但管理员登记了「已在商家开启自动续费」——
	// 文案变成"请确认余额及扣费结果"。单独一种,想只收手动续费那几条的人可以关掉它。
	KindExpiryAutoRenew Kind = "EXPIRY_AUTO_RENEW"
	// KindExpiryOverdue 已到期而且还没登记新的到期时间。
	KindExpiryOverdue Kind = "EXPIRY_OVERDUE"
	// KindProbeDown 主控对某个目标的 TCP 探测连续失败达到阈值。
	// 它只说明「从主控连不上那个端口」,面板不会因此做任何自动处置。
	KindProbeDown Kind = "PROBE_DOWN"
	// KindProbeRecovered 上面那条之后恢复了。与巡检同理:只报警不报恢复的人,下次就不会再看了。
	KindProbeRecovered Kind = "PROBE_RECOVERED"
	// KindBoceAlert Boce 外部拨测的接口异常、自动暂停与恢复。
	//
	// 它说的是「第三方服务出了问题」,不是节点出了问题 —— 与 PROBE_DOWN 分开,收到时要做的事完全不同。
	KindBoceAlert Kind = "BOCE_ALERT"
	// KindBoceBudget Boce 的预算达到提醒线 / 已用完、账户余额低于门槛。
	KindBoceBudget Kind = "BOCE_BUDGET"
	// KindTest 设置页上的「发送测试」。它永远不受事件开关与冷却影响 ——
	// 测试的意义就是"现在立刻发一条",被冷却拦下会让人以为配置错了。
	KindTest Kind = "TEST"
	// KindDigest 是免打扰结束时的那一条汇总。它不是一种事件,只是装着别的事件的容器,
	// 所以不在 AllKinds 里、不能单独关 —— 里面的每一条在压下来的那一刻已经过过事件开关。
	KindDigest Kind = "QUIET_DIGEST"
)

// AllKinds 按固定顺序返回全部事件类型,供设置页渲染。
func AllKinds() []Kind {
	return []Kind{
		KindServiceDown, KindServiceRecovered, KindRecoverFailed,
		KindDeployFailed, KindNodeQuota,
		KindCloudThreshold, KindCloudPower, KindCloudQueryFailed,
		KindExpirySoon, KindExpiryAutoRenew, KindExpiryOverdue,
		KindProbeDown, KindProbeRecovered,
		KindBoceAlert, KindBoceBudget,
	}
}

// Label 是给人看的事件名。
func (k Kind) Label() string {
	switch k {
	case KindServiceDown:
		return "节点服务停止运行"
	case KindServiceRecovered:
		return "自动恢复成功"
	case KindRecoverFailed:
		return "自动恢复失败"
	case KindDeployFailed:
		return "部署失败"
	case KindNodeQuota:
		return "节点流量额度告警"
	case KindCloudThreshold:
		return "云账号 CDT 流量达到阈值"
	case KindCloudPower:
		return "云实例开关机结果"
	case KindCloudQueryFailed:
		return "CDT 流量连续查询失败"
	case KindExpirySoon:
		return "商家到期提醒(即将到期)"
	case KindExpiryAutoRenew:
		return "商家到期提醒(已登记自动续费)"
	case KindExpiryOverdue:
		return "商家到期提醒(已到期未确认)"
	case KindProbeDown:
		return "TCP 探测连续失败"
	case KindProbeRecovered:
		return "TCP 探测恢复"
	case KindBoceAlert:
		return "Boce 外部拨测异常与恢复"
	case KindBoceBudget:
		return "Boce 预算与余额提醒"
	case KindTest:
		return "测试推送"
	case KindDigest:
		return "免打扰汇总"
	}
	return string(k)
}

// Level 决定推送的提示强度(Bark 的声音、消息前缀)。
type Level string

const (
	LevelInfo     Level = "INFO"
	LevelWarning  Level = "WARNING"
	LevelCritical Level = "CRITICAL"
)

func (l Level) prefix() string {
	switch l {
	case LevelCritical:
		return "🔴 "
	case LevelWarning:
		return "🟠 "
	}
	return "🟢 "
}

// Event 是一条待推送的消息。
type Event struct {
	Kind  Kind
	Level Level
	// Title 一行,进 Bark 的标题;Telegram 那边拼进正文第一行。
	Title string
	Body  string
	// DedupKey 相同的事件在冷却期内只发第一条。
	//
	// 留空表示不去重。巡检必须填(一台机器挂着不动,每两分钟一条通知
	// 会让人在半小时内把整个通道静音),而部署失败这种由人触发的不必填 ——
	// 那是他自己刚点的,压掉反而奇怪。
	DedupKey string
	// Subject 是「这件事说的是谁」的短名字(通常是节点名),只给免打扰汇总用 ——
	// 汇总里一条只占一行,而有些标题(「节点连不上」)本身不带是哪台机器。标题里已经有名字的不必填。
	Subject string
}

// Channel 是一个推送渠道。
type Channel interface {
	// Name 用于日志与「测试推送」的结果展示。
	Name() string
	Send(ctx context.Context, ev Event) error
}

// DefaultRepeatAfter 是同一个持续问题(同一个 DedupKey)默认隔多久再提醒一次。
//
// 原来固定 30 分钟:一台连不上的机器几天不恢复,每天就是 48 条一模一样的推送,
// 几天之后整个通道就没人看了 —— 生产上一台 SSH 超时好几天的机器正是这样。
// 现在可以设置(0 = 不重复),默认 6 小时。去重只放在内存里,面板重启后重新发一条 ——
// 那正是想要的:面板刚重启,你需要知道现在有哪些机器是坏的。
const DefaultRepeatAfter = 6 * time.Hour

// DefaultRecoverConfirm 是默认的恢复确认时间:恢复之后稳定这么久才推「已恢复」。
//
// 由产生事件的一方(巡检、探测)执行,这里只存设置 —— 只有它们知道"又坏了"是不是同一件事。
const DefaultRecoverConfirm = 30 * time.Minute

// heldCap 是免打扰期间最多记下几条。再多的只计数:汇总本来就只列前几十类。
const heldCap = 200

// dedupForget 是一个去重键多久没再出现就忘掉它。出现过又长时间不再来,
// 说明那件事已经过去了(产生方没调 ResetDedup 也一样),下次再来是一件新事,要立刻推。
const dedupForget = 3 * time.Hour

// Notifier 是对外的唯一入口。
type Notifier struct {
	loader ConfigLoader
	logger *slog.Logger
	// now 是时钟,测试里拨;channelsOf 测试里换成收集器。
	now        func() time.Time
	channelsOf func(Config) []Channel

	queue chan Event

	mu   sync.Mutex
	sent map[string]*dedupEntry
	// held 是免打扰期间压下来的推送,时段结束时汇总成一条;heldDropped 是超出上限没记下的条数。
	held        []heldEvent
	heldDropped int
}

// dedupEntry 是一个去重键的记录。
type dedupEntry struct {
	first    time.Time // 第一次推出去的时间
	lastSent time.Time // 最近一次推出去(含重复提醒)
	lastSeen time.Time // 最近一次出现(推没推都算)
	repeats  int       // 已经重复提醒了几次
}

type heldEvent struct {
	ev Event
	at time.Time
}

// ConfigLoader 每次发送前读一遍配置。
//
// 不缓存:管理员在设置页改完推送地址,期望下一条就走新地址。
// 缓存的话要么加一个"重新加载"的按钮,要么让他重启面板 ——
// 而这两件事都会在他忘记之后变成"改了没生效"。
type ConfigLoader interface {
	LoadNotifyConfig(ctx context.Context) (Config, error)
}

func New(loader ConfigLoader, logger *slog.Logger) *Notifier {
	return &Notifier{
		loader: loader,
		logger: logger,
		now:    time.Now,
		channelsOf: func(c Config) []Channel {
			return c.Channels()
		},
		// 队列容量给得小:积压 64 条还没发出去,说明推送服务已经不通了,
		// 再攒下去只是让面板替一个坏掉的服务保存历史。
		queue: make(chan Event, 64),
		sent:  map[string]*dedupEntry{},
	}
}

// Run 启动发送协程,阻塞到 ctx 结束。
func (n *Notifier) Run(ctx context.Context) {
	n.logger.Info("消息推送已启动")
	// 免打扰结束要有人去看一眼:那一刻未必有新事件进来把汇总带出去。
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			n.logger.Info("消息推送已停止")
			return
		case ev := <-n.queue:
			n.deliver(ctx, ev)
		case <-ticker.C:
			n.flushIfDue(ctx)
		}
	}
}

// Notify 把事件放进队列。**永不阻塞,永不返回错误。**
//
// 调用方一律 fire-and-forget:推送成不成功与它正在做的事无关,
// 而给它一个 error 只会诱使它去处理 —— 处理的方式无非是记一行日志,
// 那件事在这里做更合适。
func (n *Notifier) Notify(ev Event) {
	select {
	case n.queue <- ev:
	default:
		n.logger.Warn("推送队列已满,丢弃一条通知",
			"kind", ev.Kind, "title", ev.Title)
	}
}

// deliver 真正发送一条:过事件开关、去重与重复提醒、免打扰,然后发出去。
func (n *Notifier) deliver(ctx context.Context, ev Event) {
	cfg, err := n.loader.LoadNotifyConfig(ctx)
	if err != nil {
		n.logger.Error("读取推送设置失败", "error", err)
		return
	}
	if !cfg.Enabled || !cfg.WantsKind(ev.Kind) {
		return
	}
	now := n.now()
	note, ok := n.admit(ev, cfg.RepeatAfter, cfg.location(), now)
	if !ok {
		return
	}
	if note != "" {
		ev.Body = joinLines(ev.Body, note)
	}
	// 测试推送不受免打扰影响 —— 理由与不受冷却影响一样。
	if ev.Kind != KindTest && cfg.Quiet.Active(now) {
		n.hold(ev, now)
		return
	}
	// 时段刚结束、汇总还没发:先发汇总,再发这一条,顺序才对得上。
	n.flushHeld(ctx, cfg, now)
	n.send(ctx, cfg, ev)
}

// send 把一条发到全部已启用的渠道。
func (n *Notifier) send(ctx context.Context, cfg Config, ev Event) {
	// 每条消息给足超时,但不能久到把队列堵住:两个渠道各 10 秒,
	// 串行发完最坏 20 秒,而队列里等着的下一条通常是同一批巡检结果。
	sendCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()

	channels := n.channelsOf(cfg)
	if len(channels) == 0 {
		n.logger.Warn("推送已开启但没有配置任何渠道", "kind", ev.Kind)
		return
	}
	for _, ch := range channels {
		if err := ch.Send(sendCtx, ev); err != nil {
			// err 已由各渠道脱敏,这里不会带出推送地址。
			n.logger.Error("推送失败", "channel", ch.Name(), "kind", ev.Kind, "error", err)
			continue
		}
		n.logger.Debug("推送成功", "channel", ch.Name(), "kind", ev.Kind)
	}
}

// admit 判断这条事件此刻要不要推。返回的 note 非空时这是一次「仍未恢复」的重复提醒,要拼进正文。
//
// 同一个 DedupKey 第一次来立刻推;之后再来,隔够 repeat 才再推一次,repeat 为 0 就不再推 ——
// 直到产生方调 ResetDedup(恢复了),或者它很久没再来(dedupForget)。
func (n *Notifier) admit(ev Event, repeat time.Duration, loc *time.Location, now time.Time) (string, bool) {
	// 测试推送永远放行:被冷却拦下会让人以为配置没生效,
	// 然后去改一个本来就是对的配置。
	if ev.Kind == KindTest || ev.DedupKey == "" {
		return "", true
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	// 顺手清掉很久没再出现的键,免得长期运行下这个 map 只增不减。
	for k, e := range n.sent {
		if now.Sub(e.lastSeen) > dedupForget {
			delete(n.sent, k)
		}
	}
	e, ok := n.sent[ev.DedupKey]
	if !ok {
		n.sent[ev.DedupKey] = &dedupEntry{first: now, lastSent: now, lastSeen: now}
		return "", true
	}
	e.lastSeen = now
	if repeat <= 0 || now.Sub(e.lastSent) < repeat {
		return "", false
	}
	e.lastSent = now
	e.repeats++
	return fmt.Sprintf("仍未恢复:首次提醒于 %s,已持续%s(第 %d 次重复提醒)",
		e.first.In(loc).Format("01-02 15:04"), humanDuration(now.Sub(e.first)), e.repeats), true
}

// allow 是 admit 的旧名字,保留给只关心"推不推"的测试。
func (n *Notifier) allow(ev Event) bool {
	_, ok := n.admit(ev, DefaultRepeatAfter, time.UTC, n.now())
	return ok
}

// hold 把一条压进免打扰的暂存。
func (n *Notifier) hold(ev Event, now time.Time) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if len(n.held) >= heldCap {
		n.heldDropped++
		return
	}
	n.held = append(n.held, heldEvent{ev: ev, at: now})
}

// flushIfDue 由 Run 定时调用:免打扰结束了而暂存里还有东西,就发汇总。
func (n *Notifier) flushIfDue(ctx context.Context) {
	if n.HeldCount() == 0 {
		return
	}
	cfg, err := n.loader.LoadNotifyConfig(ctx)
	if err != nil {
		n.logger.Error("读取推送设置失败", "error", err)
		return
	}
	n.flushHeld(ctx, cfg, n.now())
}

// flushHeld 在免打扰之外把暂存汇总成一条发出去。
//
// 汇总在内存里,面板在免打扰期间重启会丢掉它 —— 还没恢复的问题会被巡检与探测重新发现、
// 重新推送,丢掉的只是"夜里出过、已经好了"的那部分。
func (n *Notifier) flushHeld(ctx context.Context, cfg Config, now time.Time) {
	if cfg.Quiet.Active(now) {
		return
	}
	n.mu.Lock()
	held, dropped := n.held, n.heldDropped
	n.held, n.heldDropped = nil, 0
	n.mu.Unlock()
	if len(held) == 0 && dropped == 0 {
		return
	}
	if !cfg.Enabled {
		// 时段里把推送关掉了:暂存一并作废,不再发。
		return
	}
	// 时段里关掉了的事件类型不再出现在汇总里。
	kept := held[:0]
	for _, h := range held {
		if cfg.WantsKind(h.ev.Kind) {
			kept = append(kept, h)
		}
	}
	if len(kept) == 0 && dropped == 0 {
		return
	}
	n.send(ctx, cfg, digestOf(kept, dropped, cfg))
}

// HeldCount 是免打扰期间已经压下、还没汇总发出的条数,设置页显示用。
func (n *Notifier) HeldCount() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return len(n.held) + n.heldDropped
}

// Quiet 回答此刻是不是在免打扰时段里。自己管发送时机的一方(到期提醒)用它推迟发送。
func (n *Notifier) Quiet(ctx context.Context) (bool, error) {
	cfg, err := n.loader.LoadNotifyConfig(ctx)
	if err != nil {
		return false, err
	}
	return cfg.Quiet.Active(n.now()), nil
}

// RecoverConfirm 是此刻设置的恢复确认时间;读不到设置时用默认值。
func (n *Notifier) RecoverConfirm(ctx context.Context) time.Duration {
	cfg, err := n.loader.LoadNotifyConfig(ctx)
	if err != nil {
		return DefaultRecoverConfirm
	}
	return cfg.RecoverConfirm
}

// ResetDedup 清掉某个 key 的冷却记录。
//
// 恢复成功时调用:下一次再挂要立刻通知,而不是"上次告警才过 10 分钟,
// 压掉" —— 一台反复重启的机器,每一次都值得知道。
func (n *Notifier) ResetDedup(key string) {
	if key == "" {
		return
	}
	n.mu.Lock()
	delete(n.sent, key)
	n.mu.Unlock()
}

// ResetDedupPrefix 清掉以 prefix 开头的全部冷却记录 —— 巡检按「节点 + 事件类型」分键,恢复时一起清。
func (n *Notifier) ResetDedupPrefix(prefix string) {
	if prefix == "" {
		return
	}
	n.mu.Lock()
	for k := range n.sent {
		if strings.HasPrefix(k, prefix) {
			delete(n.sent, k)
		}
	}
	n.mu.Unlock()
}

// SendNow 同步发送一条,并返回每个渠道的结果。设置页的「发送测试」用它。
//
// 与 Notify 分开:测试要的正是"立刻知道成没成功",走队列的话
// 界面只能显示"已提交",而管理员想知道的恰恰是配置对不对。
func (n *Notifier) SendNow(ctx context.Context, ev Event) []Result {
	cfg, err := n.loader.LoadNotifyConfig(ctx)
	if err != nil {
		return []Result{{Channel: "设置", Err: err.Error()}}
	}
	channels := cfg.Channels()
	if len(channels) == 0 {
		return []Result{{Channel: "设置", Err: "还没有配置任何推送渠道"}}
	}
	out := make([]Result, 0, len(channels))
	for _, ch := range channels {
		r := Result{Channel: ch.Name()}
		if err := ch.Send(ctx, ev); err != nil {
			r.Err = err.Error()
		} else {
			r.OK = true
		}
		out = append(out, r)
	}
	return out
}

// WantedChannels 返回此刻会收到这种事件的渠道名(推送总开关、事件开关、渠道配置三关都过)。
//
// 到期提醒引擎用它决定要给哪几个渠道各占一个去重位 —— 占了位才发,
// 发不出去就留着重试,所以"哪些渠道"必须在占位之前就定下来。
func (n *Notifier) WantedChannels(ctx context.Context, kind Kind) ([]string, error) {
	cfg, err := n.loader.LoadNotifyConfig(ctx)
	if err != nil {
		return nil, err
	}
	if !cfg.Enabled || !cfg.WantsKind(kind) {
		return nil, nil
	}
	var names []string
	for _, ch := range cfg.Channels() {
		names = append(names, ch.Name())
	}
	return names, nil
}

// SendVia 同步地只在一个渠道上发一条,返回那个渠道的结果。
//
// 与 Notify 的差别是**要知道成没成功**:到期提醒按「对象 + 周期 + 阶段 + 渠道」
// 持久化去重,Telegram 成功而 Bark 失败时只重试 Bark —— 走队列的话两边的结果
// 都看不到,只能要么都标成功(漏发)、要么都重发(重复)。
// 渠道此刻没启用或没配置时返回 ErrChannelUnavailable,调用方据此作废而不是重试。
func (n *Notifier) SendVia(ctx context.Context, channel string, ev Event) error {
	cfg, err := n.loader.LoadNotifyConfig(ctx)
	if err != nil {
		return err
	}
	if !cfg.Enabled {
		return fmt.Errorf("%w: 推送总开关已关闭", ErrChannelUnavailable)
	}
	for _, ch := range cfg.Channels() {
		if ch.Name() == channel {
			return ch.Send(ctx, ev)
		}
	}
	return fmt.Errorf("%w: %s", ErrChannelUnavailable, channel)
}

// ErrChannelUnavailable 表示那个渠道现在发不了(关了或没配)。
var ErrChannelUnavailable = errors.New("推送渠道不可用")

// Result 是单个渠道的发送结果。
type Result struct {
	Channel string `json:"channel"`
	OK      bool   `json:"ok"`
	Err     string `json:"error,omitempty"`
}

// composeText 把标题与正文拼成纯文本,给没有独立标题字段的渠道用。
func composeText(ev Event) string {
	var b strings.Builder
	b.WriteString(ev.Level.prefix())
	b.WriteString("LiteBox · ")
	b.WriteString(ev.Title)
	if ev.Body != "" {
		b.WriteString("\n")
		b.WriteString(ev.Body)
	}
	return b.String()
}

// errNoConfig 让"没配"与"配了但发不出去"在界面上分得开。
func errNoConfig(what string) error {
	return fmt.Errorf("%s没有填写", what)
}
