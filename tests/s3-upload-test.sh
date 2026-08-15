#!/usr/bin/env bash
# Prove the SigV4 signer against a real S3 implementation.
#
# Signing is unforgiving and fails as a flat 403 with no hint about which of the
# dozen inputs was wrong, so this drives a live MinIO rather than checking the
# signature against a fixture.
#
# Verification is independent: a minio/mc container lists the bucket, because a
# signer that confirms its own upload can be wrong twice.
#
#   tests/s3-upload-test.sh
set -uo pipefail
export MSYS_NO_PATHCONV=1

cd "$(dirname "$0")/.."

# Both images ship the same binary, so both must pass this. Override to point
# the suite at either one:
#   IMAGE=anki-sync-enhanced:distroless DOCKERFILE=Dockerfile.distroless tests/s3-upload-test.sh
IMAGE=${IMAGE:-anki-sync-enhanced:latest}
DOCKERFILE=${DOCKERFILE:-Dockerfile}

# Nothing below runs a shell inside the container under test: the distroless
# image has none. See tests/container.sh.
. "$(dirname "$0")/container.sh"

TMP=$(mktemp -d)
if command -v cygpath >/dev/null 2>&1; then TMP=$(cygpath -m "$TMP"); fi

NET=anki-s3-test-net
MINIO=anki-s3-test-minio
APP=anki-s3-test-app
BUCKET=anki-test
KEY=miniouser
SECRET=miniopassword123

pass=0; fail=0
ok()  { pass=$((pass+1)); printf '  PASS  %s\n' "$1"; }
bad() { fail=$((fail+1)); printf '  FAIL  %s\n       %s\n' "$1" "$2"; }

cleanup() {
  docker rm -f "$APP" "$MINIO" >/dev/null 2>&1
  docker network rm "$NET" >/dev/null 2>&1
  rm -rf "$TMP"
}
trap cleanup EXIT
cleanup

mc() {  # run an mc command against the test MinIO
  docker run --rm --network "$NET" --entrypoint sh minio/mc -c \
    "mc alias set t http://${MINIO}:9000 ${KEY} ${SECRET} >/dev/null 2>&1 && $1"
}

echo "== building =="
docker build -q -f "$DOCKERFILE" -t "$IMAGE" . >/dev/null

echo "== starting minio =="
docker network create "$NET" >/dev/null
docker run -d --name "$MINIO" --network "$NET" \
  -e MINIO_ROOT_USER="$KEY" -e MINIO_ROOT_PASSWORD="$SECRET" \
  minio/minio server /data >/dev/null

for _ in $(seq 40); do
  mc "mc ls t >/dev/null 2>&1" >/dev/null 2>&1 && break
  sleep 1
done
mc "mc mb -p t/${BUCKET}" >/dev/null 2>&1

echo "== starting sync container pointed at minio =="
docker run -d --name "$APP" --network "$NET" \
  -e SYNC_USER1=tester:testpass \
  -e DASHBOARD_PASSWORD=s3pass \
  -e BACKUP_CRON="0 3 * * *" \
  -e S3_BUCKET="$BUCKET" \
  -e S3_PREFIX=anki \
  -e S3_REGION=us-east-1 \
  -e S3_ENDPOINT_URL="http://${MINIO}:9000 " \
  -e AWS_ACCESS_KEY_ID="$KEY" \
  -e AWS_SECRET_ACCESS_KEY="$SECRET" \
  "$IMAGE" >/dev/null
sleep 8
mkdir -p "$TMP/alice"
printf 'collection\n' > "$TMP/alice/collection.anki2"
cput "$APP" "$TMP/alice" /data/

echo "== a real backup uploads =="
# Note the deliberate trailing space on S3_ENDPOINT_URL above: the live .env has
# one, and an untrimmed endpoint corrupts the signed Host header.
#
# Triggered through the binary's own flag rather than a shell script — that is
# what a container with no shell will have.
out=$(docker exec "$APP" /usr/local/bin/dashboard -backup 2>&1)
case "$out" in
  *"uploaded to s3://"*) ok "upload signed, sent and verified" ;;
  *) bad "upload signed, sent and verified" "$(echo "$out" | tail -2)" ;;
esac

echo "== independent verification via mc =="
listing=$(mc "mc ls -r t/${BUCKET}" 2>&1)
case "$listing" in
  *anki-backup-*.tar.gz*) ok "object present in the bucket" ;;
  *) bad "object present in the bucket" "$listing" ;;
esac

# Byte-for-byte, not just present. The remote side is checksummed by mc, which
# knows nothing about our signer — a mismatch here means what landed is not what
# was sent, however happily the upload reported success.
name=$(cnames "$APP" /backups | grep '\.tar\.gz$' | head -1)
# Streamed out and hashed on the host, because the image under test may carry no
# md5sum — or any other utility.
docker cp "$APP:/backups/$name" - 2>/dev/null | tar -xO > "$TMP/local.tar.gz"
local_md5=$(md5sum "$TMP/local.tar.gz" | cut -d' ' -f1)
remote_md5=$(mc "mc cat t/${BUCKET}/anki/${name} | md5sum | cut -d' ' -f1" 2>/dev/null | tail -1)
if [ "$local_md5" = "$remote_md5" ]; then
  ok "remote bytes match local"
else
  bad "remote bytes match local" "local=$local_md5 remote=$remote_md5"
fi

echo "== negatives =="
# Asserted on the message, not the exit code: a failed upload deliberately does
# not fail the run (see the next check), so demanding non-zero here would
# contradict the design rather than test it. What matters is that the server's
# own error code reaches the log instead of a bare 403.
out=$(docker exec -e AWS_SECRET_ACCESS_KEY=wrongsecret "$APP" \
      /usr/local/bin/dashboard -backup 2>&1)
case "$out" in
  *SignatureDoesNotMatch*) ok "bad secret reported with the server's own error code" ;;
  *"offsite upload failed"*) bad "bad secret reported precisely" "failed, but without naming SignatureDoesNotMatch: $(echo "$out" | tail -1)" ;;
  *) bad "bad secret reported" "no failure reported at all: $(echo "$out" | tail -1)" ;;
esac

out=$(docker exec -e S3_ENDPOINT_URL=http://nosuchhost:9000 "$APP" \
      /usr/local/bin/dashboard -backup 2>&1)
case "$out" in
  *"offsite upload failed"*) ok "unreachable endpoint fails cleanly" ;;
  *) bad "unreachable endpoint fails cleanly" "$(echo "$out" | tail -1)" ;;
esac

echo "== a failing upload must not fail the backup =="
before=$(cnames "$APP" /backups | grep -c '\.tar\.gz$')
if docker exec -e S3_ENDPOINT_URL=http://nosuchhost:9000 "$APP" \
     /usr/local/bin/dashboard -backup >/dev/null 2>&1; then
  after=$(cnames "$APP" /backups | grep -c '\.tar\.gz$')
  if [ "$after" -gt "$before" ]; then ok "backup still exits 0 and keeps the local archive"
  else bad "backup keeps the local archive" "count did not increase"; fi
else
  bad "backup still exits 0 when the upload fails" "the run returned non-zero"
fi

printf '\n%d passed, %d failed\n' "$pass" "$fail"
[ "$fail" -eq 0 ]
