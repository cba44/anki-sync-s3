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

	"anki-sync/internal/archive"
	"anki-sync/internal/auditlog"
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
	// Capped, so an action every few minutes cannot fill the volume over a year.
	if err := auditlog.Append(s.cfg.BackupLog, msg); err != nil {
		log.Print(msg)
	}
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

// removeArchive deletes the local file and reports whether the caller may carry
// on; when it cannot, it has already answered the request. Shared by the two
// places that delete an archive — the backup list and the warning panel — so
// that a missing file reads the same in both.
func (s *Server) removeArchive(w http.ResponseWriter, r *http.Request, name string) bool {
	if err := os.Remove(filepath.Join(s.cfg.BackupDir, name)); err != nil {
		if os.IsNotExist(err) {
			s.done(w, r, "error", "No such backup: %s", name)
			return false
		}
		s.done(w, r, "error", "Delete failed: %v", err)
		return false
	}
	return true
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
	// The offsite copy goes only when it was asked for. The checkbox is not
	// rendered at all without a bucket, and this repeats the condition because
	// a form field is a request, not a permission.
	offsite := r.PostFormValue("offsite") == "on" && s.runner.OffsiteEnabled()

	// Local first. It is the copy the dashboard lists and the one the user is
	// looking at, so if only one of the two can go, it should be that one —
	// and a failure here leaves the bucket untouched rather than stranding the
	// remote half of a deletion that did not happen.
	if !s.removeArchive(w, r, name) {
		return
	}
	if !offsite {
		// Whatever the bucket owed for this archive, it no longer owes: an
		// upload that never happened stops mattering once the file it would
		// have copied is gone.
		s.runner.ForgetOffsite(name)
		s.audit(r, "delete %s", name)
		s.done(w, r, "ok", "Deleted %s.", name)
		return
	}

	// Nothing is forgotten before the delete on this path: DeleteOffsite reads
	// what is outstanding to tell an archive the bucket holds from one it was
	// never given, and clears it itself.
	//
	// Asked here as well, because the two cases are different sentences and
	// only the answer from before the call is the true one.
	neverUploaded := s.runner.OffsiteNeverUploaded(name)

	// Audited before the result is known: the local file is already gone, so
	// this line has to be written whatever the bucket says next.
	s.audit(r, "delete %s", name)
	existed, err := s.runner.DeleteOffsite(name)
	key := s.runner.OffsiteKey(name)
	switch {
	case err != nil && neverUploaded:
		// The upload of this archive had already failed, so the bucket was
		// never given a copy to strand. The provider being unreachable again
		// now changes nothing, and saying "%s is still there" would name an
		// object that does not exist.
		s.audit(r, "offsite delete %s: upload had failed, nothing to remove (%v)", key, err)
		s.done(w, r, "ok", "Deleted %s. Its offsite copy was never made, so there was nothing to remove.", name)
	case err != nil:
		// The archive is gone locally and the offsite copy is not, which is a
		// state the user has to know about: it is now the only copy, and no
		// later action will offer to remove it.
		s.audit(r, "offsite delete FAILED %s: %v", key, err)
		s.done(w, r, "error", "Deleted %s locally, but %s is still there: %v", name, key, err)
	case !existed:
		s.audit(r, "offsite delete %s: nothing there", key)
		s.done(w, r, "ok", "Deleted %s. There was no offsite copy to delete.", name)
	default:
		s.audit(r, "offsite delete %s", key)
		s.done(w, r, "ok", "Deleted %s, and its offsite copy.", name)
	}
}

// handleOffsite acts on one line of the bucket warning. Two things can be asked
// of a line: settle what it is about, or stop showing it.
//
// Both exist because nothing else can clear these. An upload is never retried
// and no later run revisits the key of an archive that is gone, so a warning
// with no action on it is a permanent one — and a dashboard carrying a warning
// nobody can act on is one people learn to read past.
//
// Which file "remove" means depends on the line, and the two are opposites: for
// an archive that never reached the bucket it is the local copy, and for a copy
// that outlived its archive it is the object in the bucket. The kind is read
// here rather than taken from the form, because a stale page must not turn a
// request to tidy a bucket into deleting the last local backup.
func (s *Server) handleOffsite(w http.ResponseWriter, r *http.Request) {
	if !s.beginAction(w, r) {
		return
	}
	name := r.PostFormValue("name")
	if !safeName(name) {
		s.done(w, r, "error", "Invalid backup selected.")
		return
	}
	kind := s.runner.OffsiteKind(name)
	if kind == "" {
		// Someone else acted, or this page has been open a while. Nothing to
		// do, and saying so beats deleting something on the strength of a form
		// that describes a state that has passed.
		s.done(w, r, "error", "Nothing is outstanding for %s any more.", name)
		return
	}

	if r.PostFormValue("op") == "dismiss" {
		// Dismiss changes nothing but the dashboard: the file is wherever it
		// was. It is for the line that has been read and dealt with by hand,
		// which is the only way some of them can be dealt with at all.
		s.audit(r, "offsite warning dismissed for %s", name)
		s.runner.ForgetOffsite(name)
		s.done(w, r, "ok", "Dismissed the offsite warning for %s. Nothing was deleted.", name)
		return
	}

	if kind == backup.OffsiteUpload {
		// The archive is local-only, so deleting it is the whole of the
		// problem going away. The bucket is not contacted: there is nothing of
		// this archive in it.
		if !s.removeArchive(w, r, name) {
			return
		}
		s.runner.ForgetOffsite(name)
		s.audit(r, "delete %s", name)
		s.done(w, r, "ok", "Deleted %s. It was never copied offsite, so nothing is left of it.", name)
		return
	}

	// The orphan: the local archive went and its copy did not. This is the
	// retry, and it is the only way back to a tidy bucket from the dashboard —
	// DeleteOffsite clears the line itself when the object finally goes, and
	// records the fresh reason when it does not.
	key := s.runner.OffsiteKey(name)
	existed, err := s.runner.DeleteOffsite(name)
	switch {
	case err != nil:
		s.audit(r, "offsite delete FAILED %s: %v", key, err)
		s.done(w, r, "error", "%s is still there: %v", key, err)
	case !existed:
		s.audit(r, "offsite delete %s: nothing there", key)
		s.done(w, r, "ok", "There was nothing at %s. The warning is cleared.", key)
	default:
		s.audit(r, "offsite delete %s", key)
		s.done(w, r, "ok", "Removed %s.", key)
	}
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
