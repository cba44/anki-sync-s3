package archive

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"strings"
	"testing"
)

// build writes a gzipped tar containing exactly the given headers, including
// ones tar itself refuses to create — an absolute path, a "../" escape — which
// is the whole reason the shell fixtures had to be assembled byte by byte.
func build(t *testing.T, headers ...*tar.Header) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, h := range headers {
		if h.Typeflag == tar.TypeReg && h.Size == 0 {
			h.Size = int64(len("hello"))
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatalf("write header %q: %v", h.Name, err)
		}
		if h.Typeflag == tar.TypeReg {
			if _, err := tw.Write([]byte("hello")); err != nil {
				t.Fatalf("write body: %v", err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func reg(name string) *tar.Header {
	return &tar.Header{Name: name, Mode: 0o644, Typeflag: tar.TypeReg}
}

func TestVerifyAccepts(t *testing.T) {
	data := build(t,
		&tar.Header{Name: "alice/", Mode: 0o755, Typeflag: tar.TypeDir},
		reg("alice/collection.anki2"),
		reg("./alice/media/1_image.png"),
	)
	if err := Verify(bytes.NewReader(data)); err != nil {
		t.Fatalf("valid archive rejected: %v", err)
	}
}

func TestVerifyRejects(t *testing.T) {
	cases := []struct {
		name   string
		data   []byte
		expect string
	}{
		{"absolute path", build(t, reg("/etc/passwd")), "absolute path"},
		{"parent escape", build(t, reg("../../etc/passwd")), "unsafe path"},
		{"nested escape", build(t, reg("alice/../../etc/passwd")), "unsafe path"},
		{"backslash escape", build(t, reg(`..\..\etc\passwd`)), "unsafe path"},
		{"symlink", build(t, &tar.Header{Name: "evil", Typeflag: tar.TypeSymlink, Linkname: "../../etc/passwd"}), "link"},
		{"hardlink", build(t, &tar.Header{Name: "evil", Typeflag: tar.TypeLink, Linkname: "../../etc/passwd"}), "link"},
		{"fifo", build(t, &tar.Header{Name: "pipe", Typeflag: tar.TypeFifo}), "device or fifo"},
		{"chardev", build(t, &tar.Header{Name: "dev", Typeflag: tar.TypeChar}), "device or fifo"},
		{"empty archive", build(t), "empty"},
		{"not gzip", []byte("this is not an archive at all"), "not a gzip file"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := Verify(bytes.NewReader(tc.data))
			if err == nil {
				t.Fatalf("accepted %s", tc.name)
			}
			if !strings.Contains(err.Error(), tc.expect) {
				t.Fatalf("got %q, want it to mention %q", err, tc.expect)
			}
		})
	}
}

func TestVerifyRejectsGzipThatIsNotTar(t *testing.T) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	_, _ = gz.Write([]byte("gzipped, but not a tar archive"))
	_ = gz.Close()

	err := Verify(bytes.NewReader(buf.Bytes()))
	if err == nil {
		t.Fatal("accepted gzip that is not a tar")
	}
	if !strings.Contains(err.Error(), "not a valid tar archive") {
		t.Fatalf("got %q", err)
	}
}

// A member declaring a huge size must be refused before anything extracts it:
// the upload cap limits the compressed bytes, not what they expand to.
func TestVerifyRejectsOversizedExpansion(t *testing.T) {
	h := reg("alice/huge.bin")
	h.Size = MaxUncompressedBytes + 1

	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	_ = tw.WriteHeader(h)
	// The body is never written; Verify reads headers, so the declared size is
	// what matters and the archive stays tiny on disk. That asymmetry is
	// precisely the attack.
	_ = tw.Flush()
	_ = gz.Close()

	err := Verify(bytes.NewReader(buf.Bytes()))
	if err == nil || !strings.Contains(err.Error(), "expands to more than") {
		t.Fatalf("got %v, want an expansion-limit error", err)
	}
}
