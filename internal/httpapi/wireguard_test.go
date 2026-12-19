package httpapi

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/litebox/litebox/internal/agent"
	"github.com/litebox/litebox/internal/agentproto"
	"github.com/litebox/litebox/internal/crypto"
	"github.com/litebox/litebox/internal/deployment"
	"github.com/litebox/litebox/internal/externalproxy"
	"github.com/litebox/litebox/internal/singbox"
)

func readBody(t *testing.T, resp *http.Response) string {
	t.Helper()
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// WireGuard 入口从建到用户下载配置文件:参数进出接口、私钥不出接口、门户给出下载地址、
// 公开端点发出一份能导入的 .conf,停用与换密钥各自的结果。
func TestWireGuardInboundAPI(t *testing.T) {
	env := newTestEnv(t)
	env.login(t)
	node := env.mustNode(t, "wg-node", "192.0.2.31")

	// 内存不够:新增被拒,理由里有实际的内存与门槛。
	if _, err := env.db.Exec(`UPDATE nodes SET mem_limit_mb = 122, mem_limit_source = 'cgroup' WHERE id = ?`, node); err != nil {
		t.Fatal(err)
	}
	body := map[string]any{"display_name": "香港 WG", "protocol": "WIREGUARD", "listen_port": 51820, "access_tier_id": 1,
		"wg_psk": true, "wg_mtu": 1380, "wg_dns": "9.9.9.9", "wg_ipv6": true}
	resp := env.do(t, http.MethodPost, "/api/nodes/"+itoa(node)+"/inbounds", body)
	if msg := readBody(t, resp); resp.StatusCode < 400 || !strings.Contains(msg, "122") || !strings.Contains(msg, "128") {
		t.Fatalf("内存不足应当拒绝并写明数字:%d %s", resp.StatusCode, msg)
	}
	if _, err := env.db.Exec(`UPDATE nodes SET mem_limit_mb = 256 WHERE id = ?`, node); err != nil {
		t.Fatal(err)
	}
	resp = env.do(t, http.MethodPost, "/api/nodes/"+itoa(node)+"/inbounds", body)
	created := readBody(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("新增失败 %d:%s", resp.StatusCode, created)
	}
	if strings.Contains(created, "private") {
		t.Errorf("接口不该带出私钥字段:%s", created)
	}
	type inbound struct {
		ID        int64  `json:"id"`
		PublicKey string `json:"wg_public_key"`
		MTU       int    `json:"wg_mtu"`
		DNS       string `json:"wg_dns"`
		PSK       bool   `json:"wg_psk"`
		IPv6      bool   `json:"wg_ipv6"`
	}
	var out struct {
		Inbound inbound `json:"inbound"`
	}
	if err := json.Unmarshal([]byte(created), &out); err != nil {
		t.Fatal(err)
	}
	in := out.Inbound
	if len(in.PublicKey) != 44 || in.MTU != 1380 || in.DNS != "9.9.9.9" || !in.PSK || !in.IPv6 {
		t.Fatalf("入口 = %+v", in)
	}

	// 换密钥:公钥变了。
	resp = env.do(t, http.MethodPost, "/api/inbounds/"+itoa(in.ID)+"/rotate-wg-key", nil)
	rotated := readBody(t, resp)
	if resp.StatusCode != http.StatusOK || strings.Contains(rotated, in.PublicKey) || strings.Contains(rotated, "private") {
		t.Fatalf("换密钥 %d:%s", resp.StatusCode, rotated)
	}
	if _, err := env.db.Exec(`UPDATE node_inbounds SET deployed_protocol = protocol, deployed_wg_public_key = wg_public_key,
		deployed_wg_psk = wg_psk, deployed_wg_mtu = wg_mtu WHERE id = ?`, in.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := env.db.Exec(`UPDATE nodes SET status = 'ONLINE', deployed_config_sha256 = 'deadbeef' WHERE id = ?`, node); err != nil {
		t.Fatal(err)
	}

	env.createUserWithLogin(t, "张三", "zhangsan", "correct-horse")
	portal := env.newPortalClient(t)
	env.portalLogin(t, portal, "zhangsan", "correct-horse")
	var sub struct {
		WireGuard []struct {
			Name, Filename, URL string
		} `json:"wireguard"`
		Note string `json:"wireguard_note"`
	}
	decodeInto(t, env.request(t, portal, http.MethodGet, "/api/portal/subscription", nil), &sub)
	if len(sub.WireGuard) != 1 || sub.WireGuard[0].Name != "香港 WG" || sub.Note == "" {
		t.Fatalf("门户的 WireGuard 列表 = %+v", sub)
	}
	var detail struct {
		WireGuard []struct{ URL string } `json:"wireguard"`
	}
	decodeInto(t, env.do(t, http.MethodGet, "/api/users/1", nil), &detail)
	if len(detail.WireGuard) != 1 || detail.WireGuard[0].URL != sub.WireGuard[0].URL {
		t.Errorf("管理端与门户给的下载地址应当是同一份:%+v", detail)
	}
	path := sub.WireGuard[0].URL[strings.Index(sub.WireGuard[0].URL, "/sub/"):]
	anon := &http.Client{}
	get := func(p string) *http.Response {
		r, err := anon.Get(env.server.URL + p)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	resp = get(path)
	conf := readBody(t, resp)
	if resp.StatusCode != http.StatusOK || !strings.Contains(resp.Header.Get("Cache-Control"), "no-store") ||
		!strings.Contains(resp.Header.Get("Content-Disposition"), sub.WireGuard[0].Filename) {
		t.Fatalf("下载 %d %v:%s", resp.StatusCode, resp.Header, conf)
	}
	parsed, err := externalproxy.ParseWireGuardConf(conf)
	if err != nil || parsed.Server != "192.0.2.31" || parsed.Port != 51820 || parsed.Params.WireGuard.MTU != 1380 {
		t.Fatalf("下发的配置解析不回来:%+v / %v\n%s", parsed, err, conf)
	}
	for _, bad := range []string{path + "9", strings.Replace(path, "/wireguard/", "/wireguard/x", 1), "/sub/0123456789abcdef0123/wireguard/s1a1e0"} {
		if r := get(bad); r.StatusCode != http.StatusNotFound {
			t.Errorf("%s 应当 404,得到 %d", bad, r.StatusCode)
		}
	}
	// 用户停用之后立刻拿不到。
	if _, err := env.db.Exec(`UPDATE proxy_users SET status = 'DISABLED'`); err != nil {
		t.Fatal(err)
	}
	if r := get(path); r.StatusCode != http.StatusForbidden {
		t.Errorf("停用的用户应当 403,得到 %d", r.StatusCode)
	}
}

// 外部 WireGuard:粘贴 .conf 登记,只能当出口;连通性检查说明测不了;凭据能原样看回来、平时不带出。
func TestExternalWireGuardAPI(t *testing.T) {
	env := newTestEnv(t, func(o *Options, cipher *crypto.Cipher) {
		o.External = externalproxy.NewService(externalproxy.ServiceOptions{Store: externalproxy.NewStore(o.DB, cipher), Logger: o.Logger})
	})
	env.login(t)
	priv, _ := singbox.GenerateWGPrivateKey()
	peer, _ := singbox.GenerateWGPrivateKey()
	pub, _ := singbox.WGPublicKey(peer)
	conf := "[Interface]\nPrivateKey = " + priv + "\nAddress = 10.8.0.2/32\n\n[Peer]\nPublicKey = " + pub +
		"\nAllowedIPs = 0.0.0.0/0\nEndpoint = 203.0.113.9:51820\n"

	var preview struct {
		Protocol     string `json:"protocol"`
		Subscribable bool   `json:"subscribable"`
		Relayable    bool   `json:"relayable"`
		Dialable     bool   `json:"dialable_by_node"`
	}
	resp := env.do(t, http.MethodPost, "/api/external-proxies/parse", map[string]any{"uri": conf})
	raw := readBody(t, resp)
	if err := json.Unmarshal([]byte(raw), &preview); err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("%d %s", resp.StatusCode, raw)
	}
	if preview.Protocol != "WIREGUARD" || preview.Subscribable || preview.Relayable || !preview.Dialable || strings.Contains(raw, priv) {
		t.Errorf("预览 = %s", raw)
	}

	resp = env.do(t, http.MethodPost, "/api/external-proxies", map[string]any{"uri": conf, "name": "家宽 WG",
		"access_tier_id": 1, "subscription_enabled": true})
	raw = readBody(t, resp)
	var created struct {
		ID           int64 `json:"id"`
		Subscription bool  `json:"subscription_enabled"`
		Checkable    bool  `json:"checkable"`
	}
	if err := json.Unmarshal([]byte(raw), &created); err != nil || resp.StatusCode >= 300 {
		t.Fatalf("%d %s", resp.StatusCode, raw)
	}
	if created.ID == 0 || created.Subscription || created.Checkable || strings.Contains(raw, priv) {
		t.Errorf("登记结果 = %s", raw)
	}
	base := "/api/external-proxies/" + itoa(created.ID)
	resp = env.do(t, http.MethodPost, base+"/check", nil)
	if msg := readBody(t, resp); resp.StatusCode != http.StatusBadRequest || !strings.Contains(msg, "UDP") {
		t.Errorf("连通性检查应当说明测不了:%d %s", resp.StatusCode, msg)
	}
	resp = env.do(t, http.MethodPost, base+"/subscription", map[string]any{"enabled": true})
	if msg := readBody(t, resp); resp.StatusCode < 400 {
		t.Errorf("开订阅应当拒绝:%d %s", resp.StatusCode, msg)
	}
	var cred struct {
		ShareURI string `json:"share_uri"`
	}
	decodeInto(t, env.do(t, http.MethodGet, base+"/credentials", nil), &cred)
	back, err := externalproxy.ParseWireGuardConf(cred.ShareURI)
	if err != nil || back.Params.WireGuard.PrivateKey != priv || back.Server != "203.0.113.9" {
		t.Errorf("凭据回看不等价:%v\n%s", err, cred.ShareURI)
	}
	// 上游换了地址:再粘一份覆盖。
	resp = env.do(t, http.MethodPost, base+"/endpoint", map[string]any{"uri": strings.Replace(conf, "203.0.113.9", "203.0.113.10", 1)})
	if msg := readBody(t, resp); resp.StatusCode >= 300 || !strings.Contains(msg, "203.0.113.10") {
		t.Errorf("换端点 %d %s", resp.StatusCode, msg)
	}
	// 换成别的协议不行。
	resp = env.do(t, http.MethodPost, base+"/endpoint", map[string]any{"uri": "trojan://pw@203.0.113.11:443?sni=example.com#x"})
	if msg := readBody(t, resp); resp.StatusCode < 400 {
		t.Errorf("换成别的协议应当拒绝:%d %s", resp.StatusCode, msg)
	}
	// 日志与审计里都没有私钥。
	var leaked int
	if err := env.db.QueryRow(`SELECT COUNT(*) FROM audit_logs WHERE detail LIKE ?`, "%"+priv+"%").Scan(&leaked); err != nil || leaked != 0 {
		t.Errorf("审计里出现了私钥:%d / %v", leaked, err)
	}
}

// Agent 上报的有效内存跨过门槛:节点上那份带 WireGuard 的配置要重新下发;没跨过、读不出、旧版本 Agent 都不动。
func TestAgentReportsMemoryLimit(t *testing.T) {
	env := newTestEnv(t, func(o *Options, _ *crypto.Cipher) { o.Agent = agent.NewService(agent.NewStore(o.DB), o.Pool, nil) })
	env.login(t)
	node := env.mustNode(t, "wg-node", "192.0.2.41")
	if _, err := env.db.Exec(`UPDATE nodes SET mem_limit_mb = 256 WHERE id = ?`, node); err != nil {
		t.Fatal(err)
	}
	resp := env.do(t, http.MethodPost, "/api/nodes/"+itoa(node)+"/inbounds",
		map[string]any{"display_name": "WG", "protocol": "WIREGUARD", "listen_port": 51820, "access_tier_id": 1})
	if msg := readBody(t, resp); resp.StatusCode != http.StatusOK {
		t.Fatalf("%d %s", resp.StatusCode, msg)
	}
	token, err := agent.NewStore(env.db).Prepare(t.Context(), node)
	if err != nil {
		t.Fatal(err)
	}
	if agentproto.SingBoxService != deployment.DefaultLayout().ServiceName {
		t.Error("Agent 与面板对 sing-box 服务名的说法不一致:两边算出的内存上限会分叉")
	}
	queued := func() (n int) {
		if err := env.db.QueryRow(`SELECT COUNT(*) FROM apply_queue WHERE node_id = ?`, node).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if _, err := env.db.Exec(`DELETE FROM apply_queue`); err != nil {
		t.Fatal(err)
	}
	seq := int64(0)
	report := func(limit int, source string) {
		t.Helper()
		seq++
		raw, _ := json.Marshal(agentproto.Report{Protocol: agentproto.ProtocolVersion, NodeID: node, Version: "t", BootID: "b",
			Samples:    []agentproto.Sample{{Seq: seq, BootID: "b", CollectedAt: time.Now().UTC().Format(time.RFC3339)}},
			MemLimitMB: limit, MemLimitSource: source})
		req, _ := http.NewRequest(http.MethodPost, env.server.URL+agentproto.ReportPath, strings.NewReader(string(raw)))
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		if msg := readBody(t, resp); resp.StatusCode != http.StatusOK {
			t.Fatalf("上报 %d %s", resp.StatusCode, msg)
		}
	}
	report(0, "") // 旧版本 Agent
	report(200, "CGROUP")
	if queued() != 0 {
		t.Error("没跨过门槛,不该重新下发")
	}
	report(64, "别处来的字符串")
	var limit int
	var source string
	if err := env.db.QueryRow(`SELECT mem_limit_mb, mem_limit_source FROM nodes WHERE id = ?`, node).Scan(&limit, &source); err != nil {
		t.Fatal(err)
	}
	if queued() != 1 || limit != 64 || source != "MEMINFO" {
		t.Errorf("跨过门槛之后:排队 %d、上限 %d(%s)", queued(), limit, source)
	}
}
