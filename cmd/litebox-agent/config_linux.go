package main

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/litebox/litebox/internal/agentproto"
)

func enabled(b *bool) bool { return b == nil || *b }
func defaults(m *agentproto.Monitor) (*agentproto.Monitor, error) {
	if m == nil {
		m = &agentproto.Monitor{}
	}
	if m.Mount == "" {
		m.Mount = "/"
	}
	switch m.Mode {
	case "", "normal", "eco", "realtime":
	default:
		return nil, errors.New("未知监控模式")
	}
	for _, v := range []struct {
		p          *int
		def, limit int
	}{
		{&m.Normal, 0, 60}, {&m.Realtime, 1, 60}, {&m.Eco, 10, 60}, {&m.TTL, 30, 30},
		{&m.CPU, 5, 60}, {&m.Memory, 5, 60}, {&m.Network, 1, 60}, {&m.Disk, 60, 3600},
		{&m.Load, 10, 300}, {&m.Connections, 10, 300}, {&m.System, 21600, 86400},
		{&m.Connect, 10, 60}, {&m.Write, 5, 60}, {&m.RetryMin, 1, 60}, {&m.RetryMax, 60, 600},
		{&m.LogMB, 1, 5}, {&m.LogFiles, 3, 3},
	} {
		if *v.p == 0 {
			*v.p = v.def
		}
		if *v.p < 0 || *v.p > v.limit {
			return nil, errors.New("监控参数超出范围")
		}
	}
	for _, name := range m.Interfaces {
		if name == "" || len(name) > 15 || strings.ContainsAny(name, " /\t\r\n") || name == "." || name == ".." {
			return nil, errors.New("无效监控网卡")
		}
	}
	if !filepath.IsAbs(m.Mount) || len(m.Interfaces) > 32 || m.RetryMin > m.RetryMax {
		return nil, errors.New("监控挂载点、网卡数或重试范围无效")
	}
	return m, nil
}

// log.Logger 串行调用 Write。文件日志仅显式启用，失败时回退标准输出。
type rotatingLog struct {
	dir   string
	limit int64
	files int
}

func (l *rotatingLog) Write(b []byte) (int, error) {
	if os.MkdirAll(l.dir, 0700) != nil {
		return os.Stdout.Write(b)
	}
	path := filepath.Join(l.dir, "agent.log")
	name := func(i int) string {
		if i == 0 {
			return path
		}
		return path + "." + strconv.Itoa(i)
	}
	if st, err := os.Stat(path); err == nil && st.Size()+int64(len(b)) > l.limit {
		for i := l.files - 1; i > 0; i-- {
			_ = os.Rename(name(i-1), name(i))
		}
		if err := os.Truncate(path, 0); err != nil && !os.IsNotExist(err) {
			return os.Stdout.Write(b)
		}
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return os.Stdout.Write(b)
	}
	defer f.Close()
	return f.Write(b)
}
