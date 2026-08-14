package web

import (
	"crypto/hmac"
	"net/http"
	"strings"
)

// The session cookie is SameSite=Lax, which already stops a cross-site form
// POST from carrying it in current browsers. These tokens are the second layer:
// they cost a hidden field and a comparison, and they keep working if the
// cookie's SameSite attribute is ever loosened or a browser disagrees.
//
// The token is derived from the session's own nonce rather than stored, so
// there is no server-side table and no expiry to manage: it is valid exactly as
// long as the session that produced it.

func (s *Server) csrfToken(r *http.Request) string {
	nonce := s.sessionNonce(r)
	if nonce == "" {
		return ""
	}
	return sign(s.cfg.Secret, "csrf:"+nonce)
}

func (s *Server) sessionNonce(r *http.Request) string {
	c, err := r.Cookie(cookieName)
	if err != nil {
		return ""
	}
	parts := strings.Split(c.Value, ":")
	if len(parts) != 4 {
		return ""
	}
	return parts[2]
}

func (s *Server) checkCSRF(r *http.Request) bool {
	want := s.csrfToken(r)
	if want == "" {
		// No session means no token to match. With no password configured
		// there is no session either, but the actions refuse in that mode
		// before this is ever reached.
		return false
	}
	return hmac.Equal([]byte(r.PostFormValue("csrf")), []byte(want))
}
