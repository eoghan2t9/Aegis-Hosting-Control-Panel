//go:build linux

package svc

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestWebrootProviderWritesReadableTokenAsOwner(t *testing.T) {
	old := syscall.Umask(0o077) // would leave a root-written token unreadable
	defer syscall.Umask(old)

	var ranAs []string
	w := webrootProvider{root: t.TempDir(), owner: "alice", runAs: func(name string, fn func() error) error {
		ranAs = append(ranAs, name)
		return fn()
	}}
	if err := w.Present("example.com", "tok", "key-auth"); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(w.root, ".well-known", "acme-challenge", "tok")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o644 {
		t.Fatalf("token mode = %o, want 644", info.Mode().Perm())
	}
	if err := w.CleanUp("example.com", "tok", "key-auth"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("token not removed: %v", err)
	}
	if len(ranAs) != 2 || ranAs[0] != "alice" || ranAs[1] != "alice" {
		t.Fatalf("file operations ran as %v, want alice twice", ranAs)
	}
}
