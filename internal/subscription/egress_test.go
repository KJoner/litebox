package subscription

import (
	"encoding/base64"
	"fmt"
	"net/url"
	"strings"
	"testing"

	"github.com/litebox/litebox/internal/database"
	"github.com/litebox/litebox/internal/externalproxy"
	"github.com/litebox/litebox/internal/singbox"
	"github.com/litebox/litebox/internal/user"
)

// multiEnv 造一台机器:一个 VLESS 入口 + 一个 SS2022 入口,两者都是多出口,各 13 个出口
// (直连 + 12 条 SOCKS5 外部代理),全部已生效。地址与凭据全是虚构的。
type multiEnv struct {
	*subEnv
	nodeID   int64
	vless    int64
	ss       int64
	exts     []int64
	egresses map[int64][]int64 // 入口 → 出口 id(按 sort)
	user     *user.User
}

func newMultiEnv(t *testing.T) *multiEnv {
	t.Helper()
	env := &multiEnv{subEnv: newSubEnv(t), egresses: map[int64][]int64{}}
	ctx := t.Context()
	env.nodeID = env.addNodeFull(t, nodeFixture{Name: "lazy", DisplayName: "家宽机", Status: "ONLINE",
		Deployed: true, SubEnabled: true, TierID: 1})
	if err := env.db.QueryRow(`SELECT id FROM node_inbounds WHERE node_id = ?`, env.nodeID).Scan(&env.vless); err != nil {
		t.Fatal(err)
	}
	env.ss = seedInbound(t, env.db, seededInbound{NodeID: env.nodeID, DisplayName: "家宽机SS",
		Protocol: "SHADOWSOCKS", SSMethod: string(singbox.SSMethodAES128GCM),
		SSPasswordEnc: env.encrypt(t, "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="),
		ListenPort:    28443, PublicPort: 28443, SortOrder: 1, Deployed: true})
	ext := externalproxy.NewStore(env.db, env.cipher)
	for i := 1; i <= 12; i++ {
		p, err := ext.Create(ctx, externalproxy.CreateParams{
			Name: fmt.Sprintf("家宽-%02d", i), Protocol: externalproxy.ProtocolSOCKS,
			Server: "192.0.2.10", Port: 10800 + i,
			Params: externalproxy.Params{Username: fmt.Sprintf("u%d", i), Password: fmt.Sprintf("upstream-secret-%d", i)},
		})
		if err != nil {
			t.Fatal(err)
		}
		env.exts = append(env.exts, p.ID)
	}
	for _, in := range []int64{env.vless, env.ss} {
		env.addEgress(t, in, "DIRECT", 0, 0)
		for i, x := range env.exts {
			env.addEgress(t, in, "EXTERNAL", x, i+1)
		}
		if _, err := env.db.Exec(`UPDATE node_inbounds SET egress_mode = 'MULTI', deployed_egress_mode = 'MULTI'
			WHERE id = ?`, in); err != nil {
			t.Fatal(err)
		}
	}
	u, err := env.store.Create(ctx, user.CreateParams{DisplayName: "用户", NodeIDs: []int64{env.nodeID}})
	if err != nil {
		t.Fatal(err)
	}
	env.user = u
	return env
}

func (e *multiEnv) addEgress(t *testing.T, inbound int64, kind string, external int64, sort int) int64 {
	t.Helper()
	var ext any
	if external > 0 {
		ext = external
	}
	id, err := database.InsertID(t.Context(), e.db, `
		INSERT INTO inbound_egresses (inbound_id, kind, target_external_id, sort_order, enabled, cred_seed,
			deployed, created_at, updated_at)
		VALUES (?,?,?,?,1,?,1,'t','t')`, inbound, kind, ext, sort, fmt.Sprintf("seed-%d-%d", inbound, sort))
	if err != nil {
		t.Fatal(err)
	}
	e.egresses[inbound] = append(e.egresses[inbound], id)
	return id
}

func (e *multiEnv) uris(t *testing.T) []string {
	t.Helper()
	res, err := e.svc.Build(t.Context(), e.user.SubToken, FormatBase64)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := base64.StdEncoding.DecodeString(string(res.Body))
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(raw)), "\n")
}

// 一个用户、两个入口、各 13 个出口 = 26 条节点,只占两个端口;凭据按出口派生、互不相同,
// 上游 SOCKS5 的认证一个字节都不进订阅。
func TestMultiEgressSubscriptionExpands(t *testing.T) {
	env := newMultiEnv(t)
	uris := env.uris(t)
	if len(uris) != 26 {
		t.Fatalf("节点数 = %d,期望 26", len(uris))
	}
	seen := map[string]bool{}
	ports := map[string]bool{}
	for _, u := range uris {
		if seen[u] {
			t.Fatalf("出现了重复的节点:%s", u)
		}
		seen[u] = true
		if strings.Contains(u, "upstream-secret") || strings.Contains(u, env.user.UUID) {
			t.Fatalf("订阅里出现了上游认证或用户的基础凭据:%s", u)
		}
		switch {
		case strings.Contains(u, ":24443"):
			ports["24443"] = true
		case strings.Contains(u, ":28443"):
			ports["28443"] = true
		default:
			t.Fatalf("端口不是两个入口之一:%s", u)
		}
	}
	if len(ports) != 2 {
		t.Fatalf("端口 = %v", ports)
	}
	// 第一条是 VLESS 入口的直连出口,凭据与节点那一侧派生的一致。
	want, err := singbox.DeriveEgressUser(singbox.User{Code: env.user.UserCode, UUID: env.user.UUID},
		singbox.ProtocolVLESSReality, env.vless, fmt.Sprintf("seed-%d-0", env.vless))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(uris[0], want.UUID) || !strings.Contains(uris[0], url0Name("家宽机-直连")) {
		t.Fatalf("第一条 = %s,期望派生 UUID %s、名字「家宽机-直连」", uris[0], want.UUID)
	}

	// sing-box 与 Clash 两种格式同样是 26 条。
	for _, f := range []Format{FormatSingBox, FormatClash} {
		res, err := env.svc.Build(t.Context(), env.user.SubToken, f)
		if err != nil {
			t.Fatal(err)
		}
		if res.NodeCount != 26 {
			t.Errorf("%s 节点数 = %d", f, res.NodeCount)
		}
		if strings.Contains(string(res.Body), "upstream-secret") {
			t.Errorf("%s 订阅里出现了上游认证", f)
		}
	}
}

// 外部代理换地址、换认证,订阅节点的凭据与名字一个字都不变;只有出口自己的名字与开关影响订阅。
func TestMultiEgressCredentialsSurviveUpstreamChange(t *testing.T) {
	env := newMultiEnv(t)
	before := env.uris(t)
	ext := externalproxy.NewStore(env.db, env.cipher)
	if _, err := ext.ReplaceDefinition(t.Context(), env.exts[0], externalproxy.ProtocolSOCKS, "198.51.100.20", 20000,
		externalproxy.Params{Username: "new", Password: "rotated"}, ""); err != nil {
		t.Fatal(err)
	}
	after := env.uris(t)
	if strings.Join(before, "\n") != strings.Join(after, "\n") {
		t.Fatal("外部代理换了地址与认证,订阅却变了")
	}

	// 停用一个出口:它在两个入口上的那一条(每个入口一条)只少这个入口的一条。
	if _, err := env.db.Exec(`UPDATE inbound_egresses SET enabled = 0 WHERE id = ?`, env.egresses[env.vless][3]); err != nil {
		t.Fatal(err)
	}
	if got := len(env.uris(t)); got != 25 {
		t.Fatalf("停用一个出口之后 = %d,期望 25", got)
	}
	// 还没生效的出口不进订阅(节点上还没有它的凭据)。
	if _, err := env.db.Exec(`UPDATE inbound_egresses SET deployed = 0 WHERE id = ?`, env.egresses[env.ss][5]); err != nil {
		t.Fatal(err)
	}
	if got := len(env.uris(t)); got != 24 {
		t.Fatalf("一个出口没生效之后 = %d,期望 24", got)
	}
	// 节点上仍是固定出口时(多出口还没下发)按原来的样子出一条。
	if _, err := env.db.Exec(`UPDATE node_inbounds SET deployed_egress_mode = 'FIXED' WHERE id = ?`, env.ss); err != nil {
		t.Fatal(err)
	}
	if got := len(env.uris(t)); got != 13 {
		t.Fatalf("SS 入口回到固定出口之后 = %d,期望 12 + 1", got)
	}
}

func TestEgressEntryName(t *testing.T) {
	cases := []struct {
		ep, in string
		e      EgressRef
		want   string
	}{
		{"香港01", "香港01", EgressRef{Name: "HKT"}, "HKT"},
		{"香港01-IPV6", "香港01", EgressRef{Name: "HKT"}, "HKT-IPV6"},
		{"备用地址", "香港01", EgressRef{Name: "HKT"}, "备用地址-HKT"},
		{"香港01", "香港01", EgressRef{TargetName: "家宽-01"}, "香港01-家宽-01"},
		{"香港01", "香港01", EgressRef{}, "香港01-出口"},
	}
	for _, c := range cases {
		if got := EgressEntryName(c.ep, c.in, c.e); got != c.want {
			t.Errorf("EgressEntryName(%q, %q, %+v) = %q,期望 %q", c.ep, c.in, c.e, got, c.want)
		}
	}
}

// url0Name 是分享链接里 #name 片段的写法(路径转义)。
func url0Name(name string) string { return url.PathEscape(name) }

// Trojan + REALITY 开多出口(v24 S3):把 VLESS 那个入口改成 Trojan,订阅照样按出口展开,
// trojan:// 的 password 是派生 UUID(与节点那一侧同一个函数),基础 UUID 不出现。
func TestTrojanMultiEgressSubscription(t *testing.T) {
	env := newMultiEnv(t)
	if _, err := env.db.Exec(`UPDATE node_inbounds SET protocol = 'TROJAN', deployed_protocol = 'TROJAN' WHERE id = ?`,
		env.vless); err != nil {
		t.Fatal(err)
	}
	uris := env.uris(t)
	var trojan []string
	for _, u := range uris {
		if strings.HasPrefix(u, "trojan://") {
			trojan = append(trojan, u)
		}
		if strings.Contains(u, env.user.UUID) || strings.Contains(u, "upstream-secret") {
			t.Fatalf("订阅里出现了基础 UUID 或上游认证:%s", u)
		}
	}
	if len(trojan) != 13 {
		t.Fatalf("Trojan 条目 %d,应为 13", len(trojan))
	}
	want, err := singbox.DeriveEgressUser(singbox.User{Code: env.user.UserCode, UUID: env.user.UUID},
		singbox.ProtocolTrojan, env.vless, fmt.Sprintf("seed-%d-0", env.vless))
	if err != nil {
		t.Fatal(err)
	}
	u0, err := url.Parse(trojan[0])
	if err != nil {
		t.Fatal(err)
	}
	if u0.User.Username() != want.UUID || u0.Query().Get("security") != "reality" {
		t.Fatalf("第一条 Trojan = %s,期望 password %s 且 security=reality", trojan[0], want.UUID)
	}
	for _, f := range []Format{FormatSingBox, FormatClash} {
		res, err := env.svc.Build(t.Context(), env.user.SubToken, f)
		if err != nil {
			t.Fatal(err)
		}
		if res.NodeCount != 26 || !strings.Contains(string(res.Body), want.UUID) {
			t.Errorf("%s:节点数 %d,或缺少派生凭据", f, res.NodeCount)
		}
	}
}

// 逐用户凭据的 Snell 开多出口(v24 S4):把 VLESS 那个入口改成 Snell。sing-box 那一份每个出口一条、userkey 是派生的;
// Clash 那一份只收 v6(mihomo 在 v5 上没有 userkey),v5 时 Snell 条目整个不进 Clash。
func TestSnellMultiEgressSubscription(t *testing.T) {
	for _, v := range []int{singbox.SnellVersion6, singbox.SnellVersion5} {
		env := newMultiEnv(t)
		psk, err := singbox.GenerateSnellKey()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := env.db.Exec(`UPDATE node_inbounds SET protocol = 'SNELL', deployed_protocol = 'SNELL',
			snell_version = ?, deployed_snell_version = ?, snell_psk_encrypted = ? WHERE id = ?`,
			v, v, env.encrypt(t, psk), env.vless); err != nil {
			t.Fatal(err)
		}
		want, err := singbox.DeriveEgressUser(singbox.User{Code: env.user.UserCode, SnellUserKey: env.user.SnellPassword},
			singbox.ProtocolSnell, env.vless, fmt.Sprintf("seed-%d-0", env.vless))
		if err != nil {
			t.Fatal(err)
		}
		sb, err := env.svc.Build(t.Context(), env.user.SubToken, FormatSingBox)
		if err != nil {
			t.Fatal(err)
		}
		body := string(sb.Body)
		if sb.NodeCount != 26 || !strings.Contains(body, want.SnellUserKey) || strings.Contains(body, env.user.SnellPassword) {
			t.Fatalf("v%d sing-box:节点数 %d,应带派生 userkey、不带基础 userkey", v, sb.NodeCount)
		}
		cl, err := env.svc.Build(t.Context(), env.user.SubToken, FormatClash)
		if err != nil {
			t.Fatal(err)
		}
		snellInClash := strings.Count(string(cl.Body), "type: snell")
		switch v {
		case singbox.SnellVersion6:
			if snellInClash != 13 || !strings.Contains(string(cl.Body), "userkey: "+want.SnellUserKey) {
				t.Fatalf("v6 Clash:snell 条目 %d,应为 13 且带派生 userkey", snellInClash)
			}
		default:
			if snellInClash != 0 || strings.Count(string(cl.Body), "type: ss") != 13 {
				t.Fatalf("v5 不进 Clash:snell 条目 %d", snellInClash)
			}
		}
	}
}
