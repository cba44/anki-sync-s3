package backup

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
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

// age places an archive in the past. Retention reads mtimes, so a test that
// wants an old archive has to say so explicitly: everything a test writes is
// otherwise seconds old and inside every window.
func age(t *testing.T, dir, name string, days int) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	when := time.Now().AddDate(0, 0, -days)
	if err := os.Chtimes(path, when, when); err != nil {
		t.Fatal(err)
	}
	return name
}

func scheduled(t *testing.T, dir string, days int) string {
	t.Helper()
	return age(t, dir, fmt.Sprintf("%s%s-%s.tar.gz", Prefix, OriginScheduled, gostamp(days)), days)
}

func manual(t *testing.T, dir string, days int) string {
	t.Helper()
	return age(t, dir, fmt.Sprintf("%smanual-%s.tar.gz", Prefix, gostamp(days)), days)
}

// gostamp gives each archive the timestamp its age implies, so the names in a
// failure message read the way real ones do.
func gostamp(days int) string {
	return time.Now().AddDate(0, 0, -days).Format("20060102-150405")
}

func present(t *testing.T, dir string, names ...string) {
	t.Helper()
	for _, n := range names {
		if _, err := os.Stat(filepath.Join(dir, n)); err != nil {
			t.Errorf("%s should still be there: %v", n, err)
		}
	}
}

func gone(t *testing.T, dir string, names ...string) {
	t.Helper()
	for _, n := range names {
		if _, err := os.Stat(filepath.Join(dir, n)); err == nil {
			t.Errorf("%s should have been pruned", n)
		}
	}
}

func TestPruneRetiresScheduledArchivesPastTheWindow(t *testing.T) {
	dir := t.TempDir()
	var recent, old []string
	// Eight past the window: the floor saves seven of them, and the eighth is
	// the one deletion this proves happens at all.
	for d := 20; d < 28; d++ {
		old = append(old, scheduled(t, dir, d))
	}
	for d := 1; d < 4; d++ {
		recent = append(recent, scheduled(t, dir, d))
	}

	removed, err := Prune(Config{BackupDir: dir, KeepDays: 14})
	if err != nil {
		t.Fatal(err)
	}
	// The three recent ones plus the floor's seven leaves exactly the oldest
	// four to go.
	if len(removed) != 4 {
		t.Fatalf("removed %v, want the 4 oldest", removed)
	}
	present(t, dir, recent...)
	present(t, dir, old[:4]...)
	gone(t, dir, old[4:]...)
}

// The floor is what stands between a long idle period and an empty backup
// directory: with every scheduled archive past the window, seven survive.
func TestPruneKeepsTheFloorWhenEverythingIsOld(t *testing.T) {
	dir := t.TempDir()
	var names []string
	for d := 30; d < 40; d++ {
		names = append(names, scheduled(t, dir, d))
	}

	removed, err := Prune(Config{BackupDir: dir, KeepDays: 14})
	if err != nil {
		t.Fatal(err)
	}
	if len(removed) != len(names)-MinKeep {
		t.Fatalf("removed %d archives, want %d with the floor at %d", len(removed), len(names)-MinKeep, MinKeep)
	}
	present(t, dir, names[:MinKeep]...)
}

// Retention owns scheduled archives and nothing else. A manual backup, an
// archive uploaded under a name of someone else's choosing and a pre-restore
// snapshot are each somebody's deliberate act, and age alone must never take
// one away.
func TestPruneLeavesEverythingThatIsNotScheduled(t *testing.T) {
	dir := t.TempDir()
	keep := []string{
		manual(t, dir, 400),
		age(t, dir, Prefix+"20260101-120000.tar.gz", 400), // written before origins existed
		age(t, dir, PreRestorePrefix+"20260101-120000.tar.gz", 400),
		age(t, dir, "holiday-copy.tar.gz", 400),
	}
	// Enough old scheduled archives to spend the floor, so nothing else is
	// surviving on it: these four are kept because of what they are.
	var sched []string
	for d := 20; d < 21+MinKeep; d++ {
		sched = append(sched, scheduled(t, dir, d))
	}

	removed, err := Prune(Config{BackupDir: dir, KeepDays: 14})
	if err != nil {
		t.Fatal(err)
	}
	// The year-old archives are older than every scheduled one: were they in
	// the list at all, they would be first to go.
	if len(removed) != 1 || removed[0] != sched[len(sched)-1] {
		t.Fatalf("removed %v, want only the oldest scheduled archive %s", removed, sched[len(sched)-1])
	}
	present(t, dir, keep...)
	present(t, dir, sched[:MinKeep]...)
}

// The reason the floor counts scheduled archives alone: a burst of manual
// backups would otherwise fill all seven slots and let the entire scheduled
// history age out behind them, leaving seven copies of one afternoon.
func TestManualBackupsDoNotFillTheFloor(t *testing.T) {
	dir := t.TempDir()
	var manuals, olds []string
	for i := 0; i < MinKeep; i++ {
		manuals = append(manuals, manual(t, dir, 0))
		time.Sleep(time.Millisecond) // distinct mtimes, distinct names
	}
	for d := 20; d < 20+MinKeep; d++ {
		olds = append(olds, scheduled(t, dir, d))
	}

	if _, err := Prune(Config{BackupDir: dir, KeepDays: 14}); err != nil {
		t.Fatal(err)
	}
	present(t, dir, manuals...)
	present(t, dir, olds...)
}
