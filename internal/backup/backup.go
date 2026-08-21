// Package backup creates, prunes and restores the sync data archives.
//
// This replaces scripts/backup.sh and scripts/restore.sh. Doing it in-process
// removes the last reason for cron, a shell and an env-export file, and it
// makes the two risky moments — a half-written archive, and a restore that
// fails partway — recoverable rather than merely unlikely.
package backup

import (
	"archive/tar"
	"compress/gzip"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"anki-sync/internal/archive"
)

const (
	// Prefix marks an archive as one of ours, whatever wrote it. pre-restore
	// snapshots deliberately use a different one: they exist for the moment a
	// restore turns out to be wrong, which may be discovered weeks later.
	// Neither prefix decides what retention deletes — the origin does, below.
	Prefix           = "anki-backup-"
	PreRestorePrefix = "pre-restore-"

	// OriginScheduled names the backups retention owns. It is a constant
	// because two distant places have to agree on the word: the schedule that
	// writes it into a filename, and Prune, which recognises its own archives
	// by reading it back.
	OriginScheduled = "scheduled"

	// MinKeep is the floor on retention. Pruning purely by age would, after a
	// long idle period, delete every scheduled archive but the one just
	// written — because they are all older than the window. The floor engages
	// exactly when something has already gone wrong.
	MinKeep = 7

	// restoreTmpPrefix names the staging and rollback directories. They live
	// inside SYNC_BASE because it is a mount point: its parent is a different
	// filesystem, where a rename would not be atomic. Everything that walks the
	// tree has to skip them.
	restoreTmpPrefix = ".restore-tmp-"
	restoreOldPrefix = ".restore-old-"
)

type Config struct {
	SyncBase  string
	BackupDir string
	KeepDays  int

	// Logf reports things worth knowing that are not failures — a database that
	// could not be snapshotted, say. Optional: nil means say nothing.
	Logf func(string, ...any)
}

func (c Config) logf() func(string, ...any) {
	if c.Logf == nil {
		return func(string, ...any) {}
	}
	return c.Logf
}

// IsInternal reports whether a directory entry is one of ours rather than sync
// data. A backup taken during a restore would otherwise contain the staging
// copy, doubling its size and confusing the storage figures.
func IsInternal(name string) bool {
	return strings.HasPrefix(name, restoreTmpPrefix) || strings.HasPrefix(name, restoreOldPrefix)
}

// Create writes a new archive and returns its name.
//
// origin ("manual", "scheduled") goes into the filename, because the directory
// listing is the only record of where an archive came from — nothing else
// persists it, and the dashboard used to call every archive "scheduled" as a
// result. An empty origin leaves the name in its original form, which is what
// the pre-restore snapshot wants before it renames the file.
//
// The archive is built into a .part file and renamed once complete: written in
// place, an interrupted backup leaves a truncated file that still looks like an
// archive until something tries to read it.
func Create(cfg Config, origin string) (string, error) {
	if err := os.MkdirAll(cfg.BackupDir, 0o755); err != nil {
		return "", err
	}
	name := Prefix + originSegment(origin) + time.Now().Format("20060102-150405") + ".tar.gz"
	final := filepath.Join(cfg.BackupDir, name)

	tmp, err := os.CreateTemp(cfg.BackupDir, ".backup-*.part")
	if err != nil {
		return "", err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName) // no-op once renamed

	// Consistent copies of the live databases, taken before the walk so the
	// archive cannot contain a database and a WAL that disagree.
	snaps, err := snapshotDatabases(cfg.SyncBase, cfg.logf())
	if err != nil {
		return "", err
	}
	defer snaps.cleanup()

	if err := writeArchive(tmp, cfg.SyncBase, snaps); err != nil {
		tmp.Close()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	if err := os.Rename(tmpName, final); err != nil {
		return "", err
	}
	return name, nil
}

// originSegment renders an origin for use in a filename, or "" if it cannot be
// used as one. Only plain lowercase words are allowed: the origin ends up in a
// path, and the timestamp that follows it is what tells the two apart when the
// name is read back.
func originSegment(origin string) string {
	if origin == "" {
		return ""
	}
	for _, r := range origin {
		if r < 'a' || r > 'z' {
			return ""
		}
	}
	return origin + "-"
}

// Origin recovers what Create recorded. Archives written before origins existed,
// and those uploaded under a name of someone else's choosing, report "backup":
// the honest answer when the name carries no origin, and better than the guess
// of "scheduled" this replaces.
func Origin(name string) string {
	switch {
	case strings.HasPrefix(name, PreRestorePrefix):
		return "pre-restore"
	case !strings.HasPrefix(name, Prefix):
		return "backup"
	}
	rest := strings.TrimPrefix(name, Prefix)
	word, _, found := strings.Cut(rest, "-")
	if !found || word == "" {
		return "backup"
	}
	// A leading digit is the timestamp, not an origin.
	if word[0] >= '0' && word[0] <= '9' {
		return "backup"
	}
	return word
}

func writeArchive(w io.Writer, root string, snaps *snapshots) error {
	gz := gzip.NewWriter(w)
	tw := tar.NewWriter(gz)

	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		// Skip our own staging directories, and anything that is not a plain
		// file or directory — the validator refuses links and devices on the
		// way back in, so writing them would produce an archive we would then
		// refuse to restore.
		if info.IsDir() && IsInternal(filepath.Base(path)) {
			return filepath.SkipDir
		}
		if !info.Mode().IsRegular() && !info.IsDir() {
			return nil
		}

		// A live SQLite database is archived from its consistent snapshot
		// instead, and its -wal/-shm are skipped: see snapshot.go.
		source := path
		if !info.IsDir() {
			var skip bool
			if source, skip = snaps.pathFor(path); skip {
				return nil
			}
			if source != path {
				st, err := os.Stat(source)
				if err != nil {
					return err
				}
				info = st
			}
		}

		h, err := tar.FileInfoHeader(info, "")
		if err != nil {
			return err
		}
		// Named for the live file even when the bytes come from a snapshot, so
		// a restore puts it back where it belongs.
		h.Name = filepath.ToSlash(rel)
		if info.IsDir() {
			h.Name += "/"
		}
		if err := tw.WriteHeader(h); err != nil {
			return err
		}
		if info.IsDir() {
			return nil
		}

		f, err := os.Open(source)
		if err != nil {
			// A file that vanished mid-walk (a WAL being checkpointed, say) is
			// not a reason to fail the whole backup.
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		defer f.Close()
		_, err = io.Copy(tw, f)
		return err
	})
	if err != nil {
		return err
	}
	if err := tw.Close(); err != nil {
		return err
	}
	return gz.Close()
}

// Prune deletes scheduled archives older than KeepDays, always keeping the
// MinKeep most recent of them whatever their age. It returns the names it
// removed.
//
// Only scheduled archives are considered, so both rules are counted over them
// alone. Everything else the directory holds — a manual backup, an uploaded
// one, a pre-restore snapshot — is left permanently: each is a deliberate act
// by a person, and the moment worth keeping is the one they chose, not one that
// happened to fall on the cron. That also stops manual backups from crowding
// out the history: taken in a burst, seven of them would otherwise fill the
// floor by themselves and let every older scheduled archive age out, leaving
// seven copies of a single afternoon — the very outcome MinKeep exists to
// prevent.
func Prune(cfg Config) ([]string, error) {
	entries, err := os.ReadDir(cfg.BackupDir)
	if err != nil {
		return nil, err
	}

	type row struct {
		name string
		mod  time.Time
	}
	var archives []row
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".tar.gz") || Origin(e.Name()) != OriginScheduled {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		archives = append(archives, row{e.Name(), info.ModTime()})
	}
	sort.Slice(archives, func(i, j int) bool { return archives[i].mod.After(archives[j].mod) })

	cutoff := time.Now().AddDate(0, 0, -cfg.KeepDays)
	var removed []string
	for i, a := range archives {
		if i < MinKeep || !a.mod.Before(cutoff) {
			continue
		}
		if err := os.Remove(filepath.Join(cfg.BackupDir, a.name)); err == nil {
			removed = append(removed, a.name)
		}
	}
	return removed, nil
}

// Restore unpacks an archive over SYNC_BASE.
//
// It stages the extraction first: a truncated or corrupt archive fails before
// the live collection is touched. Wiping first and extracting second — what the
// shell script did — turns a bad archive into total data loss whose only
// recovery is a second restore.
func Restore(cfg Config, name string) (snapshot string, err error) {
	src := filepath.Join(cfg.BackupDir, name)

	// Re-verified here as well as at upload: an archive can arrive by being
	// copied straight into the mounted backup directory.
	f, err := os.Open(src)
	if err != nil {
		return "", err
	}
	if err := archive.Verify(f); err != nil {
		f.Close()
		return "", err
	}
	f.Close()

	// No origin: the name is about to become a pre-restore one, and that prefix
	// is the origin.
	snapshot, err = Create(Config{SyncBase: cfg.SyncBase, BackupDir: cfg.BackupDir}, "")
	if err != nil {
		return "", fmt.Errorf("pre-restore snapshot failed, refusing to continue: %w", err)
	}
	// Rename it so retention leaves it alone.
	pre := PreRestorePrefix + strings.TrimPrefix(snapshot, Prefix)
	if err := os.Rename(filepath.Join(cfg.BackupDir, snapshot), filepath.Join(cfg.BackupDir, pre)); err == nil {
		snapshot = pre
	}

	stage, err := os.MkdirTemp(cfg.SyncBase, restoreTmpPrefix+"*")
	if err != nil {
		return snapshot, err
	}
	defer os.RemoveAll(stage)

	if err := extract(src, stage); err != nil {
		return snapshot, fmt.Errorf("extraction failed, sync data untouched: %w", err)
	}

	// From here the live tree changes. Move it aside rather than deleting it,
	// so a failure part way through the swap is still recoverable on disk.
	old, err := os.MkdirTemp(cfg.SyncBase, restoreOldPrefix+"*")
	if err != nil {
		return snapshot, err
	}
	live, err := os.ReadDir(cfg.SyncBase)
	if err != nil {
		return snapshot, err
	}
	for _, e := range live {
		if IsInternal(e.Name()) {
			continue
		}
		if err := os.Rename(filepath.Join(cfg.SyncBase, e.Name()), filepath.Join(old, e.Name())); err != nil {
			return snapshot, fmt.Errorf("moving current data aside: %w", err)
		}
	}

	staged, err := os.ReadDir(stage)
	if err != nil {
		return snapshot, err
	}
	for _, e := range staged {
		if err := os.Rename(filepath.Join(stage, e.Name()), filepath.Join(cfg.SyncBase, e.Name())); err != nil {
			return snapshot, fmt.Errorf("moving restored data into place: %w", err)
		}
	}

	return snapshot, os.RemoveAll(old)
}

func extract(src, dest string) error {
	f, err := os.Open(src)
	if err != nil {
		return err
	}
	defer f.Close()

	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer gz.Close()

	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}

		// Verify already refused anything unsafe, but the join is re-checked
		// here so this function is not silently dependent on being called in
		// the right order.
		//
		// The destination itself is allowed: `tar -czf … -C dir .` writes a
		// "./" entry for the root, and treating that as an escape would reject
		// every archive made that way, including by hand.
		root := filepath.Clean(dest)
		target := filepath.Join(dest, filepath.FromSlash(h.Name))
		if target != root && !strings.HasPrefix(target, root+string(os.PathSeparator)) {
			return fmt.Errorf("refusing to write outside the destination: %s", h.Name)
		}

		switch h.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, os.FileMode(h.Mode)|0o700); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			out, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, os.FileMode(h.Mode))
			if err != nil {
				return err
			}
			if _, err := io.Copy(out, tr); err != nil {
				out.Close()
				return err
			}
			if err := out.Close(); err != nil {
				return err
			}
		}
	}
	return nil
}
