package backup

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	_ "modernc.org/sqlite"
)

// Collections are live SQLite databases in WAL mode, and the sync server may be
// mid-write while a backup runs. Copying collection.anki2, -wal and -shm as
// three ordinary files reads them at three different moments, so an archive can
// hold a database and a WAL that disagree — a backup that looks fine until the
// day it is restored.
//
// VACUUM INTO writes a consistent, fully checkpointed copy while writing
// continues. That copy goes into the archive under the live file's name and the
// -wal/-shm are not archived at all, because a checkpointed database does not
// need them.

// dbNames are the SQLite databases inside a user directory. Both carry a -wal
// beside them, and both are worth snapshotting: media.db is how the client
// knows which files it already has.
var dbNames = []string{"collection.anki2", "media.db"}

// snapshots maps a live database path to its consistent copy.
type snapshots struct {
	dir   string            // holds the copies; outside SyncBase so the walk cannot see it
	files map[string]string // live path -> snapshot path
}

// snapshotDatabases copies every SQLite database under root. A database that
// cannot be snapshotted is left out of the map, so the walk falls back to
// copying it as an ordinary file: an imperfect backup beats no backup.
func snapshotDatabases(root string, logf func(string, ...any)) (*snapshots, error) {
	dir, err := os.MkdirTemp("", "anki-snapshot-*")
	if err != nil {
		return nil, err
	}
	s := &snapshots{dir: dir, files: map[string]string{}}

	entries, err := os.ReadDir(root)
	if err != nil {
		s.cleanup()
		return nil, err
	}
	for _, e := range entries {
		if !e.IsDir() || IsInternal(e.Name()) {
			continue
		}
		for i, name := range dbNames {
			live := filepath.Join(root, e.Name(), name)
			if _, err := os.Stat(live); err != nil {
				continue
			}
			dst := filepath.Join(dir, fmt.Sprintf("%s-%d-%s", e.Name(), i, name))
			if err := vacuumInto(live, dst); err != nil {
				logf("WARNING: could not snapshot %s, copying it as-is: %v", live, err)
				continue
			}
			s.files[live] = dst
		}
	}
	return s, nil
}

// vacuumInto writes a consistent copy of one database.
func vacuumInto(live, dst string) error {
	// Read-only, and never immutable=1: that flag skips the WAL, so recent
	// writes would silently be missing from the copy.
	db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(live)+"?mode=ro")
	if err != nil {
		return err
	}
	defer db.Close()

	// VACUUM INTO refuses to overwrite, so the destination must not exist.
	_ = os.Remove(dst)
	if _, err := db.Exec("VACUUM INTO ?", dst); err != nil {
		_ = os.Remove(dst)
		return err
	}
	return nil
}

// pathFor returns the file to archive in place of path, and whether path should
// be skipped entirely.
func (s *snapshots) pathFor(path string) (string, bool) {
	if s == nil {
		return path, false
	}
	if snap, ok := s.files[path]; ok {
		return snap, false
	}
	// -wal and -shm belong to a snapshotted database: the copy already contains
	// everything they held, and archiving them would restore a mismatched pair.
	for _, suffix := range []string{"-wal", "-shm"} {
		if base := strings.TrimSuffix(path, suffix); base != path {
			if _, ok := s.files[base]; ok {
				return "", true
			}
		}
	}
	return path, false
}

func (s *snapshots) cleanup() {
	if s != nil && s.dir != "" {
		_ = os.RemoveAll(s.dir)
	}
}
