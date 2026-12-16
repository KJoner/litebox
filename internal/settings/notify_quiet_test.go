package settings

import (
	"context"
	"testing"
	"time"

	"github.com/litebox/litebox/internal/notify"
)

// 免打扰从探测挪到推送设置:新键没写过时回落到旧的 probe_quiet_hours(升级后夜里不会突然开始收探测告警);
// 保存推送设置时旧键一并清掉,于是之后清空免打扰就是真的清空。时区跟到期提醒。
func TestNotifyQuietHoursFallbackAndRetire(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()
	if err := s.Set(ctx, KeyProbeQuietHours, "23:00-07:00"); err != nil {
		t.Fatal(err)
	}
	if err := s.Set(ctx, KeyExpiryTimezone, "Asia/Tokyo"); err != nil {
		t.Fatal(err)
	}
	cfg, err := s.LoadNotifyConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Quiet.String() != "23:00-07:00" || cfg.Quiet.Location.String() != "Asia/Tokyo" {
		t.Fatalf("回落到旧键: %q %v", cfg.Quiet.String(), cfg.Quiet.Location)
	}
	if s.ProbeConfig(ctx).Quiet.String() != "23:00-07:00" {
		t.Error("探测与推送读同一份免打扰")
	}
	// 默认值:重复提醒 6 小时、恢复确认 30 分钟。
	if cfg.RepeatAfter != notify.DefaultRepeatAfter || cfg.RecoverConfirm != notify.DefaultRecoverConfirm ||
		s.ProbeConfig(ctx).RecoverConfirm != notify.DefaultRecoverConfirm {
		t.Errorf("默认值: repeat=%v confirm=%v", cfg.RepeatAfter, cfg.RecoverConfirm)
	}

	q, _ := notify.ParseQuietHours("22:00-08:00,12:00-14:00")
	zero, ten := 0, 10
	if err := s.SaveNotifyConfig(ctx, NotifyUpdate{Enabled: true, QuietHours: &q, RepeatMinutes: &zero, RecoverConfirmMinutes: &ten}); err != nil {
		t.Fatal(err)
	}
	if old, _ := s.Get(ctx, KeyProbeQuietHours); old != "" {
		t.Errorf("旧键应被清掉: %q", old)
	}
	cfg, _ = s.LoadNotifyConfig(ctx)
	if cfg.Quiet.String() != "12:00-14:00,22:00-08:00" || cfg.RepeatAfter != 0 || cfg.RecoverConfirm != 10*time.Minute {
		t.Fatalf("保存后: %q %v %v", cfg.Quiet.String(), cfg.RepeatAfter, cfg.RecoverConfirm)
	}

	// 清空就是清空,不再回落。
	empty := notify.QuietHours{}
	if err := s.SaveNotifyConfig(ctx, NotifyUpdate{Enabled: true, QuietHours: &empty}); err != nil {
		t.Fatal(err)
	}
	cfg, _ = s.LoadNotifyConfig(ctx)
	if !cfg.Quiet.IsZero() || cfg.RepeatAfter != 0 {
		t.Errorf("清空免打扰: %q;不带的重复提醒应保持 0: %v", cfg.Quiet.String(), cfg.RepeatAfter)
	}

	// 库里存了坏值(手工改库):按没设 / 默认处理,推送照样读得出来。
	_ = s.Set(ctx, KeyNotifyQuietHours, "坏的")
	_ = s.Set(ctx, KeyNotifyRepeatMinutes, "5")
	_ = s.Set(ctx, KeyNotifyRecoverConfirmMinutes, "x")
	cfg, err = s.LoadNotifyConfig(ctx)
	if err != nil || !cfg.Quiet.IsZero() || cfg.RepeatAfter != notify.DefaultRepeatAfter || cfg.RecoverConfirm != notify.DefaultRecoverConfirm {
		t.Errorf("坏值: %v %q %v %v", err, cfg.Quiet.String(), cfg.RepeatAfter, cfg.RecoverConfirm)
	}
}
