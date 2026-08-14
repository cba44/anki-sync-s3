#!/bin/sh
# POSIX sh, not bash: the image is Alpine, and busybox ash has no `wait -n`,
# no arrays and no pipefail.
#
# All this still does is start two processes and tie their lifetimes together.
# The dashboard binary owns the schedule, the backups, retention and the offsite
# upload, so there is no cron, no env-export file and no shell script left to
# invoke. This file goes away entirely in the next stage, when the binary
# becomes PID 1 and supervises the sync server itself.
set -eu

: "${SYNC_USER1:?SYNC_USER1 must be set (format user:pass)}"
mkdir -p "$SYNC_BASE" "$BACKUP_DIR"
touch /var/log/anki-backup.log

# The dashboard resolves TZ itself with tzdata compiled into the binary, but the
# sync server and any shell in here read the system zone, so set it anyway.
if [ -n "${TZ:-}" ]; then
  if [ -f "/usr/share/zoneinfo/${TZ}" ]; then
    ln -snf "/usr/share/zoneinfo/${TZ}" /etc/localtime
    echo "${TZ}" > /etc/timezone
    echo "Timezone set to ${TZ} ($(date))"
  else
    echo "WARNING: TZ='${TZ}' is not a known zone; staying on UTC." >&2
  fi
fi

# --- Dashboard ---------------------------------------------------------------
dashboard &
DASH_PID=$!

# --- Anki sync server --------------------------------------------------------
echo "Starting Anki sync server on ${SYNC_HOST}:${SYNC_PORT} (base=${SYNC_BASE})"
anki-sync-server &
SYNC_PID=$!

# term <exit-code>. Asked to stop, that is 0; a child dying on its own is a
# failure, and the container has to say so — a dashboard that refused to start
# over a contradiction in .env would otherwise look like a clean exit to
# `docker compose up` and to anything watching exit codes.
term() {
  kill -TERM "$SYNC_PID" "$DASH_PID" 2>/dev/null || true
  wait "$SYNC_PID" "$DASH_PID" 2>/dev/null || true
  exit "${1:-0}"
}
trap 'term 0' TERM INT

# If either dies, bring the container down. busybox ash has no `wait -n`, so
# poll instead — 5s is far below any restart backoff that would care.
while :; do
  kill -0 "$SYNC_PID" 2>/dev/null || { echo "sync server exited" >&2; break; }
  kill -0 "$DASH_PID" 2>/dev/null || { echo "dashboard exited" >&2; break; }
  sleep 5
done
term 1
