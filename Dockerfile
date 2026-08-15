# The Alpine image: the default build, and the one to run when you want a shell
# in the container. Dockerfile.distroless builds the smaller, shell-less variant
# from the same source.
#
# The builder stage below is duplicated in that file. Keep the two identical:
# the images are only interchangeable because they ship the same binary, and
# tests/image-parity.sh asserts that by comparing checksums.

# The sync server is the official Rust binary, taken from an unofficial rebuild.
# Pinned by manifest-list digest (tag 26.08.1, matching the anki wheel it
# replaced): the tag tracks upstream Anki automatically, so an unpinned :latest
# would move the sync protocol version under us. The digest is the multi-arch
# index, not a per-arch one, so arm64 still resolves.
FROM afrima/anki-sync-server@sha256:20f738c78fa5fc1ace943c1f8a7ed47c1a1a12cd755177dc0e02f9300e137caa AS syncsrv

# CGO is off so the binary depends on no libc, which is what lets the identical
# file run on Alpine and on a distroless base.
FROM golang:1.26-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd/ ./cmd/
COPY internal/ ./internal/
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/dashboard ./cmd/dashboard

FROM alpine:3.20

# Two packages left. ca-certificates verifies TLS to an OIDC provider and to S3;
# a static Go binary carries no roots of its own. tzdata is for the sync server,
# which reads the system zone — the dashboard compiles its own tzdata in.
#
# Gone: tini, because the Go binary is PID 1 and forwards signals itself;
# openssl and curl, which existed for the shell S3 signer; crond, which
# scheduled the shell backup script.
RUN apk add --no-cache \
        ca-certificates \
        tzdata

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

VOLUME ["/data", "/backups"]
EXPOSE 8080 5000

# No shell involved: the binary probes its own /healthz, which needs no
# credential precisely so this stays a single exec.
HEALTHCHECK --interval=30s --timeout=5s --retries=3 \
    CMD ["/usr/local/bin/dashboard", "-healthcheck"]

ENTRYPOINT ["/usr/local/bin/dashboard"]
