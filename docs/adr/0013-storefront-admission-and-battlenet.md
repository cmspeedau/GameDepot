# 0013: Storefront admission, and why Battle.net is not a connector

- Status: Accepted
- Date: 2026-12-10
- Deciders: maintainers

## Context

Three storefronts are wired — GOG, Epic, Ubisoft Connect — each implementing
`store.Provider` (`internal/store/store.go`): `Library` to list what the account owns,
`Acquire` to download and stage a build, and optionally `BuildLister` to answer "is there
anything newer" without downloading. Ingest depends on all three; a provider that can
only do the first produces a library entry that can never become a release.

The question came up whether Battle.net joins them. What the public surface actually
offers:

1. **The Streaming Provider Service** is `GET /streaming/titles`, requiring the
   `streaming.titles` and `openid` scopes, and its entire response is
   `{ "titles": [ { "id": <int>, "name": <string> } ] }`. That is a list of names: no
   build, no manifest, no content URL, no platform, no install path. Blizzard documents
   it as the mechanism for **cloud gaming partners** to ask which titles a player may
   launch, so it is scoped to a partner class an individual operator is unlikely to hold.
2. **Credentials are per-registration.** Epic and GOG publish launcher client ids that
   any client may embed (`internal/store/epic/epic.go:43`,
   `internal/store/gog/gog.go:39`), so connecting costs the operator nothing. Blizzard
   issues an app's client id and secret only to a registered developer application, so
   the connector would be inert until an operator creates one — and on 2026-12-10 the
   maintainers do not have such an account.
3. **The launcher's own API is not a server-side option.** Battle.net's `Agent.exe`
   exposes `GET /game/{product}` returning `install_dir`, `installed`, `local_version`,
   `selected_locale` and `binary_launch_path` — genuinely the data a library wants. But
   it binds `127.0.0.1` on a Windows desktop, hands out a session token from `GET /agent`,
   and its router authorises callers by **digital signature and process id**, returning
   403 to anything else. It is the launcher talking to itself on the user's machine, not
   an API this server can reach.
4. **Undocumented routes exist and are disclaimed.** `account.battle.net/api/games-and-subs`
   returns owned products inside a browser session. Blizzard's own forums answer on the
   subject is that only developer-portal endpoints are public and others "might be against
   the ToS".

Evidence caveat, stated because it matters to anyone re-checking this: the two
developer-portal pages are Angular SPA shells that return 3,632 bytes of markup with no
documentation text, so they could not be read programmatically on 2026-12-10. The SPS
request shape and response fields above come from a maintained third-party client
(`FuzzyStatic/blizzard`, `sps.go` and `sps/sps.go`) and the Agent surface from wowdev.wiki's
reverse-engineered notes, both cited below. Nothing here was confirmed against the portal
itself, and if Blizzard documents a different shape, this record is the thing to correct.

The recurring shape of the question — "can we add store X?" — is what needs deciding, not
this one storefront.

## Decision

**Admit a storefront to ingest only when a public, authenticated API returns all three of:
what the account owns, a build manifest identifying that ownership, and content the
instance can fetch.** A storefront that returns the first but not the second and third is
registered as a `store_client` game with no build, or not offered at all. Undocumented
endpoints are not a basis for a connector.

Battle.net is **not added**. No code, no migration, no configuration key, and no entry on
the stores page.

Register-without-ingest is kept as a legitimate mode, because it is what a storefront that
answers "what do you own" but not "give me the bytes" can honestly support; the launcher
retains entitlement and files, and GameDepot records the title so it can be launched and
tracked.

## Consequences

- **Easier:** "can we add this store" becomes a three-part check with a recorded answer,
  instead of a fresh investigation each time a storefront is mentioned. The failure mode
  it prevents is specific and has already happened elsewhere in this project: a provider
  that lists titles but cannot produce a build yields a library entry that silently never
  becomes a release, which reads as a broken ingest rather than an unsupported store.
- **Harder:** nothing. No code exists for Battle.net, so nothing is maintained, and no
  operator-visible control offers a path that cannot complete.
- **Deliberately given up:** Battle.net library entries entirely. Under the register-only
  mode they would be names without versions, launch recipes pointing at a client this
  project does not drive, and no update checks — a storefront in the UI that does less
  than the manual "add a game" flow next to it, while implying parity.
- **Reopen this record when** Blizzard documents an entitlement or download endpoint, or
  when a separate decision is written about the desktop reading a launcher's local state
  on the user's machine. The second is a `library_detections` question, not a store
  connector, and would need its own ADR before any code.
- **Also noted, not decided here:** ADR-0011 has an implementation-status section dated
  2026-12-10 recording that the shipped Ubisoft connect discards the 2FA ticket ADR-0011
  accepted as a first-class interactive step, never renews its session, and registers a
  `store_client` game instead of running the acquisition it authorised. Those are unfinished
  port work against an accepted decision, not a gap in this one.

## Alternatives considered

- **Port the undocumented launcher routes for full parity.** Rejected on the ToS
  disclaimer alone it invites a connector that breaks whenever Blizzard changes a route it
  never promised, with no contract to test against.
- **Register-only via SPS, behind new config keys.** Rejected as worse than nothing: it
  needs an operator to register a Blizzard app and obtain a partner scope, and in exchange
  yields a list of names that can never ingest. The cost lands on the operator while the
  benefit is unavailable to them.
- **Device-side detection through the Agent API from the desktop client.** Genuinely
  interesting and the only route to real install paths, but it is the detections surface
  rather than a storefront connector, and the signature/PID gate means it works only as a
  process the launcher trusts on that machine. Deferred to its own decision.
- **Say nothing and leave it unrecorded.** Rejected: the investigation took a morning and
  its negative result is the useful part.

## References

- `community.developer.battle.net/documentation/streaming-provider-service` and
  `.../battle-net/oauth-apis` — both are Angular SPA shells returning 3,632 bytes of
  markup with no documentation text, unreadable programmatically on 2026-12-10.
- `FuzzyStatic/blizzard` — `sps.go` for the endpoint path and scopes, `sps/sps.go` for
  the response struct (`titles` of `id`, `name`). Maintained third-party client; the
  nearest thing to a machine-readable statement of the shape.
- `wowdev.wiki/Agent` — reverse-engineered notes on the launcher's local API: default
  port, `GET /agent` token, signature and process-id authorisation, and the
  `/game/{product}` fields.
- `us.forums.blizzard.com` thread "Fetching a user's owned games" (id 53759) — only
  developer-portal endpoints are public; others may breach the ToS.
- ADR-0009 (the archive as specification), ADR-0010 (GOG platform handling), ADR-0011
  (Ubisoft ingestion — the contrast case, a storefront that does have a content route),
  ADR-0012 (launch posture and DRM).
- `internal/store/store.go` (`store.Provider`), `internal/store/epic/epic.go:43` and
  `internal/store/gog/gog.go:39` (embedded public client ids).
