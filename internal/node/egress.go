package node

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/litebox/litebox/internal/chaingraph"
	"github.com/litebox/litebox/internal/database"
	"github.com/litebox/litebox/internal/externalproxy"
	"github.com/litebox/litebox/internal/singbox"
)

// 共享入站多出口(v23.5,迁移 0061)。
//
// 一个 sing-box 入口(VLESS + REALITY 或 Shadowsocks)关联多个出口:直连、外部代理、或者链到别的入口。
// 同一个端口,每个出口一份派生凭据(singbox.DeriveEgressUser),sing-box 按认证身份分到各自的出站;
// 订阅里每个(入口地址, 出口)一条节点。出口列表只是「这个入口能去哪」,不新开端口、不起新进程。

// EgressKind 是一个出口的去向种类。
type EgressKind string

const (
	EgressDirect   EgressKind = "DIRECT"
	EgressExternal EgressKind = "EXTERNAL"
	// EgressInbound / EgressRelay 是链到别的入口(直连那个入口,或经转发规则)。
	EgressInbound EgressKind = "INBOUND"
	EgressRelay   EgressKind = "RELAY"
)

var (
	ErrEgressNotFound = errors.New("出口不存在")
	// ErrEgressInUse 表示别的入口正把这个出口选作链式下一跳的出口,删不掉。
	ErrEgressInUse = errors.New("这个出口正被别的入口当作链式下一跳使用")
	// ErrMultiEgress 是多出口相关的业务校验失败(给 400)。
	ErrMultiEgress = errors.New("多出口设置不成立")
)

// Egress 是一个入口上的一个出口。
type Egress struct {
	ID        int64      `json:"id"`
	InboundID int64      `json:"inbound_id"`
	Kind      EgressKind `json:"kind"`

	TargetInboundID  int64              `json:"target_inbound_id"`
	TargetExternalID int64              `json:"target_external_id"`
	TargetRelayID    int64              `json:"target_relay_id"`
	TargetAddr       chaingraph.AddrSel `json:"target_addr"`
	// TargetEgressID 是下一跳(认证终点)本身也是多出口入口时选的那个出口。
	TargetEgressID int64 `json:"target_egress_id"`

	// DisplayName 是订阅里这个出口那几条节点的名字;空串 = 按规则拼(subscription.EgressEntryName)。
	DisplayName string `json:"display_name"`
	SortOrder   int    `json:"sort_order"`
	Enabled     bool   `json:"enabled"`
	// Deployed 表示节点上正在生效的配置里有这个出口;订阅只下发已生效的出口。
	Deployed bool `json:"deployed"`
	// Seed 是凭据种子,建行时随机生成、之后不变 —— 客户端手上的凭据由它派生。
	Seed string `json:"-"`
	// WGSlot 是这个出口在 WireGuard 隧道地址里的槽位(1~126,入口内不重复),建行时分配、之后不变。
	// 同一个人在多出口入口上每个出口一个 peer,地址靠它错开;别的协议不看它。
	WGSlot int `json:"-"`

	// 以下派生字段只给管理界面用。
	TargetName     string `json:"target_name"`
	TargetProtocol string `json:"target_protocol"`

	CreatedAt string `json:"created_at"`
	UpdatedAt string `json:"updated_at"`
}

const egressColumns = `e.id, e.inbound_id, e.kind, e.target_inbound_id, e.target_external_id, e.target_relay_id,
	e.target_endpoint_id, e.target_addr_mode, e.target_egress_id, e.display_name, e.sort_order, e.enabled,
	e.deployed, e.cred_seed, e.wg_slot, e.created_at, e.updated_at,
	COALESCE(NULLIF(x.display_name_override, ''), x.display_name, ''), COALESCE(x.protocol, ''),
	COALESCE(ti.display_name, ''), COALESCE(tn.display_name, ''), COALESCE(ti.deployed_protocol, ''),
	COALESCE(r.display_name, '')`

const egressFrom = ` FROM inbound_egresses e
	LEFT JOIN external_proxies x ON x.id = e.target_external_id AND x.deleted_at IS NULL
	LEFT JOIN node_inbounds ti ON ti.id = e.target_inbound_id AND ti.deleted_at IS NULL
	LEFT JOIN nodes tn ON tn.id = ti.node_id AND tn.deleted_at IS NULL
	LEFT JOIN node_relays r ON r.id = e.target_relay_id AND r.deleted_at IS NULL `

func scanEgress(scan func(dest ...any) error) (*Egress, error) {
	var e Egress
	var inb, ext, rel, ep, teg sql.NullInt64
	var mode, extName, extProto, inName, inNode, inProto, relName string
	if err := scan(&e.ID, &e.InboundID, &e.Kind, &inb, &ext, &rel, &ep, &mode, &teg,
		&e.DisplayName, &e.SortOrder, &e.Enabled, &e.Deployed, &e.Seed, &e.WGSlot, &e.CreatedAt, &e.UpdatedAt,
		&extName, &extProto, &inName, &inNode, &inProto, &relName); err != nil {
		return nil, err
	}
	e.TargetInboundID, e.TargetExternalID, e.TargetRelayID = inb.Int64, ext.Int64, rel.Int64
	e.TargetAddr = chaingraph.AddrSel{Mode: chaingraph.AddrMode(mode), EndpointID: ep.Int64}
	e.TargetEgressID = teg.Int64
	switch e.Kind {
	case EgressDirect:
		e.TargetName = "直连(本机出口)"
	case EgressExternal:
		e.TargetName, e.TargetProtocol = extName, externalproxy.Protocol(extProto).Label()
		if extName == "" {
			e.TargetName = "(外部代理已删除)"
		}
	case EgressInbound:
		e.TargetName, e.TargetProtocol = strings.TrimSpace(inNode+" / "+inName), inProto
		if inName == "" {
			e.TargetName = "(入口已删除)"
		}
	case EgressRelay:
		e.TargetName = relName
		if relName == "" {
			e.TargetName = "(转发规则已删除)"
		}
	}
	return &e, nil
}

// Egresses 返回一个入口的全部出口(含停用的),按排序值、id。
func (s *Store) Egresses(ctx context.Context, inboundID int64) ([]*Egress, error) {
	m, err := s.EgressesForInbounds(ctx, []int64{inboundID})
	if err != nil {
		return nil, err
	}
	if out := m[inboundID]; out != nil {
		return out, nil
	}
	return []*Egress{}, nil
}

// EgressesForInbounds 一次取出多个入口的出口(节点列表、批量渲染用)。
func (s *Store) EgressesForInbounds(ctx context.Context, inboundIDs []int64) (map[int64][]*Egress, error) {
	out := make(map[int64][]*Egress, len(inboundIDs))
	if len(inboundIDs) == 0 {
		return out, nil
	}
	ph := strings.TrimSuffix(strings.Repeat("?,", len(inboundIDs)), ",")
	args := make([]any, len(inboundIDs))
	for i, id := range inboundIDs {
		args[i] = id
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+egressColumns+egressFrom+
		`WHERE e.inbound_id IN (`+ph+`) ORDER BY e.inbound_id, e.sort_order, e.id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		e, err := scanEgress(rows.Scan)
		if err != nil {
			return nil, err
		}
		out[e.InboundID] = append(out[e.InboundID], e)
	}
	return out, rows.Err()
}

// GetEgress 按 id 读一个出口。
func (s *Store) GetEgress(ctx context.Context, id int64) (*Egress, error) {
	e, err := scanEgress(s.db.QueryRowContext(ctx, `SELECT `+egressColumns+egressFrom+`WHERE e.id = ?`, id).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrEgressNotFound
	}
	return e, err
}

// EgressInput 是保存出口列表时的一行。ID 为 0 表示新增。
type EgressInput struct {
	ID               int64      `json:"id"`
	Kind             EgressKind `json:"kind"`
	TargetInboundID  int64      `json:"target_inbound_id"`
	TargetExternalID int64      `json:"target_external_id"`
	TargetRelayID    int64      `json:"target_relay_id"`
	TargetEndpointID int64      `json:"target_endpoint_id"`
	TargetEgressID   int64      `json:"target_egress_id"`
	DisplayName      string     `json:"display_name"`
	SortOrder        int        `json:"sort_order"`
	// Enabled 为 nil:新增时开,已有的保持原值。
	Enabled *bool `json:"enabled"`
}

// EgressEffect 描述一次出口列表保存的影响。
type EgressEffect struct {
	// NeedsDeploy:节点上的路由与凭据要变(入口是多出口模式,或节点上正以多出口在跑)。
	// 与入口的增删改同档:不自动部署,等管理员挑时机 —— 部署会重启 sing-box,踢掉这台机器上全部在线连接。
	NeedsDeploy bool `json:"needs_deploy"`
	// SubscriptionChanged:只有名字或排序变了。
	SubscriptionChanged bool     `json:"subscription_changed"`
	Changes             []string `json:"changes"`
	Created             []int64  `json:"created"`
}

// target 是一个出口的去向身份(同一个入口里不能重复)。
func (in EgressInput) target() string {
	switch in.Kind {
	case EgressDirect:
		return "DIRECT"
	case EgressExternal:
		return fmt.Sprintf("EXTERNAL:%d", in.TargetExternalID)
	case EgressInbound:
		return fmt.Sprintf("INBOUND:%d:%d:%d", in.TargetInboundID, in.TargetEndpointID, in.TargetEgressID)
	case EgressRelay:
		return fmt.Sprintf("RELAY:%d:%d:%d", in.TargetRelayID, in.TargetEndpointID, in.TargetEgressID)
	}
	return string(in.Kind)
}

func (e *Egress) input() EgressInput {
	enabled := e.Enabled
	return EgressInput{ID: e.ID, Kind: e.Kind, TargetInboundID: e.TargetInboundID,
		TargetExternalID: e.TargetExternalID, TargetRelayID: e.TargetRelayID,
		TargetEndpointID: e.TargetAddr.EndpointID, TargetEgressID: e.TargetEgressID,
		DisplayName: e.DisplayName, SortOrder: e.SortOrder, Enabled: &enabled}
}

// MaxEgressesPerInbound 是一个入口的出口上限。订阅里每个用户的节点数 = 地址数 × 出口数,
// 再多就是在客户端里堆一面墙;sing-box 的用户数也随之线性增长。
const MaxEgressesPerInbound = 64

// SaveEgresses 整体保存一个入口的出口列表:按 id 增量更新,列表里没有的已有行删除,id 为 0 的新建。
//
// 按 id 增量而不是删了重插:出口 id 进节点上的用户名与计数器、进订阅节点的稳定身份,
// 别的入口还可能把它选作链式下一跳的出口 —— 重插会让这些引用全部指向不存在的行。
// 凭据种子只在新建时生成,之后任何改动(换目标、外部代理换地址或认证)都不动它。
func (s *Store) SaveEgresses(ctx context.Context, inboundID int64, inputs []EgressInput) (*EgressEffect, error) {
	in, err := s.GetInbound(ctx, inboundID)
	if err != nil {
		return nil, err
	}
	if len(inputs) > MaxEgressesPerInbound {
		return nil, fmt.Errorf("%w:一个入口最多 %d 个出口", ErrMultiEgress, MaxEgressesPerInbound)
	}
	cur, err := s.Egresses(ctx, inboundID)
	if err != nil {
		return nil, err
	}
	byID := make(map[int64]*Egress, len(cur))
	for _, e := range cur {
		byID[e.ID] = e
	}
	// 校验与写入在同一个事务里:链到入口的出口要在这里分配链路凭据、在旧终点上记凭据保留,
	// 而校验(成环、终点出口)看到的必须是同一份数据。开着事务时只用 tx 查。
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	effect := &EgressEffect{Changes: []string{}, Created: []int64{}}
	seenTarget := make(map[string]bool, len(inputs))
	keep := make(map[int64]bool, len(inputs))
	enabledCount := 0
	for i := range inputs {
		x := &inputs[i]
		x.DisplayName = strings.TrimSpace(x.DisplayName)
		if x.DisplayName != "" {
			if err := validateEntryName(x.DisplayName, "出口名称"); err != nil {
				return nil, err
			}
		}
		if x.ID != 0 {
			old, ok := byID[x.ID]
			if !ok {
				return nil, fmt.Errorf("%w:出口 %d 不属于这个入口", ErrEgressNotFound, x.ID)
			}
			if x.Enabled == nil {
				v := old.Enabled
				x.Enabled = &v
			}
			keep[x.ID] = true
		} else if x.Enabled == nil {
			v := true
			x.Enabled = &v
		}
		if err := s.validateEgressTarget(ctx, tx, in, x); err != nil {
			return nil, err
		}
		if x.ID != 0 && byID[x.ID].Enabled && !*x.Enabled {
			// 停用一个被别的入口选作链式出口的出口:终点上那份链路凭据随之撤掉,那条链路就断了。
			if refs, err := s.egressReferrers(ctx, tx, x.ID); err != nil {
				return nil, err
			} else if len(refs) > 0 {
				return nil, fmt.Errorf("%w:出口「%s」被 %s 选作下一跳,停用它会让那些链路断掉,先改掉那些入口", ErrEgressInUse,
					orDash(byID[x.ID].TargetName), strings.Join(refs, "、"))
			}
		}
		t := x.target()
		if seenTarget[t] {
			return nil, fmt.Errorf("%w:同一个去向出现了两次(%s)", ErrMultiEgress, egressKindLabel(x.Kind))
		}
		seenTarget[t] = true
		if *x.Enabled {
			enabledCount++
		}
	}
	if in.EgressMode == singbox.EgressMulti && enabledCount == 0 {
		return nil, fmt.Errorf("%w:这个入口是多出口模式,至少要留一个启用的出口;"+
			"想停用它请停用入口,或先改回固定出口", ErrMultiEgress)
	}
	var drop []*Egress
	for _, e := range cur {
		if !keep[e.ID] {
			drop = append(drop, e)
		}
	}
	for _, e := range drop {
		if refs, err := s.egressReferrers(ctx, tx, e.ID); err != nil {
			return nil, err
		} else if len(refs) > 0 {
			return nil, fmt.Errorf("%w:出口「%s」被 %s 选作下一跳,先改掉那些入口", ErrEgressInUse,
				orDash(e.TargetName), strings.Join(refs, "、"))
		}
	}
	routing := in.EgressMode == singbox.EgressMulti || in.DeployedEgressMode == singbox.EgressMulti
	// 链到入口的出口删掉或换了终点:旧终点上暂时保留这个入口的链路凭据,直到这台机器下发成功(noteAuthChange)。
	oldHops := map[int64]*chaingraph.Hop{}
	for _, e := range cur {
		if h := egressHopOf(e); h != nil {
			oldHops[e.ID] = h
		}
	}
	now := time.Now().UTC().Format(time.RFC3339)
	for _, e := range drop {
		if _, err := tx.ExecContext(ctx, `DELETE FROM inbound_egresses WHERE id = ?`, e.ID); err != nil {
			return nil, err
		}
		effect.Changes = append(effect.Changes, "移除出口 "+e.TargetName)
		effect.NeedsDeploy = effect.NeedsDeploy || routing
	}
	for _, x := range inputs {
		cols := egressCols(x)
		if x.ID == 0 {
			seed, err := newEgressSeed()
			if err != nil {
				return nil, err
			}
			id, err := insertEgress(ctx, tx, inboundID, cols, x, seed, now)
			if err != nil {
				return nil, err
			}
			effect.Created = append(effect.Created, id)
			effect.Changes = append(effect.Changes, "新增出口 "+egressKindLabel(x.Kind))
			effect.NeedsDeploy = effect.NeedsDeploy || (routing && *x.Enabled)
			continue
		}
		old := byID[x.ID]
		targetChanged := old.input().target() != x.target() || old.Kind != x.Kind
		enabledChanged := old.Enabled != *x.Enabled
		nameChanged := old.DisplayName != x.DisplayName || old.SortOrder != x.SortOrder
		if !targetChanged && !enabledChanged && !nameChanged {
			continue
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE inbound_egresses SET kind = ?, target_inbound_id = ?, target_external_id = ?, target_relay_id = ?,
			       target_endpoint_id = ?, target_addr_mode = ?, target_egress_id = ?,
			       display_name = ?, sort_order = ?, enabled = ?, updated_at = ?
			 WHERE id = ? AND inbound_id = ?`,
			string(x.Kind), cols.inbound, cols.external, cols.relay, cols.endpoint, cols.mode, cols.egress,
			x.DisplayName, x.SortOrder, *x.Enabled, now, x.ID, inboundID); err != nil {
			return nil, err
		}
		if targetChanged {
			effect.Changes = append(effect.Changes, fmt.Sprintf("出口 %d 改了去向", x.ID))
			effect.NeedsDeploy = effect.NeedsDeploy || routing
		}
		if enabledChanged {
			effect.Changes = append(effect.Changes, fmt.Sprintf("出口 %d %s", x.ID, map[bool]string{true: "启用", false: "停用"}[*x.Enabled]))
			effect.NeedsDeploy = effect.NeedsDeploy || routing
		}
		if nameChanged {
			effect.SubscriptionChanged = true
		}
	}
	if err := s.holdChainEgressCredentials(ctx, tx, in, oldHops); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return effect, nil
}

// holdChainEgressCredentials 比较保存前后每个链式出口的认证终点,换走的在旧终点上记凭据保留。
func (s *Store) holdChainEgressCredentials(ctx context.Context, tx *sql.Tx, in *Inbound, oldHops map[int64]*chaingraph.Hop) error {
	if len(oldHops) == 0 {
		return nil
	}
	var code string
	if err := tx.QueryRowContext(ctx, `SELECT chain_code FROM node_inbounds WHERE id = ?`, in.ID).Scan(&code); err != nil {
		return err
	}
	for id, oldHop := range oldHops {
		oldLanding, err := authLandingOf(ctx, tx, oldHop)
		if err != nil {
			return err
		}
		newHop, ok, err := chaingraph.LoadEgressHop(ctx, tx, in.ID, id)
		if err != nil {
			return err
		}
		var newLanding int64
		if ok && newHop != nil {
			if newLanding, err = authLandingOf(ctx, tx, newHop); err != nil {
				return err
			}
		}
		if err := noteAuthChange(ctx, tx, chaingraph.KindSingBox, in.ID, in.NodeID, code,
			oldLanding, pinOf(oldHop), newLanding, pinOf(newHop)); err != nil {
			return err
		}
	}
	return nil
}

type egressColValues struct {
	inbound, external, relay, endpoint, egress any
	mode                                       string
}

func egressCols(x EgressInput) egressColValues {
	v := egressColValues{}
	nz := func(id int64) any {
		if id == 0 {
			return nil
		}
		return id
	}
	switch x.Kind {
	case EgressExternal:
		v.external = nz(x.TargetExternalID)
	case EgressInbound, EgressRelay:
		v.inbound, v.relay = nz(x.TargetInboundID), nz(x.TargetRelayID)
		v.endpoint, v.egress = nz(x.TargetEndpointID), nz(x.TargetEgressID)
		v.mode = string(chaingraph.AddrEndpoint)
		if x.TargetEndpointID == 0 {
			v.mode = string(chaingraph.AddrDefault)
		}
	}
	return v
}

func insertEgress(ctx context.Context, tx *sql.Tx, inboundID int64, c egressColValues, x EgressInput, seed, now string) (int64, error) {
	slot, err := freeWGSlot(ctx, tx, inboundID)
	if err != nil {
		return 0, err
	}
	return database.InsertID(ctx, tx, `
		INSERT INTO inbound_egresses (inbound_id, kind, target_inbound_id, target_external_id, target_relay_id,
			target_endpoint_id, target_addr_mode, target_egress_id, display_name, sort_order, enabled,
			cred_seed, wg_slot, deployed, created_at, updated_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,0,?,?)`,
		inboundID, string(x.Kind), c.inbound, c.external, c.relay, c.endpoint, c.mode, c.egress,
		x.DisplayName, x.SortOrder, *x.Enabled, seed, slot, now, now)
}

// freeWGSlot 取这个入口上最小的空闲隧道地址槽位。被删掉的出口的槽位可以复用:密钥由种子派生,新出口的密钥与
// 旧的不同,旧凭据拿着同一个地址也通不过握手。出口上限(64)小于槽位数(126),所以一定找得到。
func freeWGSlot(ctx context.Context, tx *sql.Tx, inboundID int64) (int, error) {
	rows, err := tx.QueryContext(ctx, `SELECT wg_slot FROM inbound_egresses WHERE inbound_id = ?`, inboundID)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	used := map[int]bool{}
	for rows.Next() {
		var v int
		if err := rows.Scan(&v); err != nil {
			return 0, err
		}
		used[v] = true
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	for slot := 1; slot <= singbox.MaxWGSlot; slot++ {
		if !used[slot] {
			return slot, nil
		}
	}
	return 0, fmt.Errorf("%w:这个入口的出口太多了", ErrMultiEgress)
}

// newEgressSeed 生成凭据种子:16 字节随机数。不进任何响应,只在派生时用。
func newEgressSeed() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func egressKindLabel(k EgressKind) string {
	switch k {
	case EgressDirect:
		return "直连"
	case EgressExternal:
		return "外部代理"
	case EgressInbound:
		return "链到入口"
	case EgressRelay:
		return "经转发链到入口"
	}
	return string(k)
}

// validateEgressTarget 校验一个出口的去向能不能在这台机器上用。保存时问,渲染时还会再按同一条路拼一次。
func (s *Store) validateEgressTarget(ctx context.Context, tx *sql.Tx, in *Inbound, x *EgressInput) error {
	switch x.Kind {
	case EgressDirect:
		x.TargetInboundID, x.TargetExternalID, x.TargetRelayID, x.TargetEndpointID, x.TargetEgressID = 0, 0, 0, 0, 0
		return nil
	case EgressExternal:
		x.TargetInboundID, x.TargetRelayID, x.TargetEndpointID, x.TargetEgressID = 0, 0, 0, 0
		if x.TargetExternalID <= 0 {
			return fmt.Errorf("%w:外部代理出口要选一条外部代理", ErrMultiEgress)
		}
		ok, err := externalproxy.UsableOnNode(ctx, tx, x.TargetExternalID, in.NodeID)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("%w(外部代理 id=%d,机器 %s)", externalproxy.ErrOutOfScope, x.TargetExternalID, in.NodeName)
		}
		// 判据与渲染同一条路(chainOutboundFor → externalproxy.SingBoxOutbound),见 externalEgressPreflight。
		if err := s.externalEgressPreflight(ctx, tx, x.TargetExternalID); err != nil {
			return err
		}
		return s.checkSourceSpeaksExternal(ctx, tx, &chaingraph.Entry{NodeID: in.NodeID, NodeName: in.NodeName}, x.TargetExternalID)
	case EgressInbound, EgressRelay:
		return s.validateChainEgress(ctx, tx, in, x)
	}
	return fmt.Errorf("%w:未知的出口种类 %q", ErrMultiEgress, x.Kind)
}

// egressReferrers 列出把这个出口选作链式下一跳出口的入口(名字,给报错用)。
func (s *Store) egressReferrers(ctx context.Context, q chaingraph.Queryer, egressID int64) ([]string, error) {
	rows, err := q.QueryContext(ctx, `
		SELECT n.name || ' / ' || i.display_name FROM node_inbounds i JOIN nodes n ON n.id = i.node_id
		 WHERE i.deleted_at IS NULL AND n.deleted_at IS NULL AND i.chain_target_egress_id = ?
		UNION ALL
		SELECT n.name || ' / ' || m.display_name FROM node_mieru_inbounds m JOIN nodes n ON n.id = m.node_id
		 WHERE m.deleted_at IS NULL AND n.deleted_at IS NULL AND m.chain_target_egress_id = ?
		UNION ALL
		SELECT n.name || ' / ' || i.display_name FROM inbound_egresses e
		  JOIN node_inbounds i ON i.id = e.inbound_id AND i.deleted_at IS NULL
		  JOIN nodes n ON n.id = i.node_id AND n.deleted_at IS NULL
		 WHERE e.target_egress_id = ?`, egressID, egressID, egressID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]string, 0)
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		out = append(out, name)
	}
	sort.Strings(out)
	return out, rows.Err()
}

// egressParams 把一个多出口入口的启用出口解析成渲染参数。只此一处:渲染与拨测都从它来。
//
// 外部代理按 id 共用一个出站(同一台机器上多个入口都选了它时只拼一次);链到入口的出口凭据属于这个入口,
// 不共用。任何一个出口解析失败,整份配置渲染失败 —— 跳过一个出口等于让它的用户悄悄连不上,
// 而订阅里那几条还在。
func (s *Service) egressParams(ctx context.Context, n *Node, in *Inbound) ([]singbox.EgressParams, []egressProbe, error) {
	list, err := s.store.Egresses(ctx, in.ID)
	if err != nil {
		return nil, nil, err
	}
	out := make([]singbox.EgressParams, 0, len(list))
	probes := make([]egressProbe, 0, len(list))
	for _, e := range list {
		if !e.Enabled {
			continue
		}
		p := singbox.EgressParams{ID: e.ID, Seed: e.Seed, WGSlot: e.WGSlot}
		label := e.TargetName
		switch e.Kind {
		case EgressDirect:
			p.Direct = true
		case EgressExternal:
			ok, err := externalproxy.UsableOnNode(ctx, s.store.db, e.TargetExternalID, n.ID)
			if err != nil {
				return nil, nil, err
			}
			if !ok {
				return nil, nil, fmt.Errorf("入口 %s 的出口「%s」:%w", in.DisplayName, e.TargetName, externalproxy.ErrOutOfScope)
			}
			target, err := s.store.resolveHop(ctx, &chaingraph.Hop{To: chaingraph.Ref{Kind: chaingraph.KindExternal, ID: e.TargetExternalID}})
			if err != nil {
				return nil, nil, fmt.Errorf("入口 %s 的出口「%s」:%w", in.DisplayName, e.TargetName, err)
			}
			chain, err := chainOutboundFor(target, "", "", "")
			if err != nil {
				return nil, nil, fmt.Errorf("入口 %s 的出口「%s」:%w", in.DisplayName, e.TargetName, err)
			}
			p.Chain = chain
			p.ShareKey = singbox.ExternalEgressShareKey(e.TargetExternalID)
		case EgressInbound, EgressRelay:
			chain, target, err := s.chainEgressOutbound(ctx, in, e)
			if err != nil {
				return nil, nil, fmt.Errorf("入口 %s 的出口「%s」:%w", in.DisplayName, e.TargetName, err)
			}
			p.Chain = chain
			if target != nil && target.Inbound != nil {
				label = viaPrefix(target.Via) + target.Inbound.NodeName + " / " + target.Inbound.DisplayName
			}
		default:
			return nil, nil, fmt.Errorf("入口 %s 的出口 %d:未知种类 %q", in.DisplayName, e.ID, e.Kind)
		}
		out = append(out, p)
		probes = append(probes, egressProbe{ID: e.ID, Seed: e.Seed, WGSlot: e.WGSlot, Label: label})
	}
	if len(out) == 0 {
		return nil, nil, fmt.Errorf("%w:入口 %s 是多出口模式,但一个启用的出口都没有", ErrMultiEgress, in.DisplayName)
	}
	return out, probes, nil
}

// egressProbe 是拨测一个出口要用的东西:派生凭据的种子与报错里写的去向。
type egressProbe struct {
	ID     int64
	Seed   string
	WGSlot int
	Label  string
}

func egressModeLabel(m singbox.EgressMode) string {
	if m == singbox.EgressMulti {
		return "多出口"
	}
	return "固定出口"
}

// checkEgressMode 校验一个入口(按改动之后的协议与凭据模式)能不能处在这个出口模式。
func (s *Store) checkEgressMode(ctx context.Context, cur *Inbound, protocol singbox.Protocol, snellShared bool,
	mode singbox.EgressMode) error {
	if mode != singbox.EgressMulti {
		if cur.EgressMode == singbox.EgressMulti {
			// 别的入口把这个入口的某个出口选作下一跳时,改回固定出口会让那些链路的凭据无处可去。
			refs, err := s.inboundEgressReferrers(ctx, cur.ID)
			if err != nil {
				return err
			}
			if len(refs) > 0 {
				return fmt.Errorf("%w:%s 把这个入口的出口选作下一跳,先改掉它们再改回固定出口",
					ErrEgressInUse, strings.Join(refs, "、"))
			}
		}
		return nil
	}
	// 判据只有 singbox.MultiEgressBlock 一处:协议能不能,以及这个入口有没有逐用户身份(共享 psk 的 Snell 没有)。
	if reason := singbox.MultiEgressBlock(protocol, snellShared); reason != "" {
		return fmt.Errorf("%w:%s", ErrMultiEgress, reason)
	}
	if cur.ChainTargetKind.Enabled() {
		return fmt.Errorf("%w:这个入口配着固定出口(链式),先解除它;多出口模式下去向由出口列表决定", ErrMultiEgress)
	}
	if cur.EgressMode != singbox.EgressMulti {
		var n int
		if err := s.db.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM inbound_egresses WHERE inbound_id = ? AND enabled = 1`, cur.ID).Scan(&n); err != nil {
			return err
		}
		if n == 0 {
			return fmt.Errorf("%w:先在出口列表里加至少一个启用的出口", ErrMultiEgress)
		}
		// 已经链到这个入口、却没选出口的发起方:切到多出口之后它们的凭据不属于任何出口,会被拒绝。
		refs, err := s.unpinnedChainSources(ctx, cur.ID)
		if err != nil {
			return err
		}
		if len(refs) > 0 {
			return fmt.Errorf("%w:%s 正链到这个入口(直连或经转发)。切到多出口之后链路凭据要按出口分流,"+
				"而它们没有选出口:先把它们的出口改到别处,切过来之后再链回来并选定一个出口",
				ErrMultiEgress, strings.Join(refs, "、"))
		}
	}
	return nil
}

// inboundEgressReferrers 列出把某个入口的任一出口选作下一跳出口的入口。
func (s *Store) inboundEgressReferrers(ctx context.Context, inboundID int64) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM inbound_egresses WHERE inbound_id = ?`, inboundID)
	if err != nil {
		return nil, err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	out := make([]string, 0)
	for _, id := range ids {
		refs, err := s.egressReferrers(ctx, s.db, id)
		if err != nil {
			return nil, err
		}
		out = append(out, refs...)
	}
	return out, nil
}

// unpinnedChainSources 列出认证终点落在这个入口上的链式发起方(直连、经转发,以及多出口入口的链式出口)。
// 它们在这个入口还是固定出口时不可能选了出口 —— 切到多出口之前一个都不能有。
func (s *Store) unpinnedChainSources(ctx context.Context, inboundID int64) ([]string, error) {
	ups, err := chaingraph.Upstream(ctx, s.db, chaingraph.Ref{Kind: chaingraph.KindSingBox, ID: inboundID})
	if err != nil {
		return nil, err
	}
	out := make([]string, 0)
	for _, u := range ups {
		if u.Ref.Kind != chaingraph.KindSingBox && u.Ref.Kind != chaingraph.KindMieru {
			continue
		}
		e, err := chaingraph.Load(ctx, s.db, u.Ref)
		if errors.Is(err, chaingraph.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		hops, err := sourceHops(ctx, s.db, e)
		if err != nil {
			return nil, err
		}
		for _, h := range hops {
			landing, err := authLandingOf(ctx, s.db, h.hop)
			if err != nil {
				return nil, err
			}
			if landing == inboundID && h.hop.Egress == 0 {
				out = append(out, e.NodeName+" / "+e.Name)
				break
			}
		}
	}
	return out, nil
}

// ApplyEgresses 一次保存出口模式与出口列表(出口设置页的「保存」)。
//
// 顺序跟着方向走:切到多出口时先存列表再切模式(切模式要求至少一个启用的出口);
// 切回固定出口时先切模式再存列表(那时列表可以清空)。两步不在一个事务里 —— 第二步失败时第一步的结果
// 留着,而两种中间状态都是合法的:多出口的列表存了但还是固定出口,或者已经是固定出口、列表还在。
func (s *Store) ApplyEgresses(ctx context.Context, inboundID int64, mode singbox.EgressMode, inputs []EgressInput) (*EgressEffect, error) {
	return s.ApplyEgressesWith(ctx, inboundID, mode, inputs, ApplyEgressOptions{})
}

// ApplyEgressOptions 是 ApplyEgresses 的选项。
type ApplyEgressOptions struct {
	// ReplaceFixedChain 为真时,一个配着固定出口(链式)的入口可以直接切到多出口:解除链式去向与切模式在同一个事务里。
	// 不给这个口子的话,管理员只能先「改回直连」—— 那会立刻下发一次,把入口按直连推上节点,再切多出口又是一次。
	// 原来的认证终点上的链路凭据照常暂时保留,等这台机器下发成功才撤(noteAuthChange)。
	ReplaceFixedChain bool
}

// ApplyEgressesWith 同 ApplyEgresses,多一个选项。
func (s *Store) ApplyEgressesWith(ctx context.Context, inboundID int64, mode singbox.EgressMode, inputs []EgressInput,
	opts ApplyEgressOptions) (*EgressEffect, error) {
	cur, err := s.GetInbound(ctx, inboundID)
	if err != nil {
		return nil, err
	}
	if mode == "" {
		mode = cur.EgressMode
	}
	if opts.ReplaceFixedChain && mode == singbox.EgressMulti && cur.EgressMode != singbox.EgressMulti && cur.ChainTargetKind.Enabled() {
		return s.replaceChainWithEgresses(ctx, cur, inputs)
	}
	setMode := func() (bool, error) {
		if mode == cur.EgressMode {
			return false, nil
		}
		return true, s.SetEgressMode(ctx, inboundID, mode)
	}
	var effect *EgressEffect
	var changed bool
	if mode == singbox.EgressMulti {
		if effect, err = s.SaveEgresses(ctx, inboundID, inputs); err != nil {
			return nil, err
		}
		if changed, err = setMode(); err != nil {
			return effect, err
		}
	} else {
		if changed, err = setMode(); err != nil {
			return nil, err
		}
		if effect, err = s.SaveEgresses(ctx, inboundID, inputs); err != nil {
			return nil, err
		}
	}
	if changed {
		effect.NeedsDeploy = true
		effect.Changes = append(effect.Changes, "出口模式 "+egressModeLabel(cur.EgressMode)+" → "+egressModeLabel(mode))
	}
	return effect, nil
}

// replaceChainWithEgresses 把一个固定出口(链式)的入口换成多出口:先存列表(那时仍是固定出口,合法的中间状态),
// 再在一个事务里解除链式去向并切模式 —— 不存在「已经解除链式、却还是固定出口」的那一刻,
// 那一刻要是碰上一次顺带的下发,入口会按直连推上节点(CHAIN05 禁止的静默回退)。不自动部署。
func (s *Store) replaceChainWithEgresses(ctx context.Context, cur *Inbound, inputs []EgressInput) (*EgressEffect, error) {
	effect, err := s.SaveEgresses(ctx, cur.ID, inputs)
	if err != nil {
		return nil, err
	}
	probe := *cur
	probe.ChainTargetKind = ChainTargetNone
	if err := s.checkEgressMode(ctx, &probe, cur.Protocol, cur.SnellSharedPSK, singbox.EgressMulti); err != nil {
		return effect, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return effect, err
	}
	defer tx.Rollback()
	if err := s.clearChainTx(ctx, tx, cur.ID); err != nil {
		return effect, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE node_inbounds SET egress_mode = ?, updated_at = ? WHERE id = ? AND deleted_at IS NULL`,
		string(singbox.EgressMulti), time.Now().UTC().Format(time.RFC3339), cur.ID); err != nil {
		return effect, err
	}
	if err := tx.Commit(); err != nil {
		return effect, err
	}
	effect.NeedsDeploy = true
	effect.Changes = append(effect.Changes, "解除固定出口(链式),出口模式 固定出口 → 多出口")
	return effect, nil
}

// SetEgressMode 只改出口模式(校验与 UpdateInbound 同一套)。不自动部署。
func (s *Store) SetEgressMode(ctx context.Context, inboundID int64, mode singbox.EgressMode) error {
	cur, err := s.GetInbound(ctx, inboundID)
	if err != nil {
		return err
	}
	if err := s.checkEgressMode(ctx, cur, cur.Protocol, cur.SnellSharedPSK, mode); err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `UPDATE node_inbounds SET egress_mode = ?, updated_at = ? WHERE id = ? AND deleted_at IS NULL`,
		string(mode), time.Now().UTC().Format(time.RFC3339), inboundID)
	return err
}

// EgressUsersOfExternal 列出把这条外部代理当出口的入口(删除保护用)。
func (s *Store) EgressUsersOfExternal(ctx context.Context, externalID int64) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT n.name || ' / ' || i.display_name FROM inbound_egresses e
		  JOIN node_inbounds i ON i.id = e.inbound_id AND i.deleted_at IS NULL
		  JOIN nodes n ON n.id = i.node_id AND n.deleted_at IS NULL
		 WHERE e.kind = 'EXTERNAL' AND e.target_external_id = ?
		 ORDER BY n.name, i.display_name`, externalID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]string, 0)
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		out = append(out, name)
	}
	return out, rows.Err()
}
