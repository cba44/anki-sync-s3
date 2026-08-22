package backup

import (
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/robfig/cron/v3"

	"anki-sync/internal/s3"
)

// Runner owns everything that happens to archives: the schedule, the backup
// itself, retention, and the offsite copy. It replaces crond plus three shell
// scripts.
type Runner struct {
	cfg    Config
	spec   string
	loc    *time.Location
	s3cfg  s3.Config
	logf   func(format string, args ...any)
	client *http.Client

	mu      sync.Mutex // one backup at a time: the schedule and the button share this
	cron    *cron.Cron
	entryID cron.EntryID

	// What the bucket still owes, carrying its own lock. See offsite.go.
	offsite offsiteState
}

func NewRunner(cfg Config, spec string, loc *time.Location, logf func(string, ...any)) *Runner {
	cfg.Logf = logf
	return &Runner{
		cfg:    cfg,
		spec:   spec,
		loc:    loc,
		s3cfg:  s3.FromEnv(),
		logf:   logf,
		client: &http.Client{Timeout: 30 * time.Minute},
	}
}

// Start schedules the backup. A bad cron expression is reported and leaves the
// dashboard running: losing the schedule is bad, but refusing to serve the sync
// server over a malformed string in .env is worse.
func (r *Runner) Start() error {
	// Seconds are not part of the expression, matching the five-field crontab
	// syntax BACKUP_CRON has always used.
	c := cron.New(cron.WithLocation(r.loc))
	id, err := c.AddFunc(r.spec, func() {
		if _, err := r.RunOnce(OriginScheduled, ""); err != nil {
			r.logf("scheduled backup failed: %v", err)
		}
	})
	if err != nil {
		return err
	}
	r.cron = c
	r.entryID = id
	c.Start()
	return nil
}

func (r *Runner) Stop() {
	if r.cron != nil {
		<-r.cron.Stop().Done()
	}
}

// NextRun reports when the schedule fires next, or the zero time if there is no
// working schedule.
func (r *Runner) NextRun() time.Time {
	if r.cron == nil {
		return time.Time{}
	}
	return r.cron.Entry(r.entryID).Next
}

// RunOnce creates a backup, prunes, and uploads offsite if configured. The
// offsite step never fails the run: the archive is already on disk and
// retention still has to happen, so an outage at the provider must not cost a
// local backup. It is recorded instead, and the dashboard says so for as long
// as it stays true — a warning in a log nobody has reason to open is not the
// same as being told.
//
// origin ("manual", "scheduled") shapes the filename, so it must stay a plain
// word. actor names whoever pressed the button and appears only in the log —
// empty for the schedule and for `dashboard -backup`, neither of which has a
// person behind it. They are separate parameters because the log line is the
// only place a name can go: a session subject is not something to put in a path.
func (r *Runner) RunOnce(origin, actor string) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	name, err := Create(r.cfg, origin)
	if err != nil {
		return "", err
	}
	if actor != "" {
		r.logf("%s backup created: %s by %s", origin, name, actor)
	} else {
		r.logf("%s backup created: %s", origin, name)
	}

	if removed, err := Prune(r.cfg); err != nil {
		r.logf("prune failed: %v", err)
	} else if len(removed) > 0 {
		r.logf("pruned %d archive(s) older than %d days: %v%s",
			len(removed), r.cfg.KeepDays, removed, r.pruneOffsite(removed))
	}

	if r.s3cfg.Enabled() {
		key, err := s3.Upload(r.client, r.s3cfg, r.cfg.BackupDir+"/"+name, name)
		if err != nil {
			r.logf("WARNING: offsite upload failed; %s is local only: %v", name, err)
			r.offsite.record(OffsiteUpload, name, err)
		} else {
			r.logf("uploaded to s3://%s/%s", r.s3cfg.Bucket, key)
			r.offsite.clear(name)
		}
	}
	return name, nil
}

// pruneOffsite removes the bucket's copy of each archive retention has just
// deleted, and returns a phrase for the end of the prune log line — so the two
// halves of one decision are reported as one event rather than two lines a
// reader has to connect.
//
// Only scheduled archives ever reach here, because they are all Prune returns.
// A manual backup's offsite copy is removed by exactly one thing, the
// dashboard's checkbox, and never by the schedule.
//
// Nothing here fails the run. The local archives are already gone and the new
// one is already written; an outage at the provider must not turn a successful
// backup into a failed one. What it leaves behind is an orphaned object, which
// the log names so it can be removed by hand — and which stays outstanding on
// the dashboard until it is, because no later run will revisit a key whose
// local archive is gone.
func (r *Runner) pruneOffsite(names []string) string {
	if !r.s3cfg.Enabled() {
		return ""
	}
	var deleted, failed int
	for _, name := range names {
		existed, err := s3.Delete(r.client, r.s3cfg, name)
		switch {
		case err != nil:
			failed++
			r.logf("WARNING: could not remove the offsite copy of %s; %s remains: %v",
				name, r.OffsiteKey(name), err)
			// The local archive is already gone, so nothing will offer to
			// remove this again and no later run will clear it. It stays
			// outstanding until the key is removed by hand.
			r.offsite.record(OffsiteDelete, name, err)
		case existed:
			deleted++
			r.offsite.clear(name)
		}
		// Absent is neither: an archive that predates the bucket, or one a
		// lifecycle rule already retired, is exactly the state being aimed at.
	}
	switch {
	case failed > 0:
		return fmt.Sprintf(", and %d of their offsite copies (%d could not be removed)", deleted, failed)
	case deleted > 0:
		return fmt.Sprintf(", and %d of their offsite copies", deleted)
	}
	return ", which had no offsite copies"
}

// OffsiteEnabled reports whether a bucket is configured, so the dashboard can
// offer the offsite copy only where there is one to offer.
func (r *Runner) OffsiteEnabled() bool { return r.s3cfg.Enabled() }

// OffsiteBase is the bucket and prefix with no archive named. The dashboard
// builds a key per row from it rather than being handed one each, and building
// it the same way the log does is what keeps the confirmation the user reads
// and the line the log writes the same string.
func (r *Runner) OffsiteBase() string {
	base := "s3://" + r.s3cfg.Bucket
	if r.s3cfg.Prefix != "" {
		base += "/" + r.s3cfg.Prefix
	}
	return base
}

// OffsiteKey names where an archive's copy lives, in the s3://bucket/key form
// the log already uses. The dashboard shows it on the confirmation, because
// deleting from a bucket is worth naming the bucket for.
func (r *Runner) OffsiteKey(name string) string {
	return r.OffsiteBase() + "/" + name
}

// DeleteOffsite removes an archive's offsite copy, reporting whether there was
// one. The Runner owns it because the configuration and the HTTP client live
// here: the alternative is the dashboard reading the environment a second time,
// which is how an upload and a delete come to disagree about the prefix.
//
// It deliberately does not take the backup lock. That lock serialises whole
// backup runs against each other; a delete touches one named object that no
// running backup is writing, and waiting out a half-hour upload to remove an
// unrelated key would hang the request for no gain.
func (r *Runner) DeleteOffsite(name string) (bool, error) {
	// Asked before the call, because the call itself clears it on success.
	neverUploaded := r.OffsiteNeverUploaded(name)

	existed, err := s3.Delete(r.client, r.s3cfg, name)
	switch {
	case err == nil:
		r.offsite.clear(name)
	case neverUploaded:
		// The provider is unreachable — but it was unreachable when this
		// archive's upload failed too, so there is nothing of it in the bucket
		// to be orphaned. Recording a delete problem here would put a warning
		// on the dashboard about an object that does not exist, and one that
		// nothing could ever clear: the local archive is gone, so no later run
		// will revisit the key. What was outstanding goes instead.
		r.offsite.clear(name)
	default:
		// Same orphan the prune can leave, arrived at from the dashboard
		// instead: the caller has already removed the local file, so this is
		// now the only copy and nothing else will mention it.
		r.offsite.record(OffsiteDelete, name, err)
	}
	return existed, err
}
