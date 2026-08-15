// Package supervise holds what entrypoint.sh used to do: prepare the container,
// start the sync server, and tie the two processes' lifetimes together.
//
// It lives in Go rather than in a shell script because the distroless image has
// no shell to run one — and because doing it once, in one language, is what
// keeps the Alpine and distroless images behaving identically. The polling loop
// the script used existed only because busybox ash has no `wait -n`; a channel
// replaces it.
package supervise

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"
)

// Prepare does the setup entrypoint.sh did before starting anything: refuse to
// run without a sync user, create the directories both processes assume, and
// point /etc/localtime at TZ.
func Prepare(syncBase, backupDir, backupLog, tz string, logf func(string, ...any)) error {
	if os.Getenv("SYNC_USER1") == "" {
		return fmt.Errorf("SYNC_USER1 must be set (format user:pass)")
	}
	for _, dir := range []string{syncBase, backupDir, filepath.Dir(backupLog)} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("creating %s: %w", dir, err)
		}
	}
	// Created rather than left to the first backup, so the dashboard's log view
	// has something to open on a fresh container.
	if f, err := os.OpenFile(backupLog, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644); err == nil {
		f.Close()
	}
	setTimezone(tz, logf)
	return nil
}

// setTimezone points /etc/localtime at the zone. The dashboard does not need
// this — it carries tzdata compiled in and resolves TZ itself — but the sync
// server reads the system zone, and without this its timestamps would be UTC
// while the dashboard's were local.
func setTimezone(tz string, logf func(string, ...any)) {
	if tz == "" {
		return
	}
	zone := filepath.Join("/usr/share/zoneinfo", tz)
	if _, err := os.Stat(zone); err != nil {
		logf("WARNING: TZ=%q has no zoneinfo file; the sync server stays on UTC", tz)
		return
	}
	_ = os.Remove("/etc/localtime")
	if err := os.Symlink(zone, "/etc/localtime"); err != nil {
		logf("WARNING: could not set /etc/localtime: %v", err)
	}
}

// Child is the supervised sync server.
//
// done is closed rather than carrying a value, so both the caller waiting for
// an unexpected exit and Stop waiting for a requested one can read it. A
// one-shot channel deadlocked here: whichever read it first consumed the only
// value, and the other blocked forever with the container still running.
type Child struct {
	cmd  *exec.Cmd
	err  error
	done chan struct{}
}

// Find locates the sync server. The two images keep it in different places —
// Alpine copies it to /usr/local/bin, while the distroless base image keeps its
// own at the root, where PATH does not reach — and copying it to a common path
// would put a second 35 MB of identical binary in the image. Looking in both is
// free.
func Find(name string) string {
	if path, err := exec.LookPath(name); err == nil {
		return path
	}
	for _, candidate := range []string{"/usr/local/bin/" + name, "/" + name} {
		if st, err := os.Stat(candidate); err == nil && !st.IsDir() {
			return candidate
		}
	}
	return name // let exec fail with a message naming what was not found
}

// Start launches the sync server with our stdout and stderr, so its output
// lands in `docker logs` exactly as it did when a shell script backgrounded it.
func Start(name string, args ...string) (*Child, error) {
	cmd := exec.Command(Find(name), args...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	c := &Child{cmd: cmd, done: make(chan struct{})}
	go func() {
		c.err = cmd.Wait()
		close(c.done)
	}()
	return c, nil
}

// Done is closed when the child has exited, however that happened.
func (c *Child) Done() <-chan struct{} { return c.done }

// Err reports how the child exited. Only meaningful once Done is closed.
func (c *Child) Err() error { return c.err }

// Stop asks the child to exit and waits, escalating to SIGKILL if it will not.
// Returning without a live child is what makes container shutdown prompt rather
// than a ten-second wait for Docker to lose patience.
func (c *Child) Stop(grace time.Duration) {
	select {
	case <-c.done: // already gone; nothing to signal
		return
	default:
	}
	if c.cmd.Process == nil {
		return
	}
	_ = c.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-c.done:
	case <-time.After(grace):
		_ = c.cmd.Process.Kill()
		<-c.done
	}
}
