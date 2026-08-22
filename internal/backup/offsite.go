package backup

import (
	"fmt"
	"sort"
	"sync"
	"time"
)

// The offsite half of a backup run is allowed to fail without failing the run:
// the archive is on disk and retention has already happened, so an outage at
// the provider must not cost a local backup. That decision has a cost of its
// own, though — the only trace is a WARNING in the backup log, and nobody reads
// a log that has never had anything wrong in it.
//
// So each failure is also remembered here, and the dashboard shows what is
// outstanding. The log stays the record of what happened; this is the shorter
// question of what is still true.

// OffsiteProblem is one archive whose bucket copy is not in the state it should
// be: either it never got there, or it is still there after the local archive
// went. Err is the message rather than the error because it is read, not
// handled — by the time anyone sees it the operation is long over.
type OffsiteProblem struct {
	Archive string
	Kind    string // OffsiteUpload or OffsiteDelete
	Err     string
	When    time.Time
}

// The two ways the bucket can be wrong. They read differently to a user: one
// archive is local-only and at risk, the other is a paid-for object nothing
// will offer to remove again.
const (
	OffsiteUpload = "upload"
	OffsiteDelete = "delete"
)

// offsiteState is keyed by archive name, so a second failure for the same
// archive replaces the first rather than stacking. One archive is one problem
// however many times a retry has missed it.
type offsiteState struct {
	mu       sync.Mutex
	problems map[string]OffsiteProblem
}

func (s *offsiteState) record(kind, archive string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.problems == nil {
		s.problems = map[string]OffsiteProblem{}
	}
	s.problems[archive] = OffsiteProblem{
		Archive: archive,
		Kind:    kind,
		Err:     err.Error(),
		When:    time.Now(),
	}
}

func (s *offsiteState) clear(archive string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.problems, archive)
}

// kind reports what is outstanding for an archive, or "" if nothing is. It
// exists so a delete can tell the difference between an archive the bucket
// holds and one it was never given.
func (s *offsiteState) kind(archive string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.problems[archive].Kind
}

func (s *offsiteState) list() []OffsiteProblem {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]OffsiteProblem, 0, len(s.problems))
	for _, p := range s.problems {
		out = append(out, p)
	}
	// Newest first, and by name within a moment: a prune records several in the
	// same instant, and a list that reorders itself between two page loads
	// looks like something is still happening when nothing is.
	sort.Slice(out, func(i, j int) bool {
		if out[i].When.Equal(out[j].When) {
			return out[i].Archive < out[j].Archive
		}
		return out[i].When.After(out[j].When)
	})
	return out
}

// OffsiteProblems is what the dashboard renders, newest first. It is a snapshot
// taken under the state's own lock and never the backup lock: a page render
// must not wait out a half-hour upload to find out there is nothing to say.
func (r *Runner) OffsiteProblems() []OffsiteProblem { return r.offsite.list() }

// ForgetOffsite drops what was outstanding for an archive, and is what the
// dashboard calls when the local file is deleted. An upload that never happened
// stops mattering once there is nothing left to upload.
//
// It does not touch the bucket. Removing the object is DeleteOffsite's job, and
// the dashboard asks about that separately.
func (r *Runner) ForgetOffsite(name string) { r.offsite.clear(name) }

// OffsiteNeverUploaded reports that the bucket was never given this archive:
// its upload failed and nothing retries one. The dashboard asks before it
// deletes, because "the offsite copy is still there" and "there was never an
// offsite copy" are different things to tell a user, and only one of them is
// worth leaving a warning up for.
func (r *Runner) OffsiteNeverUploaded(name string) bool {
	return r.OffsiteKind(name) == OffsiteUpload
}

// OffsiteKind is what is outstanding for an archive — OffsiteUpload,
// OffsiteDelete, or "" for nothing. The dashboard's warning panel acts on it:
// the file to remove is the local archive in one case and the bucket's object
// in the other, and a row that is no longer outstanding must act on neither.
func (r *Runner) OffsiteKind(name string) string { return r.offsite.kind(name) }

// Upload reports which of the two this is, so a template can ask without
// repeating the constant as a string literal in HTML — where a typo would
// silently render the wrong sentence rather than fail.
func (p OffsiteProblem) Upload() bool { return p.Kind == OffsiteUpload }

// Since is how long the problem has been outstanding, rounded to the minute.
// An age rather than a timestamp: the useful question is whether this is from
// the run ten minutes ago or one three weeks back that nobody noticed.
func (p OffsiteProblem) Since() string {
	d := time.Since(p.When).Round(time.Minute)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%d min ago", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%d hr ago", int(d.Hours()))
	}
	return fmt.Sprintf("%d days ago", int(d.Hours()/24))
}
