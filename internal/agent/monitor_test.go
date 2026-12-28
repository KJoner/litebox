package agent

import (
	"errors"
	"testing"
	"time"

	"github.com/litebox/litebox/internal/agentproto"
	"github.com/litebox/litebox/internal/database/dbtest"
)

func TestLeases(t *testing.T) {
	s := NewStore(nil)
	now := time.Now()
	s.now = func() time.Time { return now }
	if s.Subscribe("x", []int64{2}, 2) || s.Subscribe("x", []int64{1, 2}, 1) {
		t.Fatal("越界")
	}
	s.Subscribe("list", []int64{1, 2}, 3)
	s.Subscribe("a", []int64{1}, 1)
	s.Subscribe("b", []int64{1}, 1)
	s.Subscribe("a", nil, 1)
	now = now.Add(3 * time.Second)
	if s.Watch(1) != 1 || s.Watch(2) != 3 {
		t.Fatal("多用户应选择最短租约")
	}
	s.Subscribe("b", nil, 1)
	now = now.Add(3 * time.Second)
	if s.Watch(1) != 3 {
		t.Fatal("详情退出后回到列表")
	}
	now = now.Add(24 * time.Second)
	if s.Watch(1) != 0 || s.Watch(2) != 0 {
		t.Fatal("异常退出应超时")
	}
}

func TestLiveAggregation(t *testing.T) {
	s := NewStore(dbtest.Open(t))
	now := time.Now().UTC().Truncate(time.Second)
	clock := func() time.Time { return now }
	s.now = clock
	ctx := t.Context()
	id := seedNode(t, s)
	token, _ := s.Prepare(ctx, id)
	f := agentproto.Frame{Node: id, Session: 10, Period: 1, Seq: 1, Time: now.UnixMilli(), Rx: 200, Tx: 100}
	info := &agentproto.SystemInfo{Session: 10, Network: "eth0@3"}
	rep := agentproto.Report{NodeID: id, Protocol: 1, Frame: &f}
	if _, err := s.Accept(ctx, token, rep); !errors.Is(err, ErrRegister) {
		t.Fatal(err)
	}
	rep.BootID = "boot"
	rep.Info = info
	push := func() {
		t.Helper()
		f.Time = now.UnixMilli()
		if r, err := s.Accept(ctx, token, rep); err != nil || r.Accepted != 1 {
			t.Fatal(r, err)
		}
	}
	push()
	rep.Info = nil
	if _, err := s.Accept(ctx, "wrong", rep); !errors.Is(err, ErrBadToken) {
		t.Fatal(err)
	}
	for i := 1; i <= 30; i++ {
		now = now.Add(time.Second)
		f.Seq++
		f.CPU = 20
		f.Rx += 10
		push()
	}
	if metricRows(t, s, id) != 1 {
		t.Fatal("实时帧不应逐秒入库")
	}
	for i := 1; i <= 6; i++ {
		now = now.Add(5 * time.Second)
		f.Seq++
		f.Period = 5
		f.CPU = 80
		f.Tx += 100
		push()
	}
	if r, err := s.Accept(ctx, token, rep); err != nil || r.Accepted != 0 || metricRows(t, s, id) != 2 {
		t.Fatal("去重错误")
	}
	check := func(want float64, x, y int64, g int) {
		t.Helper()
		var cpu float64
		var rx, tx int64
		var gap int
		err := s.db.QueryRow("SELECT cpu_percent,rx_delta,tx_delta,agent_gap FROM node_metrics WHERE node_id=? ORDER BY id DESC LIMIT 1", id).Scan(&cpu, &rx, &tx, &gap)
		if err != nil || want != cpu || rx != x || tx != y || gap != g {
			t.Fatal(err, cpu, rx, tx, gap)
		}
	}
	check(50, 300, 600, 0)
	if l, ok := s.Latest(id); !ok || l.Sample.CPUPercent != 80 {
		t.Fatal("实时值不应取时间加权值")
	}
	now = now.Add(time.Hour)
	if yes, _ := s.Writer(ctx, id, 3*time.Minute); yes {
		t.Fatal("断线后应恢复 SSH")
	}
	s = NewStore(s.db)
	s.now = clock
	rep.Info = info
	f.Seq++
	f.Rx += 77
	f.Tx += 123
	push()
	check(80, 77, 123, 1)
	now = now.Add(5 * time.Second)
	f.Reset = true
	f.Seq++
	f.Rx += 1234
	push()
	check(80, -1, -1, 1)
	if s.Remove(ctx, id) != nil {
		t.Fatal("卸载失败")
	}
	if _, ok := s.Latest(id); ok {
		t.Fatal("卸载仍显示在线")
	}
}
