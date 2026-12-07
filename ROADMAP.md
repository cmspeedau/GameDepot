# Roadmap

GameDepot is built in phases that each end with something usable. There is no
compatibility target and no upstream to match, so the order below is the whole plan.

Status: `[x]` done, `[ ]` not started, `[~]` in progress.

Phases 0 through 6 are substantially complete; phase 7 (breadth) is in progress.
Phase 3 is complete: the admin lists now paginate, search and swap as HTMX
fragments. Phase 1's remaining item is closed by that work. Phase 4 is closed as
well: library scans run on a schedule and record what they find.

## Phase 0: foundations

- [x] Write `README.md`, `ARCHITECTURE.md` and this roadmap.
- [x] Record the core decisions in `docs/adr/`.
- [x] Document the planned desktop HTTP contract.
- [x] Add `AGENT.md` and `CONTRIBUTING.md`.
- [x] Add `SECURITY.md` with the threat model.
- [x] Add AGPL-3.0 `LICENSE` and `NOTICE`.
- [x] Initialise git with `main` as the default branch and repository control files.

Exit criteria: a new contributor can read the docs and know what is being built, why,
and in which order.

## Phase 1: scaffold

- [x] `backend/` Go module, `cmd/server` with config, pgx pool, HTTP server and clean
      shutdown.
- [x] Config parser for the variables in `docs/OPERATIONS.md`, validated at boot.
- [x] goose migrations for the first schema, applied by a `migrate` subcommand and on
      boot in development.
- [x] sqlc setup and the first query set for users, sessions and settings.
- [x] Dashboard shell: layout, navigation, Tailwind pipeline, vendored HTMX, flash
      messages, error pages. Navigation now carries icons and a lime accent; admin list
      pagination and search are done through HTMX fragments (see phase 3).
- [x] Setup and sign-in pages rendering, wired to working handlers.
- [x] `desktop/` Tauri 2 project with Vue 3, Vite and a window that builds. shadcn-vue
      and Tailwind v4 arrive with the UI work.
- [x] `deploy/` Dockerfile and compose file for the server and PostgreSQL. Image builds.

Exit criteria: `go build ./...` and `pnpm build` succeed, the dashboard renders, and
the desktop app builds from the Vite output. All met.

## Phase 2: identity

- [x] Argon2id passwords, sign-in, sign-out, session cookie, CSRF.
- [x] First-run setup token printed in the log and consumed by `/setup`.
- [x] Invitations, signup gating, user list, disable and password reset. The routes were
      always present; the way to them was not. Nothing linked `/dashboard/invitations`
      outside its own page and `/signin` did not link `/signup`, so creating an account
      meant typing a URL. The user page now carries an *Invite a user* button and says
      plainly that accounts arrive by single-use code rather than being created there,
      and sign-in links to sign-up.
- [x] Session list and revocation.
- [x] Dashboard role separation. `requireAdmin` now guards every route that changes the
      instance or reads another person's data, and the nav and home page hide those
      destinations rather than linking to a 403. This was missing while the phase was
      marked complete: the nav hid the admin tabs, but all 51 of the routes behind them
      answered 200 to any signed-in user, so a normal account could delete games, publish
      releases, disable users and attach store credentials — and `handleRevokeSession`
      deleted any session id it was handed, letting one user sign another out. A normal
      user now reaches the home page and their own sessions only, which is deliberately
      thin: the player-facing library and settings pages replace it rather than being
      added to the exempt list.
      `TestLiveDashboardAuthorization` (behind `GAMEDEPOT_LIVE_DB=1`) walks every route
      as both roles and re-checks the database, so it also proves what was reachable
      before: with the middleware neutered it reports twelve routes returning 200 to a
      non-admin. `SECURITY.md` claimed step-up re-authentication for destructive actions;
      nothing implemented it, and that claim is now removed rather than repeated.
- [x] Device pairing: code issue, dashboard approval, one-time claim, hashed client
      token.
- [x] Client list and revocation in the dashboard.
- [x] Rate limits on sign-in, setup and pairing.

Exit criteria: a fresh database reaches a signed-in admin, and a desktop device pairs
through the dashboard and holds a working token.

## Phase 3: catalog and objects

- [x] Object store with content type, ETag, cache headers and streaming reads.
- [x] Cover, icon and avatar upload.
- [x] Games: create, edit, delete, description, release date, platform.
- [x] Companies, tags and the game relations.
- [x] Versions and launch configurations. Versions work; launches arrive with the
      desktop phase, and the runner recipes they use are now defined and applied
      (`RunnerProfile`: direct/umu/store_client, validated on the server, fetched by the
      desktop before launch, compatibility recorded from the exit status).
- [x] Collections.
- [x] Admin lists with pagination, search and HTMX fragments. The games and users
      admin lists are searchable (`?q=`) and paginated (20 per page, `?page=`), and HTMX
      swaps the table plus pager in place from the same endpoints; the fragments live in
      `games_table` / `users_table` and are covered by render tests.

Exit criteria: an admin can create a game with a cover, a version and a launch
configuration, and the desktop can list it through the API.

## Phase 4: releases and depot

- [x] Library sources, directory scan and version detection. The depot package walks a
      source or library root through `CollectFiles` (bounded, unsafe paths refused), the
      libraries page links a per-library scan, and the scan is now automatic as well:
      `RunLibraryScan` walks every library root on `GAMEDEPOT_SCAN_INTERVAL` and records
      what it found in `library_detections` (migration 00011), keyed on
      (library, version, executable) so a version reachable through two launch options is
      two separate proofs. Off by default — walking a whole game library is the largest
      read this server performs, so an instance starts quiet and the operator opts in.
      Each pass stamps what it saw, so a file deleted from a library stops being
      reported instead of lingering as a phantom install; the bound is truncated to the
      microsecond Postgres stores, otherwise the stamp written during a pass can fall
      behind it and be pruned in the same breath. A root that cannot be read is logged
      and skipped, so one dead mount does not stop the rest. The libraries page lists
      path and last-seen time, and the on-demand route redirects back with the count
      rather than answering a page with JSON. Verified live with a 5s interval: three
      passes left one row whose first_seen predates its last_seen, and deleting the files
      took the count to zero on the next pass. Guarded by `GAMEDEPOT_LIVE_DB=1`, checked
      to fail when the prune is removed. Consumed on the desktop through
      `GET /api/v1/library/detections` (documented in `docs/CLIENT-API.md`), verified end
      to end: a paired device's bearer token, the server's JSON, and this repo's
      `HttpApiClient` decoding into `DetectedInstall` — behind
      `cargo test --test live_detections -- --ignored`.
- [x] Release build: 4 MiB chunks, SHA-256 over plaintext, AES-256-GCM per object,
      canonical manifest, manifest digest.
- [x] Atomic publish: temp write, fsync, rename, manifest last.
- [x] Depot routes for manifest and object reads, with range support. Object reads
      advertise `Accept-Ranges: bytes`; a single-byte-range `Range` header — explicit,
      open-ended or suffix form — answers `206` with `Content-Range` and streams just
      that window, and a range that is unsatisfiable or malformed answers `416` with
      `bytes */total`. Objects stay the resume unit at 4 MiB; the range lets a client
      restart inside one. Covered by server tests.
- [x] Integrity check that rehashes every object in a release.
- [x] Task registry with progress, logs and cancellation. Progress and logs work;
      cancellation now rides the task context and the dashboard exposes a cancel
      button on running tasks.
- [x] Dashboard publish flow and task view.
- [x] Task list at `GET /dashboard/tasks`, on the admin tier, refreshing every two
      seconds. Every long job redirects to a single task page and nothing linked back, so
      that page was a dead end and seeing a second running job meant already knowing its
      id. A stale id now renders the error page with an explanation instead of a bare
      string.
- [x] The task page lists the files that have landed and estimates what remains; the list
      page carries the same estimate in a Remaining column. Providers report each file as
      it is renamed into place through `AcquireOptions.OnFile`, which GOG calls and Epic
      does not, so an Epic ingest still shows only the byte bar. The page says "No
      completed files reported yet" rather than leaving a gap that reads as a stalled
      download. The name list is a rolling tail of the newest 60 completions; the file
      count and byte total stay exact.
- [ ] Task history is not persisted. The registry is in-process and nothing writes the
      `tasks` table, so a restart clears the list and abandons whatever was running. The
      list page states this rather than implying durability. Fixing it needs writes on
      state change, not a migration: the table and its indexes already exist. The cost of
      the gap is not cosmetic: a task page left open across one restart polled a dead id
      101 times, every request a 404, because htmx does not swap on an error status, so
      it never drops its trigger. Polling now ends when there is nothing left to report.
      Integrity and cleanup are also absent from the list by fact, not by omission: they
      run in `maintenance.Loop`, which never touches the registry.

Exit criteria: a directory becomes a release, an object serves a valid range, and the
integrity check passes on a fresh publish.

## Phase 5: desktop client

- [x] Depot verification core in Rust: manifest parse, AES-256-GCM decrypt, content-hash
      and file-hash verify, multi-chunk assembly. Proven against a Go-generated golden
      fixture, with tamper-rejection and incremental-download planning tests.
- [x] Install orchestration: `installer::install_version` drives release lookup, manifest
      fetch and digest check, object download with verify-then-cache, file assembly, and
      store bookkeeping. Tested end to end against a fake `ApiClient` backed by the golden
      fixture, including a second install that resumes from the cache without refetching.
- [~] Pairing UI, token storage in the OS keyring, sign-out. A Vue screen drives
      `pair_initiate` / `pair_complete` / `signed_in` / `sign_out`; the token lives in the
      keyring. Logic is tested and the app compiles and type-checks, but a live desktop
      session (and OS keyring) has not exercised it.
- [x] Tauri command and state layer. `AppState` (mutex-guarded SQLite store, settings,
      keyring) is managed and exposed via `settings_get/set`, `pair_*`, `signed_in`,
      `sign_out`, `library_list`, `library_detections`, `install_version`,
      `install_game`, `launch_installed`, `playtime_report`.
- [~] Library fetch with local install state in SQLite. The install store (`store.rs`)
      and the API client (`api.rs`, `ApiClient` trait over reqwest) are built, and the
      fetch now also pulls `GET /api/v1/library/detections` so the library view can say a
      title is "On server" — kept apart from `installedVersionId` on purpose, because a
      detection is the instance having the files somewhere, not this device being able to
      launch them, and a failed fetch leaves the view working. The store is fully tested;
      the reqwest transport is exercised live for the detections route
      (`cargo test --test live_detections -- --ignored`, run against this repo's server
      with a paired device's token), leaving the install-path object fetch to
      `live_roundtrip.rs` once a release is published.
- [~] Resumable download: parallel chunks, verify, decrypt, write, retry with backoff.
      `download::ensure_objects` (bounded concurrency, decrypt-verify before marking
      done, exponential backoff, cache resume) and `assemble_from_cache` are tested with
      fake sources; the real `HttpApiClient` object fetch is not run here.
- [~] Incremental install: reuse local objects by manifest chunk match, verify by hash
      before reuse, download only the objects that differ between versions. This is how
      Steam's depot downloads stay cheap across updates. The planner
      (`missing_objects`), the reuse inheritance (`Store::inherit_object_state`) and the
      install path are tested together end to end; only the network fetch is left.
- [x] Install layout, file modes, conflict handling. Files write atomically with the
      manifest mode and reject traversal paths; an existing file with the correct hash is
      skipped, a differing one is overwritten. Tested.
- [~] Launch: process spawn, environment, working directory, exit status. `launch.rs`
      spawns via execve with an args array (no shell), applies env and cwd, captures exit
      status and output, and detaches for real games. The library Play button now installs
      the newest published version or launches an installed one: `recipe_launch_spec`
      resolves the recipe executable and working directory inside the install directory
      (refusing traversal), applies args and env, and wraps `umu` titles through a
      discovered umu-launcher and Proton build. `launch_installed` records compatibility
      and playtime when the process exits. `store_client` recipes are refused with an
      honest message until v2. The live run has now happened, at the library level:
      `tests/live_launch.rs` installs a published release over HTTP against the Docker
      image, asserts the manifest's exec bit survived install (755 — without it the spawn
      is a permission error), builds the spec from the recipe the server holds, spawns
      it, waits for a real exit status, and reads back a proof file the game wrote
      showing the working directory and the recipe's environment reached it. It then
      reports compatibility and playtime the way the command does, and both landed. What
      is still not covered: `commands::launch_installed` itself, which needs a running
      Tauri app and a keyring, and a real game rather than a fixture script.
- [~] Playtime reporting. `playtime.rs` accumulates per-session seconds with an
      injectable clock and reports deltas through `ApiClient::post_playtime`, clamped to
      the server's accepted range; `report_session` tested with a mock client. The
      `playtime_start`/`playtime_stop` commands and AppState bookkeeping are wired
      (compile-checked); live timing in a game session is not yet exercised. The
      reporting call itself is proven now: `tests/live_launch.rs` posted the elapsed
      seconds of a real process to `POST /api/v1/games/{id}/playtime` against the Docker
      image and the row landed against the right user and game. What remains is the GUI
      path — `playtime_start`/`playtime_stop` driven by an actual window and a restarted
      client.
- [x] Settings: server URL, download directory, concurrency, theme.

Exit criteria: pair, download, install and launch a real game, with playtime recorded,
then relaunch after a client restart.

## Phase 6: operations

- [x] Structured logs with request ids. Gin middleware assigns an `X-Request-Id` (new
      UUID or client supplied) into the request context, access lines are structured JSON
      `http_request` records carrying `method`, `path`, `status`, `duration_ms` and
      `request_id`, and the slog default handler adds the id from context. Covered by
      unit tests; verified live.
- [x] Health and readiness endpoints. `GET /api/v1/health` is liveness (`204`, no
      database check); `GET /api/v1/ready` is readiness (database ping, `200`/`503`).
      Verified live.
- [x] Integrity and cleanup tasks on a schedule. `internal/maintenance` re-verifies every
      release manifest against the depot (digest, format, chunk references, object
      existence and decryption) on `GAMEDEPOT_INTEGRITY_INTERVAL` (default 24h) and
      sweeps expired pairing codes and sessions on `GAMEDEPOT_CLEANUP_INTERVAL`
      (default 1h). Jobs never touch object storage; failures are logged per digest and
      summarized. Unit-tested with a fake store, verified live: integrity reported the
      published release and cleanup deleted injected expired rows.
- [x] Releases list with a per-release integrity check. `GET /dashboard/releases` lists
      what the depot actually holds — game (linked), version and platform, digest, size,
      file and object counts, published time and author — with search and pagination
      like the other admin lists. The verify route had redirected here since it was
      written, so a successful check landed on a 404, and until now a release's digest,
      size or publish time could only be read from the database. Manifests decode for
      counts only; one that will not parse is still listed rather than hidden.
- [x] Upgrade procedure and version reporting. `GET /api/v1/version` reports the build
      (`internal/version`, settable at link time); the boot log carries the same value.
      Upgrade runbook in `docs/OPERATIONS.md` now includes the post-swap version and
      readiness checks.
- [x] Backup and restore runbook tested against a real dump. `pg_dump --format=custom`
      of a migrated database restored cleanly into a fresh database with all six goose
      migrations and the full schema present; runbook steps unchanged.
- [x] Single image build with embedded assets and migrations. `docker build -f
      deploy/Dockerfile .` completes; the binary embeds the dashboard assets via
      `go:embed` and migrations ship in the module, and the image applies them on boot.

Exit criteria: a fresh host runs from compose, survives a restart and restores from
backup.

## Phase 7: breadth

- [~] Cloud saves: slots, versions, conflict detection, retention, pinning. Server-side
      is complete and smoke-tested against a live server (push with optimistic
      concurrency, idempotent no-op, stale-base conflict 409, per-version download,
      restore, pin, delete guards, retention window, and the save-path manifest read).
      Desktop is wired end to end and verified live against the Go server: save-root
      template resolution, per-slot sync cursor, and the four-way sync (push, pull,
      noop, conflict with take-server and keep-mine resolutions), plus the Vue saves UI.
      The two-device save round-trip passed. A gap the full test run exposed is now
      closed: **nothing in the product could create a save path.** The `save_paths`
      table, its queries (`AddSavePath`, `ListSavePaths`, `DeleteSavePath`) and the whole
      client-side resolution chain existed and worked, but no route or template called
      the insert, so an operator had to write SQL before any title's saves were
      collectable.
      The game page now carries a Cloud save locations section — list, add, remove — with
      the five placeholders the desktop expands documented in the form, and unknown
      placeholders or platforms refused at write time rather than failing a sync on
      another machine. `registry` kind is accepted and labelled "not collected yet",
      because `resolve_roots` skips every kind that is not `file`.
      `TestLiveSavePathSurfaceReachesTheClient` walks the loop over HTTP: create through
      the route, then read `GET /api/v1/saves/manifests/:gameId` with a paired client
      token and confirm the template arrives verbatim. Remaining for this item: a
      Windows/macOS path-template run, registry collection, and the store side below.
      Out of scope by decision (ADR-0011): any integration with a provider's own save
      cloud. GameDepot neither reads nor writes Ubisoft Connect saves, and a title with
      both writers active can lose progress that neither side can explain, so the two
      are mutually exclusive per game rather than reconciled.
- [~] Store ingestion: GOG first, then Epic, with an encrypted connection store. GOG is
      ported to Go from this project's archived predecessor (ADR-0009): the code-paste
      sign-in, the three documented library endpoints with the owned-ids top-up, and
      content-system acquisition (build list, zlib build meta, depot manifests,
      per-product secure links, chunk verify on both declared digests). Credentials are
      sealed with AES-256-GCM under `GAMEDEPOT_CREDENTIAL_KEY`; the store refuses to boot
      without it, refresh-token rotation is written back, and a rejected credential flags
      the connection instead of retrying. `internal/ingest` turns an acquired directory
      into a release through the existing depot builder, skipping unchanged builds and
      de-duplicating concurrent requests per product. Dashboard: connect, disconnect,
      entitled library, ingest with platform and force, task page for progress.
      Verified live against production GOG for the OAuth path (a bogus code reached GOG's
      real `invalid_grant`), plus CSRF gating, token-never-in-page, and the
      undecryptable-credential flag through Postgres.
      Platform handling was wrong in the predecessor and is fixed and measured
      here (ADR-0010): the build API accepts only `windows` and `osx`, so
      `macos` maps to `osx` on the way out and the library's `Mac` flag
      normalises to `macos` on the way in; the acquired build's own `platform`
      label is checked against the request, and the dashboard offers only the
      platforms GOG reports per title. Mac ingestion is proven against
      production for build, meta and depot manifest (576 files with
      `.app/Contents/MacOS/` paths). Native Linux is refused with an explanation
      rather than downgraded: GOG's content system answers `Unsupported OS` for
      `linux`, and its Linux builds live on the installer downlink API and
      chunklist instead.
      Decided against, not deferred (ADR-0010): native Linux acquisition. GOG ships a
      Linux build as one self-extracting installer, 21.2 GB measured on The Witcher 2,
      behind a login-gated downlink, with no cross-version dedupe and an external
      extractor as a host dependency. Linux titles are ingested as their Windows build
      and run through the existing compatibility tool; the picker shows Linux disabled
      and the ingest route rejects it before starting a task.
      Follow-ups: one end-to-end ingest with an operator's own GOG account, which is the
      step secure_link needs a credential for, and confirming Mac launch entries on it.
      Epic: the adapter resolves an entitled library (cursor paging, runtime and Fab
      filtering, catalog titles, per-product platforms from the account's own records),
      exchanges the pasted redirect JSON for launcher tokens with refresh rotation, and
      acquires a build by downloading and decoding the binary install manifest before
      streaming its chunk extents from the CDN into staging. The dashboard now offers
      per-product ingest (platform from the account's records, optional force) through
      the same task and depot path as GOG, behind product-id validation. Remaining: a
      live ingest with an operator's own Epic account, where the claims in a real
      manifest are checked against the files it stages.
      Ubisoft: ownership discovery and session auth are done. Acquisition into the depot
      is no longer planned: Ubisoft titles register as `store_client` games whose runner
      recipe points at the Ubisoft Connect client, so the demux socket client and the
      download path are out of scope. Remaining: configuration-YAML launch documents and
      an end-to-end registration check against a live account.
- [~] Runner recipes made real (ADR-0012). The `profile` shape is now validated on the
      server (`RunnerProfile`: direct/umu/store_client, exe, args, env, cwd, runnerId,
      storeClient), with an admin create/edit/delete form on the game page and a
      compatibility recording endpoint. Desktop fetches the recipe before launch and
      applies its profile, and records `works`/`broken` from the process exit. Remaining:
      live verification of a real launch and compatibility recording end to end.
- [~] Metadata providers with a manual fallback. Steam's public storefront is the first
      provider (`internal/metadata`: a `Provider` interface with `Search` and `Fetch`,
      no key and no account, which is why it suits a self-hosted instance). The game
      page carries a lookup box whose HTMX fragment lists app candidates; applying one
      copies the title, summary, description, release date, developers, publishers and
      genres onto the game and pulls the cover into the object store, so catalog art
      stays local and offline. Provenance lands in `games.metadata_provider`,
      `metadata_id` and `metadata_synced_at` (migration 00009); an empty provider means
      the row was entered by hand, and that path always works — with
      `GAMEDEPOT_METADATA=false` the panel says so instead of offering a lookup that
      cannot answer, and a failed or empty search points back at the form rather than
      reading as an error. Manual entry now covers every field a provider writes
      (release date, developers, publishers, tags), which the game form had omitted.
      Verified live against production Steam: search, fetch, field normalisation, cover
      import as a content-addressed object, and the redirect-flash path through the
      dashboard, repeatable behind `GAMEDEPOT_LIVE_METADATA=1`. That run surfaced a
      schema bug worth recording: `game_companies` was keyed on (game_id, company_id)
      while carrying a `role` column, so a self-published title lost its publisher
      silently under `LinkGameCompany`'s `ON CONFLICT DO NOTHING`. Migration 00010
      widens the key to include role, guarded by a `GAMEDEPOT_LIVE_DB=1` test that
      fails against the old constraint. Verified live again through the create path:
      creating from Steam's app 1062090 lands the title, summary, release date, cover as
      a content-addressed object, both Mechanistry roles and three genre tags, and a
      second attempt on a taken slug is refused back on the form.
      GOG is the second provider, and it needs no key and no login either: it reads the
      GOG is the second provider, needing no key and no login either: it reads the same
      public storefront APIs the store adapter already talks to —
      `catalog.gog.com/v1/catalog` for search and `api.gog.com/products/{id}` by id. Two
      measured behaviours shaped it. The catalog publishes developers, publishers, genres
      and a dotted `2012.04.17` release date only inside search results: there is no
      public by-id detail endpoint, and deriving a catalog query from the product slug
      proved unreliable, so a searched row is kept briefly and a cold fetch returns just
      title, cover and store URL rather than failing. And GOG orders by popularity, so
      "witcher 2" answers twenty games with The Witcher 2 last; the provider takes the
      page and ranks it by title match, which puts that row first. GOG publishes no
      blurb, so summary and description keep whatever the row already had. Covers prefer
      GOG's wide key-art JPEG over the storefront hero PNG: the hero is a 2.1 MB 1600x740
      PNG for a slot the client renders at 460/215, and all it adds is the title
      wordmark, which the library draws as text. Measured live that is 538 KB after a
      search or 327 KB on a cold fetch, both the same artwork. The by-id record's `logo`
      is a 100x60 wordmark and its icons are 128x128, so neither is offered as a cover:
      an earlier draft picked the 100x60 one. Both pages offer a source picker, and a
      candidate carries the source it came from so applying cannot silently re-read from
      another one. Verified live against production GOG
      behind `GAMEDEPOT_LIVE_METADATA=1`, and end to end through the dashboard: creating
      from product 1207658930 produced the full title, `2012-04-17`, an imported key-art
      cover, CD PROJEKT RED as developer and publisher, and three genre tags. Remaining:
      Epic. Its metadata sits behind the catalog service's bearer token, so the adapter's
      existing authorized GET is the right door, but the payload shape cannot be proven
      without an operator account, and writing a parser against a guess is worse than
      leaving it. This needs one live Epic login.
- [ ] Cache node for LAN and offline use. Deferred past version 1 by decision: v1 ships
      before any cache work starts (see the future-ideas section).

Exit criteria: a store title ingests without a local copy, and a save round-trips
between two devices.

## Version 1 delivery

What ships, and in what shape. Decided 2026-12-06.

- **Server: one Docker image.** Already built and covered by phase 6 — the binary embeds
  the dashboard assets and the migrations, and compose brings up the server and
  PostgreSQL together.
- **Desktop client: a Linux AppImage.** v1 ships one client artifact, for Linux. The
  server image and the AppImage are the whole production surface, and both are
  self-hostable on the homelab host this project is for. It comes from `pnpm tauri build`
  in `desktop/`, and `tauri.conf.json` now names `appimage` as its only bundle target
  instead of `all`: `all` also builds a `.rpm`, which needs `rpmbuild`, so a machine that
  can produce the shipped artifact would fail on one it does not ship. Expect near
  110 MB, because an AppImage carries its own WebKit and GTK runtime rather than
  borrowing the host's — that independence is the reason to ship one, and why a `.deb`
  of the same app measured 3 MB. It is a build product: `target/` is ignored and
  nothing is committed.

  Building it also showed the client still carried Tauri's template identity: the
  binary was `app`, the desktop entry read "A Tauri App", and Categories was empty,
  so an installed client would have presented itself as `app`. `mainBinaryName`, a
  `Game` category and real descriptions are set now, and the bundle identifier moved
  off the `.app` suffix Tauri warns conflicts with macOS bundle naming. That was safe
  to change today and will not be later: nothing reads the identifier (state lives at
  `config_dir()/gamedepot`, the keyring service is the literal `gamedepot-desktop`),
  so once a client is installed these become migrations.
- **Other client builds come later, gated on a production test.** macOS and Windows
  clients are built once the AppImage, the server image, and the store, save, runner and
  depot paths have all been run in production together. That is why the phase 5 and
  phase 7 items needing a live launch or a second platform still read `[~]`: they are
  waiting on that test, not on code. It is also why the Windows and macOS cloud-save path
  templates are written and unit-tested but unproven on real hosts.
- **The dashboard has two audiences now.** A normal account reaches
  `GET /dashboard/library` (what the instance holds, which of *their* devices
  installed it, their playtime and save slots), `GET /dashboard/activity` (their
  recent play, saves and installs, merged from three tables in the handler),
  `GET /dashboard/my-saves` (slots, version counts, and the head version's file
  count and size — read-only because a restore writes files onto a device) and
  `GET /dashboard/settings` (display name, own password change, own paired devices,
  a link to their own sessions). Covers reach a session through
  `GET /dashboard/objects/:id`, reusing the device API's handler: until then the
  dashboard could only show a cover as a uuid in a text field. Everything else stays
  admin-only, and these are the whole exempt list — each reads the caller's user id
  or the shared catalog, never another account's rows. A self-service password
  change verifies the current password and then deletes every session for the
  account, so an old browser cannot keep a valid cookie against a rotated secret;
  retiring a device uses `RevokeClientForUser`, because the unscoped
  `RevokeClient` would let any account unpair someone else's machine.
- **One palette across all three surfaces, and it is the mock's.** The dashboard, the
  desktop client and `~/Desktop/gamedepot-web-ui-mock` had drifted into three looks —
  the dashboard on Tailwind's zinc and lime, the mock on a hand-picked slate plus
  `#cff116`, and the client on the mock's lime with Steam's greys. The mock's tokens are
  now canonical: the dashboard redefines the zinc and lime steps in
  `web/static/input.css` under `@theme`, and the client declares the same values as
  `--gd-*` custom properties in `App.vue`. Redefining the steps rather than rewriting
  classes is deliberate — 24 templates were already written against them. Two things the
  steps could not carry: lime buttons needed `text-zinc-950` because the mock puts
  near-black on bright lime, and the nav's own `<style>` block hardcoded Steam blue for
  the active tab, which no palette override could reach.
- **The nav follows the mock's two tiers.** Library, Cloud saves and Activity sit on the
  global row for every account; the instance pages moved to a second tier that renders
  only for administrators, and the account menu separates *This account* from *Instance*
  the way the mock does. The brand links to `/dashboard` so a player keeps a route home —
  the nav test caught that the first cut had taken it away.
- **The cache node lands after v1**, not with it.

## Version 2

Deliberately deferred past the first release. These are scoped for v2, not the v1
phases above.

- [ ] Store-client handoff and compatibility-tool launch helpers (ADR-0012). v1 plays
      `direct` releases: native processes, or a Windows title through umu with a
      discovered Proton build. Starting a `store_client` release needs the rest, and it
      is v2 because each piece is provider research rather than plumbing: installing and
      registering the storefront in the title's prefix, writing install records derived
      from a legitimate install (never a dumped layout), launching through the client's
      own handler, and tracking the real game process so Stop and playtime are attributed
      to it instead of to the storefront. Emulator selection and per-tool configuration
      land here too.
- [ ] Move the release chunk size from 4 MiB to 1 MiB (or content-defined chunking),
      per the revisit trigger in
      [`docs/adr/0008-chunk-size.md`](docs/adr/0008-chunk-size.md). This is a
      `gamedepot-release` version bump with a migration note for existing objects.
- [ ] Serve the desktop client from the server (see below).

Exit criteria for v2: a title launches through a chosen emulator or compatibility tool,
one `store_client` title plays from a depot copy with its storefront's own entitlement
check answering, and that session reports Stop and playtime against the game process,
and new releases build at the smaller chunk size with cross-version reuse measurable.

### Desktop client served by the server

The launcher should be downloadable from the instance that runs it, not only from GitHub;
[Drop asked for the same thing](https://github.com/Drop-OSS/drop/issues/196) and never got
an answer. This is v2 because it depends on a release pipeline the first version does not
need.

- A downloads page that picks the installer for the visitor's OS, and the same artifacts
  reachable by direct URL for scripts.
- The Tauri 2 updater points at the server: `latest.json` plus target/arch artifacts under
  a mounted `clients/` volume, with the pubkey pinned in the app. No runtime fetch from
  GitHub, so an air-gapped or LAN-only instance still updates.
- The manifest is signed and the installer verifies it before running anything; the
  SHA-256 in the same document is a corruption check, not authenticity. This is the
  Zorven 4.2 lesson applied before it becomes a finding.
- Version skew is explicit: a server records which client versions it serves, and the
  client refuses an update older than itself.

Not in scope: building the client inside the server image, or serving macOS/Windows
installers from a Linux-only deployment without uploading them first.

## Future ideas

Recorded so they are not lost. These are not phases and have no exit criteria.

### Cache node

A small node between clients and the main server, so LAN parties and offline setups
pull bytes locally instead of over the WAN.

**Milestone 1: proxy node (plumbing, low risk)**

- A small image, either by extending the repo-root Dockerfile and compose file or by
  running a parallel service.
- Manifest and metadata requests are forwarded live to upstream. They are small, and
  forwarding keeps versions in sync automatically.
- Object requests are forwarded upstream. No caching yet.
- Client tokens are validated against upstream, so the node cannot act as an open
  proxy.
- The client gets a cache URL setting that overrides the server URL.

**Milestone 2: object cache**

- Content-addressed cache on the node's volume. A cached object cannot be stale because
  its name is the hash of its plaintext. Eviction means dropping a file, with no
  invalidation logic.
- LRU eviction against a disk quota.
- Serve on miss, proxying and filling the cache, or cache-only mode, serving only what
  is already resident.

**Milestone 3: admin control of what is cached**

- Dashboard action to pre-cache a game or version to node X, so the cache fills over the
  home connection before the LAN party.
- Pin games so they are never evicted. Everything else stays LRU.
- Node status view: disk usage, what is resident, cache hit and miss statistics.

**Placement:** after version 1. Decided 2026-12-06: v1 lands before any cache work
starts, so this stays an idea on the list rather than a phase, and no v1 exit criterion
depends on it. The cache is useful only once releases and object reads are stable, and
they are: see "Version 1 delivery".

**Design decision to settle first:** cache per chunk or per whole file. Per chunk is
what makes pre-caching and deduplication cheap, and the protocol already streams in
chunks, but it couples the cache to the release manifest. Whole file is simpler and
independent, at the cost of storing and moving more bytes than a client may need.
Current lean: per chunk, since objects are already the unit of transfer. Decide before
the manifest format is frozen in phase 4.

**Precedent:** this is exactly how Steam's community Lancache works, a read-through
per-chunk cache keyed by the content hash. Steam's own tooling (DepotDownloader) reaches
it with a single config switch, the same shape as the client cache URL override above.
The per-chunk lean is confirmed by that model: a cached object keyed by its hash is
never stale and needs no invalidation, so eviction is just dropping a file.

### Mesh and roaming

Handhelds leave the house, so one server URL is not enough. The plan is Tailscale,
Headscale and NetBird as transport, with the desktop holding a LAN endpoint and a mesh
endpoint and choosing between them. The detail lives in
[issue #9](https://github.com/cmspeedau/GameDepot/issues/9); two constraints belong here
because they shape the cache and save-sync work:

- **Relay state, not the metered flag.** A device can report an unmetered network while
  the mesh forces its traffic through a public relay. Read the path from the daemon
  (`CurAddr`/`Relay` in Tailscale, the relayed flag in NetBird) and treat relayed like
  metered: background chunk transfer pauses, saves and metadata continue. With plain
  WireGuard there is no daemon to ask, so measure RTT and throughput instead, as below.
- **Parallel endpoint probe.** Qualify LAN and remote together with a few hundred
  milliseconds per endpoint and take the first healthy answer, instead of falling back
  serially and waiting out a TCP timeout when a device leaves home Wi-Fi.

Bulk transfer belongs on a direct WireGuard path. An outbound HTTPS tunnel is a valid
access route for the dashboard and small metadata behind CGNAT, but it is one
multiplexed TCP stream capped by the relay host's uplink, not a substitute for a direct
path when moving depot objects.

### WireGuard: don't bundle it (decided)

The audience already runs the network. A homelabber self-hosting GameDepot has WireGuard
somewhere: OPNsense or pfSense, wg-easy, a `wg0` peer on a VPS, or Headscale/Tailscale/
NetBird when CGNAT makes plain WireGuard painful. Shipping a second WireGuard stack would
duplicate keys, compete for ports and routes, and demand a TUN driver on Windows for no
capability the operator does not already have. It is recorded here as considered and
rejected, not deferred.

GameDepot consumes the existing network instead of building one:

- Endpoints are URLs (a LAN IP, a WireGuard address, a mesh DNS name) and the client
  stores several and races them. It never creates a tunnel, holds a peer key, or touches
  routing.
- Keys, peers and NAT traversal stay with the operator's stack.
- The path policy from the mesh section still applies, but plain WireGuard has no daemon
  API to ask: no `Relay` field, no `CurAddr`. Detect empirically instead: RTT and
  first-chunk throughput against the endpoint, plus a per-endpoint "treat as metered"
  switch, because a WireGuard endpoint on a VPS is a relay even when the tunnel itself
  is direct and the OS reports the interface as ordinary Ethernet.
- Documentation should cover wg-easy, OPNsense and a single VPS peer, not a control
  plane.

A counterexample worth watching: Drop, the closest comparable project, embeds Tailscale in
its Tauri app (`desktop/src-tauri/tailscale`) instead of assuming the host already runs a
mesh. That changes what users come to expect, even if it is more software to ship.

If a self-contained direct path ever becomes a hard requirement (no external stack and
no public endpoint), QUIC with mutual TLS is a cheaper answer than embedding WireGuard:
no TUN, no root, and connection IDs survive an address change.
