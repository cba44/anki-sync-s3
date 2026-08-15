#!/usr/bin/env bash
# Fire malicious archives at the dashboard's upload and restore endpoints and
# assert every one is refused.
#
# verify_archive() is the only thing standing between a crafted archive and
# `tar -xzf` over live sync data, and it was rewritten from Python's tarfile
# walk into shell scanning `tar -tvzf` output. This suite is what says that
# rewrite still holds.
#
# Runs entirely against a throwaway container with its own empty volumes.
# Needs: docker, curl. Nothing else on the host.
#
#   tests/rejection-suite.sh [--keep]
set -uo pipefail

# Git Bash rewrites arguments that look like Unix paths before handing them to
# native binaries, so /tmp/fixtures reaches docker as C:/msys64/tmp/fixtures and
# the fixtures land somewhere nothing else looks. No-op off Windows.
export MSYS_NO_PATHCONV=1

cd "$(dirname "$0")/.."

# Both images ship the same binary, so both must pass this. Override to point
# the suite at either one:
#   IMAGE=anki-sync-enhanced:distroless DOCKERFILE=Dockerfile.distroless tests/rejection-suite.sh
IMAGE=${IMAGE:-anki-sync-enhanced:latest}
DOCKERFILE=${DOCKERFILE:-Dockerfile}

# Nothing below runs a shell inside the container under test: the distroless
# image has none. See tests/container.sh.
. "$(dirname "$0")/container.sh"

NAME=anki-rejection-test
FIXTURES=anki-rejection-fixtures
PORT=5099
PASS=suitepass
# no basic auth any more; the suite signs in and keeps a cookie
BASE="http://localhost:${PORT}"
KEEP=${1:-}

TMP=$(mktemp -d)
# Body sink for curl. Not /dev/null: MSYS_NO_PATHCONV=1 stops Git Bash mapping
# that to NUL, and curl then fails with exit 23 whenever a response has a body.
# docker and curl are native binaries on Windows and cannot read an MSYS path
# like /tmp/tmp.XXXX — they resolve it against the current drive and fail, or
# worse, half-succeed. cygpath -m yields C:/style/with/forward/slashes, which
# bash, curl and docker all accept. No-op everywhere else.
if command -v cygpath >/dev/null 2>&1; then TMP=$(cygpath -m "$TMP"); fi

pass=0; fail=0

cleanup() {
  if [ "$KEEP" = "--keep" ]; then
    echo "containers '$NAME', 'anki-rejection-test-alt' and $TMP kept for inspection"
  else
    docker rm -f "$NAME" "$FIXTURES" anki-rejection-test-alt >/dev/null 2>&1 || true
    rm -rf "$TMP"
  fi
}
trap cleanup EXIT

ok()   { pass=$((pass+1)); printf '  PASS  %s\n' "$1"; }
bad()  { fail=$((fail+1)); printf '  FAIL  %s\n       %s\n' "$1" "$2"; }

echo "== building =="
docker build -q -f "$DOCKERFILE" -t "$IMAGE" . >/dev/null

echo "== starting throwaway container on :$PORT =="
mkdir -p "$TMP/fixtures"
docker rm -f "$NAME" >/dev/null 2>&1 || true
# No bind mounts on purpose. A host path has to be translated for the daemon
# (an MSYS path like /tmp/tmp.XXXX silently mounts as something the host cannot
# see), and a mount that half-works produces empty uploads that every rejection
# assertion then "passes". docker cp needs no translation and behaves the same
# on every platform.
docker run -d --name "$NAME" \
  -e SYNC_USER1=tester:testpass \
  -e DASHBOARD_PASSWORD="$PASS" \
  -e MAX_UPLOAD_MB=1 \
  -e BACKUP_CRON="0 3 * * *" \
  -p "${PORT}:5000" \
  "$IMAGE" >/dev/null

for _ in $(seq 30); do
  curl -sf -o "$TMP/discard" "$BASE/healthz" && break
  sleep 1
done

# The dashboard has a login page and a session cookie now, and every action
# form carries a CSRF token tied to that session. So the suite signs in, keeps
# the jar, and re-reads the token whenever it needs one.
JAR="$TMP/jar"
login() {
  rm -f "$JAR"
  curl -s -o "$TMP/discard" -c "$JAR" -d "password=${PASS}" -d "remember=1" "$BASE/login"
  if ! curl -sf -b "$JAR" -o "$TMP/discard" "$BASE/api/stats"; then
    echo "FATAL: could not sign in; every later assertion would be meaningless." >&2
    exit 2
  fi
}
csrf() {
  curl -s -b "$JAR" "$BASE/" | grep -o 'name="csrf" value="[^"]*"' | head -1 | sed 's/.*value="//; s/"$//'
}
login
echo "  signed in, CSRF token acquired"

# A rejected restore must extract nothing at all, so plant something to notice.
mkdir -p "$TMP/marker"
printf 'KEEP\n' > "$TMP/marker/keep.txt"
plant_marker() { cput "$NAME" "$TMP/marker" /data/; }
plant_marker

echo "== building fixtures in a helper container =="
# In a helper, not in the container under test: the fixtures are built by a
# shell script, and the image under test may have no shell. The helper is a
# plain alpine, so this is identical for both images.
docker rm -f "$FIXTURES" >/dev/null 2>&1 || true
docker create --name "$FIXTURES" alpine:3.20 sh /tmp/make-fixtures.sh /tmp/fixtures >/dev/null
docker cp tests/make-fixtures.sh "$FIXTURES:/tmp/make-fixtures.sh" >/dev/null
docker start -a "$FIXTURES" >/dev/null 2>&1
docker cp "$FIXTURES:/tmp/fixtures/." "$TMP/fixtures/" >/dev/null
docker rm -f "$FIXTURES" >/dev/null 2>&1 || true

# A fixture that did not make it to the host would upload as an empty body,
# which the endpoint rejects — and every rejection assertion would pass while
# testing nothing. Refuse to run rather than report a green suite.
for f in absolute dotdot nested-dotdot symlink hardlink fifo uncompressed random gzip-not-tar valid; do
  if [ ! -s "$TMP/fixtures/$f.tar.gz" ]; then
    echo "FATAL: fixture $f.tar.gz is missing or empty; the suite would report false passes." >&2
    exit 2
  fi
done
echo "  $(ls -1 "$TMP/fixtures" | wc -l) fixtures, all non-empty"

marker_intact() {
  [ "$(cvalue "$NAME" /data/marker/keep.txt)" = "KEEP" ]
}

# Actions redirect and carry their result in a one-shot flash cookie, so the
# outcome is read from the page that follows rather than from a JSON body.
# post_action <path> <curl args...> — echoes the flash text.
post_action() {
  local path="$1"; shift
  curl -s -b "$JAR" -c "$JAR" -o "$TMP/discard" "$BASE$path" "$@"
  curl -s -b "$JAR" -c "$JAR" "$BASE/" |
    grep -o '<div class="flash [^"]*">[^<]*' | head -1 | sed 's/.*">//'
}

# upload_fixture <file-on-host> <name-to-send>
upload_fixture() {
  post_action /actions/upload \
    -F "csrf=$(csrf)" -F "archive=@$1;filename=$2"
}

# reject_upload <fixture> <label>
reject_upload() {
  local msg
  msg=$(upload_fixture "$TMP/fixtures/$1" "up-$1")
  case "$msg" in
    Rejected*|Upload*|"No file received."*) ok "upload rejects $2" ;;
    Uploaded*) bad "upload rejects $2" "accepted it: $msg" ;;
    *) bad "upload rejects $2" "unexpected result: ${msg:-<no message>}" ;;
  esac
  if cexists "$NAME" "/backups/up-$1"; then
    bad "upload leaves nothing behind for $2" "up-$1 was stored"
  fi
  # A .part left behind would mean a rejected upload still consumed the volume.
  if cnames "$NAME" /backups | grep -q '^\.upload-'; then
    bad "upload leaves no .part for $2" "a partial file remains"
  fi
}

# reject_restore <fixture> <label> — placed straight into the backups directory,
# the way an archive dropped in by hand arrives, bypassing upload entirely.
reject_restore() {
  local msg
  docker cp "$TMP/fixtures/$1" "$NAME:/backups/res-$1" >/dev/null
  msg=$(post_action /actions/restore -d "csrf=$(csrf)" -d "name=res-$1")
  case "$msg" in
    "Refused to restore"*) ok "restore refuses $2" ;;
    Restored*) bad "restore refuses $2" "accepted it: $msg" ;;
    *) bad "restore refuses $2" "unexpected result: ${msg:-<no message>}" ;;
  esac
  if ! marker_intact; then
    bad "restore extracted nothing for $2" "marker file was clobbered"
    plant_marker
  fi
  # The rejected archive is left where it landed. Deleting it would need a shell
  # in the container, and each fixture uses its own name, so nothing collides —
  # they simply sit in the listing, which is what a real dropped-in bad archive
  # would do too.
}

echo "== malicious archives =="
for spec in \
  "absolute.tar.gz|absolute member path" \
  "dotdot.tar.gz|../ escape" \
  "nested-dotdot.tar.gz|nested a/../../ escape" \
  "symlink.tar.gz|symlink escaping the tree" \
  "hardlink.tar.gz|hardlink escaping the tree" \
  "fifo.tar.gz|fifo member" \
  "uncompressed.tar.gz|uncompressed tar named .tar.gz" \
  "random.tar.gz|random bytes" \
  "gzip-not-tar.tar.gz|gzip that is not a tar"
do
  f=${spec%%|*}; label=${spec#*|}
  reject_upload "$f" "$label"
  reject_restore "$f" "$label"
done

echo "== transport-level rejections =="
# A filename carrying a path must never place a file outside BACKUP_DIR. Go's
# mime/multipart already applies filepath.Base before the handler sees the name,
# so this asserts the property that matters — nothing escaped — rather than a
# particular error message, which that stripping makes unreachable.
msg=$(upload_fixture "$TMP/fixtures/valid.tar.gz" "../escape.tar.gz")
if cexists "$NAME" /escape.tar.gz || cexists "$NAME" /data/escape.tar.gz; then
  bad "traversal in the filename escapes nothing" "a file landed outside /backups"
elif cexists "$NAME" /backups/escape.tar.gz; then
  ok "traversal in the filename escapes nothing (stored as a plain basename)"
else
  case "$msg" in "Upload must be"*) ok "traversal in the filename is refused" ;;
    *) bad "traversal in the filename" "${msg:-<no message>}" ;; esac
fi

head -c 2000000 /dev/urandom | gzip > "$TMP/big.tar.gz"
msg=$(upload_fixture "$TMP/big.tar.gz" "big.tar.gz")
case "$msg" in "Upload too large"*) ok "body over MAX_UPLOAD_MB" ;;
  *) bad "body over MAX_UPLOAD_MB" "${msg:-<no message>}" ;; esac

# No session: the browser is sent to the login page rather than acting.
code=$(curl -s -o "$TMP/discard" -w '%{http_code}' -X POST "$BASE/actions/upload")
[ "$code" = "303" ] && ok "action without a session redirects to login" \
  || bad "action without a session redirects to login" "got $code"

# A session but no CSRF token: refused outright.
code=$(curl -s -b "$JAR" -o "$TMP/discard" -w '%{http_code}' -X POST "$BASE/actions/backup")
[ "$code" = "403" ] && ok "action without a CSRF token" \
  || bad "action without a CSRF token" "got $code"

code=$(curl -s -b "$JAR" -o "$TMP/discard" -w '%{http_code}' -d "csrf=wrong" "$BASE/actions/backup")
[ "$code" = "403" ] && ok "action with a forged CSRF token" \
  || bad "action with a forged CSRF token" "got $code"

echo "== the control: a valid archive must still work =="
msg=$(upload_fixture "$TMP/fixtures/valid.tar.gz" "good.tar.gz")
case "$msg" in Uploaded*) ok "valid archive accepted" ;;
  *) bad "valid archive accepted" "${msg:-<no message>}" ;; esac

msg=$(upload_fixture "$TMP/fixtures/valid.tar.gz" "good.tar.gz")
case "$msg" in *"already exists"*) ok "duplicate name refused" ;;
  *) bad "duplicate name refused" "${msg:-<no message>}" ;; esac

code=$(curl -s -b "$JAR" -o "$TMP/discard" -w '%{http_code}' "$BASE/download?name=good.tar.gz")
[ "$code" = "200" ] && ok "uploaded archive downloads" || bad "uploaded archive downloads" "got $code"

msg=$(post_action /actions/restore -d "csrf=$(csrf)" -d "name=good.tar.gz")
case "$msg" in Restored*) ok "valid archive restores" ;;
  *) bad "valid archive restores" "${msg:-<no message>}" ;; esac

if [ "$(cvalue "$NAME" /data/alice/collection.anki2)" = "collection" ]; then
  ok "restored contents are on disk"
else
  bad "restored contents are on disk" "collection.anki2 missing or wrong"
fi

echo "== sign-in modes =="
# These need their own containers: the mode is fixed by the environment, and the
# environment is fixed when a container is created.
ALT=anki-rejection-test-alt
ALT_PORT=5098
ALT_BASE="http://localhost:${ALT_PORT}"

alt_stop() { docker rm -f "$ALT" >/dev/null 2>&1 || true; }
# alt_start <env args...> — boots a second throwaway container and waits for it.
alt_start() {
  alt_stop
  docker run -d --name "$ALT" -p "${ALT_PORT}:5000" "$@" "$IMAGE" >/dev/null
  for _ in $(seq 30); do
    curl -sf -o "$TMP/discard" "$ALT_BASE/healthz" && return 0
    sleep 1
  done
  return 1
}

# A half-filled OIDC block is a contradiction inside .env, so the binary must
# refuse to start and name everything that is missing — not boot into a
# dashboard nobody can sign in to.
# Foreground, so the exit code is this container's own. It takes a few seconds:
# the entrypoint notices the dashboard is gone on its next poll.
out=$(docker run --rm -e SYNC_USER1=tester:testpass \
  -e OIDC_ENABLE=true -e OIDC_ISSUER=https://auth.example "$IMAGE" 2>&1)
rc=$?
if [ "$rc" -eq 0 ]; then
  bad "incomplete OIDC config refuses to start" "the container started anyway"
elif echo "$out" | grep -q "OIDC_CLIENT_ID" && echo "$out" | grep -q "OIDC_REDIRECT_URL"; then
  ok "incomplete OIDC config refuses to start, naming what is missing"
else
  bad "incomplete OIDC config refuses to start" "exit $rc but the message named nothing: $out"
fi

# The issuer here does not exist and is never contacted at boot: start order
# must not matter, so a provider that is down or slow cannot keep the sync
# server from coming up.
if alt_start -e SYNC_USER1=tester:testpass \
    -e OIDC_ENABLE=true \
    -e OIDC_ISSUER=http://127.0.0.1:1 \
    -e OIDC_CLIENT_ID=anki \
    -e OIDC_CLIENT_SECRET=shh \
    -e OIDC_REDIRECT_URL="${ALT_BASE}/auth/oidc/callback"; then
  ok "OIDC container boots without contacting the provider"

  body=$(curl -s "$ALT_BASE/login")
  case "$body" in
    *'/auth/oidc/start'*) ok "login page offers the SSO button" ;;
    *) bad "login page offers the SSO button" "no link to /auth/oidc/start" ;;
  esac
  case "$body" in
    *'name="password"'*) bad "login page hides the password field" "the field is still there" ;;
    *) ok "login page hides the password field" ;;
  esac

  # Hidden is not enough: posted by hand, it must be refused.
  code=$(curl -s -o "$TMP/discard" -w '%{http_code}' -d "password=anything" "$ALT_BASE/login")
  [ "$code" = "403" ] && ok "password sign-in is refused with OIDC enabled" \
    || bad "password sign-in is refused with OIDC enabled" "got $code"

  # An unreachable provider leaves no way in — and must not fall open either.
  code=$(curl -s -o "$TMP/discard" -w '%{http_code}' "$ALT_BASE/")
  [ "$code" = "303" ] && ok "views stay gated when the provider is unreachable" \
    || bad "views stay gated when the provider is unreachable" "got $code"

  code=$(curl -s -o "$TMP/discard" -w '%{http_code}' "$ALT_BASE/auth/oidc/start")
  [ "$code" = "401" ] && ok "sign-in with an unreachable provider fails with an explanation" \
    || bad "sign-in with an unreachable provider fails with an explanation" "got $code"
else
  bad "OIDC container boots without contacting the provider" "it never became healthy"
fi

# Neither a password nor a provider: the documented open-but-inert mode.
if alt_start -e SYNC_USER1=tester:testpass; then
  code=$(curl -s -o "$TMP/discard" -w '%{http_code}' "$ALT_BASE/")
  [ "$code" = "200" ] && ok "with no auth configured the views are open" \
    || bad "with no auth configured the views are open" "got $code"

  code=$(curl -s -o "$TMP/discard" -w '%{http_code}' -X POST "$ALT_BASE/actions/backup")
  [ "$code" = "403" ] && ok "with no auth configured the actions refuse" \
    || bad "with no auth configured the actions refuse" "got $code"
else
  bad "container boots with no auth configured" "it never became healthy"
fi
alt_stop

printf '\n%d passed, %d failed\n' "$pass" "$fail"
[ "$fail" -eq 0 ]
