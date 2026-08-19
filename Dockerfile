# The Alpine image: the default build, and the one with a shell in it.
# Dockerfile.distroless builds the shell-less variant from the same source, and
# duplicates the builder stage below — keep the two identical, or the images
# stop shipping the same binary. tests/image-parity.sh checks that.

# Our own build of the sync server, from cba44/anki-sync-server. Unpinned, so
# the same commit will not always produce the same image; the daily workflow
# rebuilds when it moves.
FROM ghcr.io/cba44/anki-sync-server:latest AS syncsrv

# CGO off: no libc dependency, so the identical binary runs on both bases.
FROM golang:1.26-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd/ ./cmd/
COPY internal/ ./internal/
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/dashboard ./cmd/dashboard

FROM alpine:3.20

# ca-certificates for TLS to an OIDC provider and to S3; tzdata for the sync
# server, which reads the system zone. Nothing else is left.
RUN apk add --no-cache \
        ca-certificates \
        tzdata

COPY --from=syncsrv /anki-sync-server /usr/local/bin/anki-sync-server
COPY --from=build /out/dashboard /usr/local/bin/dashboard

# The sync binary has no --version flag, so the dashboard reports what it is
# told. Set by .github/workflows/build.yml from the registry; a local build
# without it says so rather than guessing.
ARG ANKI_SERVER_VERSION="latest (unpinned)"

ENV ANKI_SERVER_VERSION=${ANKI_SERVER_VERSION} \
    SYNC_BASE=/data \
    SYNC_HOST=0.0.0.0 \
    SYNC_PORT=8080 \
    DASHBOARD_PORT=5000 \
    BACKUP_DIR=/backups \
    BACKUP_KEEP_DAYS=14 \
    BACKUP_CRON="0 3 * * *" \
    TZ=UTC

# How the daily workflow tells whether upstream has moved, without repo state.
ARG BASE_DIGEST=unknown
LABEL org.opencontainers.image.base.name="ghcr.io/cba44/anki-sync-server:latest" \
      org.opencontainers.image.base.digest="${BASE_DIGEST}"

VOLUME ["/data", "/backups"]
EXPOSE 8080 5000

# /healthz needs no credential precisely so this can stay a single exec.
HEALTHCHECK --interval=30s --timeout=5s --retries=3 \
    CMD ["/usr/local/bin/dashboard", "-healthcheck"]

ENTRYPOINT ["/usr/local/bin/dashboard"]
