package web

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

// The dashboard is an OIDC client, not something behind a proxy: it redirects
// to the provider itself, handles the callback, verifies the ID token and then
// issues exactly the session cookie the password login issues. Everything
// downstream — CSRF, the actions, sign-out — is unchanged.
//
// Discovery is deliberately lazy. The provider is very often another container
// on the same host coming up alongside this one, so contacting it at boot would
// make start order matter for a service whose real job, syncing, does not
// involve the provider at all.

// oidcClient holds what discovery produced, built at most once.
type oidcClient struct {
	provider *oidc.Provider
	verifier *oidc.IDTokenVerifier
	oauth    *oauth2.Config
}

// The temporary cookie that carries a login in progress. state, nonce and the
// PKCE verifier live here rather than in server memory, matching how sessions
// and CSRF already avoid server-side state — and meaning a restart mid-login
// costs one retry rather than leaking an entry forever.
const (
	oidcStateCookie = "anki_oidc_state"
	oidcStateMaxAge = 10 * time.Minute
)

type oidcState struct {
	State    string `json:"s"`
	Nonce    string `json:"n"`
	Verifier string `json:"v"`
	Next     string `json:"p"`
	Expires  int64  `json:"e"`
}

// client returns the discovered client, discovering on first use and caching
// the result. A failure is not cached: the next login attempt tries again, so a
// provider that was simply not up yet recovers without a restart.
func (s *Server) client(ctx context.Context) (*oidcClient, error) {
	s.oidcMu.Lock()
	defer s.oidcMu.Unlock()
	if s.oidc != nil {
		return s.oidc, nil
	}

	dctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	provider, err := oidc.NewProvider(dctx, s.cfg.OIDCIssuer)
	if err != nil {
		return nil, fmt.Errorf("cannot reach the identity provider at %s: %w", s.cfg.OIDCIssuer, err)
	}
	c := &oidcClient{
		provider: provider,
		verifier: provider.Verifier(&oidc.Config{ClientID: s.cfg.OIDCClientID}),
		oauth: &oauth2.Config{
			ClientID:     s.cfg.OIDCClientID,
			ClientSecret: s.cfg.OIDCClientSecret,
			Endpoint:     provider.Endpoint(),
			RedirectURL:  s.cfg.OIDCRedirectURL,
			Scopes:       s.cfg.OIDCScopes,
		},
	}
	s.oidc = c
	log.Printf("OIDC: discovered %s", s.cfg.OIDCIssuer)
	return c, nil
}

func randomString() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

// handleOIDCStart begins the Authorization Code + PKCE flow.
func (s *Server) handleOIDCStart(w http.ResponseWriter, r *http.Request) {
	if !s.cfg.OIDCEnable {
		http.NotFound(w, r)
		return
	}

	// Each start costs a request to the provider, so this endpoint is capped
	// too — looser than the password login, since there is nothing to guess.
	if locked, _ := s.oidcLimit.blocked(clientKey(r)); locked {
		w.WriteHeader(http.StatusTooManyRequests)
		s.render(w, "login.html", pageData{Page: "login", Error: "Too many sign-in attempts. Wait a moment and try again.", Next: "/"})
		return
	}
	s.oidcLimit.fail(clientKey(r))

	c, err := s.client(r.Context())
	if err != nil {
		// No fallback by design: the dashboard never becomes more readable than
		// it was configured to be because someone else is down.
		s.oidcError(w, r, err.Error())
		return
	}

	st := oidcState{
		State:    randomString(),
		Nonce:    randomString(),
		Verifier: oauth2.GenerateVerifier(),
		Next:     safeNext(r.URL.Query().Get("next")),
		Expires:  time.Now().Add(oidcStateMaxAge).Unix(),
	}
	s.setOIDCState(w, st)

	http.Redirect(w, r, c.oauth.AuthCodeURL(st.State,
		oidc.Nonce(st.Nonce),
		oauth2.S256ChallengeOption(st.Verifier),
	), http.StatusFound)
}

// handleOIDCCallback finishes the flow: verify the state cookie, exchange the
// code, verify the ID token, then issue the ordinary session.
func (s *Server) handleOIDCCallback(w http.ResponseWriter, r *http.Request) {
	if !s.cfg.OIDCEnable {
		http.NotFound(w, r)
		return
	}
	// Whatever happens next, this login attempt is over.
	defer s.clearOIDCState(w)

	// The provider reports a refused or cancelled consent here, and its own
	// wording is more useful than anything this side could invent.
	if e := r.URL.Query().Get("error"); e != "" {
		if d := r.URL.Query().Get("error_description"); d != "" {
			e += ": " + d
		}
		s.oidcError(w, r, "The identity provider refused the sign-in ("+e+").")
		return
	}

	st, ok := s.takeOIDCState(r)
	if !ok {
		s.oidcError(w, r, "This sign-in expired or was started in another browser. Try again.")
		return
	}
	// Compared as an opaque string; a mismatch means the callback did not come
	// from the redirect we sent.
	if q := r.URL.Query().Get("state"); q == "" || q != st.State {
		s.oidcError(w, r, "The sign-in could not be verified (state mismatch). Try again.")
		return
	}

	c, err := s.client(r.Context())
	if err != nil {
		s.oidcError(w, r, err.Error())
		return
	}

	tok, err := c.oauth.Exchange(r.Context(), r.URL.Query().Get("code"),
		oauth2.VerifierOption(st.Verifier))
	if err != nil {
		s.oidcError(w, r, "Could not complete the sign-in with the identity provider: "+err.Error())
		return
	}

	raw, ok := tok.Extra("id_token").(string)
	if !ok || raw == "" {
		// A provider that returns no ID token is an OAuth2 provider, not an
		// OIDC one — GitHub, typically.
		s.oidcError(w, r, "The identity provider returned no ID token, so it cannot be used for sign-in.")
		return
	}

	// Signature against JWKS, plus issuer, audience and expiry.
	idToken, err := c.verifier.Verify(r.Context(), raw)
	if err != nil {
		s.oidcError(w, r, "The identity provider's response failed verification: "+err.Error())
		return
	}
	if idToken.Nonce != st.Nonce {
		s.oidcError(w, r, "The sign-in could not be verified (nonce mismatch). Try again.")
		return
	}

	subject := describe(idToken)
	s.issueSession(w, true, subject)
	log.Printf("OIDC: signed in %s", subject)
	http.Redirect(w, r, safeNext(st.Next), http.StatusSeeOther)
}

// describe builds the name audit lines carry: the readable claim the provider
// sent, with the permanent subject in parentheses so a renamed account is still
// traceable. Providers that send neither claim leave just the subject.
func describe(t *oidc.IDToken) string {
	var claims struct {
		PreferredUsername string `json:"preferred_username"`
		Email             string `json:"email"`
		Name              string `json:"name"`
	}
	_ = t.Claims(&claims)

	name := firstNonEmpty(claims.PreferredUsername, claims.Email, claims.Name)
	if name == "" || name == t.Subject {
		// Some providers use the username as the subject, and "alice (alice)"
		// is noise rather than precision.
		return t.Subject
	}
	return fmt.Sprintf("%s (%s)", name, t.Subject)
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// oidcError puts the reason on the login page rather than in a bare 500: this
// is the only screen the person can see, and "try again" is useless without it.
// No session is issued, so a failed flow never leaves a half-built one.
func (s *Server) oidcError(w http.ResponseWriter, r *http.Request, msg string) {
	w.WriteHeader(http.StatusUnauthorized)
	s.render(w, "login.html", pageData{Page: "login", Error: msg, Next: "/"})
}

func (s *Server) setOIDCState(w http.ResponseWriter, st oidcState) {
	body, _ := json.Marshal(st)
	enc := base64.RawURLEncoding.EncodeToString(body)
	http.SetCookie(w, &http.Cookie{
		Name:     oidcStateCookie,
		Value:    enc + ":" + sign(s.cfg.Secret, enc),
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   int(oidcStateMaxAge.Seconds()),
	})
}

func (s *Server) clearOIDCState(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name:     oidcStateCookie,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		MaxAge:   -1,
	})
}

func (s *Server) takeOIDCState(r *http.Request) (oidcState, bool) {
	var st oidcState
	c, err := r.Cookie(oidcStateCookie)
	if err != nil {
		return st, false
	}
	enc, sig, found := strings.Cut(c.Value, ":")
	if !found || !hmacEqual(sig, sign(s.cfg.Secret, enc)) {
		return st, false
	}
	body, err := base64.RawURLEncoding.DecodeString(enc)
	if err != nil || json.Unmarshal(body, &st) != nil {
		return st, false
	}
	// The MaxAge above is the browser's copy of this; the stamp is ours, and it
	// is the one that is signed.
	if time.Now().Unix() > st.Expires {
		return st, false
	}
	return st, true
}

// safeNext keeps a redirect target inside this site: an absolute URL, or one
// beginning "//", would turn the login into an open redirect.
func safeNext(next string) string {
	if !strings.HasPrefix(next, "/") || strings.HasPrefix(next, "//") || strings.HasPrefix(next, "/login") {
		return "/"
	}
	return next
}
