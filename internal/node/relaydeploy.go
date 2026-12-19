package node

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/litebox/litebox/internal/applyintent"
	"github.com/litebox/litebox/internal/chaingraph"
	"github.com/litebox/litebox/internal/deployment"
	"github.com/litebox/litebox/internal/externalproxy"
	"github.com/litebox/litebox/internal/nginx"
	"github.com/litebox/litebox/internal/relay"
	"github.com/litebox/litebox/internal/singbox"
	"github.com/litebox/litebox/internal/sshx"
)

// RelayProvider 返回某台中转主机上要下发的转发规则。由 relay.Store 实现。
type RelayProvider interface {
	EnabledForNode(ctx context.Context, nodeID int64) ([]*relay.Relay, error)
}

// DeployRelays 把这台机器上的转发规则渲染成 nginx 配置并下发。
//
// 与 Deploy 是两条独立的路径:那边重启 sing-box、踢掉全部在线连接,
// 这边只 reload nginx。合成一条的话,每改一个用户都会把这台机器上
// 全部中转线路白 reload 一遍 —— 而用户变更根本不改转发规则的任何一个字。
func (s *Service) DeployRelays(ctx context.Context, nodeID int64) (deployment.Result, error) {
	n, err := s.store.Get(ctx, nodeID)
	if err != nil {
		return deployment.Result{}, err
	}
	if n.Status == StatusDisabled {
		return deployment.Result{}, fmt.Errorf("节点 %s 已禁用,不能下发中转配置", n.Name)
	}
	if s.relays == nil {
		return deployment.Result{}, errors.New("未配置转发规则来源")
	}

	all, err := s.relays.EnabledForNode(ctx, nodeID)
	if err != nil {
		return deployment.Result{}, err
	}
	// 只渲染 nginx 引擎的规则:realm 的那些由 DeployRealm 各下各的。
	rules := relay.ByEngine(all, relay.EngineNginx)

	req := deployment.RelayRequest{
		NodeID:   nodeID,
		Revision: time.Now().UTC().Unix(),
	}

	// 一条启用的规则都没有:直接进事务,由它去停服务。
	// 这时不去装 nginx —— 一台从来没配过转发的机器不该因为"点了一下下发"
	// 就被装上一个包。
	if len(rules) == 0 {
		result, deployErr := s.deployer.DeployRelays(ctx, req)
		s.saveRelayRecord(ctx, nodeID, result)
		return result, deployErr
	}

	// nginx 与 stream 模块必须在渲染之前确认。实测下来「装了 nginx 但没有
	// stream 模块」在 Debian 12 与 Alpine 上都是**默认情况**,而两边的报错
	// 都是同一句 unknown directive "stream",没有提到缺哪个包。
	var facts NginxFacts
	if err := s.pool.Do(ctx, nodeID, func(client *sshx.Client) error {
		var err error
		facts, err = EnsureNginx(ctx, client)
		return err
	}); err != nil {
		return deployment.Result{}, err
	}
	req.NginxBinary = facts.BinaryPath

	cfg := nginx.Config{
		LoadModule:        facts.LoadModuleLine(),
		WorkerConnections: nginx.WorkerConnectionsFor(n.MemTotalMB),
		ErrorLogPath:      s.layout.NginxErrorLog,
		PIDPath:           s.layout.NginxPIDPath,
	}
	for _, r := range rules {
		server, probe, err := s.relayServer(ctx, n, r)
		switch {
		case errors.Is(err, ErrNotFound):
			// 落地已经被删掉了。跳过这一条,不让它拖垮整台机器的下发 ——
			// 它此刻已经从 user_effective_relays 里消失(视图是 INNER JOIN),
			// 没有任何用户还能在订阅里看到它,而继续把流量转到一个
			// 已经不存在的落地毫无意义。
			s.logger.Warn("中转线路的落地已不存在,本次不渲染这条规则",
				"node_id", nodeID, "relay", r.DisplayName)
			continue
		case err != nil:
			// 落地还在、但参数解析不出来时**整份配置不下发**。
			//
			// 与订阅"单个节点转不出条目就跳过"相反:那边跳过一条只是少一个
			// 可选线路,而这边跳过一条等于悄悄把它从 nginx 上撤掉 ——
			// 用户手上那份订阅里的地址还在,连过去却没人监听了。
			return deployment.Result{}, fmt.Errorf("线路「%s」:%w", r.DisplayName, err)
		}
		cfg.Servers = append(cfg.Servers, server)
		req.Probes = append(req.Probes, probe)
	}

	// 规则都在、但落地全被删了:这时与"一条规则都没有"是同一种情形。
	// 渲染一份没有 server 块的 stream{} 会让 nginx 起不来,
	// 而那会报成"部署失败",掩盖掉真正的原因。
	if len(cfg.Servers) == 0 {
		result, deployErr := s.deployer.DeployRelays(ctx, req)
		s.saveRelayRecord(ctx, nodeID, result)
		return result, deployErr
	}

	text, err := nginx.Render(cfg)
	if err != nil {
		return deployment.Result{}, err
	}
	req.ConfigText = text

	result, deployErr := s.deployer.DeployRelays(ctx, req)
	logDeployResult(s.logger, nodeID, result, deployErr)
	s.saveRelayRecord(ctx, nodeID, result)
	return result, deployErr
}

func (s *Service) saveRelayRecord(ctx context.Context, nodeID int64, result deployment.Result) {
	if s.deployStore == nil {
		return
	}
	// 与 Service.Deploy 的收尾同一条道理:DeployRelays 一返回,那台机器上的
	// nginx 状态就已经定了,记录它与"谁还在等这个响应"没有关系。
	if _, err := s.deployStore.Save(context.WithoutCancel(ctx), result); err != nil {
		s.logger.Error("保存中转下发记录失败", "node_id", nodeID, "error", err)
	}
}

// relayServer 把一条规则解析成 nginx 的 server 块与它的拨测参数。
func (s *Service) relayServer(
	ctx context.Context, host *Node, r *relay.Relay,
) (nginx.Server, deployment.RelayProbe, error) {
	server := nginx.Server{
		// 注释只为了让打开那份文件的人看懂这个端口通向哪里。
		// 里面的换行由渲染层剥掉 —— nginx 的注释到行尾为止。
		Comment:    fmt.Sprintf("%s -> %s", r.DisplayName, r.TargetName),
		ListenPort: r.ListenPort,
		UDPTimeout: nginx.UDPTimeoutFor(host.MemTotalMB),
		// 两种协议都要转发 UDP:VLESS 与 SS2022 的 UDP 都走同一个端口,
		// 不开的话 QUIC 与游戏流量静默走不通,而网页一切正常。
		UDP: true,
	}
	targetHost, targetPort, probe, err := s.relayTarget(ctx, r)
	if err != nil {
		return server, probe, err
	}
	server.TargetHost, server.TargetPort = targetHost, targetPort
	return server, probeOnHost(host, probe), nil
}

// probeOnHost 按【跑拨测的那台机器】再收一次:探测客户端用的是中转机上的 sing-box,它装的可能还是没编进
// WireGuard 的那一份。那时拨测测不了不是转发的错,记跳过并写明怎么才能测,不回滚一份正确的转发。
func probeOnHost(host *Node, probe deployment.RelayProbe) deployment.RelayProbe {
	if probe.Outbound["type"] == "wireguard" && !ProtocolSupported(host.SingBoxVersion, host.BuildTags, singbox.ProtocolWireGuard) {
		probe.Outbound = nil
		probe.SkipReason = "这台中转机上的 sing-box 没有编进 WireGuard,拨测客户端跑不起来;重新安装 sing-box 之后才能拨测"
	}
	return probe
}

// relayTarget 解析一条规则的落地地址、公网端口与拨测参数。
//
// nginx 与 realm 共用:落地是什么、拨测怎么构造,与搬字节的程序无关。
// 各写一遍的话,加一种落地要改两处,而漏掉一处的表现是
// 「nginx 那条能用、realm 那条渲染失败」。
//
// v23.3 起落地可以是另一条转发规则,地址也精确到选定的那一条:要拨的地址取这条规则自己的下一跳(选定的地址条目、
// 默认地址或兼容快照),拨测参数取沿转发级联走到的第一个代理入口(认证终点)。两件事分开解析 ——
// 地址池重排、认证终点改协议,都不会让另一件事悄悄变掉。引用失效时整份配置不下发,**不回落到任何别的地址**。
func (s *Service) relayTarget(
	ctx context.Context, r *relay.Relay,
) (string, int, deployment.RelayProbe, error) {
	probe := deployment.RelayProbe{Name: r.DisplayName, ListenPort: r.ListenPort}

	switch r.TargetKind {
	case relay.TargetExternal:
		target, err := s.externalRelayTarget(ctx, r.TargetExternalID)
		if err != nil {
			return "", 0, probe, err
		}
		probe.Outbound, probe.SkipReason = externalProbeOutbound(target, r.ListenPort)
		return target.Server, target.Port, probe, nil

	case relay.TargetAddress:
		// 面板不知道那个地址背后跑的是什么协议,拨测结构性地做不了。
		// 记 SKIPPED 并写明:报成功等于对一份没验证过的配置说验证过了,
		// 判失败又会把一条完全正确的转发回滚掉。
		probe.SkipReason = fmt.Sprintf("落地是指定地址 %s:%d,面板不知道它背后的协议,无法拨测",
			r.TargetHost, r.TargetPort)
		return r.TargetHost, r.TargetPort, probe, nil

	case relay.TargetInbound, relay.TargetRelay:
		hop := relayHop(r)
		first, err := chaingraph.Load(ctx, s.store.db, hop.To)
		if errors.Is(err, chaingraph.ErrNotFound) {
			// 落地已经被删掉了:交给调用方跳过这一条(它此刻已经从 user_effective_relays 里消失)。
			return "", 0, probe, fmt.Errorf("%w: %s", ErrNotFound, hop.To.Key())
		}
		if err != nil {
			return "", 0, probe, err
		}
		// **落地的公网端口,不是它 sing-box 的监听端口。**
		// 中转机是从公网连落地的,与客户端直连落地走的是同一个号码。
		dial, err := chaingraph.ResolveDial(ctx, s.store.db, first, hop.Addr)
		if err != nil {
			return "", 0, probe, err
		}
		probe.Outbound, probe.SkipReason, err = s.relayProbe(ctx, hop, r.ListenPort)
		if err != nil {
			return "", 0, probe, err
		}
		return dial.Host, dial.Port, probe, nil
	}
	return "", 0, probe, fmt.Errorf("未知的落地去向 %q", r.TargetKind)
}

// relayHop 把一条规则存下来的去向拼成 chaingraph.Hop。
func relayHop(r *relay.Relay) *chaingraph.Hop {
	switch r.TargetKind {
	case relay.TargetInbound:
		return &chaingraph.Hop{To: chaingraph.Ref{Kind: chaingraph.KindSingBox, ID: r.TargetInboundID}, Addr: r.TargetAddr}
	case relay.TargetRelay:
		return &chaingraph.Hop{To: chaingraph.Ref{Kind: chaingraph.KindNginx, ID: r.TargetRelayID}, Addr: r.TargetAddr}
	case relay.TargetExternal:
		return &chaingraph.Hop{To: chaingraph.Ref{Kind: chaingraph.KindExternal, ID: r.TargetExternalID}}
	}
	return &chaingraph.Hop{To: chaingraph.Ref{Kind: chaingraph.KindAddress}, Host: r.TargetHost, Port: r.TargetPort}
}

// relayProbe 沿转发级联走到认证终点,用它的参数构造探测出站(server 指向本机这条规则的监听端口)。
// 测不了的情形(终点是指定地址、下游转发还没下发、落地没部署过、没有用户、协议这一版没打通)
// 返回原因,不判失败也不报成功。
func (s *Service) relayProbe(ctx context.Context, hop *chaingraph.Hop, listenPort int) (map[string]any, string, error) {
	path, err := chaingraph.Walk(ctx, s.store.db, hop)
	if err != nil {
		return nil, "", err
	}
	if path.Loop {
		return nil, "这条转发的下游成环了(" + describeSteps(path) + "),无法拨测", nil
	}
	for _, st := range path.Steps {
		if st.Missing {
			return nil, "转发路径断了(" + describeSteps(path) + "),无法拨测", nil
		}
	}
	if path.UnknownBackend || path.Auth == nil {
		return nil, "沿转发走到的终点是指定地址,面板不知道它背后的协议,无法拨测(" + describeSteps(path) + ")", nil
	}
	for _, st := range path.Transparent {
		e := st.Entry
		if !e.Enabled {
			return nil, fmt.Sprintf("下游转发「%s / %s」已停用,这一次没有拨测", e.NodeName, e.Name), nil
		}
		kind := applyintent.Relays
		if e.Kind == chaingraph.KindRealm {
			kind = applyintent.Realm
		}
		if pending, _ := s.applyPending(ctx, e.NodeID, kind); pending {
			// 下游那条还没下发,这时拨测只会撞上它的旧配置 —— 判失败会把这一条完全正确的转发回滚掉。
			return nil, fmt.Sprintf("下游转发「%s / %s」还有没下发的改动,这一次没有拨测", e.NodeName, e.Name), nil
		}
	}
	if path.Auth.Ref.Kind == chaingraph.KindExternal {
		target, err := s.externalRelayTarget(ctx, path.Auth.Ref.ID)
		if err != nil {
			return nil, "", err
		}
		out, reason := externalProbeOutbound(target, listenPort)
		return out, reason, nil
	}
	target, deployed, err := s.store.chainInboundTarget(ctx, path.Auth.Ref.ID)
	if err != nil {
		return nil, "", err
	}
	// 落地还没部署过:转发照常渲染(它只需要地址与公网端口),但拨测做不了 ——
	// 那台机器上还没有 sing-box 在听。记下原因而不是判失败。
	if !deployed {
		return nil, fmt.Sprintf("落地「%s」尚未成功部署过,无法拨测", target.DisplayName), nil
	}
	return s.probeOutboundForNode(ctx, target, listenPort)
}

// probeOutboundForNode 用落地节点上的一个真实用户凭据构造探测出站。
//
// 取的是 deployed_* 参数,与订阅同一条道理:改协议到部署成功之间的窗口里,
// 按期望值构造会让探测用一套还没生效的参数去连落地,拨测失败、
// 中转配置被回滚 —— 而中转这边什么都没做错。
func (s *Service) probeOutboundForNode(
	ctx context.Context, target *ChainInboundTarget, listenPort int,
) (map[string]any, string, error) {
	user, skip, err := s.relayProbeUser(ctx, target)
	if err != nil || skip != "" {
		return nil, skip, err
	}
	// 落地是多出口入口(v23.5):节点上只认按出口派生的凭据,基础凭据连不上。挑一个已生效的出口
	// (直连优先,拨测只验转发这一段,不让上游代理的状态掺进来)派生一份。
	seed, egressName, slot, multi, err := s.store.probeEgress(ctx, target.ID)
	if err != nil {
		return nil, "", err
	}
	if multi {
		if seed == "" {
			return nil, fmt.Sprintf("落地「%s」是多出口入口,但没有已生效的出口,无法拨测", target.DisplayName), nil
		}
		if user, err = singbox.DeriveEgressUser(user, target.Protocol, target.ID, seed); err != nil {
			return nil, fmt.Sprintf("落地「%s」的出口「%s」派生不出拨测凭据:%v", target.DisplayName, egressName, err), nil
		}
		user.WGSlot = slot
	}
	return relayProbeOutbound(target, user, listenPort)
}

// relayProbeUser 挑经转发拨测用的凭据:别的协议借落地上的一个真实用户,WireGuard 用落地自带的拨测 peer ——
// 借用户的密钥会把他正在用的那条连接顶掉(见 singbox.WGProbeCode)。第二个返回值非空表示测不了,写的是原因。
func (s *Service) relayProbeUser(ctx context.Context, target *ChainInboundTarget) (singbox.User, string, error) {
	if target.Protocol == singbox.ProtocolWireGuard {
		in, err := s.store.GetInbound(ctx, target.ID)
		if err != nil {
			return singbox.User{}, "", err
		}
		// 拨测 peer 的密钥由入口私钥派生:换过密钥而落地还没下发时,节点上认的是旧的那一份,现在这把算出来的连不上。
		if in.WGPublicKey != target.WGPublicKey {
			return singbox.User{}, fmt.Sprintf("落地「%s」换过 WireGuard 密钥、还没下发,这一次没有拨测", target.DisplayName), nil
		}
		u, err := singbox.WGProbeUser(in.WGPrivateKey)
		return u, "", err
	}
	if s.users == nil {
		return singbox.User{}, "面板未配置用户来源", nil
	}
	users, err := s.users.UsersForInbound(ctx, target.ID)
	if err != nil {
		return singbox.User{}, "", err
	}
	if len(users) == 0 {
		// 不判失败:这台中转机的转发配置本身是对的。但要说清原因 ——
		// 一句"跳过"会被读成"没什么事",而"落地上一个用户都没有"是要处理的。
		return singbox.User{}, fmt.Sprintf("落地「%s」上没有任何用户,无法拨测", target.DisplayName), nil
	}
	return users[0], "", nil
}

// probeEgress 回答落地入站此刻在节点上是不是多出口,是的话给出拨测用的那个出口的种子、名字与隧道地址槽位。
// 判据用已生效的模式与已生效的出口:拨测打的是节点上此刻那份配置。
func (s *Store) probeEgress(ctx context.Context, inboundID int64) (seed, name string, slot int, multi bool, err error) {
	var mode string
	if err = s.db.QueryRowContext(ctx, `SELECT deployed_egress_mode FROM node_inbounds WHERE id = ?`, inboundID).Scan(&mode); err != nil {
		return "", "", 0, false, fmt.Errorf("读取落地入站 %d 的出口模式: %w", inboundID, err)
	}
	if singbox.EgressMode(mode) != singbox.EgressMulti {
		return "", "", 0, false, nil
	}
	err = s.db.QueryRowContext(ctx, `
		SELECT cred_seed, display_name, wg_slot FROM inbound_egresses
		 WHERE inbound_id = ? AND enabled = 1 AND deployed = 1
		 ORDER BY CASE WHEN kind = 'DIRECT' THEN 0 ELSE 1 END, sort_order, id
		 LIMIT 1`, inboundID).Scan(&seed, &name, &slot)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", 0, true, nil
	}
	if err != nil {
		return "", "", 0, true, fmt.Errorf("读取落地入站 %d 的出口: %w", inboundID, err)
	}
	return seed, name, slot, true, nil
}

// relayProbeOutbound 按落地协议生成探测出站,server 指向本机的转发端口。
//
// 出站由 singbox.ClientOutbound 按落地的真实协议构造(与部署拨测、链式出站同一个函数)。原来这里只分 SS 与
// 「其余」,其余一律按 VLESS 拼 —— 落地是 Trojan 或 Snell 时探测出站说的是另一种协议,拨测必然失败,
// 一条完全正确的转发被回滚掉,而报错只说「经代理未取到 HTTP 响应」。Snell 这一版的转发拨测没有打通,
// 如实记成测不了,不拿一份错的出站去冒充。
func relayProbeOutbound(
	target *ChainInboundTarget, user singbox.User, listenPort int,
) (map[string]any, string, error) {
	if target.Protocol == singbox.ProtocolSnell {
		return nil, fmt.Sprintf("落地「%s」是 %s,经转发的拨测这一版没有打通,这一次没有拨测它",
			target.DisplayName, target.Protocol.Label()), nil
	}
	// 连本机的转发监听端口,走的是与真实用户完全相同的那条转发。是 listen_port 而不是公网端口:
	// 探测客户端跑在这台机器上,NAT 映射的那个号码在本机的回环上没有任何东西监听。
	// 协议参数由 singbox.ClientOutbound 一处构建(与部署拨测、链式出站同一个函数)。
	c, err := singbox.SelfClient(target.inboundParams(), target.RealityPublicKey, user, "127.0.0.1", listenPort)
	if err != nil {
		return nil, "", fmt.Errorf("探测客户端:%w", err)
	}
	out, err := singbox.ClientOutbound(c, "probe-out")
	if err != nil {
		return nil, "", fmt.Errorf("探测客户端:%w", err)
	}
	m, err := out.AsMap()
	return m, "", err
}

// externalRelayTarget 读出外部代理的转发目标。
//
// 与 chainExternalTarget 不同:那边要构造 sing-box 出站,所以非 Shadowsocks
// 直接拒绝;而 nginx 透传**不理解协议**,把字节搬过去就行 ——
// 拒绝一条完全能转发的线路只是我们自己的限制。
func (s *Service) externalRelayTarget(
	ctx context.Context, id int64,
) (*ChainExternalTarget, error) {
	var t ChainExternalTarget
	var paramsEnc, protocol string
	err := s.store.db.QueryRowContext(ctx, `
		SELECT id, display_name, protocol, server, port, params_encrypted
		  FROM external_proxies WHERE id = ? AND deleted_at IS NULL`, id).Scan(
		&t.ID, &t.DisplayName, &protocol, &t.Server, &t.Port, &paramsEnc)
	if err != nil {
		return nil, fmt.Errorf("读取外部代理 id=%d: %w", id, err)
	}
	t.Protocol = externalproxy.Protocol(protocol)
	if paramsEnc != "" {
		raw, err := s.store.cipher.Decrypt(paramsEnc)
		if err != nil {
			return nil, fmt.Errorf("解密外部代理 %s 的参数: %w", t.DisplayName, err)
		}
		if t.Params, err = externalproxy.ParseParams(raw); err != nil {
			return nil, fmt.Errorf("外部代理 %s: %w", t.DisplayName, err)
		}
	}
	return &t, nil
}

// externalProbeOutbound 为外部代理构造探测出站。
//
// 拨测客户端跑在中转机上,而那台机器上的 sing-box 不含 QUIC ——
// 落地是 Hysteria2 / TUIC 时拨不了,返回 nil 并说明原因。
// 那条转发规则照常下发(nginx 不理解协议),只是这一次部署没有验证过它,
// **这一点必须写进部署记录**:报成功等于对一份没验证过的配置说验证过了。
//
// 出站的形状走 externalproxy.SingBoxOutbound,与订阅、链式出口同一处实现:
// 手工在这里拼一份的话,拨测测的就不是用户真正会走的那套参数,
// 而给一份错配置发绿灯比不拨测更坏。
func externalProbeOutbound(target *ChainExternalTarget, listenPort int) (map[string]any, string) {
	if !target.Protocol.DialableByNode() {
		return nil, fmt.Sprintf(
			"落地是 %s 外部代理,节点上的 sing-box 不含 QUIC 支持,这一次没有拨测它",
			target.Protocol.Label())
	}
	// 先按【落地的真实地址】构造,再把连接目标换成本机的转发端口。
	// 顺序不能反:没写 sni 的线路要靠服务器地址回填 server_name,
	// 而拿 127.0.0.1 去回填,握手会用一个落地那边根本不认的名字 ——
	// 表现是拨测失败、一份完全正确的转发被回滚掉。
	out, err := externalproxy.SingBoxOutbound(
		"probe-out", "", target.Protocol, target.Server, target.Port, target.Params)
	if err != nil {
		return nil, fmt.Sprintf("外部代理「%s」的参数拨测不了:%v", target.DisplayName, err)
	}
	out.SetDial("127.0.0.1", listenPort)
	m, err := out.AsMap()
	if err != nil {
		return nil, fmt.Sprintf("外部代理「%s」的探测出站序列化失败:%v", target.DisplayName, err)
	}
	return m, ""
}

// ProbeNginx 只读探测中转主机上的 nginx 现状,不安装任何东西。
//
// 与 EnsureNginx 分开:管理员在配第一条规则之前要能先看一眼这台机器
// 缺什么,而"看一眼"不该顺手装一个包 —— 与 TCP 调优里
// "检查阶段不做 modprobe" 是同一条道理。
func (s *Service) ProbeNginx(ctx context.Context, nodeID int64) (NginxFacts, error) {
	var facts NginxFacts
	err := s.pool.Do(ctx, nodeID, func(client *sshx.Client) error {
		var err error
		facts, err = ProbeNginx(ctx, client)
		return err
	})
	return facts, err
}
