# Yeetcraft integration

Integration architecture and ownership between the [Yeetcraft](https://github.com/Nikolaj-Hvitfeldt/Yeetcraft) web application and the standalone [yeetcraft-companion](https://github.com/Nikolaj-Hvitfeldt/yeetcraft-companion) desktop companion.

| | |
| --- | --- |
| **Status** | Companion Phases 2, 4, and 5 merged to `dev`. Yeetcraft ingest (Phase 3) and website review (Phase 5) merged to Yeetcraft `dev`. Verified together on a local server; not yet run against the hosted backend |
| **Last updated** | 2026-12-01 |

This document describes **how the two products relate**. It is **not** a
second API contract. The approved ingest wire spec is
[Yeetcraft `contracts/companion/v1/CONTRACT.md`](https://github.com/Nikolaj-Hvitfeldt/Yeetcraft/blob/dev/contracts/companion/v1/CONTRACT.md)
(v1, frozen; implemented by the Yeetcraft backend). For companion phasing, see
[IMPLEMENTATION_PLAN.md](./IMPLEMENTATION_PLAN.md).

---

## Repository responsibilities

### `./yeetcraft` (Yeetcraft)

| Owns | Does not own |
| ---- | ------------ |
| React/Vite PWA frontend (Vercel) | Combat-log capture or parsing |
| Go backend (`backend/cmd/server`, chi + pgx) | Local SQLite on user machines |
| PostgreSQL / Supabase (canonical server data) | Desktop packaging or Wails UI |
| Public read routes and current write auth | Companion install lifecycle |
| Browser write routes (`PATCH /api/stats/batch`, website corrections and review) and the companion ingest route | |

**Implemented on Yeetcraft `dev`:**

- Companion ingest endpoint `POST /api/companion/v1/deaths/batch`, its own
  `COMPANION_API_KEY`, event tables, and aggregate reconciliation (Phase 3,
  Yeetcraft PR #8)
- Website corrections (`death` / `yeet` / `ignored`) and the review queue for
  held uploads (Phase 5, Yeetcraft PR #9)

Yeetcraft [`docs/API.md`](https://github.com/Nikolaj-Hvitfeldt/Yeetcraft/blob/dev/docs/API.md) is the source of truth for its
routes and authentication.

**Contract review (Phase 1, WP1–WP5):**

- Canonical contract at `../yeetcraft/contracts/companion/v1/`
- Companion producer review at [`CONTRACT_V1_WP1_REVIEW.md`](./CONTRACT_V1_WP1_REVIEW.md)
- Derived-fixture checksum strategy at [`CONTRACT_V1_DERIVED_FIXTURES.md`](./CONTRACT_V1_DERIVED_FIXTURES.md)

### `./yeetcraft-companion` (this repository)

| Owns | Does not own |
| ---- | ------------ |
| Locating and monitoring the WoW combat log | Website, frontend, or PostgreSQL |
| Parsing and normalizing relevant log events | Server-side authentication policy |
| Run, dungeon, boss, player, and death inference | Canonical API contract source of truth |
| Local SQLite state, retry, and upload coordination | Yeetcraft aggregate authority rules |
| Local review experience | Hosted API deployment |
| Desktop packaging and future Wails UI | |

---

## Integration boundaries

```text
WoW client → combat-log files → Companion (local SQLite)
                                      ↓
                               HTTPS JSON (companion ingest API v1)
                                      ↓
                               Yeetcraft Go API → PostgreSQL
                                      ↓
                               Browser PWA (public GET)
```

Hard rules:

- **No cross-repository Go imports.** Module: `github.com/Nikolaj-Hvitfeldt/yeetcraft-companion`.
- **No direct PostgreSQL access** from the companion (no Supabase client, no connection strings to Yeetcraft's database).
- **No runtime dependency** on sibling source paths, build artifacts, or shared local files.
- **No sharing of database files** between products (companion SQLite ≠ Yeetcraft PostgreSQL).
- **Communication only through the versioned HTTP API.**
- **Independent products:** each repository must build, test, and deploy on its own.

Cross-repository features require an **explicit task scope** with separate changes, validation, and commits per repository. See [AGENTS.md](../AGENTS.md).

---

## Tracked and untracked party members

A Mythic+ group contains five players. Yeetcraft initially recognizes four
configured tracked characters; the fifth player is normally an untracked party
member.

The companion's low-level CSV parser must remain roster-neutral. Identity
filtering belongs after normalization, where the companion can apply configured
tracking rules without corrupting the underlying event shape.

| Identity class | Local behavior | Upload behavior |
| -------------- | -------------- | ---------------------- |
| Configured tracked character | Retain normalized death evidence needed for review | Uploaded as a structured event keyed by GUID; Yeetcraft resolves the GUID through `characters.guid` or holds the event as `needs_review` (`unknown_character`) |
| Untracked party member | Keep only anonymized context when required to understand a run | Never upload name, realm, GUID, or death statistic |

An untracked party member must not be created automatically as a Yeetcraft
player and must not contribute to Yeetcraft death totals. **WP1 locked:**
GUID-first mapping to configured tracked identities; unmapped GUIDs are
`unknown` / `needs_review`. Yeetcraft resolves GUIDs through
`characters.guid`; an editor links an unknown GUID to a character on the
website review page.

### One installation per tracked character

**Decision (2026-12-01):** run one companion installation per tracked
character. Each tracked GUID must appear in exactly one installation's
`YEETCRAFT_TRACKED_GUIDS`; normally each player tracks only their own
character(s) on their own PC.

Reason: the contract's `clientRunId` and `clientEventId` hash the
`challengeModeStartInstant` and `deathInstant` that this companion reads from
its own combat log. Those timestamps carry no zone and come from the local
clock; the companion converts them with `WOW_LOG_TIMEZONE`. Two PCs logging the
same key a few milliseconds apart (or with different timezone settings)
therefore produce different IDs. Yeetcraft deduplicates on `clientEventId`, so
the same death tracked by two installations is accepted twice and counted
twice in the totals.

This is an operating rule, not an enforced check: the companion cannot see
other installations. It prints a reminder at startup when upload is enabled.
Making cross-installation deduplication work would need a coarser or
tolerance-based run identity, which is a change to the frozen contract hash
recipe (Yeetcraft-owned, not planned).

---

## Contract ownership

| Item | Owner | Location |
| ---- | ----- | -------- |
| Canonical companion API contract | **Yeetcraft** | `../yeetcraft/contracts/companion/v1/` (canonical; this repo must not copy it as source of truth) |
| Recorded canonical checksums | Companion (derived record) | [`testdata/contract/v1/CANONICAL_CHECKSUMS.sha256`](../testdata/contract/v1/README.md); strategy in [`CONTRACT_V1_DERIVED_FIXTURES.md`](./CONTRACT_V1_DERIVED_FIXTURES.md) |
| Derived client fixtures / generated types | Companion | None: tests read the canonical files at test time. Any future copy is never an alternate source of truth |
| Phase 2 file map | Companion | [`PHASE_2_FILE_MAP.md`](./PHASE_2_FILE_MAP.md) |
| Phase 3 file map | Yeetcraft | [Yeetcraft `contracts/companion/v1/IMPLEMENTATION_MAP.md`](https://github.com/Nikolaj-Hvitfeldt/Yeetcraft/blob/dev/contracts/companion/v1/IMPLEMENTATION_MAP.md) |

Contract changes may require **separate pull requests** in both repositories (schema in Yeetcraft, client and tests in companion). Coordinate version bumps explicitly.

**Do not treat this file or companion docs as the contract.** Ingest wire,
payloads, acknowledgement, and errors:

- [Yeetcraft `contracts/companion/v1/CONTRACT.md`](https://github.com/Nikolaj-Hvitfeldt/Yeetcraft/blob/dev/contracts/companion/v1/CONTRACT.md)
  (canonical; frozen and implemented)
- Companion §5 is a pointer plus Phase 4 retry notes, not an alternate schema:
  [IMPLEMENTATION_PLAN.md §5](./IMPLEMENTATION_PLAN.md#5-versioned-ingest-api)
- [IMPLEMENTATION_PLAN.md §4](./IMPLEMENTATION_PLAN.md#4-core-data-model) is
  the pre-Phase 3 table design. The implemented schema is Yeetcraft
  [`backend/db/schema.sql`](https://github.com/Nikolaj-Hvitfeldt/Yeetcraft/blob/dev/backend/db/schema.sql) (ingest semantics follow the contract and
  [Yeetcraft ADR 001](https://github.com/Nikolaj-Hvitfeldt/Yeetcraft/blob/dev/docs/adr/001-post-ingest-classification-and-corrections.md) /
  [ADR 002](https://github.com/Nikolaj-Hvitfeldt/Yeetcraft/blob/dev/docs/adr/002-revision-protected-adjustment-ledger.md))

Contract tests read `../yeetcraft/contracts/companion/v1/` from a sibling
checkout (or `YEETCRAFT_CONTRACT_DIR`) and verify every file against the
recorded checksums. Without a checkout they skip locally. A sibling checkout
at a different Yeetcraft commit makes them fail with a checksum mismatch; then
point `YEETCRAFT_CONTRACT_DIR` at the pinned commit's `contracts/companion/v1`.
CI checks the
contract out read-only at a pinned Yeetcraft commit and requires it (see
[`testdata/contract/v1/README.md`](../testdata/contract/v1/README.md)). The
compiled companion never needs the contract at runtime.

---

## Yeetcraft behavior the companion relies on

Yeetcraft [`docs/API.md`](https://github.com/Nikolaj-Hvitfeldt/Yeetcraft/blob/dev/docs/API.md) is the source of truth for routes
and authentication. Checked against Yeetcraft `dev` on 2026-12-01:

| Area | Behavior |
| ---- | -------- |
| Stack | Vite React PWA → Go (chi) API → PostgreSQL (typically Supabase) |
| Hosting | Frontend on Vercel; backend on Render (free tier may sleep) |
| Companion ingest | `POST /api/companion/v1/deaths/batch`, authenticated with `COMPANION_API_KEY` only, rate limited (429 with `Retry-After`) |
| Fail-closed | Missing `COMPANION_API_KEY`, or one shorter than 32 characters, makes the companion route return **503** |
| Browser writes | `API_KEY` (a different key) protects `PATCH /api/stats/batch`, website corrections, and the editor review routes |
| Hosted rollout | Yeetcraft keeps companion writes off in production until its migration 005 is applied to the hosted database ([Yeetcraft `IMPLEMENTATION_MAP.md`](https://github.com/Nikolaj-Hvitfeldt/Yeetcraft/blob/dev/contracts/companion/v1/IMPLEMENTATION_MAP.md)) |

---

## Integration status

The companion uploader (Phase 4, [PHASE_4_UPLOAD_QUEUE.md](./PHASE_4_UPLOAD_QUEUE.md))
is **off unless `YEETCRAFT_API_BASE_URL` is set**. It was verified end to end
against Yeetcraft PR #8 (ingest) and PR #9 (website review) on a local server
and a disposable `_test` database
([Phase 4 run](./PHASE_4_UPLOAD_QUEUE.md#local-end-to-end-run-against-yeetcraft-pr-8),
[Phase 5 alignment](./PHASE_5_LOCAL_REVIEW.md#alignment-with-the-website-review-yeetcraft-pr-9)).
It has not run against the hosted backend.

- With upload disabled, the companion performs **no server writes**; events wait
  in the local outbox.
- Against a server without the route, requests get 404 and are retried with
  backoff; nothing is lost or quarantined.

---

## Local development

Typical sibling layout (paths are examples, not requirements):

```text
Repositories/
├── Yeetcraft/              # website + backend + PostgreSQL schema
└── yeetcraft-companion/    # this repository
```

A **multi-root Cursor workspace** may open both folders together. That is a developer convenience only — not a monorepo.

| Activity | Allowed in companion tasks | Requires explicit Yeetcraft scope |
| -------- | -------------------------- | --------------------------------- |
| Read `../yeetcraft` for API, schema, auth patterns | Yes | — |
| Modify Yeetcraft source, migrations, or contracts | No | Yes |
| Run Yeetcraft backend locally for manual testing | Yes (operator choice) | — |

The installed companion on a user's PC talks to a **configured API URL only**. It does not need the Yeetcraft repository at runtime.

---

## Runtime environments

| Environment | Yeetcraft API (example) | Companion config |
| ----------- | ----------------------- | ---------------- |
| Local dev | `http://localhost:8080` | `YEETCRAFT_API_BASE_URL` (API origin; plain http allowed only for localhost) + `COMPANION_API_KEY` |
| Production | `https://<your-render-service>.onrender.com` (placeholder) | Same variable; user- or deployer-supplied |

Placeholders only — do not commit real URLs with embedded secrets.

| Concern | Notes |
| ------- | ----- |
| Production backend | Hosted on Render; **free tier may sleep**, causing cold-start latency |
| Companion retry | 90 s request timeout; capped exponential backoff 5 s → 15 min with jitter; `Retry-After` honoured — see [IMPLEMENTATION_PLAN.md §7.2](./IMPLEMENTATION_PLAN.md#72-render-cold-start-strategy) |
| Credentials | `COMPANION_API_KEY` (or `COMPANION_API_KEY_FILE`) — the dedicated companion key, never the browser `API_KEY`; never logged |
| Local SQLite | `COMPANION_DB_PATH` (default `./data/companion.db`); companion-only; never shared with Yeetcraft |

---

## Authentication

### Current (Yeetcraft website editing)

The PWA uses a shared secret unlocked via browser `?token=` and sent as `X-API-Key` on `PATCH /api/stats/batch`. This flow is **browser UX**, not a model for desktop credential storage.

### Companion credential (Phase 4)

**WP1 locked:** companion ingest uses a separate server env var
`COMPANION_API_KEY` and dedicated middleware. It does **not** reuse browser
`API_KEY`. A missing, empty, or too-short (under 32 characters)
`COMPANION_API_KEY` fails closed with **503** on the companion route. Headers: `X-API-Key` or `Authorization: Bearer`.

MVP uses one shared group key (leaked key can submit for any tracked GUID;
rotation revokes all installations). Per-installation principals are deferred.

Headless companion (Phase 4): `COMPANION_API_KEY` environment variable, or
`COMPANION_API_KEY_FILE` naming a local file outside Git, sent as `X-API-Key`.
401/403 pause all uploads until `yeetcraft-companion retry` or a restart.
Windows Credential Manager with the Wails shell remains a Phase 6 decision. The companion
must **not** assume the browser `?token=` flow transfers unchanged to a desktop
app.

---

## Manual edits and aggregate consistency

**Requirement:** Event-derived companion uploads must **not silently double-count** data that was entered manually or migrated from legacy aggregates.

**Canonical reconciliation** is Yeetcraft
[ADR 002](https://github.com/Nikolaj-Hvitfeldt/Yeetcraft/blob/dev/docs/adr/002-revision-protected-adjustment-ledger.md)
(derived totals + immutable legacy baseline + one replaceable manual
adjustment; `409 stale_revision`). Older target-design notes remain in the
implementation plan and must not override the ADR:

- [§11 — Manual edits, historic data, and aggregate consistency](./IMPLEMENTATION_PLAN.md#11-manual-edits-historic-data-and-aggregate-consistency)
- [§11.1 — Compatibility strategy](./IMPLEMENTATION_PLAN.md#111-compatibility-strategy)

Yeetcraft implemented ADR 002 in its Phase 3 (the ADR's status line has the
details, including what is still open). The companion never writes aggregates;
it only sends death events.

Website-owned classification (ADR 001): a detected real death starts as
`death` on ingest; `yeet` / `ignored` are Yeetcraft website corrections, not
companion wire. A correction moves one aggregate count atomically and must
never increase total mistakes. Detector suggestions cannot overwrite a
confirmed website classification.

---

## Open questions

Phase 1 locked the ingest wire and ADRs. Do not treat the rows below as
unresolved protocol. Combat-log unknowns stay in
[COMBAT_LOG_CAPABILITIES.md](./COMBAT_LOG_CAPABILITIES.md).

| Topic | Status |
| ----- | ------ |
| API contract format | **Locked** — Markdown + JSON Schema draft 2020-12 + synthetic examples in Yeetcraft `contracts/companion/v1/` |
| Authentication | **Locked** — `COMPANION_API_KEY`; per-installation principals deferred |
| Player and character identity | **Locked** — GUID-first; client-side tracked filter; `resolved`/`unknown`; resolved through Yeetcraft `characters.guid` |
| Duplicate detection | **Locked** — `batchId` in body; SHA-256 recipes; replay vs `batch_conflict` / `event_id_conflict` |
| Manual-data migration | **Locked** in [ADR 002](https://github.com/Nikolaj-Hvitfeldt/Yeetcraft/blob/dev/docs/adr/002-revision-protected-adjustment-ledger.md) (legacy baseline + replaceable adjustment). Implemented in Yeetcraft. |
| Classification corrections | **Locked** in [ADR 001](https://github.com/Nikolaj-Hvitfeldt/Yeetcraft/blob/dev/docs/adr/001-post-ingest-classification-and-corrections.md). Website-owned; not companion wire. Implemented in Yeetcraft. |
| API version compatibility | **Locked** — path `v1` and `schemaVersion: 1` must agree; see `CONTRACT.md` retry guidance |
| Packaged retention UI | Later. Contract already forbids raw-log upload. |

---

## Security and privacy

- Never commit credentials, tokens, raw combat logs, or SQLite databases.
- Upload **structured, minimal events** only — never full combat-log files unless a future approved contract explicitly requires it.
- Redact secrets from diagnostics, examples, and error messages.
- Companion local data stays on the user's machine; Yeetcraft PostgreSQL holds canonical accepted server state only.

---

## Out of scope for this repository

- Implementing Yeetcraft API routes, migrations, or contract files
- Changing Yeetcraft authentication middleware
- Defining the canonical schema (Yeetcraft owns `contracts/companion/v1/`)

If a companion task requires Yeetcraft changes, stop and describe the cross-repository work instead of editing `./yeetcraft` without scope.

---

## Related documentation

- [IMPLEMENTATION_PLAN.md](./IMPLEMENTATION_PLAN.md) — phased roadmap; §5 points at the canonical ingest contract
- [PHASE_2_FILE_MAP.md](./PHASE_2_FILE_MAP.md) — Phase 2 companion file map and acceptance evidence
- [PHASE_4_UPLOAD_QUEUE.md](./PHASE_4_UPLOAD_QUEUE.md) — Phase 4 upload queue design, test evidence, and remaining end-to-end work
- [PHASE_5_LOCAL_REVIEW.md](./PHASE_5_LOCAL_REVIEW.md) — Phase 5 local review, path audit, and alignment with the website review
- [CAPTURE_REVIEW_FIXES.md](./CAPTURE_REVIEW_FIXES.md) — capture and CLI fixes from the 2026-12 review, with their assumptions
- [CONTRACT_V1_DERIVED_FIXTURES.md](./CONTRACT_V1_DERIVED_FIXTURES.md) — checksum / drift strategy
- [CHARACTER_AND_ENCOUNTER_HANDOFF.md](./CHARACTER_AND_ENCOUNTER_HANDOFF.md) — identity/encounter evidence and the Phase 0 cross-repository handoff (historical)
- [COMBAT_LOG_CAPABILITIES.md](./COMBAT_LOG_CAPABILITIES.md) — combat-log research (Phase 0)
- [AGENTS.md](../AGENTS.md) — agent boundaries and verification checklist
- [README.md](../README.md) — companion purpose, build, and current status
