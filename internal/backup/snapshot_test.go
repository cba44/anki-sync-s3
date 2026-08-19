package backup

import (
	"archive/tar"
	"compress/gzip"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	_ "modernc.org/sqlite"
)

// A backup taken while the sync server is mid-write used to archive
// collection.anki2, -wal and -shm as three ordinary files, read at three
// different moments. The archive could hold a database and a WAL that
// disagreed — which looks fine until the day someone restores it.

func TestBackupOfALiveCollectionIsConsistent(t *testing.T) {
	cfg := Config{SyncBase: t.TempDir(), BackupDir: t.TempDir()}
	live := filepath.Join(cfg.SyncBase, "alice", "collection.anki2")
	if err := os.MkdirAll(filepath.Dir(live), 0o755); err != nil {
		t.Fatal(err)
	}

	db := openWAL(t, live)
	mustExec(t, db, `CREATE TABLE cards (id INTEGER PRIMARY KEY)`)
	for i := 1; i <= 13; i++ {
		mustExec(t, db, `INSERT INTO cards (id) VALUES (?)`, i)
	}

	// A writer holding an open transaction, exactly as a sync in progress
	// would. It stays open across the backup and is never committed.
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`INSERT INTO cards (id) VALUES (999)`); err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()

	name, err := Create(cfg, "manual")
	if err != nil {
		t.Fatalf("backup failed with a collection open for writing: %v", err)
	}

	members := archiveMembers(t, filepath.Join(cfg.BackupDir, name))

	// The uncommitted row must not be in the archive, and neither must the
	// files that would let it reappear halfway.
	for _, unwanted := range []string{"alice/collection.anki2-wal", "alice/collection.anki2-shm"} {
		if _, ok := members[unwanted]; ok {
			t.Errorf("%s was archived; a checkpointed copy does not need it, and restoring it risks a mismatched pair", unwanted)
		}
	}

	body, ok := members["alice/collection.anki2"]
	if !ok {
		t.Fatalf("the collection is not in the archive at all; members: %v", keys(members))
	}

	// The real assertion: what was archived opens and reads as a database.
	restored := filepath.Join(t.TempDir(), "collection.anki2")
	if err := os.WriteFile(restored, body, 0o644); err != nil {
		t.Fatal(err)
	}
	rdb, err := sql.Open("sqlite", "file:"+filepath.ToSlash(restored)+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer rdb.Close()

	var count int
	if err := rdb.QueryRow(`SELECT count(*) FROM cards`).Scan(&count); err != nil {
		t.Fatalf("the archived collection does not read back as a database: %v", err)
	}
	if count != 13 {
		t.Errorf("archived collection has %d cards, want the 13 committed before the backup", count)
	}
}

// media.db carries a WAL of its own, and the client uses it to know which files
// it already has, so it gets the same treatment.
func TestMediaDatabaseIsSnapshottedToo(t *testing.T) {
	cfg := Config{SyncBase: t.TempDir(), BackupDir: t.TempDir()}
	dir := filepath.Join(cfg.SyncBase, "alice")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	db := openWAL(t, filepath.Join(dir, "media.db"))
	mustExec(t, db, `CREATE TABLE media (fname TEXT)`)
	mustExec(t, db, `INSERT INTO media (fname) VALUES ('cat.png')`)

	name, err := Create(cfg, "manual")
	if err != nil {
		t.Fatal(err)
	}
	members := archiveMembers(t, filepath.Join(cfg.BackupDir, name))
	if _, ok := members["alice/media.db"]; !ok {
		t.Errorf("media.db missing from the archive; members: %v", keys(members))
	}
	if _, ok := members["alice/media.db-wal"]; ok {
		t.Error("media.db-wal was archived alongside a checkpointed copy")
	}
}

// Anything that is not a database is still archived byte for byte.
func TestOrdinaryFilesAreUntouched(t *testing.T) {
	cfg := Config{SyncBase: t.TempDir(), BackupDir: t.TempDir()}
	dir := filepath.Join(cfg.SyncBase, "alice", "media")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "cat.png"), []byte("not really a png"), 0o644); err != nil {
		t.Fatal(err)
	}

	name, err := Create(cfg, "manual")
	if err != nil {
		t.Fatal(err)
	}
	members := archiveMembers(t, filepath.Join(cfg.BackupDir, name))
	if got := string(members["alice/media/cat.png"]); got != "not really a png" {
		t.Errorf("media file came back as %q", got)
	}
}

// A file that is not a usable database must not fail the backup: it is copied
// as-is, with a warning, because an imperfect backup beats no backup.
func TestUnreadableDatabaseFallsBackToACopy(t *testing.T) {
	cfg := Config{SyncBase: t.TempDir(), BackupDir: t.TempDir()}
	dir := filepath.Join(cfg.SyncBase, "alice")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "collection.anki2"), []byte("this is not a database"), 0o644); err != nil {
		t.Fatal(err)
	}
	var warnings []string
	cfg.Logf = func(format string, args ...any) { warnings = append(warnings, format) }

	name, err := Create(cfg, "manual")
	if err != nil {
		t.Fatalf("a corrupt collection failed the whole backup: %v", err)
	}
	members := archiveMembers(t, filepath.Join(cfg.BackupDir, name))
	if got := string(members["alice/collection.anki2"]); got != "this is not a database" {
		t.Errorf("fallback copy came back as %q", got)
	}
	if len(warnings) == 0 {
		t.Error("falling back to a plain copy was not reported")
	}
}

func openWAL(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(path))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	mustExec(t, db, `PRAGMA journal_mode=WAL`)
	return db
}

func mustExec(t *testing.T, db *sql.DB, q string, args ...any) {
	t.Helper()
	if _, err := db.Exec(q, args...); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

func archiveMembers(t *testing.T, path string) map[string][]byte {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string][]byte{}
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if err != nil {
			break
		}
		if h.Typeflag != tar.TypeReg {
			continue
		}
		buf := make([]byte, h.Size)
		_, _ = tr.Read(buf)
		out[strings.TrimSuffix(h.Name, "/")] = buf
	}
	return out
}

func keys(m map[string][]byte) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}
