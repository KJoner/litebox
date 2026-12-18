package node

import (
	"errors"
	"strings"
	"testing"

	"github.com/litebox/litebox/internal/applyintent"
	"github.com/litebox/litebox/internal/singbox"
)

func newAnyTLSInbound(t *testing.T, store *Store, nodeID int64, mode string, port int) *Inbound {
	t.Helper()
	in, err := store.CreateInbound(t.Context(), nodeID, InboundParams{
		DisplayName: "AnyTLS", Protocol: string(singbox.ProtocolAnyTLS), ListenPort: port,
		TLSMode: mode, TLSServerName: "cdn.example.com",
	})
	if err != nil {
		t.Fatalf("新建 AnyTLS 入口: %v", err)
	}
	return in
}

// 自签模式:新建时由面板生成证书;编辑时不传证书就保持那一张(私钥从不回显,表单上那一栏永远是空的),
// 只有显式要求重新生成才换;漏传 tls_mode 不会把它悄悄改成 REALITY。
func TestAnyTLSSelfSignedLifecycle(t *testing.T) {
	store, _ := newTestStore(t)
	n := mustCreateNode(t, store)
	in := newAnyTLSInbound(t, store, n.ID, "SELF_SIGNED", 25443)
	if in.TLSMode != "SELF_SIGNED" || in.TLSCertPEM == "" || in.TLSKeyPEM == "" || len(in.TLSCertFingerprint) != 64 ||
		in.TLSCertNotAfter == "" || in.RealityDest != "" {
		t.Fatalf("新建的自签入口 = mode %q fp %q notAfter %q dest %q", in.TLSMode, in.TLSCertFingerprint,
			in.TLSCertNotAfter, in.RealityDest)
	}
	fp := in.TLSCertFingerprint

	p := inboundParamsOf(in)
	p.DisplayName = "AnyTLS 改名"
	got, effect, err := store.UpdateInbound(t.Context(), in.ID, p)
	if err != nil {
		t.Fatal(err)
	}
	if got.TLSCertFingerprint != fp || got.TLSKeyPEM != in.TLSKeyPEM || effect.NeedsDeploy {
		t.Fatalf("只改名字却换了证书或要求下发:fp %q → %q,needs_deploy %v", fp, got.TLSCertFingerprint, effect.NeedsDeploy)
	}

	p = inboundParamsOf(got)
	p.TLSMode = ""
	if got, _, err = store.UpdateInbound(t.Context(), in.ID, p); err != nil || got.TLSMode != "SELF_SIGNED" {
		t.Fatalf("漏传 tls_mode 后模式 = %q(%v),应当保持 SELF_SIGNED", got.TLSMode, err)
	}

	p = inboundParamsOf(got)
	p.TLSRegenerate = true
	got, effect, err = store.UpdateInbound(t.Context(), in.ID, p)
	if err != nil {
		t.Fatal(err)
	}
	if got.TLSCertFingerprint == fp || !effect.NeedsDeploy || !strings.Contains(strings.Join(effect.Changes, ";"), "TLS 证书已更换") {
		t.Fatalf("重新生成之后:fp %q,needs_deploy %v,changes %v", got.TLSCertFingerprint, effect.NeedsDeploy, effect.Changes)
	}
}

// 正式证书模式:不上传证书拒绝;拿面板自签的证书冒充正式证书拒绝(客户端按 CA 校验,用户连不上)。
func TestAnyTLSCertModeRejectsUntrusted(t *testing.T) {
	store, _ := newTestStore(t)
	n := mustCreateNode(t, store)
	if _, err := store.CreateInbound(t.Context(), n.ID, InboundParams{
		DisplayName: "AnyTLS", Protocol: "ANYTLS", ListenPort: 25443, TLSMode: "CERT", TLSServerName: "cdn.example.com",
	}); !errors.Is(err, singbox.ErrBadCert) {
		t.Fatalf("正式证书模式没有证书时应当拒绝:%v", err)
	}
	cert, key, err := singbox.GenerateSelfSignedCert("cdn.example.com")
	if err != nil {
		t.Fatal(err)
	}
	_, err = store.CreateInbound(t.Context(), n.ID, InboundParams{
		DisplayName: "AnyTLS", Protocol: "ANYTLS", ListenPort: 25443, TLSMode: "CERT", TLSServerName: "cdn.example.com",
		TLSCertPEM: cert, TLSKeyPEM: key,
	})
	if !errors.Is(err, singbox.ErrBadCert) || !strings.Contains(err.Error(), "自签证书") {
		t.Fatalf("不被信任的证书应当拒绝并指到自签模式:%v", err)
	}
}

// 证书模式切到 REALITY 要先实测握手目标(证书模式下握手目标是空的,从没测过);从 VLESS 切过来不必再测。
func TestAnyTLSSwitchToRealityNeedsHandshake(t *testing.T) {
	store, _ := newTestStore(t)
	n := mustCreateNode(t, store)
	in := newAnyTLSInbound(t, store, n.ID, "SELF_SIGNED", 25443)
	p := inboundParamsOf(in)
	p.TLSMode = "REALITY"
	p.RealityDest = "www.example.com"
	if _, _, err := store.UpdateInbound(t.Context(), in.ID, p); err == nil || !strings.Contains(err.Error(), "握手目标") {
		t.Fatalf("证书模式切到 REALITY 没有被拦:%v", err)
	}

	vless := only(t, n)
	if vless.HandshakeCheckedAt == nil {
		if _, err := store.db.Exec(`UPDATE node_inbounds SET handshake_checked_at = '2026-12-18T00:00:00Z' WHERE id = ?`, vless.ID); err != nil {
			t.Fatal(err)
		}
		vless = mustInbound(t, store, vless.ID)
	}
	p = inboundParamsOf(vless)
	p.Protocol, p.TLSMode = "ANYTLS", "REALITY"
	got, _, err := store.UpdateInbound(t.Context(), vless.ID, p)
	if err != nil || got.Protocol != singbox.ProtocolAnyTLS || !got.RealityTLS() || got.TLSCertPEM != "" {
		t.Fatalf("VLESS 切到 REALITY 模式的 AnyTLS:%+v / %v", got, err)
	}
}

// AnyTLS 当链式落地:证书模式下发起方固定落地【正在生效】的那张证书的公钥;落地上多一行链路凭据,password 相同。
func TestAnyTLSLandsChainWithPinnedCert(t *testing.T) {
	svc, host, landing := chainPair(t)
	ctx := t.Context()
	lin, hin := only(t, landing), only(t, host)
	p := inboundParamsOf(lin)
	p.Protocol, p.TLSMode, p.TLSServerName = "ANYTLS", "SELF_SIGNED", "cdn.example.com"
	if _, _, err := svc.store.UpdateInbound(ctx, lin.ID, p); err != nil {
		t.Fatal(err)
	}
	markDeployedWithCurrent(t, svc, landing.ID)
	lin = mustInbound(t, svc.store, lin.ID)
	if lin.DeployedTLSMode != "SELF_SIGNED" || lin.DeployedTLSCertPEM != lin.TLSCertPEM {
		t.Fatalf("部署之后 deployed_tls_* 没写:%q", lin.DeployedTLSMode)
	}
	if err := svc.store.SetChain(ctx, hin.ID, ChainTargetInbound, lin.ID); err != nil {
		t.Fatalf("AnyTLS 落地应当可以链:%v", err)
	}
	code := chainCodeOf(t, svc, hin.ID)

	land, err := svc.desiredConfig(ctx, landing.ID)
	if err != nil {
		t.Fatal(err)
	}
	var chainPW string
	for _, u := range land.Config.Inbounds[0].Users {
		if u.Name == code {
			chainPW = u.Password
		}
	}
	hostCfg, err := svc.desiredConfig(ctx, host.ID)
	if err != nil {
		t.Fatal(err)
	}
	var out *singbox.Outbound
	for i := range hostCfg.Config.Outbounds {
		if hostCfg.Config.Outbounds[i].Type == "anytls" {
			out = &hostCfg.Config.Outbounds[i]
		}
	}
	pin, _ := singbox.CertPublicKeySHA256(lin.TLSCertPEM)
	if out == nil || chainPW == "" || out.Password != chainPW || out.TLS == nil || out.TLS.Insecure ||
		len(out.TLS.CertificatePublicKeySHA256) != 1 || out.TLS.CertificatePublicKeySHA256[0] != pin {
		t.Fatalf("落地链路凭据 %q,发起方出站 %+v", chainPW, out)
	}
}

func mustCreateNode(t *testing.T, store *Store) *Node {
	t.Helper()
	n, err := store.Create(t.Context(), defaultCreateParams())
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// 切到不用 REALITY 的模式时握手目标留在库里:下发之前节点上跑的还是 REALITY,订阅与链到它的发起方都还要用它。
func TestAnyTLSModeSwitchKeepsRealityDestUntilDeployed(t *testing.T) {
	store, _ := newTestStore(t)
	n := mustCreateNode(t, store)
	vless := only(t, n)
	if vless.RealityDest == "" {
		t.Fatal("夹具里的 VLESS 入口没有握手目标")
	}
	p := inboundParamsOf(vless)
	p.Protocol, p.TLSMode, p.TLSServerName = "ANYTLS", "SELF_SIGNED", "cdn.example.com"
	got, _, err := store.UpdateInbound(t.Context(), vless.ID, p)
	if err != nil {
		t.Fatal(err)
	}
	if got.RealityDest != vless.RealityDest || got.RealityDestPort != vless.RealityDestPort || got.TLSCertPEM == "" {
		t.Fatalf("切到自签之后握手目标 %q:%d(原来 %q:%d),证书 %v", got.RealityDest, got.RealityDestPort,
			vless.RealityDest, vless.RealityDestPort, got.TLSCertPEM != "")
	}
}

// fullchain 与私钥合在一起的 .pem 贴进证书栏:拒绝并说清楚,私钥绝不明文进库;
// 私钥栏里混着证书时只留私钥那一块。
func TestAnyTLSCertFieldRejectsPrivateKey(t *testing.T) {
	store, _ := newTestStore(t)
	n := mustCreateNode(t, store)
	cert, key, err := singbox.GenerateSelfSignedCert("cdn.example.com")
	if err != nil {
		t.Fatal(err)
	}
	_, err = store.CreateInbound(t.Context(), n.ID, InboundParams{
		DisplayName: "AnyTLS", Protocol: "ANYTLS", ListenPort: 25443, TLSMode: "SELF_SIGNED", TLSServerName: "cdn.example.com",
		TLSCertPEM: cert + key, TLSKeyPEM: key,
	})
	if !errors.Is(err, singbox.ErrBadCert) || !strings.Contains(err.Error(), "私钥") {
		t.Fatalf("证书栏里混进私钥应当拒绝:%v", err)
	}
	in, err := store.CreateInbound(t.Context(), n.ID, InboundParams{
		DisplayName: "AnyTLS", Protocol: "ANYTLS", ListenPort: 25443, TLSMode: "SELF_SIGNED", TLSServerName: "cdn.example.com",
		TLSCertPEM: "这是我的证书\n" + cert, TLSKeyPEM: cert + key,
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(in.TLSCertPEM, "PRIVATE KEY") || strings.Contains(in.TLSCertPEM, "这是") ||
		strings.Contains(in.TLSKeyPEM, "CERTIFICATE") || !strings.Contains(in.TLSKeyPEM, "PRIVATE KEY") {
		t.Fatalf("存下来的证书 / 私钥没有清干净:\n%s\n%s", in.TLSCertPEM, in.TLSKeyPEM)
	}
}

// 接口上传小写的协议名、不带 tls_mode:仍然保持原来的模式,不落回 REALITY。
func TestAnyTLSLowercaseProtocolKeepsMode(t *testing.T) {
	store, _ := newTestStore(t)
	n := mustCreateNode(t, store)
	in := newAnyTLSInbound(t, store, n.ID, "SELF_SIGNED", 25443)
	p := inboundParamsOf(in)
	p.Protocol, p.TLSMode = "anytls", ""
	got, _, err := store.UpdateInbound(t.Context(), in.ID, p)
	if err != nil || got.TLSMode != "SELF_SIGNED" || got.TLSCertFingerprint != in.TLSCertFingerprint {
		t.Fatalf("小写协议名之后模式 = %q、指纹变了 %v(%v)", got.TLSMode, got.TLSCertFingerprint != in.TLSCertFingerprint, err)
	}
}

// 落地下发成功之后,叫醒已经排在队列里的发起方(它们多半被「落地未同步」拦进了退避);
// 没排着的不新排,回滚过(BLOCKED)的不碰。
func TestDeploySuccessWakesQueuedChainSources(t *testing.T) {
	svc, host, landing := chainPair(t)
	ctx := t.Context()
	lin, hin := only(t, landing), only(t, host)
	if err := svc.store.SetChain(ctx, hin.ID, ChainTargetInbound, lin.ID); err != nil {
		t.Fatal(err)
	}
	trig := &recordingNodeTrigger{}
	svc.trigger = trig
	deployed := []DeployedInbound{{ID: lin.ID}}

	svc.wakeQueuedDependents(ctx, landing.ID, deployed)
	if len(trig.dirty) != 0 {
		t.Fatalf("发起方没排在队列里却被叫醒了:%v", trig.dirty)
	}

	if err := applyintent.Record(ctx, svc.store.db, applyintent.SingBox, host.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.store.db.ExecContext(ctx, `UPDATE apply_queue SET state = 'RETRY', next_attempt_at = '2099-01-01T00:00:00Z'
		 WHERE node_id = ?`, host.ID); err != nil {
		t.Fatal(err)
	}
	svc.wakeQueuedDependents(ctx, landing.ID, deployed)
	if len(trig.dirty) != 1 || trig.dirty[0] != host.ID {
		t.Fatalf("退避中的发起方应当被叫醒:%v", trig.dirty)
	}

	trig.dirty = nil
	if _, err := svc.store.db.ExecContext(ctx, `UPDATE apply_queue SET state = 'BLOCKED' WHERE node_id = ?`, host.ID); err != nil {
		t.Fatal(err)
	}
	svc.wakeQueuedDependents(ctx, landing.ID, deployed)
	if len(trig.dirty) != 0 {
		t.Fatalf("回滚过的(BLOCKED)不该自动叫醒:%v", trig.dirty)
	}
}
