package svc

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"

	"aegis/internal/config"
	"aegis/internal/store"
)

// testSFTPServer serves the local filesystem over sftp on loopback.
func testSFTPServer(t *testing.T, addr string) (string, func()) {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	conf := &ssh.ServerConfig{PasswordCallback: func(_ ssh.ConnMetadata, pw []byte) (*ssh.Permissions, error) {
		if string(pw) != "test-password" {
			return nil, errors.New("denied")
		}
		return nil, nil
	}}
	conf.AddHostKey(signer)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				_, chans, reqs, err := ssh.NewServerConn(c, conf)
				if err != nil {
					return
				}
				go ssh.DiscardRequests(reqs)
				for nc := range chans {
					ch, chReqs, err := nc.Accept()
					if err != nil {
						return
					}
					go func() {
						for r := range chReqs {
							_ = r.Reply(r.Type == "subsystem", nil)
						}
					}()
					go func() {
						srv, err := sftp.NewServer(ch)
						if err == nil {
							_ = srv.Serve()
						}
						ch.Close()
					}()
				}
			}()
		}
	}()
	return ln.Addr().String(), func() { ln.Close() }
}

func TestSFTPPushPinsHostKeyAndReportsFailures(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.New(filepath.Join(dir, "x.db"))
	if err != nil {
		t.Fatal(err)
	}
	cipher, err := NewCipher("test-secret")
	if err != nil {
		t.Fatal(err)
	}
	local, remote := filepath.Join(dir, "local"), filepath.Join(dir, "remote")
	if err := os.MkdirAll(local, 0o700); err != nil {
		t.Fatal(err)
	}
	b := &Backup{Cfg: &config.Config{BackupDir: local}, Store: st, Cipher: cipher}

	addr, stop := testSFTPServer(t, "127.0.0.1:0")
	host, p, _ := net.SplitHostPort(addr)
	port, _ := strconv.Atoi(p)
	target, err := b.CreateBackupTarget(ctx, store.BackupKindSFTP, "test",
		TargetConfig{Host: host, Port: port, User: "u", Password: "test-password", Path: remote}, 3)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.TestTarget(ctx, target); err != nil {
		t.Fatal(err)
	}

	stale := filepath.Join(remote, "aegis-full-20200101-000000.tar.gz")
	old := time.Now().AddDate(0, 0, -30)
	if err := os.WriteFile(stale, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(stale, old, old); err != nil {
		t.Fatal(err)
	}
	info := &BackupInfo{Name: "aegis-full-20260101-000000.tar.gz", Size: 7}
	info.Path = filepath.Join(local, info.Name)
	if err := os.WriteFile(info.Path, []byte("archive"), 0o600); err != nil {
		t.Fatal(err)
	}

	// A wrong size stands in for a truncated upload: nothing is left behind,
	// the failure is recorded and the old remote backup survives.
	short := *info
	short.Size = 99
	if _, errs := b.PushAll(ctx, &short); len(errs) != 1 {
		t.Fatalf("truncated upload: errors = %v", errs)
	}
	if entries, _ := os.ReadDir(remote); len(entries) != 1 {
		t.Fatalf("truncated upload left files: %v", entries)
	}
	if err := b.ApplyRetention(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stale); err != nil {
		t.Fatal("retention without a successful push removed a remote backup")
	}
	list, _ := b.ListBackupTargets(ctx)
	if !strings.Contains(list[0].LastError, "incomplete") || list[0].LastOKAt != "" {
		t.Errorf("after failure: %+v", list[0])
	}
	if !strings.HasPrefix(list[0].HostFingerprint, "SHA256:") {
		t.Errorf("host key not pinned: %q", list[0].HostFingerprint)
	}

	pushed, errs := b.PushAll(ctx, info)
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	if err := b.ApplyRetention(ctx, pushed); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(filepath.Join(remote, info.Name)); string(got) != "archive" {
		t.Errorf("uploaded content = %q", got)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Error("expired remote backup was kept")
	}
	list, _ = b.ListBackupTargets(ctx)
	if list[0].LastError != "" || list[0].LastOKAt == "" {
		t.Errorf("after success: %+v", list[0])
	}

	// Another server on the same address has another key and must be refused.
	stop()
	_, stop2 := testSFTPServer(t, addr)
	defer stop2()
	if _, errs := b.PushAll(ctx, info); len(errs) != 1 || !strings.Contains(errs[0].Error(), "host key changed") {
		t.Errorf("changed host key: errors = %v", errs)
	}
}
