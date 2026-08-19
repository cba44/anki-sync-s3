package auditlog

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAppendCreatesAndTimestamps(t *testing.T) {
	path := filepath.Join(t.TempDir(), "backup.log")
	if err := Append(path, "manual backup created: x.tar.gz"); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), "manual backup created: x.tar.gz") {
		t.Errorf("line missing: %q", body)
	}
	if !strings.HasPrefix(string(body), "[20") {
		t.Errorf("line is not timestamped: %q", body)
	}
}

// The point of the package: the file must not grow without bound.
func TestOversizedLogIsTrimmed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "backup.log")

	big := strings.Repeat("an old line that is long enough to matter\n", (MaxBytes/42)+1000)
	if err := os.WriteFile(path, []byte(big), 0o644); err != nil {
		t.Fatal(err)
	}
	before, _ := os.Stat(path)
	if before.Size() <= MaxBytes {
		t.Fatalf("the fixture is not oversized: %d bytes", before.Size())
	}

	if err := Append(path, "the newest line"); err != nil {
		t.Fatal(err)
	}

	after, _ := os.Stat(path)
	if after.Size() >= before.Size() {
		t.Errorf("log did not shrink: %d -> %d", before.Size(), after.Size())
	}
	if after.Size() > MaxBytes {
		t.Errorf("log is still over the cap at %d bytes", after.Size())
	}

	body, _ := os.ReadFile(path)
	if !strings.HasSuffix(string(body), "the newest line\n") {
		t.Error("the line that triggered the trim was lost")
	}
	// Whatever survives must be readable lines, not a fragment of one.
	if strings.HasPrefix(string(body), "n old line") || strings.HasPrefix(string(body), " old line") {
		t.Error("trimming cut a line in half")
	}
}

// Trimming must be rare, not on every write once the cap is reached.
func TestTrimHappensOnceNotEveryWrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "backup.log")
	if err := os.WriteFile(path, []byte(strings.Repeat("x line\n", (MaxBytes/7)+100)), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Append(path, "first"); err != nil {
		t.Fatal(err)
	}
	afterFirst, _ := os.Stat(path)

	for i := 0; i < 20; i++ {
		if err := Append(path, fmt.Sprintf("line %d", i)); err != nil {
			t.Fatal(err)
		}
	}
	afterMore, _ := os.Stat(path)
	if afterMore.Size() < afterFirst.Size() {
		t.Error("the log shrank again on ordinary writes; trimming should not run until the cap is passed once more")
	}
}
