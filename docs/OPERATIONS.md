# Operations

How to run, back up and upgrade a GameDepot instance. The commands are what the
current server implements.

## What you need

- PostgreSQL 13 or newer, reachable from the server.
- A directory for the library, mounted at `LIBRARY`.
- A directory for data, mounted at `DATA`. It holds objects, depot chunks, manifests and
  the certificate authority.
- A reverse proxy that terminates TLS. The server speaks plain HTTP and expects
  `EXTERNAL_URL` to be the public HTTPS origin.

Both volumes must be backed up together. Depot manifests reference chunk objects by
hash, so restoring one without the other produces releases that cannot be verified.

## First run

1. Start the server with `DATABASE_URL`, `EXTERNAL_URL`, `DATA` and `LIBRARY` set.
2. The server creates the `setup` system token and prints it once, in the log, at `info`
   level.
3. Open `https://<host>/setup?token=<printed token>`, and create the admin account.
4. The token is deleted on success. Check the log for a warning if setup is still open
   after you finish.

If the setup token is lost before use, restart the server: as long as no user exists and
setup has not completed, a fresh token is generated and printed to the log. To force a
new token, or to close an open setup, delete the stored hash:

```sql
DELETE FROM settings WHERE key = 'setup_token';
```

## Configuration

| Variable | Required | Default | Notes |
| --- | --- | --- | --- |
| `DATABASE_URL` | yes | none | `postgresql://user:pass@host:5432/db` |
| `EXTERNAL_URL` | yes in production | `http://localhost:4000` | Public origin, no trailing slash |
| `DATA` | yes | `./.data/data` | Objects, depot, certificates |
| `LIBRARY` | yes | `./.data/library` | Library sources |
| `PORT` | no | `4000` | Listen port |
| `GAMEDEPOT_CREDENTIAL_KEY` | for store features | none | 32 bytes, hex or base64 |
| `GAMEDEPOT_CREDENTIAL_KEY` | no | unset | 32-byte key that seals store credentials. Its presence is what switches store ingestion on; without it the Discovery page stays unavailable. There used to be a separate `GAMEDEPOT_STORE` flag as well |
| `GAMEDEPOT_METADATA` | no | `true` | Enables storefront metadata lookup (Steam, GOG) on the game and new-game pages; manual editing always works |
| `METADATA_TIMEOUT` | no | `5000` | Milliseconds per provider request |
| `CHECK_FOR_UPDATES` | no | `true` in production | Set `false` to disable |
| `LOG_LEVEL` | no | `info` | `debug`, `info`, `warn`, `error` |

A wrong `EXTERNAL_URL` breaks pairing links, depot URLs and `Secure` cookie behaviour.
It is validated at boot, so a malformed value fails fast rather than at first download.

## Backups

Take both, at the same time:

```bash
pg_dump --format=custom "$DATABASE_URL" > gamedepot-db.dump
tar -C "$DATA" -czf gamedepot-data.tar.gz .
tar -C "$LIBRARY" -czf gamedepot-library.tar.gz .
```

Restore in the same order: database, data, library. Then start the server and check
`GET /api/v1/depot/healthcheck` and one game's download.

The certificate authority lives under `DATA` in the object store. Losing it does not
invalidate already issued client certificates (verification uses each leaf), but it
prevents issuing new ones without re-pairing every client.

## Upgrading

For a patch or minor release within the compatible line:

1. Back up as above.
2. Stop the old process.
3. Swap the binary or image.
4. Start the new process.

- The server applies pending goose migrations on boot when `GAMEDEPOT_AUTO_MIGRATE=true`,
  which is the default in development. In production, run `gamedepot migrate` before
  swapping the binary, or set the variable true for the first boot.
- A failed migration stops the process. There is no half-applied boot.

## Scheduled maintenance

The server runs these background jobs and logs a summary line each time:

- **Integrity** (`GAMEDEPOT_INTEGRITY_INTERVAL`, default 24h): re-verifies every stored
  release manifest against the depot, the same check the dashboard runs per release.
  Failures are logged per digest; the pass continues so one bad file does not hide the
  rest. Set the interval to `0` to disable.
- **Cleanup** (`GAMEDEPOT_CLEANUP_INTERVAL`, default 1h): deletes expired pairing codes
  and expired sessions. It never touches object storage; depot objects are append-only
  and are only removed by explicit release deletion.
- **Library scan** (`GAMEDEPOT_SCAN_INTERVAL`, default `0`, meaning off): walks every
  library root and records which catalog versions have their launch executable on disk,
  so version detection works without anyone opening the dashboard. It defaults to off
  because a whole game library is the largest read this server performs, and a new
  instance should not start walking terabytes unprompted. Each pass stamps what it
  found, so files removed from a library stop being reported on the next pass rather
  than lingering as phantom installs. Results are listed on the Libraries page. A
  library root that cannot be read is logged and skipped, so one dead mount does not
  stop the rest.

These jobs are safe to leave on a single instance; nothing in them is cluster aware, so
disable them on all but one replica if you ever run more than one.
- After the new process starts, confirm `GET /api/v1/version` reports the version you
  deployed and `GET /api/v1/ready` returns `200`. The boot log line `listening` carries
  the same version, so the log and the endpoint cannot drift apart.

## Store accounts

Store ingestion is switched on by one variable — the sealing key. Without it there is
nowhere safe to keep a provider token, so the Discovery page explains that and stays
unavailable:

```bash
GAMEDEPOT_CREDENTIAL_KEY=$(openssl rand -hex 32)   # or -base64 32
```

The server refuses a malformed key at boot, because the alternative is discovering the
problem at the first credential write. It does not refuse a missing one: an instance that
never ingests from a store should still start. There used to be a second flag,
`GAMEDEPOT_STORE`, a name carried over from an earlier project where it meant a public
storefront page; it only added a second way to turn the feature off, so it is gone.

Sign in on `/dashboard/stores`. GOG only accepts its own `embed.gog.com`
redirect for the public client this project authenticates as, so there is no
callback to catch: after signing in, the browser lands on a page whose address
bar contains
`code=...`, and that is pasted into the dashboard. The code is single-use. The
resulting token pair is sealed with the credential key and stored in
`store_connections`; the UI only ever shows the account label and expiry.

- Access tokens are renewed before they expire, and GOG rotates the refresh
  token on every renewal, so both values are written back each time.
- When GOG rejects a credential the connection is flagged `needs sign-in` rather
  than retried in a loop. Reconnect to clear it; disconnecting deletes the row,
  tokens and all.
- If you change `GAMEDEPOT_CREDENTIAL_KEY`, existing sealed rows cannot be
  decrypted: the connection is flagged and must be signed in again. Rotate by
  reconnecting, not by editing the database.

**Disk.** An ingest downloads into `DATA/staging` before chunking into the
depot, so a title needs roughly twice its size at peak: once assembled, once as
objects. Staging is removed when the job finishes, including a failed one, so
leftover staging is the first thing to check when a data volume fills
unexpectedly.

**Repeats.** One ingest per product and platform runs at a time. Requesting the
same product again while it is running returns the existing task rather than
starting a second download, and a product whose provider build has not changed
completes with no transfer at all. Tick `force` to re-download deliberately.

**Platforms.** A GOG ingest asks for the platform named on the ingest row. GOG's
build API knows only `windows` and `osx`, so `macos` is translated to `osx` on
the way out, and the library's `Mac` flag is normalised back to `macos` on the
way in. The acquired build carries its own `platform` label, which is compared
with what was requested; a mismatch stops the job. Native Linux content is not
reachable this way at all (GOG answers `Unsupported OS` for `linux`), so
choosing Linux reports that instead of quietly publishing the Windows build. To
run a Linux title today, ingest its Windows build and launch it through the
compatibility tool.

**Epic.** Epic ingestion is live in the backend: the client resolves a build through the
launcher content service, downloads the binary install manifest, and decodes it before
staging the install tree from the chunk extents the manifest declares. A manifest that
fails any container check fails the acquire with the matching decoder sentinel and names the
manifest, so an undecodable build never reaches the depot. The credential store, the renewal
path and the library listing are exercised; live end-to-end acquisition still wants a real
ingest from the operator's own Epic account.

## Cloud saves

Nothing is collected for a title until you record where its saves live. That is per
game on the game page under **Cloud save locations** — platform, kind, template and
recursive — and it used to require writing rows into `save_paths` by hand.

The template is expanded on the device that runs the game, not on the server, using:

| placeholder | expands to |
| --- | --- |
| `{user}` or `{home}` | that machine's home directory |
| `{appdata}` | its config directory |
| `{p}` or `{name}` | the game's title, as GameDepot knows it |

`{appdata}` is `~/.config` on Linux, `%APPDATA%` on Windows and
`~/Library/Application Support` on macOS. End a directory pattern with `/**` to
include subfolders; a path with no suffix is treated as the directory itself.

Two things the form refuses, because both would fail later and elsewhere: an unknown
placeholder (the server knows only the five above, and a `{savedata}` typo would
otherwise surface as a sync error on another machine), and a platform outside
`windows`, `linux`, `macos` or `*`.

**Registry paths are stored but not collected.** `kind=registry` is accepted so a
Windows layout can be recorded, and the page marks it "not collected yet": the
client's `resolve_roots` skips every kind that is not `file`. Until registry support
lands, a title whose saves live only in the registry is not covered by cloud saves.

A game with no rows here syncs nothing, and the desktop says so plainly rather than
collecting an empty set. `GET /api/v1/saves/manifests/{gameId}` is what the client
reads, so it is the fastest way to check what a game is configured to collect.

## Health and monitoring

- `GET /api/v1/health` is the liveness probe and returns `204 No Content` without
  touching the database. Use it for container liveness and orchestrator liveness gates.
- `GET /api/v1/ready` is the readiness probe and returns `200 OK` when the database
  answers, `503` with a JSON error body when it does not. Point load balancer and
  orchestrator readiness checks here.
- The depot also exposes `GET /api/v1/depot/healthcheck` for a lighter check.
- Every request gets an `X-Request-Id` response header (a new UUID when the client does
  not send one) and the value is placed in the request context; structured logs pick it
  up as `request_id`. Access lines are JSON `http_request` records with `method`, `path`,
  `status`, `duration_ms` and `request_id`.
- Logs are JSON on stdout. Ship them with whatever the host provides; no log file is
  written.
- Watch disk space on `DATA` first. Chunk objects are append-only and deduplicated, but
  they are not removed automatically.

## Common problems

**Clients cannot pair.** The desktop requests a code, and an admin approves it on
`/dashboard/clients`. If the code never reaches the dashboard, check
`EXTERNAL_URL`: the desktop posts to the origin you advertise, so a wrong or
proxy-mismatched value sends the request somewhere else. An invalid, expired or
already-claimed code returns 410 and an unapproved one 409, and both surface in
the desktop's error line.

**Downloads start and fail with a checksum error.** The depot and the manifest disagree.
Run the integrity task from the dashboard. If it reports missing objects, restore `DATA`
from backup rather than re-publishing, unless the release is reproducible.

**Store ingestion authenticates then fails.** Provider endpoints change without notice.
Check the task log for the HTTP status, then the adapter's recorded fixtures. Do not retry
in a loop; each attempt may consume a rate limit.

**Dashboard loads without styles.** The embedded Tailwind file is missing from the build.
This is a packaging bug, not a configuration one. Rebuild with the CSS step.

## Security checklist

- TLS terminates at the proxy, and `EXTERNAL_URL` uses `https`.
- `GAMEDEPOT_CREDENTIAL_KEY` is set before connecting any store account, and is stored
  outside the repository.
- The service runs as a non-root user that owns `DATA` and `LIBRARY`.
- Dashboard access is limited to trusted networks if the instance is not on the public
  internet.
- Backups are encrypted if they contain store credentials in sealed rows.
