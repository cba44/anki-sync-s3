// Package archive validates backup archives before they are stored or
// unpacked over live sync data.
//
// The shell version scraped the text of `tar -tvzf`, which cost real
// vulnerabilities: busybox tar silently rewrites a dangerous member name and
// mentions it only on stderr, so a check reading stdout saw "etc/passwd" for an
// archive that actually stored "../../etc/passwd". Reading headers as data
// removes that entire class of problem — there is no output format to
// misparse, and no second implementation deciding what a name means.
package archive

import (
	"archive/tar"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"
)

// Limits guard extraction, which happens over SYNC_BASE. A small archive can
// decompress to something enormous, and nothing about the upload size cap
// constrains that.
const (
	MaxUncompressedBytes = 20 << 30 // 20 GiB
	MaxMembers           = 500_000
)

// Verify reads the whole archive and reports the first reason it should not be
// trusted. A nil error means every member is a regular file or directory whose
// path stays inside the destination tree.
func Verify(r io.Reader) error {
	gz, err := gzip.NewReader(r)
	if err != nil {
		if errors.Is(err, gzip.ErrHeader) {
			return errors.New("not a gzip file")
		}
		return fmt.Errorf("not a gzip file: %w", err)
	}
	defer gz.Close()

	tr := tar.NewReader(gz)
	var total int64
	var members int

	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("not a valid tar archive: %w", err)
		}

		members++
		if members > MaxMembers {
			return fmt.Errorf("archive has more than %d members", MaxMembers)
		}

		if err := checkName(h.Name); err != nil {
			return err
		}

		switch h.Typeflag {
		case tar.TypeReg, tar.TypeDir:
			// fine
		case tar.TypeSymlink, tar.TypeLink:
			// Rejected outright rather than inspected. A backup of the sync
			// directory has no legitimate reason to contain links, and "is this
			// target safe" is a question with more wrong answers than right
			// ones once ".." and absolute paths are in play.
			return fmt.Errorf("archive contains a link (%s), which is not allowed", h.Name)
		case tar.TypeChar, tar.TypeBlock, tar.TypeFifo:
			return fmt.Errorf("archive contains a device or fifo (%s)", h.Name)
		default:
			return fmt.Errorf("archive contains an unsupported entry type %q (%s)", h.Typeflag, h.Name)
		}

		total += h.Size
		if total > MaxUncompressedBytes {
			return fmt.Errorf("archive expands to more than %d bytes", MaxUncompressedBytes)
		}
	}

	if members == 0 {
		return errors.New("archive is empty")
	}
	return nil
}

// checkName rejects anything that would land outside the directory the archive
// is unpacked into.
func checkName(name string) error {
	if name == "" {
		return errors.New("archive contains an entry with no name")
	}
	// Windows-style separators would be interpreted as part of a filename on
	// Linux, so normalise before judging.
	n := strings.ReplaceAll(name, `\`, "/")

	if strings.HasPrefix(n, "/") {
		return fmt.Errorf("archive contains an absolute path: %s", name)
	}
	// path.Clean resolves "a/../../b" to "../b", so one check covers every
	// spelling of an escape rather than a list of patterns to keep in sync.
	clean := path.Clean(n)
	if clean == ".." || strings.HasPrefix(clean, "../") {
		return fmt.Errorf("archive contains an unsafe path: %s", name)
	}
	return nil
}
