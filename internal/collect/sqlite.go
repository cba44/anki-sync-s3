package collect

import (
	"database/sql"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"

	_ "modernc.org/sqlite"
)

// Collections are live SQLite databases in WAL mode: the sync server may be
// writing one while a page is being rendered.
//
// Two things were established by measurement before this was written:
//
//   - A read-only open works even while another connection holds an open write
//     transaction; it returns the pre-transaction count, which is correct.
//   - immutable=1 must NEVER be used. It skips the WAL, so a table that lives
//     there reads back as "no such table" and the collection looks empty. It
//     fails silently rather than usefully.
//
// The copy-and-retry fallback below should therefore be rare, but it is kept:
// it costs nothing when unused and covers a genuinely locked file.

// maxCopyBytes caps the fallback. Copying a multi-gigabyte collection to show
// one number on a page is not a trade worth making.
const maxCopyBytes = 512 << 20

type cardCache struct {
	mu      sync.Mutex
	entries map[string]cardEntry
}

type cardEntry struct {
	modTime int64
	size    int64
	count   int
}

func newCardCache() *cardCache {
	return &cardCache{entries: make(map[string]cardEntry)}
}

// count returns the number of cards in a collection, keyed on the file's
// mtime and size: an unchanged collection is never reopened, and a changed one
// is always recounted.
func (c *cardCache) count(path string) (int, error) {
	st, err := os.Stat(path)
	if err != nil {
		return 0, err
	}
	key := path
	mod, size := st.ModTime().UnixNano(), st.Size()

	c.mu.Lock()
	if e, ok := c.entries[key]; ok && e.modTime == mod && e.size == size {
		c.mu.Unlock()
		return e.count, nil
	}
	c.mu.Unlock()

	n, err := countCards(path)
	if err != nil {
		if size >= maxCopyBytes {
			return 0, fmt.Errorf("collection locked and too large to copy: %w", err)
		}
		n, err = countViaCopy(path)
		if err != nil {
			return 0, err
		}
	}

	c.mu.Lock()
	c.entries[key] = cardEntry{modTime: mod, size: size, count: n}
	c.mu.Unlock()
	return n, nil
}

func countCards(path string) (int, error) {
	// mode=ro rather than immutable=1 — see the note above.
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	if err != nil {
		return 0, err
	}
	defer db.Close()

	var n int
	if err := db.QueryRow("SELECT COUNT(*) FROM cards").Scan(&n); err != nil {
		return 0, err
	}
	return n, nil
}

// countViaCopy copies the collection and its sidecars to scratch space and
// counts there. The -wal must come too: without it the copy is missing every
// write that has not been checkpointed yet.
func countViaCopy(path string) (int, error) {
	dir, err := os.MkdirTemp("", "cardcount")
	if err != nil {
		return 0, err
	}
	defer os.RemoveAll(dir)

	dst := filepath.Join(dir, "collection.anki2")
	for _, suffix := range []string{"", "-wal", "-shm"} {
		if err := copyFile(path+suffix, dst+suffix); err != nil && suffix == "" {
			return 0, err
		}
	}
	return countCards(dst)
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer out.Close()

	_, err = io.Copy(out, in)
	return err
}
