package node

import (
	"testing"
	"time"

	"github.com/litebox/litebox/internal/deployment"
)

func noticeFixture(t *testing.T) (*Service, deployment.Result) {
	t.Helper()
	s, n := newConfigStateFixture(t)
	ctx := t.Context()
	markDeployedWithCurrent(t, s, n.ID)
	if err := s.store.SetHostKey(ctx, n.ID, "test-host-key"); err != nil {
		t.Fatal(err)
	}
	if err := s.store.MarkHostChanged(ctx, n.ID, false); err != nil {
		t.Fatal(err)
	}
	q := deployment.NewSQLApplyQueue(s.store.db)
	if err := q.Enqueue(ctx, n.ID, deployment.DirtySingBox); err != nil {
		t.Fatal(err)
	}
	seqs, err := q.Seqs(ctx, n.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err = q.Fail(ctx, n.ID, deployment.DirtySingBox, seqs[deployment.DirtySingBox], "TLS EOF", time.Time{}); err != nil {
		t.Fatal(err)
	}
	n = reload(t, s, n.ID)
	start := time.Now().UTC().Add(time.Minute)
	return s, deployment.Result{
		NodeID: n.ID, Revision: n.ConfigRevision, ConfigSHA256: n.DeployedConfigSHA256,
		Status: deployment.StatusSuccess, StartedAt: start, FinishedAt: start.Add(time.Second),
		Steps: []deployment.Step{{Name: "前置检查:SSH 连接与主机身份", Status: deployment.StepSuccess}},
	}
}

func TestReconcileDeploymentNotices(t *testing.T) {
	s, r := noticeFixture(t)
	ctx := t.Context()
	save := func(d deployment.Result) {
		t.Helper()
		if _, err := deployment.NewStore(s.store.db).Save(ctx, d); err != nil {
			t.Fatal(err)
		}
	}
	check := func(blocked, pending bool) {
		t.Helper()
		if err := s.ReconcileDeploymentNotices(ctx); err != nil {
			t.Fatal(err)
		}
		n := reload(t, s, r.NodeID)
		if (s.blockedSingBox(ctx, r.NodeID) != nil) != blocked || (n.SSHVerifyState == "PENDING") != pending {
			t.Fatalf("期望阻塞=%t 待验证=%t，实际阻塞=%t 待验证=%s", blocked, pending, s.blockedSingBox(ctx, r.NodeID) != nil, n.SSHVerifyState)
		}
	}
	check(true, true)
	old := r
	old.StartedAt = time.Now().Add(-time.Hour)
	save(old)
	check(true, true)
	other := r
	other.Kind = deployment.KindMieru
	save(other)
	check(true, true)
	save(r)
	failed := r
	failed.Status = deployment.StatusRolledBack
	save(failed)
	check(true, true)
	wrong := r
	wrong.ConfigSHA256 = "other"
	save(wrong)
	check(true, true)
	wrong = r
	wrong.Revision++
	save(wrong)
	check(true, true)
	unverified := r
	unverified.Steps = nil
	save(unverified)
	check(false, true)
	save(r)
	check(false, false)
	check(false, false)
}

func TestFinishBlockedSingBox(t *testing.T) {
	s, r := noticeFixture(t)
	ctx := t.Context()
	b := s.blockedSingBox(ctx, r.NodeID)
	if b == nil {
		t.Fatal("未生成阻塞记录")
	}
	for _, status := range []deployment.Status{deployment.StatusRolledBack, deployment.StatusFailed} {
		r.Status = status
		s.finishBlockedSingBox(ctx, b, r)
		if s.blockedSingBox(ctx, r.NodeID) == nil {
			t.Fatalf("%s 后不应清除阻塞", status)
		}
	}
	r.Status = deployment.StatusSuccess
	q := deployment.NewSQLApplyQueue(s.store.db)
	if err := q.Enqueue(ctx, r.NodeID, deployment.DirtySingBox|deployment.DirtyRelays); err != nil {
		t.Fatal(err)
	}
	s.finishBlockedSingBox(ctx, b, r)
	seqs, err := q.Seqs(ctx, r.NodeID)
	if err != nil || seqs[deployment.DirtySingBox] != b.seq+1 {
		t.Fatal("新任务丢失", seqs, err)
	}
	if err := q.Fail(ctx, r.NodeID, deployment.DirtySingBox, b.seq+1, "新的失败", time.Time{}); err != nil {
		t.Fatal(err)
	}
	s.finishBlockedSingBox(ctx, b, r)
	newer := s.blockedSingBox(ctx, r.NodeID)
	if newer == nil || newer.seq != b.seq+1 {
		t.Fatal("误清新一轮阻塞")
	}
	r.Unchanged = true
	s.finishBlockedSingBox(ctx, newer, r)
	seqs, err = q.Seqs(ctx, r.NodeID)
	if err != nil || len(seqs) != 1 || seqs[deployment.DirtyRelays] == 0 {
		t.Fatal("应只清除已经确认配置一致的 sing-box 任务", seqs, err)
	}
}

func TestKeepBlockedIfDesiredConfigChanged(t *testing.T) {
	s, r := noticeFixture(t)
	ctx := t.Context()
	if _, err := s.store.db.ExecContext(ctx, "UPDATE node_inbounds SET listen_port=listen_port+1 WHERE node_id=?", r.NodeID); err != nil {
		t.Fatal(err)
	}
	if _, err := deployment.NewStore(s.store.db).Save(ctx, r); err != nil {
		t.Fatal(err)
	}
	if err := s.ReconcileDeploymentNotices(ctx); err != nil {
		t.Fatal(err)
	}
	if s.blockedSingBox(ctx, r.NodeID) == nil {
		t.Fatal("当前期望配置已变化，不应仅凭历史成功清除阻塞")
	}
}

func TestVerifyPendingBoundToSSHParameters(t *testing.T) {
	s, r := noticeFixture(t)
	ctx := t.Context()
	resolve := NewResolver(s.store, nil, s.logger)
	old, err := resolve(ctx, r.NodeID)
	if err != nil || old.OnConnected == nil {
		t.Fatal(err)
	}
	if _, err := s.store.db.ExecContext(ctx, "UPDATE nodes SET ssh_port=ssh_port+1 WHERE id=?", r.NodeID); err != nil {
		t.Fatal(err)
	}
	if err := old.OnConnected(ctx); err != nil {
		t.Fatal(err)
	}
	if reload(t, s, r.NodeID).SSHVerifyState != "PENDING" {
		t.Fatal("旧连接误清新地址的待验证标记")
	}
	if err := s.store.ResetHostKey(ctx, r.NodeID); err != nil {
		t.Fatal(err)
	}
	current, err := resolve(ctx, r.NodeID)
	if err != nil {
		t.Fatal(err)
	}
	if err := current.OnHostKey("test-new-key"); err != nil {
		t.Fatal(err)
	}
	if reload(t, s, r.NodeID).SSHVerifyState != "PENDING" {
		t.Fatal("仅主机密钥通过时用户认证尚未完成")
	}
	if err := current.OnConnected(ctx); err != nil {
		t.Fatal(err)
	}
	if reload(t, s, r.NodeID).SSHVerifyState != "" {
		t.Fatal("认证成功仍显示待验证")
	}
}
