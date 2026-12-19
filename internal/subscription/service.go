package subscription

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"math/big"
	"strings"
	"time"

	"github.com/litebox/litebox/internal/access"
	"github.com/litebox/litebox/internal/crypto"
	"github.com/litebox/litebox/internal/externalproxy"
	"github.com/litebox/litebox/internal/settings"
	"github.com/litebox/litebox/internal/singbox"
	"github.com/litebox/litebox/internal/user"
)

var (
	ErrNotFound = errors.New("订阅不存在")
	// ErrNotServiceable 表示用户存在但当前不可用(停用、过期或超额)。
	// 与 ErrNotFound 区分开,以便给出可读的原因 —— 静默返回空列表
	// 会让客户端把已有节点全部清空,用户完全不知道发生了什么。
	ErrNotServiceable = errors.New("用户当前不可用")
)

// Format 是订阅输出格式。
type Format string

const (
	// FormatBase64 是 v2rayN、Shadowrocket 等客户端的通用格式。
	FormatBase64 Format = "base64"
	// FormatURI 输出未编码的 URI,便于人工核对。
	FormatURI Format = "uri"
	// FormatSingBox 输出完整的 sing-box 客户端配置。
	FormatSingBox Format = "sing-box"
	// FormatClash 输出完整的 mihomo(Clash.Meta)客户端配置。
	//
	// 它不是"另一种写法的同一份东西":有些协议根本没有通用的分享链接,
	// 而 Clash 用户原来只能靠模板里的 proxy-providers 去拉 URI 列表 ——
	// 那些协议对他们等于不存在。
	FormatClash Format = "clash"
	// P1 客户端(VNext CLIENT01):实验性,未在真实客户端上人工验证,见 clients.go。
	FormatSurge Format = "surge"
	FormatLoon  Format = "loon"
	FormatQuanX Format = "quanx"
	FormatStash Format = "stash"
)

// ParseFormat 解析格式参数,未知值回落到 base64。
func ParseFormat(raw string) Format {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "uri", "plain", "text":
		return FormatURI
	case "sing-box", "singbox", "json":
		return FormatSingBox
	// mihomo 是 Clash.Meta 现在的名字,两个都收 —— 用哪个词取决于用户手上
	// 那个客户端是哪一年装的,而他不该为此拿到一份 base64。
	case "clash", "mihomo", "yaml", "clash-meta":
		return FormatClash
	case "surge":
		return FormatSurge
	case "loon":
		return FormatLoon
	case "quanx", "quantumult-x", "quantumultx":
		return FormatQuanX
	case "stash":
		return FormatStash
	default:
		return FormatBase64
	}
}

// Result 是一次订阅请求的产物。
type Result struct {
	Body        []byte
	ContentType string
	// UserInfo 是 Subscription-Userinfo 响应头的值,
	// 客户端用它显示已用流量与到期时间。
	UserInfo  string
	NodeCount int
	UserCode  string
	Filename  string
	// Experimental 非空表示这是实验性的客户端格式(Surge / Loon / Quantumult X / Stash,R09),
	// 值是客户端名;响应头带上它,下载下来的东西自己说明自己是什么。
	Experimental string
}

// Service 组装订阅内容。
type Service struct {
	db     *sql.DB
	users  *user.Store
	cipher *crypto.Cipher
	// mixedPort 是 sing-box 客户端配置里本地混合入站的端口。
	mixedPort int
	settings  *settings.Store
	// profiles 是配置文件模板。为 nil 时配置文件订阅整体不可用 ——
	// 那是「没配」而不是「坏了」,门户上对应的整块不出现。
	profiles *ProfileStore
	logger   *slog.Logger
}

func NewService(
	db *sql.DB, users *user.Store, cipher *crypto.Cipher, mixedPort int,
	set *settings.Store, profiles *ProfileStore, logger *slog.Logger,
) *Service {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &Service{
		db: db, users: users, cipher: cipher, mixedPort: mixedPort,
		settings: set, profiles: profiles, logger: logger,
	}
}

// orderScheme 读取订阅排序方案。读不到按旧方案:那是升级前的行为。
func (s *Service) orderScheme(ctx context.Context) OrderScheme {
	if s.settings == nil {
		return SchemeLegacy
	}
	raw, err := s.settings.Get(ctx, settings.KeyOrderScheme)
	if err != nil {
		s.logger.Error("读取订阅排序方案失败,按旧方案处理", "error", err)
		return SchemeLegacy
	}
	return ParseOrderScheme(raw)
}

// externalPosition 读取「外部代理排在哪一边」。
// 读不到时按 AFTER —— 那是默认值,也是绝大多数人想要的顺序。
func (s *Service) externalPosition(ctx context.Context) ExternalPosition {
	if s.settings == nil {
		return ExternalAfter
	}
	raw, err := s.settings.Get(ctx, settings.KeyExternalPosition)
	if err != nil {
		s.logger.Warn("读取订阅排序设置失败,按默认顺序", "error", err)
		return ExternalAfter
	}
	return ParseExternalPosition(raw)
}

// Build 按订阅 Token 生成内容。
//
// token 是明文;查找走 SHA-256 哈希,这条路径不解密任何字段。
func (s *Service) Build(ctx context.Context, token string, format Format) (Result, error) {
	u, err := s.users.GetBySubTokenHash(ctx, crypto.HashToken(token))
	if err != nil {
		if errors.Is(err, user.ErrNotFound) {
			return Result{}, ErrNotFound
		}
		return Result{}, err
	}

	if !u.Serviceable(time.Now().UTC()) {
		return Result{}, fmt.Errorf("%w:%s", ErrNotServiceable, statusReason(u))
	}

	entries, err := s.buildEntries(ctx, u)
	if err != nil {
		return Result{}, err
	}

	result := Result{
		NodeCount: len(entries),
		UserCode:  u.UserCode,
		UserInfo:  userInfoHeader(u),
		Filename:  u.UserCode,
	}

	switch format {
	case FormatSingBox:
		body, err := SingBoxClientConfig(entries, s.mixedPort)
		if err != nil {
			return Result{}, err
		}
		result.Body = body
		result.ContentType = "application/json; charset=utf-8"
		result.Filename = u.UserCode + ".json"
	case FormatClash:
		body, err := ClashClientConfig(entries, s.mixedPort)
		if err != nil {
			return Result{}, err
		}
		result.Body = body
		// text/yaml 而不是 application/octet-stream:不少 Clash 客户端按
		// Content-Type 决定这是"导入订阅"还是"下载一个文件",而后者的表现是
		// 用户点了订阅链接却什么都没发生。
		result.ContentType = "text/yaml; charset=utf-8"
		result.Filename = u.UserCode + ".yaml"
	case FormatSurge, FormatLoon, FormatQuanX, FormatStash:
		kind := ClientKind(format)
		body, err := ClientConfig(kind, entries, s.mixedPort)
		if err != nil {
			return Result{}, err
		}
		result.Body = body
		result.ContentType = "text/plain; charset=utf-8"
		result.Filename = u.UserCode + ".conf"
		if kind == ClientStash {
			result.ContentType = "text/yaml; charset=utf-8"
			// 与 ?format=clash 的 .yaml 区分开(R09):两份都是 Clash 写法,但 Stash 这一份的字段按 Stash 映射过。
			result.Filename = u.UserCode + ".stash.yaml"
		}
		result.Experimental = string(kind)
	case FormatURI:
		result.Body = []byte(strings.Join(uriList(entries), "\n"))
		result.ContentType = "text/plain; charset=utf-8"
	default:
		joined := strings.Join(uriList(entries), "\n")
		encoded := base64.StdEncoding.EncodeToString([]byte(joined))
		result.Body = []byte(encoded)
		result.ContentType = "text/plain; charset=utf-8"
	}
	return result, nil
}

// buildEntries 组装一个用户的全部订阅条目(自建节点 + 外部代理,已按分组排序)。
//
// 节点订阅与配置文件订阅共用它 —— 各查一遍的话,两种订阅里的节点集合
// 会在某次改动后悄悄分叉,而用户看到的是「Clash 里有六个节点、
// sing-box 配置里只有五个」,两边都不报错。
func (s *Service) buildEntries(ctx context.Context, u *user.User) ([]Entry, error) {
	nodes, err := s.nodesFor(ctx, u.ID)
	if err != nil {
		return nil, err
	}
	external, err := s.externalFor(ctx, u.ID)
	if err != nil {
		return nil, err
	}
	relays, err := s.relaysFor(ctx, u.ID)
	if err != nil {
		return nil, err
	}
	mierus, err := s.mieruFor(ctx, u.ID)
	if err != nil {
		return nil, err
	}
	cred := Credentials{
		UUID: u.UUID, SSPassword: u.SSPassword, SnellUserKey: u.SnellPassword,
		MieruPassword: u.MieruPassword, UserCode: u.UserCode,
	}

	// **三类入口合成一条列表,按各自的 sort_order 一起排。**
	//
	// V14.1 之前是按种类拼的(全部 sing-box → 全部 Mieru → 全部中转),
	// 于是 sort_order 只在同一类之内有意义:管理员把一台机器上的 Mieru
	// 入口排到 0、VLESS 入口排到 1,客户端里 VLESS 那条仍然在前面 ——
	// 他改了那个数字、保存成功、什么都没发生,而面板不会说为什么。
	//
	// 机器那一层的先后保留(见 EntryOrder):管理员是按机器分配 sort_order
	// 的,去掉它会让两台机器的 0 号入口交错在一起。
	//
	// 外部代理在旧方案里不参与这次排序 —— 它们由 mergeEntries 按来源分组
	// 整块插进来(subscription_external_position);GLOBAL 方案(V20)里
	// 它们带着自己的全局排序值与自建入口一起排,分组拼接不再覆盖排序结果。
	ordered := append(s.entriesFor(cred, nodes), s.mieruEntries(cred, mierus)...)
	ordered = append(ordered, s.relayEntries(cred, relays)...)
	scheme := s.orderScheme(ctx)
	if scheme == SchemeGlobal {
		ordered = append(ordered, s.externalOrdered(external)...)
		return sortEntries(scheme, ordered), nil
	}
	return s.mergeEntries(ctx, sortEntries(scheme, ordered), s.externalEntries(external)), nil
}

// entriesFor 把节点列表转成订阅条目。
//
// 单个节点转换失败时跳过它并记一条错误日志,而不是让整份订阅失败:
// 订阅失败会让客户端把【已有节点全部清空】,用户完全不知道发生了什么,
// 而问题可能只出在一个刚加进来的节点上。这与 ErrNotServiceable
// 不静默返回空列表是同一条道理。
//
// 正常路径上转换不会失败 —— 凭据在建用户/建节点时生成,存量行由启动
// backfill 补齐。真的走到这里说明数据有问题,那需要管理员去看日志。
func (s *Service) entriesFor(cred Credentials, nodes []Node) []orderedEntry {
	entries := make([]orderedEntry, 0, len(nodes))
	for _, node := range nodes {
		entry, err := EntryFor(cred, node)
		if err != nil {
			s.logger.Error("生成订阅条目失败,已跳过该节点",
				"node", node.DisplayName, "protocol", node.Protocol, "error", err)
			continue
		}
		entries = append(entries, orderedEntry{order: node.Order, entry: entry})
	}
	return entries
}

// mieruEntries 与 entriesFor 同构:单条转不出来时跳过并记错误日志,
// **不让整份订阅失败** —— 订阅失败会让客户端把已有节点全部清空,
// 而问题可能只出在一个刚加进来的入口上。
func (s *Service) mieruEntries(cred Credentials, nodes []MieruNode) []orderedEntry {
	entries := make([]orderedEntry, 0, len(nodes))
	for _, node := range nodes {
		entry, err := EntryForMieru(cred, node)
		if err != nil {
			s.logger.Error("生成 Mieru 订阅条目失败,已跳过该入口",
				"entry", node.DisplayName, "error", err)
			continue
		}
		entries = append(entries, orderedEntry{order: node.Order, entry: entry})
	}
	return entries
}

// uriList 收齐能表达成分享链接的那些条目。
//
// **空 URI 要跳过而不是原样拼进去。** 一个空行进了 base64 订阅之后,
// 客户端的表现各不相同:有的整份解析失败(用户的节点全没了),
// 有的多出一条空节点。而空串的来源是 Snell —— 那个协议没有任何客户端
// 认得的 URI 形式,见 snell.go 开头。
func uriList(entries []Entry) []string {
	uris := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.URI == "" {
			continue
		}
		uris = append(uris, entry.URI)
	}
	return uris
}

// nodesFor 返回该用户订阅中应当出现的节点。
//
// 归属关系走 access 的有效节点视图(等级继承 + 额外授权),与节点配置生成
// 用的是同一份定义 —— 两处一旦分叉,用户会拿到一个节点上并没有他凭据的条目。
//
// 附加过滤条件:
//   - 节点未被软删除;
//   - 节点未被管理员禁用;
//   - subscription_enabled 为真(节点进维护时管理员可临时下架);
//   - 节点至少成功部署过一次(deployed_config_sha256 非空)。
//
// 最后一条是关键:未部署过的节点上根本没有该用户的凭据,
// 下发给客户端只会得到一个连不上的条目。
//
// 刻意不排除 OFFLINE 状态的节点 —— 那多半是一次同步失败造成的瞬时状态,
// 把它从订阅里摘掉会让客户端在节点恢复后仍然缺少该节点。
//
// 只取 display_name:内部名称往往写着机房、供应商与到期日,
// 那是运维信息,不该随订阅发到用户设备上。
//
// IPv6 在读出物理节点之后由 ExpandAll 展开,不在 SQL 里用 UNION 造虚拟行:
// 上面这一串过滤条件只要写两遍就会分叉,而分叉的表现是节点已经进维护、
// IPv4 条目消失了,IPv6 条目却还留在订阅里继续被使用。
//
// 【协议取 deployed_protocol 而不是 protocol】。管理员改协议到部署成功之间
// 存在一个窗口 —— 可能二十秒,可能是他改完就去忙别的的两小时,
// 也可能是部署失败自动回滚之后的永远。按期望值渲染的话,这个窗口里
// 用户拉到 ss:// 而节点上跑的还是 VLESS,客户端握手失败,
// 而数据库、节点、面板三方都是"对的",只有订阅站在中间说了假话。
//
// 与「至少成功部署过一次」那条过滤是同一个思想:
// 订阅只描述节点上真实存在的东西。
func (s *Service) nodesFor(ctx context.Context, userID int64) ([]Node, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT n.sort_order, n.id, i.sort_order, i.id,
		       i.display_name, n.host, n.sub_ipv4_address, n.ipv6_address,
		       i.public_port, i.listen_port, i.ipv6_public_port,
		       i.ipv6_enabled, i.ipv6_display_name,
		       i.deployed_protocol, i.deployed_ss_method, i.deployed_tcp_fast_open,
		       i.ss_password_encrypted,
		       i.deployed_snell_version, i.snell_psk_encrypted,
		       i.deployed_snell_obfs_mode, i.snell_obfs_host, i.deployed_snell_v6_mode,
		       i.deployed_snell_shared_psk,
		       i.reality_dest, i.reality_pubkey, i.reality_short_id, i.deployed_egress_mode,
		       i.deployed_tls_mode, i.deployed_tls_server_name, i.deployed_tls_cert_pem,
		       i.deployed_wg_public_key, i.deployed_wg_psk, i.deployed_wg_mtu, i.wg_dns, i.wg_ipv6
		  FROM node_inbounds i
		  JOIN nodes n ON n.id = i.node_id
		  JOIN `+access.EffectiveInboundsView+` ei ON ei.inbound_id = i.id
		 WHERE ei.proxy_user_id = ?
		   AND i.deleted_at IS NULL
		   AND n.deleted_at IS NULL
		   AND n.status != 'DISABLED'
		   AND n.subscription_enabled = 1
		   AND i.subscription_enabled = 1
		   AND i.enabled = 1
		   AND i.deployed_protocol != ''
		 ORDER BY n.sort_order, n.id, i.sort_order, i.id`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	physical := make([]PhysicalNode, 0)
	// listenFor:入口 id → 监听端口,作为 endpoint「端口 0 = 跟随」的基准。
	// 与 p.Port 分开 —— 后者在旧路径里是解析后的公网端口,含义不同。
	listenFor := make(map[int64]int)
	for rows.Next() {
		var p PhysicalNode
		var protocol, ssMethod, ssKeyEnc, snellPSKEnc, egressMode, tlsMode string
		var listenPort int
		p.Order.Kind = OrderSingBox
		if err := rows.Scan(&p.Order.NodeSort, &p.Order.NodeID, &p.Order.Sort, &p.Order.ID,
			&p.DisplayName, &p.Host, &p.SubIPv4Address, &p.IPv6Address,
			&p.Port, &listenPort, &p.IPv6Port,
			&p.IPv6Enabled, &p.IPv6Name,
			&protocol, &ssMethod, &p.TCPFastOpen, &ssKeyEnc,
			&p.SnellVersion, &snellPSKEnc,
			&p.SnellObfsMode, &p.SnellObfsHost, &p.SnellV6Mode,
			&p.SnellSharedPSK,
			&p.RealityDest, &p.RealityPublicKey, &p.RealityShortID, &egressMode,
			&tlsMode, &p.TLSServerName, &p.TLSCertPEM,
			&p.WGPublicKey, &p.WGPSK, &p.WGMTU, &p.WGDNS, &p.WGIPv6); err != nil {
			return nil, err
		}
		p.MultiEgress = singbox.EgressMode(egressMode) == singbox.EgressMulti
		p.TLSMode = singbox.TLSMode(tlsMode)
		// public_port 存 0 表示「跟随监听端口」,在这里解析而不是写库时固化 ——
		// 固化之后管理员再改监听端口,订阅条目会继续停在旧端口上,
		// 而他当初看到的是一个空输入框。
		if p.Port == 0 {
			p.Port = listenPort
		}
		listenFor[p.Order.ID] = listenPort
		// 解析失败回落到 VLESS:这一列的值只由 MarkDeployed 写入,
		// 出现未知值说明库被人手工改过。回落而不是报错,是因为报错会让
		// 整份订阅失败,把用户客户端里的节点全部清空。
		p.Protocol, _ = singbox.ParseProtocol(protocol)
		p.SSMethod = singbox.SSMethod(ssMethod)
		if p.Protocol == singbox.ProtocolShadowsocks && ssKeyEnc != "" {
			if p.SSServerKey, err = s.cipher.Decrypt(ssKeyEnc); err != nil {
				return nil, fmt.Errorf("解密节点 %s 的 Shadowsocks 密钥: %w", p.DisplayName, err)
			}
		}
		if p.Protocol == singbox.ProtocolSnell && snellPSKEnc != "" {
			if p.SnellPSK, err = s.cipher.Decrypt(snellPSKEnc); err != nil {
				return nil, fmt.Errorf("解密节点 %s 的 Snell psk: %w", p.DisplayName, err)
			}
		}
		physical = append(physical, p)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// 附上每个入口的订阅地址条目(V16)。有 endpoint 的入口走 endpoint 路径,
	// 其 Port 基准换成监听端口(endpoint 的「端口 0 = 跟随」跟的是它);
	// 没有 endpoint 的保持旧字段路径不变。
	ids := make([]int64, len(physical))
	hostFor := make(map[int64]string, len(physical))
	for i, p := range physical {
		ids[i] = p.Order.ID
		hostFor[p.Order.ID] = p.Host
	}
	eps, err := s.endpointsByEntry(ctx, "SINGBOX", ids, hostFor)
	if err != nil {
		return nil, err
	}
	for i := range physical {
		if e := eps[physical[i].Order.ID]; len(e) > 0 {
			physical[i].Port = listenFor[physical[i].Order.ID]
			physical[i].Endpoints = e
		}
	}
	if err := s.attachEgresses(ctx, physical); err != nil {
		return nil, err
	}
	return ExpandAll(physical), nil
}

// attachEgresses 给多出口入口挂上已经生效的出口。
func (s *Service) attachEgresses(ctx context.Context, physical []PhysicalNode) error {
	var multi []int64
	for _, p := range physical {
		if p.MultiEgress {
			multi = append(multi, p.Order.ID)
		}
	}
	if len(multi) == 0 {
		return nil
	}
	egresses, err := s.deployedEgresses(ctx, multi)
	if err != nil {
		return err
	}
	for i := range physical {
		if physical[i].MultiEgress {
			physical[i].Egresses = egresses[physical[i].Order.ID]
		}
	}
	return nil
}

// userInfoHeader 生成 Subscription-Userinfo 头。
//
// 这是机场客户端的事实标准:客户端解析后在界面上显示流量与到期。
// total=0 表示不限量,expire 省略表示不过期。
func userInfoHeader(u *user.User) string {
	up, down := UserInfoTraffic(*u)
	parts := []string{
		fmt.Sprintf("upload=%d", up),
		fmt.Sprintf("download=%d", down),
		fmt.Sprintf("total=%d", u.QuotaBytes),
	}
	if u.ExpiresAt != nil && *u.ExpiresAt != "" {
		if exp, err := time.Parse(time.RFC3339, *u.ExpiresAt); err == nil {
			parts = append(parts, fmt.Sprintf("expire=%d", exp.Unix()))
		}
	}
	return strings.Join(parts, "; ")
}

// UserInfoTraffic 是 Subscription-Userinfo 里 upload / download 两个数(R07)。
//
// 客户端把 upload + download 当作「已用」去和 total 比,而 total 是计费额度 —— 所以这两个数之和必须是
// **计费流量**(BilledBytes),与门户、额度执行同一个口径。原来直接写原始上下行:双向取大 ×1、U = D = 60、
// 额度 100 时门户说 60 / 100,客户端却显示 120 / 100(已经超了);双向合计 ×2、U = D = 20 时反过来,
// 门户 80 / 100,客户端 40 / 100。
//
// 投影规则固定:计费流量等于原始 U + D 时(默认规则、没有封存段)原样输出原始上下行,与升级前逐字节相同;
// 否则按原始上下行的比例把计费流量拆开,upload = ⌊计费 × U ÷ (U + D)⌋,download = 计费 − upload;
// 本周期原始流量为 0(计费全在封存段里)时全部记在 download。拆出来的两个数**不是真实方向**,
// 只保证和是对的;真实的上下行在门户与管理端另外展示。
func UserInfoTraffic(u user.User) (upload, download int64) {
	billed := u.BilledBytes()
	up, down := u.UsedUplink, u.UsedDownlink
	if up < 0 {
		up = 0
	}
	if down < 0 {
		down = 0
	}
	raw := up + down
	if raw < 0 { // 溢出:按饱和处理
		raw = math.MaxInt64
	}
	if billed == raw {
		return up, down
	}
	if raw == 0 {
		return 0, billed
	}
	q := new(big.Int).Mul(big.NewInt(billed), big.NewInt(up))
	q.Quo(q, big.NewInt(raw))
	upload = q.Int64()
	return upload, billed - upload
}

func statusReason(u *user.User) string {
	switch u.Status {
	case user.StatusDisabled:
		return "账号已被停用"
	case user.StatusExpired:
		return "账号已过期"
	case user.StatusQuotaExceeded:
		return "流量已用尽"
	}
	if u.Expired(time.Now().UTC()) {
		return "账号已过期"
	}
	if u.QuotaExceeded() {
		return "流量已用尽"
	}
	return "账号当前不可用"
}

// RecordAccess 记录一次订阅拉取。
//
// 只保留最近一次:客户端会周期性拉取,逐次入库会让表无节制增长。
// 失败不影响订阅返回 —— 记录访问是运维便利,不是业务必需。
func (s *Service) RecordAccess(ctx context.Context, userCode, clientIP, userAgent string) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE proxy_users
		   SET sub_last_access_at = ?, sub_last_access_ip = ?,
		       sub_last_user_agent = ?, sub_access_count = sub_access_count + 1
		 WHERE user_code = ?`,
		time.Now().UTC().Format(time.RFC3339), clientIP, truncate(userAgent, 200), userCode)
	return err
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// externalFor 返回该用户订阅中应当出现的外部代理。
//
// 归属关系走 user_effective_external_proxies 视图(等级继承 + 额外授权),
// 与自建节点各用各的视图 —— 两张表的 ID 空间不同,合成一张会撞。
//
// 过滤条件与自建节点对称,**但没有「至少部署过一次」那一条** ——
// 外部代理不需要部署,不是我们的机器。多出来的是两级到期:
//
//   - 条目自己到期;
//   - 所属源到期、被禁用或被删除 —— **该源下全部条目一起退出订阅**。
//     机场账号到期后那些节点就是连不上的,留在订阅里只会让用户
//     以为是自己的问题,然后来问管理员。
//
// 源的到期取「手工填的优先,没有才用上游给的」,与 Source.EffectiveExpiry
// 是同一条规则 —— 两处分叉的表现是页面上说没到期而订阅里已经撤下来了。
//
// 时间比较直接用字符串:全站的时间都是 RFC3339 的 UTC,
// 字典序与时间序一致(见 CLAUDE.md 的时间约定)。
func (s *Service) externalFor(ctx context.Context, userID int64) ([]ExternalProxy, error) {
	now := time.Now().UTC().Format(time.RFC3339)
	rows, err := s.db.QueryContext(ctx, `
		SELECT p.id, p.sort_order,
		       p.display_name, p.display_name_override, COALESCE(src.name_prefix, ''),
		       p.protocol, p.server, p.port, p.params_encrypted, p.raw_uri_encrypted
		  FROM external_proxies p
		  JOIN `+externalproxy.EffectiveView+` ep ON ep.external_proxy_id = p.id
		  LEFT JOIN proxy_sources src ON src.id = p.source_id
		 WHERE ep.proxy_user_id = ?
		   AND p.deleted_at IS NULL
		   AND p.status = 'ACTIVE'
		   AND p.subscription_enabled = 1
		   AND (p.expires_at IS NULL OR p.expires_at = '' OR p.expires_at > ?)
		   AND (p.source_id IS NULL OR (
		            src.deleted_at IS NULL
		        AND src.enabled = 1
		        AND (COALESCE(NULLIF(src.expires_at, ''), NULLIF(src.upstream_expires_at, '')) IS NULL
		             OR COALESCE(NULLIF(src.expires_at, ''), NULLIF(src.upstream_expires_at, '')) > ?)))
		 ORDER BY p.sort_order, p.id`, userID, now, now)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]ExternalProxy, 0)
	for rows.Next() {
		var (
			displayName, override, prefix string
			protocol                      string
			paramsEnc, rawURIEnc          string
			p                             ExternalProxy
		)
		if err := rows.Scan(&p.Order.ID, &p.Order.Global, &displayName, &override, &prefix,
			&protocol, &p.Server, &p.Port, &paramsEnc, &rawURIEnc); err != nil {
			return nil, err
		}
		p.Order.Source = SourceExternal
		p.Order.Kind = OrderExternal
		// 前缀在这里拼,与管理页看到的最终名字来自同一条规则。
		p.DisplayName = override
		if p.DisplayName == "" {
			p.DisplayName = prefix + displayName
		}
		p.Protocol = externalproxy.Protocol(protocol)

		if paramsEnc != "" {
			plain, err := s.cipher.Decrypt(paramsEnc)
			if err != nil {
				return nil, fmt.Errorf("解密外部代理 %q 的协议参数: %w", p.DisplayName, err)
			}
			if p.Params, err = externalproxy.ParseParams(plain); err != nil {
				return nil, err
			}
		}
		if rawURIEnc != "" {
			if p.RawURI, err = s.cipher.Decrypt(rawURIEnc); err != nil {
				return nil, fmt.Errorf("解密外部代理 %q 的原始链接: %w", p.DisplayName, err)
			}
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// externalEntries 把外部代理转成订阅条目。转不出来的跳过并记日志,
// 理由与 entriesFor 相同:一条坏数据不该让整份订阅失败。
func (s *Service) externalEntries(list []ExternalProxy) []Entry {
	entries := make([]Entry, 0, len(list))
	for _, p := range list {
		entry, err := EntryForExternal(p)
		if err != nil {
			s.logger.Error("生成外部代理条目失败,已跳过",
				"proxy", p.DisplayName, "protocol", p.Protocol, "error", err)
			continue
		}
		entries = append(entries, entry)
	}
	return entries
}

// externalOrdered 与 externalEntries 相同,只是把位置一起带上(GLOBAL 方案用)。
func (s *Service) externalOrdered(list []ExternalProxy) []orderedEntry {
	entries := make([]orderedEntry, 0, len(list))
	for _, p := range list {
		entry, err := EntryForExternal(p)
		if err != nil {
			s.logger.Error("生成外部代理条目失败,已跳过",
				"proxy", p.DisplayName, "protocol", p.Protocol, "error", err)
			continue
		}
		entries = append(entries, orderedEntry{order: p.Order, entry: entry})
	}
	return entries
}

// mergeEntries 按分组顺序拼接两组条目(旧方案)。
//
// **分组而不是全局统一排序**:两组的 sort_order 是在两个页面上各自分配的,
// 管理员在其中一个页面里看不到另一组的取值,混排的结果多半不是他要的。
// 分组固定之后,「外部代理永远在自建节点后面」是一句能记住的规则。
func (s *Service) mergeEntries(ctx context.Context, nodes, external []Entry) []Entry {
	if len(external) == 0 {
		return nodes
	}
	out := make([]Entry, 0, len(nodes)+len(external))
	if s.externalPosition(ctx) == ExternalBefore {
		return append(append(out, external...), nodes...)
	}
	return append(append(out, nodes...), external...)
}

// CompatFor 是管理员看的兼容预览(VNext CLIENT02):这个用户在某个客户端里能拿到哪几条、少了哪几条、为什么。
// 与真正下发走同一份条目(buildEntries,权限过滤已经做完),不另查一遍。
func (s *Service) CompatFor(ctx context.Context, userID int64, client string) (CompatReport, error) {
	u, err := s.users.Get(ctx, userID)
	if err != nil {
		return CompatReport{}, err
	}
	entries, err := s.buildEntries(ctx, u)
	if err != nil {
		return CompatReport{}, err
	}
	kind := ClientKind(strings.ToLower(strings.TrimSpace(client)))
	switch kind {
	case "sing-box", "clash", ClientSurge, ClientLoon, ClientQuanX, ClientStash:
	default:
		return CompatReport{}, fmt.Errorf("不认识的客户端 %q", client)
	}
	return Compat(kind, entries), nil
}
