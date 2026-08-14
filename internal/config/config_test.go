package config

import (
	"strings"
	"testing"
)

// OIDC_ENABLE with a half-filled block is a contradiction inside .env, so it is
// fatal rather than a warning: it is deterministic, visible at once, and fixed
// in one edit. An unreachable provider is the opposite case and never reaches
// here, because nothing is contacted at startup.
func TestOIDCRequiresACompleteBlock(t *testing.T) {
	t.Setenv("OIDC_ENABLE", "true")
	t.Setenv("OIDC_ISSUER", "https://auth.example")

	_, err := FromEnv()
	if err == nil {
		t.Fatal("FromEnv accepted OIDC_ENABLE with no client ID, secret or redirect URL")
	}
	// All three at once: finding them one restart at a time is the slow way.
	for _, want := range []string{"OIDC_CLIENT_ID", "OIDC_CLIENT_SECRET", "OIDC_REDIRECT_URL"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error does not name %s: %v", want, err)
		}
	}
}

func TestOIDCCompleteBlockStarts(t *testing.T) {
	t.Setenv("OIDC_ENABLE", "true")
	t.Setenv("OIDC_ISSUER", "https://auth.example/")
	t.Setenv("OIDC_CLIENT_ID", "anki")
	t.Setenv("OIDC_CLIENT_SECRET", "shh")
	t.Setenv("OIDC_REDIRECT_URL", "https://dash.example/auth/oidc/callback")

	c, err := FromEnv()
	if err != nil {
		t.Fatalf("FromEnv: %v", err)
	}
	// A trailing slash on the issuer would fail discovery's issuer comparison
	// at the provider, which is a confusing way to learn about a typo.
	if c.OIDCIssuer != "https://auth.example" {
		t.Errorf("issuer = %q, want the trailing slash trimmed", c.OIDCIssuer)
	}
	if !c.AuthEnabled() {
		t.Error("OIDC alone should gate the dashboard, or the actions would refuse for a signed-in user")
	}
	if c.PasswordLoginEnabled() {
		t.Error("password login should be off with OIDC enabled")
	}
}

// The two rules that produce the whole matrix.
func TestAuthMatrix(t *testing.T) {
	cases := []struct {
		password        string
		oidc            bool
		wantAuth        bool
		wantPasswordFor bool
	}{
		{password: "", oidc: false, wantAuth: false, wantPasswordFor: false},
		{password: "pw", oidc: false, wantAuth: true, wantPasswordFor: true},
		{password: "pw", oidc: true, wantAuth: true, wantPasswordFor: false},
		{password: "", oidc: true, wantAuth: true, wantPasswordFor: false},
	}
	for _, tc := range cases {
		c := &Config{Password: tc.password, OIDCEnable: tc.oidc}
		if got := c.AuthEnabled(); got != tc.wantAuth {
			t.Errorf("password=%q oidc=%v: AuthEnabled = %v, want %v", tc.password, tc.oidc, got, tc.wantAuth)
		}
		if got := c.PasswordLoginEnabled(); got != tc.wantPasswordFor {
			t.Errorf("password=%q oidc=%v: PasswordLoginEnabled = %v, want %v", tc.password, tc.oidc, got, tc.wantPasswordFor)
		}
	}
}

func TestEnvBool(t *testing.T) {
	for in, want := range map[string]bool{
		"true": true, "TRUE": true, "1": true, "yes": true, "on": true,
		"false": false, "0": false, "": false, "maybe": false,
	} {
		t.Setenv("OIDC_ENABLE", in)
		if got := envBool("OIDC_ENABLE"); got != want {
			t.Errorf("envBool(%q) = %v, want %v", in, got, want)
		}
	}
}
