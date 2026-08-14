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
// Value is "issuedUnix:expiryUnix:nonce:subject:signature". The signature covers
// the rest with HMAC-SHA256 under DASHBOARD_SECRET, so a client cannot extend
// its own expiry or rename itself in the audit log.
//
// Subject is base64url-encoded because it carries whatever the provider called
// the person — an address with an "@" is fine, but a colon would otherwise split
// the cookie into the wrong fields. It is empty for the password login, which
// has no user to name.
const cookieName = "anki_session"

func (s *Server) issueSession(w http.ResponseWriter, remember bool, subject string) {
	now := time.Now()
	expiry := now.Add(s.cfg.SessionMaxAge)

	nonce := make([]byte, 8)
	_, _ = rand.Read(nonce)
	body := fmt.Sprintf("%d:%d:%s:%s", now.Unix(), expiry.Unix(),
		base64.RawURLEncoding.EncodeToString(nonce),
		base64.RawURLEncoding.EncodeToString([]byte(subject)))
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
	_, _, ok := s.session(r)
	return ok
}

// session validates the cookie and returns what the rest of the server needs
// from it: the nonce CSRF tokens derive from, and the subject audit lines name.
// A cookie in the pre-OIDC four-field format fails here, so upgrading signs
// everyone out once.
func (s *Server) session(r *http.Request) (nonce, subject string, ok bool) {
	c, err := r.Cookie(cookieName)
	if err != nil {
		return "", "", false
	}
	parts := strings.Split(c.Value, ":")
	if len(parts) != 5 {
		return "", "", false
	}
	body := strings.Join(parts[:4], ":")
	if !hmac.Equal([]byte(parts[4]), []byte(sign(s.cfg.Secret, body))) {
		return "", "", false
	}
	expiry, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || time.Now().Unix() > expiry {
		return "", "", false
	}
	subj, err := base64.RawURLEncoding.DecodeString(parts[3])
	if err != nil {
		return "", "", false
	}
	return parts[2], string(subj), true
}

// checkPassword compares in constant time, so a wrong password cannot be
// narrowed down by timing.
func (s *Server) checkPassword(given string) bool {
	return subtle.ConstantTimeCompare([]byte(given), []byte(s.cfg.Password)) == 1
}

func hmacEqual(a, b string) bool { return hmac.Equal([]byte(a), []byte(b)) }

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
