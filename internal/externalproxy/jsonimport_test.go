package externalproxy

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
)

// 脱敏的示例:地址一律是文档地址段,凭据是占位串。
const sampleOutbounds = `{
  "outbounds": [
    {"type": "direct", "tag": "直连"},
    {"type": "socks", "tag": "家宽-01", "server": "192.0.2.10", "server_port": 10801, "version": "5",
     "username": "u1", "password": "p1"},
    {"type": "socks", "tag": "家宽-02", "server": "192.0.2.10", "server_port": 10802,
     "username": "u2", "password": "p2", "udp_over_tcp": true},
    {"type": "shadowsocks", "tag": "ss-a", "server": "198.51.100.7", "server_port": 8388,
     "method": "2022-blake3-aes-128-gcm", "password": "AAAAAAAAAAAAAAAAAAAAAA=="},
    {"type": "vless", "tag": "reality-a", "server": "203.0.113.5", "server_port": 443,
     "uuid": "11111111-2222-4333-8444-555555555555", "flow": "xtls-rprx-vision",
     "tls": {"enabled": true, "server_name": "www.example.com",
             "utls": {"enabled": true, "fingerprint": "chrome"},
             "reality": {"enabled": true, "public_key": "SDgvSbnZoQMzMs1zLNaVpQ0OoI1U-JCsMbUBQvJHR3M", "short_id": "ab"}}},
    {"type": "socks", "tag": "v4", "server": "192.0.2.11", "server_port": 1080, "version": "4"},
    {"type": "selector", "tag": "选择", "outbounds": ["家宽-01"]},
    {"type": "socks", "tag": "家宽-01", "server": "192.0.2.10", "server_port": 10801}
  ]
}`

func TestParseOutboundsJSON(t *testing.T) {
	cands, err := ParseOutboundsJSON([]byte(sampleOutbounds))
	if err != nil {
		t.Fatal(err)
	}
	if len(cands) != 8 {
		t.Fatalf("解析出 %d 行", len(cands))
	}
	if !cands[0].direct || cands[1].Protocol != ProtocolSOCKS || cands[1].Params.Username != "u1" {
		t.Fatalf("前两行 = %+v / %+v", cands[0], cands[1])
	}
	// SOCKS 出口的 udp_over_tcp 要留着,并渲染进节点上的出站。
	if cands[1].Params.UDPOverTCP || !cands[2].Params.UDPOverTCP {
		t.Fatalf("udp_over_tcp 读错了:%+v / %+v", cands[1].Params, cands[2].Params)
	}
	if out, err := SingBoxOutbound("x", "", ProtocolSOCKS, "192.0.2.10", 10802, cands[2].Params); err != nil ||
		out.UDPOverTCP == nil || !out.UDPOverTCP.Enabled {
		t.Fatalf("SOCKS 出站没带上 udp_over_tcp:%+v %v", out, err)
	}
	if cands[4].Params.RealityPublicKey == "" || cands[4].Params.Fingerprint != "chrome" {
		t.Fatalf("REALITY 参数没读出来:%+v", cands[4].Params)
	}
	if !strings.Contains(cands[5].Reason, "SOCKS4") {
		t.Fatalf("SOCKS4 应当被拒:%q", cands[5].Reason)
	}
	// 纯数组也收。
	if c, err := ParseOutboundsJSON([]byte(`[{"type":"socks","tag":"x","server":"192.0.2.1","server_port":1}]`)); err != nil || len(c) != 1 {
		t.Fatalf("数组形式:%v %v", c, err)
	}
	for _, bad := range []string{"", "not json", `{"inbounds":[]}`, `[]`} {
		if _, err := ParseOutboundsJSON([]byte(bad)); err == nil {
			t.Errorf("%q 应当报错", bad)
		}
	}
}

func TestPreviewAndCommitJSON(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	rows, err := e.store.PreviewJSON(ctx, []byte(sampleOutbounds))
	if err != nil {
		t.Fatal(err)
	}
	want := []ImportAction{ImportDirect, ImportCreate, ImportCreate, ImportCreate, ImportCreate,
		ImportInvalid, ImportSkipped, ImportDuplicate}
	for i, r := range rows {
		if r.Action != want[i] {
			t.Errorf("第 %d 行 = %s(%s),应为 %s", i, r.Action, r.Reason, want[i])
		}
	}
	res, err := e.store.CommitJSON(ctx, []byte(sampleOutbounds), ImportOptions{Select: []int{0, 1, 2, 3, 4, 5}})
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]int64{}
	for _, r := range res {
		if r.Index == 5 {
			if r.Error == "" {
				t.Error("无效行不该被导入")
			}
			continue
		}
		if r.Error != "" {
			t.Fatalf("第 %d 行失败:%s", r.Index, r.Error)
		}
		ids[r.Name] = r.ID
	}
	p, err := e.store.Get(ctx, ids["家宽-01"])
	if err != nil {
		t.Fatal(err)
	}
	if p.SubscriptionEnabled || p.Protocol != ProtocolSOCKS || p.Params.Password != "p1" || p.HasRawURI {
		t.Fatalf("导入的 SOCKS5 = %+v", p)
	}

	// 第二次导入:换了认证、换了地址(按名字对上),id 不变。
	changed := strings.Replace(sampleOutbounds, `"password": "p1"`, `"password": "p1-new"`, 1)
	changed = strings.Replace(changed, `"server_port": 10802`, `"server_port": 20802`, 1)
	rows, err = e.store.PreviewJSON(ctx, []byte(changed))
	if err != nil {
		t.Fatal(err)
	}
	if rows[1].Action != ImportUpdate || rows[1].MatchBy != "identity" || rows[1].MatchID != ids["家宽-01"] {
		t.Fatalf("换认证 = %+v", rows[1])
	}
	if rows[2].Action != ImportUpdate || rows[2].MatchBy != "name" {
		t.Fatalf("换地址 = %+v", rows[2])
	}
	for _, c := range rows[1].Changes {
		if strings.Contains(c, "p1") {
			t.Fatalf("预览里出现了认证信息:%q", c)
		}
	}
	if rows[3].Action != ImportUnchanged {
		t.Fatalf("没变的应当是 UNCHANGED:%+v", rows[3])
	}
	if _, err := e.store.CommitJSON(ctx, []byte(changed), ImportOptions{Select: []int{1, 2}}); err != nil {
		t.Fatal(err)
	}
	p, _ = e.store.Get(ctx, ids["家宽-01"])
	if p.Params.Password != "p1-new" {
		t.Fatal("认证没有更新")
	}
	p2, _ := e.store.Get(ctx, ids["家宽-02"])
	if p2.Port != 20802 {
		t.Fatal("地址没有更新")
	}
}

// SOCKS5 与没有分享链接的非 SS 线路不能开订阅。
func TestSubscribableRules(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	_, err := e.store.Create(ctx, CreateParams{Name: "s", Protocol: ProtocolSOCKS, Server: "192.0.2.1", Port: 1080,
		SubscriptionEnabled: true})
	if !errors.Is(err, ErrNotSubscribable) {
		t.Fatalf("SOCKS5 开订阅应当被拒:%v", err)
	}
	v, err := e.store.Create(ctx, CreateParams{Name: "v", Protocol: ProtocolTrojan, Server: "192.0.2.1", Port: 443,
		Params: Params{Password: "x", TLS: true}})
	if err != nil {
		t.Fatalf("不进订阅的 Trojan 没有链接也该能登记:%v", err)
	}
	if err := e.store.SetSubscriptionEnabled(ctx, v.ID, true); !errors.Is(err, ErrNotSubscribable) {
		t.Fatalf("没有链接的 Trojan 开订阅应当被拒:%v", err)
	}
}

func TestNodeScope(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	p, err := e.store.Create(ctx, CreateParams{Name: "s", Protocol: ProtocolSOCKS, Server: "192.0.2.1", Port: 1080})
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := UsableOnNode(ctx, e.db, p.ID, 99); err != nil || !ok {
		t.Fatalf("没有范围 = 不限:%v %v", ok, err)
	}
	if err := e.store.SetNodeScope(ctx, p.ID, []int64{12345}); err == nil {
		t.Fatal("不存在的机器应当被拒")
	}
}

// 住宅代理网关:同一个地址端口、靠用户名选出口。它们是不同的线路,不能被判成重复;
// 只换密码时仍是同一条(更新而不是新建),只换用户名时是另一条。
func TestSOCKSExitsSharingGatewayAreDistinct(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	var b strings.Builder
	b.WriteString(`[`)
	for i := 1; i <= 12; i++ {
		if i > 1 {
			b.WriteString(",")
		}
		fmt.Fprintf(&b, `{"type":"socks","tag":"gw-%02d","server":"192.0.2.50","server_port":1080,"username":"user-%02d","password":"pw"}`, i, i)
	}
	b.WriteString(`]`)
	rows, err := e.store.PreviewJSON(ctx, []byte(b.String()))
	if err != nil {
		t.Fatal(err)
	}
	sel := []int{}
	for i, r := range rows {
		if r.Action != ImportCreate {
			t.Fatalf("第 %d 行 = %s(%s),同一网关不同用户名应当各建一条", i, r.Action, r.Reason)
		}
		sel = append(sel, i)
	}
	if _, err := e.store.CommitJSON(ctx, []byte(b.String()), ImportOptions{Select: sel}); err != nil {
		t.Fatal(err)
	}
	changed := strings.ReplaceAll(b.String(), `"password":"pw"`, `"password":"pw2"`)
	rows, err = e.store.PreviewJSON(ctx, []byte(changed))
	if err != nil {
		t.Fatal(err)
	}
	for i, r := range rows {
		if r.Action != ImportUpdate || r.MatchBy != "identity" {
			t.Fatalf("第 %d 行 = %s / %s,只换密码应按身份键对上并更新", i, r.Action, r.MatchBy)
		}
	}
	if ProxyIdentity(ProtocolShadowsocks, "192.0.2.50", 1080, "x") != IdentityKey(ProtocolShadowsocks, "192.0.2.50", 1080) {
		t.Fatal("非 SOCKS 协议的身份键必须与原来逐字节相同")
	}
}
