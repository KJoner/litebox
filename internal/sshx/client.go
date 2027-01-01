package sshx

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

var (
	ErrHostKeyMismatch = errors.New("节点主机密钥与已固定的值不一致,可能存在中间人攻击")
	ErrNotConnected    = errors.New("SSH 连接不可用")
	// ErrTCPForwardingDisabled 表示节点 sshd 拒绝开 direct-tcpip 通道。
	// 用哨兵错误而不是让上层去匹配字符串:判断只能有一处,
	// 而 OpenSSH 的措辞不在我们手里。
	ErrTCPForwardingDisabled = errors.New("节点 sshd 未允许 TCP 转发(AllowTcpForwarding no)")
)

// Target 描述一个 SSH 连接目标。
type Target struct {
	Host string
	Port int
	User string
	// PrivateKeyPEM 是 PEM 编码的私钥明文。调用方负责先用主密钥解密。
	// 可以给多把:引导新节点时主控本机可能有若干候选私钥,逐把试。
	PrivateKeyPEM string
	// ExtraPrivateKeys 是额外的候选私钥,与 PrivateKeyPEM 一起按顺序尝试。
	ExtraPrivateKeys []string
	// Password 是口令认证。只用于把面板公钥装进新节点的那一次连接,
	// 绝不落库 —— 面板持有节点 root 权限,存下口令等于把爆炸半径又放大一圈。
	Password string
	// KnownHostKey 是已固定的节点主机公钥(base64 的 wire 格式)。
	// 为空表示首次连接,采用 TOFU:接受本次密钥并通过 OnHostKey 回传固定。
	KnownHostKey string
	// OnHostKey 在首次连接固定主机密钥时调用,由调用方负责持久化。
	OnHostKey func(hostKey string) error
	// OnConnected 只在连接池新连接完成主机身份校验和用户认证后调用。
	// 候选地址试连、认证失败及复用已有连接均不触发。
	OnConnected func(context.Context) error
}

// TargetCheck 是一次候选连接参数验证的结果。
type TargetCheck struct {
	// HostKey 是对方出示的主机公钥(base64 wire 格式),Fingerprint 是它的 SHA256 指纹。
	HostKey     string `json:"host_key"`
	Fingerprint string `json:"fingerprint"`
	DialedIP    string `json:"dialed_ip"`
	Uname       string `json:"uname"`
}

// VerifyTarget 用候选参数真的连一次、认证通过、跑一条命令,并把对方的主机密钥带回来。
//
// **不比对 KnownHostKey**:改地址的场景里"密钥对不对得上"正是要让管理员看的东西 ——
// 同一台机器换地址密钥不变,换成 / 重装了一台机器密钥一定变。所以这里一律收下
// 本次出示的密钥交给调用方去比,而不是在握手里直接拒掉。它只用于保存之前的验证,
// 不进连接池,也不固定任何东西。
func VerifyTarget(ctx context.Context, target Target, timeout time.Duration) (TargetCheck, error) {
	var check TargetCheck
	target.KnownHostKey = ""
	target.OnHostKey = func(hostKey string) error {
		check.HostKey = hostKey
		check.Fingerprint = Fingerprint(hostKey)
		return nil
	}
	client, err := Dial(ctx, target, timeout)
	if err != nil {
		return check, err
	}
	defer client.Close()
	check.DialedIP = client.DialedIP()
	res, err := client.Run(ctx, NewCommand("uname", "-a"))
	if err != nil {
		return check, err
	}
	check.Uname = strings.TrimSpace(res.Stdout)
	return check, nil
}

// Fingerprint 把库里存的主机公钥(base64 wire 格式)转成 OpenSSH 风格的 SHA256 指纹。
// 认不出来时返回空串 —— 给人看的东西,宁可不显示也不显示一个错的。
func Fingerprint(hostKeyB64 string) string {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(hostKeyB64))
	if err != nil || len(raw) == 0 {
		return ""
	}
	key, err := ssh.ParsePublicKey(raw)
	if err != nil {
		return ""
	}
	return ssh.FingerprintSHA256(key)
}

func (t Target) address() string {
	return net.JoinHostPort(t.Host, strconv.Itoa(t.Port))
}

// Client 是一个到节点的 SSH 连接,内部持有原生 ssh.Client。
type Client struct {
	target Target
	ssh    *ssh.Client
	// dialedIP 是本次实际连上的地址。Host 是 IP 字面量时与它相同;
	// Host 是域名时它是那一刻解析到的结果 —— 连接池靠它发现域名改指向了。
	dialedIP string
	// fenceGen 是这条连接此刻在为哪一代运行锁干活(G02):连接池在每次 Do 期间设上,用完清零。
	// 0 表示不比世代(连接池以外直接拨的连接:验证候选地址、引导)。
	fenceGen uint64
}

// Host 返回连接目标里配置的地址,可能是 IP 字面量,也可能是域名。
func (c *Client) Host() string {
	if c == nil {
		return ""
	}
	return c.target.Host
}

// DialedIP 返回这条连接实际连上的 IP。
func (c *Client) DialedIP() string {
	if c == nil {
		return ""
	}
	return c.dialedIP
}

// HostIsDomain 表示这个节点填的是域名而不是 IP 字面量。
func (c *Client) HostIsDomain() bool {
	return c != nil && net.ParseIP(c.target.Host) == nil && c.target.Host != ""
}

// ResolveHost 把节点地址解析成可以直接拨的 IPv4 列表。
//
// 只查 A 记录。面板的管理通道(SSH、探测、安装、部署、流量同步、资源采集)
// 一律走 IPv4 —— 双栈里只留一条管理通道,不然"节点连不上"这件事会出现两种
// 互相矛盾的结论,而两条路各报各的错。域名只有 AAAA 时在这里直接说清楚,
// 不要让它退化成一个含糊的连接超时。
func ResolveHost(ctx context.Context, host string, timeout time.Duration) ([]string, error) {
	if ip := net.ParseIP(host); ip != nil {
		return []string{host}, nil
	}
	if timeout <= 0 {
		timeout = DefaultDialTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	addrs, err := net.DefaultResolver.LookupIP(ctx, "ip4", host)
	if err != nil {
		return nil, fmt.Errorf("解析节点域名 %s: %w", host, err)
	}
	ips := make([]string, 0, len(addrs))
	for _, a := range addrs {
		if v4 := a.To4(); v4 != nil {
			ips = append(ips, v4.String())
		}
	}
	if len(ips) == 0 {
		return nil, fmt.Errorf("域名 %s 没有解析到 IPv4 地址(A 记录);"+
			"面板的管理通道只走 IPv4,请改填 IPv4 地址或给这个域名加上 A 记录", host)
	}
	return ips, nil
}

// Dial 建立一条新的 SSH 连接。
func Dial(ctx context.Context, target Target, timeout time.Duration) (*Client, error) {
	auth, err := authMethods(target)
	if err != nil {
		return nil, err
	}

	cfg := &ssh.ClientConfig{
		User:            target.User,
		Auth:            auth,
		HostKeyCallback: hostKeyCallback(target),
		Timeout:         timeout,
	}

	// 自己解析而不是把域名直接交给 dialer:必须知道这次连的是哪个 IP,
	// 否则域名改指向之后,连接池没有任何依据判断手上这条连接是不是已经过时。
	ips, err := ResolveHost(ctx, target.Host, timeout)
	if err != nil {
		return nil, err
	}

	// 用 DialContext 建 TCP,以便调用方的 ctx 能中断建连。
	// 多条 A 记录时逐个试,与 dialer 直接吃域名时的行为一致。
	dialer := &net.Dialer{Timeout: timeout}
	var conn net.Conn
	var dialedIP string
	var lastErr error
	for _, ip := range ips {
		addr := net.JoinHostPort(ip, strconv.Itoa(target.Port))
		c, err := dialer.DialContext(ctx, "tcp", addr)
		if err != nil {
			lastErr = err
			continue
		}
		conn, dialedIP = c, ip
		break
	}
	if conn == nil {
		return nil, fmt.Errorf("连接 %s: %w", target.address(), lastErr)
	}

	sshConn, chans, reqs, err := ssh.NewClientConn(conn, target.address(), cfg)
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("SSH 握手 %s: %w", target.address(), err)
	}
	return &Client{
		target:   target,
		ssh:      ssh.NewClient(sshConn, chans, reqs),
		dialedIP: dialedIP,
	}, nil
}

// authMethods 组装认证方式:先公钥后口令。
//
// ValidatePrivateKey 判断一段文本是不是面板真的能用的私钥:能解析,且不带口令。
//
// 放在写入路径上(新建 / 编辑节点)而不是等到连接时:一把解不开的私钥被静默
// 存进库之后,面板每一次操作(测试 SSH、探测、算配置差异)都会失败,而报错
// 是同一句 `ssh: no key found` —— 它指向的是私钥内容,可管理员在表单上看到的
// 是一个空框(私钥从不回显),于是只能对着"节点连不上"从头猜。生产上撞到过。
//
// `ssh: no key found` 的真实来源几乎都不是"密钥丢了":误把【公钥】(.pub,一行
// ssh-ed25519/ssh-rsa 开头)或 PuTTY 的 .ppk 贴了进来、复制时被截断、整段被
// 贴成了一行 —— 全都得到这同一句。带口令的私钥则是另一回事:面板无人值守,
// 输不了口令,存进去同样每次都失败,所以一并在这里挡掉。空串合法:它表示
// "这个节点用面板专用密钥",是新节点的常态。
func ValidatePrivateKey(pemText string) error {
	if strings.TrimSpace(pemText) == "" {
		return nil
	}
	_, err := ssh.ParsePrivateKey([]byte(pemText))
	if err == nil {
		return nil
	}
	var missing *ssh.PassphraseMissingError
	if errors.As(err, &missing) {
		return errors.New("这把 SSH 私钥带口令,而面板无人值守、无法在连接时输入口令。" +
			"请改用一把不带口令的私钥,或留空以改用面板专用密钥")
	}
	return fmt.Errorf("这不是一把合法的 SSH 私钥(%w)。"+
		"常见原因:误把【公钥】(.pub 内容,一行 ssh-ed25519 / ssh-rsa 开头)"+
		"或 PuTTY 的 .ppk 贴了进来,又或者复制时被截断、被贴成了一行。"+
		"请粘贴完整的 PEM 私钥(从 -----BEGIN ... PRIVATE KEY----- 到 -----END ... PRIVATE KEY-----);"+
		"留空则改用面板专用密钥", err)
}

// 口令同时注册 password 与 keyboard-interactive 两种方法 ——
// 相当一部分 sshd 只开了后者(PAM 走 keyboard-interactive),
// 只注册 password 会在那些机器上直接认证失败,而报错看起来像密码错了。
func authMethods(target Target) ([]ssh.AuthMethod, error) {
	var signers []ssh.Signer
	var parseErrs []string

	keys := make([]string, 0, 1+len(target.ExtraPrivateKeys))
	if target.PrivateKeyPEM != "" {
		keys = append(keys, target.PrivateKeyPEM)
	}
	keys = append(keys, target.ExtraPrivateKeys...)

	for i, pem := range keys {
		if strings.TrimSpace(pem) == "" {
			continue
		}
		signer, err := ssh.ParsePrivateKey([]byte(pem))
		if err != nil {
			parseErrs = append(parseErrs, fmt.Sprintf("第 %d 把: %v", i+1, err))
			continue
		}
		signers = append(signers, signer)
	}

	var methods []ssh.AuthMethod
	if len(signers) > 0 {
		methods = append(methods, ssh.PublicKeys(signers...))
	}
	if target.Password != "" {
		password := target.Password
		methods = append(methods,
			ssh.Password(password),
			ssh.KeyboardInteractive(func(name, instruction string, questions []string, echos []bool) ([]string, error) {
				answers := make([]string, len(questions))
				for i := range answers {
					answers[i] = password
				}
				return answers, nil
			}),
		)
	}

	if len(methods) == 0 {
		if len(parseErrs) > 0 {
			return nil, fmt.Errorf("没有可用的 SSH 私钥(%s)", strings.Join(parseErrs, ";"))
		}
		return nil, errors.New("未提供任何 SSH 认证方式(私钥或口令)")
	}
	return methods, nil
}

// hostKeyCallback 实现 TOFU:首次连接固定密钥,之后严格比对。
// 不使用 InsecureIgnoreHostKey —— 主控持有节点 root 权限,
// 被中间人接管等同于全部节点失守。
func hostKeyCallback(target Target) ssh.HostKeyCallback {
	return func(hostname string, remote net.Addr, key ssh.PublicKey) error {
		presented := base64.StdEncoding.EncodeToString(key.Marshal())
		if target.KnownHostKey == "" {
			if target.OnHostKey != nil {
				return target.OnHostKey(presented)
			}
			return nil
		}
		if presented != target.KnownHostKey {
			return fmt.Errorf("%w(节点 %s,算法 %s)", ErrHostKeyMismatch, hostname, key.Type())
		}
		return nil
	}
}

// Run 执行一条远程命令并返回结果。命令必须通过 NewCommand 构造。
func (c *Client) Run(ctx context.Context, cmd Command) (Result, error) {
	return c.RunInput(ctx, cmd, nil)
}

// RunInput 与 Run 相同,另把 stdin 交给远端进程。
//
// 要交给远端程序的【数据】(比如出站探测的目标列表)走 stdin 而不是命令行参数:
// 命令行只剩固定的程序路径,数据里有什么字符都不经过远端 shell。
func (c *Client) RunInput(ctx context.Context, cmd Command, stdin []byte) (Result, error) {
	if c == nil || c.ssh == nil {
		return Result{}, ErrNotConnected
	}
	if err := checkFence(c.fenceGen); err != nil {
		return Result{Command: cmd.String()}, err
	}
	session, err := c.ssh.NewSession()
	if err != nil {
		return Result{}, fmt.Errorf("创建 SSH 会话: %w", err)
	}
	defer session.Close()

	var stdout, stderr bytes.Buffer
	session.Stdout = &stdout
	session.Stderr = &stderr
	if stdin != nil {
		session.Stdin = bytes.NewReader(stdin)
	}

	line := cmd.String()
	done := make(chan error, 1)
	go func() { done <- session.Run(line) }()

	select {
	case <-ctx.Done():
		// 远端命令没有原生的取消机制,只能关掉会话让它随连接一起终止。
		session.Signal(ssh.SIGKILL)
		session.Close()
		return Result{Command: line}, ctx.Err()
	case runErr := <-done:
		result := Result{
			Command: line,
			Stdout:  stdout.String(),
			Stderr:  stderr.String(),
		}
		if runErr != nil {
			var exitErr *ssh.ExitError
			if errors.As(runErr, &exitErr) {
				result.ExitCode = exitErr.ExitStatus()
				return result, nil // 非零退出码不是传输错误,交给调用方判断
			}
			return result, fmt.Errorf("执行远程命令: %w", runErr)
		}
		return result, nil
	}
}

// RunCheck 执行命令并在退出码非零时返回错误。
func (c *Client) RunCheck(ctx context.Context, cmd Command) (Result, error) {
	result, err := c.Run(ctx, cmd)
	if err != nil {
		return result, err
	}
	return result, result.Err()
}

// DialThrough 通过 SSH 通道建立到指定地址的 TCP 连接。
// 地址在节点侧解析,因此 127.0.0.1 指的是节点的回环口。
// 这是访问节点上仅监听回环的 V2Ray API 的方式,也是从节点出口
// 探测 REALITY 握手目标的方式。
func (c *Client) DialThrough(network, addr string) (net.Conn, error) {
	if c == nil || c.ssh == nil {
		return nil, ErrNotConnected
	}
	if err := checkFence(c.fenceGen); err != nil {
		return nil, err
	}
	conn, err := c.ssh.Dial(network, addr)
	if err != nil && strings.Contains(err.Error(), "administratively prohibited") {
		// sshd 关掉 AllowTcpForwarding 时给的原文是
		// `ssh: rejected: administratively prohibited (open failed)` ——
		// 它既不提是哪个配置项,也不提该去哪台机器上改,而命令执行
		// (session 通道)完全不受影响,所以「测试 SSH」和「探测」照常通过。
		// 三个调用方都会撞上同一堵墙,所以在唯一的出口处一次性说清楚。
		return nil, fmt.Errorf("%w:到 %s 的通道被节点拒绝(%v)。"+
			"面板读流量、从节点出口实测 REALITY 握手目标、部署时拨测 VLESS "+
			"都要经这条通道。到节点详情里点一次「安装 sing-box」,"+
			"面板会自动打开它并 reload sshd(不断开任何已有连接);"+
			"也可以自己把节点 /etc/ssh/sshd_config 里的 "+
			"AllowTcpForwarding 改成 yes",
			ErrTCPForwardingDisabled, addr, err)
	}
	return conn, err
}

// Upload 通过 SFTP 上传数据到远端路径,并设置权限。
func (c *Client) Upload(ctx context.Context, remotePath string, data []byte, mode uint32) error {
	return c.UploadReader(ctx, remotePath, bytes.NewReader(data), mode)
}

// UploadReader 与 Upload 相同,只是内容从 r 流式读出 —— 大文件(节点二进制)不必先整份读进内存。
func (c *Client) UploadReader(ctx context.Context, remotePath string, r io.Reader, mode uint32) error {
	if c == nil || c.ssh == nil {
		return ErrNotConnected
	}
	if err := checkFence(c.fenceGen); err != nil {
		return err
	}
	// 开启并发写:sing-box 二进制约 28MB,串行写(每次一个 32KB 请求、
	// 等一个往返)在跨洲链路上要跑两分多钟,并发后受带宽而非 RTT 限制。
	client, err := sftp.NewClient(c.ssh,
		sftp.UseConcurrentWrites(true),
		sftp.MaxConcurrentRequestsPerFile(64),
	)
	if err != nil {
		return fmt.Errorf("建立 SFTP 会话: %w", err)
	}
	defer client.Close()

	f, err := client.Create(remotePath)
	if err != nil {
		return fmt.Errorf("创建远端文件 %s: %w", remotePath, err)
	}
	// 用 ReadFrom 而非 Write:只有前者会走 pkg/sftp 的并发写路径。
	if _, err := f.ReadFrom(r); err != nil {
		f.Close()
		return fmt.Errorf("写入远端文件 %s: %w", remotePath, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("关闭远端文件 %s: %w", remotePath, err)
	}
	if err := client.Chmod(remotePath, fileMode(mode)); err != nil {
		return fmt.Errorf("设置远端文件权限 %s: %w", remotePath, err)
	}
	return nil
}

// Artifact 是主控上一份要分发到节点的文件:路径、大小与按内容算的哈希(VNext CORE03)。
type Artifact struct {
	Path   string
	Size   int64
	SHA256 string
}

// ErrArtifactChanged 表示文件在算完哈希之后被换掉了(上传途中重新构建了一份)。
var ErrArtifactChanged = errors.New("主控上的二进制在上传过程中被替换了,请重试")

// UploadArtifact 把主控本地的一份文件流式传到 remotePath,边传边核对哈希,内容不整份进内存。
//
// 核对不上时返回 ErrArtifactChanged,调用方照常删掉临时文件 —— 那份东西不是
// 管理员以为的那一版,换上去的话卡片上的「可升级」与节点上的实际版本就对不上了。
func (c *Client) UploadArtifact(ctx context.Context, a Artifact, remotePath string, mode uint32) error {
	f, err := os.Open(a.Path)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	// 套一层 LimitReader 不只是封顶:pkg/sftp 只有从 reader 上问得出剩余字节数时才走并发写
	// (*io.LimitedReader 是它认的形状之一),裸的 TeeReader 会退回串行写 —— 跨洲链路上
	// 一个 28MB 的二进制要多传两分钟。
	if err := c.UploadReader(ctx, remotePath, io.LimitReader(io.TeeReader(f, h), a.Size), mode); err != nil {
		return err
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != a.SHA256 {
		return fmt.Errorf("%w(期望 %.12s,实际传上去的是 %.12s)", ErrArtifactChanged, a.SHA256, got)
	}
	return nil
}

// Download 通过 SFTP 读取远端文件。
func (c *Client) Download(ctx context.Context, remotePath string) ([]byte, error) {
	if c == nil || c.ssh == nil {
		return nil, ErrNotConnected
	}
	if err := checkFence(c.fenceGen); err != nil {
		return nil, err
	}
	client, err := sftp.NewClient(c.ssh)
	if err != nil {
		return nil, fmt.Errorf("建立 SFTP 会话: %w", err)
	}
	defer client.Close()

	f, err := client.Open(remotePath)
	if err != nil {
		return nil, fmt.Errorf("打开远端文件 %s: %w", remotePath, err)
	}
	defer f.Close()
	return io.ReadAll(f)
}

// Redial 用同一组连接参数新开一条连接,调用方负责 Close。
//
// 存在的理由只有一个:sshd 在 accept 那一刻就把配置解析进了这条连接的子进程,
// 之后 reload 只对**新建**的连接生效。所以凡是"改了 sshd 配置再验证它生效没有"
// 的场景,都必须换一条连接来验 —— 拿原来那条去测,无论配置改得多正确都一定失败。
func (c *Client) Redial(ctx context.Context, timeout time.Duration) (*Client, error) {
	if c == nil || c.ssh == nil {
		return nil, ErrNotConnected
	}
	if timeout <= 0 {
		timeout = DefaultDialTimeout
	}
	if err := checkFence(c.fenceGen); err != nil {
		return nil, err
	}
	nc, err := Dial(ctx, c.target, timeout)
	if nc != nil {
		nc.fenceGen = c.fenceGen
	}
	return nc, err
}

// Alive 通过一次轻量远程命令确认连接仍然可用。
func (c *Client) Alive(ctx context.Context) bool {
	if c == nil || c.ssh == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	result, err := c.Run(ctx, NewCommand("true"))
	return err == nil && result.ExitCode == 0
}

func (c *Client) Close() error {
	if c == nil || c.ssh == nil {
		return nil
	}
	return c.ssh.Close()
}
