package httpapi

import (
	"net/http"
	"testing"
)

// 免打扰、重复提醒与恢复确认:收多段、存标准写法、坏值 400 且一项不写、
// 不带这三项的旧请求不改它们(否则改个分组名就把免打扰清掉了)。
func TestNotifyQuietSettings(t *testing.T) {
	env := newTestEnv(t)
	env.login(t)

	var v map[string]any
	decodeBody(t, env.do(t, http.MethodGet, "/api/settings/notify", nil), &v)
	if v["quiet_hours"] != "" || v["repeat_minutes"] != float64(360) || v["recover_confirm_minutes"] != float64(30) {
		t.Fatalf("默认值不对: quiet=%v repeat=%v confirm=%v", v["quiet_hours"], v["repeat_minutes"], v["recover_confirm_minutes"])
	}
	if v["quiet_timezone"] == "" {
		t.Error("要下发免打扰按哪个时区解释")
	}

	decodeBody(t, env.do(t, http.MethodPut, "/api/settings/notify", map[string]any{
		"enabled": true, "quiet_hours": "12:00-14:00, 22:00-08:00", "repeat_minutes": 0, "recover_confirm_minutes": 10,
	}), &v)
	if v["quiet_hours"] != "12:00-14:00,22:00-08:00" || v["repeat_minutes"] != float64(0) || v["recover_confirm_minutes"] != float64(10) {
		t.Fatalf("保存后: quiet=%v repeat=%v confirm=%v", v["quiet_hours"], v["repeat_minutes"], v["recover_confirm_minutes"])
	}

	for _, bad := range []map[string]any{
		{"enabled": true, "quiet_hours": "8:00-9:00"},
		{"enabled": true, "quiet_hours": "22:00-22:00"},
		{"enabled": true, "repeat_minutes": 10},
		{"enabled": true, "recover_confirm_minutes": 500},
	} {
		r := env.do(t, http.MethodPut, "/api/settings/notify", bad)
		if r.StatusCode != http.StatusBadRequest {
			t.Errorf("%v 应 400: %d", bad, r.StatusCode)
		}
		r.Body.Close()
	}

	// 不带这三项:保持原值。
	decodeBody(t, env.do(t, http.MethodPut, "/api/settings/notify", map[string]any{"enabled": true, "bark_group": "x"}), &v)
	if v["quiet_hours"] != "12:00-14:00,22:00-08:00" || v["repeat_minutes"] != float64(0) || v["recover_confirm_minutes"] != float64(10) {
		t.Errorf("不带的项被改了: quiet=%v repeat=%v confirm=%v", v["quiet_hours"], v["repeat_minutes"], v["recover_confirm_minutes"])
	}

	// 探测概览里的免打扰与推送设置是同一份。
	var cards struct {
		Probe struct {
			QuietHours string `json:"quiet_hours"`
		} `json:"probe"`
	}
	decodeBody(t, env.do(t, http.MethodGet, "/api/dashboard/cards", nil), &cards)
	if cards.Probe.QuietHours != "12:00-14:00,22:00-08:00" {
		t.Errorf("探测用的免打扰 = %q", cards.Probe.QuietHours)
	}

	// 空串 = 取消。
	decodeBody(t, env.do(t, http.MethodPut, "/api/settings/notify", map[string]any{"enabled": true, "quiet_hours": ""}), &v)
	if v["quiet_hours"] != "" {
		t.Errorf("清空后 = %v", v["quiet_hours"])
	}
}
