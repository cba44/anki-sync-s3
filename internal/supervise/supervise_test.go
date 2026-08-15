package supervise

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// The supervision contract, and the shape of the bug it hides.
//
// Done was once a one-shot channel carrying the exit error. Whoever read it
// first — main's select, watching for an unexpected exit — consumed the only
// value, and Stop then blocked forever on a second read. The container stayed
// up with a dead sync server inside it and exit code 0, which is precisely the
// failure the exit code is supposed to make visible.

func TestStopAfterChildAlreadyExited(t *testing.T) {
	c := startSleeper(t, "50ms")

	select {
	case <-c.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("child never exited")
	}

	// The read above consumed the notification. Stop must still return.
	done := make(chan struct{})
	go func() { c.Stop(2 * time.Second); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Stop deadlocked after the child had already exited")
	}
}

// Done must stay readable by everyone, any number of times.
func TestDoneIsReadableRepeatedly(t *testing.T) {
	c := startSleeper(t, "50ms")
	<-c.Done()
	for i := 0; i < 3; i++ {
		select {
		case <-c.Done():
		case <-time.After(time.Second):
			t.Fatalf("Done blocked on read %d", i+1)
		}
	}
}

func TestStopEndsALiveChild(t *testing.T) {
	c := startSleeper(t, "60s")

	start := time.Now()
	c.Stop(2 * time.Second)
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("Stop took %s; a container shutdown would have hung", elapsed)
	}
	select {
	case <-c.Done():
	default:
		t.Error("Stop returned with the child still running")
	}
}

// Find has to work when the binary is not on PATH, which is the whole reason
// the distroless image does not carry a second copy of it.
func TestFindLooksBeyondPath(t *testing.T) {
	if got := Find("definitely-not-a-real-binary-9c1f"); got != "definitely-not-a-real-binary-9c1f" {
		t.Errorf("Find returned %q for something that does not exist; it should hand the name back so exec reports it", got)
	}
	if got := Find("go"); got == "go" {
		t.Error("Find did not resolve a binary that is on PATH")
	}
}

func TestPrepareRefusesWithoutASyncUser(t *testing.T) {
	t.Setenv("SYNC_USER1", "")
	dir := t.TempDir()
	err := Prepare(dir, dir, filepath.Join(dir, "log", "backup.log"), "", func(string, ...any) {})
	if err == nil {
		t.Fatal("Prepare accepted a container with no sync user; the sync server would have failed later and less clearly")
	}
}

func TestPrepareCreatesWhatBothProcessesAssume(t *testing.T) {
	t.Setenv("SYNC_USER1", "alice:pw")
	root := t.TempDir()
	syncBase := filepath.Join(root, "data")
	backupDir := filepath.Join(root, "backups")
	backupLog := filepath.Join(root, "var", "log", "anki-backup.log")

	if err := Prepare(syncBase, backupDir, backupLog, "", func(string, ...any) {}); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{syncBase, backupDir, backupLog} {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("%s missing after Prepare: %v", path, err)
		}
	}
}

// TestHelperProcess is not a test: it is the child these tests supervise. Run
// normally it skips; run by startSleeper with the env var set, it lives for the
// requested time and then exits non-zero, standing in for the sync server.
func TestHelperProcess(t *testing.T) {
	d := os.Getenv("SUPERVISE_HELPER_SLEEP")
	if d == "" {
		t.Skip("not a real test; the supervision tests run this as a child")
	}
	dur, err := time.ParseDuration(d)
	if err != nil {
		os.Exit(2)
	}
	time.Sleep(dur)
	os.Exit(3)
}

// startSleeper runs this test binary again as the child, which is portable in a
// way that `sleep` is not — these tests run on Windows as often as in the image.
func startSleeper(t *testing.T, sleep string) *Child {
	t.Helper()
	t.Setenv("SUPERVISE_HELPER_SLEEP", sleep) // inherited by the child
	c, err := Start(os.Args[0], "-test.run=^TestHelperProcess$")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Stop(2 * time.Second) })
	return c
}
