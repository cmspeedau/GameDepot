# 0011: Ubisoft Connect ingestion, and the vendored protocol schemas

- Status: Accepted
- Date: 2026-11-18
- Deciders: maintainers

## Context

Ubisoft Connect was the second storefront with a working acquisition path in the
archived predecessor: about 1,400 lines of implementation and 1,000 of tests, covering
session auth, the entitled-library query, install-manifest decoding and slice download.
Three facts from that work decide the shape of the port.

1. **The HTTP acquisition hosts are gone.** The legacy product-config and manifest
   endpoints (`api-uplayv2.ubi.com`, `uplaypc-dns.ubi.com`) were probed dead in Nov 2026;
   DNS no longer resolves. Install content now arrives over the Ubisoft Connect "demux"
   socket: a WebSocket carrying protobuf envelopes, with signed slice URLs minted in
   batches. This is not a fallback any more; it is the route.
2. **Two public app ids, each with a reason.** `3ad0af50-…` is the widely published
   Connect PC client id. `f68a4bb5-…` is the one the v3 sessions API accepts for
   server-side logins: the web-club id sits behind Ubisoft's bot protection, which
   answers a 403 captcha before credentials are even checked, so using it looks like a
   bad password. Both are constants of the service, not secrets.
3. **Owned titles come from the launcher's GraphQL gateway.** The old
   `/v1/profiles/{uid}/ownedtitles` route 404s; the gateway
   `/v1/profiles/me/uplay/graphql` answers for a stored session ticket and includes
   names.

The install manifest itself is protobuf (`mg.protocol.download.Manifest`) behind a
   356-byte
header, gzipped for modern titles and raw zlib for older ones; slices are addressed by
SHA-1 under `slices_v3/<hex-char>/<SHA1>` and each slice's compression is detected by its
magic bytes. Content-addressed slices are the same shape as this project's depot objects,
so the mapping onto `internal/depot` is close to direct.

## Decision

- Port Ubisoft as a Go provider under `internal/store/ubisoft`, following the same
  contract GOG and Epic already implement (`store.Provider`), with demux socket
  acquisition rather than the dead HTTP path retained as anything more than a note.
- **Vendor the four protocol schema files** (`download.proto`, `demux.proto`,
  `download_service.proto`, `ownership.proto`) from `claabs/uplay-install-reverse` and
  `YoobieRE/ubisoft-demux-node`, both MIT, into `backend/proto/ubisoft/`, and generate Go
  types from them with `protoc-gen-go`.
  - Field numbers and names are the wire contract; a hand-written schema would be a guess
    about every field nobody has observed, and a wrong guess decodes silently into an
    empty manifest. Protobuf's own decoder is permissive, which makes silent
    mis-decoding the normal failure mode rather than a rare one.
  - ADR-0001 bars code from another game distribution project. These are protocol
    definitions published by reverse-engineering projects, not a distribution
    implementation, and MIT is an accepted license under `AGENT.md`. The provenance lives
    in `backend/proto/ubisoft/PROVENANCE.md` and `NOTICE`.
  - Upstream files are kept byte-identical: no `go_package` option is added to them.
    Import paths are passed on the command line instead, so `diff` against upstream stays
    meaningful.
- Session tickets and remember-me tickets go through the same sealing as every other
  store credential (`internal/secrets`), and a ticket Ubisoft rejects flags the
  connection instead of retrying it.
- **No Ubisoft cloud-save integration, in either direction.** The Connect client syncs
  saved games through its own service, and that service's schema is public enough to
  find. Reconciling two independent save histories is a different feature from the one
  this project's phase 7 built, and a title with both writers active can lose progress
  with nothing on either side able to tell. Out of scope: GameDepot neither reads nor
  writes Ubisoft's save cloud, and an operator who wants GameDepot saves for a title
  turns the provider's own sync off for it.
- 2FA, where Ubisoft challenges, is a first-class interactive step: the challenge travels
  in a 200 response with the fields the client needs to complete it, because an error
  body's custom fields can be stripped in production.

## Consequences

- One build step is added: `make proto` regenerates `internal/proto/ubi` and needs
  `protoc` plus `protoc-gen-go`. Generated files are committed, so a plain build needs
  neither tool.
- The repo now carries third-party schema text with attribution. If a future field-number
  change is needed, it is a divergence from upstream and must be justified against the
  live service, not against the schema's aesthetics.
- The predecessor's own ARCHITECTURE recorded that live verification against Ubisoft
  services was outstanding; its hermetic suites proved contract behaviour only. So this
  port inherits tests, not proof, and the first real ingest with an operator's Ubisoft
  account is the verification step, exactly as with GOG.
- Acquisition needs a long-lived WebSocket per task, batched URL minting with a 3600s TTL
  and re-mint on 403, and one fetch per slice even when several files share it. Those are
  the parts most likely to drift and the parts the port must make observable in the task
  log.
- Declining the save service also bounds what a store credential can do: it is offered
  only to the endpoints acquisition needs, so an abused or leaked token cannot reach a
  player's saved games on the provider side.

## Alternatives considered

- **Hand-write our own `.proto` files.** Zero third-party files, but every unobserved
  field becomes a guess, and a guessed field number decodes into nothing rather than into
  an error.
- **Keep the dead HTTP acquisition route.** It cannot work; the hosts do not resolve.
- **Skip Ubisoft and do Epic first.** Weighed first, then overtaken by events: Epic's
  decoder had no sample to validate against while Ubisoft had a complete path. A real
  Epic manifest was secured the same evening, so Epic is unblocked rather than parked,
  and Ubisoft still goes first because its path is the one already proven end to end.

## References

- `backend/proto/ubisoft/PROVENANCE.md`, `NOTICE`.
- ADR-0009 (the archive as specification), ADR-0010 (GOG platform handling).
- `claabs/uplay-install-reverse`, `YoobieRE/ubisoft-demux-node` (MIT schema sources).

### Reference sources and what may be taken from each

Ubisoft interoperability knowledge circulates in a handful of public repositories. They
are not equally usable, and the difference is licensing and provenance rather than
quality.

| Source | License | Provenance | Use |
| --- | --- | --- | --- |
| `YoobieRE`, `claabs/uplay-install-reverse` | MIT | hand-documented | vendored |
| `Starkka15/Optima` | GPL-3.0-or-later | Rust client | ideas only, no code |
| `UplayDB/Protobufs` | none | dumped from `upc.exe` | do not vendor |
| `Haoose/UPLAY_GAME_ID` | none | hand-curated ids | cross-check only |

`Optima`'s own `proto/` directory derives from the MIT work above but is published under
GPL, so it is not a source either: take the schema from the MIT originals or not at all.

An unlicensed repository is all-rights-reserved by default; public is not the same as
permissive. A schema reconstructed from Ubisoft's own binary adds a second objection on
top of that: it is derivative of a closed-source artifact, which is precisely the
provenance this project's AGPL choice is meant to keep out of its history. Where a
message field is needed and upstream MIT schemas do not carry it, derive it by observing
the live service or from an install on the operator's own machine, and record how.

Verified 2026-11-18: the vendored MIT set covers every message the acquisition flow needs
(`SignOwnershipReq/Rsp`, `OwnershipTokenReq/Rsp`, `GetBatchDownloadUrlsReq`, `UrlReq`,
`UrlRsp`, `InitializeReq/Rsp`, the embedded `configuration` blob, and `Manifest`/`Slice`
with `Chunk`), so the two unlicensed sources are not required for any planned work.

## Implementation status (2026-12-10)

The decision stands. This section records two things that were not known when it was
written, and changes none of its reasoning.

**A live ingest was already proven, in the predecessor.** One Consequences bullet above
says the predecessor recorded live verification as outstanding and that "the first real
ingest with an operator's Ubisoft account is the verification step". That step has since
happened: the operator ingested the smallest title in their Ubisoft collection into the
archived GameDepot. Corroborating code, read from the archive at `1d7a752`:
`server/server/api/admin/depot/ubisoft/ingest.post.ts` calls
`queueLocalUbisoftIngest` from `utils/depot/ingest-queue`, and
`server/scripts/probe-ubisoft-demux.ts` walks the whole live chain — ownership init, owned
games, manifests, ownership signature and token, `download_service` init, signed file URLs.
What is *not* in the repository is a record of the completed run itself: a finished ingest
lives in the instance's database and depot, not in the source tree, so the outcome is
operator-reported while the route is code-verified. Treat the demux path as proven, not as
untested.

**The port drifted in three places, all in the server layer.** The package implements what
this ADR decided; the handlers do not reach it. Each fix already exists and is called
nowhere:

- **2FA is a dead end.** `handleUbisoftConnect` discards the challenge ticket and redirects
  with a `2fa required` flash, and its own comment calls carrying the ticket "out of
  scope". This ADR decided 2FA is "a first-class interactive step". The completing call,
  `CompleteUbisoftTwoFactor` (`internal/store/ubisoft/client.go`), is implemented with the
  `ubi_2fa_v1 t=` header and unit-tested, but nothing in `internal/server` calls it. Since
  Ubisoft challenges most accounts, connect cannot succeed for them.
- **Sessions are never renewed.** `ubisoftClient` builds a client and returns, while
  `gogClient` and `epicClient` both wrap the same call in `renewIfExpiring`. The
  connection is stored with a 24-hour expiry, and both
  `RefreshUbisoftSession` and `LoginUbisoftWithRememberTicket` (the `rm_v1 t=` route this
  ADR's credential sealing was designed around) are unreferenced. A connection that
  succeeds therefore becomes a permanent "needs sign-in" a day later.
- **Ingest does not ingest.** `handleUbisoftIngest` creates the game, upserts a store
  product with no build or digest, writes a `store_client` recipe and redirects
  `registered`. `Client.Acquire`, which performs the demux acquisition this ADR exists to
  author, is unreachable from the dashboard — so the one capability the predecessor proved
  is the one the current UI cannot invoke.

Consequences of the drift, stated plainly: Ubisoft is today a **register-only** storefront
in this codebase, which is what ADR-0013 permits for a provider that cannot deliver
content — but Ubisoft *can* deliver content, so the accurate description is an unfinished
port rather than a deliberate limitation. Closing these three gaps is implementation work
against an accepted decision, not a new one.

- **The ownership gateway rejected the launcher app id.** Context above records two public
  app ids "each with a reason": `3ad0af50-…` as the Connect PC client and `f68a4bb5-…` as
  the sessions one. On a live account the first is accepted nowhere in this flow: the
  GraphQL ownership call sending it answered 401 `UNAUTHORIZED_APPLICATION` on
  2026-12-10, while the predecessor's `getUbisoftOwnedTitles` used the sessions id
  against the same gateway, and the demux socket carries no app id at all. Only
  `f68a4bb5-…` is needed, and the launcher id has been removed from the source rather
  than left as a tempting constant. The two-id distinction in Context was accurate about
  the *endpoints'* origins, not about which ones this project's calls may use.

Provenance, restated because it was asked: the schemas came from
`claabs/uplay-install-reverse` (install-manifest) and
`YoobieRE/ubisoft-demux-node` (demux socket, download service, ownership), both MIT, per
`backend/proto/ubisoft/PROVENANCE.md`. The predecessor's own architecture additionally
names `Starkka15/Optima` as an architecture reference only.
