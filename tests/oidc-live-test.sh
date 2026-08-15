#!/usr/bin/env bash
# Sign in through a real OIDC provider, over the network, end to end.
#
# The Go tests cover the same flow against an in-process fake issuer, which
# proves the protocol but not that any of it survives a real network hop: DNS,
# a JWKS fetch from inside the container, a token exchange against a server
# nobody here wrote, and an issuer string that has to match on both sides. This
# suite covers that gap.
#
# It needs a mock OIDC provider supporting dynamic client registration, and
# skips cleanly when one is not running — so it is safe in any pipeline:
#
#   OIDC_MOCK_URL=http://localhost:9400 tests/oidc-live-test.sh
#   IMAGE=anki-sync-enhanced:distroless DOCKERFILE=Dockerfile.distroless \
#     tests/oidc-live-test.sh
#
# Verified against a uvicorn-based mock whose authorize page takes a `sub` field.
# The POST below is that provider's UI, not part of OIDC, so a different mock
# needs that one line changed.
set -uo pipefail
export MSYS_NO_PATHCONV=1

cd "$(dirname "$0")/.."
. "$(dirname "$0")/container.sh"

MOCK=${OIDC_MOCK_URL:-http://localhost:9400}
IMAGE=${IMAGE:-anki-sync-enhanced:latest}
DOCKERFILE=${DOCKERFILE:-Dockerfile}
NAME=anki-oidc-live
PORT=5091
BASE="http://localhost:${PORT}"
SUBJECT=alice

TMP=$(mktemp -d)
if command -v cygpath >/dev/null 2>&1; then TMP=$(cygpath -m "$TMP"); fi
trap 'docker rm -f "$NAME" >/dev/null 2>&1; rm -rf "$TMP"' EXIT

pass=0; fail=0
ok()  { pass=$((pass+1)); printf '  PASS  %s\n' "$1"; }
bad() { fail=$((fail+1)); printf '  FAIL  %s\n       %s\n' "$1" "$2"; }

if ! curl -s -m 5 -o "$TMP/disc" "${MOCK}/.well-known/openid-configuration"; then
  echo "SKIP: no OIDC provider at ${MOCK} (set OIDC_MOCK_URL to point elsewhere)"
  exit 0
fi

# The container cannot reach the provider on "localhost" — that is the container
# itself. Ask the provider what it calls itself when addressed the way the
# container will address it: a provider that derives its issuer from the Host
# header answers with the reachable name, and the two sides then agree.
HOSTPORT=${MOCK#*://}
CONTAINER_HOST="host.docker.internal:${HOSTPORT##*:}"
ISSUER=$(curl -s -m 5 -H "Host: ${CONTAINER_HOST}" "${MOCK}/.well-known/openid-configuration" |
         grep -o '"issuer": *"[^"]*"' | cut -d'"' -f4)
if [ "$ISSUER" != "http://${CONTAINER_HOST}" ]; then
  echo "SKIP: this provider reports a fixed issuer (${ISSUER:-none}), which a container cannot reach." >&2
  echo "      A provider whose issuer follows the Host header is needed, or one on a shared docker network." >&2
  exit 0
fi

echo "== registering a client on ${MOCK} =="
REG=$(curl -s -m 10 -X POST "${MOCK}/oauth2/clients" -H 'Content-Type: application/json' \
  -d "{\"client_name\":\"anki-dashboard-live-test\",\"redirect_uris\":[\"${BASE}/auth/oidc/callback\"],\"grant_types\":[\"authorization_code\"],\"response_types\":[\"code\"],\"token_endpoint_auth_method\":\"client_secret_basic\"}")
CID=$(echo "$REG" | grep -o '"client_id": *"[^"]*"' | cut -d'"' -f4)
CSEC=$(echo "$REG" | grep -o '"client_secret": *"[^"]*"' | cut -d'"' -f4)
if [ -z "$CID" ] || [ -z "$CSEC" ]; then
  echo "SKIP: the provider did not register a client (no dynamic registration?): $(echo "$REG" | head -c 200)"
  exit 0
fi
echo "  client ${CID:0:8}… registered"

echo "== building and starting the dashboard =="
docker build -q -f "$DOCKERFILE" -t "$IMAGE" . >/dev/null
docker rm -f "$NAME" >/dev/null 2>&1
docker run -d --name "$NAME" --add-host=host.docker.internal:host-gateway \
  -e SYNC_USER1=tester:testpass \
  -e OIDC_ENABLE=true \
  -e OIDC_ISSUER="$ISSUER" \
  -e OIDC_CLIENT_ID="$CID" \
  -e OIDC_CLIENT_SECRET="$CSEC" \
  -e OIDC_REDIRECT_URL="${BASE}/auth/oidc/callback" \
  -e OIDC_BUTTON_LABEL="Sign in with the test provider" \
  -p "${PORT}:5000" \
  "$IMAGE" >/dev/null

for _ in $(seq 30); do
  curl -s -m 2 -o "$TMP/hz" "$BASE/healthz" && break
  sleep 1
done
if ! grep -q sync_up "$TMP/hz" 2>/dev/null; then
  bad "container becomes healthy" "$(docker logs "$NAME" 2>&1 | tail -3)"
  printf '\n%d passed, %d failed\n' "$pass" "$fail"
  exit 1
fi

echo "== the flow =="
JAR="$TMP/jar"
# Discovery has not happened yet: the login page must render without it, or a
# provider that is slow to start would take the login page down with it.
if curl -s -b "$JAR" "$BASE/login" | grep -q '/auth/oidc/start'; then
  ok "login page offers SSO before the provider has been contacted"
else
  bad "login page offers SSO" "no link to /auth/oidc/start"
fi

AUTHZ=$(curl -s -o /dev/null -c "$JAR" -D- "${BASE}/auth/oidc/start?next=/system" |
        grep -i '^location:' | tail -1 | tr -d '\r' | sed 's/^[Ll]ocation: //')
case "$AUTHZ" in
  "${ISSUER}"*code_challenge*) ok "redirected to the provider with PKCE" ;;
  *) bad "redirected to the provider with PKCE" "${AUTHZ:-<no redirect>}" ;;
esac

# The provider's own consent UI. Everything after this is spec, not this mock.
CALLBACK=$(curl -s -m 10 -o /dev/null -D- -X POST "$AUTHZ" -d "sub=${SUBJECT}" |
           grep -i '^location:' | tail -1 | tr -d '\r' | sed 's/^[Ll]ocation: //')
case "$CALLBACK" in
  "${BASE}/auth/oidc/callback?"*code=*) ok "provider returned an authorization code" ;;
  *) bad "provider returned an authorization code" "${CALLBACK:-<no redirect>}" ;;
esac

HEADERS=$(curl -s -o /dev/null -b "$JAR" -c "$JAR" -D- "$CALLBACK")
case "$HEADERS" in
  *"303 See Other"*) ok "callback accepted the code and issued a session" ;;
  *) bad "callback accepted the code" "$(echo "$HEADERS" | head -1)" ;;
esac
case "$HEADERS" in
  *"Location: /system"*) ok "the pre-login path survived the round trip" ;;
  *) bad "the pre-login path survived" "$(echo "$HEADERS" | grep -i '^location:' | tr -d '\r')" ;;
esac

code=$(curl -s -o "$TMP/discard" -b "$JAR" -w '%{http_code}' "$BASE/api/stats")
[ "$code" = "200" ] && ok "the session works on a protected endpoint" \
  || bad "the session works on a protected endpoint" "got $code"

echo "== the actions know who signed in =="
CSRF=$(curl -s -b "$JAR" "$BASE/" | grep -o 'name="csrf" value="[^"]*"' | head -1 | sed 's/.*value="//; s/"$//')
curl -s -o "$TMP/discard" -b "$JAR" -c "$JAR" -d "csrf=$CSRF" "$BASE/actions/backup"
log=$(cread "$NAME" /var/log/anki-backup.log)
case "$log" in
  *"backup created:"*"by ${SUBJECT}"*) ok "the backup log names who took it" ;;
  *) bad "the backup log names who took it" "${log:-<empty>}" ;;
esac
# Named once, not "alice (alice)": some providers use the username as the sub.
if echo "$log" | grep -q "by ${SUBJECT} (${SUBJECT})"; then
  bad "the name is not repeated" "logged 'by ${SUBJECT} (${SUBJECT})'"
else
  ok "the name is not repeated"
fi

echo "== a forged callback is refused =="
code=$(curl -s -o "$TMP/discard" -b "$JAR" -w '%{http_code}' \
       "${BASE}/auth/oidc/callback?code=made-up&state=forged")
[ "$code" = "401" ] && ok "a callback with a bad state is refused" \
  || bad "a callback with a bad state is refused" "got $code"

printf '\n%d passed, %d failed\n' "$pass" "$fail"
[ "$fail" -eq 0 ]
