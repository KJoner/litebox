package node

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/litebox/litebox/internal/applyintent"
	"github.com/litebox/litebox/internal/billing"
	"github.com/litebox/litebox/internal/chaingraph"
	"github.com/litebox/litebox/internal/deployment"
	"github.com/litebox/litebox/internal/externalproxy"
	"github.com/litebox/litebox/internal/mieru"
	"github.com/litebox/litebox/internal/settings"
	"github.com/litebox/litebox/internal/singbox"
	"github.com/litebox/litebox/internal/sshx"
)

// UserProvider 返回分配给某个入站的用户列表。
//
// 粒度是入站而不是节点:入站有自己的访问等级,在节点等级之上再收一次
// (user_effective_inbounds)。按节点取的话,一台机器上的 VIP 入口
// 会把普通用户的凭据也写进去 —— 那是权限凭空放大,而且不报任何错。
type UserProvider interface {
	UsersForInbound(ctx context.Context, inboundID int64) ([]singbox.User, error)
	// MieruUsersForInbound 返回一个 Mieru 入口上应有的用户。
	//
	// 与 UsersForInbound 分开而不是共用:两者查的是**两张不同的视图**
	// (user_effective_inbounds 与 user_effective_mieru_inbounds),
	// 而 id 空间会撞 —— 共用一个方法就必须再传一个"这是哪一类"的参数,
	// 而那个参数写漏的表现是把 sing-box 入站的用户下发给了 Mieru 实例。
	MieruUsersForInbound(ctx context.Context, mieruInboundID int64) ([]mieru.User, error)
}

// MieruSyncer 在重启一个 mita 实例之前强制同步一次流量。
//
// 与 sing-box 那条规矩一字不差:计数器随进程消失,未同步窗口内的流量
// 永久丢失。Mieru 这边还多一层 —— 面板在每次启动前删掉 metrics.pb,
// 连"重启后还留着上一代的值"这条退路都没有。
type MieruSyncer interface {
	SyncMieruNode(ctx context.Context, nodeID int64) error
}

// PanelKeyProvider 返回面板专用的节点访问密钥。由 settings.KeyManager 实现。
type PanelKeyProvider interface {
	Ensure(ctx context.Context) (settings.PanelKey, error)
}

// HostTrafficInstaller 在引导成功后把 vnStat 装上并同步一次(V15)。
// 由 hosttraffic.Syncer 实现。返回一句可读的摘要,附在引导结果后面。
type HostTrafficInstaller interface {
	InstallSummary(ctx context.Context, nodeID int64) (summary string, err error)
}

// Service 组合节点存储、SSH 连接池与部署器,对外提供节点操作。
type Service struct {
	store *Store
	// linearDeploy 只给测试用:替换多跳逐台下发里的那一步(真实的 Deploy 要连节点)。
	linearDeploy func(ctx context.Context, nodeID int64) (deployment.Result, error)
	// chainPlanDeploy 只给测试用:替换链式编排(ApplyChainTarget)里逐个组件的下发;component 是
	// applyintent.SingBox / Relays / Realm。
	chainPlanDeploy func(ctx context.Context, nodeID int64, component string) (deployment.Result, error)
	pool            *sshx.Pool
	deployer        *deployment.Deployer
	deployStore     *deployment.Store
	users           UserProvider
	// binaries 是 sing-box 二进制来源。
	//
	// 服务自己也要它:一个带出口的 Mieru 入口要借道本机 sing-box,
	// 而那台机器上很可能一个 sing-box 入口都没有、从来没装过。
	// 让管理员先去点一遍「安装」再回来点「下发」,是把一件必然要做的事
	// 变成一步他会忘的手工操作 —— 而忘掉的表现是拨测失败。
	binaries BinaryProvider
	// mieruBinaries / mieruClients 为 nil 表示面板本地没有 Mieru 二进制。
	mieruBinaries BinaryProvider
	mieruClients  BinaryProvider
	realmBinaries BinaryProvider
	mieruSync     MieruSyncer
	// hostTraffic 为 nil 时引导不装 vnStat。
	hostTraffic HostTrafficInstaller
	// skip 回答"这台机器此刻该不该被动"(云实例停机),与巡检、资源采集共用一个闭包。
	skip func(ctx context.Context, nodeID int64) string
	// relays 是中转主机上的 nginx 转发规则来源。为 nil 时 DeployRelays 直接报错,
	// 而不是当成"没有规则"去停服务 —— 后者会在装配漏了的时候
	// 悄悄把一台机器上全部转发停掉。
	relays RelayProvider
	// relayHosts 回答"哪些中转主机指向这个落地",用于跨节点脏标记。
	relayHosts RelayHostProvider

	// wakeQueue 是在别人的事务里攒下、等提交之后再叫醒协调器的下发(见 pendingWake)。
	wakeMu    sync.Mutex
	wakeQueue *impact
	// trigger 是部署协调器。为 nil 时全部传播静默跳过 ——
	// 那是测试与一次性命令的形态,生产装配必须给。
	trigger DeployTrigger
	keys    PanelKeyProvider
	layout  deployment.Layout
	logger  *slog.Logger

	bootstrapDirs  []string
	sshDialTimeout time.Duration
}

type ServiceOptions struct {
	Store       *Store
	Pool        *sshx.Pool
	Deployer    *deployment.Deployer
	DeployStore *deployment.Store
	Users       UserProvider
	// Binaries 提供 sing-box 二进制,供带出口的 Mieru 入口自动补装那一跳。
	// 为 nil 时不自动装,只在缺的时候把话说清楚。
	Binaries BinaryProvider
	// MieruBinaries / MieruClients 分别提供 mita 与 mieru 客户端二进制。
	// 两者都为 nil 时 Mieru 相关操作会以「面板本地没有 Mieru 二进制」
	// 拒绝 —— 而不是在下发到一半时才失败。
	MieruBinaries BinaryProvider
	MieruClients  BinaryProvider
	// RealmBinaries 提供 realm 二进制(V15)。为 nil 时「安装 realm」
	// 以「面板本地没有 realm 二进制」拒绝,而不是在传到一半时才失败。
	RealmBinaries BinaryProvider
	// HostTraffic 在引导成功后顺带装 vnStat(V15)。为 nil 时不装。
	HostTraffic HostTrafficInstaller
	// MieruSync 为 nil 时下发会拒绝走「重启」那一档 —— 见 DeployMieru。
	MieruSync  MieruSyncer
	Relays     RelayProvider
	RelayHosts RelayHostProvider
	Trigger    DeployTrigger
	Keys       PanelKeyProvider
	Layout     deployment.Layout
	Logger     *slog.Logger
	// BootstrapKeyDirs 是引导新节点时搜索主控本机私钥的目录。
	// 为空时用默认清单($HOME/.ssh 与 /etc/litebox/keys)。
	BootstrapKeyDirs []string
	SSHDialTimeout   time.Duration
}

func NewService(opts ServiceOptions) *Service {
	return &Service{
		store:          opts.Store,
		pool:           opts.Pool,
		deployer:       opts.Deployer,
		deployStore:    opts.DeployStore,
		users:          opts.Users,
		binaries:       opts.Binaries,
		mieruBinaries:  opts.MieruBinaries,
		mieruClients:   opts.MieruClients,
		realmBinaries:  opts.RealmBinaries,
		hostTraffic:    opts.HostTraffic,
		mieruSync:      opts.MieruSync,
		relays:         opts.Relays,
		relayHosts:     opts.RelayHosts,
		trigger:        opts.Trigger,
		keys:           opts.Keys,
		layout:         opts.Layout,
		logger:         opts.Logger,
		bootstrapDirs:  opts.BootstrapKeyDirs,
		sshDialTimeout: opts.SSHDialTimeout,
	}
}

// SetTrigger 在构造之后注入部署协调器。
//
// 存在这个缺口是因为两者互为依赖:协调器要拿 Service 当 Deployer,
// 而 Service 要拿协调器去标脏。用 Options 传的话必须先造出其中一个,
// 而那个先造出来的一定缺另一半。
//
// 与 NewResolver 挂在包级函数上是同一类处理:构造期的循环引用要在
// 装配处显式打断,而不是让某个字段在运行期悄悄是 nil。
func (s *Service) SetTrigger(t DeployTrigger) { s.trigger = t }

// PanelPublicKey 返回面板公钥,供页面展示与手工安装。
func (s *Service) PanelPublicKey(ctx context.Context) (string, error) {
	if s.keys == nil {
		return "", errors.New("未配置面板密钥管理器")
	}
	key, err := s.keys.Ensure(ctx)
	return key.PublicKey, err
}

func (s *Service) Store() *Store { return s.store }

// NewResolver 构造供 sshx.Pool 使用的连接参数解析函数。
// 它只依赖 Store 与密钥管理器,因此可以在 Service 之前构造 ——
// 连接池是 Service 的依赖,若 Resolver 挂在 Service 上就会形成构造期的循环引用。
//
// 节点没有单独配置私钥时用面板专用密钥。这是新节点的常态:
// 引导阶段把面板公钥装进了节点,密钥本身只存一份,轮换时不必逐个节点改。
func NewResolver(store *Store, keys PanelKeyProvider, logger *slog.Logger) sshx.TargetResolver {
	return func(ctx context.Context, nodeID int64) (sshx.Target, error) {
		n, err := store.Get(ctx, nodeID)
		if err != nil {
			return sshx.Target{}, err
		}
		privateKey := n.SSHKey
		if privateKey == "" {
			if keys == nil {
				return sshx.Target{}, fmt.Errorf("节点 %d 未配置 SSH 私钥,且面板密钥不可用", nodeID)
			}
			panelKey, err := keys.Ensure(ctx)
			if err != nil {
				return sshx.Target{}, err
			}
			privateKey = panelKey.PrivateKeyPEM
		}
		target := sshx.Target{
			Host:          n.Host,
			Port:          n.SSHPort,
			User:          n.SSHUser,
			PrivateKeyPEM: privateKey,
			KnownHostKey:  n.HostKey,
			OnHostKey: func(hostKey string) error {
				// 首次连接时固定主机密钥(TOFU)。
				logger.Info("已固定节点 SSH 主机密钥", "node_id", nodeID, "host", n.Host)
				if err := store.PinHostKey(context.WithoutCancel(ctx), nodeID, hostKey); err != nil {
					return err
				}
				n.HostKey = hostKey
				return nil
			},
		}
		if n.SSHVerifyState == "PENDING" {
			target.OnConnected = func(ctx context.Context) error {
				return store.clearVerifiedSSH(ctx, n)
			}
		}
		return target, nil
	}
}

// TestConnection 测试到节点的 SSH 连通性,并返回这次实际连上的 IP。
//
// 填域名的节点上,「测试 SSH」是管理员最先点的那个按钮,所以解析结果要在
// 这里就说出来 —— 否则他只知道"连上了/没连上",不知道连的是哪台机器。
func (s *Service) TestConnection(ctx context.Context, nodeID int64) (output, resolvedIP string, err error) {
	err = s.pool.Do(ctx, nodeID, func(client *sshx.Client) error {
		result, err := client.RunCheck(ctx, sshx.NewCommand("uname", "-a"))
		if err != nil {
			return err
		}
		output = strings.TrimSpace(result.Stdout)
		resolvedIP = client.DialedIP()
		return nil
	})
	return output, resolvedIP, err
}

// ProbeNode 探测节点信息并落库。
//
// **探测要对什么负责,由这台机器上有什么入口决定。** 只有 Mieru 入口的
// 机器上没有 sing-box 是正常的;把它当成问题会让那台机器被判成 OFFLINE
// (Problems 决定 Usable(),Usable() 写 nodes.status),而它正靠 mita
// 好好地服务用户 —— 与「监控数据过期不得判离线」是同一条道理。
func (s *Service) ProbeNode(ctx context.Context, nodeID int64) (ProbeResult, error) {
	n, err := s.store.Get(ctx, nodeID)
	if err != nil {
		return ProbeResult{}, err
	}
	params := ProbeParams{
		SingBoxPath: s.layout.BinaryPath,
		// 中转机上也要:它虽然不装服务,但二进制要留着做转发拨测。
		WantSingBox: n.Role.IsRelay() || len(n.Inbounds) > 0,
	}
	mierus, err := s.store.MieruInboundsForNode(ctx, nodeID)
	if err != nil {
		return ProbeResult{}, err
	}
	if len(mierus) > 0 {
		params.MieruPath = s.layout.MieruBinaryPath()
	}
	// 两种入口都没有的新机器:按"应该有 sing-box"探,那是绝大多数情况,
	// 而这时说一句"没装 sing-box"正是管理员需要看到的下一步。
	if len(n.Inbounds) == 0 && len(mierus) == 0 {
		params.WantSingBox = true
	}

	var result ProbeResult
	err = s.pool.Do(ctx, nodeID, func(client *sshx.Client) error {
		var err error
		result, err = ProbeWith(ctx, client, params)
		return err
	})
	if err != nil {
		return result, err
	}
	if err := s.store.SaveProbe(ctx, nodeID,
		result.Arch, result.SingBoxVersion, strings.Join(result.BuildTags, ","),
		result.MemTotalMB, result.Usable()); err != nil {
		return result, err
	}
	if _, err := s.saveMemLimit(ctx, nodeID, result.MemLimit); err != nil {
		return result, err
	}
	return result, nil
}

// CheckHandshakeDest 从节点出口检测握手目标。
//
// dest 为空时检测这台机器上第一个 VLESS 入站当前配置的目标 ——
// 检测本身是"从这台机器出去看那个域名长什么样",与哪个入站无关,
// 所以它留在节点级;写入才是入站级的(ApplyHandshakeDest)。
func (s *Service) CheckHandshakeDest(ctx context.Context, nodeID int64, dest string, port int) (DestCheckResult, error) {
	if dest == "" {
		n, err := s.store.Get(ctx, nodeID)
		if err != nil {
			return DestCheckResult{}, err
		}
		for _, in := range n.Inbounds {
			if in.RealityDest != "" {
				dest, port = in.RealityDest, in.RealityDestPort
				break
			}
		}
	}
	if port == 0 {
		port = 443
	}
	if err := singbox.ValidateHandshakeServer(dest); err != nil {
		return DestCheckResult{}, err
	}

	var result DestCheckResult
	err := s.pool.Do(ctx, nodeID, func(client *sshx.Client) error {
		var checkErr error
		result, checkErr = CheckDest(ctx, client, dest, port)
		return checkErr
	})
	return result, err
}

// ApplyHandshakeDest 检测并在通过后把握手目标写入【那一个入站】。
//
// 不通过时拒绝保存,避免把一个用不了的目标固化进配置。
// 握手目标是入站级的:同一台机器上的两个 REALITY 入站完全可以指向不同的
// 目标,而 8192 字节记录上限是目标域名的属性,不是机器的属性。
func (s *Service) ApplyHandshakeDest(
	ctx context.Context, inboundID int64, dest string, port int,
) (DestCheckResult, error) {
	in, err := s.store.GetInbound(ctx, inboundID)
	if err != nil {
		return DestCheckResult{}, err
	}
	if dest == "" {
		dest, port = in.RealityDest, in.RealityDestPort
	}
	result, err := s.CheckHandshakeDest(ctx, in.NodeID, dest, port)
	if err != nil {
		return result, err
	}
	if !result.Usable {
		return result, fmt.Errorf("握手目标 %s 不满足 REALITY 要求:%s",
			result.Server, strings.Join(result.Problems, ";"))
	}
	if err := s.store.SaveInboundDestCheck(
		ctx, inboundID, result.Server, result.Port, result.MaxRecordSize); err != nil {
		return result, err
	}
	return result, nil
}

// ScanHandshakeDests 从节点出口批量检测内置候选目标。
func (s *Service) ScanHandshakeDests(ctx context.Context, nodeID int64) ([]DestCheckResult, error) {
	var results []DestCheckResult
	err := s.pool.Do(ctx, nodeID, func(client *sshx.Client) error {
		for _, candidate := range DefaultDestCandidates {
			result, err := CheckDest(ctx, client, candidate, 443)
			if err != nil {
				return err
			}
			results = append(results, result)
		}
		return nil
	})
	return results, err
}

// ConfigDiffResult 是节点期望配置与节点上现有配置的差异。
type ConfigDiffResult struct {
	NodeID        int64        `json:"node_id"`
	Revision      int64        `json:"revision"`
	DesiredSHA256 string       `json:"desired_sha256"`
	RemoteSHA256  string       `json:"remote_sha256"`
	InSync        bool         `json:"in_sync"`
	Diff          singbox.Diff `json:"diff"`
	DesiredUsers  []string     `json:"desired_users"`

	// HasSingBox 为 false 表示这台机器上一个 sing-box 入口都没有。
	// 那时上面那几项没有意义 —— 界面必须据此换一句话,
	// 否则「节点上尚无配置」会被读成"部署丢了"。
	HasSingBox bool `json:"has_singbox"`
	// Mieru 是逐个 Mieru 入口的比对结果。**与上面那份分开** ——
	// sing-box 一字未改而某个 mita 实例少了一个用户是完全可能的,
	// 而那正是管理员最需要看见的。
	Mieru []MieruConfigDiff `json:"mieru"`
}

// ConfigDiff 比较数据库中的期望配置与节点上正在使用的配置。
//
// 读的是节点上的实际文件而不是数据库里记录的哈希:后者只反映
// "上次部署写了什么",若有人手工改过节点配置就对不上了。
func (s *Service) ConfigDiff(ctx context.Context, nodeID int64) (ConfigDiffResult, error) {
	desired, err := s.desiredConfig(ctx, nodeID)
	if err != nil {
		return ConfigDiffResult{}, err
	}
	n, err := s.store.Get(ctx, nodeID)
	if err != nil {
		return ConfigDiffResult{}, err
	}

	result := ConfigDiffResult{
		NodeID:        nodeID,
		Revision:      n.ConfigRevision,
		DesiredSHA256: desired.SHA256,
		HasSingBox:    len(n.Inbounds) > 0,
		Mieru:         []MieruConfigDiff{},
	}
	// 全部入站的用户并集。只取第一个入站的话,一台机器上 VIP 入口
	// 独有的那些用户会在"期望用户"里凭空消失。
	seen := make(map[string]bool)
	result.DesiredUsers = []string{}
	for _, in := range desired.Config.Inbounds {
		for _, u := range in.Users {
			if seen[u.Name] {
				continue
			}
			seen[u.Name] = true
			result.DesiredUsers = append(result.DesiredUsers, u.Name)
		}
	}
	sort.Strings(result.DesiredUsers)

	var remoteJSON []byte
	var downloadErr error
	// **一次连接里把两边都比完。** 节点级互斥锁不可重入,而每建一次连接
	// 约 1.3 秒 —— 分两次会让「比对配置」在有 Mieru 入口的机器上白多一次。
	err = s.pool.Do(ctx, nodeID, func(client *sshx.Client) error {
		// 按这台机器自己的设置取路径:配置进了内存文件系统之后,
		// 拿全局默认的那个路径去读,永远读不到 —— 而"读不到"会被
		// 呈现成「节点上尚无配置」,管理员看到的是一台明明在服务用户、
		// 却显示从未部署过的机器。
		remoteJSON, downloadErr = client.Download(
			ctx, s.layout.WithConfigInRAM(n.ConfigInRAM).ConfigPath())

		// **sing-box 那一侧读不到也要继续比 Mieru。** 一台只有 Mieru 入口
		// 的机器上根本没有 config.json,而它的三个 mita 实例正在服务用户 ——
		// 因为读不到一份本来就不该存在的文件而整份比对失败,
		// 管理员会以为这台机器出了问题。
		mierus, mieruErr := s.mieruDiffs(ctx, client, n)
		if mieruErr != nil {
			return mieruErr
		}
		result.Mieru = mierus
		return nil
	})
	if err != nil {
		return result, err
	}
	err = downloadErr
	if !result.HasSingBox {
		// 这台机器上一个 sing-box 入口都没有 —— 那份配置本来就不该存在。
		// 说"尚无配置"会被读成"部署丢了",而真相是它压根不需要。
		result.Diff.Summary = "这台机器上没有 sing-box 入口,不需要 sing-box 配置"
		result.InSync = true
		return result, nil
	}
	if err != nil {
		// 节点上还没有配置(未部署过)时,差异就是"全部用户都是新增的"。
		result.Diff = singbox.Compare(singbox.Config{}, desired.Config)
		result.Diff.Summary = "节点上尚无配置或读取失败:" + err.Error()
		return result, nil
	}

	remoteCfg, err := singbox.Parse(remoteJSON)
	if err != nil {
		result.Diff = singbox.Compare(singbox.Config{}, desired.Config)
		result.Diff.Summary = "节点上的配置无法解析:" + err.Error()
		return result, nil
	}
	result.RemoteSHA256 = singbox.SHA256(remoteJSON)
	result.Diff = singbox.Compare(remoteCfg, desired.Config)
	result.InSync = !result.Diff.Changed
	return result, nil
}

// desiredConfig 渲染节点当前应有的配置。
func (s *Service) desiredConfig(ctx context.Context, nodeID int64) (singbox.Rendered, error) {
	return s.desiredConfigWith(ctx, nodeID, nil)
}

// desiredConfigWith 与 desiredConfig 相同,pf 是节点列表预先批量取好的入口凭据(nil 表示逐个去查)。
func (s *Service) desiredConfigWith(ctx context.Context, nodeID int64, pf *renderPrefetch) (singbox.Rendered, error) {
	n, inbounds, _, err := s.renderInputsWith(ctx, nodeID, pf)
	if err != nil {
		return singbox.Rendered{}, err
	}
	return singbox.RenderJSON(nodeParams(n, inbounds))
}

// renderInputs 收齐渲染一份节点配置所需的东西。
//
// **只此一处。** desiredConfig 与 Deploy 各收一遍的话,漏掉其中一处的表现是
// "配置差异里看不出变化,部署下去却全变了",或者反过来 —— 两种都让 diff
// 失去意义,而 diff 正是管理员部署前唯一能看到影响范围的地方。
//
// 第三个返回值是逐入站的拨测参数(REALITY 公钥与链式拨测目标),
// 与渲染参数一一对应。它不进配置文件,但缺了它那个入站就【完全没被验证过】。
func (s *Service) renderInputs(
	ctx context.Context, nodeID int64,
) (*Node, []singbox.InboundParams, []deployment.ProbeTarget, error) {
	return s.renderInputsWith(ctx, nodeID, nil)
}

// renderInputsWith 是 renderInputs 的本体;pf 只换「入口凭据从哪里来」,判据与拼装一字不差。
func (s *Service) renderInputsWith(
	ctx context.Context, nodeID int64, pf *renderPrefetch,
) (*Node, []singbox.InboundParams, []deployment.ProbeTarget, error) {
	n, err := s.store.Get(ctx, nodeID)
	if err != nil {
		return nil, nil, nil, err
	}
	if n.Role.IsRelay() {
		// 中转机上不跑 sing-box。走到这里说明上层把两条部署路径搞混了,
		// 而那会往一台只有 nginx 的机器上装服务并重启它。
		return nil, nil, nil, fmt.Errorf("节点 %s 是中转角色,没有 sing-box 配置", n.Name)
	}
	// Mieru 出口那一跳的 socks 入站在 sing-box 的配置里 —— 收在这里而不是
	// 让调用方自己拼:desiredConfig 与 Deploy 各收一遍的话,漏掉其中一处的
	// 表现是「配置差异里看不出变化,部署下去却多了几个入站」。
	egress, err := s.MieruEgressParamsFor(ctx, nodeID)
	if err != nil {
		return nil, nil, nil, err
	}
	n.mieruEgress = egress

	params := make([]singbox.InboundParams, 0, len(n.Inbounds))
	probes := make([]deployment.ProbeTarget, 0, len(n.Inbounds))
	for _, in := range n.Inbounds {
		// 停用的入站不进配置。**行还留着**,重新打开不用重配等级与握手目标 ——
		// 与软删除是两件事。
		//
		// 内存低于门槛的 WireGuard 入口同样不进(BlockedReason):只摘掉它自己,别的入口照常渲染、照常下发。
		// 配置状态按同一份渲染结果算,所以机器一降配,「待部署」就会出现,下发之后它从节点与订阅里一起消失。
		if !in.Enabled || in.BlockedReason != "" {
			continue
		}
		users, err := s.inboundUsers(ctx, in, pf)
		if err != nil {
			return nil, nil, nil, err
		}
		var chain *singbox.ChainOutbound
		var chainTarget *ChainTarget
		var egresses []singbox.EgressParams
		var egressProbes []egressProbe
		multi := in.EgressMode == singbox.EgressMulti
		if multi {
			// 多出口入口的去向只看出口列表;chain_target_* 在切到多出口时就要求清空,这里不读它。
			if egresses, egressProbes, err = s.egressParams(ctx, n, in); err != nil {
				return nil, nil, nil, err
			}
		} else if chain, chainTarget, err = s.chainOutbound(ctx, in); err != nil {
			return nil, nil, nil, err
		}
		params = append(params, singbox.InboundParams{
			ID:                in.ID,
			Tag:               in.Tag,
			Protocol:          in.Protocol,
			ListenPort:        in.ListenPort,
			TCPFastOpen:       in.TCPFastOpen,
			RealityDest:       in.RealityDest,
			RealityPort:       in.RealityDestPort,
			RealityPrivateKey: in.RealityPrivateKey,
			ShortID:           in.RealityShortID,
			TLSMode:           singbox.TLSMode(in.TLSMode),
			TLSServerName:     in.TLSServerName,
			TLSCertPEM:        in.TLSCertPEM,
			TLSKeyPEM:         in.TLSKeyPEM,
			WGPrivateKey:      in.WGPrivateKey,
			WGPublicKey:       in.WGPublicKey,
			WGPSK:             in.WGPSK,
			WGMTU:             in.WGMTU,
			SSMethod:          singbox.SSMethod(in.SSMethod),
			SSPassword:        in.SSPassword,
			SnellVersion:      in.SnellVersion,
			SnellPSK:          in.SnellPSK,
			SnellObfsMode:     singbox.SnellObfsMode(in.SnellObfsMode),
			SnellV6Mode:       singbox.SnellV6Mode(in.SnellV6Mode),
			SnellSharedPSK:    in.SnellSharedPSK,
			Unmetered:         in.Unmetered,
			SeparateCounter:   billing.RateSeparated(in.TrafficRatePct),
			Users:             users,
			Chain:             chain,
			MultiEgress:       multi,
			Egresses:          egresses,
		})

		probe := deployment.ProbeTarget{Tag: in.Tag, RealityPublicKey: in.RealityPublicKey}
		if chain != nil {
			// 落地是谁、这条链路的凭据叫什么,只在拨测失败时用得上 ——
			// 而那时它是唯一能回答「该去哪台机器、搜什么」的东西:
			// 链式拨测是三跳,断在哪一跳报出来都是同一句 EOF,
			// 其中一半的原因在另一台机器上。见 deployment.ChainProbe。
			probe.Chain = chainProbeFor(chainTarget, in.ChainCode)
		}
		for _, e := range egressProbes {
			probe.Egresses = append(probe.Egresses, deployment.EgressProbe{ID: e.ID, Seed: e.Seed, WGSlot: e.WGSlot, Label: e.Label})
		}
		probes = append(probes, probe)
	}
	return n, params, probes, nil
}

// inboundUsers 收齐一个入站上应当存在的全部凭据持有者。
//
// 两个来源:能用这个入口的真实用户,以及"别的机器链到这个入口"的链路凭据。
//
// 合并只在这一处做。漏掉链路凭据的表现分两档:不在 inbound.users 里时
// 中转主机连不上这个入口(它那边部署时拨测失败并回滚,报错落在中转机上);
// 漏在 stats 白名单里则更糟 —— 链路正常工作,而这台机器的节点用量
// 少算了经中转过来的全部流量,没有任何报错。
func (s *Service) inboundUsers(ctx context.Context, in *Inbound, pf *renderPrefetch) ([]singbox.User, error) {
	if pf.has(in.ID) {
		users := append([]singbox.User{}, pf.users[in.ID]...)
		users = append(users, pf.chain[in.ID]...)
		return append(users, pf.mieruChain[in.ID]...), nil
	}
	var users []singbox.User
	if s.users != nil {
		var err error
		if users, err = s.users.UsersForInbound(ctx, in.ID); err != nil {
			return nil, err
		}
	}
	chainUsers, err := s.store.ChainUsersForInbound(ctx, in.ID)
	if err != nil {
		return nil, err
	}
	// **Mieru 那一路的链路凭据也在这里合并。** 它是第三个来源,
	// 与前两个一样都要出现在这个落地入站的 users 与 stats.users 里。
	//
	// 真机上漏过一次:凭据没进落地的用户列表,而链路本身完全正常 ——
	// 下发中转那一侧时拨测报的是 `ssh: handshake failed: EOF`,
	// 落地那边只在日志里留一句解密失败。**两句话对不上,而报错落在
	// 另一台机器的部署记录里**,看起来完全像是链路不通。
	mieruChainUsers, err := s.store.MieruChainUsersForInbound(ctx, in.ID)
	if err != nil {
		return nil, err
	}
	users = append(users, chainUsers...)
	return append(users, mieruChainUsers...), nil
}

// chainOutbound 把一个入站的链式去向解析成渲染参数。
//
// 落地是自建入站时取 deployed_*,不取期望值 —— 与订阅同一条道理:
// 落地改协议到它部署成功之间的窗口里,按期望值渲染会让中转主机
// 拿一套还没生效的参数去连它,握手直接失败,而数据库、两台节点、
// 面板四方都是"对的"。
//
// 第二个返回值是那个已解析的落地。**它不进配置**,只在拨测失败时用来定位 ——
// 把 ResolveChainTarget 在调用方再跑一遍是可以的(纯库查询),但那样
// 「渲染用的落地」与「报错里写的落地」就成了两次独立的解析,
// 而两者不一致的表现是报错指着一台并没有参与这条链路的机器。
func (s *Service) chainOutbound(
	ctx context.Context, in *Inbound,
) (*singbox.ChainOutbound, *ChainTarget, error) {
	if !in.ChainTargetKind.Enabled() {
		return nil, nil, nil
	}
	target, err := s.store.ResolveChainTarget(ctx, in)
	if err != nil {
		return nil, nil, err
	}
	if target == nil {
		return nil, nil, nil
	}

	out, err := chainOutboundFor(target, in.ChainCode, in.ChainUUID, in.ChainSSPassword)
	if err != nil {
		return nil, nil, err
	}
	return out, target, nil
}

// chainProbeFor 把一个已解析的落地压成"拨测失败时用来定位"的那几项。
//
// 它一个字节都不进配置。存在的理由见 deployment.ChainProbe:链式拨测的
// 失败报错落在【入口机】的部署记录里,而三跳里有两跳的原因在别处 ——
// 不把落地是谁、链路凭据叫什么写出来的话,管理员手上只有一句
// 「读不到数据」,连该去哪台机器看日志都答不出来。
func chainProbeFor(target *ChainTarget, chainCode string) *deployment.ChainProbe {
	if target == nil {
		return nil
	}
	switch target.Kind {
	case ChainTargetInbound:
		t := target.Inbound
		return &deployment.ChainProbe{
			Landing:        viaPrefix(target.Via) + t.NodeName + " / " + t.DisplayName,
			Server:         t.Host,
			Port:           t.Port,
			Code:           chainCode,
			LandingSSHPort: t.NodeSSHPort,
			NoLoopback:     t.Protocol == singbox.ProtocolWireGuard,
		}
	case ChainTargetExternal:
		t := target.External
		// **外部代理不给 Code。** 那是别人的机器,我们不往上面写任何东西,
		// chain_xxxxxx 在它那里根本不存在 —— 写出来只会让人去搜一个
		// 必然搜不到的字符串,然后据此以为链路没到落地。
		return &deployment.ChainProbe{
			Landing: viaPrefix(target.Via) + t.DisplayName,
			Server:  target.Dial.Host,
			Port:    target.Dial.Port,
		}
	}
	return nil
}

// viaPrefix 把经过的透明转发写在落地前面:「经 X / 转发 → 」。拨测失败时报错落在入口机上,
// 而三台机器里哪一台出了问题,要先知道流量经过了谁。
func viaPrefix(via []string) string {
	if len(via) == 0 {
		return ""
	}
	return "经 " + strings.Join(via, " → ") + " 转发到 "
}

// chainOutboundFor 把一个已解析的落地连同链路凭据翻成出站参数。
//
// 从 chainOutbound 抽出来是为了让 Mieru 出口复用它 —— 两者的落地形态
// 完全一样(自建入站或外部代理),只是凭据挂在不同的行上。
// 各写一份的话,加一种落地来源要改两处,而漏掉其中一处的表现是
// 「sing-box 入口的出口能用、Mieru 入口的连不上」。
//
// chainCode 只用于报错定位,不进配置。
func chainOutboundFor(
	target *ChainTarget, chainCode, chainUUID, chainSSPassword string,
) (*singbox.ChainOutbound, error) {
	switch target.Kind {
	case ChainTargetInbound:
		t := target.Inbound
		// 落地是多出口入口时,链路凭据按选定的出口派生(派生只有 singbox.ChainEgressCredential 一处实现,
		// 落地渲染用户列表时走的是同一个函数)。
		chainUser := singbox.User{Code: chainCode, UUID: chainUUID, SSPassword: chainSSPassword}
		if t.Multi && t.EgressSeed != "" {
			d, err := singbox.ChainEgressCredential(chainUser, t.Protocol, t.ID, t.EgressSeed)
			if err != nil {
				return nil, fmt.Errorf("派生链路 %s 在多出口落地上的凭据: %w", chainCode, err)
			}
			chainUser = d
			chainUser.WGSlot = t.EgressWGSlot
		}
		// 出站参数由 singbox.SelfClient 一处翻译(SS 的 password 拼接在那里,与拨测、订阅共用)。
		out, err := singbox.SelfClient(t.inboundParams(), t.RealityPublicKey, chainUser, t.Host, t.Port)
		if err != nil {
			return nil, fmt.Errorf("链路 %s:%w", chainCode, err)
		}
		out.TCPFastOpen = t.TCPFastOpen
		return &out, nil

	case ChainTargetExternal:
		t := target.External
		// 协议翻译只有 externalproxy.SingBoxOutbound 一处实现,订阅、
		// 链式出口与中转拨测共用 —— 这里再照着 Params 拼一遍的话,
		// "用户客户端里的那份"与"节点上跑的那份"会各写各的,
		// 而两者不一致的表现是直连能用、走中转连不上,谁都不报错。
		// tag 留空:它由渲染那一层按 ChainTagFor 补,只能有一处给。
		out, err := externalproxy.SingBoxOutbound(
			"", "", t.Protocol, t.Server, t.Port, t.Params)
		if err != nil {
			return nil, fmt.Errorf("外部代理 %s: %w", t.DisplayName, err)
		}
		// 经透明转发过去:先按真实地址构造(没写 sni 的 TLS 线路靠它回填 server_name),再换连接目标 ——
		// 顺序反了的话握手会用转发入口的名字,落地那边直接拒绝,而直连同一条线路完全正常。
		chain := &singbox.ChainOutbound{Prebuilt: &out}
		if t.DialHost != "" {
			out.SetDial(t.DialHost, t.DialPort)
		} else if out.WG != nil {
			// 同一把密钥在一台机器上只能有一个端点:几个入口都用这条外部 WireGuard 当出口时共用一个。
			chain.ShareKey = singbox.ExternalEgressShareKey(t.ID)
		}
		return chain, nil
	}
	return nil, fmt.Errorf("未知的链式去向 %q", target.Kind)
}

// nodeParams 把一条节点记录连同它的入站投影成渲染参数。
//
// 只此一处:desiredConfig 与 Deploy 各拼一遍的话,加一个字段时
// 漏掉其中一处的表现是"配置差异里看不出变化,部署下去却全变了",
// 或者反过来 —— 两种都让 diff 失去意义,而 diff 正是管理员部署前
// 唯一能看到影响范围的地方。
func nodeParams(n *Node, inbounds []singbox.InboundParams) singbox.NodeParams {
	return singbox.NodeParams{
		APIPort:     n.APIPort,
		MemTotalMB:  n.MemTotalMB,
		MemLimitMB:  n.MemLimitMB,
		Inbounds:    inbounds,
		MieruEgress: n.mieruEgress,
	}
}

// DeployOptions 控制一次下发的前置行为。
type DeployOptions struct {
	// Repair 允许前置检查修改节点:打开 sshd 转发、装 sing-box、补探测。
	// 只有管理员在确认框里看过"会自动补齐缺失的前置条件"的那条路才传 true;
	// 协调器、巡检、Mieru 出口那一跳走的 Deploy() 一律 false —— 它们没有人在看。
	Repair bool
	// Force 为真时即使配置已一致也照样下发并重启。
	// 默认不重启:同一份配置重启一次换不来任何东西,只会踢掉全部在线连接。
	Force bool
	// SkipDial 为真时健康检查不做真实拨测(服务状态与端口监听照做),见 deployment.Request.SkipDial。
	// 只有管理员在下发确认框里显式关掉才传;自动下发一律不传 —— 没有人会去补测那个入口。
	SkipDial bool
	// autoUsers 只给自动收回 Mieru 凭据那条路用(DeployMieruChanged,R05):
	//   - 已经在跑的入口上最后一个用户也被移出时,换上占位用户而不是拒绝下发。手动下发仍按
	//     ErrMieruNoUsers 拒绝 —— 那时多半是等级配错了,应当让管理员看见;
	//   - 不做出口那一跳的自动补齐(那一步可能重启本机 sing-box)。走到这里的入口形状没变,
	//     出口那一跳与上一次下发时相同。
	autoUsers bool
}

// Deploy 把节点当前的期望状态部署到节点(不自动修复前置条件,不强制重启)。
func (s *Service) Deploy(ctx context.Context, nodeID int64) (deployment.Result, error) {
	return s.DeployWith(ctx, nodeID, DeployOptions{})
}

// DeployWith 先跑前置检查(按需修复),再进部署事务。
//
// 前置检查拦下来时节点一个字节都没动过:记一条 FAILED 的部署记录把原因与下一步
// 写清楚,但**不把节点标成 DEPLOY_FAILED** —— 那一档的意思是"下发过、坏了、
// 可能已回滚",而这里什么都没发生。配置已一致且服务在跑时默认跳过重启,
// 记一条 Unchanged 的成功记录:它是管理员点了「部署」之后唯一的反馈。
func (s *Service) DeployWith(ctx context.Context, nodeID int64, opts DeployOptions) (deployment.Result, error) {
	n, err := s.store.Get(ctx, nodeID)
	if err != nil {
		return deployment.Result{}, err
	}
	if n.Status == StatusDisabled {
		return deployment.Result{}, fmt.Errorf("节点 %s 已禁用,不能部署", n.Name)
	}
	blocked := s.blockedSingBox(ctx, nodeID)
	startedAt := time.Now().UTC()
	pre, err := s.Preflight(ctx, nodeID, PreflightOptions{Operation: OpDeploy, Repair: opts.Repair})
	if err != nil {
		return deployment.Result{}, err
	}
	done := context.WithoutCancel(ctx)
	if !pre.OK {
		blockErr := pre.BlockErr
		if blockErr == nil {
			blockErr = errors.New(pre.BlockReason)
		}
		err := fmt.Errorf("前置检查未通过:%w", blockErr)
		result := deployment.Result{
			NodeID: nodeID, Revision: n.ConfigRevision, Status: deployment.StatusFailed,
			Steps: pre.Steps(), ErrorMessage: err.Error(),
			StartedAt: startedAt, FinishedAt: time.Now().UTC(),
		}
		logDeployResult(s.logger, nodeID, result, err)
		s.saveDeployRecord(done, result)
		return result, err
	}
	if pre.ConfigUnchanged && !opts.Force {
		steps := append(pre.Steps(), deployment.Step{
			Name: "下发配置", Status: deployment.StepSkipped,
			Detail: "配置已一致,没有重启服务。要强制重新应用请用「强制重新下发」或「重启」",
		})
		result := deployment.Result{
			NodeID: nodeID, Revision: n.ConfigRevision, ConfigSHA256: n.DeployedConfigSHA256,
			Status: deployment.StatusSuccess, Steps: steps, Unchanged: true,
			StartedAt: startedAt, FinishedAt: time.Now().UTC(),
		}
		s.saveDeployRecord(done, result)
		s.finishBlockedSingBox(done, blocked, result)
		// 配置已一致:节点上跑的就是现在的期望配置,换走认证终点的那些发起方也已经切过去了。
		s.releaseChainHolds(done, nodeID, startedAt)
		return result, nil
	}

	// 前置检查可能刚装过 sing-box 或补过探测:渲染输入要按现在的记录重新取。
	n, inbounds, probes, err := s.renderInputs(ctx, nodeID)
	if err != nil {
		return deployment.Result{}, err
	}

	revision, err := s.store.NextRevision(ctx, nodeID)
	if err != nil {
		return deployment.Result{}, err
	}

	req := deployment.Request{
		NodeID:      nodeID,
		Params:      nodeParams(n, inbounds),
		Probes:      probes,
		SSHPort:     n.SSHPort,
		Revision:    revision,
		ConfigInRAM: n.ConfigInRAM,
		SkipDial:    opts.SkipDial,
	}

	result, deployErr := s.deployer.Deploy(ctx, req)
	// 前置检查的步骤拼在最前面:管理员读的是一条时间线,而那几步确实发生在前面。
	result.Steps = append(pre.Steps(), result.Steps...)
	result.StartedAt = startedAt

	// **收尾与调用方的 ctx 解绑。**
	//
	// deployer.Deploy 一返回,节点上的状态就已经定了 —— 要么新配置在跑,
	// 要么已经回滚(rollback 自己也用 WithoutCancel,理由一模一样)。
	// 那个事实必须落库,而它与"谁还在等这个响应"没有任何关系。
	//
	// 不解绑的后果分两侧,成功那一侧更坏:MarkDeployed 没跑,入站的
	// deployed_protocol 停在旧值,那个入口会从所有人的订阅里消失、或者
	// 下发一份与节点上不符的参数,而节点上跑的是新配置 —— 数据库、节点、
	// 面板三方各说各话,没有任何一层报错。失败那一侧则是既没有部署记录、
	// 节点状态也没标失败,管理员在面板上看不到任何痕迹,只能去翻系统日志。
	//
	// 生产上真的发生过:一次 chain_apply 被中途掐断,日志里只剩三行
	// context canceled。上游的 longOperation 现在也解绑了,这里是第二道 ——
	// Deploy 还有协调器与巡检两条调用路径,不能靠调用方替它守住。

	// 结局先落日志再落库。Save 还有别的失败方式(数据库锁、磁盘满),
	// 而部署恰恰是最不能没有痕迹的那种操作 —— 它重启服务、踢掉全部在线连接。
	logDeployResult(s.logger, nodeID, result, deployErr)

	s.saveDeployRecord(done, result)

	if deployErr != nil {
		// 失去单活动主控锁而停在中途(G02):节点的事实由新的持锁实例去协调,这个实例不再改节点状态 ——
		// 「部署失败」那一档的意思是下发过、坏了、可能已回滚,而这里两件事都不确定。
		if sshx.IsFenced(deployErr) {
			s.logger.Warn("失去单活动主控锁,这次下发停在中途;不标记部署失败,由新的持锁实例重新协调",
				"node_id", nodeID, "error", firstLine(deployErr.Error(), 200))
			return result, deployErr
		}
		if err := s.store.MarkDeployFailed(done, nodeID); err != nil {
			s.logger.Error("标记节点部署失败状态出错", "node_id", nodeID, "error", err)
		}
		return result, deployErr
	}
	// 各入站的生效协议与 TFO 在这里才落库:部署成功之前订阅一直下发旧的那一套。
	//
	// 传的是【这次真的渲染进配置的那些入站】,不是数据库里的全部 ——
	// 停用或删掉的入站部署成功之后节点上就没有它了,MarkDeployed 会
	// 顺手把它们的 deployed_* 清空,让它们退出订阅。
	deployed := make([]DeployedInbound, 0, len(inbounds))
	for _, in := range inbounds {
		deployed = append(deployed, DeployedInbound{
			ID:             in.ID,
			Protocol:       in.Protocol,
			SSMethod:       string(in.SSMethod),
			TCPFastOpen:    in.TCPFastOpen,
			SnellVersion:   in.SnellVersion,
			SnellObfsMode:  string(in.SnellObfsMode),
			SnellV6Mode:    string(in.SnellV6Mode),
			SnellSharedPSK: in.SnellSharedPSK,
			Unmetered:      in.Unmetered,
			TLSMode:        string(in.TLSMode),
			TLSServerName:  in.TLSServerName,
			TLSCertPEM:     in.TLSCertPEM,
			WGPublicKey:    in.WGPublicKey,
			WGPSK:          in.WGPSK,
			WGMTU:          in.WGMTU,
			// 多出口入口上的用户名本来就带「@入口#出口」后缀,计数器天然按入口分开,倍率一直生效;
			// WireGuard 入口同理,名字永远带着入口 id。
			RateSeparated: in.SeparateCounter || in.MultiEgress || in.Protocol == singbox.ProtocolWireGuard,
			MultiEgress:   in.MultiEgress,
			EgressIDs:     egressIDsOf(in.Egresses),
		})
	}
	if err := s.store.MarkDeployed(done, nodeID, result.ConfigSHA256, deployed); err != nil {
		s.logger.Error("记录部署成功状态出错", "node_id", nodeID, "error", err)
	} else {
		s.finishBlockedSingBox(done, blocked, result)
	}
	s.releaseChainHolds(done, nodeID, startedAt)
	s.wakeQueuedDependents(done, nodeID, deployed)
	return result, nil
}

// wakeQueuedDependents 在一台机器的 sing-box 成功下发之后,叫醒【已经排在下发队列里】的上游。
//
// 典型情形是落地换了证书(AnyTLS 自签重新生成、正式证书续期换了私钥):改证书时发起方已被标脏,但落地还没下发,
// 发起方被「落地未同步」那道闸拦下、进了 RETRY 退避(最长 30 分钟)。落地这边一下发成功,新证书就生效了,
// 而发起方还固定着旧公钥 —— 不叫醒的话,那条链要一直断到退避到期。
// 只叫醒队列里本来就有的行(不新排任何下发):没排着的上游没有欠着的改动,下发它只会白连一次。
// BLOCKED 的不碰:那是回滚过的,要管理员自己看。
func (s *Service) wakeQueuedDependents(ctx context.Context, nodeID int64, deployed []DeployedInbound) {
	if len(deployed) == 0 || s.trigger == nil {
		return
	}
	refs := make([]chaingraph.Ref, 0, len(deployed))
	for _, in := range deployed {
		refs = append(refs, chaingraph.Ref{Kind: chaingraph.KindSingBox, ID: in.ID})
	}
	im, err := s.store.collectImpact(ctx, s.store.db, refs)
	if err != nil {
		s.logger.Warn("查依赖这台机器的上游失败", "node_id", nodeID, "error", err)
		return
	}
	for kind, ids := range map[string][]int64{
		applyintent.SingBox: keys(im.singbox), applyintent.Relays: keys(im.relays), applyintent.Realm: keys(im.realm),
	} {
		queued, err := s.store.queuedNodes(ctx, kind, nodeID, ids)
		if err != nil {
			s.logger.Warn("读下发队列失败", "node_id", nodeID, "error", err)
			continue
		}
		if len(queued) > 0 {
			s.logger.Info("落地已下发,叫醒排在队列里的上游", "node_id", nodeID, "kind", kind, "nodes", queued)
			s.wake(kind, queued...)
		}
	}
}

// releaseChainHolds 在这台机器的 sing-box 成功下发(或确认配置已一致)之后,放掉它上面的发起方在
// 旧认证终点上保留的链路凭据,并在同一个事务里把那些终点记成要重新下发(撤掉凭据,G01)。
//
// 只放「这次下发开始之前记下的」:之后才改的关系,这次渲染出来的配置里还没有,远端仍按旧参数在连旧终点。
// 失败只记日志 —— 保留的凭据多留一会儿只是晚一点收回,下一次这台机器下发成功时会再试。
func (s *Service) releaseChainHolds(ctx context.Context, nodeID int64, startedAt time.Time) {
	cut := holdTime(startedAt)
	tx, err := s.store.db.BeginTx(ctx, nil)
	if err != nil {
		s.logger.Error("放掉旧终点上保留的链路凭据失败", "node_id", nodeID, "error", err)
		return
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `
		SELECT DISTINCT i.node_id FROM chain_credential_holds h
		  JOIN node_inbounds i ON i.id = h.landing_inbound_id
		 WHERE h.source_node_id = ? AND h.created_at < ?`, nodeID, cut)
	if err != nil {
		s.logger.Error("放掉旧终点上保留的链路凭据失败", "node_id", nodeID, "error", err)
		return
	}
	var landings []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err == nil {
			landings = append(landings, id)
		}
	}
	rows.Close()
	res, err := tx.ExecContext(ctx, `DELETE FROM chain_credential_holds WHERE source_node_id = ? AND created_at < ?`, nodeID, cut)
	if err != nil {
		s.logger.Error("放掉旧终点上保留的链路凭据失败", "node_id", nodeID, "error", err)
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return
	}
	if err := applyintent.Record(ctx, tx, applyintent.SingBox, landings...); err != nil {
		s.logger.Error("记录旧终点的下发意图失败", "node_id", nodeID, "error", err)
		return
	}
	if err := tx.Commit(); err != nil {
		s.logger.Error("放掉旧终点上保留的链路凭据失败", "node_id", nodeID, "error", err)
		return
	}
	s.logger.Info("发起方已切到新的认证终点,旧终点上保留的链路凭据进入撤除", "node_id", nodeID, "landings", landings)
	s.wake(applyintent.SingBox, landings...)
}

// wake 让协调器立刻知道队列里多了几行(意图已经在库里了);没有接协调器时退回到普通标脏。
func (s *Service) wake(kind string, nodeIDs ...int64) {
	if len(nodeIDs) == 0 || s.trigger == nil {
		return
	}
	if w, ok := s.trigger.(applyintent.Waker); ok {
		w.WakeIntent(kind, nodeIDs...)
		return
	}
	switch kind {
	case applyintent.Relays:
		s.trigger.MarkRelaysDirty(nodeIDs...)
	case applyintent.Realm:
		s.trigger.MarkRealmDirty(nodeIDs...)
	default:
		s.trigger.MarkDirty(nodeIDs...)
	}
}

// saveDeployRecord 落一条部署记录;没接部署记录存储(测试环境)时静默跳过。
func (s *Service) saveDeployRecord(ctx context.Context, result deployment.Result) {
	if s.deployStore == nil {
		return
	}
	if _, err := s.deployStore.Save(ctx, result); err != nil {
		s.logger.Error("保存部署记录失败", "node_id", result.NodeID, "error", err)
	}
}

// RestartService 重启节点上的 sing-box。
//
// 注意:这是运维用的直接重启,不经过部署事务,因此不会自动同步流量。
// 常规的用户变更必须走 Deploy。
func (s *Service) RestartService(ctx context.Context, nodeID int64) error {
	return s.pool.Do(ctx, nodeID, func(client *sshx.Client) error {
		init, err := deployment.DetectInit(ctx, client)
		if err != nil {
			return err
		}
		if err := init.Restart(ctx, client, s.layout); err != nil {
			return err
		}
		time.Sleep(2 * time.Second)
		active, state, err := init.IsActive(ctx, client, s.layout)
		if err != nil {
			return err
		}
		if !active {
			return fmt.Errorf("重启后服务状态为 %q,最近日志:\n%s",
				state, init.RecentLogs(ctx, client, s.layout, 20))
		}
		return nil
	})
}

// Deployments 返回某节点的部署记录。
func (s *Service) Deployments(ctx context.Context, nodeID int64, limit int) ([]deployment.Record, error) {
	return s.deployStore.ListByNode(ctx, nodeID, limit)
}

// RecentDeployments 返回全局最近的部署记录。
func (s *Service) RecentDeployments(ctx context.Context, limit int) ([]deployment.Record, error) {
	return s.deployStore.ListRecent(ctx, limit)
}

// renderPrefetch 是节点列表一次批量取好的全部入口凭据(VNext PERF03)。
//
// 列表要逐台渲染期望配置算哈希,而每个入口原来要查三次(用户、链式凭据、Mieru 出口凭据):
// 5 台 × 20 个入口就是 300 多条查询,PG 下每条都有一次网络往返(5 台就 280 ms)。
// 这里一次各取一批,渲染时从内存拿。**取法与逐个查是同一份代码**(单个就是只有一个 id 的批量),
// 预取之后才建出来的入口(ids 里没有)照常逐个去查。
type renderPrefetch struct {
	ids                      map[int64]bool
	users, chain, mieruChain map[int64][]singbox.User
}

func (pf *renderPrefetch) has(id int64) bool { return pf != nil && pf.ids[id] }

// batchUserProvider 是 UserProvider 的可选批量版(*user.Store 实现了它)。
type batchUserProvider interface {
	UsersForInbounds(ctx context.Context, inboundIDs []int64) (map[int64][]singbox.User, error)
}

func (s *Service) prefetchRender(ctx context.Context, nodes []*Node) (*renderPrefetch, error) {
	batch, ok := s.users.(batchUserProvider)
	if s.users != nil && !ok {
		return nil, nil // 测试里的简化实现没有批量版:逐个查
	}
	pf := &renderPrefetch{ids: map[int64]bool{}}
	var ids []int64
	for _, n := range nodes {
		if n.Role.IsRelay() {
			continue
		}
		for _, in := range n.Inbounds {
			if in.Enabled && !pf.ids[in.ID] {
				pf.ids[in.ID] = true
				ids = append(ids, in.ID)
			}
		}
	}
	var err error
	if batch != nil {
		if pf.users, err = batch.UsersForInbounds(ctx, ids); err != nil {
			return nil, err
		}
	}
	if pf.chain, err = s.store.ChainUsersForInbounds(ctx, ids); err != nil {
		return nil, err
	}
	if pf.mieruChain, err = s.store.MieruChainUsersForInbounds(ctx, ids); err != nil {
		return nil, err
	}
	return pf, nil
}

func egressIDsOf(list []singbox.EgressParams) []int64 {
	out := make([]int64, 0, len(list))
	for _, e := range list {
		out = append(out, e.ID)
	}
	return out
}
