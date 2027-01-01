package sshx

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"log/slog"
	"net"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

// 本地 SSH 服务只接受测试账号，验证回调不能早于双方认证，也不能在连接复用时触发。
func TestPoolConnectedAfterAuthentication(t *testing.T) {
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &ssh.ServerConfig{PasswordCallback: func(meta ssh.ConnMetadata, _ []byte) (*ssh.Permissions, error) {
		if meta.User() != "accepted" {
			return nil, errors.New("拒绝测试账号")
		}
		return nil, nil
	}}
	cfg.AddHostKey(signer)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				_ = c.SetDeadline(time.Now().Add(10 * time.Second))
				conn, _, _, err := ssh.NewServerConn(c, cfg)
				if err == nil {
					defer conn.Close()
					_ = conn.Wait()
				}
			}()
		}
	}()
	calls := 0
	target := Target{Host: "127.0.0.1", Port: ln.Addr().(*net.TCPAddr).Port, User: "accepted", Password: t.Name(), KnownHostKey: "wrong",
		OnConnected: func(context.Context) error { calls++; return nil }}
	p := NewPool(func(context.Context, int64) (Target, error) { return target, nil }, slog.Default())
	defer p.CloseAll()
	connect := func() error { return p.Do(t.Context(), 1, func(*Client) error { return nil }) }
	if err := connect(); err == nil || calls != 0 {
		t.Fatal("身份不一致时不应确认", err, calls)
	}
	target.KnownHostKey = base64.StdEncoding.EncodeToString(signer.PublicKey().Marshal())
	target.User = "denied"
	if err := connect(); err == nil || calls != 0 {
		t.Fatal("用户认证失败时不应确认", err, calls)
	}
	target.User = "accepted"
	for range 2 {
		if err := connect(); err != nil || calls != 1 {
			t.Fatal("一次新建连接只确认一次", err, calls)
		}
	}
}
