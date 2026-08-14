// Package web serves the dashboard: server-rendered pages, a login, and the
// small JSON endpoint the pages poll for live numbers.
//
// This replaces busybox httpd plus the static files it served. Pages are
// rendered per request, so there is no stats.json and no cron job writing it.
package web

import (
	"embed"
	"encoding/json"
	"html/template"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"anki-sync/internal/backup"
	"anki-sync/internal/collect"
	"anki-sync/internal/config"
)

//go:embed templates/*.html static/*
var assets embed.FS

type Server struct {
	cfg    *config.Config
	col    *collect.Collector
	runner *backup.Runner
	tmpl   *template.Template
	mux    *http.ServeMux
	start  time.Time

	// Discovery happens on the first login rather than at boot, so these are
	// filled in later and read from several requests at once.
	oidcMu sync.Mutex
	oidc   *oidcClient
}

func New(cfg *config.Config, col *collect.Collector, runner *backup.Runner) (*Server, error) {
	tmpl, err := template.New("").Funcs(template.FuncMap{
		"lower": strings.ToLower,
	}).ParseFS(assets, "templates/*.html")
	if err != nil {
		return nil, err
	}

	s := &Server{cfg: cfg, col: col, runner: runner, tmpl: tmpl, mux: http.NewServeMux(), start: time.Now()}

	// /healthz is deliberately open. It reports liveness only — no filenames,
	// no sizes — and the container's own healthcheck calls it, which is why it
	// must not need a credential.
	s.mux.HandleFunc("/healthz", s.handleHealthz)
	s.mux.HandleFunc("/login", s.handleLogin)
	s.mux.HandleFunc("/logout", s.handleLogout)
	s.mux.HandleFunc("/auth/oidc/start", s.handleOIDCStart)
	s.mux.HandleFunc("/auth/oidc/callback", s.handleOIDCCallback)
	s.mux.Handle("/static/", http.FileServer(http.FS(assets)))

	s.mux.HandleFunc("/", s.requireAuth(s.handleIndex))
	s.mux.HandleFunc("/system", s.requireAuth(s.handleSystem))
	s.mux.HandleFunc("/logs", s.requireAuth(s.handleLogs))
	s.mux.HandleFunc("/api/stats", s.requireAuth(s.handleStats))

	s.mux.HandleFunc("/download", s.requireAuth(s.handleDownload))
	s.mux.HandleFunc("/actions/backup", s.requireAuth(s.handleBackup))
	s.mux.HandleFunc("/actions/restore", s.requireAuth(s.handleRestore))
	s.mux.HandleFunc("/actions/delete", s.requireAuth(s.handleDelete))
	s.mux.HandleFunc("/actions/upload", s.requireAuth(s.handleUpload))

	return s, nil
}

func (s *Server) Handler() http.Handler { return s.mux }

type pageData struct {
	Page  string
	Auth  bool
	CSRF  string
	Flash *flash
	Data  collect.Data
	Log   string
	Error string
	Next  string

	// What the login page should offer. Both can be false, which is the
	// no-auth-configured case where /login only ever redirects away.
	PasswordLogin bool
	OIDC          bool
	OIDCLabel     string
}

func (s *Server) render(w http.ResponseWriter, name string, data pageData) {
	// Every page needs to know whether signing out is a thing that exists, and
	// the login page needs to know which ways in are offered.
	data.Auth = s.cfg.AuthEnabled()
	data.PasswordLogin = s.cfg.PasswordLoginEnabled()
	data.OIDC = s.cfg.OIDCEnable
	data.OIDCLabel = s.cfg.OIDCButtonLabel
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := s.tmpl.ExecuteTemplate(w, name, data); err != nil {
		log.Printf("render %s: %v", name, err)
	}
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	// ServeMux's "/" matches everything, so anything unrecognised lands here.
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	s.render(w, "index.html", pageData{
		Page:  "index",
		CSRF:  s.csrfToken(r),
		Flash: s.takeFlash(w, r),
		Data:  s.col.Snapshot(),
	})
}

func (s *Server) handleSystem(w http.ResponseWriter, r *http.Request) {
	s.render(w, "system.html", pageData{Page: "system", Data: s.col.Snapshot()})
}

func (s *Server) handleLogs(w http.ResponseWriter, r *http.Request) {
	s.render(w, "logs.html", pageData{Page: "logs", Log: tailFile(s.cfg.BackupLog, 200)})
}

// handleStats feeds the page's 15-second poll. It carries the same shape the
// pages render, so the client updates numbers without a reload.
func (s *Server) handleStats(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(s.col.Snapshot())
}

func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(map[string]bool{"sync_up": s.col.Snapshot().Up})
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	next := safeNext(r.URL.Query().Get("next"))

	// With nothing configured there is nothing to log in to.
	if !s.cfg.AuthEnabled() {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}

	if r.Method == http.MethodPost {
		// OIDC does not hide the password field, it refuses it: a form posted
		// from a cached page, or by hand, must not be a second way in.
		if !s.cfg.PasswordLoginEnabled() {
			http.Error(w, "Password sign-in is disabled: this dashboard signs in through its identity provider.", http.StatusForbidden)
			return
		}
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad form", http.StatusBadRequest)
			return
		}
		if s.checkPassword(r.PostFormValue("password")) {
			// No subject: the local login has no user, and the audit lines say
			// so by staying exactly as they were.
			s.issueSession(w, r.PostFormValue("remember") != "", "")
			http.Redirect(w, r, safeNext(r.PostFormValue("next")), http.StatusSeeOther)
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
		s.render(w, "login.html", pageData{Page: "login", Error: "Incorrect password.", Next: next})
		return
	}

	if s.authed(r) {
		http.Redirect(w, r, next, http.StatusSeeOther)
		return
	}
	s.render(w, "login.html", pageData{Page: "login", Next: next})
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	s.clearSession(w)
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

// tailFile returns the last n lines, reading at most the final 64 KB so a log
// that has grown without bound cannot be pulled into memory whole.
func tailFile(path string, n int) string {
	f, err := os.Open(path)
	if err != nil {
		return "(no log yet)"
	}
	defer f.Close()

	st, err := f.Stat()
	if err != nil {
		return "(no log yet)"
	}
	const window = 64 << 10
	offset := int64(0)
	length := st.Size()
	if length > window {
		offset = length - window
		length = window
	}
	buf := make([]byte, length)
	if _, err := f.ReadAt(buf, offset); err != nil && len(buf) == 0 {
		return "(no log yet)"
	}

	lines := strings.Split(strings.TrimRight(string(buf), "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	out := strings.Join(lines, "\n")
	if strings.TrimSpace(out) == "" {
		return "(no log yet)"
	}
	return out
}
