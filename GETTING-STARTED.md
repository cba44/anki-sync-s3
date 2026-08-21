# Getting started

This runs your own Anki sync server: your flashcards sync between your computer
and your phone through a machine you control, instead of AnkiWeb. It also gives
you a web page showing what's stored, and it makes a backup every night.

You need:

- **A computer that stays switched on** when you want to sync — a spare PC, a
  home server, a NAS. It doesn't need to be powerful.
- **Docker** installed on it. Docker is a program that runs pre-packaged
  software; if you don't have it, install [Docker
  Desktop](https://www.docker.com/products/docker-desktop/) (Windows, Mac) or
  Docker Engine (Linux), and make sure it's running.

Everything below is typed into a terminal — Command Prompt or PowerShell on
Windows, Terminal on Mac and Linux.

---

## 1. Set it up

Make a folder to keep this in, and go into it:

```bash
mkdir anki-sync
cd anki-sync
```

Create a file called **`docker-compose.yml`** in that folder, containing exactly
this:

```yaml
services:
  anki-sync:
    image: ghcr.io/cba44/anki-sync-s3:latest
    container_name: anki-sync
    restart: unless-stopped
    env_file: .env
    ports:
      - "8080:8080"   # where Anki connects
      - "5000:5000"   # the web page
    volumes:
      - ./data:/data
      - ./backups:/backups
```

Then create a second file called **`.env`**, with your own choices in place of
the examples:

```bash
# Your Anki login, as username:password. Make up both — this is the account
# you will type into Anki, and it is not connected to AnkiWeb in any way.
SYNC_USER1=alice:pick-a-good-password

# The password for the web page. Make this different from the one above.
DASHBOARD_PASSWORD=another-good-password

# Your timezone, so backup times and logs read as your local clock.
TZ=Europe/Berlin
```

> **Anyone who can reach this machine can try these passwords.** Use real ones,
> not `test123`. Keep both ports on your home network — don't forward them
> through your router to the internet. Five wrong guesses in a row lock that
> device out of the web page for fifteen minutes; restarting the container
> clears it if you lock yourself out.

**Rather not put passwords in a file that other programs can read?** Any setting
can be read from its own file instead. Write the password into
`./secrets/dashboard`, mount it, and use `DASHBOARD_PASSWORD_FILE` in place of
`DASHBOARD_PASSWORD`:

```yaml
    volumes:
      - ./secrets:/run/secrets:ro
```
```bash
DASHBOARD_PASSWORD_FILE=/run/secrets/dashboard
```

It works for any of them — `SYNC_USER1_FILE`, `AWS_SECRET_ACCESS_KEY_FILE`, and
so on. Don't set both forms of the same setting; the server stops and says so.

Now start it:

```bash
docker compose up -d
```

**What success looks like:** the command prints a few lines ending with
something like `Container anki-sync Started`. Check it's alive:

```bash
docker compose ps
```

The status column should say `Up`, and after a few seconds `(healthy)`.

If it says `Exited` instead, jump to [When something goes
wrong](#8-when-something-goes-wrong).

### Adding more people

Each person needs their own login. Add them numbered in order, with no gaps:

```bash
SYNC_USER1=alice:her-password
SYNC_USER2=bob:his-password
```

Don't leave an empty one (`SYNC_USER3=`) — the server refuses to start on that.

After changing `.env`, see [Changing a setting later](#9-keeping-it-running).

---

## 2. Point Anki at it

First, find your machine's address on your network — something like
`192.168.1.50`. On Windows run `ipconfig`; on Mac or Linux run `ip addr` or
`ifconfig`. If Anki is on the same machine, `localhost` works.

Your sync address is that, with `:8080` on the end:

```
http://192.168.1.50:8080/
```

**On the computer (Anki desktop):** Tools → Preferences → Syncing → "Self-hosted
sync server", paste the address, then restart Anki. Sync once and log in with
the `SYNC_USER1` name and password from your `.env`.

**On Android (AnkiDroid):** Settings → Advanced → Custom sync server → enable
it, and paste the same address for both the collection and media server fields.

**On iPhone or iPad (AnkiMobile):** Settings (in the app) → Syncing → Custom
sync server, and paste the same address.

> Menu wording moves between Anki versions, so yours may differ slightly. What
> matters is the setting called "custom" or "self-hosted" sync server, and the
> address ending in `:8080/`.

**Sync from your existing device first** — the one that has your real
collection. The first sync uploads it. Once that's done, sync your other
devices, and choose *download* when asked which side to keep.

---

## 3. The web page

Open `http://192.168.1.50:5000/` in a browser (same address, port 5000). It asks
for the `DASHBOARD_PASSWORD` you chose. There's no username.

What you'll see:

- **Whether the sync server is up**, its version and how long it has been
  running.
- **Storage** — how much space your collections, your media (images and audio)
  and your backups are each taking.
- **Each user** — their collection, how many cards are in it, how much media,
  and when they last synced.
- **Backups** — every backup, when it was made, how big, and whether it came
  from the schedule or from you pressing the button.
- **Logs** — what the backup job has been doing lately.

The buttons let you make a backup, download one, upload one from elsewhere,
restore one, and delete one.

---

## 4. Backups

**Automatic:** every night at 3am, it makes a backup of everything. Those
nightly backups get cleared out after 14 days — except that the newest 7 are
always kept whatever their age, so a machine left off for a month doesn't wake up
and delete its own history.

Backups **you** made yourself, with the button on the dashboard, are never
cleared out. They stay until you delete them. The 14 days and the "newest 7" only
ever apply to the nightly ones.

To change the timing or how long they're kept, add to `.env`:

```bash
BACKUP_CRON=0 3 * * *     # minute hour day month weekday — this means 3:00am daily
BACKUP_KEEP_DAYS=14
```

**By hand:** press **Create backup** on the web page.

Backups are safe to take while someone is syncing: the collection is copied
through the database itself rather than grabbed as a file, so the copy is never
caught half-written.

**Keeping a copy off the machine:** press **Download** next to any backup. This
matters more than it sounds — a backup on the same disk as the original doesn't
help if that disk dies.

**Restoring:** press **Restore** next to a backup. Two things to know:

1. It makes a `pre-restore-…` backup of the current state first, in case the
   restore turns out to be the wrong choice. Those are never deleted
   automatically.
2. **It doesn't take effect until you restart**, and the page will tell you so.
   Run `docker compose restart`. Until you do, everything carries on with the
   old data — this is deliberate, so a bad backup can't put the server into a
   loop of dying and restarting.

Then sync your devices and choose *download* when asked, so they take the
restored collection.

---

## 5. Keeping copies somewhere else (optional)

The server can also upload each backup to cloud storage — think of it as a
folder on the internet you rent. It works with Amazon S3, and with cheaper
equivalents like Backblaze B2, Cloudflare R2, Wasabi, or MinIO if you run your
own.

Whichever you use, you'll get a bucket name, two keys, and (unless you're using
Amazon) an address. Add them to `.env`:

```bash
S3_BUCKET=my-anki-backups
S3_REGION=eu-central-003
S3_ENDPOINT_URL=https://s3.eu-central-003.backblazeb2.com   # leave out for Amazon
AWS_ACCESS_KEY_ID=your-key-id
AWS_SECRET_ACCESS_KEY=your-secret-key
```

Every backup then gets uploaded after it's made, and the server checks the copy
that arrived matches the one it sent.

**When a nightly backup is cleared out, its cloud copy goes with it.** The two
stay in step, so the bucket does not quietly grow forever — and it does mean the
cloud is not a longer-lasting archive than your disk. Backups you made yourself
keep their cloud copy until you delete them.

**Deleting a backup from the dashboard** asks first, and if you have cloud
storage set up the box offers to delete the cloud copy too. It starts unticked,
because that copy might be the only one left. If it can't be deleted — a wrong
key, the provider down — the message tells you, and the cloud copy stays where
it is.

**If the upload fails** — the cloud provider is down, a key is wrong — the
backup itself still succeeds and stays on disk. It's recorded as a warning in
the logs rather than losing you a backup. Worth glancing at the Logs page
occasionally to make sure uploads are actually happening.

> Watch for a stray space at the end of `S3_ENDPOINT_URL`. It's invisible, and
> the error you get back is a bare "403 Forbidden" that explains nothing.

---

## 6. Signing in with an account you already have (optional)

If you already run something that manages logins for your home network —
Authelia, Authentik, Keycloak, tinyauth, or similar — the web page can use it
instead of its own password, so you sign in the same way as everything else.

You'll need four things from that system, and they go in `.env`:

```bash
OIDC_ENABLE=true
OIDC_ISSUER=https://auth.example.com
OIDC_CLIENT_ID=anki-dashboard
OIDC_CLIENT_SECRET=the-secret-it-gave-you
OIDC_REDIRECT_URL=http://192.168.1.50:5000/auth/oidc/callback
```

That last one must be registered identically on the other side, character for
character, or the sign-in fails there rather than here.

**Three things to know before you turn this on:**

1. **It replaces the password completely.** `DASHBOARD_PASSWORD` stops working —
   not hidden, refused. A password left in `.env` is not a way back in.
2. **Everyone that system knows can sign in here.** There's no separate list of
   who's allowed. That's fine if it only holds your own accounts, and a problem
   if it's shared more widely — restrict it on that side.
3. **If you get locked out** — wrong address, that system down — set
   `OIDC_ENABLE=false`, run `docker compose up -d --force-recreate`, and the
   password login comes back. **Syncing keeps working the whole time**; this
   only ever affects the web page.

Missing settings are caught at startup: turn `OIDC_ENABLE` on without the rest
and the container refuses to start and names what's missing, rather than
starting a page nobody can sign into.

---

## 7. Updating

```bash
docker compose pull
docker compose up -d
```

That fetches the newest version and restarts into it. Your collections and
backups live in the `data` and `backups` folders next to your
`docker-compose.yml`, so they're untouched by updates.

---

## 8. When something goes wrong

First stop, always:

```bash
docker compose logs --tail 50
```

**It says `Exited` immediately after starting.** Usually `SYNC_USER1` is missing
or misspelt, or an OIDC setting is half-filled. The log says which, in plain
words, on one of the last lines.

**The web page won't take my password.** Editing `.env` isn't enough on its own
— settings are read when the container is *created*, so `docker compose restart`
keeps the old ones. Use `docker compose up -d --force-recreate`. Also check
`.env` for the same setting listed twice: the last one silently wins.

**Anki says it can't connect.** Check the address ends in `:8080/`, that both
machines are on the same network, and that the computer's firewall isn't
blocking the port. From another machine, `curl http://192.168.1.50:8080/`
should answer something rather than hang.

**I restored a backup and nothing changed.** A restore needs
`docker compose restart` before it takes effect — see [Backups](#4-backups).

**I'm signed out every time it restarts.** Normal unless you set a fixed key.
Add `DASHBOARD_SECRET=` to `.env` followed by a long random string, and sessions
survive restarts.

**Everything is fine but the page shows no cards.** The dashboard reads
collections after a device has synced at least once. Sync from your computer,
then reload.

---

## More detail

`README.md` in this repository documents the same software for a technical
reader: how the two images differ, every setting, the security model, and how
to run the tests.
