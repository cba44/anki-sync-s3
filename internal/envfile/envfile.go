// Package envfile lets any setting be supplied from a file instead of from the
// environment, so secrets need not appear in `docker inspect` or a process
// listing: DASHBOARD_PASSWORD_FILE=/run/secrets/dash is read at startup and
// becomes DASHBOARD_PASSWORD.
//
// Expansion happens once, into this process's own environment, which is what
// makes it apply everywhere without every reader knowing about it — including
// to the sync server, which inherits our environment and has no file support of
// its own.
package envfile

import (
	"fmt"
	"os"
	"strings"
)

const suffix = "_FILE"

// Only settings this application owns are expanded. The convention is generic,
// but the environment is not ours alone: distroless images set SSL_CERT_FILE,
// and reading a CA bundle into SSL_CERT pushed the environment past the exec
// limit, so the sync server would not start at all. A name this app does not
// recognise belongs to something else.
var prefixes = []string{"SYNC_USER", "DASHBOARD_", "OIDC_", "S3_", "AWS_", "BACKUP_"}

func ours(base string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(base, p) {
			return true
		}
	}
	return false
}

// Expand reads every FOO_FILE in the environment and sets FOO from its
// contents. A trailing newline is dropped, since `echo secret > file` is how
// these are usually made; nothing else is trimmed, because a password may
// legitimately start or end with a space.
func Expand() error {
	for _, entry := range os.Environ() {
		key, path, _ := strings.Cut(entry, "=")
		if !strings.HasSuffix(key, suffix) || len(key) == len(suffix) {
			continue
		}
		path = strings.TrimSpace(path)
		if path == "" {
			continue
		}
		base := strings.TrimSuffix(key, suffix)
		if !ours(base) {
			continue
		}

		// Both forms set is a contradiction in the configuration: one of them
		// is being ignored, and guessing which would be the wrong kind of
		// helpful.
		if existing, ok := os.LookupEnv(base); ok && strings.TrimSpace(existing) != "" {
			return fmt.Errorf("%s and %s are both set; use one or the other", base, key)
		}

		data, err := os.ReadFile(path)
		if err != nil {
			return fmt.Errorf("reading %s: %w", key, err)
		}
		if err := os.Setenv(base, strings.TrimRight(string(data), "\r\n")); err != nil {
			return fmt.Errorf("setting %s: %w", base, err)
		}
	}
	return nil
}
