package node

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/litebox/litebox/internal/deployment"
)

// 只确认实际连上的那组参数。握手过程中管理员可能改过地址、端口或密钥。
func (s *Store) clearVerifiedSSH(ctx context.Context, n *Node) error {
	if n.HostKey == "" || n.SSHVerifyState != "PENDING" {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `UPDATE nodes SET ssh_verify_state = ''
		WHERE id = ? AND deleted_at IS NULL AND ssh_verify_state = 'PENDING' AND host_changed_at = ?
		AND host = ? AND ssh_port = ? AND ssh_user = ? AND ssh_host_key = ? AND ssh_key_encrypted = ?`,
		n.ID, n.HostChangedAt, n.Host, n.SSHPort, n.SSHUser, n.HostKey, n.verifyKeyCiphertext)
	return err
}

// 只接管已停止重试的行。PENDING 和 RETRY 仍归协调器处理。
type blockedApply struct {
	seq             int64
	queued, updated string
}

func (s *Service) blockedSingBox(ctx context.Context, id int64) *blockedApply {
	var b blockedApply
	err := s.store.db.QueryRowContext(ctx, `SELECT seq, queued_at, updated_at FROM apply_queue
		WHERE node_id = ? AND kind = 'SINGBOX' AND state = 'BLOCKED'`, id).Scan(&b.seq, &b.queued, &b.updated)
	if err == nil {
		return &b
	}
	if !errors.Is(err, sql.ErrNoRows) {
		s.logger.Warn("读取自动下发阻塞记录失败", "node_id", id, "error", err)
	}
	return nil
}

func (s *Service) finishBlockedSingBox(ctx context.Context, b *blockedApply, r deployment.Result) {
	if b == nil || r.Status != deployment.StatusSuccess || (r.Kind != "" && r.Kind != deployment.KindSingBox) || r.ConfigSHA256 == "" {
		return
	}
	n, err := s.store.Get(ctx, r.NodeID)
	if err != nil {
		s.logger.Warn("复核阻塞任务时读取节点失败", "node_id", r.NodeID, "error", err)
		return
	}
	if r.Revision != n.ConfigRevision || r.ConfigSHA256 != n.DeployedConfigSHA256 {
		return
	}
	if state, _ := s.ConfigStatus(ctx, n); state != ConfigInSync {
		return
	}
	// 部署期间新增的意图会递增 seq。行被删掉再新建时 seq 可能重新从 1 开始。
	res, err := s.store.db.ExecContext(ctx, `DELETE FROM apply_queue
		WHERE node_id = ? AND kind = 'SINGBOX' AND state = 'BLOCKED' AND seq = ? AND queued_at = ? AND updated_at = ?
		AND EXISTS (SELECT 1 FROM nodes WHERE id = ? AND deleted_at IS NULL AND config_revision = ? AND deployed_config_sha256 = ?)`,
		r.NodeID, b.seq, b.queued, b.updated, r.NodeID, r.Revision, r.ConfigSHA256)
	if err != nil {
		s.logger.Warn("清除已解决的自动下发阻塞失败", "node_id", r.NodeID, "error", err)
	} else if count, _ := res.RowsAffected(); count > 0 {
		s.logger.Info("已清除旧的自动下发阻塞", "node_id", r.NodeID, "revision", r.Revision)
	}
}

// ReconcileDeploymentNotices 在单活动主控启动后、协调器启动前运行。只查本地记录，
// 不触发拨测或下发。最新一次失败时不能倒查更早的成功来消除告警。
func (s *Service) ReconcileDeploymentNotices(ctx context.Context) error {
	rows, err := s.store.db.QueryContext(ctx, `SELECT n.id FROM nodes n WHERE n.deleted_at IS NULL AND
		(n.ssh_verify_state = 'PENDING' OR EXISTS (SELECT 1 FROM apply_queue q
		WHERE q.node_id = n.id AND q.kind = 'SINGBOX' AND q.state = 'BLOCKED'))`)
	if err != nil {
		return err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, id := range ids {
		if err := s.reconcileDeploymentNotice(ctx, id); err != nil {
			s.logger.Warn("保留未能复核的节点提醒", "node_id", id, "error", err)
		}
	}
	return nil
}

func (s *Service) reconcileDeploymentNotice(ctx context.Context, id int64) error {
	n, err := s.store.Get(ctx, id)
	if err != nil {
		return err
	}
	var started, steps string
	r := deployment.Result{NodeID: id, Kind: deployment.KindSingBox}
	err = s.store.db.QueryRowContext(ctx, `SELECT revision, status, config_sha256, started_at, steps_json
		FROM deployments WHERE node_id = ? AND kind = 'SINGBOX' ORDER BY id DESC LIMIT 1`, id).
		Scan(&r.Revision, &r.Status, &r.ConfigSHA256, &started, &steps)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if r.Status != deployment.StatusSuccess || r.ConfigSHA256 == "" || r.ConfigSHA256 != n.DeployedConfigSHA256 || r.Revision != n.ConfigRevision {
		return nil
	}
	at, err := time.Parse(time.RFC3339, started)
	if err != nil {
		return err
	}
	if n.HostChangedAt != "" {
		changed, err := time.Parse(time.RFC3339, n.HostChangedAt)
		if err != nil || !at.After(changed) {
			return err
		}
	}
	if n.SSHVerifyState == "PENDING" && n.HostChangedAt != "" {
		if err := json.Unmarshal([]byte(steps), &r.Steps); err != nil {
			return err
		}
		for _, step := range r.Steps {
			if step.Name == "前置检查:SSH 连接与主机身份" && step.Status == deployment.StepSuccess {
				if err := s.store.clearVerifiedSSH(ctx, n); err != nil {
					return err
				}
				break
			}
		}
	}
	if b := s.blockedSingBox(ctx, id); b != nil {
		failed, err := time.Parse(time.RFC3339, b.updated)
		if err != nil {
			return err
		}
		if at.After(failed) {
			s.finishBlockedSingBox(ctx, b, r)
		}
	}
	return nil
}
