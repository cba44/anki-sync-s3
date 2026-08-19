// Package auditlog appends to the log the dashboard displays, and keeps it from
// growing forever.
//
// The file lives inside the container, so nothing outside rotates it. A backup
// every night plus five actions a day is small, but "small times forever" still
// fills a volume, and the failure would arrive as a container that cannot write
// rather than as anything that mentions a log.
package auditlog

import (
	"fmt"
	"os"
	"time"
)

// MaxBytes is where trimming starts. The dashboard only ever renders the last
// 64 KB, so a cap far above that costs nothing in what anyone can see.
const MaxBytes = 4 << 20

// Append writes one timestamped line, trimming the file first if it has grown
// past MaxBytes. Errors are returned rather than logged: the callers already
// decide what to do when the log is unwritable, and one of them writes to the
// container log instead.
func Append(path, msg string) error {
	if err := trim(path); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = fmt.Fprintf(f, "[%s] %s\n", time.Now().Format(time.RFC3339), msg)
	return err
}

// trim drops the older half of an oversized log, keeping whole lines. Halving
// rather than truncating means this happens rarely instead of on every write
// once the cap is reached.
func trim(path string) error {
	st, err := os.Stat(path)
	if err != nil || st.Size() <= MaxBytes {
		return nil // missing is fine: Append creates it
	}

	f, err := os.Open(path)
	if err != nil {
		return err
	}
	keep := make([]byte, MaxBytes/2)
	n, err := f.ReadAt(keep, st.Size()-int64(len(keep)))
	f.Close()
	if err != nil && n == 0 {
		return err
	}
	keep = keep[:n]

	// Start at a line boundary, so the oldest surviving line is whole rather
	// than beginning mid-sentence.
	for i, b := range keep {
		if b == '\n' {
			keep = keep[i+1:]
			break
		}
	}
	return os.WriteFile(path, keep, 0o644)
}
