# Container file access that does not require a shell inside the container.
#
# Both suites must run against both images, and the distroless one has no sh,
# no cat, no ls and no test. `docker cp` needs none of them: it streams a tar
# over the daemon socket, so every read, write and existence check below works
# on an image containing nothing but two binaries.
#
# Sourced, not executed:  . tests/container.sh

# cread <container> <path> — the file's contents on stdout.
cread() { docker cp "$1:$2" - 2>/dev/null | tar -xO 2>/dev/null; }

# cexists <container> <path> — true if the path exists.
cexists() { docker cp "$1:$2" - >/dev/null 2>&1; }

# clist <container> <dir> — one entry per line, as tar reports them
# ("backups/anki-backup-….tar.gz").
clist() { docker cp "$1:$2" - 2>/dev/null | tar -t 2>/dev/null; }

# cnames <container> <dir> — bare filenames, directory entry dropped.
cnames() { clist "$1" "$2" | sed 's|^[^/]*/||' | grep -v '^$'; }

# cput <container> <local-path> <dest-dir> — copies a file or directory in,
# creating the destination as docker cp does.
cput() { docker cp "$2" "$1:$3" >/dev/null; }

# cvalue <container> <path> — file contents with trailing newlines and any CR
# stripped, for comparing against a literal.
cvalue() { cread "$1" "$2" | tr -d '\r\n'; }
