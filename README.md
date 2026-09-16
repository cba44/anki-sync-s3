# Anki Sync Server with S3

A Docker image running the official Anki sync server, with scheduled backups and
a web dashboard. Two static binaries, and nothing else in the container.

> **Just want it running?** [GETTING-STARTED.md](GETTING-STARTED.md) is the same
> software explained for someone who does not want to read this file.

| Process | What it is |
|---|---|
| `dashboard` | PID 1: the web dashboard, the login, the backup schedule, and supervisor of the process below |
| `anki-sync-server` | the official Rust sync server, a static musl binary |

The dashboard renders each page as it is requested, reading the collections
directly, so there is no data file to keep fresh and nothing served from disk but
the stylesheet. The same binary owns the login and session cookies, the five
backup actions, the schedule, retention and the offsite upload — and, as PID 1,
the container's startup and signal handling.

## Two images

Both are built from this source tree and **ship the identical `dashboard`
binary** — `tests/image-parity.sh` asserts that by comparing checksums.

| | Alpine (default) | Distroless |
|---|---|---|
| Build | `docker build .` | `docker build -f Dockerfile.distroless .` |
| Base | `alpine:3.20` | the sync server's own distroless image |
| Size | larger | smaller |
| Shell | yes — `docker exec sh` works | none at all |
| Choose when | you want to poke around inside the container | you want the smallest attack surface |

The Alpine image is the default and a first-class target, not a stepping stone:
when something needs debugging, it is the one to run. The distroless image has
no shell, no package manager and no coreutils, so `docker exec` can only run the
two binaries it contains.

### Published tags

`.github/workflows/build.yml` builds both images for `linux/amd64` and
`linux/arm64` and pushes six tags — three shapes, twice:

| Tag | Moves? |
|---|---|
| `:latest` / `:latest-distroless` | yes, with every publish |
| `:26.09.2` / `:26.09.2-distroless` | yes — the sync server version, republished as this repo changes |
| `:26.09.2-<short-sha>` / `…-distroless` | **never** — pin this one, and roll back to it |

The version in those tags is resolved from the registry during the build, the
same value passed to `ANKI_SERVER_VERSION` and shown on the System page, so the
tag and the contents cannot disagree.

Publishing goes to GHCR always, using the built-in `GITHUB_TOKEN`, and to Docker
Hub as well when the `DOCKERHUB_USERNAME` and `DOCKERHUB_TOKEN` secrets exist —
without them the run still publishes to GHCR and says so. **The build never runs
on a push:** it is triggered by hand, or by the watcher below.

### Following the base image

`.github/workflows/watch-upstream.yml` runs at 03:00 UTC, after the sync server
repository has checked Anki at midnight. Since the Dockerfiles follow `:latest`,
there is nothing in the repo to bump — a rebuild *is* the update. The
only question is whether one is needed, and that answer lives in the images
themselves: each build stamps the base digest it used as
`org.opencontainers.image.base.digest`, and the watcher reads that label back
off the published `:latest` and compares it with upstream's current digest.
Different, or nothing published yet, means build. No repo state, no bot commits.

Nothing is wired between the two repositories, so there is no token to keep
alive; the cost is that a sync server build overrunning three hours means these
images ship a day late.

If you would rather approve each upgrade, remove the `schedule:` trigger — the
build workflow is manual anyway, so nothing else changes.

**Dashboard shows:** sync server status, version, uptime, storage split across
collections / media / backups, per-user detail (each `.anki2` with card count,
media size and file count, last sync), the backup list, container and resource
info, and the backup log with a client-side filter.

**Dashboard does:** create a backup, upload an archive, download, restore,
delete.

## Quick start

```bash
cp .env.example .env     # set SYNC_USER1 and DASHBOARD_PASSWORD at minimum
                         # .env.example.full lists every setting at its default
docker compose -f docker-compose.dev.yml up -d --build
```

That builds the Alpine image. For the distroless one, uncomment the
`dockerfile:` line in `docker-compose.dev.yml`, or build it directly:

```bash
docker build -f Dockerfile.distroless -t anki-sync-s3:latest .
```

Once the image exists, plain `docker compose up -d` runs it without a build
context.

- Point Anki clients at `http://<host>:8080/`
- Open the dashboard at `http://<host>:5000/` — it shows a login page asking for
  `DASHBOARD_PASSWORD`. There is no username.

> **`docker restart` does not re-read `.env`.** The environment is captured when
> the container is *created*, so after editing `.env` you need
> `docker compose up -d --force-recreate`. A restart alone leaves the old values
> in place, which shows up as a dashboard rejecting the password you just set.
>
> Also: duplicate keys in `.env` do not error — the **last** occurrence wins.

## Configuration

All via `.env`. Two starting points ship with the repo:

- **`.env.example`** — the short one. Everything a normal install sets, and
  nothing else. Start here.
- **`.env.example.full`** — every variable below, each at its default. Copy it
  if you would rather see the whole surface than look defaults up.

Neither carries explanations any more; this section is the reference.

| Variable | Purpose | Default |
|---|---|---|
| `SYNC_USER1..N` | sync users, `user:pass`; number them from 1 without gaps | — (required) |
| `TZ` | container timezone; the schedule fires in it | `UTC` |
| `SYNC_HOST` | sync server bind address | `0.0.0.0` |
| `SYNC_PORT` | sync server port | `8080` |
| `SYNC_BASE` | collection data directory | `/data` |
| `MAX_SYNC_PAYLOAD_MEGS` | per-request payload cap | `100` |
| `DASHBOARD_PASSWORD` | login password; also enables the actions | — |
| `DASHBOARD_PORT` | dashboard port | `5000` |
| `DASHBOARD_SECRET` | signs session cookies | random per boot |
| `OIDC_ENABLE` | sign in through a provider instead | `false` |
| `OIDC_ISSUER` | provider base URL | — |
| `OIDC_CLIENT_ID` | from the provider | — |
| `OIDC_CLIENT_SECRET` | from the provider | — |
| `OIDC_REDIRECT_URL` | must match the provider's registration exactly | — |
| `OIDC_SCOPES` | requested scopes | `openid profile email` |
| `OIDC_BUTTON_LABEL` | text on the sign-in button | `Sign in with SSO` |
| `BACKUP_DIR` | where archives are written | `/backups` |
| `BACKUP_CRON` | schedule, cron format (minute hour dom mon dow) | `0 3 * * *` |
| `BACKUP_KEEP_DAYS` | prune age for scheduled archives; the newest 7 are always kept | `14` |
| `BACKUP_LOG` | the log the dashboard displays | `/var/log/anki-backup.log` |
| `MAX_UPLOAD_MB` | cap on archives uploaded through the dashboard | `100` |
| `S3_BUCKET` | offsite target; empty keeps backups local-only | — |
| `S3_PREFIX` | key prefix | `anki` |
| `S3_REGION` | signing region | `us-east-1` |
| `S3_ENDPOINT_URL` | set for anything that is not AWS | — |
| `AWS_ACCESS_KEY_ID` | S3 credential | — |
| `AWS_SECRET_ACCESS_KEY` | S3 credential | — |
| `AWS_SESSION_TOKEN` | only for temporary credentials | — |
| `ANKI_SERVER_VERSION` | version the dashboard reports; set by the image | `26.09.2` |

Add users as `SYNC_USER2`, `SYNC_USER3` and so on. Both the sync server and the
dashboard stop at the first number that is not set, so leave no gaps — and do
not include an empty `SYNC_USER2=`, which the sync server rejects outright as a
malformed `user:pass`.

**Any setting can come from a file instead.** `DASHBOARD_PASSWORD_FILE=/run/secrets/dash`
is read at startup and becomes `DASHBOARD_PASSWORD`, so secrets stay out of
`docker inspect` and process listings. A trailing newline is stripped, since
that is what `echo secret > file` leaves. Setting both forms of the same name is
fatal — one would be silently ignored. This works for every variable, including
`SYNC_USER1`, which the sync server itself has no file support for.

`TZ` takes any tz database name — `Europe/Athens`, `Asia/Kolkata`. It sets the
container clock, so backups fire at local times and log timestamps read local.

Retention owns scheduled archives and nothing else. Scheduled archives older
than `BACKUP_KEEP_DAYS` are pruned, except that the newest 7 survive whatever
their age — without that floor a container left off for a month would delete its
whole history on the next backup. Manual backups, uploaded archives and
pre-restore snapshots are never pruned: each is a deliberate act by a person, and
removing one is a person's decision too. It also means a burst of manual backups
cannot fill the floor and let the entire scheduled history age out behind it.

When a bucket is configured, pruning a scheduled archive removes its offsite copy
in the same step, and the log line reports both halves. **Offsite is therefore no
longer a longer-lived tier by default** — the bucket follows `BACKUP_KEEP_DAYS`
for scheduled archives. Manual backups keep their offsite copies until someone
removes them from the dashboard.

Deleting a backup from the dashboard asks first, and where a bucket is
configured the confirmation offers to delete the offsite copy too. It is
unticked by default: that copy may be the last one, so removing it is a second
decision rather than a consequence of the first. If it cannot be removed — no
permission, an outage — the message says so and names the key, because the local
archive is gone by then and nothing in the dashboard will offer to remove the
remaining copy again.

Uploads need `s3:PutObject`. Deleting an offsite copy, from the dashboard or by
retention, additionally needs `s3:DeleteObject` and `s3:ListBucket` — the second
because the delete looks the object up first to report truthfully whether there
was one. Withhold either and nothing else changes: uploads keep working, and a
delete reports `AccessDenied` and leaves the object where it is.

S3 works with AWS, MinIO, Backblaze B2, Cloudflare R2 and Wasabi — set
`S3_ENDPOINT_URL` for anything that is not AWS. **Watch for trailing whitespace
on it.** The signer trims it, but an untrimmed endpoint corrupts both the URL and
the signed Host header, and the server reports that as a flat 403 with no
explanation.

## Auth

The dashboard has its own login page and a signed session cookie. It asks for a
password only: there is one account, so a username field would ask you to
remember something with exactly one possible value.

Auth is integrated, never in front of the app: there is no trusted-header or
proxy mode, so the dashboard's own login is not suppressed by putting Cloudflare
Access or similar ahead of it. What is configured determines the behaviour.

| `DASHBOARD_PASSWORD` | `OIDC_ENABLE` | Login offers | Views | Actions |
|---|---|---|---|---|
| unset | false | nothing | **open to anyone** | refuse with 403 |
| set | false | password | need a session | work |
| set | true | **SSO only** — the password is refused | need a session | work |
| unset | true | SSO only | need a session | work |

The first row exists so an unconfigured container still shows status rather than
failing to boot — but it serves the dashboard to anyone who can reach the port,
which is why the actions refuse. Set a password.

### Single sign-on

The dashboard speaks OIDC itself — Authorization Code with PKCE, the ID token
verified against the provider's JWKS — and issues the same session cookie the
password login issues. It discovers everything from
`<OIDC_ISSUER>/.well-known/openid-configuration`, so it works with tinyauth,
Authelia, Authentik, Keycloak or Google, and hard-codes nothing about any of
them. **Not GitHub**: that is plain OAuth2, with no discovery and no ID token.

| Variable | Purpose |
|---|---|
| `OIDC_ENABLE` | `true` turns SSO on and password sign-in off |
| `OIDC_ISSUER` | e.g. `https://auth.example.com` |
| `OIDC_CLIENT_ID` / `OIDC_CLIENT_SECRET` | from the provider |
| `OIDC_REDIRECT_URL` | must match the provider's registration exactly, e.g. `https://anki.example.com/auth/oidc/callback` |
| `OIDC_SCOPES` | default `openid profile email` |
| `OIDC_BUTTON_LABEL` | default `Sign in with SSO` |

Two things worth knowing before enabling it:

- **Enabling OIDC disables the password entirely** — not hidden, refused. A
  `DASHBOARD_PASSWORD` left in `.env` becomes dead config and is warned about at
  startup, because a forgotten password must not be a second way in.
- **There is no allowlist.** Anyone the issuer vouches for is admitted. That is
  right for a self-hosted provider holding only your accounts, and wrong for a
  public one, where everyone with an account there could sign in.

The redirect URL is never guessed: behind a reverse proxy the app cannot know
its own public URL, and a wrong guess surfaces at the provider as a redirect
mismatch that is miserable to debug from this side.

Missing configuration and an unreachable provider are treated differently on
purpose. `OIDC_ENABLE=true` with any of the issuer, client ID, secret or
redirect URL missing is a contradiction inside `.env`, so **the container
refuses to start** and names what is missing. A provider that is simply down is
someone else's problem and transient, so it **never blocks startup**: discovery
happens at the first sign-in attempt, and container start order does not matter.

**Locked out?** An issuer that is present but wrong passes the startup check and
fails at the first sign-in, leaving no way in — there is no fallback, by design.
Recovery is `OIDC_ENABLE=false` and `docker compose up -d --force-recreate`.
Syncing runs throughout; this only ever gates the dashboard, and `/healthz`
keeps answering.

All five actions taken through an SSO session are named in the backup log —
`restore anki-backup-scheduled-20260814-030000.tar.gz by alice (f81d4fae-…)`,
the readable claim with the provider's permanent subject beside it. When a
provider uses the username as the subject, it appears once rather than twice.
Password sessions have no user, so their lines are unchanged, as are those from
the schedule and from `dashboard -backup`.

**A provider behind a privately-issued certificate** fails discovery with
`x509: certificate signed by unknown authority`, because the image trusts public
CAs only. Mount your CA in beside them — Go reads every file in that directory,
so the public roots are kept:

```yaml
    volumes:
      - ./ca.crt:/etc/ssl/certs/local-ca.crt:ro
```

That works on both images. The certificate must also carry a `subjectAltName`
matching the issuer hostname; a Common Name alone has been ignored by Go since
1.15, and fails with a different, more confusing error.

Five failed password attempts from one address lock that address out for 15
minutes; a correct password clears the count. The address comes from the
connection and never from a header, so behind a reverse proxy every client looks
like the proxy and the limit becomes global. The counter lives in memory, so
restarting the container clears a lockout.

Sessions last 30 days when "Remember me" is ticked, and end with the browser
otherwise. They are signed with `DASHBOARD_SECRET`; leave it unset and a fresh
key is generated each boot, so a restart signs everyone out.

`/healthz` is the one unauthenticated endpoint. It reports liveness only —
`{"sync_up":true}`, no filenames or sizes — and the container healthcheck uses
it, which is why it carries no credential.

## Security notes

- Both ports speak plain HTTP. Keep them on your LAN, or put TLS in front via a
  reverse proxy or VPN. Do not expose `:8080` or `:5000` to the internet.
- The login is a lightweight gate, not a substitute for TLS: over plain HTTP the
  password and the session cookie both cross the network in the clear. If the
  dashboard needs to be reachable off-LAN, terminate TLS at a reverse proxy.
- The sync server keeps its own credentials (`SYNC_USER1..N`) and is never
  proxied or covered by dashboard auth. Anki clients cannot follow a login
  portal redirect.
- Backups are plain tarballs. Encrypt at the S3 side, or client-side, if the
  offsite target is not trusted.
- Uploaded and restored archives are validated: gzip magic bytes, then every
  member checked for absolute paths, `..` components, links escaping the tree,
  and device or fifo entries. See `tests/`.

## Backups

- **Scheduled:** the dashboard binary's own scheduler runs on `BACKUP_CRON` (in
  `TZ`), tars `SYNC_BASE`, prunes by `BACKUP_KEEP_DAYS`, and uploads offsite if
  `S3_BUCKET` is set. Output goes to `/backups` and `/var/log/anki-backup.log`.
- **Manual:** the dashboard's Create backup button runs the same code path, as
  does `docker exec <container> dashboard -backup`.
- **Upload:** to restore an archive kept elsewhere, upload it first — it lands
  in `BACKUP_DIR` and appears in the Restore picker. Must be `.tar.gz`, at most
  `MAX_UPLOAD_MB`, a plain filename, not already present, and it must pass
  validation.
- **Download:** served straight from the web root, behind the same auth, with
  range support so a large archive resumes.
- **Restore:** pick an archive and click Restore. A `pre-restore-*.tar.gz`
  snapshot is written first. **Restart the container afterwards** so the sync
  server reloads the restored data — the restore itself does not do it, because
  a bad archive would otherwise put the container into a restart loop.
- **Offsite:** the binary signs a SigV4 `PUT` with `crypto/hmac` and sends it
  itself. On success it compares the returned ETag against the file's MD5. A
  failed upload warns and keeps the local archive; it never fails the backup run.

Collections are snapshotted with SQLite's `VACUUM INTO` before archiving, so a
backup taken mid-sync holds a consistent database rather than a `.anki2` and a
`-wal` read moments apart. The `-wal` and `-shm` files are not archived at all:
a checkpointed copy does not need them. A database that cannot be snapshotted is
copied as-is with a warning, because an imperfect backup beats none.

The backup log is capped at 4 MB, oldest lines dropped first.

Archives are named `anki-backup-<origin>-<timestamp>.tar.gz`, where origin is
`manual` or `scheduled` — the filename is the only record of where an archive
came from, and it is what the dashboard's Kind column reads. Archives written
before origins existed, and any uploaded under a name of your own, show as
plain `backup`. Retention matches the `anki-backup-` prefix regardless, so it
treats them all alike; `pre-restore-*.tar.gz` snapshots keep their own prefix
and are never pruned.

The backup log lives inside the container, so it resets when the container is
recreated. The archives themselves are on the `/backups` volume and persist.

## Tests

```bash
go test ./internal/...           # archive validation, OIDC, config, supervision
bash tests/rejection-suite.sh    # archive validation and sign-in modes, 37 assertions
bash tests/s3-upload-test.sh     # SigV4 signer against a real MinIO
bash tests/image-parity.sh       # the two images ship the same binary
bash tests/oidc-live-test.sh     # a real sign-in through a real provider
```

`tests/oidc-live-test.sh` needs a mock OIDC provider with dynamic client
registration — `OIDC_MOCK_URL` defaults to `http://localhost:9400` — and skips
with exit 0 when none is running, so it is safe to run anywhere. It covers what
an in-process fake cannot: DNS, a JWKS fetch from inside the container, a token
exchange against software nobody here wrote, and an issuer string that has to
match on both sides of the container boundary.

Both shell suites default to the Alpine image and take an override to run
against the other — the gate is that they pass identically against both:

```bash
IMAGE=anki-sync-s3:distroless DOCKERFILE=Dockerfile.distroless \
  bash tests/rejection-suite.sh
```

They spin up their own throwaway containers and clean up after themselves;
neither touches a running deployment. `tests/rejection-suite.sh --keep` leaves
the container running for inspection.

Nothing in either suite runs a shell *inside* the container under test — the
distroless image has none, so file reads, writes and existence checks go through
`docker cp`, which needs nothing but the daemon. See `tests/container.sh`.

The rejection suite writes tar headers by hand, because tar refuses to *create*
the archives being tested — it strips leading `/` and `../`, which is exactly
the attack. It fires each one at both upload and restore, and asserts a marker
file in `SYNC_BASE` survives every rejected restore.

## Upgrading the sync server

Nothing to edit: both images build `FROM ghcr.io/cba44/anki-sync-server:latest`,
which [that repository](https://github.com/cba44/anki-sync-server) compiles from
Anki source when Anki releases. The daily workflow here rebuilds when it moves,
so upgrading is a rebuild.

The trade, taken deliberately: **the same commit does not always produce the
same image.** Build today and in a month and the sync protocol version inside
may differ, with nothing in the repo recording which one you got. The published
`:<version>-<sha>` tags are the way to pin a known build, and each image carries
the base digest it was built from as `org.opencontainers.image.base.digest` —
that label is also how the daily workflow decides whether a rebuild is needed.

The sync binary has no `--version` flag — it ignores unknown arguments and
starts serving — so the dashboard can only report what it is told. The workflow
resolves the version from the registry at build time and passes it as
`ANKI_SERVER_VERSION`, which is what the System page shows. A local
`docker build .` without that argument reports `latest (unpinned)` rather than
guessing:

```bash
docker build \
  --build-arg ANKI_SERVER_VERSION=26.09.2 \
  --build-arg BASE_DIGEST=sha256:… \
  -t anki-sync-s3:latest .
```

## Layout

```
Dockerfile              # alpine image: the default build
Dockerfile.distroless   # distroless image: same binary, no shell
docker-compose.yml      # run the built image
docker-compose.dev.yml  # build from source
cmd/dashboard/          # main: PID 1, config, scheduler, -backup, -healthcheck
internal/supervise/     # container prep, the sync server child, signals
internal/web/           # pages, login, OIDC, sessions, CSRF, the five actions
internal/collect/       # what the dashboard reads: users, card counts, storage
internal/backup/        # tar, prune, restore, pre-restore snapshot, schedule
internal/archive/       # tar header validation, with its own unit tests
internal/s3/            # SigV4 signing, the offsite upload and deletion
internal/config/        # the environment, read once at startup
tests/                  # rejection suite, S3 signer test, image parity, helpers
```

## Licence

AGPL-3.0-or-later — see [LICENSE](LICENSE).

The published images also contain `anki-sync-server`, which is Anki's own work
under the same licence; [NOTICE](NOTICE) records where it comes from and where
its source lives.
