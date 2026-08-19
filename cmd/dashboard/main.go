// Command dashboard is the container's init process and everything that is not
// the sync server itself.
//
// It runs as PID 1, prepares the container, supervises anki-sync-server as its
// child, serves the dashboard and its login, and owns the backup schedule,
// retention and the offsite upload.
//
// The same binary ships in both images — Alpine and distroless — so nothing
// here may depend on a shell, a package manager, or any file the distroless
// base does not carry.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	// Timezone data is compiled in rather than taken from the OS, so TZ keeps
	// working on an image that carries no tzdata package.
	_ "time/tzdata"

	"anki-sync/internal/backup"
	"anki-sync/internal/collect"
	"anki-sync/internal/config"
	"anki-sync/internal/envfile"
	"anki-sync/internal/supervise"
	"anki-sync/internal/web"
)

// logToFileAnd returns a logger that writes to the backup log the dashboard
// displays as well as the container log, so scheduled activity is visible in
// both places — as it was when cron redirected the shell scripts there.
func logToFileAnd(path string) func(string, ...any) {
	return func(format string, args ...any) {
		msg := fmt.Sprintf(format, args...)
		log.Print(msg)
		f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		if err != nil {
			return
		}
		defer f.Close()
		fmt.Fprintf(f, "[%s] %s\n", time.Now().Format(time.RFC3339), msg)
	}
}

func main() {
	healthcheck := flag.Bool("healthcheck", false, "probe a running instance and exit non-zero if unhealthy")
	runBackup := flag.Bool("backup", false, "run one backup, prune and offsite upload, then exit")
	flag.Parse()

	// Before anything reads the environment: any FOO_FILE becomes FOO, so a
	// secret can come from a mounted file rather than from docker inspect.
	if err := envfile.Expand(); err != nil {
		log.Fatalf("config: %v", err)
	}

	cfg, err := config.FromEnv()
	if err != nil {
		log.Fatalf("config: %v", err)
	}

	runner := backup.NewRunner(backup.Config{
		SyncBase:  cfg.SyncBase,
		BackupDir: cfg.BackupDir,
		KeepDays:  cfg.BackupKeepDays,
	}, cfg.BackupCron, cfg.Location, logToFileAnd(cfg.BackupLog))

	if *runBackup {
		// Exec'd directly, so `docker exec <container> /usr/local/bin/dashboard
		// -backup` works on an image with no shell.
		// No actor: run from a terminal, there is no session and no person to
		// name — the log line stays as it was.
		if _, err := runner.RunOnce("manual", ""); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}

	if *healthcheck {
		// Exec'd by the container healthcheck, which has no shell to script
		// with. /healthz needs no credential precisely so this stays trivial.
		if err := probe(cfg.DashboardPort); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}

	if !cfg.AuthEnabled() {
		log.Printf("WARNING: DASHBOARD_PASSWORD is unset — the dashboard is readable by anyone who can reach port %d, and the actions are disabled", cfg.DashboardPort)
	} else if cfg.SecretIsEphemeral {
		log.Printf("DASHBOARD_SECRET is unset: sessions are signed with a random key, so a restart signs everyone out")
	}
	if cfg.OIDCEnable {
		log.Printf("OIDC enabled: sign-in goes to %s, callback %s (discovery happens at the first login, not now)",
			cfg.OIDCIssuer, cfg.OIDCRedirectURL)
		if cfg.Password != "" {
			// Silently ignoring it would leave someone believing a password
			// still gets them in when the provider is down. It does not.
			log.Printf("WARNING: DASHBOARD_PASSWORD is set but ignored — enabling OIDC disables password sign-in entirely. To get back in without the provider, set OIDC_ENABLE=false and recreate the container")
		}
	}

	// From here on this process is PID 1: it prepares the container, owns the
	// sync server as a child, and is the thing Docker signals.
	if err := supervise.Prepare(cfg.SyncBase, cfg.BackupDir, cfg.BackupLog, os.Getenv("TZ"), log.Printf); err != nil {
		log.Fatalf("%v", err)
	}

	log.Printf("starting Anki sync server on %s:%d (base=%s)", cfg.SyncHost, cfg.SyncPort, cfg.SyncBase)
	child, err := supervise.Start("anki-sync-server")
	if err != nil {
		log.Fatalf("starting the sync server: %v", err)
	}

	// A malformed BACKUP_CRON costs the schedule, not the service: refusing to
	// serve the sync server over a bad string in .env would be the worse
	// failure.
	if err := runner.Start(); err != nil {
		log.Printf("WARNING: BACKUP_CRON=%q is not a valid schedule, so no backups will run automatically: %v", cfg.BackupCron, err)
	} else {
		log.Printf("backups scheduled: %s (%s), next run %s, keeping %d days (at least %d archives)",
			cfg.BackupCron, cfg.Location, runner.NextRun().Format(time.RFC3339), cfg.BackupKeepDays, backup.MinKeep)
	}
	// Not deferred: this function ends in os.Exit, which skips defers. Shutdown
	// is explicit at the bottom.

	srv, werr := web.New(cfg, collect.New(cfg), runner)
	if werr != nil {
		log.Fatalf("web: %v", werr)
	}

	httpSrv := &http.Server{
		Addr:              ":" + strconv.Itoa(cfg.DashboardPort),
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	// Reported rather than fatal: as PID 1 we owe the sync server a SIGTERM
	// before the container dies, and log.Fatalf here would exit around it.
	listenErr := make(chan error, 1)
	go func() {
		log.Printf("dashboard listening on :%d", cfg.DashboardPort)
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			listenErr <- err
		}
	}()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGTERM, syscall.SIGINT)

	// Three ways this ends, and they do not mean the same thing to Docker.
	code := 0
	select {
	case <-stop:
		// Asked to stop: a clean exit, so a restart policy leaves us down.
	case <-child.Done():
		// The sync server died on its own. That is a failure, and saying so is
		// what lets `restart: unless-stopped` bring it back and a crash loop
		// stay visible instead of looking like a tidy shutdown.
		log.Printf("sync server exited: %v", child.Err())
		code = 1
	case err := <-listenErr:
		// A port already in use, typically. Syncing would carry on working, but
		// silently without a dashboard, which is not what was asked for.
		log.Printf("dashboard failed to listen: %v", err)
		code = 1
	}

	child.Stop(10 * time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = httpSrv.Shutdown(ctx)
	runner.Stop()
	os.Exit(code)
}

func probe(port int) error {
	c := &http.Client{Timeout: 5 * time.Second}
	resp, err := c.Get("http://" + net.JoinHostPort("127.0.0.1", strconv.Itoa(port)) + "/healthz")
	if err != nil {
		return fmt.Errorf("dashboard unreachable: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("dashboard returned %s", resp.Status)
	}
	return nil
}
