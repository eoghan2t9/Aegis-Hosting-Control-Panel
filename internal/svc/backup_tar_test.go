package svc

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestTarWarningsAreNotFailures(t *testing.T) {
	for _, c := range []struct {
		script string
		want   bool
	}{{"exit 1", true}, {"exit 2", false}, {"kill -9 $$", false}} {
		_, err := Exec(context.Background(), "sh", "-c", c.script)
		if err == nil || tarOnlyWarned(err) != c.want {
			t.Errorf("%q: tarOnlyWarned(%v) != %v", c.script, err, c.want)
		}
	}

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := createArchive(filepath.Join(t.TempDir(), "ok.tar.gz"), dir, "."); err != nil {
		t.Errorf("plain archive: %v", err)
	}
	if err := createArchive(filepath.Join(t.TempDir(), "no.tar.gz"), dir, "missing"); err == nil {
		t.Error("a missing source must fail")
	}
}
