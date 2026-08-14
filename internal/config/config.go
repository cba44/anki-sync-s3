// Package config reads the container's environment once, at startup.
//
// The same variable names the shell version used, so an existing .env keeps
// working unchanged. There is no username to configure — the login asks for a
// password only — and no auth-mode switch: what is configured determines the
// behaviour.
package config

import (
	"crypto/rand"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

type Config struct {
	SyncBase  string
	BackupDir string
	BackupLog string

	SyncHost      string
	SyncPort      int
	DashboardPort int

	// Password is empty when no password is configured. That is a supported
	// state: the dashboard still serves its views, but the actions refuse,
	// because in that mode anyone who can reach the port is "logged in".
	Password string
	// Secret signs session cookies. Unset means a fresh random value per boot,
	// so a restart invalidates every session.
	Secret            []byte
	SecretIsEphemeral bool
	SessionMaxAge     time.Duration

	// OIDC turns the login into a redirect to a provider. Enabling it disables
	// the password entirely rather than offering both: a dashboard whose
	// strongest gate can be bypassed by a password someone forgot in .env is
	// not gated by the provider at all.
	OIDCEnable       bool
	OIDCIssuer       string
	OIDCClientID     string
	OIDCClientSecret string
	// OIDCRedirectURL is never inferred. Behind a reverse proxy the app cannot
	// know its own public URL, and a wrong guess surfaces at the provider as a
	// redirect mismatch, which is miserable to debug from this side.
	OIDCRedirectURL string
	OIDCScopes      []string
	OIDCButtonLabel string

	BackupCron string
	// BackupKeepDays is an age, not a count. The old BACKUP_KEEP kept the N
	// newest files, so pressing Create backup a few times silently shortened
	// the history it protected.
	BackupKeepDays int
	Location       *time.Location
	MaxUploadMB    int64
	S3Bucket       string

	Version   string
	StartedAt time.Time
}

func env(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

func envInt(key string, def int) int {
	if v, err := strconv.Atoi(env(key, "")); err == nil {
		return v
	}
	return def
}

// envBool accepts what an operator is likely to type. Anything unrecognised is
// false, since the safe reading of a typo in an auth switch is "not enabled".
func envBool(key string) bool {
	switch strings.ToLower(env(key, "")) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// FromEnv never fails on a missing optional value; the zero states are all
// meaningful. It only errors when something is set but unusable.
func FromEnv() (*Config, error) {
	c := &Config{
		SyncBase:       env("SYNC_BASE", "/data"),
		BackupDir:      env("BACKUP_DIR", "/backups"),
		BackupLog:      env("BACKUP_LOG", "/var/log/anki-backup.log"),
		SyncHost:       env("SYNC_HOST", "0.0.0.0"),
		SyncPort:       envInt("SYNC_PORT", 8080),
		DashboardPort:  envInt("DASHBOARD_PORT", 5000),
		Password:       os.Getenv("DASHBOARD_PASSWORD"),
		SessionMaxAge:  30 * 24 * time.Hour,
		BackupCron:     env("BACKUP_CRON", "0 3 * * *"),
		BackupKeepDays: envInt("BACKUP_KEEP_DAYS", 14),
		MaxUploadMB:    int64(envInt("MAX_UPLOAD_MB", 100)),
		S3Bucket:       env("S3_BUCKET", ""),
		// The sync server binary has no --version flag: it ignores unknown
		// arguments and starts serving. The Dockerfile records what it pinned.
		Version:   env("ANKI_SERVER_VERSION", "unknown"),
		StartedAt: time.Now(),
	}

	c.OIDCEnable = envBool("OIDC_ENABLE")
	c.OIDCIssuer = strings.TrimSuffix(env("OIDC_ISSUER", ""), "/")
	c.OIDCClientID = env("OIDC_CLIENT_ID", "")
	c.OIDCClientSecret = os.Getenv("OIDC_CLIENT_SECRET")
	c.OIDCRedirectURL = env("OIDC_REDIRECT_URL", "")
	c.OIDCScopes = strings.Fields(env("OIDC_SCOPES", "openid profile email"))
	c.OIDCButtonLabel = env("OIDC_BUTTON_LABEL", "Sign in with SSO")

	if c.OIDCEnable {
		// A contradiction inside the file, so it is fatal: every missing name is
		// listed at once, because discovering them one restart at a time is the
		// slowest possible way to fix a five-line block.
		var missing []string
		for _, v := range []struct {
			key, val string
		}{
			{"OIDC_ISSUER", c.OIDCIssuer},
			{"OIDC_CLIENT_ID", c.OIDCClientID},
			{"OIDC_CLIENT_SECRET", c.OIDCClientSecret},
			{"OIDC_REDIRECT_URL", c.OIDCRedirectURL},
		} {
			if strings.TrimSpace(v.val) == "" {
				missing = append(missing, v.key)
			}
		}
		if len(missing) > 0 {
			return nil, fmt.Errorf("OIDC_ENABLE is true but %s %s not set", strings.Join(missing, ", "),
				map[bool]string{true: "is", false: "are"}[len(missing) == 1])
		}
		// The provider itself is never contacted here. It may well boot after we
		// do, and a dashboard that refuses to start because someone else is slow
		// would take the sync server down with it.
	}

	if c.BackupKeepDays < 1 {
		return nil, fmt.Errorf("BACKUP_KEEP_DAYS must be at least 1, got %d", c.BackupKeepDays)
	}

	// The schedule fires in TZ, so the location has to be resolved once here
	// rather than left to the process default.
	loc, err := time.LoadLocation(env("TZ", "UTC"))
	if err != nil {
		return nil, fmt.Errorf("TZ=%q is not a known time zone: %w", env("TZ", "UTC"), err)
	}
	c.Location = loc

	if s := env("DASHBOARD_SECRET", ""); s != "" {
		c.Secret = []byte(s)
	} else {
		c.Secret = make([]byte, 32)
		if _, err := rand.Read(c.Secret); err != nil {
			return nil, fmt.Errorf("generating session secret: %w", err)
		}
		c.SecretIsEphemeral = true
	}

	return c, nil
}

// AuthEnabled reports whether anything gates the dashboard. When false the
// views are readable by anyone who can reach the port, and the actions refuse.
// Read-only follows from no auth at all, not from an absent password: signing
// in through a provider enables the actions, or you would have an SSO login you
// can pass but cannot use.
func (c *Config) AuthEnabled() bool { return c.Password != "" || c.OIDCEnable }

// PasswordLoginEnabled reports whether the login form should accept a password.
// Enabling OIDC refuses it rather than hiding it, so a form posted from a
// cached page cannot get in either.
func (c *Config) PasswordLoginEnabled() bool { return c.Password != "" && !c.OIDCEnable }
