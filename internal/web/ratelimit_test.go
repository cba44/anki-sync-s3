package web

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"anki-sync/internal/config"
)

// One password, no lockout, and an attacker has as many guesses as they have
// patience for. These tests are what says that is no longer true.

func TestLoginLocksOutAfterRepeatedFailures(t *testing.T) {
	s := newTestServer(t, &config.Config{Password: "hunter2"})

	for i := 1; i <= loginMaxFailures-1; i++ {
		rec := attemptLogin(t, s, "wrong", "10.0.0.1:5000")
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d: got %d, want 401", i, rec.Code)
		}
	}

	rec := attemptLogin(t, s, "wrong", "10.0.0.1:5001")
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("attempt %d: got %d, want 429", loginMaxFailures, rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "Too many failed attempts") {
		t.Error("the page does not say why it refused")
	}

	// The lockout must hold even against the correct password: otherwise the
	// counter is a speed bump rather than a limit.
	rec = attemptLogin(t, s, "hunter2", "10.0.0.1:5002")
	if rec.Code != http.StatusTooManyRequests {
		t.Errorf("after lockout the right password returned %d; the lockout is not enforced", rec.Code)
	}
	if _, ok := sessionSubject(t, rec.Result()); ok {
		t.Error("a session was issued to a locked-out client")
	}
}

// A different address must be unaffected: one clumsy phone should not lock the
// household out.
func TestLockoutIsPerClient(t *testing.T) {
	s := newTestServer(t, &config.Config{Password: "hunter2"})

	for i := 0; i < loginMaxFailures; i++ {
		attemptLogin(t, s, "wrong", "10.0.0.1:5000")
	}
	rec := attemptLogin(t, s, "hunter2", "10.0.0.2:5000")
	if rec.Code != http.StatusSeeOther {
		t.Errorf("second client got %d, want 303 — the lockout leaked across addresses", rec.Code)
	}
}

// Getting it right clears the slate, so four typos on Monday do not count
// towards a lockout on Friday.
func TestSuccessResetsTheCounter(t *testing.T) {
	s := newTestServer(t, &config.Config{Password: "hunter2"})

	for i := 0; i < loginMaxFailures-1; i++ {
		attemptLogin(t, s, "wrong", "10.0.0.3:5000")
	}
	if rec := attemptLogin(t, s, "hunter2", "10.0.0.3:5000"); rec.Code != http.StatusSeeOther {
		t.Fatalf("correct password got %d, want 303", rec.Code)
	}
	for i := 0; i < loginMaxFailures-1; i++ {
		rec := attemptLogin(t, s, "wrong", "10.0.0.3:5000")
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("failure %d after a success got %d; the counter did not reset", i+1, rec.Code)
		}
	}
}

// The window is extended by each failure, so a patient attacker cannot outwait
// it while still guessing.
func TestEachFailureExtendsTheWindow(t *testing.T) {
	l := newLimiter(3, 50*time.Millisecond)
	for i := 0; i < 3; i++ {
		l.fail("client")
		time.Sleep(20 * time.Millisecond)
	}
	if locked, _ := l.blocked("client"); !locked {
		t.Error("failures spread across the window did not lock out")
	}
}

func TestLockoutExpires(t *testing.T) {
	l := newLimiter(2, 30*time.Millisecond)
	l.fail("client")
	l.fail("client")
	if locked, _ := l.blocked("client"); !locked {
		t.Fatal("did not lock out")
	}
	time.Sleep(60 * time.Millisecond)
	if locked, _ := l.blocked("client"); locked {
		t.Error("the lockout never expires; an operator who locked themselves out would have to restart the container")
	}
}

// An attacker cycling source addresses must not be able to grow the map without
// bound.
func TestExpiredEntriesAreCollected(t *testing.T) {
	l := newLimiter(5, time.Millisecond)
	for i := 0; i < 2000; i++ {
		l.fail(string(rune(i)))
	}
	time.Sleep(5 * time.Millisecond)
	l.fail("one-more")

	l.mu.Lock()
	size := len(l.entries)
	l.mu.Unlock()
	if size > 1024 {
		t.Errorf("limiter holds %d entries; expired ones are not being collected", size)
	}
}

func attemptLogin(t *testing.T, s *Server, password, remoteAddr string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader("password="+password))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.RemoteAddr = remoteAddr
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	return rec
}
