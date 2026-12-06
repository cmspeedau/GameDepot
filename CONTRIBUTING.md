# Contributing

GameDepot is an independent project. It owns its schema, format and client contract, and
it does not accept code copied from another game distribution project.

Read [`AGENT.md`](AGENT.md) for engineering rules and [`ARCHITECTURE.md`](ARCHITECTURE.md)
for the internals before you start. [`ROADMAP.md`](ROADMAP.md) lists what is planned and
what already exists.

## Independence

- Write new code for this project. Do not copy or line-by-line translate another
  implementation.
- If a module solves a problem another project also solves, study the behaviour, write
  the design here, then implement it in this project's shape.
- Check the license of every dependency. AGPL-3.0, MIT, BSD and Apache-2.0 are
  acceptable. Record unusual terms in `NOTICE`.
- If any code is copied from an AGPL project, it stays AGPL and attribution is required.
  The simplest rule is not to copy.

## Before you start

- Check the roadmap phase your change belongs to.
- For a schema change, a client contract change or a depot format change, open an issue
  or write an ADR first.
- For anything larger than a bug fix, say what you plan to do before writing it.

## Setup

```bash
# server, once backend/ exists
cd backend
go build ./...
go test ./...

# desktop UI
cd desktop
pnpm install
pnpm dev

# desktop shell
cd desktop/src-tauri
cargo check
```

Start PostgreSQL with the compose file in `deploy/` (`docker compose up -d db` from that
directory), or point `DATABASE_URL` at any PostgreSQL 13 or newer instance. To run the
whole stack, including the server image, use `docker compose up -d --build`.

### Building the Linux client artifact

Version 1 ships the desktop client as one AppImage, so that is the only bundle target in
`tauri.conf.json`. Pinning it rather than leaving `all` is deliberate: `all` also builds
`.deb` and `.rpm`, and a `.rpm` needs `rpmbuild` present, so a machine that can build the
shipped artifact would otherwise fail on one it does not ship.

```bash
cd desktop
pnpm install
pnpm tauri build
```

Prerequisites are the GTK and WebKit development libraries the client links against
(`libwebkit2gtk-4.1-dev`, `libgtk-3-dev` and their dependencies on a Debian-family box),
and network access the first time, because Tauri fetches `linuxdeploy` and its AppImage
plugin instead of assuming they are installed.

The result is
`desktop/src-tauri/target/release/bundle/appimage/gamedepot_<version>_amd64.AppImage`.
`target/` is ignored, so it is a build product, not a committed artifact.

Expect something near 110 MB, which is not our code: an AppImage carries its own runtime,
and the bundle is dominated by `libwebkit2gtk-4.1.so` (~94 MB),
`libjavascriptcoregtk-4.1.so` (~39 MB) and ICU data (~31 MB). A `.deb` of the same app
measured 3 MB in an earlier build, because it leaves those libraries to the host; it is
no longer produced here, since v1 ships the AppImage. Shipping one trades download size
for running on a distro nobody packaged for, which is the point of the decision.

To inspect the artifact without a display server, unpack it rather than run it:

```bash
./gamedepot_<version>_amd64.AppImage --appimage-extract
```

Mounting one needs FUSE, which a container usually lacks; extraction needs neither, and
`APPIMAGE_EXTRACT_AND_RUN=1` does the same for a run that must happen headless.

Two checks are worth running on a fresh build. `ldd` on the extracted
`usr/bin/gamedepot` should report nothing missing, which is what "carries its own
runtime" means in practice; and running the AppImage with no `DISPLAY` should fail inside
GTK rather than with a loader error, which shows the bundled libraries resolve. Both hold
for `pnpm tauri build` output today.

## Branching

- `main` is the default branch and should always build.
- Branch before you change anything: `feature/<slug>`, `fix/<slug>` or `chore/<slug>`.
- Keep slugs short and lowercase.
- Rebase on `main` before opening a pull request.

## Commits

```text
feat: serve depot objects with immutable cache headers
fix: reject duplicate paths in a release manifest
docs: add the client API reference
refactor: split session lookup from CSRF validation
test: add manifest digest fixtures
```

- One logical change per commit.
- The body explains why and any contract consequence.
- Never commit secrets, tokens, database dumps or personal data.
- Never commit generated depot objects or test data larger than a few hundred kilobytes.

## Pull requests

- Target `main`.
- Fill in the template: what changed, why, how it was verified, and any contract impact.
- Keep the diff focused. Move unrelated cleanup into its own pull request.
- Link the roadmap item or issue it closes.
- A pull request that changes a wire format needs fixture tests in the same pull request.

## Verification

| Change | Run |
| --- | --- |
| Go code | `go build ./... && go vet ./... && go test ./...` |
| SQL or queries | `sqlc generate`, then handler tests |
| Dashboard templates | compile Tailwind, load the page, submit a form |
| Desktop UI | `pnpm build` (runs `vue-tsc --noEmit` first, then Vite) |
| Desktop Rust | `cargo check && cargo test` |
| Depot or manifest code | fixture tests, plus an integrity run |

If a check fails for a reason that predates your change, say so rather than skipping it
silently.

## Contracts

These are documented in this repository and must change deliberately:

- The schema in `backend/sql/migrations`.
- The client API in `docs/CLIENT-API.md`.
- The `gamedepot-release` manifest and object layout in `ARCHITECTURE.md`.
- The session cookie, token storage and pairing flow.

A change to any of them updates the document, the code and the tests in one pull request.

## Review

- Reviewers check the design and the contract before the style.
- A maintainer merges. Do not merge your own pull request unless you are the sole
  maintainer.
- Squash or rebase to keep `main` linear, unless multi-commit history is meaningful.

## License

Contributions are licensed AGPL-3.0-only, matching the project. By opening a pull
request you confirm you have the right to submit the code under that license.
