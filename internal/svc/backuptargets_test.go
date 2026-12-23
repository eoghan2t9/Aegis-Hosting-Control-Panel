package svc

import (
	"crypto/ed25519"
	"crypto/rand"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

func TestExpiredArchivesKeepsNewestFull(t *testing.T) {
	now := time.Now()
	day := func(n int) time.Time { return now.AddDate(0, 0, -n) }
	files := []archiveFile{
		{"aegis-full-20260101-000000.tar.gz", day(20)},
		{"aegis-full-20260102-000000.tar.gz", day(10)}, // newest full, long expired
		{"aegis-user-20260103-000000.tar.gz", day(8)},
		{"aegis-user-20260109-000000.tar.gz", day(1)},
		{"aegis-notes.txt", day(30)},
		{"holiday.tar.gz", day(30)},
	}
	got := expiredArchives(files, day(3))
	want := []string{"aegis-full-20260101-000000.tar.gz", "aegis-user-20260103-000000.tar.gz"}
	if !slices.Equal(got, want) {
		t.Errorf("expired = %v, want %v", got, want)
	}
}

func TestExpiredLocalArchivesKeepsOneFull(t *testing.T) {
	now := time.Now()
	day := func(n int) time.Time { return now.AddDate(0, 0, -n) }
	files := []archiveFile{
		{"aegis-full-20260101-000000.tar.gz", day(2)},
		{"aegis-full-20260102-000000.tar.gz", day(1)},
		{"aegis-user-20260103-000000.tar.gz", day(8)},
		{"aegis-user-20260109-000000.tar.gz", day(1)},
		{"holiday.tar.gz", day(30)},
	}
	for days, want := range map[int][]string{
		0: {"aegis-full-20260101-000000.tar.gz"},
		3: {"aegis-full-20260101-000000.tar.gz", "aegis-user-20260103-000000.tar.gz"},
	} {
		if got := expiredLocalArchives(files, days, now); !slices.Equal(got, want) {
			t.Errorf("days=%d: expired = %v, want %v", days, got, want)
		}
	}
}

func testHostKey(t *testing.T) ssh.PublicKey {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	key, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func TestHostKeyPolicyRefusesAChangedKey(t *testing.T) {
	known, other := testHostKey(t), testHostKey(t)
	pinned := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(known)))
	check, algos, err := hostKeyPolicy(pinned)
	if err != nil {
		t.Fatal(err)
	}
	if err := check("example.com:22", nil, known); err != nil {
		t.Errorf("pinned key refused: %v", err)
	}
	if err := check("example.com:22", nil, other); err == nil {
		t.Error("a different host key was accepted")
	}
	if !slices.Equal(algos, []string{ssh.KeyAlgoED25519}) {
		t.Errorf("algorithms = %v", algos)
	}
	if _, _, err := hostKeyPolicy("not a key"); err == nil {
		t.Error("a corrupt pin must fail closed")
	}
}
