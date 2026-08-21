package web

import (
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"anki-sync/internal/config"
)

// The failure this guards against: a CDN kept a previous app.js, the page it
// served with was current, and every restore and delete button stayed disabled
// because enabling them is that script's job.

func getStatic(t *testing.T, s *Server, url string) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, url, nil))
	return w
}

func TestStaticServesFingerprintedAssets(t *testing.T) {
	s := newTestServer(t, &config.Config{Password: "pw"})

	w := getStatic(t, s, "/static/app.js")
	if w.Code != http.StatusOK {
		t.Fatalf("app.js: got %d, want 200", w.Code)
	}
	if !strings.Contains(w.Body.String(), "data-confirm") {
		t.Error("app.js does not carry the confirm-dialog wiring the page depends on")
	}
	if w.Header().Get("ETag") == "" {
		t.Error("no ETag: a cache has nothing to revalidate against")
	}
	if cc := w.Header().Get("Cache-Control"); !strings.Contains(cc, "must-revalidate") {
		t.Errorf("unfingerprinted URL: Cache-Control %q must force a revalidation", cc)
	}
}

func TestStaticFingerprintedURLIsImmutable(t *testing.T) {
	s := newTestServer(t, &config.Config{Password: "pw"})
	hash := s.static["app.js"].hash

	w := getStatic(t, s, "/static/app.js?v="+hash)
	if w.Code != http.StatusOK {
		t.Fatalf("got %d, want 200", w.Code)
	}
	if cc := w.Header().Get("Cache-Control"); !strings.Contains(cc, "immutable") {
		t.Errorf("fingerprinted URL: Cache-Control %q, want immutable", cc)
	}
}

// A client holding the current file spends a 304 rather than a download.
func TestStaticRevalidatesWithETag(t *testing.T) {
	s := newTestServer(t, &config.Config{Password: "pw"})

	w := getStatic(t, s, "/static/app.js")
	etag := w.Header().Get("ETag")

	r := httptest.NewRequest(http.MethodGet, "/static/app.js", nil)
	r.Header.Set("If-None-Match", etag)
	w2 := httptest.NewRecorder()
	s.Handler().ServeHTTP(w2, r)
	if w2.Code != http.StatusNotModified {
		t.Errorf("got %d, want 304", w2.Code)
	}
}

// The point of the whole exercise: changed content means a changed URL, so a
// cache keyed on the URL cannot serve the old file at the new address.
func TestAssetURLTracksContent(t *testing.T) {
	one := assetURL(map[string]asset{"app.js": {body: []byte("a"), hash: "1111"}})
	two := assetURL(map[string]asset{"app.js": {body: []byte("b"), hash: "2222"}})
	if one("app.js") == two("app.js") {
		t.Error("different content produced the same URL")
	}
	if got := one("app.js"); got != "/static/app.js?v=1111" {
		t.Errorf("got %q", got)
	}
	// An unknown name still renders a usable path rather than failing the page.
	if got := one("nope.css"); got != "/static/nope.css" {
		t.Errorf("unknown asset: got %q", got)
	}
}

// The pages must actually link to the fingerprinted URLs; the handler above is
// no help if a template still hardcodes the bare path.
func TestPagesLinkFingerprintedAssets(t *testing.T) {
	s := newTestServer(t, &config.Config{Password: "pw"})

	for _, page := range []string{"/login", "/"} {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodGet, page, nil)
		if page == "/" {
			rec := httptest.NewRecorder()
			s.issueSession(rec, true, "")
			r.AddCookie(rec.Result().Cookies()[0])
		}
		s.Handler().ServeHTTP(w, r)
		body := w.Body.String()
		if m := regexp.MustCompile(`(?:href|src)="/static/[^"?]+"`).FindString(body); m != "" {
			t.Errorf("%s links an unfingerprinted asset: %s", page, m)
		}
		if !strings.Contains(body, "/static/style.css?v="+s.static["style.css"].hash) {
			t.Errorf("%s does not link the fingerprinted stylesheet", page)
		}
	}
}

func TestStaticRejectsUnknownFile(t *testing.T) {
	s := newTestServer(t, &config.Config{Password: "pw"})
	if w := getStatic(t, s, "/static/nope.js"); w.Code != http.StatusNotFound {
		t.Errorf("got %d, want 404", w.Code)
	}
}
