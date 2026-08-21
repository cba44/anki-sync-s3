package backup

import (
	"crypto/md5"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeBucket is a small object store rather than a queue of canned replies:
// retention mirrors a list of archives, so what matters is which keys are left
// at the end, and a store can answer that directly.
type fakeBucket struct {
	*httptest.Server
	objects map[string]bool
	refuse  map[string]bool // keys whose DELETE is answered 403, as missing permission would
}

func newFakeBucket(t *testing.T, keys ...string) *fakeBucket {
	t.Helper()
	b := &fakeBucket{objects: map[string]bool{}, refuse: map[string]bool{}}
	for _, k := range keys {
		b.objects[k] = true
	}
	b.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := strings.TrimPrefix(r.URL.Path, "/backups/")
		switch r.Method {
		case http.MethodPut:
			body, _ := io.ReadAll(r.Body)
			sum := md5.Sum(body)
			b.objects[key] = true
			w.Header().Set("ETag", `"`+hex.EncodeToString(sum[:])+`"`)
			w.WriteHeader(http.StatusOK)
		case http.MethodHead:
			if !b.objects[key] {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.WriteHeader(http.StatusOK)
		case http.MethodDelete:
			if b.refuse[key] {
				w.WriteHeader(http.StatusForbidden)
				fmt.Fprint(w, `<?xml version="1.0"?><Error><Code>AccessDenied</Code></Error>`)
				return
			}
			delete(b.objects, key)
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	t.Cleanup(b.Close)
	return b
}

func (b *fakeBucket) has(key string) bool { return b.objects[key] }

// useBucket points the environment NewRunner reads at the fake, which is why
// every caller sets it before building the Runner.
func useBucket(t *testing.T, endpoint string) {
	t.Helper()
	t.Setenv("S3_BUCKET", "backups")
	t.Setenv("S3_PREFIX", "anki")
	t.Setenv("S3_ENDPOINT_URL", endpoint)
	t.Setenv("S3_REGION", "us-east-1")
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIA")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "secret")
}

// newRunner wires a Runner over two temporary directories and captures its log,
// which is where retention reports what it did.
func newRunner(t *testing.T, keepDays int) (*Runner, string, *[]string) {
	t.Helper()
	syncBase, backupDir := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(syncBase, "collection.anki2"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	var logged []string
	r := NewRunner(Config{SyncBase: syncBase, BackupDir: backupDir, KeepDays: keepDays},
		"0 * * * *", time.UTC, func(format string, args ...any) {
			logged = append(logged, fmt.Sprintf(format, args...))
		})
	return r, backupDir, &logged
}

func key(name string) string { return "anki/" + name }

// Retention deletes the local archive and its offsite copy together, and says
// so in one line: two lines a reader has to connect is how an orphaned object
// goes unnoticed.
func TestPrunedArchivesLoseTheirOffsiteCopies(t *testing.T) {
	bucket := newFakeBucket(t)
	useBucket(t, bucket.URL)
	r, dir, logged := newRunner(t, 14)

	// Eight past the window — and the run writes a ninth archive that takes a
	// place in the floor, so what survives is the new one and the six youngest,
	// and the two oldest go.
	var names []string
	for d := 20; d < 28; d++ {
		names = append(names, scheduled(t, dir, d))
		bucket.objects[key(names[len(names)-1])] = true
	}
	kept, doomed := names[:6], names[6:]

	name, err := r.RunOnce(OriginScheduled, "")
	if err != nil {
		t.Fatal(err)
	}

	for _, n := range doomed {
		if bucket.has(key(n)) {
			t.Errorf("%s was pruned locally but its offsite copy remains", n)
		}
		if _, statErr := os.Stat(filepath.Join(dir, n)); statErr == nil {
			t.Errorf("%s should have been pruned locally", n)
		}
	}
	for _, n := range kept {
		if !bucket.has(key(n)) {
			t.Errorf("%s survived the prune but lost its offsite copy", n)
		}
	}
	if !bucket.has(key(name)) {
		t.Errorf("the new archive %s was not uploaded", name)
	}
	if joined := strings.Join(*logged, "\n"); !strings.Contains(joined, "and 2 of their offsite copies") {
		t.Errorf("the prune line does not report the offsite half:\n%s", joined)
	}
}

// The schedule may only ever remove what it created. A manual backup's offsite
// copy has exactly one way to go, and this is not it.
func TestTheScheduleNeverRemovesAManualOffsiteCopy(t *testing.T) {
	bucket := newFakeBucket(t)
	useBucket(t, bucket.URL)
	r, dir, _ := newRunner(t, 14)

	old := manual(t, dir, 400)
	bucket.objects[key(old)] = true
	for d := 20; d < 21+MinKeep; d++ {
		bucket.objects[key(scheduled(t, dir, d))] = true
	}

	if _, err := r.RunOnce(OriginScheduled, ""); err != nil {
		t.Fatal(err)
	}

	if !bucket.has(key(old)) {
		t.Errorf("the schedule removed the offsite copy of a manual backup, %s", old)
	}
	if _, err := os.Stat(filepath.Join(dir, old)); err != nil {
		t.Errorf("the manual archive itself is gone: %v", err)
	}
}

// The local archives are already gone and the new one is already written: an
// outage or a missing permission must not turn that into a failed backup. It
// must name the orphan, though, because nothing will offer to remove it again.
func TestAnOffsiteFailureDoesNotFailTheBackup(t *testing.T) {
	bucket := newFakeBucket(t)
	useBucket(t, bucket.URL)
	r, dir, logged := newRunner(t, 14)

	var names []string
	for d := 20; d < 28; d++ {
		names = append(names, scheduled(t, dir, d))
		bucket.objects[key(names[len(names)-1])] = true
	}
	doomed := names[len(names)-1] // the oldest, and the one the bucket refuses
	bucket.refuse[key(doomed)] = true

	name, err := r.RunOnce(OriginScheduled, "")
	if err != nil {
		t.Fatalf("the backup failed over an offsite deletion: %v", err)
	}
	if name == "" {
		t.Fatal("no archive was created")
	}
	if _, statErr := os.Stat(filepath.Join(dir, doomed)); statErr == nil {
		t.Error("the local archive should still have been pruned")
	}

	joined := strings.Join(*logged, "\n")
	for _, want := range []string{"WARNING", "s3://backups/anki/" + doomed, "AccessDenied", "(1 could not be removed)"} {
		if !strings.Contains(joined, want) {
			t.Errorf("the log is missing %q:\n%s", want, joined)
		}
	}
}

// Local-only is still the default shape of this software: with no bucket
// configured, retention behaves exactly as it did.
func TestPruneWithoutABucketSaysNothingAboutOffsite(t *testing.T) {
	t.Setenv("S3_BUCKET", "")
	r, dir, logged := newRunner(t, 14)
	for d := 20; d < 28; d++ {
		scheduled(t, dir, d)
	}

	if _, err := r.RunOnce(OriginScheduled, ""); err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(*logged, "\n")
	if !strings.Contains(joined, "pruned 2 archive(s)") {
		t.Errorf("retention did not report a prune:\n%s", joined)
	}
	if strings.Contains(joined, "offsite") {
		t.Errorf("the log mentions offsite copies with no bucket configured:\n%s", joined)
	}
}

// The dashboard builds a key per row from OffsiteBase, and s3.Delete builds one
// from the same configuration. If those two ever disagree the confirmation
// names a path the deletion does not touch, so they are pinned together here.
func TestOffsiteKeyMatchesWhatIsActuallyDeleted(t *testing.T) {
	for _, prefix := range []string{"anki", ""} {
		t.Setenv("S3_BUCKET", "backups")
		t.Setenv("S3_PREFIX", prefix)
		t.Setenv("AWS_ACCESS_KEY_ID", "AKIA")
		t.Setenv("AWS_SECRET_ACCESS_KEY", "secret")
		r, _, _ := newRunner(t, 14)

		// FromEnv defaults an empty prefix to "anki", so this reaches the
		// no-prefix branch only by clearing it afterwards.
		r.s3cfg.Prefix = prefix
		want := "s3://backups/" + r.s3cfg.Key("a.tar.gz")
		if got := r.OffsiteKey("a.tar.gz"); got != want {
			t.Errorf("prefix %q: OffsiteKey = %q, want %q", prefix, got, want)
		}
	}
}

// A failed upload is not a failed run, but it is a state the dashboard has to
// be able to show: the archive exists in one place only, and nothing retries.
func TestAFailedUploadStaysOutstanding(t *testing.T) {
	bucket := newFakeBucket(t)
	useBucket(t, bucket.URL)
	// A closed server is an outage: nothing answers, which is what the run has
	// to survive.
	bucket.Close()
	r, _, _ := newRunner(t, 14)

	name, err := r.RunOnce(OriginScheduled, "")
	if err != nil {
		t.Fatalf("the backup failed over an offsite upload: %v", err)
	}

	problems := r.OffsiteProblems()
	if len(problems) != 1 {
		t.Fatalf("got %d outstanding problems, want 1: %+v", len(problems), problems)
	}
	if problems[0].Archive != name || problems[0].Kind != OffsiteUpload {
		t.Errorf("got %+v, want an upload problem for %s", problems[0], name)
	}
	if problems[0].Err == "" {
		t.Error("the problem carries no reason, which is the only part a user can act on")
	}
}

// Nothing anywhere retries an upload, so the one thing that resolves it is the
// archive going away: an upload that never happened stops mattering once there
// is nothing left to upload.
func TestDeletingTheArchiveResolvesItsUploadProblem(t *testing.T) {
	bucket := newFakeBucket(t)
	useBucket(t, bucket.URL)
	r, dir, _ := newRunner(t, 14)

	failed := scheduled(t, dir, 1)
	r.offsite.record(OffsiteUpload, failed, fmt.Errorf("no route to host"))

	r.ForgetOffsite(failed)

	if problems := r.OffsiteProblems(); len(problems) != 0 {
		t.Errorf("deleting %s left %+v outstanding", failed, problems)
	}
}

// An orphan is resolved by the object going, and the dashboard's own delete is
// the one path that can still remove a key after a refusal — so a retry that
// gets through has to take the problem with it.
func TestARemovedOrphanStopsBeingOutstanding(t *testing.T) {
	bucket := newFakeBucket(t)
	useBucket(t, bucket.URL)
	r, _, _ := newRunner(t, 14)

	orphan := "anki-2024-01-01.tar.gz"
	bucket.objects[key(orphan)] = true
	bucket.refuse[key(orphan)] = true

	if _, err := r.DeleteOffsite(orphan); err == nil {
		t.Fatal("the bucket was meant to refuse this")
	}
	if problems := r.OffsiteProblems(); len(problems) != 1 {
		t.Fatalf("a refused delete left %d problems, want 1: %+v", len(problems), problems)
	}

	delete(bucket.refuse, key(orphan)) // the permission is fixed
	if _, err := r.DeleteOffsite(orphan); err != nil {
		t.Fatal(err)
	}
	if problems := r.OffsiteProblems(); len(problems) != 0 {
		t.Errorf("the orphan is gone but %+v is still reported", problems)
	}
}

// An orphan is the failure worth keeping longest: the local archive is gone, so
// it is the only copy, it is being paid for, and no button anywhere offers to
// remove it.
func TestARefusedPruneDeleteStaysOutstanding(t *testing.T) {
	bucket := newFakeBucket(t)
	useBucket(t, bucket.URL)
	r, dir, _ := newRunner(t, 14)

	var names []string
	for d := 20; d < 28; d++ {
		names = append(names, scheduled(t, dir, d))
		bucket.objects[key(names[len(names)-1])] = true
	}
	doomed := names[len(names)-1]
	bucket.refuse[key(doomed)] = true

	if _, err := r.RunOnce(OriginScheduled, ""); err != nil {
		t.Fatal(err)
	}

	var got []OffsiteProblem
	for _, p := range r.OffsiteProblems() {
		if p.Kind == OffsiteDelete {
			got = append(got, p)
		}
	}
	if len(got) != 1 {
		t.Fatalf("got %d delete problems, want 1: %+v", len(got), got)
	}
	if got[0].Archive != doomed {
		t.Errorf("got a delete problem for %s, want %s", got[0].Archive, doomed)
	}
	// The archive it names is one the dashboard no longer lists, which is
	// exactly why it has to be reported somewhere other than that list.
	if _, err := os.Stat(filepath.Join(dir, doomed)); err == nil {
		t.Error("the local archive is still there, so this is not an orphan")
	}
}

// The prune that succeeds says nothing: a bucket in the state it should be in
// is not news, and a dashboard that reports it would train people past it.
func TestASuccessfulRunLeavesNothingOutstanding(t *testing.T) {
	bucket := newFakeBucket(t)
	useBucket(t, bucket.URL)
	r, dir, _ := newRunner(t, 14)
	for d := 20; d < 28; d++ {
		bucket.objects[key(scheduled(t, dir, d))] = true
	}

	if _, err := r.RunOnce(OriginScheduled, ""); err != nil {
		t.Fatal(err)
	}
	if problems := r.OffsiteProblems(); len(problems) != 0 {
		t.Errorf("a clean run reported %+v", problems)
	}
}
