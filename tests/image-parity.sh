#!/usr/bin/env bash
# Assert the two images ship the same dashboard binary.
#
# Dockerfile and Dockerfile.distroless each carry their own copy of the builder
# stage, because they are separate files. Two copies can drift — a different Go
# version, a lost -trimpath, an -ldflags change made in one and not the other —
# and the result would be two images that merely look interchangeable. Nothing
# else in either suite would notice: both would still pass, separately, while
# the claim that they run the same code quietly became false.
#
#   tests/image-parity.sh
set -uo pipefail
export MSYS_NO_PATHCONV=1

cd "$(dirname "$0")/.."

ALPINE=${ALPINE_IMAGE:-anki-sync-enhanced:latest}
DISTROLESS=${DISTROLESS_IMAGE:-anki-sync-enhanced:distroless}

TMP=$(mktemp -d)
if command -v cygpath >/dev/null 2>&1; then TMP=$(cygpath -m "$TMP"); fi
trap 'rm -rf "$TMP"; docker rm -f parity-a parity-d >/dev/null 2>&1' EXIT

pass=0; fail=0
ok()  { pass=$((pass+1)); printf '  PASS  %s\n' "$1"; }
bad() { fail=$((fail+1)); printf '  FAIL  %s\n       %s\n' "$1" "$2"; }

echo "== building both images =="
docker build -q -t "$ALPINE" . >/dev/null || { echo "alpine build failed" >&2; exit 2; }
docker build -q -f Dockerfile.distroless -t "$DISTROLESS" . >/dev/null || { echo "distroless build failed" >&2; exit 2; }

echo "== the dashboard binary must be byte-identical =="
docker create --name parity-a "$ALPINE" >/dev/null
docker create --name parity-d "$DISTROLESS" >/dev/null
docker cp parity-a:/usr/local/bin/dashboard "$TMP/alpine" >/dev/null
docker cp parity-d:/usr/local/bin/dashboard "$TMP/distroless" >/dev/null
docker rm -f parity-a parity-d >/dev/null 2>&1

a=$(sha256sum "$TMP/alpine" | cut -d' ' -f1)
d=$(sha256sum "$TMP/distroless" | cut -d' ' -f1)
if [ "$a" = "$d" ]; then
  ok "same dashboard binary in both images (${a:0:16}…)"
else
  bad "same dashboard binary in both images" "alpine=${a:0:16}… distroless=${d:0:16}… — the builder stages have drifted"
fi

echo "== the distroless image really has no shell =="
if docker run --rm --entrypoint /bin/sh "$DISTROLESS" -c 'echo hi' >/dev/null 2>&1; then
  bad "distroless has no shell" "/bin/sh ran"
else
  ok "distroless has no shell"
fi

echo "== both answer the healthcheck flag the same way =="
for spec in "alpine|$ALPINE" "distroless|$DISTROLESS"; do
  label=${spec%%|*}; image=${spec#*|}
  out=$(docker run --rm --entrypoint /usr/local/bin/dashboard "$image" -healthcheck 2>&1)
  case "$out" in
    *"dashboard unreachable"*) ok "$label: -healthcheck reports an unreachable dashboard" ;;
    *) bad "$label: -healthcheck" "unexpected output: $out" ;;
  esac
done

printf '\n%d passed, %d failed\n' "$pass" "$fail"
[ "$fail" -eq 0 ]
