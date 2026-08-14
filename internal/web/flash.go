package web

import (
	"crypto/hmac"
	"encoding/base64"
	"net/http"
	"strings"
)

// Actions redirect after acting rather than rendering in place, so the message
// has to survive one redirect. It travels in a short-lived signed cookie: the
// URL stays clean, a refresh does not repeat the action, and the message cannot
// be forged into the page by crafting a link.
const flashCookie = "anki_flash"

type flash struct {
	Kind string // "ok" or "error", matching the existing CSS classes
	Text string
}

func (s *Server) setFlash(w http.ResponseWriter, kind, text string) {
	payload := base64.RawURLEncoding.EncodeToString([]byte(kind + "\x00" + text))
	http.SetCookie(w, &http.Cookie{
		Name:     flashCookie,
		Value:    payload + "." + sign(s.cfg.Secret, payload),
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   30,
	})
}

// takeFlash reads and immediately expires the cookie, so a message appears
// once and does not follow the user around the dashboard.
func (s *Server) takeFlash(w http.ResponseWriter, r *http.Request) *flash {
	c, err := r.Cookie(flashCookie)
	if err != nil || c.Value == "" {
		return nil
	}
	http.SetCookie(w, &http.Cookie{Name: flashCookie, Value: "", Path: "/", MaxAge: -1})

	payload, sig, ok := strings.Cut(c.Value, ".")
	if !ok || !hmac.Equal([]byte(sig), []byte(sign(s.cfg.Secret, payload))) {
		return nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil {
		return nil
	}
	kind, text, ok := strings.Cut(string(raw), "\x00")
	if !ok {
		return nil
	}
	return &flash{Kind: kind, Text: text}
}
