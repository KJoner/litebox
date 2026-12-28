package agent

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"time"

	"github.com/litebox/litebox/internal/agentproto"
)

var ErrRegister = errors.New("需要重新注册")

// 按节点串行化令牌变更、内存水位和数据库提交。固定分片不受伪造节点号影响。
func (s *Store) lock(id int64) func() {
	mu := &s.locks[uint64(id)%uint64(len(s.locks))]
	mu.Lock()
	return mu.Unlock
}

type Live struct {
	ObservedIP string                `json:"observed_ip,omitempty"`
	NodeID     int64                 `json:"node_id"`
	Sample     agentproto.Sample     `json:"sample"`
	Frame      agentproto.Frame      `json:"frame"`
	Info       agentproto.SystemInfo `json:"info"`
	Seen       string                `json:"seen"`
}
type stream struct {
	Live
	boot, version string
	seen, saved   time.Time
	expected      int
	avg           average
}
type average struct{ cpu, used, load, rx, tx, weight float64 }

func (a *average) add(f agentproto.Frame, ms int64) {
	w := float64(ms)
	a.cpu += f.CPU * w
	a.used += float64(f.Used) * w
	a.load += f.Load * w
	a.rx += float64(f.RxRate) * w
	a.tx += float64(f.TxRate) * w
	a.weight += w
}
func (a average) apply(sample *agentproto.Sample) {
	if a.weight == 0 {
		return
	}
	sample.CPUPercent = a.cpu / a.weight
	sample.MemUsedKB = int64(a.used / a.weight)
	sample.Load1 = a.load / a.weight
	sample.NetRxBps = int64(a.rx / a.weight)
	sample.NetTxBps = int64(a.tx / a.weight)
}

func (s *Store) current(id int64) *stream {
	v, _ := s.live.Load(id)
	l, _ := v.(*stream)
	return l
}
func window(period int) time.Duration { return time.Duration(max(10, period*3)) * time.Second }
func (s *Store) fresh(l *stream) bool { return s.now().Sub(l.seen) <= window(l.expected) }

// Forget 在节点软删除后释放关联的实时快照。
func (s *Store) Forget(id int64) {
	defer s.lock(id)()
	s.live.Delete(id)
}
func (s *Store) Latest(id int64) (Live, bool) {
	l := s.current(id)
	if l == nil || !s.fresh(l) {
		return Live{}, false
	}
	return l.Live, true
}

// receive 只接受已注册会话的增量帧。每帧核验令牌，避免卸载或删除节点后复活。
// 首帧和每分钟的时间加权快照在原去重事务中提交，已确认的中间帧仅用于实时展示。
func (s *Store) receive(ctx context.Context, token string, rep agentproto.Report) (AcceptResult, error) {
	f := *rep.Frame
	var none AcceptResult
	var id int64
	err := s.db.QueryRowContext(ctx, "SELECT node_id FROM node_agents WHERE token_hash=? AND token_hash<>'' AND state<>'REMOVED' AND EXISTS (SELECT 1 FROM nodes WHERE id=node_agents.node_id AND deleted_at IS NULL)", HashToken(token)).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return none, ErrBadToken
	}
	if err != nil {
		return none, err
	}
	if id != rep.NodeID || id != f.Node {
		return none, ErrNodeMismatch
	}
	now := s.now()
	at := time.UnixMilli(f.Time)
	if f.Period < 1 || f.Period > 60 || f.Session <= 0 || f.Seq <= 0 || f.Rx < 0 || f.Tx < 0 || f.CPU < 0 || f.CPU > 100 || rep.Protocol != agentproto.ProtocolVersion || at.After(now.Add(futureSkew)) || now.Sub(at) > maxAge {
		return none, ErrProtocol
	}
	old := s.current(id)
	reg := rep.Info != nil
	if !reg {
		if old == nil || old.Info.Session != f.Session {
			return none, ErrRegister
		}
		rep.BootID, rep.Version = old.boot, old.version
		rep.Info = &old.Info
		if f.Info != nil {
			rep.Info = f.Info
		}
	}
	if rep.Info.Base < 0 || rep.Info.Base > 60 || rep.Info.Session != f.Session || len(rep.Info.Network) > 1024 || rep.BootID == "" || len(rep.BootID) > 128 {
		return none, ErrProtocol
	}
	if old != nil && old.boot == rep.BootID && f.Seq <= old.Frame.Seq {
		return AcceptResult{Handled: 1}, nil
	}
	normal := rep.NormalSeconds
	if rep.Info.Base > 0 {
		normal = rep.Info.Base
	}
	l := stream{
		Live: Live{NodeID: id, Sample: f.Sample(f.Seq), Info: *rep.Info, Seen: now.Format(time.RFC3339), ObservedIP: rep.ObservedIP},
		boot: rep.BootID, version: rep.Version, seen: now,
		expected: max(f.Period, normal),
	}
	f.Info = nil
	l.Frame = f
	gap := old == nil
	commit := old == nil
	if old != nil {
		l.saved = old.saved
		elapsed := f.Time - old.Frame.Time
		changed := old.boot != l.boot || old.Info.Network != l.Info.Network || old.Info.Session != f.Session
		invalid := f.Degraded&agentproto.BadNetwork != 0
		gap = changed || elapsed <= 0 || elapsed > window(max(old.expected, f.Period)).Milliseconds() ||
			f.Reset || invalid || f.Seq != old.Frame.Seq+1
		// 断点立即存下新基线。持续采集异常仅在状态转换时写，不能每秒写库。
		commit = now.Sub(l.saved) >= time.Minute || changed || f.Reset || gap && (!invalid || old.Frame.Degraded != f.Degraded)
		if !gap {
			l.avg = old.avg
			l.avg.add(f, elapsed)
		}
	}
	if commit {
		sample := l.Sample
		l.avg.apply(&sample)
		rep.Samples = []agentproto.Sample{sample}
		rep.RSSKB = f.RSS
		r, err := s.persist(ctx, token, rep, gap)
		if err != nil || r.Accepted == 0 {
			return r, err
		}
		l.saved = now
		l.avg = average{}
	}
	s.live.Store(id, &l)
	return AcceptResult{Accepted: 1, Handled: 1}, nil
}

type subscription struct {
	ids    map[int64]bool
	period int
	until  time.Time
}
type subscriptions struct {
	mu      sync.Mutex
	viewers map[string]subscription
}

func (s *Store) Subscribe(viewer string, ids []int64, period int) bool {
	b := &s.leases
	b.mu.Lock()
	defer b.mu.Unlock()
	now := s.now()
	if b.viewers == nil {
		b.viewers = make(map[string]subscription)
	}
	for k, v := range b.viewers {
		if !now.Before(v.until) {
			delete(b.viewers, k)
		}
	}
	if len(ids) == 0 {
		// 短暂延迟降频。重新进入时同一标签页会覆盖这份租约。
		if v, ok := b.viewers[viewer]; ok {
			v.until = now.Add(2 * time.Second)
			b.viewers[viewer] = v
		}
		return true
	}
	if (period != 1 && period != 3) || (period == 1 && len(ids) != 1) || len(ids) > 200 {
		return false
	}
	if _, exists := b.viewers[viewer]; !exists && len(b.viewers) >= 1024 {
		return false
	}
	v := subscription{ids: make(map[int64]bool, len(ids)), period: period, until: now.Add(agentproto.LeaseSeconds * time.Second)}
	for _, id := range ids {
		if id <= 0 {
			return false
		}
		v.ids[id] = true
	}
	b.viewers[viewer] = v
	return true
}
func (s *Store) Watch(id int64) int {
	b := &s.leases
	b.mu.Lock()
	defer b.mu.Unlock()
	now := s.now()
	period := 0
	for k, v := range b.viewers {
		if !now.Before(v.until) {
			delete(b.viewers, k)
			continue
		}
		if v.ids[id] && (period == 0 || v.period < period) {
			period = v.period
		}
	}
	return period
}
