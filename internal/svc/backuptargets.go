package svc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"

	"aegis/internal/store"
)

// TargetConfig is the (per-kind) connection config, JSON-marshaled and
// stored encrypted in backup_targets.config_enc.
type TargetConfig struct {
	// s3 / b2
	Endpoint  string `json:"endpoint,omitempty"`
	Bucket    string `json:"bucket,omitempty"`
	Region    string `json:"region,omitempty"`
	AccessKey string `json:"access_key,omitempty"`
	SecretKey string `json:"secret_key,omitempty"`
	UseSSL    bool   `json:"use_ssl,omitempty"`
	// sftp
	Host     string `json:"host,omitempty"`
	Port     int    `json:"port,omitempty"`
	User     string `json:"user,omitempty"`
	Password string `json:"password,omitempty"`
	Path     string `json:"path,omitempty"`
	// HostKey is the server's SSH public key in authorized_keys form, pinned on
	// first connection. A different key afterwards is refused.
	HostKey string `json:"host_key,omitempty"`
}

// CreateBackupTarget validates, encrypts and stores a new offsite target.
func (b *Backup) CreateBackupTarget(ctx context.Context, kind, label string, cfg TargetConfig, retentionDays int) (*store.BackupTarget, error) {
	if kind != store.BackupKindS3 && kind != store.BackupKindB2 && kind != store.BackupKindSFTP {
		return nil, errors.New("kind must be s3, b2 or sftp")
	}
	if retentionDays <= 0 {
		retentionDays = 30
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		return nil, err
	}
	enc, err := b.Cipher.Encrypt(string(raw))
	if err != nil {
		return nil, err
	}
	t := &store.BackupTarget{Kind: kind, Label: label, ConfigEnc: enc, RetentionDays: retentionDays, Enabled: true}
	if err := b.Store.CreateBackupTarget(ctx, t); err != nil {
		return nil, err
	}
	return t, nil
}

func (b *Backup) DeleteBackupTarget(ctx context.Context, id int64) error {
	return b.Store.DeleteBackupTarget(ctx, id)
}

func (b *Backup) ListBackupTargets(ctx context.Context) ([]*store.BackupTarget, error) {
	targets, err := b.Store.ListBackupTargets(ctx)
	if err != nil {
		return nil, err
	}
	for _, t := range targets {
		if t.Kind != store.BackupKindSFTP {
			continue
		}
		if cfg, err := b.decodeTarget(t); err == nil {
			t.HostFingerprint = hostFingerprint(cfg.HostKey)
		}
	}
	return targets, nil
}

func (b *Backup) decodeTarget(t *store.BackupTarget) (TargetConfig, error) {
	var cfg TargetConfig
	raw, err := b.Cipher.Decrypt(t.ConfigEnc)
	if err != nil {
		return cfg, err
	}
	err = json.Unmarshal([]byte(raw), &cfg)
	return cfg, err
}

// TestTarget verifies connectivity without pushing anything.
func (b *Backup) TestTarget(ctx context.Context, t *store.BackupTarget) error {
	cfg, err := b.decodeTarget(t)
	if err != nil {
		return err
	}
	switch t.Kind {
	case store.BackupKindS3, store.BackupKindB2:
		cli, err := s3Client(cfg)
		if err != nil {
			return err
		}
		ok, err := cli.BucketExists(ctx, cfg.Bucket)
		if err != nil {
			return fmt.Errorf("connect: %w", err)
		}
		if !ok {
			return fmt.Errorf("bucket %q does not exist or isn't reachable with these credentials", cfg.Bucket)
		}
		return nil
	case store.BackupKindSFTP:
		cli, closeFn, err := b.openSFTP(ctx, t, cfg)
		if err != nil {
			return err
		}
		defer closeFn()
		if cfg.Path != "" {
			if err := cli.MkdirAll(cfg.Path); err != nil {
				return fmt.Errorf("create remote path: %w", err)
			}
		}
		return nil
	}
	return errors.New("unknown target kind")
}

func s3Client(cfg TargetConfig) (*minio.Client, error) {
	if cfg.Endpoint == "" || cfg.Bucket == "" || cfg.AccessKey == "" {
		return nil, errors.New("endpoint, bucket and access key are required")
	}
	return minio.New(cfg.Endpoint, &minio.Options{
		Creds:  credentials.NewStaticV4(cfg.AccessKey, cfg.SecretKey, ""),
		Secure: cfg.UseSSL,
		Region: cfg.Region,
	})
}

// sftpClient connects to an sftp target. With cfg.HostKey set only that key is
// accepted; without it the offered key is returned so the caller can pin it.
// The key is checked during key exchange, before the password is sent.
func sftpClient(cfg TargetConfig) (*sftp.Client, func(), string, error) {
	if cfg.Host == "" || cfg.User == "" {
		return nil, nil, "", errors.New("host and user are required")
	}
	port := cfg.Port
	if port == 0 {
		port = 22
	}
	check, algos, err := hostKeyPolicy(cfg.HostKey)
	if err != nil {
		return nil, nil, "", err
	}
	var seen string
	conn, err := ssh.Dial("tcp", net.JoinHostPort(cfg.Host, fmt.Sprint(port)), &ssh.ClientConfig{
		User: cfg.User,
		Auth: []ssh.AuthMethod{ssh.Password(cfg.Password)},
		HostKeyCallback: func(host string, remote net.Addr, key ssh.PublicKey) error {
			seen = strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key)))
			return check(host, remote, key)
		},
		HostKeyAlgorithms: algos,
		Timeout:           15 * time.Second,
	})
	if err != nil {
		return nil, nil, "", fmt.Errorf("ssh dial: %w", err)
	}
	// Waiting for a reply to every 32 KB packet takes hours for a large archive.
	// A failed upload is removed and a finished one is size-checked, so
	// out-of-order writes cannot leave a bad archive behind.
	cli, err := sftp.NewClient(conn, sftp.UseConcurrentWrites(true))
	if err != nil {
		conn.Close()
		return nil, nil, "", fmt.Errorf("sftp: %w", err)
	}
	return cli, func() { cli.Close(); conn.Close() }, seen, nil
}

// hostKeyPolicy returns the host key check for a pinned key, and the algorithms
// to ask for so that the server offers that same key again.
func hostKeyPolicy(pinned string) (ssh.HostKeyCallback, []string, error) {
	if pinned == "" {
		return func(string, net.Addr, ssh.PublicKey) error { return nil }, nil, nil
	}
	want, _, _, _, err := ssh.ParseAuthorizedKey([]byte(pinned))
	if err != nil {
		return nil, nil, fmt.Errorf("stored host key: %w", err)
	}
	algos := []string{want.Type()}
	if want.Type() == ssh.KeyAlgoRSA {
		algos = []string{ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256, ssh.KeyAlgoRSA}
	}
	return func(_ string, _ net.Addr, key ssh.PublicKey) error {
		if !bytes.Equal(key.Marshal(), want.Marshal()) {
			return fmt.Errorf("host key changed: expected %s, got %s (if the change is genuine, remove the target and add it again)",
				ssh.FingerprintSHA256(want), ssh.FingerprintSHA256(key))
		}
		return nil
	}, algos, nil
}

func hostFingerprint(authorizedKey string) string {
	key, _, _, _, err := ssh.ParseAuthorizedKey([]byte(authorizedKey))
	if err != nil {
		return ""
	}
	return ssh.FingerprintSHA256(key)
}

// openSFTP connects to t, pinning its host key on the first connection.
func (b *Backup) openSFTP(ctx context.Context, t *store.BackupTarget, cfg TargetConfig) (*sftp.Client, func(), error) {
	cli, closeFn, seen, err := sftpClient(cfg)
	if err != nil {
		return nil, nil, err
	}
	if cfg.HostKey == "" {
		cfg.HostKey = seen
		if err := b.saveTargetConfig(ctx, t, cfg); err != nil {
			closeFn()
			return nil, nil, fmt.Errorf("pin host key: %w", err)
		}
	}
	t.HostFingerprint = hostFingerprint(cfg.HostKey)
	return cli, closeFn, nil
}

func (b *Backup) saveTargetConfig(ctx context.Context, t *store.BackupTarget, cfg TargetConfig) error {
	raw, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	enc, err := b.Cipher.Encrypt(string(raw))
	if err != nil {
		return err
	}
	t.ConfigEnc = enc
	return b.Store.UpdateBackupTarget(ctx, t)
}

// PushOffsite uploads a local backup archive to target and records the
// outcome on the target, so a failing upload is visible in the panel.
func (b *Backup) PushOffsite(ctx context.Context, info *BackupInfo, t *store.BackupTarget) error {
	err := b.upload(ctx, info, t)
	msg := ""
	if err != nil {
		msg = err.Error()
	}
	// The request that started a long upload may be gone by now.
	if serr := b.Store.SetBackupTargetResult(context.WithoutCancel(ctx), t.ID, msg); serr != nil {
		slog.Error("record offsite backup result", "target", t.Label, "err", serr)
	}
	return err
}

// PushAll pushes info to every enabled target. It returns the targets that now
// hold the archive and one error for each that does not.
func (b *Backup) PushAll(ctx context.Context, info *BackupInfo) ([]*store.BackupTarget, []error) {
	targets, err := b.Store.ListBackupTargets(ctx)
	if err != nil {
		return nil, []error{fmt.Errorf("list targets: %w", err)}
	}
	var ok []*store.BackupTarget
	var errs []error
	for _, t := range targets {
		if !t.Enabled {
			continue
		}
		if err := b.PushOffsite(ctx, info, t); err != nil {
			slog.Error("offsite backup push failed", "target", t.Label, "archive", info.Name, "err", err)
			errs = append(errs, fmt.Errorf("%s: %w", t.Label, err))
			continue
		}
		ok = append(ok, t)
	}
	return ok, errs
}

func (b *Backup) upload(ctx context.Context, info *BackupInfo, t *store.BackupTarget) error {
	cfg, err := b.decodeTarget(t)
	if err != nil {
		return err
	}
	f, err := os.Open(info.Path)
	if err != nil {
		return err
	}
	defer f.Close()

	switch t.Kind {
	case store.BackupKindS3, store.BackupKindB2:
		cli, err := s3Client(cfg)
		if err != nil {
			return err
		}
		_, err = cli.PutObject(ctx, cfg.Bucket, info.Name, f, info.Size, minio.PutObjectOptions{ContentType: "application/gzip"})
		return err
	case store.BackupKindSFTP:
		cli, closeFn, err := b.openSFTP(ctx, t, cfg)
		if err != nil {
			return err
		}
		defer closeFn()
		if cfg.Path != "" {
			if err := cli.MkdirAll(cfg.Path); err != nil {
				return fmt.Errorf("create remote path: %w", err)
			}
		}
		// Upload under a name retention ignores, and only give it the archive
		// name once it is known to be complete.
		final := path.Join(cfg.Path, info.Name)
		partial := path.Join(cfg.Path, "."+info.Name+".partial")
		if err := writeRemote(cli, partial, f, info.Size); err != nil {
			_ = cli.Remove(partial)
			return err
		}
		if err := cli.Rename(partial, final); err != nil {
			_ = cli.Remove(partial)
			return fmt.Errorf("rename upload: %w", err)
		}
		return nil
	}
	return errors.New("unknown target kind")
}

func writeRemote(cli *sftp.Client, name string, src io.Reader, size int64) error {
	dst, err := cli.Create(name)
	if err != nil {
		return fmt.Errorf("create remote file: %w", err)
	}
	_, err = io.Copy(dst, src)
	// A full disk or quota can surface only when the file is closed.
	if cerr := dst.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("upload: %w", err)
	}
	st, err := cli.Stat(name)
	if err != nil {
		return fmt.Errorf("verify upload: %w", err)
	}
	if st.Size() != size {
		return fmt.Errorf("upload incomplete: %d of %d bytes", st.Size(), size)
	}
	return nil
}

type archiveFile struct {
	Name    string
	ModTime time.Time
}

// expiredArchives returns the names of the backup archives older than cutoff.
// The newest full backup is never one of them, however old it is: when new
// backups stop arriving, the last good one has to survive.
func expiredArchives(files []archiveFile, cutoff time.Time) []string {
	var newestFull archiveFile
	for _, f := range files {
		if isFullArchive(f.Name) && f.ModTime.After(newestFull.ModTime) {
			newestFull = f
		}
	}
	var out []string
	for _, f := range files {
		if isArchive(f.Name) && f.Name != newestFull.Name && f.ModTime.Before(cutoff) {
			out = append(out, f.Name)
		}
	}
	return out
}

func isFullArchive(name string) bool {
	return isArchive(name) && strings.HasPrefix(name, "aegis-full-")
}

func isArchive(name string) bool {
	return strings.HasPrefix(name, "aegis-") && strings.HasSuffix(name, ".tar.gz")
}

// ApplyRetention expires old archives. Remotely each target in pushed, which
// has just received a new one, keeps its own number of days. Locally only the
// newest full backup is kept (they are too large to stack up, the history lives
// on the targets); other archives follow the shortest window of any enabled
// target, or stay indefinitely when there is none.
func (b *Backup) ApplyRetention(ctx context.Context, pushed []*store.BackupTarget) error {
	targets, err := b.Store.ListBackupTargets(ctx)
	if err != nil {
		return err
	}
	var errs []error
	shortest := 0
	for _, t := range targets {
		if t.Enabled && (shortest == 0 || t.RetentionDays < shortest) {
			shortest = t.RetentionDays
		}
	}
	for _, t := range pushed {
		if err := b.applyRemoteRetention(ctx, t); err != nil {
			errs = append(errs, fmt.Errorf("retention on %s: %w", t.Label, err))
		}
	}
	local, err := b.List()
	if err != nil {
		return errors.Join(append(errs, err)...)
	}
	files := make([]archiveFile, len(local))
	for i, info := range local {
		files[i] = archiveFile{info.Name, info.CreatedAt}
	}
	for _, name := range expiredLocalArchives(files, shortest, time.Now()) {
		if err := os.Remove(filepath.Join(b.Cfg.BackupDir, name)); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// expiredLocalArchives returns the local archives to delete: every full backup
// but the newest, and other archives older than days (0 = keep them).
func expiredLocalArchives(files []archiveFile, days int, now time.Time) []string {
	var newest archiveFile
	for _, f := range files {
		if isFullArchive(f.Name) && f.ModTime.After(newest.ModTime) {
			newest = f
		}
	}
	var out []string
	for _, f := range files {
		switch {
		case isFullArchive(f.Name):
			if f.Name != newest.Name {
				out = append(out, f.Name)
			}
		case isArchive(f.Name) && days > 0 && f.ModTime.Before(now.AddDate(0, 0, -days)):
			out = append(out, f.Name)
		}
	}
	return out
}

func (b *Backup) applyRemoteRetention(ctx context.Context, t *store.BackupTarget) error {
	cfg, err := b.decodeTarget(t)
	if err != nil {
		return err
	}
	cutoff := time.Now().AddDate(0, 0, -t.RetentionDays)
	var files []archiveFile
	var errs []error
	switch t.Kind {
	case store.BackupKindS3, store.BackupKindB2:
		cli, err := s3Client(cfg)
		if err != nil {
			return err
		}
		for obj := range cli.ListObjects(ctx, cfg.Bucket, minio.ListObjectsOptions{Prefix: "aegis-"}) {
			if obj.Err != nil {
				// An incomplete listing could hide the newest full backup.
				return obj.Err
			}
			files = append(files, archiveFile{obj.Key, obj.LastModified})
		}
		for _, name := range expiredArchives(files, cutoff) {
			if err := cli.RemoveObject(ctx, cfg.Bucket, name, minio.RemoveObjectOptions{}); err != nil {
				errs = append(errs, err)
			}
		}
	case store.BackupKindSFTP:
		cli, closeFn, err := b.openSFTP(ctx, t, cfg)
		if err != nil {
			return err
		}
		defer closeFn()
		dir := cfg.Path
		if dir == "" {
			dir = "."
		}
		entries, err := cli.ReadDir(dir)
		if err != nil {
			return err
		}
		for _, e := range entries {
			files = append(files, archiveFile{e.Name(), e.ModTime()})
		}
		for _, name := range expiredArchives(files, cutoff) {
			if err := cli.Remove(path.Join(dir, name)); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

// AutoBackup is a daily ticker: creates a full backup, pushes it to every
// enabled target, then applies retention. Same shape as SSL.AutoRenew.
func (b *Backup) AutoBackup(ctx context.Context) {
	ticker := time.NewTicker(24 * time.Hour)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			b.runScheduled(ctx)
		}
	}
}

func (b *Backup) runScheduled(ctx context.Context) {
	enabled, _ := b.Store.GetSetting(ctx, "backup_schedule_enabled")
	if enabled != "true" {
		return
	}
	if !b.running.CompareAndSwap(false, true) {
		slog.Warn("scheduled backup skipped", "err", ErrBackupRunning)
		return
	}
	defer b.running.Store(false)
	// createAndPush logs and records its own failures.
	_, _ = b.createAndPush(ctx, "full", 0)
}

// recordFailure marks every enabled target when there is nothing to push.
func (b *Backup) recordFailure(ctx context.Context, msg string) {
	targets, err := b.Store.ListBackupTargets(ctx)
	if err != nil {
		slog.Error("list backup targets", "err", err)
		return
	}
	for _, t := range targets {
		if t.Enabled {
			if err := b.Store.SetBackupTargetResult(ctx, t.ID, msg); err != nil {
				slog.Error("record offsite backup result", "target", t.Label, "err", err)
			}
		}
	}
}
