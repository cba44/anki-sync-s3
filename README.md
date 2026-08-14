# Anki Sync Server — Enhanced

A single ~56 MB Docker image running the official Anki sync server, with
scheduled backups and a web dashboard. No Python runtime, no application
framework — three processes and some shell.

| Process | What it is |
|---|---|
| `anki-sync-server` | the official Rust sync server, a static musl binary |
| `busybox httpd` | serves the dashboard on `:5000`, runs the CGI actions |
| `busybox crond` | scheduled backups, and the dashboard's data file |

The dashboard is static HTML. Once a minute cron writes `stats.json` into the
web root and the pages render it, so there is no application server to keep
alive and nothing to attack but a file server.

**Dashboard shows:** sync server status, version, uptime, storage split across
collections / media / backups, per-user detail (each `.anki2` with card count,
media size and file count, last sync), the backup list, container and resource
info, and the backup log with a client-side filter.

**Dashboard does:** create a backup, upload an archive, download, restore,
delete.

## Quick start

```bash
cp .env.example .env     # set SYNC_USER1 and DASHBOARD_PASSWORD at minimum
docker compose -f docker-compose.dev.yml up -d --build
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

All via `.env` (see `.env.example` for the full list).

| Variable | Purpose | Default |
|---|---|---|
| `SYNC_USER1..N` | sync users, `user:pass` | — (required) |
| `TZ` | container timezone; `BACKUP_CRON` fires in this zone | `UTC` |
| `SYNC_PORT` / `SYNC_HOST` / `SYNC_BASE` | sync server bind + data dir | `8080` / `0.0.0.0` / `/data` |
| `MAX_SYNC_PAYLOAD_MEGS` | per-request payload cap | `100` |
| `DASHBOARD_PASSWORD` | login password; also enables the actions | — |
| `OIDC_ENABLE` (+ `OIDC_ISSUER`, `OIDC_CLIENT_ID`, `OIDC_CLIENT_SECRET`, `OIDC_REDIRECT_URL`) | sign in through an identity provider instead | disabled |
| `DASHBOARD_SECRET` | signs session cookies | random per boot |
| `DASHBOARD_PORT` | dashboard port | `5000` |
| `MAX_UPLOAD_MB` | size cap for dashboard archive uploads | `100` |
| `BACKUP_CRON` | schedule (cron format) | `0 3 * * *` |
| `BACKUP_KEEP_DAYS` | age at which archives are pruned; the newest 7 are always kept | `14` |
| `S3_BUCKET` (+ `S3_ENDPOINT_URL`, `S3_PREFIX`, `S3_REGION`, AWS keys) | offsite target | disabled |

S3 works with AWS, MinIO, Backblaze B2, Cloudflare R2 and Wasabi — set
`S3_ENDPOINT_URL` for anything that is not AWS.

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

Actions taken through an SSO session are named in the backup log — `restore
anki-backup-20260814-030000.tar.gz by alice (f81d4fae-…)`, the readable claim
with the provider's permanent subject beside it. Password sessions have no user,
so their lines are unchanged.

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

The backup log lives inside the container, so it resets when the container is
recreated. The archives themselves are on the `/backups` volume and persist.

## Tests

```bash
bash tests/rejection-suite.sh    # archive validation, ~25 assertions
bash tests/s3-upload-test.sh     # SigV4 signer against a real MinIO
```

Both spin up their own throwaway containers and clean up after themselves;
neither touches a running deployment. `tests/rejection-suite.sh --keep` leaves
the container running for inspection.

The rejection suite writes tar headers by hand, because tar refuses to *create*
the archives being tested — it strips leading `/` and `../`, which is exactly
the attack. It fires each one at both upload and restore, and asserts a marker
file in `SYNC_BASE` survives every rejected restore.

## Upgrading the sync server

The image pins `afrima/anki-sync-server` by manifest digest, so builds are
reproducible and the sync protocol version cannot move underneath you. To bump
it, change **two things in `Dockerfile` together**:

1. the digest on the `FROM … AS syncsrv` line
2. `ANKI_SERVER_VERSION`

The binary has no `--version` flag — it ignores unknown arguments and starts
serving — so that env var is the only thing the dashboard can report. Change one
without the other and the System page is confidently wrong.

## Layout

```
Dockerfile              # alpine + the pinned Rust binary
docker-compose.yml      # run the built image
docker-compose.dev.yml  # build from source
entrypoint.sh           # auth config, cron, httpd, sync server, supervision
www/                    # static dashboard: index, system, logs, style.css, app.js
www/cgi-bin/            # backup, restore, delete, upload + shared common.sh
scripts/stats.sh        # writes www/stats.json once a minute
scripts/backup.sh       # tar + prune + offsite
scripts/restore.sh      # restore + pre-restore snapshot
scripts/s3_upload.sh    # SigV4 with openssl + curl
scripts/healthcheck.sh  # sync server + dashboard
tests/                  # archive rejection suite, S3 signer test
```

## History

This started as `python:3.12-slim` with the `anki`, `flask`, `waitress` and
`boto3` wheels, at **327 MB**. The current image is **~56 MB** on amd64 and also
builds for arm64.

`main` still holds the Python version if you need to fall back to it; the slim
rewrite lives on `feat/slim-image`.
