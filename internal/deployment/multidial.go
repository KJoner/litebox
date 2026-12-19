package deployment

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/litebox/litebox/internal/singbox"
	"github.com/litebox/litebox/internal/sshx"
)

// 多出口入站的拨测(v23.5)。
//
// 每个出口用派生凭据各拨一次 —— 只拨一个等于对其余出口什么都没验证过,而一个凭据派生错、或者路由规则
// 把它指到别处的出口,在别的出口的拨测里一点都看不出来。
//
// 只起一个探测客户端:它的 mixed 入站按 SOCKS5 用户名(e<出口 id>)分流到各自的出站,出站里是那个出口的
// 派生凭据。逐个出口起一个客户端的话,13 个出口要上传、启动、等端口 13 遍。
//
// 判定:**全部出口都不通才算失败并回滚**;部分不通记在成功那一步的详情里并点名。入口本身(REALITY、
// 服务端 PSK、监听)坏了时全部出口一起不通;只有一部分不通说明问题在那几个出口自己那一跳(家宽出口掉线、
// 外部代理认证换了),回滚整台机器换不来任何东西,还会把别的出口的用户一起踢掉。

// multiDialParallel 是同时拨的出口数。每一次拨测都占一条 SSH 通道与探测客户端的一个连接。
const multiDialParallel = 4

func hasRealUser(in singbox.InboundParams) bool {
	_, ok := multiProbeUser(in)
	return ok
}

// multiProbeUser 挑一个真实用户(不是链路凭据)来派生拨测凭据:按用户代码排序取第一个有这份基础凭据的。
func multiProbeUser(in singbox.InboundParams) (singbox.User, bool) {
	if wgInbound(in) {
		u, err := singbox.WGProbeUser(in.WGPrivateKey)
		return u, err == nil
	}
	users := make([]singbox.User, len(in.Users))
	copy(users, in.Users)
	sort.Slice(users, func(i, j int) bool { return users[i].Code < users[j].Code })
	for _, u := range users {
		if u.Link {
			continue
		}
		// 有没有这份基础凭据按能力表里的凭据种类问,不按协议名猜(Snell 的是 userkey,不是 UUID)。
		if in.Protocol.Caps().Credential.Of(u) == "" {
			continue
		}
		return u, true
	}
	return singbox.User{}, false
}

type egressDial struct {
	probe  EgressProbe
	user   string
	pass   string
	detail string
	err    error
}

func (d *Deployer) checkDialEgresses(
	ctx context.Context, client *sshx.Client, inbound singbox.InboundParams, target ProbeTarget, init InitSystem,
) (string, error) {
	if len(target.Egresses) == 0 {
		return "", errors.New("缺少多出口的拨测参数")
	}
	user, ok := multiProbeUser(inbound)
	if !ok {
		return "", errNoProbeUser
	}
	probePort, err := d.pickProbePort(ctx, client)
	if err != nil {
		return "", err
	}
	raw, dials, err := buildMultiProbeConfig(inbound, target, user, probePort)
	if err != nil {
		return "", err
	}
	probePath := d.layout.probeConfigPath()
	if err := singbox.ValidateRemotePath(probePath); err != nil {
		return "", err
	}
	if err := client.Upload(ctx, probePath, raw, 0o600); err != nil {
		return "", fmt.Errorf("上传探测配置: %w", err)
	}
	// 探测配置含派生凭据,用完立即删除。
	defer client.Run(context.WithoutCancel(ctx), sshx.NewCommand("rm", "-f", probePath))
	start, err := client.Run(ctx, sshx.NewCommand("sh", "-c",
		fmt.Sprintf("nohup %s run -c %s >/dev/null 2>&1 & echo $!", d.layout.BinaryPath, probePath)))
	if err != nil {
		return "", fmt.Errorf("启动探测客户端: %w", err)
	}
	pid := strings.TrimSpace(start.Stdout)
	if pid == "" {
		return "", errors.New("启动探测客户端失败:未取得进程号")
	}
	defer client.Run(context.WithoutCancel(ctx), sshx.NewCommand("kill", pid))
	if err := waitPortReady(ctx, client, probePort); err != nil {
		return "", err
	}
	probeURL, err := d.probeURL(ctx)
	if err != nil {
		return "", err
	}

	sem := make(chan struct{}, multiDialParallel)
	var wg sync.WaitGroup
	for _, dl := range dials {
		dl := dl
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			detail, _, err := dialWithRetryAs(ctx, client, probePort, probeURL, dl.user, dl.pass)
			dl.detail, dl.err = detail, err
		}()
	}
	wg.Wait()
	who := "用户 " + user.Code
	if wgInbound(inbound) {
		who = "拨测专用 peer"
	}
	return summarizeEgressDials(dials, who, probeURL.Raw, func() string {
		return nodeLogNote(ctx, client, init, d.layout, inbound)
	})
}

// buildMultiProbeConfig 生成多出口拨测用的探测客户端配置:mixed 入站按 SOCKS5 用户名(e<出口 id>)分流到
// 各个出口的派生凭据出站,没匹配上的拒绝。节点上的拨测与本机实测(livebinary_test.go)走的是同一个函数 ——
// 两边各拼一遍的话,本机测的就不是部署时用的那一份了。
func buildMultiProbeConfig(
	inbound singbox.InboundParams, target ProbeTarget, user singbox.User, probePort int,
) ([]byte, []*egressDial, error) {
	dials := make([]*egressDial, 0, len(target.Egresses))
	outbounds := make([]map[string]any, 0, len(target.Egresses))
	socksUsers := make([]any, 0, len(target.Egresses))
	rules := make([]any, 0, len(target.Egresses)+1)
	for _, e := range target.Egresses {
		derived, err := singbox.DeriveEgressUser(user, inbound.Protocol, inbound.ID, e.Seed)
		if err != nil {
			return nil, nil, fmt.Errorf("派生出口 %s 的拨测凭据: %w", e.Label, err)
		}
		derived.WGSlot = e.WGSlot
		out, err := probeOutbound(inbound, target, derived)
		if err != nil {
			return nil, nil, err
		}
		tag := "probe-" + strconv.FormatInt(e.ID, 10)
		out["tag"] = tag
		outbounds = append(outbounds, out)
		pass, err := randomHex(12)
		if err != nil {
			return nil, nil, err
		}
		name := "e" + strconv.FormatInt(e.ID, 10)
		socksUsers = append(socksUsers, map[string]any{"username": name, "password": pass})
		rules = append(rules, map[string]any{"auth_user": []string{name}, "outbound": tag})
		dials = append(dials, &egressDial{probe: e, user: name, pass: pass})
	}
	rules = append(rules, map[string]any{"inbound": []string{"probe-in"}, "action": "reject"})
	cfg := map[string]any{
		"log": map[string]any{"level": "error", "timestamp": true},
		"inbounds": []any{map[string]any{
			"type": "mixed", "tag": "probe-in", "listen": "127.0.0.1", "listen_port": probePort,
			"users": socksUsers,
		}},
		"route": map[string]any{"rules": rules},
	}
	addProbeOutbounds(cfg, outbounds...)
	raw, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return nil, nil, err
	}
	return raw, dials, nil
}

// summarizeEgressDials 把逐出口的结果合成一步。全部不通是错误(调用方回滚);部分不通照样成功,详情里点名。
func summarizeEgressDials(dials []*egressDial, who, url string, logs func() string) (string, error) {
	var bad []string
	for _, dl := range dials {
		if dl.err != nil {
			bad = append(bad, fmt.Sprintf("「%s」:%v", dl.probe.Label, dl.err))
		}
	}
	ok := len(dials) - len(bad)
	if ok == 0 {
		msg := fmt.Sprintf("%d 个出口全部拨测失败(%s 的派生凭据,目标 %s):%s",
			len(dials), who, url, strings.Join(bad, ";"))
		if note := logs(); note != "" {
			msg += ";" + note
		}
		return "", errors.New(msg)
	}
	detail := fmt.Sprintf("%s 的派生凭据逐出口拨测:%d / %d 个出口通过(目标 %s)", who, ok, len(dials), url)
	if len(bad) > 0 {
		// 部分不通不回滚,但必须写出来:那几个出口的用户此刻连不上,而它们的问题在出口那一跳。
		detail += ";以下出口不通(入口本身是好的,问题在出口那一跳):" + strings.Join(bad, ";")
	}
	return detail, nil
}

func randomHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}
