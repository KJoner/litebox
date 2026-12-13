package externalproxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/litebox/litebox/internal/database"
)

// sing-box 出站 JSON 批量导入(v23.5)。
//
// 收标准的 sing-box outbounds 写法:一个出站数组,或一个带 outbounds 字段的对象(整份客户端配置也行)。
// 不另定私有格式 —— 管理员手上的出口列表多半本来就是一份 sing-box 配置,或者能由脚本照它生成。
//
// 导入只登记、不下发:新建的条目默认不进订阅(subscription_enabled = 0),它们是给入口当出口用的。
// direct 出站不建外部代理记录 —— 「入口机自己出网」是现成的直连出口,导入时只把它标出来,
// 关联到入口时变成一个直连出口。

// ImportAction 是预览里每一行的处理方式。
type ImportAction string

const (
	ImportCreate    ImportAction = "CREATE"
	ImportUpdate    ImportAction = "UPDATE"
	ImportUnchanged ImportAction = "UNCHANGED"
	ImportDirect    ImportAction = "DIRECT"
	ImportInvalid   ImportAction = "INVALID"
	ImportSkipped   ImportAction = "SKIPPED"
	ImportDuplicate ImportAction = "DUPLICATE"
)

// JSONCandidate 是从一个 sing-box 出站解析出来的一行。凭据不进 JSON 响应。
type JSONCandidate struct {
	Index    int      `json:"index"`
	Tag      string   `json:"tag"`
	Type     string   `json:"type"`
	Protocol Protocol `json:"protocol"`
	Server   string   `json:"server"`
	Port     int      `json:"port"`
	Params   Params   `json:"-"`
	// Reason 是 INVALID / SKIPPED 的原因。
	Reason string `json:"reason,omitempty"`
	direct bool
}

// JSONImportRow 是预览里的一行:候选 + 与库里已有条目比对的结论。
type JSONImportRow struct {
	JSONCandidate
	Action ImportAction `json:"action"`
	// MatchID 是要更新(或已一致)的那一条外部代理;MatchBy 说明怎么对上的:identity(协议 + 地址 + 端口)或 name。
	MatchID   int64  `json:"match_id,omitempty"`
	MatchName string `json:"match_name,omitempty"`
	MatchBy   string `json:"match_by,omitempty"`
	// Changes 只写哪几项变了,不写变成了什么 —— 认证信息不能出现在预览里。
	Changes []string `json:"changes"`
}

// MaxImportOutbounds 是一次导入的上限。再多多半是贴错了东西(整份机场订阅转出来的几百条)。
const MaxImportOutbounds = 500

// MaxImportBytes 是导入正文的上限。
const MaxImportBytes = 2 << 20

// ParseOutboundsJSON 解析 sing-box 出站 JSON。整份格式不对返回错误;单条出站的问题记在那一行上。
func ParseOutboundsJSON(raw []byte) ([]JSONCandidate, error) {
	raw = bytes.TrimSpace(bytes.TrimPrefix(raw, []byte("\xef\xbb\xbf")))
	if len(raw) == 0 {
		return nil, errors.New("内容为空")
	}
	if len(raw) > MaxImportBytes {
		return nil, fmt.Errorf("内容超过 %d MiB", MaxImportBytes>>20)
	}
	var list []json.RawMessage
	switch raw[0] {
	case '[':
		if err := json.Unmarshal(raw, &list); err != nil {
			return nil, fmt.Errorf("不是合法的 JSON 数组: %w", err)
		}
	case '{':
		var obj struct {
			Outbounds []json.RawMessage `json:"outbounds"`
		}
		if err := json.Unmarshal(raw, &obj); err != nil {
			return nil, fmt.Errorf("不是合法的 JSON 对象: %w", err)
		}
		if obj.Outbounds == nil {
			return nil, errors.New("对象里没有 outbounds 字段(只收出站数组,或带 outbounds 的对象)")
		}
		list = obj.Outbounds
	default:
		return nil, errors.New("只收 JSON:出站数组,或带 outbounds 字段的对象")
	}
	if len(list) == 0 {
		return nil, errors.New("里面一个出站都没有")
	}
	if len(list) > MaxImportOutbounds {
		return nil, fmt.Errorf("一次最多导入 %d 个出站,这里有 %d 个", MaxImportOutbounds, len(list))
	}
	out := make([]JSONCandidate, 0, len(list))
	for i, item := range list {
		out = append(out, parseOutbound(i, item))
	}
	return out, nil
}

// sbOutbound 是 sing-box 出站里我们读的那些字段。认不出的字段忽略 —— 它们多半是客户端侧的选项
// (domain_strategy、detour、multiplex),在节点上当出口时用不上。
type sbOutbound struct {
	Type       string          `json:"type"`
	Tag        string          `json:"tag"`
	Server     string          `json:"server"`
	ServerPort int             `json:"server_port"`
	Version    string          `json:"version"`
	Username   string          `json:"username"`
	Password   string          `json:"password"`
	Method     string          `json:"method"`
	Plugin     string          `json:"plugin"`
	PluginOpts string          `json:"plugin_opts"`
	UDPOverTCP json.RawMessage `json:"udp_over_tcp"`
	UUID       string          `json:"uuid"`
	Security   string          `json:"security"`
	AlterID    int             `json:"alter_id"`
	Flow       string          `json:"flow"`
	UpMbps     int             `json:"up_mbps"`
	DownMbps   int             `json:"down_mbps"`
	Obfs       *struct {
		Type     string `json:"type"`
		Password string `json:"password"`
	} `json:"obfs"`
	CongestionControl string `json:"congestion_control"`
	UDPRelayMode      string `json:"udp_relay_mode"`
	TLS               *struct {
		Enabled    bool     `json:"enabled"`
		ServerName string   `json:"server_name"`
		Insecure   bool     `json:"insecure"`
		ALPN       []string `json:"alpn"`
		UTLS       *struct {
			Enabled     bool   `json:"enabled"`
			Fingerprint string `json:"fingerprint"`
		} `json:"utls"`
		Reality *struct {
			Enabled   bool   `json:"enabled"`
			PublicKey string `json:"public_key"`
			ShortID   string `json:"short_id"`
		} `json:"reality"`
	} `json:"tls"`
	Transport *struct {
		Type        string            `json:"type"`
		Path        string            `json:"path"`
		Headers     map[string]string `json:"headers"`
		Host        json.RawMessage   `json:"host"`
		ServiceName string            `json:"service_name"`
	} `json:"transport"`
}

func parseOutbound(index int, raw json.RawMessage) JSONCandidate {
	c := JSONCandidate{Index: index}
	var o sbOutbound
	if err := json.Unmarshal(raw, &o); err != nil {
		c.Reason = "这一项不是合法的出站对象"
		return c
	}
	c.Type = strings.ToLower(strings.TrimSpace(o.Type))
	c.Tag = CleanName(o.Tag)
	switch c.Type {
	case "direct":
		c.direct = true
		return c
	case "shadowsocks":
		c.Protocol = ProtocolShadowsocks
		c.Params = Params{Method: o.Method, Password: o.Password, Plugin: o.Plugin, PluginOpts: o.PluginOpts,
			UDPOverTCP: udpOverTCPOn(o.UDPOverTCP)}
	case "vmess":
		c.Protocol = ProtocolVMess
		c.Params = Params{UUID: o.UUID, Security: o.Security, AlterID: o.AlterID}
	case "vless":
		c.Protocol = ProtocolVLESS
		c.Params = Params{UUID: o.UUID, Flow: o.Flow}
	case "trojan":
		c.Protocol = ProtocolTrojan
		c.Params = Params{Password: o.Password}
	case "hysteria2":
		c.Protocol = ProtocolHysteria2
		c.Params = Params{Password: o.Password, UpMbps: o.UpMbps, DownMbps: o.DownMbps}
		if o.Obfs != nil {
			c.Params.Obfs, c.Params.ObfsPassword = o.Obfs.Type, o.Obfs.Password
		}
	case "tuic":
		c.Protocol = ProtocolTUIC
		c.Params = Params{UUID: o.UUID, Password: o.Password,
			CongestionControl: o.CongestionControl, UDPRelayMode: o.UDPRelayMode}
	case "socks":
		if v := strings.TrimSpace(o.Version); v != "" && v != "5" {
			c.Reason = "只支持 SOCKS5,这一项是 SOCKS" + v
			return c
		}
		c.Protocol = ProtocolSOCKS
		// udp_over_tcp 要留着:出口在 NAT 后面时 UDP ASSOCIATE 回的绑定地址多半是私网地址,
		// UDP 只能经 TCP 走;丢掉它的话 TCP 一切正常,只有 UDP 不通。
		c.Params = Params{Username: o.Username, Password: o.Password, UDPOverTCP: udpOverTCPOn(o.UDPOverTCP)}
	case "":
		c.Reason = "缺少 type"
		return c
	default:
		// block / dns / selector / urltest / http 之类:按类型报数,不静默丢弃。
		c.Reason = "不支持的出站类型 " + c.Type
		c.Type = "skip:" + c.Type
		return c
	}
	if o.TLS != nil && o.TLS.Enabled {
		c.Params.TLS = true
		c.Params.SNI = o.TLS.ServerName
		c.Params.Insecure = o.TLS.Insecure
		c.Params.ALPN = o.TLS.ALPN
		if o.TLS.UTLS != nil && o.TLS.UTLS.Enabled {
			c.Params.Fingerprint = o.TLS.UTLS.Fingerprint
		}
		if o.TLS.Reality != nil && o.TLS.Reality.Enabled {
			c.Params.RealityPublicKey, c.Params.RealityShortID = o.TLS.Reality.PublicKey, o.TLS.Reality.ShortID
		}
	}
	if t := o.Transport; t != nil {
		c.Params.Network = strings.ToLower(t.Type)
		c.Params.Path = t.Path
		c.Params.ServiceName = t.ServiceName
		if h := t.Headers["Host"]; h != "" {
			c.Params.Host = h
		} else {
			c.Params.Host = firstHost(t.Host)
		}
	}
	server, err := NormalizeServer(o.Server)
	if err != nil {
		c.Reason = "地址不对:" + err.Error()
		return c
	}
	c.Server, c.Port = server, o.ServerPort
	if c.Port < 1 || c.Port > 65535 {
		c.Reason = fmt.Sprintf("端口 %d 超出 1~65535", c.Port)
		return c
	}
	if err := c.Params.Validate(c.Protocol); err != nil {
		c.Reason = err.Error()
		return c
	}
	// 能不能翻成节点上的出站,在这里就问:翻不出来的出口登记进来也用不了,
	// 而错误要等到某次下发时才在另一台机器的部署记录里出现。
	if _, err := SingBoxOutbound("", "", c.Protocol, c.Server, c.Port, c.Params); err != nil {
		c.Reason = "节点上拨不出它:" + err.Error()
		return c
	}
	return c
}

func udpOverTCPOn(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false
	}
	var b bool
	if json.Unmarshal(raw, &b) == nil {
		return b
	}
	var obj struct {
		Enabled bool `json:"enabled"`
	}
	return json.Unmarshal(raw, &obj) == nil && obj.Enabled
}

func firstHost(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var one string
	if json.Unmarshal(raw, &one) == nil {
		return one
	}
	var many []string
	if json.Unmarshal(raw, &many) == nil && len(many) > 0 {
		return many[0]
	}
	return ""
}

// importName 是新建条目的内部名称:优先用出站 tag,没有就拼一个。
func (c JSONCandidate) importName() string {
	name := strings.TrimSpace(c.Tag)
	if name == "" {
		name = fmt.Sprintf("%s-%s-%d", strings.ToLower(c.Protocol.Label()), c.Server, c.Port)
	}
	if r := []rune(name); len(r) > 64 {
		name = string(r[:64])
	}
	return name
}

// PreviewJSON 解析并逐行给出处理方式。只读,一个字节都不写。
//
// 只和【手工条目】(不属于任何订阅源)比对:订阅源导入的条目由源同步管,这里去改会和下一轮同步打架。
// 先按身份键对(协议 + 地址 + 端口,SOCKS5 再加用户名,见 ProxyIdentity),对不上再按内部名称对 —— 后者救的是「出口换了地址、名字没变」。
// 同一份 JSON 里同一个目标出现两次,第二次标 DUPLICATE。
func (s *Store) PreviewJSON(ctx context.Context, raw []byte) ([]JSONImportRow, error) {
	cands, err := ParseOutboundsJSON(raw)
	if err != nil {
		return nil, err
	}
	manual, err := s.List(ctx, ListFilter{SourceID: ptrInt64(0), IncludeExcluded: true})
	if err != nil {
		return nil, err
	}
	byIdentity := make(map[string]*Proxy)
	byName := make(map[string]*Proxy)
	for _, p := range manual {
		byIdentity[p.IdentityKey] = p
		byName[p.Name] = p
	}
	rows := make([]JSONImportRow, 0, len(cands))
	seenIdentity := make(map[string]bool)
	seenName := make(map[string]bool)
	directSeen := false
	for _, c := range cands {
		row := JSONImportRow{JSONCandidate: c, Changes: []string{}}
		switch {
		case c.direct:
			row.Action = ImportDirect
			if directSeen {
				row.Action, row.Reason = ImportDuplicate, "direct 出现了不止一次"
			}
			directSeen = true
		case strings.HasPrefix(c.Type, "skip:"):
			row.Type = strings.TrimPrefix(c.Type, "skip:")
			row.Action = ImportSkipped
		case c.Reason != "":
			row.Action = ImportInvalid
		default:
			key := ProxyIdentity(c.Protocol, c.Server, c.Port, c.Params.Username)
			name := c.importName()
			if seenIdentity[key] || seenName[name] {
				row.Action, row.Reason = ImportDuplicate, "同一份内容里已经有一条一样的(地址端口相同或名字相同)"
				break
			}
			seenIdentity[key], seenName[name] = true, true
			match, by := byIdentity[key], "identity"
			if match == nil {
				match, by = byName[name], "name"
			}
			if match == nil {
				row.Action = ImportCreate
				break
			}
			row.MatchID, row.MatchName, row.MatchBy = match.ID, match.Name, by
			row.Changes = diffDefinition(match, c)
			if len(row.Changes) == 0 {
				row.Action = ImportUnchanged
			} else {
				row.Action = ImportUpdate
			}
		}
		rows = append(rows, row)
	}
	return rows, nil
}

// diffDefinition 列出哪几项变了。只写项名,不写值 —— 认证信息不能出现在预览里。
func diffDefinition(old *Proxy, c JSONCandidate) []string {
	changes := []string{}
	if old.Protocol != c.Protocol {
		changes = append(changes, fmt.Sprintf("协议 %s → %s", old.Protocol.Label(), c.Protocol.Label()))
	}
	if !strings.EqualFold(old.Server, c.Server) || old.Port != c.Port {
		changes = append(changes, fmt.Sprintf("地址 %s:%d → %s:%d", old.Server, old.Port, c.Server, c.Port))
	}
	if !old.Params.Equal(c.Params) {
		changes = append(changes, "认证或协议参数")
	}
	if old.HasRawURI && old.Protocol != ProtocolShadowsocks {
		// 更新会清掉旧的分享链接(它说的是旧地址);在订阅里的线路因此不能这样改。
		changes = append(changes, "原分享链接将清除")
	}
	return changes
}

// ImportOptions 是提交导入时的选项。
type ImportOptions struct {
	// Select 是要处理的行(预览里的 index)。只有 CREATE / UPDATE 会写库;UNCHANGED / DIRECT 照样回报,
	// 给「导入后关联到入口」用。
	Select []int
	// NodeScope 非 nil 时把新建与更新的条目的可用范围设成它(空切片 = 不限)。
	NodeScope []int64
	// AccessTierID 留 0 表示普通组(只影响订阅,而导入的条目默认不进订阅)。
	AccessTierID int64
}

// ImportResult 是一行的结果。
type ImportResult struct {
	Index  int          `json:"index"`
	Action ImportAction `json:"action"`
	// ID 是落库(或已一致)的外部代理;DIRECT 行为 0。
	ID    int64  `json:"id"`
	Name  string `json:"name"`
	Error string `json:"error,omitempty"`
}

// CommitJSON 按预览的结论处理选中的行。服务端重新解析、重新比对,不信任前端回传的任何结论。
//
// 逐行写库,一行失败不影响别的行(结果里写明原因)—— 这里每一行是一条独立的外部代理,
// 不像多跳链路那样「要么都成要么都不成」;整批回滚会让管理员为一行的错误重做全部。
func (s *Store) CommitJSON(ctx context.Context, raw []byte, opts ImportOptions) ([]ImportResult, error) {
	rows, err := s.PreviewJSON(ctx, raw)
	if err != nil {
		return nil, err
	}
	want := make(map[int]bool, len(opts.Select))
	for _, i := range opts.Select {
		want[i] = true
	}
	cands, _ := ParseOutboundsJSON(raw)
	results := make([]ImportResult, 0, len(want))
	for _, row := range rows {
		if !want[row.Index] {
			continue
		}
		res := ImportResult{Index: row.Index, Action: row.Action, ID: row.MatchID, Name: row.MatchName}
		params := cands[row.Index].Params
		switch row.Action {
		case ImportCreate:
			p, err := s.createImported(ctx, row.JSONCandidate, params, opts.AccessTierID)
			if err != nil {
				res.Error = err.Error()
				break
			}
			res.ID, res.Name = p.ID, p.Name
		case ImportUpdate:
			if _, err := s.ReplaceDefinition(ctx, row.MatchID, row.Protocol, row.Server, row.Port, params, ""); err != nil {
				res.Error = err.Error()
			}
		case ImportUnchanged, ImportDirect:
		default:
			res.Error = "这一行不能导入:" + orDefault(row.Reason, string(row.Action))
		}
		if res.Error == "" && res.ID > 0 && opts.NodeScope != nil &&
			(row.Action == ImportCreate || row.Action == ImportUpdate) {
			if err := s.SetNodeScope(ctx, res.ID, opts.NodeScope); err != nil {
				res.Error = "已导入,但设置可用范围失败:" + err.Error()
			}
		}
		results = append(results, res)
	}
	return results, nil
}

func (s *Store) createImported(ctx context.Context, c JSONCandidate, params Params, tier int64) (*Proxy, error) {
	base := c.importName()
	name := base
	for i := 2; i < 100; i++ {
		p, err := s.Create(ctx, CreateParams{
			Name: name, DisplayName: name, Protocol: c.Protocol, Server: c.Server, Port: c.Port,
			Params: params, AccessTierID: tier, SubscriptionEnabled: false, Origin: OriginManual,
		})
		if !errors.Is(err, ErrNameConflict) {
			return p, err
		}
		// 与订阅源导入的条目重名(手工条目重名早在预览里按名字对上了):加序号,不覆盖别人。
		suffix := "-" + strconv.Itoa(i)
		r := []rune(base)
		if len(r)+len([]rune(suffix)) > 64 {
			r = r[:64-len([]rune(suffix))]
		}
		name = string(r) + suffix
	}
	return nil, ErrNameConflict
}

// ReplaceDefinition 整体换掉一条手工条目的协议、地址与凭据(JSON 导入更新用)。id 不变 ——
// 引用它的出口、它们派生出的客户端凭据、订阅节点的稳定标识都跟着 id 走,一个都不变。
//
// rawURI 为空时清掉旧的分享链接:那条链接说的是旧地址与旧凭据。在订阅里的非 SS 线路因此不能这样改
// (CheckSubscribable 拦下),要么先关掉订阅,要么用新的分享链接去改。
func (s *Store) ReplaceDefinition(ctx context.Context, id int64, protocol Protocol,
	server string, port int, params Params, rawURI string) (*Proxy, error) {
	old, err := s.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if old.Origin == OriginImported {
		return nil, errors.New("从订阅源导入的条目由订阅源同步,不能在这里改;请先转为手工条目")
	}
	if err := CheckSubscribable(protocol, rawURI, old.SubscriptionEnabled); err != nil {
		return nil, err
	}
	if err := params.Validate(protocol); err != nil {
		return nil, err
	}
	normalized, err := NormalizeServer(server)
	if err != nil {
		return nil, err
	}
	if port < 1 || port > 65535 {
		return nil, fmt.Errorf("端口 %d 超出 1~65535", port)
	}
	paramsJSON, err := params.Marshal()
	if err != nil {
		return nil, err
	}
	paramsEnc, err := s.cipher.Encrypt(paramsJSON)
	if err != nil {
		return nil, err
	}
	rawURIEnc := ""
	if rawURI != "" {
		if rawURIEnc, err = s.cipher.Encrypt(rawURI); err != nil {
			return nil, err
		}
	}
	if _, err := s.db.ExecContext(ctx, `
		UPDATE external_proxies
		   SET protocol = ?, server = ?, port = ?, params_encrypted = ?, raw_uri_encrypted = ?,
		       identity_key = ?, updated_at = ?
		 WHERE id = ? AND deleted_at IS NULL`,
		string(protocol), normalized, port, paramsEnc, rawURIEnc,
		ProxyIdentity(protocol, normalized, port, params.Username), time.Now().UTC().Format(time.RFC3339), id); err != nil {
		if database.IsUniqueViolation(err) {
			return nil, ErrNameConflict
		}
		return nil, err
	}
	return s.Get(ctx, id)
}

func ptrInt64(v int64) *int64 { return &v }

func orDefault(s, def string) string {
	if s == "" {
		return def
	}
	return s
}
