package web

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"anki-sync/internal/backup"
	"anki-sync/internal/collect"
	"anki-sync/internal/config"
)

// A fake issuer in-process: discovery, JWKS and a token endpoint, signed with a
// key generated per test. It exercises the real verification path — go-oidc
// fetching JWKS and checking the signature, issuer, audience and expiry — in
// milliseconds and with no network.
//
// What it cannot prove is interop with any particular product: tinyauth and
// Authelia agree with this fake precisely because all three follow the spec,
// and only a real login proves they do.

type fakeIssuer struct {
	*httptest.Server
	key *rsa.PrivateKey

	// Set per test to bend one thing at a time.
	nonce      string // echoed into the ID token; the test copies it from the redirect
	sub        string
	claims     map[string]any // merged over the defaults
	audience   string
	expiry     time.Time
	signWith   *rsa.PrivateKey // a different key reproduces a bad signature
	omitIDTok  bool
	tokenCalls int
}

func newFakeIssuer(t *testing.T, clientID string) *fakeIssuer {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeIssuer{key: key, sub: "f81d4fae-7dec-11d0", audience: clientID, expiry: time.Now().Add(time.Hour)}

	mux := http.NewServeMux()
	f.Server = httptest.NewServer(mux)
	t.Cleanup(f.Close)

	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{
			"issuer":                                f.URL,
			"authorization_endpoint":                f.URL + "/authorize",
			"token_endpoint":                        f.URL + "/token",
			"jwks_uri":                              f.URL + "/jwks",
			"id_token_signing_alg_values_supported": []string{"RS256"},
		})
	})

	mux.HandleFunc("/jwks", func(w http.ResponseWriter, r *http.Request) {
		pub := f.key.Public().(*rsa.PublicKey)
		writeJSON(w, map[string]any{"keys": []map[string]any{{
			"kty": "RSA",
			"kid": "test-key",
			"alg": "RS256",
			"use": "sig",
			"n":   b64(pub.N.Bytes()),
			"e":   b64(big.NewInt(int64(pub.E)).Bytes()),
		}}})
	})

	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		f.tokenCalls++
		body := map[string]any{"access_token": "at", "token_type": "bearer"}
		if !f.omitIDTok {
			claims := map[string]any{
				"iss":                f.URL,
				"sub":                f.sub,
				"aud":                f.audience,
				"exp":                f.expiry.Unix(),
				"iat":                time.Now().Unix(),
				"nonce":              f.nonce,
				"preferred_username": "alice",
			}
			for k, v := range f.claims {
				claims[k] = v
			}
			signer := f.key
			if f.signWith != nil {
				signer = f.signWith
			}
			body["id_token"] = signJWT(t, signer, claims)
		}
		writeJSON(w, body)
	})

	return f
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

// signJWT builds an RS256 token by hand rather than pulling a JWT library into
// the tests: the point is to feed the verifier bytes it has to check itself.
func signJWT(t *testing.T, key *rsa.PrivateKey, claims map[string]any) string {
	t.Helper()
	header, _ := json.Marshal(map[string]string{"alg": "RS256", "typ": "JWT", "kid": "test-key"})
	payload, _ := json.Marshal(claims)
	signing := b64(header) + "." + b64(payload)

	sum := sha256.Sum256([]byte(signing))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	return signing + "." + b64(sig)
}

func newTestServer(t *testing.T, cfg *config.Config) *Server {
	t.Helper()
	return newTestServerLogging(t, cfg, func(string, ...any) {})
}

// csrfTokenFor derives the token a page would carry for a given session cookie,
// so a test can post an action without scraping HTML for it.
func (s *Server) csrfTokenFor(cookieValue string) string {
	parts := strings.Split(cookieValue, ":")
	if len(parts) != 5 {
		return ""
	}
	return sign(s.cfg.Secret, "csrf:"+parts[2])
}

func newTestServerLogging(t *testing.T, cfg *config.Config, logf func(string, ...any)) *Server {
	t.Helper()
	cfg.SyncBase = t.TempDir()
	cfg.BackupDir = t.TempDir()
	cfg.BackupLog = t.TempDir() + "/backup.log"
	if cfg.Location == nil {
		cfg.Location = time.UTC
	}
	if cfg.SessionMaxAge == 0 {
		cfg.SessionMaxAge = time.Hour
	}
	if len(cfg.Secret) == 0 {
		cfg.Secret = []byte("test-secret")
	}
	runner := backup.NewRunner(backup.Config{SyncBase: cfg.SyncBase, BackupDir: cfg.BackupDir, KeepDays: 14},
		cfg.BackupCron, cfg.Location, logf)
	s, err := New(cfg, collect.New(cfg), runner)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func oidcConfig(f *fakeIssuer, clientID string) *config.Config {
	return &config.Config{
		OIDCEnable:       true,
		OIDCIssuer:       f.URL,
		OIDCClientID:     clientID,
		OIDCClientSecret: "shh",
		OIDCRedirectURL:  "http://dash.example/auth/oidc/callback",
		OIDCScopes:       []string{"openid", "profile", "email"},
		OIDCButtonLabel:  "Sign in with SSO",
	}
}

// login drives the whole flow and returns the callback's response. The redirect
// to the provider is never followed: the fake issuer would only hand back a code
// this test can invent anyway.
func login(t *testing.T, s *Server, f *fakeIssuer, tamper func(q url.Values)) *http.Response {
	t.Helper()

	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/auth/oidc/start?next=/system", nil))
	if rec.Code != http.StatusFound {
		t.Fatalf("start: got %d, want 302 (body %s)", rec.Code, rec.Body)
	}

	authURL, err := url.Parse(rec.Header().Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	// The provider would echo the nonce it was given; the fake needs telling.
	f.nonce = authURL.Query().Get("nonce")

	if got := authURL.Query().Get("code_challenge_method"); got != "S256" {
		t.Errorf("code_challenge_method = %q, want S256", got)
	}

	q := url.Values{"code": {"the-code"}, "state": {authURL.Query().Get("state")}}
	if tamper != nil {
		tamper(q)
	}
	req := httptest.NewRequest(http.MethodGet, "/auth/oidc/callback?"+q.Encode(), nil)
	for _, c := range rec.Result().Cookies() {
		req.AddCookie(c)
	}

	rec2 := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec2, req)
	return rec2.Result()
}

// sessionSubject returns the subject carried by the session cookie, or "" when
// no session was issued.
func sessionSubject(t *testing.T, resp *http.Response) (string, bool) {
	t.Helper()
	for _, c := range resp.Cookies() {
		if c.Name != cookieName || c.Value == "" {
			continue
		}
		parts := strings.Split(c.Value, ":")
		if len(parts) != 5 {
			t.Fatalf("session cookie has %d fields, want 5", len(parts))
		}
		subj, err := base64.RawURLEncoding.DecodeString(parts[3])
		if err != nil {
			t.Fatalf("subject is not base64url: %v", err)
		}
		return string(subj), true
	}
	return "", false
}

func TestOIDCLoginSucceeds(t *testing.T) {
	const clientID = "anki-dashboard"
	f := newFakeIssuer(t, clientID)
	s := newTestServer(t, oidcConfig(f, clientID))

	resp := login(t, s, f, nil)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("callback: got %d, want 303", resp.StatusCode)
	}
	if got := resp.Header.Get("Location"); got != "/system" {
		t.Errorf("Location = %q, want /system — the pre-login path should survive the round trip", got)
	}
	subject, ok := sessionSubject(t, resp)
	if !ok {
		t.Fatal("no session cookie issued")
	}
	if want := "alice (f81d4fae-7dec-11d0)"; subject != want {
		t.Errorf("subject = %q, want %q", subject, want)
	}
}

// Without a readable claim the audit line still has to name someone, so it
// falls back to the permanent subject.
func TestOIDCSubjectFallsBackToSub(t *testing.T) {
	const clientID = "anki-dashboard"
	f := newFakeIssuer(t, clientID)
	f.claims = map[string]any{"preferred_username": "", "email": "", "name": ""}
	s := newTestServer(t, oidcConfig(f, clientID))

	subject, ok := sessionSubject(t, login(t, s, f, nil))
	if !ok {
		t.Fatal("no session cookie issued")
	}
	if subject != "f81d4fae-7dec-11d0" {
		t.Errorf("subject = %q, want the bare sub", subject)
	}
}

// Some providers use the username as the subject — a mock OIDC server did
// exactly this — and "alice (alice)" is noise, not precision.
func TestOIDCSubjectDoesNotRepeatItself(t *testing.T) {
	const clientID = "anki-dashboard"
	f := newFakeIssuer(t, clientID)
	f.sub = "alice"
	f.claims = map[string]any{"preferred_username": "alice"}
	s := newTestServer(t, oidcConfig(f, clientID))

	subject, ok := sessionSubject(t, login(t, s, f, nil))
	if !ok {
		t.Fatal("no session cookie issued")
	}
	if subject != "alice" {
		t.Errorf("subject = %q, want %q", subject, "alice")
	}
}

// Every action must name who took it, including the one whose log line is
// written by the backup runner rather than by audit(). It was the exception for
// a while: a manual backup logged what happened but never who did it.
func TestManualBackupNamesTheActor(t *testing.T) {
	var logged []string
	cfg := &config.Config{Password: "hunter2"}
	s := newTestServerLogging(t, cfg, func(format string, args ...any) {
		logged = append(logged, fmt.Sprintf(format, args...))
	})

	// A session carrying a subject, as an OIDC login would produce.
	rec := httptest.NewRecorder()
	s.issueSession(rec, true, "alice (f81d4fae)")
	cookie := rec.Result().Cookies()[0]

	req := httptest.NewRequest(http.MethodPost, "/actions/backup",
		strings.NewReader("csrf="+s.csrfTokenFor(cookie.Value)))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(cookie)

	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("backup returned %d, want 303: %s", rec.Code, rec.Body)
	}

	joined := strings.Join(logged, "\n")
	if !strings.Contains(joined, "by alice (f81d4fae)") {
		t.Errorf("the backup log does not name who took it:\n%s", joined)
	}
}

// Every one of these must end with no session at all: a rejected login that
// leaves a usable cookie behind is the failure worth testing for.
func TestOIDCRejections(t *testing.T) {
	const clientID = "anki-dashboard"

	cases := []struct {
		name   string
		bend   func(t *testing.T, f *fakeIssuer)
		tamper func(q url.Values)
	}{
		{name: "bad nonce", bend: func(t *testing.T, f *fakeIssuer) {
			f.claims = map[string]any{"nonce": "not-the-one-we-sent"}
		}},
		{name: "bad signature", bend: func(t *testing.T, f *fakeIssuer) {
			other, err := rsa.GenerateKey(rand.Reader, 2048)
			if err != nil {
				t.Fatal(err)
			}
			f.signWith = other
		}},
		{name: "wrong audience", bend: func(t *testing.T, f *fakeIssuer) {
			f.audience = "some-other-client"
		}},
		{name: "expired token", bend: func(t *testing.T, f *fakeIssuer) {
			f.expiry = time.Now().Add(-time.Hour)
		}},
		{name: "wrong issuer", bend: func(t *testing.T, f *fakeIssuer) {
			f.claims = map[string]any{"iss": "https://evil.example"}
		}},
		{name: "no id_token", bend: func(t *testing.T, f *fakeIssuer) {
			f.omitIDTok = true
		}},
		{name: "state mismatch", tamper: func(q url.Values) {
			q.Set("state", "forged")
		}},
		{name: "provider refused", tamper: func(q url.Values) {
			q.Set("error", "access_denied")
			q.Set("error_description", "user cancelled")
		}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeIssuer(t, clientID)
			if tc.bend != nil {
				tc.bend(t, f)
			}
			s := newTestServer(t, oidcConfig(f, clientID))

			resp := login(t, s, f, tc.tamper)
			if resp.StatusCode != http.StatusUnauthorized {
				t.Errorf("got %d, want 401", resp.StatusCode)
			}
			if subject, ok := sessionSubject(t, resp); ok {
				t.Errorf("a rejected login issued a session for %q", subject)
			}
		})
	}
}

// A login that fails has to say why on the only page the person can still see.
func TestOIDCErrorIsExplained(t *testing.T) {
	const clientID = "anki-dashboard"
	f := newFakeIssuer(t, clientID)
	s := newTestServer(t, oidcConfig(f, clientID))

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/auth/oidc/callback?error=access_denied&error_description=user+cancelled", nil)
	s.Handler().ServeHTTP(rec, req)

	if !strings.Contains(rec.Body.String(), "user cancelled") {
		t.Errorf("the provider's own reason is missing from the page:\n%s", rec.Body)
	}
}

// An unreachable provider must not become a way in, and must not be cached as a
// permanent failure either: the next attempt tries again.
func TestOIDCUnreachableProviderRefusesAndRetries(t *testing.T) {
	const clientID = "anki-dashboard"
	f := newFakeIssuer(t, clientID)
	cfg := oidcConfig(f, clientID)
	cfg.OIDCIssuer = "http://127.0.0.1:1" // nothing listens here
	s := newTestServer(t, cfg)

	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/auth/oidc/start", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("got %d, want 401", rec.Code)
	}
	if s.oidc != nil {
		t.Error("a failed discovery was cached, so the provider coming up later would need a restart")
	}

	// The dashboard stays gated rather than falling open.
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusSeeOther {
		t.Errorf("index: got %d, want a redirect to the login page", rec.Code)
	}
}

// Enabling OIDC refuses the password rather than hiding it: a form posted from
// a cached page must not be a second way in.
func TestPasswordRefusedWhenOIDCEnabled(t *testing.T) {
	const clientID = "anki-dashboard"
	f := newFakeIssuer(t, clientID)
	cfg := oidcConfig(f, clientID)
	cfg.Password = "left-in-the-env-file"
	s := newTestServer(t, cfg)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader("password=left-in-the-env-file"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	s.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusForbidden {
		t.Errorf("got %d, want 403", rec.Code)
	}
	if _, ok := sessionSubject(t, rec.Result()); ok {
		t.Error("the password login issued a session with OIDC enabled")
	}

	// And the field is not offered in the first place.
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/login", nil))
	if body := rec.Body.String(); strings.Contains(body, `name="password"`) {
		t.Error("the login page still offers a password field")
	} else if !strings.Contains(body, "/auth/oidc/start") {
		t.Error("the login page offers no way to sign in")
	}
}

// The password login has no user, so its audit lines must stay exactly as they
// were rather than growing a "by password" suffix.
func TestPasswordSessionCarriesNoSubject(t *testing.T) {
	s := newTestServer(t, &config.Config{Password: "hunter2"})

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader("password=hunter2"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	s.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusSeeOther {
		t.Fatalf("got %d, want 303", rec.Code)
	}
	subject, ok := sessionSubject(t, rec.Result())
	if !ok {
		t.Fatal("no session cookie issued")
	}
	if subject != "" {
		t.Errorf("subject = %q, want empty", subject)
	}
}

// safeNext is what keeps the login from becoming an open redirect.
func TestSafeNext(t *testing.T) {
	for in, want := range map[string]string{
		"/system":              "/system",
		"":                     "/",
		"//evil.example":       "/",
		"https://evil.example": "/",
		"/login?next=/":        "/",
	} {
		if got := safeNext(in); got != want {
			t.Errorf("safeNext(%q) = %q, want %q", in, got, want)
		}
	}
}
