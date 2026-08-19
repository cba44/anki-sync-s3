package envfile

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeSecret(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestValueComesFromTheFile(t *testing.T) {
	// The trailing newline is what `echo secret > file` leaves behind, and a
	// password with one appended silently fails to match.
	t.Setenv("DASHBOARD_PASSWORD_FILE", writeSecret(t, "hunter2\n"))
	if err := Expand(); err != nil {
		t.Fatal(err)
	}
	if got := os.Getenv("DASHBOARD_PASSWORD"); got != "hunter2" {
		t.Errorf("DASHBOARD_PASSWORD = %q, want %q", got, "hunter2")
	}
}

// Spaces inside a secret are part of it; only the trailing newline goes.
func TestInnerWhitespaceSurvives(t *testing.T) {
	t.Setenv("OIDC_CLIENT_SECRET_FILE", writeSecret(t, " a b \n"))
	if err := Expand(); err != nil {
		t.Fatal(err)
	}
	if got := os.Getenv("OIDC_CLIENT_SECRET"); got != " a b " {
		t.Errorf("OIDC_CLIENT_SECRET = %q, want %q", got, " a b ")
	}
}

func TestBothFormsSetIsFatal(t *testing.T) {
	t.Setenv("DASHBOARD_PASSWORD", "typed-in-the-env")
	t.Setenv("DASHBOARD_PASSWORD_FILE", writeSecret(t, "in-a-file"))

	err := Expand()
	if err == nil {
		t.Fatal("both forms were accepted; one of them would have been silently ignored")
	}
	for _, want := range []string{"DASHBOARD_PASSWORD", "DASHBOARD_PASSWORD_FILE"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the error does not name %s: %v", want, err)
		}
	}
}

func TestMissingFileIsFatal(t *testing.T) {
	t.Setenv("AWS_SECRET_ACCESS_KEY_FILE", filepath.Join(t.TempDir(), "not-there"))
	if err := Expand(); err == nil {
		t.Fatal("an unreadable secret file was ignored; the server would start unable to reach S3 and not say why")
	}
}

// The sync server reads SYNC_USER1 itself and has no file support, so expanding
// into our own environment is what carries it across to the child.
func TestSyncUserReachesTheEnvironment(t *testing.T) {
	t.Setenv("SYNC_USER1_FILE", writeSecret(t, "alice:pw\n"))
	if err := Expand(); err != nil {
		t.Fatal(err)
	}
	if got := os.Getenv("SYNC_USER1"); got != "alice:pw" {
		t.Errorf("SYNC_USER1 = %q, want %q", got, "alice:pw")
	}
}

// A bare _FILE, or an empty one, is not a setting.
func TestOddNamesAreIgnored(t *testing.T) {
	t.Setenv("_FILE", "/dev/null")
	t.Setenv("SOMETHING_FILE", "")
	if err := Expand(); err != nil {
		t.Fatalf("Expand tripped over a variable it should have skipped: %v", err)
	}
}

// The environment is not ours alone. distroless/static sets
// SSL_CERT_FILE=/etc/ssl/certs/ca-certificates.crt, and expanding it set
// SSL_CERT to the whole CA bundle — enough to push the environment past the
// exec limit, so the sync server failed to start with "argument list too long".
func TestUnrelatedFileVariablesAreLeftAlone(t *testing.T) {
	bundle := writeSecret(t, strings.Repeat("-----BEGIN CERTIFICATE-----\n", 5000))
	t.Setenv("SSL_CERT_FILE", bundle)

	if err := Expand(); err != nil {
		t.Fatalf("Expand failed on a variable belonging to something else: %v", err)
	}
	if got := os.Getenv("SSL_CERT"); got != "" {
		t.Errorf("SSL_CERT was set from SSL_CERT_FILE (%d bytes); only this app's own settings should expand", len(got))
	}
	if os.Getenv("SSL_CERT_FILE") != bundle {
		t.Error("SSL_CERT_FILE itself was disturbed")
	}
}

// Every family the application actually reads must still expand.
func TestEveryOwnedPrefixExpands(t *testing.T) {
	for _, key := range []string{
		"SYNC_USER2", "DASHBOARD_SECRET", "OIDC_CLIENT_SECRET",
		"S3_BUCKET", "AWS_SESSION_TOKEN", "BACKUP_CRON",
	} {
		t.Run(key, func(t *testing.T) {
			// Expand sets real environment variables, and those outlive the
			// test that caused them: clear the base first, or a value left by
			// an earlier case looks like a conflicting setting here.
			t.Setenv(key, "")
			t.Setenv(key+"_FILE", writeSecret(t, "value-from-file\n"))
			if err := Expand(); err != nil {
				t.Fatal(err)
			}
			if got := os.Getenv(key); got != "value-from-file" {
				t.Errorf("%s = %q, want it read from the file", key, got)
			}
		})
	}
}
