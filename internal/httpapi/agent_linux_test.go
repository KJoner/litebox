package httpapi

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/litebox/litebox/internal/agentproto"
)

// 使用独立二进制、临时库与回环服务器，既不安装服务也不接触实际节点配置。
func TestAgentProcess(t *testing.T) {
	bin := os.Getenv("LITEBOX_TEST_AGENT")
	if bin == "" {
		t.Skip("设置 LITEBOX_TEST_AGENT 指向待验证的 Linux Agent")
	}
	e, token := monitorEnv(t)
	e.login(t)
	dir := t.TempDir()
	cfg, err := json.Marshal(agentproto.Config{Server: e.server.URL, NodeID: 1, Token: token})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "config")
	if err := os.WriteFile(path, cfg, 0600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), bin, "-config", path, "-state", dir)
	cmd.Stdout = os.Stderr
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	wait := func(period int, after int64) int64 {
		t.Helper()
		deadline := time.Now().Add(12 * time.Second)
		for time.Now().Before(deadline) {
			if l, ok := e.api.agent.Store().Latest(1); ok && l.Frame.Period == period && l.Frame.Seq > after {
				if l.Frame.Memory <= 0 || l.Info.Cores <= 0 || l.Frame.Interval <= 0 {
					t.Fatalf("采样不完整 %+v", l.Frame)
				}
				t.Logf("间隔 %d 秒，实际窗口 %d ms，RSS %d KiB", period, l.Frame.Interval, l.Frame.RSS)
				return l.Frame.Seq
			}
			time.Sleep(100 * time.Millisecond)
		}
		t.Fatalf("未收到间隔 %d 的采样", period)
		return 0
	}
	watch := func(viewer string, period int, on bool) {
		t.Helper()
		ids := []int{1}
		if !on {
			ids = nil
		}
		r := e.do(t, "POST", "/api/agent/live", map[string]any{"viewer": viewer, "ids": ids, "period": period, "renew": true})
		defer r.Body.Close()
		if r.StatusCode != 200 {
			t.Fatal(r.StatusCode)
		}
	}
	seq := wait(5, 0)
	watch("list", 3, true)
	seq = wait(3, seq)
	watch("detail", 1, true)
	seq = wait(1, seq)
	seq = wait(1, seq)
	watch("detail", 1, false)
	seq = wait(3, seq)
	watch("list", 3, false)
	wait(5, seq)
	var n int
	if err := e.db.QueryRow("SELECT COUNT(*) FROM node_metrics WHERE node_id=1").Scan(&n); err != nil || n != 1 {
		t.Fatalf("历史行数 %d, %v", n, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "state.json")); !os.IsNotExist(err) {
		t.Fatal("正常上报不应落盘")
	}
}
