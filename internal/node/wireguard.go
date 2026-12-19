package node

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"github.com/litebox/litebox/internal/applyintent"
	"github.com/litebox/litebox/internal/chaingraph"
	"github.com/litebox/litebox/internal/deployment"
	"github.com/litebox/litebox/internal/externalproxy"
	"github.com/litebox/litebox/internal/nodemem"
	"github.com/litebox/litebox/internal/singbox"
	"github.com/litebox/litebox/internal/sshx"
)

// 自建 WireGuard 入口在 node 这一层的事(v25):参数归一化、密钥、以及「能不能在这台机器上跑」的两道闸
// (二进制带不带 WireGuard、有效内存够不够)。渲染在 singbox/wireguard.go,门槛的数值只在 nodemem 里。

var (
	// ErrWireGuardMemory 表示这台机器的有效内存低于 WireGuard 入站的门槛。只拦 WireGuard 入站,别的协议照常。
	ErrWireGuardMemory = errors.New("内存不足以开 WireGuard 入站")
	// ErrNotWireGuardInbound 表示要换服务端密钥的入口不是 WireGuard。
	ErrNotWireGuardInbound = errors.New("只有 WireGuard 入口有服务端密钥可以更换")
)

// nodeCaps 是判断「这台机器能不能开这种入口」要的三样事实,都由探测、安装与前置检查写入。
type nodeCaps struct {
	Version   string
	BuildTags string
	// MemLimitMB 是有效内存上限,0 = 没探测过。
	MemLimitMB int
}

// checkInboundMemory 拦住「在内存不够的机器上开 WireGuard 入站」。没探测过时放行 —— 下发之前一定会现读一次。
func checkInboundMemory(caps nodeCaps, protocol string) error {
	if p, err := singbox.ParseProtocol(protocol); err != nil || p != singbox.ProtocolWireGuard {
		return err
	}
	if reason := nodemem.WireGuardInboundBlock(caps.MemLimitMB); reason != "" {
		return fmt.Errorf("%w:%s", ErrWireGuardMemory, reason)
	}
	return nil
}

// normalizeWGParams 归一化 WireGuard 的四项参数。协议不是 WireGuard 时一律当作没传:
// 库里留着原来的值(切走再切回来时还在),渲染别的协议时没有任何地方读它们。
func normalizeWGParams(p *InboundParams) error {
	if singbox.Protocol(p.Protocol) != singbox.ProtocolWireGuard {
		p.WGPSK, p.WGMTU, p.WGDNS, p.WGIPv6 = nil, nil, nil, nil
		return nil
	}
	// WireGuard 是 UDP,没有 TCP Fast Open 这回事。表单上不显示这个开关,这里再关一次 ——
	// 留着一个不起作用的「开」,详情里会显示一个并不存在的特性。
	p.TCPFastOpen = false
	if p.WGMTU != nil {
		if err := singbox.ValidateWGMTU(*p.WGMTU); err != nil {
			return err
		}
	}
	if p.WGDNS != nil {
		dns, err := normalizeWGDNS(*p.WGDNS)
		if err != nil {
			return err
		}
		p.WGDNS = &dns
	}
	return nil
}

// normalizeWGDNS 收逗号或空格分隔的 IP 地址,最多 3 个。空串 = 用默认。
//
// 只收 IP:wg-quick 的 DNS 一栏里写域名会被当成「搜索域」而不是服务器,客户端连上之后什么都解析不了,
// 而配置看起来是对的。
func normalizeWGDNS(raw string) (string, error) {
	fields := strings.FieldsFunc(raw, func(r rune) bool { return r == ',' || r == ' ' || r == '\uff0c' || r == ';' })
	if len(fields) > 3 {
		return "", errors.New("WireGuard 的 DNS 最多填 3 个")
	}
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		a, err := netip.ParseAddr(f)
		if err != nil || a.Zone() != "" {
			return "", fmt.Errorf("WireGuard 的 DNS 要填 IP 地址,%q 不是", f)
		}
		out = append(out, a.String())
	}
	return strings.Join(out, ", "), nil
}

func newWGKeyPair() (private, public string, err error) {
	if private, err = singbox.GenerateWGPrivateKey(); err != nil {
		return "", "", err
	}
	public, err = singbox.WGPublicKey(private)
	return private, public, err
}

// wgColumns 是一次编辑之后 WireGuard 那几列的取值。
type wgColumns struct {
	PrivateKeyEnc, PublicKey string
	PSK, IPv6                bool
	MTU                      int
	DNS                      string
}

// resolveWG 定下编辑之后的 WireGuard 参数:没传的保持原值;迁移 0064 之前建的入口没有密钥,这里补上
// (在切到 WireGuard 的那一次,也在任何一次普通编辑里 —— 密钥只是本地随机数,补早了没有坏处)。
func (s *Store) resolveWG(p InboundParams, cur *Inbound) (wgColumns, error) {
	out := wgColumns{
		PublicKey: cur.WGPublicKey, PSK: boolOr(p.WGPSK, cur.WGPSK), IPv6: boolOr(p.WGIPv6, cur.WGIPv6),
		MTU: intOr(p.WGMTU, cur.WGMTU), DNS: strOr(p.WGDNS, cur.WGDNS),
	}
	private := cur.WGPrivateKey
	if private == "" {
		var err error
		if private, out.PublicKey, err = newWGKeyPair(); err != nil {
			return out, err
		}
	}
	var err error
	out.PrivateKeyEnc, err = s.encryptOptional(private, "WireGuard 私钥")
	return out, err
}

// RotateWGKey 给一个 WireGuard 入口换一对新的服务端密钥。
//
// 下发之后,**每个人手上的配置都作废**(客户端认的是服务端公钥),都要重新导入或更新订阅;逐用户的密钥不变。
// 与 RotateSnellPSK 同一条路:意图与新密钥同一个事务提交。
func (s *Store) RotateWGKey(ctx context.Context, id int64) (*Inbound, error) {
	in, err := s.GetInbound(ctx, id)
	if err != nil {
		return nil, err
	}
	if in.Protocol != singbox.ProtocolWireGuard {
		return nil, ErrNotWireGuardInbound
	}
	private, public, err := newWGKeyPair()
	if err != nil {
		return nil, err
	}
	enc, err := s.encryptOptional(private, "WireGuard 私钥")
	if err != nil {
		return nil, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `UPDATE node_inbounds SET wg_private_key_encrypted = ?, wg_public_key = ?, updated_at = ?
		 WHERE id = ? AND deleted_at IS NULL AND protocol = 'WIREGUARD'`,
		enc, public, time.Now().UTC().Format(time.RFC3339), id)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, ErrInboundNotFound
	}
	if err := applyintent.Record(ctx, tx, applyintent.SingBox, in.NodeID); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.GetInbound(ctx, id)
}

// SaveMemLimit 写入有效内存上限,返回原来的值。读不出来(MB 为 0)时不覆盖已有值 —— 与 SaveProbe 对 mem_total_mb
// 的做法一致:一次读取抖动不该把一台机器的门槛判断冲掉。
func (s *Store) SaveMemLimit(ctx context.Context, nodeID int64, limit nodemem.Limit) (prev int, err error) {
	if err := s.db.QueryRowContext(ctx, `SELECT mem_limit_mb FROM nodes WHERE id = ?`, nodeID).Scan(&prev); err != nil {
		return 0, err
	}
	if limit.MB <= 0 {
		return prev, nil
	}
	_, err = s.db.ExecContext(ctx,
		`UPDATE nodes SET mem_limit_mb = ?, mem_limit_source = ? WHERE id = ? AND (mem_limit_mb != ? OR mem_limit_source != ?)`,
		limit.MB, limit.Source, nodeID, limit.MB, limit.Source)
	return prev, err
}

// readMemLimit 在节点上现读一次有效内存上限。服务名作为参数传入,不拼进脚本。
func readMemLimit(ctx context.Context, client *sshx.Client) (nodemem.Limit, error) {
	res, err := client.Run(ctx, sshx.NewCommand("sh", "-c", nodemem.Script, "sh", deployment.DefaultLayout().ServiceName))
	if err != nil {
		return nodemem.Limit{}, err
	}
	limit := nodemem.Parse(res.Stdout)
	if limit.MB <= 0 {
		return limit, errors.New("读不出这台机器的内存上限(/proc/meminfo)")
	}
	return limit, nil
}

// saveMemLimit 写入有效内存上限;跨过 WireGuard 门槛时(机器降配、容器限额改小,或者反过来)记一行日志并叫醒下发。
//
// 变小:节点上那份配置里的 WireGuard 入口要撤下来 —— 那台机器已经不该再跑它了。变大:被摘掉的入口可以重新上线。
// 两个方向都靠重新下发实现,渲染自己会按新的上限决定带不带它。只标 sing-box 这一种,别的服务与它无关。
func (s *Service) saveMemLimit(ctx context.Context, nodeID int64, limit nodemem.Limit) (crossed bool, err error) {
	prev, err := s.store.SaveMemLimit(ctx, nodeID, limit)
	if err != nil || limit.MB <= 0 {
		return false, err
	}
	before, after := nodemem.WireGuardInboundBlock(prev), nodemem.WireGuardInboundBlock(limit.MB)
	if (before == "") == (after == "") {
		return false, nil
	}
	inbounds, err := s.store.InboundsForNode(ctx, nodeID)
	if err != nil || (!hasDeployedWireGuard(inbounds) && !hasWireGuardInbound(inbounds)) {
		return false, err
	}
	s.logger.Warn("节点的有效内存跨过了 WireGuard 入站的门槛,重新下发 sing-box 配置",
		"node_id", nodeID, "before_mb", prev, "after_mb", limit.MB, "source", limit.Source)
	if err := applyintent.Record(ctx, s.store.db, applyintent.SingBox, nodeID); err != nil {
		return true, err
	}
	s.wake(applyintent.SingBox, nodeID)
	return true, nil
}

// NoteMemLimit 是节点 Agent 那一路的入口:它每次上报都带着此刻的有效内存上限。来源只收认识的几种,
// 认不出的按「系统报告的内存」记,不把外来的字符串原样写进库。
func (s *Service) NoteMemLimit(ctx context.Context, nodeID int64, limit nodemem.Limit) error {
	switch limit.Source {
	case nodemem.SourceCgroup, nodemem.SourceOpenVZ, nodemem.SourcePhysical:
	default:
		limit.Source = nodemem.SourceMemInfo
	}
	_, err := s.saveMemLimit(ctx, nodeID, limit)
	return err
}

// wireGuardStartBlock 在启动 / 重启 sing-box 之前现读一次内存:节点上那份配置里带着 WireGuard 入口、而内存已经不够时,
// 返回原因。没有 WireGuard 入口时不多连一次节点。读不出来时放行 —— 启动的是已经在这台机器上跑过的配置。
func (s *Service) wireGuardStartBlock(ctx context.Context, n *Node) (string, error) {
	if !hasDeployedWireGuard(n.Inbounds) {
		return "", nil
	}
	var limit nodemem.Limit
	if err := s.pool.Do(ctx, n.ID, func(client *sshx.Client) error {
		limit, _ = readMemLimit(ctx, client)
		return nil
	}); err != nil {
		return "", err
	}
	reason := nodemem.WireGuardInboundBlock(limit.MB)
	if reason == "" {
		return "", nil
	}
	_, err := s.store.SaveMemLimit(ctx, n.ID, limit)
	return reason, err
}

// restartWithoutWireGuard 用重新下发代替启动:新配置不含 WireGuard 入口,别的入口照常起来。
func (s *Service) restartWithoutWireGuard(
	ctx context.Context, nodeID int64, reason string, result ServiceOpResult,
) (ServiceOpResult, error) {
	result.step("没有直接启动:%s", reason)
	res, err := s.Deploy(ctx, nodeID)
	if err == nil && res.Status != deployment.StatusSuccess {
		err = fmt.Errorf("重新下发未成功:%s", res.ErrorMessage)
	}
	if err != nil {
		result.Detail = strings.Join(result.Steps, ";")
		return result, err
	}
	result.step("已重新下发不含 WireGuard 入口的配置并启动")
	result.Detail = strings.Join(result.Steps, ";")
	return result, nil
}

// checkSourceSpeaks 确认发起方那台机器上的 sing-box 会说下一跳的协议(目前只有 WireGuard 要看构建标签)。
//
// 不拦的话:保存成功,发起方下发时在 sing-box check 那一步失败并回滚,而管理员做的事情是「换了个出口」。
func checkSourceSpeaks(ctx context.Context, q queryer, src *chaingraph.Entry, p singbox.Protocol) error {
	if len(p.Caps().BuildTags) == 0 {
		return nil
	}
	var caps nodeCaps
	if err := q.QueryRowContext(ctx, `SELECT singbox_version, singbox_build_tags FROM nodes WHERE id = ?`,
		src.NodeID).Scan(&caps.Version, &caps.BuildTags); err != nil {
		return err
	}
	if err := checkSingBoxSupportsProtocol(caps, string(p)); err != nil {
		return fmt.Errorf("发起方「%s」连不了这个下一跳:%w", src.NodeName, err)
	}
	return nil
}

// checkSourceSpeaksExternal 与 checkSourceSpeaks 同理,下一跳是外部代理。
func (s *Store) checkSourceSpeaksExternal(ctx context.Context, q queryer, src *chaingraph.Entry, externalID int64) error {
	var protocol string
	if err := q.QueryRowContext(ctx, `SELECT protocol FROM external_proxies WHERE id = ?`, externalID).Scan(&protocol); err != nil {
		return err
	}
	if externalproxy.Protocol(protocol) != externalproxy.ProtocolWireGuard {
		return nil
	}
	return checkSourceSpeaks(ctx, q, src, singbox.ProtocolWireGuard)
}

// checkRelaysCarry 确认沿途的透明转发搬得动终点的协议:只走 UDP 的(WireGuard)不能经 nginx ——
// 面板只渲染过、也只实测过 nginx 搬 TCP;realm 两种都搬。
func checkRelaysCarry(path *chaingraph.Path, p singbox.Protocol) error {
	if !p.Caps().UDPOnly {
		return nil
	}
	for _, st := range path.Transparent {
		if st.Entry.Kind != chaingraph.KindRealm {
			return fmt.Errorf("认证终点是 %s(只走 UDP),经 nginx 转发「%s / %s」到不了它,改用 realm 转发",
				p.Label(), st.Entry.NodeName, st.Entry.Name)
		}
	}
	return nil
}

// checkNoNginxInto 拦住「把一个正被 nginx 转发指着的入口改成只走 UDP 的协议」(checkRelaysCarry 的反方向)。
// 不拦的话保存成功、下发成功,只有经那条转发的人从此连不上。级联的转发一路往上游找。
func (s *Store) checkNoNginxInto(ctx context.Context, target chaingraph.Ref, p singbox.Protocol) error {
	queue, seen := []chaingraph.Ref{target}, map[string]bool{}
	for len(queue) > 0 && len(seen) < 200 {
		ref := queue[0]
		queue = queue[1:]
		if seen[ref.Key()] {
			continue
		}
		seen[ref.Key()] = true
		refs, err := chaingraph.Referrers(ctx, s.db, ref)
		if err != nil {
			return err
		}
		for _, r := range refs {
			if r.Ref.Kind == chaingraph.KindNginx {
				return fmt.Errorf("nginx 转发「%s / %s」正指着这个入口,而 %s 只走 UDP、不能经 nginx 转发。先删掉或改掉那条转发(realm 可以)",
					r.NodeName, r.Name, p.Label())
			}
			if r.Ref.Kind.IsRelay() {
				queue = append(queue, r.Ref)
			}
		}
	}
	return nil
}

// hasWireGuardInbound 回答「这台机器上有没有启用着的 WireGuard 入口」(下没下发过都算)。
func hasWireGuardInbound(list []*Inbound) bool {
	for _, in := range list {
		if in.Protocol == singbox.ProtocolWireGuard && in.Enabled {
			return true
		}
	}
	return false
}

// hasDeployedWireGuard 回答「节点上正在跑的配置里有没有 WireGuard 入口」。
func hasDeployedWireGuard(list []*Inbound) bool {
	for _, in := range list {
		if in.DeployedProtocol == singbox.ProtocolWireGuard {
			return true
		}
	}
	return false
}

func wgMTUAuditLabel(v int) string {
	if v == 0 {
		return "默认"
	}
	return strconv.Itoa(v)
}
