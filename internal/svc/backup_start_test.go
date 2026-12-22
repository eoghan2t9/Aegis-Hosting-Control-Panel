package svc

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"aegis/internal/config"
	"aegis/internal/store"
)

func TestStartOutlivesTheRequestAndRunsOneAtATime(t *testing.T) {
	dir := t.TempDir()
	st, err := store.New(filepath.Join(dir, "x.db"))
	if err != nil {
		t.Fatal(err)
	}
	b := &Backup{Cfg: &config.Config{BackupDir: filepath.Join(dir, "backups")}, Store: st}

	// The request is already gone, as when a browser has given up.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	release, result := make(chan struct{}), make(chan error, 1)
	err = b.Start(ctx, "full", 0, func(info *BackupInfo, err error) {
		<-release
		result <- err
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Start(ctx, "full", 0, nil); !errors.Is(err, ErrBackupRunning) {
		t.Errorf("second start: %v", err)
	}
	close(release)
	select {
	case err := <-result:
		if err != nil {
			t.Errorf("backup failed after its request ended: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("backup did not finish")
	}
}
