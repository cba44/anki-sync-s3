package web

import (
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"anki-sync/internal/config"
)

// fakeBucket stands in for the provider: it records the requests the dashboard
// makes and answers each from a queue, so a test can say "the object is not
// there" or "the credentials may not delete" without a network.
type fakeBucket struct {
	*httptest.Server
	seen []string // "METHOD /path", in order
}

func newFakeBucket(t *testing.T, replies ...int) *fakeBucket {
	t.Helper()
	b := &fakeBucket{}
	i := 0
	b.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b.seen = append(b.seen, r.Method+" "+r.URL.Path)
		code := http.StatusOK
		if i < len(replies) {
			code = replies[i]
		}
		i++
		w.WriteHeader(code)
		if code >= 400 && r.Method != http.MethodHead {
			fmt.Fprint(w, `<?xml version="1.0"?><Error><Code>AccessDenied</Code></Error>`)
		}
	}))
	t.Cleanup(b.Close)
	return b
}

// useBucket points the environment the Runner reads at the fake. It has to
// happen before the server is built, which is where FromEnv runs.
func useBucket(t *testing.T, endpoint string) {
	t.Helper()
	t.Setenv("S3_BUCKET", "backups")
	t.Setenv("S3_PREFIX", "anki")
	t.Setenv("S3_ENDPOINT_URL", endpoint)
	t.Setenv("S3_REGION", "us-east-1")
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIA")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "secret")
}

// postDelete performs the delete exactly as the form does, with a real session
// and a real CSRF token.
func postDelete(t *testing.T, s *Server, name string, offsite bool) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	s.issueSession(rec, true, "")
	cookie := rec.Result().Cookies()[0]

	form := url.Values{"csrf": {s.csrfTokenFor(cookie.Value)}, "name": {name}}
	if offsite {
		form.Set("offsite", "on")
	}
	req := httptest.NewRequest(http.MethodPost, "/actions/delete", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(cookie)

	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("delete returned %d, want 303: %s", rec.Code, rec.Body)
	}
	return rec
}

// flashOf reads the message the user is about to see out of the signed cookie
// the redirect carries.
func flashOf(t *testing.T, rec *httptest.ResponseRecorder) flash {
	t.Helper()
	for _, c := range rec.Result().Cookies() {
		if c.Name != flashCookie || c.Value == "" {
			continue
		}
		payload, _, _ := strings.Cut(c.Value, ".")
		raw, err := base64.RawURLEncoding.DecodeString(payload)
		if err != nil {
			t.Fatal(err)
		}
		kind, text, _ := strings.Cut(string(raw), "\x00")
		return flash{Kind: kind, Text: text}
	}
	t.Fatal("no message was set")
	return flash{}
}

func writeArchiveFile(t *testing.T, dir, name string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func mustBeGone(t *testing.T, dir, name string) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(dir, name)); err == nil {
		t.Errorf("%s is still on disk", name)
	}
}

const archiveName = "anki-backup-manual-20260821-093308.tar.gz"

// The default: the local file goes and the bucket is not contacted at all, even
// though one is configured. Deleting the offsite copy is a second decision.
func TestDeleteLeavesTheOffsiteCopyUnlessAsked(t *testing.T) {
	bucket := newFakeBucket(t)
	useBucket(t, bucket.URL)
	cfg := &config.Config{Password: "hunter2"}
	s := newTestServer(t, cfg)
	writeArchiveFile(t, cfg.BackupDir, archiveName)

	rec := postDelete(t, s, archiveName, false)

	mustBeGone(t, cfg.BackupDir, archiveName)
	if got := flashOf(t, rec); got.Kind != "ok" || strings.Contains(got.Text, "offsite") {
		t.Errorf("message = %+v, want a plain local deletion", got)
	}
	if len(bucket.seen) != 0 {
		t.Errorf("the bucket was contacted: %v", bucket.seen)
	}
}

func TestDeleteRemovesTheOffsiteCopyWhenAsked(t *testing.T) {
	bucket := newFakeBucket(t, http.StatusOK, http.StatusNoContent)
	useBucket(t, bucket.URL)
	cfg := &config.Config{Password: "hunter2"}
	s := newTestServer(t, cfg)
	writeArchiveFile(t, cfg.BackupDir, archiveName)

	rec := postDelete(t, s, archiveName, true)

	mustBeGone(t, cfg.BackupDir, archiveName)
	if got := flashOf(t, rec); got.Kind != "ok" || !strings.Contains(got.Text, "and its offsite copy") {
		t.Errorf("message = %+v, want both copies reported gone", got)
	}
	want := []string{
		"HEAD /backups/anki/" + archiveName,
		"DELETE /backups/anki/" + archiveName,
	}
	if fmt.Sprint(bucket.seen) != fmt.Sprint(want) {
		t.Errorf("requests = %v, want %v", bucket.seen, want)
	}
	if log := auditLog(t, cfg); !strings.Contains(log, "offsite delete s3://backups/anki/"+archiveName) {
		t.Errorf("the audit log does not record the offsite deletion:\n%s", log)
	}
}

// A local-only archive, or a wrong prefix: say so rather than claim a deletion
// that did not happen.
func TestDeleteSaysWhenThereWasNoOffsiteCopy(t *testing.T) {
	bucket := newFakeBucket(t, http.StatusNotFound)
	useBucket(t, bucket.URL)
	cfg := &config.Config{Password: "hunter2"}
	s := newTestServer(t, cfg)
	writeArchiveFile(t, cfg.BackupDir, archiveName)

	rec := postDelete(t, s, archiveName, true)

	mustBeGone(t, cfg.BackupDir, archiveName)
	if got := flashOf(t, rec); got.Kind != "ok" || !strings.Contains(got.Text, "no offsite copy") {
		t.Errorf("message = %+v, want it to say the bucket held nothing", got)
	}
}

// The state worth being loud about: the local copy is gone and the offsite one
// is not, so the bucket now holds the only copy and nothing will offer to
// remove it again.
func TestDeleteReportsAnOffsiteCopyItCouldNotRemove(t *testing.T) {
	bucket := newFakeBucket(t, http.StatusOK, http.StatusForbidden)
	useBucket(t, bucket.URL)
	cfg := &config.Config{Password: "hunter2"}
	s := newTestServer(t, cfg)
	writeArchiveFile(t, cfg.BackupDir, archiveName)

	rec := postDelete(t, s, archiveName, true)

	mustBeGone(t, cfg.BackupDir, archiveName)
	got := flashOf(t, rec)
	if got.Kind != "error" {
		t.Errorf("kind = %q, want error", got.Kind)
	}
	for _, want := range []string{"Deleted " + archiveName + " locally", "s3://backups/anki/" + archiveName, "AccessDenied"} {
		if !strings.Contains(got.Text, want) {
			t.Errorf("message %q is missing %q", got.Text, want)
		}
	}
	if log := auditLog(t, cfg); !strings.Contains(log, "offsite delete FAILED") {
		t.Errorf("the audit log does not record the failure:\n%s", log)
	}

	// The message is read once and gone, and the archive it named is no longer
	// in the list, so the overview is the only place left that can say a
	// paid-for object is sitting in the bucket with nothing pointing at it.
	body := getIndex(t, s)
	if !strings.Contains(body, "is still in the") || !strings.Contains(body, "s3://backups/anki/"+archiveName) {
		t.Errorf("the orphan is not reported on the overview:\n%s", body)
	}
}

// The form field is a request, not a permission: with no bucket configured it
// asks for something that does not exist, and the local delete still works.
func TestDeleteIgnoresTheOffsiteFieldWithoutABucket(t *testing.T) {
	t.Setenv("S3_BUCKET", "")
	cfg := &config.Config{Password: "hunter2"}
	s := newTestServer(t, cfg)
	writeArchiveFile(t, cfg.BackupDir, archiveName)

	rec := postDelete(t, s, archiveName, true)

	mustBeGone(t, cfg.BackupDir, archiveName)
	if got := flashOf(t, rec); got.Kind != "ok" || strings.Contains(got.Text, "offsite") {
		t.Errorf("message = %+v, want a plain local deletion", got)
	}
}

// Nothing to delete locally means nothing happens anywhere: an archive that is
// not in the list is not an instruction to reach into the bucket.
func TestDeleteOfAMissingArchiveNeverReachesTheBucket(t *testing.T) {
	bucket := newFakeBucket(t)
	useBucket(t, bucket.URL)
	cfg := &config.Config{Password: "hunter2"}
	s := newTestServer(t, cfg)

	rec := postDelete(t, s, archiveName, true)

	if got := flashOf(t, rec); got.Kind != "error" || !strings.Contains(got.Text, "No such backup") {
		t.Errorf("message = %+v, want No such backup", got)
	}
	if len(bucket.seen) != 0 {
		t.Errorf("the bucket was contacted: %v", bucket.seen)
	}
}

func auditLog(t *testing.T, cfg *config.Config) string {
	t.Helper()
	b, err := os.ReadFile(cfg.BackupLog)
	if err != nil {
		t.Fatalf("no audit log: %v", err)
	}
	return string(b)
}

// getIndex renders the dashboard as a logged-in browser would see it.
func getIndex(t *testing.T, s *Server) string {
	t.Helper()
	rec := httptest.NewRecorder()
	s.issueSession(rec, true, "")
	cookie := rec.Result().Cookies()[0]

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.AddCookie(cookie)
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("index returned %d, want 200", rec.Code)
	}
	return rec.Body.String()
}

// The choice is offered only where it means something, and the key it names is
// the one the deletion will use — a confirmation that showed a different path
// from the one acted on would be worse than showing none.
func TestTheOffsiteChoiceIsOfferedOnlyWithABucket(t *testing.T) {
	t.Run("with one", func(t *testing.T) {
		bucket := newFakeBucket(t)
		useBucket(t, bucket.URL)
		cfg := &config.Config{Password: "hunter2"}
		s := newTestServer(t, cfg)
		writeArchiveFile(t, cfg.BackupDir, archiveName)

		page := getIndex(t, s)
		want := "s3://backups/anki/" + archiveName
		if !strings.Contains(page, `data-confirm-offsite="`+want+`"`) {
			t.Errorf("the delete button does not name %s", want)
		}
		if !strings.Contains(page, `name="offsite"`) {
			t.Error("the delete form has no field for the choice to travel in")
		}
	})

	t.Run("without one", func(t *testing.T) {
		t.Setenv("S3_BUCKET", "")
		cfg := &config.Config{Password: "hunter2"}
		s := newTestServer(t, cfg)
		writeArchiveFile(t, cfg.BackupDir, archiveName)

		page := getIndex(t, s)
		if strings.Contains(page, "data-confirm-offsite") || strings.Contains(page, `name="offsite"`) {
			t.Error("the offsite choice is offered with no bucket configured")
		}
	})
}

// An upload that never happened costs nothing at the time: the run succeeds, the
// archive is on disk, and the only trace is a line in a log. It is the overview
// that has to say the machine now holds the only copy.
func TestTheOverviewReportsAnArchiveThatNeverGotOffsite(t *testing.T) {
	bucket := newFakeBucket(t)
	useBucket(t, bucket.URL)
	bucket.Close() // an outage: the upload cannot reach anything
	cfg := &config.Config{Password: "hunter2"}
	s := newTestServer(t, cfg)

	name, err := s.runner.RunOnce("manual", "")
	if err != nil {
		t.Fatalf("the backup failed over the upload: %v", err)
	}

	body := getIndex(t, s)
	if !strings.Contains(body, name) {
		t.Errorf("the overview does not name %s:\n%s", name, body)
	}
	if !strings.Contains(body, "only copy") {
		t.Error("the overview does not say the archive is local-only")
	}
}

// Nothing retries the upload, so the warning would otherwise sit there for the
// life of the process. Deleting the archive is what settles it: there is no
// longer anything to copy.
func TestDeletingTheArchiveClearsItsOffsiteWarning(t *testing.T) {
	bucket := newFakeBucket(t)
	useBucket(t, bucket.URL)
	bucket.Close()
	cfg := &config.Config{Password: "hunter2"}
	s := newTestServer(t, cfg)

	name, err := s.runner.RunOnce("manual", "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(getIndex(t, s), "only copy") {
		t.Fatal("no warning to clear")
	}

	postDelete(t, s, name, false)

	if body := getIndex(t, s); strings.Contains(body, "only copy") {
		t.Errorf("the warning outlived the archive it was about:\n%s", body)
	}
}

// The same, with the offsite box ticked while the provider is still down — the
// shape of a real outage, where the upload failed a moment ago and the delete
// cannot reach anything either. The bucket was never given a copy, so a delete
// that fails strands nothing, and turning the warning into a permanent one
// about an object that does not exist is the worst of the outcomes: the local
// archive is gone, so nothing would ever clear it.
func TestDeletingAnArchiveTheBucketNeverGotClearsItsWarning(t *testing.T) {
	bucket := newFakeBucket(t)
	useBucket(t, bucket.URL)
	bucket.Close()
	cfg := &config.Config{Password: "hunter2"}
	s := newTestServer(t, cfg)

	name, err := s.runner.RunOnce("manual", "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(getIndex(t, s), "only copy") {
		t.Fatal("no warning to clear")
	}

	rec := postDelete(t, s, name, true)

	mustBeGone(t, cfg.BackupDir, name)
	if got := flashOf(t, rec); got.Kind != "ok" || !strings.Contains(got.Text, "never made") {
		t.Errorf("message = %+v, want it to say there was no offsite copy to remove", got)
	}
	body := getIndex(t, s)
	if strings.Contains(body, "not in the state it should be") {
		t.Errorf("a failed delete of an archive that was never uploaded left a warning:\n%s", body)
	}
}

// The bucket being in the state it should be is not news. A dashboard that
// reported it every time would teach people to read past the one time it isn't.
func TestAWorkingBucketAddsNothingToTheOverview(t *testing.T) {
	bucket := newFakeBucket(t, http.StatusOK)
	useBucket(t, bucket.URL)
	cfg := &config.Config{Password: "hunter2"}
	s := newTestServer(t, cfg)

	if _, err := s.runner.RunOnce("manual", ""); err != nil {
		t.Fatal(err)
	}
	if body := getIndex(t, s); strings.Contains(body, "not in the state it should be") {
		t.Errorf("a clean run raised a warning:\n%s", body)
	}
}

// postOffsite acts on one line of the warning panel the way its two buttons do.
func postOffsite(t *testing.T, s *Server, name, op string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	s.issueSession(rec, true, "")
	cookie := rec.Result().Cookies()[0]

	form := url.Values{"csrf": {s.csrfTokenFor(cookie.Value)}, "name": {name}, "op": {op}}
	req := httptest.NewRequest(http.MethodPost, "/actions/offsite", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(cookie)

	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("offsite action returned %d, want 303: %s", rec.Code, rec.Body)
	}
	return rec
}

// runWithFailedUpload leaves the dashboard in the state a real outage does: an
// archive on disk, no copy in the bucket, and a line saying so.
func runWithFailedUpload(t *testing.T, s *Server) string {
	t.Helper()
	name, err := s.runner.RunOnce("manual", "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(getIndex(t, s), "only copy") {
		t.Fatal("the upload did not fail, so there is no warning to act on")
	}
	return name
}

// Some of these lines cannot be settled from the dashboard at all — an object
// removed by hand, a bucket that has since been retired. Dismiss is for those:
// it is about the warning and nothing else, and the archive it names stays
// exactly where it is.
func TestDismissingAnOffsiteWarningDeletesNothing(t *testing.T) {
	bucket := newFakeBucket(t)
	useBucket(t, bucket.URL)
	bucket.Close()
	cfg := &config.Config{Password: "hunter2"}
	s := newTestServer(t, cfg)
	name := runWithFailedUpload(t, s)

	rec := postOffsite(t, s, name, "dismiss")

	if got := flashOf(t, rec); got.Kind != "ok" || !strings.Contains(got.Text, "Nothing was deleted") {
		t.Errorf("message = %+v, want it to say the archive was left alone", got)
	}
	if _, err := os.Stat(filepath.Join(cfg.BackupDir, name)); err != nil {
		t.Errorf("dismissing the warning took the archive with it: %v", err)
	}
	if body := getIndex(t, s); strings.Contains(body, "not in the state it should be") {
		t.Errorf("the warning survived being dismissed:\n%s", body)
	}
	if log := auditLog(t, cfg); !strings.Contains(log, "offsite warning dismissed for "+name) {
		t.Errorf("the audit log does not record the dismissal:\n%s", log)
	}
}

// The other button on an upload line: the archive is local-only, so deleting it
// is the whole of the problem going away. The bucket holds nothing of it and is
// not asked about it.
func TestDeletingTheArchiveFromItsOffsiteWarning(t *testing.T) {
	bucket := newFakeBucket(t)
	useBucket(t, bucket.URL)
	bucket.Close()
	cfg := &config.Config{Password: "hunter2"}
	s := newTestServer(t, cfg)
	name := runWithFailedUpload(t, s)

	rec := postOffsite(t, s, name, "remove")

	mustBeGone(t, cfg.BackupDir, name)
	if got := flashOf(t, rec); got.Kind != "ok" || !strings.Contains(got.Text, "never copied offsite") {
		t.Errorf("message = %+v, want the local deletion reported", got)
	}
	if body := getIndex(t, s); strings.Contains(body, "not in the state it should be") {
		t.Errorf("the warning outlived the archive it was about:\n%s", body)
	}
}

// An orphan is the case nothing else can reach: the local archive is gone, so
// no later run revisits the key and the backup list has no row to act from.
// The warning line is the retry, and a bucket that has come back settles it.
func TestRetryingTheOffsiteDeleteFromItsWarning(t *testing.T) {
	// The first pair is the delete that failed; the second is the retry.
	bucket := newFakeBucket(t, http.StatusOK, http.StatusForbidden, http.StatusOK, http.StatusNoContent)
	useBucket(t, bucket.URL)
	cfg := &config.Config{Password: "hunter2"}
	s := newTestServer(t, cfg)
	writeArchiveFile(t, cfg.BackupDir, archiveName)
	postDelete(t, s, archiveName, true)
	if !strings.Contains(getIndex(t, s), "is still in the") {
		t.Fatal("no orphan to retry")
	}

	rec := postOffsite(t, s, archiveName, "remove")

	if got := flashOf(t, rec); got.Kind != "ok" || !strings.Contains(got.Text, "Removed s3://backups/anki/"+archiveName) {
		t.Errorf("message = %+v, want the object reported gone", got)
	}
	if body := getIndex(t, s); strings.Contains(body, "not in the state it should be") {
		t.Errorf("the warning survived the object it was about:\n%s", body)
	}
}

// A retry that fails again says so and keeps the line: the object is still
// there, and this is still the only thing that will offer to remove it.
func TestAFailedRetryKeepsTheOffsiteWarning(t *testing.T) {
	bucket := newFakeBucket(t, http.StatusOK, http.StatusForbidden, http.StatusOK, http.StatusForbidden)
	useBucket(t, bucket.URL)
	cfg := &config.Config{Password: "hunter2"}
	s := newTestServer(t, cfg)
	writeArchiveFile(t, cfg.BackupDir, archiveName)
	postDelete(t, s, archiveName, true)

	rec := postOffsite(t, s, archiveName, "remove")

	if got := flashOf(t, rec); got.Kind != "error" || !strings.Contains(got.Text, "is still there") {
		t.Errorf("message = %+v, want the failure reported", got)
	}
	if body := getIndex(t, s); !strings.Contains(body, "s3://backups/anki/"+archiveName) {
		t.Errorf("the orphan stopped being reported after a failed retry:\n%s", body)
	}
}

// The panel is a snapshot, and these lines are cleared by other things: a
// backup deleted in another tab, a retry that has already worked. A form
// describing a state that has passed must not delete an archive on the strength
// of a kind that no longer applies.
func TestAnOffsiteActionOnAClearedWarningDoesNothing(t *testing.T) {
	bucket := newFakeBucket(t)
	useBucket(t, bucket.URL)
	bucket.Close()
	cfg := &config.Config{Password: "hunter2"}
	s := newTestServer(t, cfg)
	name := runWithFailedUpload(t, s)
	postOffsite(t, s, name, "dismiss")

	rec := postOffsite(t, s, name, "remove")

	if got := flashOf(t, rec); got.Kind != "error" || !strings.Contains(got.Text, "Nothing is outstanding") {
		t.Errorf("message = %+v, want it to refuse a line that has been settled", got)
	}
	if _, err := os.Stat(filepath.Join(cfg.BackupDir, name)); err != nil {
		t.Errorf("a stale warning deleted the archive: %v", err)
	}
}

// The buttons are what make the panel more than a notice, but they act on
// backups, so they are held to the same gate as every other action: with no
// password set the panel still explains, and offers nothing to press.
func TestTheWarningOffersItsActionsOnlyWhenActionsAreEnabled(t *testing.T) {
	for _, tc := range []struct {
		name    string
		cfg     *config.Config
		offered bool
	}{
		{"with a password", &config.Config{Password: "hunter2"}, true},
		{"without one", &config.Config{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bucket := newFakeBucket(t)
			useBucket(t, bucket.URL)
			bucket.Close()
			s := newTestServer(t, tc.cfg)
			if _, err := s.runner.RunOnce("manual", ""); err != nil {
				t.Fatal(err)
			}

			body := getIndex(t, s)
			if !strings.Contains(body, "only copy") {
				t.Fatalf("the warning itself is missing:\n%s", body)
			}
			if got := strings.Contains(body, `action="/actions/offsite"`); got != tc.offered {
				t.Errorf("the panel offers its actions = %v, want %v", got, tc.offered)
			}
		})
	}
}
