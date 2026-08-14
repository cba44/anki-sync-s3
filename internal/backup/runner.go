package backup

import (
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
}

func NewRunner(cfg Config, spec string, loc *time.Location, logf func(string, ...any)) *Runner {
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
		if _, err := r.RunOnce("scheduled"); err != nil {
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
// local backup.
func (r *Runner) RunOnce(reason string) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	name, err := Create(r.cfg, reason)
	if err != nil {
		return "", err
	}
	r.logf("%s backup created: %s", reason, name)

	if removed, err := Prune(r.cfg); err != nil {
		r.logf("prune failed: %v", err)
	} else if len(removed) > 0 {
		r.logf("pruned %d archive(s) older than %d days: %v", len(removed), r.cfg.KeepDays, removed)
	}

	if r.s3cfg.Enabled() {
		key, err := s3.Upload(r.client, r.s3cfg, r.cfg.BackupDir+"/"+name, name)
		if err != nil {
			r.logf("WARNING: offsite upload failed; %s is local only: %v", name, err)
		} else {
			r.logf("uploaded to s3://%s/%s", r.s3cfg.Bucket, key)
		}
	}
	return name, nil
}
