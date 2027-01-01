package node

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/litebox/litebox/internal/singbox"
)

func TestSnellPSKOptions(t *testing.T) {
	ctx := t.Context()
	store, _ := newTestStore(t)
	n, err := store.Create(ctx, defaultCreateParams())
	if err != nil {
		t.Fatal(err)
	}
	p := snellInboundParams(28443)
	p.SnellVersion = 0
	key := strings.Repeat("Example_", 6)
	custom := singbox.SnellPSKOptions{Profile: "custom", Custom: key}
	in, err := store.CreateInboundWithPSK(ctx, n.ID, p, custom)
	if err != nil || in.SnellPSK != key {
		t.Fatal("手填值没有保存", err)
	}
	out, err := json.Marshal(in)
	if err != nil || strings.Contains(string(out), key) {
		t.Fatal("入口返回值不应包含 PSK")
	}
	p.DisplayName = "renamed"
	edited, _, err := store.UpdateInbound(ctx, in.ID, p)
	if err != nil || edited.SnellPSK != key {
		t.Fatal("编辑不应轮换", err)
	}
	for _, bad := range []singbox.SnellPSKOptions{custom, {Profile: "other"}, {Profile: "ascii", Custom: key}, {Profile: "custom"}, {Profile: "custom", Custom: key + "\n"}} {
		if _, err = store.RotateSnellPSKWithOptions(ctx, in.ID, bad); err == nil || strings.Contains(err.Error(), key) {
			t.Fatal("无效轮换应失败且不回显原值")
		}
	}
	unchanged, err := store.GetInbound(ctx, in.ID)
	if err != nil || unchanged.SnellPSK != key {
		t.Fatal("失败后凭据变更", err)
	}
	for _, tc := range []struct {
		profile string
		length  int
	}{{"popcount", 48}, {"random", 43}, {"ascii", 48}} {
		changed, err := store.RotateSnellPSKWithOptions(ctx, in.ID, singbox.SnellPSKOptions{Profile: tc.profile})
		if err != nil || len(changed.SnellPSK) != tc.length {
			t.Fatal(tc.profile, err)
		}
	}
}

func TestSnellPSKScope(t *testing.T) {
	for _, p := range []InboundParams{
		{Protocol: "SNELL", SnellVersion: 5, SnellSharedPSK: true},
		{Protocol: "SNELL", SnellVersion: 5},
		{Protocol: "SNELL", SnellVersion: 6, SnellV6Mode: "unshaped"},
		{Protocol: "SNELL", SnellVersion: 6, SnellV6Mode: "unsafe-raw"},
		{Protocol: "VLESS_REALITY"},
	} {
		k, err := newInboundPSK(t.Context(), p, singbox.SnellPSKOptions{})
		if err != nil || singbox.ValidateSnellKey(k) != nil {
			t.Fatal("普通随机格式异常", err)
		}
		if _, err := newInboundPSK(t.Context(), p, singbox.SnellPSKOptions{Profile: "ascii"}); err == nil {
			t.Fatal("不适用的策略应被拒绝")
		}
	}
}
