# The sync server is the official Rust binary, taken from an unofficial rebuild.
# Pinned by manifest-list digest (tag 26.08.1, matching the anki wheel it
# replaced): the tag tracks upstream Anki automatically, so an unpinned :latest
# would move the sync protocol version under us. The digest is the multi-arch
# index, not a per-arch one, so arm64 still resolves.
FROM afrima/anki-sync-server@sha256:20f738c78fa5fc1ace943c1f8a7ed47c1a1a12cd755177dc0e02f9300e137caa AS syncsrv

# The dashboard is a single static binary: it renders the pages and reads the
# collections itself. CGO is off so it depends on no libc, which is what lets
# the same binary run on Alpine and on a distroless base later.
FROM golang:1.26-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd/ ./cmd/
COPY internal/ ./internal/
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/dashboard ./cmd/dashboard

FROM alpine:3.20

# All that is left is tini, to reap and forward signals, tzdata for the sync
# server's sense of local time, and the CA bundle — needed to verify TLS to an
# OIDC provider and to S3, since a static Go binary carries no roots of its own.
#
# Gone with this stage: openssl and curl, which existed only for the shell S3
# signer, and crond, which scheduled the shell backup script. The binary now
# owns the schedule, the archives, retention and the offsite upload.
RUN apk add --no-cache \
        ca-certificates \
        tzdata \
        tini

COPY --from=syncsrv /anki-sync-server /usr/local/bin/anki-sync-server
COPY --from=build /out/dashboard /usr/local/bin/dashboard

# The sync binary has no --version flag (unknown args are ignored and it just
# starts), so the dashboard reads the version from here. Bump it with the
# digest above.
ENV ANKI_SERVER_VERSION=26.08.1 \
    SYNC_BASE=/data \
    SYNC_HOST=0.0.0.0 \
    SYNC_PORT=8080 \
    DASHBOARD_PORT=5000 \
    BACKUP_DIR=/backups \
    BACKUP_KEEP_DAYS=14 \
    BACKUP_CRON="0 3 * * *" \
    TZ=UTC

WORKDIR /app
COPY entrypoint.sh /app/entrypoint.sh

RUN chmod +x /app/entrypoint.sh

VOLUME ["/data", "/backups"]
EXPOSE 8080 5000

# No shell involved: the binary probes its own /healthz, which needs no
# credential precisely so this stays a single exec.
HEALTHCHECK --interval=30s --timeout=5s --retries=3 \
    CMD ["/usr/local/bin/dashboard", "-healthcheck"]

ENTRYPOINT ["/sbin/tini", "--"]
CMD ["/app/entrypoint.sh"]
