package web

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Sessions are a signed cookie, not server-side state: there is one account and
// one process, so a table of sessions would buy nothing that an expiry stamp
// inside the cookie does not.
//
// Value is "issuedUnix:expiryUnix:nonce:signature". The signature covers the
// rest with HMAC-SHA256 under DASHBOARD_SECRET, so a client cannot extend its
// own expiry.
const cookieName = "anki_session"

func (s *Server) issueSession(w http.ResponseWriter, remember bool) {
	now := time.Now()
	expiry := now.Add(s.cfg.SessionMaxAge)

	nonce := make([]byte, 8)
	_, _ = rand.Read(nonce)
	body := fmt.Sprintf("%d:%d:%s", now.Unix(), expiry.Unix(), base64.RawURLEncoding.EncodeToString(nonce))
	value := body + ":" + sign(s.cfg.Secret, body)

	c := &http.Cookie{
		Name:     cookieName,
		Value:    value,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		// Secure is deliberately not forced: the dashboard is commonly reached
		// over plain HTTP on a LAN, and a Secure cookie would simply never be
		// sent, locking the user out with no visible reason.
	}
	if remember {
		// A MaxAge makes it persistent; without one it dies with the browser.
		c.MaxAge = int(s.cfg.SessionMaxAge.Seconds())
	}
	http.SetCookie(w, c)
}

func (s *Server) clearSession(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name:     cookieName,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		MaxAge:   -1,
	})
}

// authed reports whether the request carries a valid, unexpired session. When
// no password is configured every request counts as authed for viewing — the
// actions check AuthEnabled separately and refuse.
func (s *Server) authed(r *http.Request) bool {
	if !s.cfg.AuthEnabled() {
		return true
	}
	c, err := r.Cookie(cookieName)
	if err != nil {
		return false
	}
	parts := strings.Split(c.Value, ":")
	if len(parts) != 4 {
		return false
	}
	body := strings.Join(parts[:3], ":")
	if !hmac.Equal([]byte(parts[3]), []byte(sign(s.cfg.Secret, body))) {
		return false
	}
	expiry, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || time.Now().Unix() > expiry {
		return false
	}
	return true
}

// checkPassword compares in constant time, so a wrong password cannot be
// narrowed down by timing.
func (s *Server) checkPassword(given string) bool {
	return subtle.ConstantTimeCompare([]byte(given), []byte(s.cfg.Password)) == 1
}

func sign(secret []byte, body string) string {
	m := hmac.New(sha256.New, secret)
	m.Write([]byte(body))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

// requireAuth wraps the pages. Unauthenticated browsers are sent to the login
// page with a return path, so signing in lands you where you were headed.
func (s *Server) requireAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.authed(r) {
			next(w, r)
			return
		}
		next := r.URL.Path
		if next == "" || strings.HasPrefix(next, "/login") {
			next = "/"
		}
		http.Redirect(w, r, "/login?next="+next, http.StatusSeeOther)
	}
}
