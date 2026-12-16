package settings

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/litebox/litebox/internal/notify"
)

// 重复提醒与恢复确认的取值范围(分钟)。校验与页面提示共用这一份。
const (
	// RepeatMinutesMin / Max:重复提醒最短 30 分钟(原来的固定值)、最长 7 天;0 表示不重复。
	RepeatMinutesMin = 30
	RepeatMinutesMax = 7 * 24 * 60
	// RecoverConfirmMax:恢复确认最长 4 小时 —— 再长,「已恢复」到达时已经没有意义了。
	RecoverConfirmMax = 240
)

// ParseRepeatMinutes 校验重复提醒间隔;空串返回默认。
func ParseRepeatMinutes(raw string) (time.Duration, error) {
	v := strings.TrimSpace(raw)
	if v == "" {
		return notify.DefaultRepeatAfter, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 || (n > 0 && n < RepeatMinutesMin) || n > RepeatMinutesMax {
		return 0, fmt.Errorf("重复提醒间隔要么是 0(不重复),要么在 %d~%d 分钟之间", RepeatMinutesMin, RepeatMinutesMax)
	}
	return time.Duration(n) * time.Minute, nil
}

// ParseRecoverConfirmMinutes 校验恢复确认时间;空串返回默认。
func ParseRecoverConfirmMinutes(raw string) (time.Duration, error) {
	v := strings.TrimSpace(raw)
	if v == "" {
		return notify.DefaultRecoverConfirm, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 || n > RecoverConfirmMax {
		return 0, fmt.Errorf("恢复确认时间要在 0~%d 分钟之间(0 表示恢复就推)", RecoverConfirmMax)
	}
	return time.Duration(n) * time.Minute, nil
}

// NotifyQuietHours 读免打扰时段,时区取到期提醒的时区。
//
// 新键从没写过时回落到探测原来的 probe_quiet_hours:老安装升级之后夜里不会突然开始收探测告警。
// 保存推送设置时会把旧键清空,于是之后清空免打扰就是真的清空,不会又回落过去。
// 存进去的值坏了(手工改库)按没设处理,而不是让整个推送读不出来。
func (s *Store) NotifyQuietHours(ctx context.Context) notify.QuietHours {
	raw, err := s.Get(ctx, KeyNotifyQuietHours)
	if err == nil && strings.TrimSpace(raw) == "" {
		if old, err := s.Get(ctx, KeyProbeQuietHours); err == nil {
			raw = old
		}
	}
	q, perr := notify.ParseQuietHours(raw)
	if err != nil || perr != nil {
		q = notify.QuietHours{}
	}
	q.Location = s.ExpiryLocation(ctx)
	return q
}

// NotifyRecoverConfirm 读恢复确认时间。巡检与探测各读一次,读不到用默认值。
func (s *Store) NotifyRecoverConfirm(ctx context.Context) time.Duration {
	raw, err := s.Get(ctx, KeyNotifyRecoverConfirmMinutes)
	if err != nil {
		return notify.DefaultRecoverConfirm
	}
	d, err := ParseRecoverConfirmMinutes(raw)
	if err != nil {
		return notify.DefaultRecoverConfirm
	}
	return d
}

// LoadNotifyConfig 读出推送设置。实现 notify.ConfigLoader。
//
// 每次发送前读一遍,不缓存 —— 管理员改完推送地址,期望下一条就走新地址。
func (s *Store) LoadNotifyConfig(ctx context.Context) (notify.Config, error) {
	var cfg notify.Config
	plain := map[string]*string{
		KeyNotifyBarkGroup:  &cfg.BarkGroup,
		KeyNotifyBarkSound:  &cfg.BarkSound,
		KeyNotifyTGChatID:   &cfg.TelegramChatID,
		KeyNotifyTGThreadID: &cfg.TelegramThreadID,
	}
	for key, dst := range plain {
		v, err := s.Get(ctx, key)
		if err != nil {
			return notify.Config{}, err
		}
		*dst = v
	}
	secrets := map[string]*string{
		KeyNotifyBarkURLSecret:    &cfg.BarkURL,
		KeyNotifyTGAPIBaseSecret:  &cfg.TelegramAPIBase,
		KeyNotifyTGProxyKeySecret: &cfg.TelegramProxyKey,
	}
	for key, dst := range secrets {
		v, err := s.GetSecret(ctx, key)
		if err != nil {
			return notify.Config{}, err
		}
		*dst = v
	}
	flags := map[string]*bool{
		KeyNotifyEnabled:     &cfg.Enabled,
		KeyNotifyBarkEnabled: &cfg.BarkEnabled,
		KeyNotifyTGEnabled:   &cfg.TelegramEnabled,
	}
	for key, dst := range flags {
		v, err := s.Get(ctx, key)
		if err != nil {
			return notify.Config{}, err
		}
		*dst = v == "1"
	}
	kinds, err := s.Get(ctx, KeyNotifyKinds)
	if err != nil {
		return notify.Config{}, err
	}
	cfg.Kinds = notify.SplitKinds(kinds)

	cfg.Quiet = s.NotifyQuietHours(ctx)
	cfg.Location = cfg.Quiet.Location
	repeat, err := s.Get(ctx, KeyNotifyRepeatMinutes)
	if err != nil {
		return notify.Config{}, err
	}
	if cfg.RepeatAfter, err = ParseRepeatMinutes(repeat); err != nil {
		cfg.RepeatAfter = notify.DefaultRepeatAfter
	}
	cfg.RecoverConfirm = s.NotifyRecoverConfirm(ctx)
	return cfg, nil
}

// NotifyUpdate 是一次推送设置的修改。
//
// 三个凭据字段用指针:**nil 表示保持原值,指向空串表示清空。**
// 与节点的 AccessTierID 是同一条道理 —— 界面上凭据永远不回填
// (它们从不随接口返回),所以"没动那一栏"必须能与"我要清空它"区分开。
// 用普通字符串的话,管理员改一下 Bark 的分组名就会把推送地址一起清掉,
// 而界面上什么都不会说。
type NotifyUpdate struct {
	Enabled bool

	BarkEnabled bool
	BarkURL     *string
	BarkGroup   string
	BarkSound   string

	TelegramEnabled  bool
	TelegramAPIBase  *string
	TelegramProxyKey *string
	TelegramChatID   string
	TelegramThreadID string

	Kinds []notify.Kind

	// 下面三项 nil 表示保持原值:旧页面与脚本不带它们时,不能把免打扰悄悄清掉。
	// QuietHours 必须已经过 notify.ParseQuietHours 校验,这里存它的标准写法。
	QuietHours            *notify.QuietHours
	RepeatMinutes         *int
	RecoverConfirmMinutes *int
}

// SaveNotifyConfig 写回推送设置。
func (s *Store) SaveNotifyConfig(ctx context.Context, u NotifyUpdate) error {
	bool01 := func(b bool) string {
		if b {
			return "1"
		}
		return "0"
	}
	plain := map[string]string{
		KeyNotifyEnabled:     bool01(u.Enabled),
		KeyNotifyBarkEnabled: bool01(u.BarkEnabled),
		KeyNotifyBarkGroup:   strings.TrimSpace(u.BarkGroup),
		KeyNotifyBarkSound:   strings.TrimSpace(u.BarkSound),
		KeyNotifyTGEnabled:   bool01(u.TelegramEnabled),
		KeyNotifyTGChatID:    strings.TrimSpace(u.TelegramChatID),
		KeyNotifyTGThreadID:  strings.TrimSpace(u.TelegramThreadID),
		KeyNotifyKinds:       notify.JoinKinds(u.Kinds),
	}
	if u.QuietHours != nil {
		plain[KeyNotifyQuietHours] = u.QuietHours.String()
		// 旧的探测免打扰就此退役:不清掉的话,把这里清空之后又会回落到它。
		plain[KeyProbeQuietHours] = ""
	}
	if u.RepeatMinutes != nil {
		plain[KeyNotifyRepeatMinutes] = strconv.Itoa(*u.RepeatMinutes)
	}
	if u.RecoverConfirmMinutes != nil {
		plain[KeyNotifyRecoverConfirmMinutes] = strconv.Itoa(*u.RecoverConfirmMinutes)
	}
	for key, value := range plain {
		if err := s.Set(ctx, key, value); err != nil {
			return err
		}
	}
	secrets := map[string]*string{
		KeyNotifyBarkURLSecret:    u.BarkURL,
		KeyNotifyTGAPIBaseSecret:  u.TelegramAPIBase,
		KeyNotifyTGProxyKeySecret: u.TelegramProxyKey,
	}
	for key, value := range secrets {
		if value == nil {
			continue
		}
		trimmed := strings.TrimSpace(*value)
		if trimmed == "" {
			// 清空存空串而不是加密后的空串 —— 后者不为空,
			// 读取侧会把它当成一条解得开但内容为空的地址,
			// 于是"已配置"永远是真,而推送永远发不出去。
			if err := s.Set(ctx, key, ""); err != nil {
				return err
			}
			continue
		}
		if err := s.SetSecret(ctx, key, trimmed); err != nil {
			return err
		}
	}
	return nil
}

// KeyAutoRecover 是「巡检发现服务没跑时自动重新下发并拉起」的开关。
const KeyAutoRecover = "node_auto_recover"

// AutoRecoverEnabled 默认**开**。
//
// 默认关的话,这个功能对没进过设置页的人等于不存在,而它要防的正是
// "半夜挂了没人知道"。读失败也按开处理:一次数据库抖动不该让一台
// 挂掉的机器失去被救回来的机会 —— 而自动恢复本身只在服务确实没跑时
// 才动手,那一刻没有任何在线连接会被打断。
func (s *Store) AutoRecoverEnabled(ctx context.Context) bool {
	v, err := s.Get(ctx, KeyAutoRecover)
	if err != nil {
		return true
	}
	return v != "0"
}
