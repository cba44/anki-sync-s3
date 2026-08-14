package backup

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The filename is the only record of where an archive came from, so what Create
// writes and what Origin reads back have to agree. They are in the same package
// precisely so they cannot drift, and this is the test that says so.
func TestCreateAndOriginRoundTrip(t *testing.T) {
	for _, origin := range []string{"manual", "scheduled"} {
		t.Run(origin, func(t *testing.T) {
			cfg := Config{SyncBase: t.TempDir(), BackupDir: t.TempDir()}
			if err := os.WriteFile(filepath.Join(cfg.SyncBase, "collection.anki2"), []byte("x"), 0o644); err != nil {
				t.Fatal(err)
			}

			name, err := Create(cfg, origin)
			if err != nil {
				t.Fatal(err)
			}
			// Retention matches on this prefix, so an origin that pushed the name
			// out of it would silently stop archives ever being pruned.
			if !strings.HasPrefix(name, Prefix) {
				t.Errorf("%q lost the %q prefix that retention matches on", name, Prefix)
			}
			if got := Origin(name); got != origin {
				t.Errorf("Origin(%q) = %q, want %q", name, got, origin)
			}
			if _, err := os.Stat(filepath.Join(cfg.BackupDir, name)); err != nil {
				t.Errorf("archive not on disk: %v", err)
			}
		})
	}
}

// An empty origin has to leave the name exactly as it was, because Restore
// builds the pre-restore name by swapping the prefix on it.
func TestCreateWithoutOriginKeepsThePlainName(t *testing.T) {
	cfg := Config{SyncBase: t.TempDir(), BackupDir: t.TempDir()}
	name, err := Create(cfg, "")
	if err != nil {
		t.Fatal(err)
	}
	rest := strings.TrimPrefix(name, Prefix)
	if rest == "" || rest[0] < '0' || rest[0] > '9' {
		t.Errorf("%q should be the prefix followed straight by the timestamp", name)
	}

	pre := PreRestorePrefix + rest
	if got := Origin(pre); got != "pre-restore" {
		t.Errorf("Origin(%q) = %q, want pre-restore", pre, got)
	}
}

func TestOrigin(t *testing.T) {
	cases := map[string]string{
		"anki-backup-manual-20260814-153000.tar.gz":    "manual",
		"anki-backup-scheduled-20260814-140000.tar.gz": "scheduled",
		// Written before origins existed: say "backup" rather than guess.
		"anki-backup-20260814-130000.tar.gz": "backup",
		"pre-restore-20260814-120000.tar.gz": "pre-restore",
		// Uploaded under a name of someone else's choosing.
		"holiday-copy.tar.gz": "backup",
		"":                    "backup",
	}
	for name, want := range cases {
		if got := Origin(name); got != want {
			t.Errorf("Origin(%q) = %q, want %q", name, got, want)
		}
	}
}

// The origin reaches a filename, so anything that is not a plain word is
// dropped rather than written into a path.
func TestOriginSegmentRefusesAnythingUnusable(t *testing.T) {
	for _, bad := range []string{"../escape", "man ual", "MANUAL", "manual2", "man/ual", "."} {
		if got := originSegment(bad); got != "" {
			t.Errorf("originSegment(%q) = %q, want it dropped", bad, got)
		}
	}
	if got := originSegment("manual"); got != "manual-" {
		t.Errorf("originSegment(\"manual\") = %q, want \"manual-\"", got)
	}
}
