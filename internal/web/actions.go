package web

import (
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"anki-sync/internal/archive"
	"anki-sync/internal/backup"
)

func (s *Server) backupCfg() backup.Config {
	return backup.Config{
		SyncBase:  s.cfg.SyncBase,
		BackupDir: s.cfg.BackupDir,
		KeepDays:  s.cfg.BackupKeepDays,
	}
}

// The five things the dashboard can do to the backup directory. Each is a plain
// form POST that redirects back with a message, so none of them needs
// JavaScript and a refresh afterwards cannot repeat the action.

// safeName is the gate on every archive name that arrives from a client: a
// basename only, no traversal, and the extension the rest of the system
// assumes. Ported from the shell safe_archive().
func safeName(name string) bool {
	if name == "" || strings.ContainsAny(name, `/\`) || strings.Contains(name, "..") {
		return false
	}
	return strings.HasSuffix(name, ".tar.gz")
}

// beginAction handles what every action shares: refuse when nothing gates the
// dashboard, and require a CSRF token. Returns false when it has already
// answered the request.
func (s *Server) beginAction(w http.ResponseWriter, r *http.Request) bool {
	if r.Method != http.MethodPost {
		http.Error(w, "POST required", http.StatusMethodNotAllowed)
		return false
	}
	if !s.cfg.AuthEnabled() {
		// With nothing configured the dashboard answers anyone who can reach the
		// port, and restore and delete are not things to hand to a stranger.
		http.Error(w, "Actions are disabled because no password is set and no identity provider is configured.", http.StatusForbidden)
		return false
	}
	if !s.checkCSRF(r) {
		http.Error(w, "Invalid or expired form token — reload the page and try again.", http.StatusForbidden)
		return false
	}
	return true
}

// done writes the message and sends the browser back to the dashboard.
func (s *Server) done(w http.ResponseWriter, r *http.Request, kind, format string, args ...any) {
	s.setFlash(w, kind, fmt.Sprintf(format, args...))
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// audit records who changed what, in the log the dashboard already shows.
// An OIDC session names the person; the password login has no user to name, so
// its lines stay exactly as they were.
func (s *Server) audit(r *http.Request, format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	if _, subject, ok := s.session(r); ok && subject != "" {
		msg += " by " + subject
	}
	line := fmt.Sprintf("[%s] %s\n", time.Now().Format(time.RFC3339), msg)
	f, err := os.OpenFile(s.cfg.BackupLog, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		log.Print(strings.TrimSpace(line))
		return
	}
	defer f.Close()
	_, _ = f.WriteString(line)
}

func (s *Server) handleBackup(w http.ResponseWriter, r *http.Request) {
	if !s.beginAction(w, r) {
		return
	}
	// The same code path the schedule uses, so a manual backup and a scheduled
	// one cannot drift apart. The runner serialises them, and writes the log
	// line itself — which is why the actor is passed in rather than audited
	// here, where it would produce a second line saying the same thing.
	_, subject, _ := s.session(r)
	name, err := s.runner.RunOnce("manual", subject)
	if err != nil {
		s.audit(r, "manual backup FAILED: %v", err)
		s.done(w, r, "error", "Backup failed: %v", err)
		return
	}
	s.done(w, r, "ok", "Backup created: %s", name)
}

func (s *Server) handleRestore(w http.ResponseWriter, r *http.Request) {
	if !s.beginAction(w, r) {
		return
	}
	name := r.PostFormValue("name")
	if !safeName(name) {
		s.done(w, r, "error", "Invalid backup selected.")
		return
	}
	path := filepath.Join(s.cfg.BackupDir, name)
	if _, err := os.Stat(path); err != nil {
		s.done(w, r, "error", "No such backup: %s", name)
		return
	}

	// Restore re-verifies the archive itself before touching anything, then
	// stages the extraction: a truncated archive fails with the live collection
	// still in place.
	s.audit(r, "restore %s", name)
	snapshot, err := backup.Restore(s.backupCfg(), name)
	if err != nil {
		s.audit(r, "restore FAILED %s: %v", name, err)
		if snapshot != "" {
			s.done(w, r, "error", "Refused to restore %s: %v (snapshot %s kept)", name, err, snapshot)
			return
		}
		s.done(w, r, "error", "Refused to restore %s: %v", name, err)
		return
	}
	// Deliberately does not restart anything: a bad archive would put the
	// container into a restart loop, and the process best placed to explain why
	// would be the one cycling.
	s.done(w, r, "ok", "Restored %s (snapshot %s). Restart the container to load it.", name, snapshot)
}

func (s *Server) handleDelete(w http.ResponseWriter, r *http.Request) {
	if !s.beginAction(w, r) {
		return
	}
	name := r.PostFormValue("name")
	if !safeName(name) {
		s.done(w, r, "error", "Invalid backup selected.")
		return
	}
	if err := os.Remove(filepath.Join(s.cfg.BackupDir, name)); err != nil {
		if os.IsNotExist(err) {
			s.done(w, r, "error", "No such backup: %s", name)
			return
		}
		s.done(w, r, "error", "Delete failed: %v", err)
		return
	}
	s.audit(r, "delete %s", name)
	s.done(w, r, "ok", "Deleted %s.", name)
}

func (s *Server) handleUpload(w http.ResponseWriter, r *http.Request) {
	// Two limits, because they guard different things.
	//
	// This one is a coarse abuse stop, set well above the cap on purpose: when
	// MaxBytesReader trips, the server answers while the client is still
	// sending, and the client sees a connection reset instead of the
	// explanation. Anything close to the real cap would therefore reject
	// slightly-oversized uploads with silence.
	//
	// The precise, user-facing limit is on the archive itself, below.
	max := s.cfg.MaxUploadMB << 20
	r.Body = http.MaxBytesReader(w, r.Body, max*2+(1<<20))

	if !s.beginAction(w, r) {
		return
	}

	file, header, err := r.FormFile("archive")
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			s.done(w, r, "error", "Upload too large. The limit is %d MB.", s.cfg.MaxUploadMB)
			return
		}
		s.done(w, r, "error", "No file received.")
		return
	}
	defer file.Close()

	// header.Filename has already been through filepath.Base: mime/multipart
	// does that itself, so a crafted "../escape.tar.gz" arrives here as
	// "escape.tar.gz" and a traversal cannot reach this check. safeName still
	// runs, because it also enforces the extension and catches anything the
	// stdlib does not strip.
	name := header.Filename
	if !safeName(name) {
		s.done(w, r, "error", "Upload must be a .tar.gz archive with a plain filename.")
		return
	}
	dest := filepath.Join(s.cfg.BackupDir, name)
	if _, err := os.Stat(dest); err == nil {
		s.done(w, r, "error", "%s already exists. Rename it or delete the existing copy.", name)
		return
	}

	// A hidden .part beside the target: a rejected or interrupted upload never
	// appears in the backup list, and the final rename is atomic on the same
	// filesystem.
	tmp, err := os.CreateTemp(s.cfg.BackupDir, ".upload-*.part")
	if err != nil {
		s.done(w, r, "error", "Cannot write to the backup directory: %v", err)
		return
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)

	// LimitReader one byte past the cap: if that byte arrives, the file is over
	// the limit, and this measures the archive itself rather than the request,
	// so multipart framing cannot inflate what is allowed.
	written, err := io.Copy(tmp, io.LimitReader(file, max+1))
	if err != nil {
		tmp.Close()
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			s.done(w, r, "error", "Upload too large. The limit is %d MB.", s.cfg.MaxUploadMB)
			return
		}
		s.done(w, r, "error", "Upload interrupted: %v", err)
		return
	}
	if written > max {
		tmp.Close()
		s.done(w, r, "error", "Upload too large. The limit is %d MB.", s.cfg.MaxUploadMB)
		return
	}
	if err := tmp.Close(); err != nil {
		s.done(w, r, "error", "Upload failed: %v", err)
		return
	}

	if err := s.verifyFile(tmpName); err != nil {
		s.audit(r, "upload REJECTED %s: %v", name, err)
		s.done(w, r, "error", "Rejected %s: %v", name, err)
		return
	}

	if err := os.Chmod(tmpName, 0o644); err != nil {
		s.done(w, r, "error", "Upload failed: %v", err)
		return
	}
	if err := os.Rename(tmpName, dest); err != nil {
		s.done(w, r, "error", "Could not store %s: %v", name, err)
		return
	}
	s.audit(r, "upload %s", name)
	s.done(w, r, "ok", "Uploaded %s.", name)
}

// handleDownload streams an archive. ServeContent gives range support, so a
// large download resumes rather than restarting.
func (s *Server) handleDownload(w http.ResponseWriter, r *http.Request) {
	name := r.URL.Query().Get("name")
	if !safeName(name) {
		http.Error(w, "invalid archive name", http.StatusBadRequest)
		return
	}
	path := filepath.Join(s.cfg.BackupDir, name)
	f, err := os.Open(path)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()

	st, err := f.Stat()
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/gzip")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", name))
	http.ServeContent(w, r, name, st.ModTime(), f)
}

func (s *Server) verifyFile(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return archive.Verify(f)
}
