# Phase 5 — local review (companion side)

> **Status:** implemented on branch `claude/phase-5-companion-review-df6181`
> (2026-12-01) and covered by unit and CLI tests. The website side of Phase 5
> (death / yeet / ignored classification, corrections that preserve totals) is
> Yeetcraft work and is not part of this branch.

Phase 5's exit criterion on the companion side is: **ambiguous events cannot
silently disappear.** Every captured death ends in a state that `status` and
`review` show, and nothing is dropped or marked done without a server
acknowledgement or an explicit, audited operator action.

---

## Who owns what

| Concern | Owner | Notes |
| ------- | ----- | ----- |
| `death` / `yeet` / `ignored` classification | **Yeetcraft website** ([ADR 001](../../yeetcraft/docs/adr/001-post-ingest-classification-and-corrections.md)) | The only classification authority. Corrections move one count and never raise total mistakes. |
| What gets uploaded | Companion | Every death with a canonical ID uploads as a plain death: no `category` field, server default `death`. Never `yeet`, `ignored`, or `possible_yeet`. |
| Server-side review (`needs_review` quarantine: unknown character, unmapped map, season) | Yeetcraft | The companion shows the code and lets you `requeue` after the mapping is fixed. |
| Local review (held deaths, failed or quarantined uploads, local ignore) | Companion | Local state only. A local `ignore` means "do not send this"; it is not a website `ignored` classification. |
| Cause confidence and `possible_yeet` | Companion, **local hints only** | Shown in `review` and `status`. They never change the payload, never set a category, and never override the website. |
| Per-cause `confidence` in the payload | Companion detector (unchanged since Phase 2) | Evidence quality as the contract defines it; the local event-level confidence below is a separate, display-only value. |

## Audit: every path a captured death can take

| Path | Where it ends | Shown by | Leaves by | Test |
| ---- | ------------- | -------- | --------- | ---- |
| Death in a run, accepted or duplicate | `uploaded` with `serverEventId` | `status` (sync), `review list --all` | — | `TestEveryUploadPathEndsInAVisibleState/accepted`, `/duplicate` |
| Server `needs_review` (`unknown_character`, `unmapped_challenge_map`, `season_needs_review`) | `needs_review` + code | `status` (review), `review` | `requeue`, `ignore` | `…/server_needs_review` |
| Server `rejected` | `failed` + code | `status` (review), `review` | `requeue` | `…/server_rejected` |
| HTTP 409 `batch_conflict` / `event_id_conflict` | `needs_review` + code | `status`, `review` | `requeue`, `ignore` | `…/409_batch_conflict` |
| HTTP 400/413/415/422 | `failed` (quarantined) + code | `status`, `review` | `requeue` | `…/422_quarantined` |
| Failed local contract validation | `failed` + `local_<code>` | `status`, `review` | `requeue` | uploader tests (Phase 4) |
| HTTP 5xx, 404, timeouts | `pending` (retried) + last error | `status` (sync pending, last error), `review list --all` | automatic | `…/503_retried` |
| HTTP 401/403 | `pending`, uploader paused | `status` (paused) | `retry` | `…/401_paused` |
| Captured before encounter context (schema v1) | `needs_review` `local_encounter_unknown` | `status`, `review` | `requeue`, `ignore` | `TestMigrateV1DatabaseAddsOutboxAndHoldsLegacyEvents` |
| Death before any `CHALLENGE_MODE_START` | `held` `run_context_incomplete`, placeholder run | `status`, `review` | `ignore` | `TestDeathBeforeAnyRunIsHeldInsteadOfFailingCapture` |
| Death after the run ended (successful or failed `CHALLENGE_MODE_END`, inactivity timeout) | `held` `run_context_incomplete`, last run | `status`, `review` | `ignore` | same test, `TestFailedEndAbandonsRunAndHoldsLaterDeaths`, `TestInactivityAbandonEndsTrackerRun` |
| Timezone-less log without `WOW_LOG_TIMEZONE`, DST-ambiguous or invalid timestamp | `held` with the instant hold code, raw log time kept | `status`, `review` | `ignore` | `TestTimezoneLessHeldDeathsAreAllKept` |
| Held deaths across restarts, files, copies of the log | each kept once with a stable ID | `review` | — | `TestHeldDeathsSurviveRestartWithStableIDs`, `TestHeldEventsGetDistinctNegativeOrdinals` |
| Run abandoned (superseded, failed `CHALLENGE_MODE_END` with a key level, inactivity) | event unaffected (`pending` → uploads) | `review list --all` shows run status `abandoned` | automatic | `TestAbandonedRunDeathsStayInTheOutbox` |
| Companion stopped mid-key (Ctrl+C, SIGTERM, console closed) | run stays `active`, exit code 0; after a restart later deaths bind to it again. Inactivity or the next `CHALLENGE_MODE_START` closes it if the key really ended | `status` capture `runs (active: …)` | automatic | `TestShutdownKeepsActiveRunAndExitsZero`, `TestCanceledPollIsCleanShutdown` |
| Log line over 256 KiB (for example NUL padding after a crash) or malformed line | skipped and counted, capture continues past it (the line is never printed) | `status` capture `skipped lines` | — | `TestOversizedLineIsSkippedAndReported`, `TestScanReaderSkipsOversizedLines` |
| Untracked party member dies during a run | not an event; per-run count | `status` capture line `untracked deaths` | — | `TestUntrackedPartyDeathsAreCountedNotStored` |
| Pending event without an outbox row (should never happen) | `unqueued` | `status`, `review` | report | `TestReviewCountsCoverEveryEvent` |

Every CLI path test ends with `assertNoSilentLoss`: dispositions sum to the
number of events, every `uploaded` row has a 200 acknowledgement with
`accepted`/`duplicate` and a `serverEventId`, and every ignored event has an
audited operator action as its last transition.

### Bugs the audit found (fixed here)

1. **Capture wedged on a death before any run.** A tracked death logged
   before the first `CHALLENGE_MODE_START` (logging started in town, or
   mid-dungeon) made every poll fail with `persist death events without
   active run`, and the offset never advanced. Such deaths are now held under
   a local placeholder run (`client_run_id = local:unbound`, status
   `unbound`), which is never uploaded and not counted as a run.
2. **Held deaths were silently dropped after a restart.** Held IDs were
   `local:held:<line>:<guid>`, but the line counter was not persisted and
   restarted at 0 on every process start (and per file). A later held death on
   the same relative line got the same ID and `ON CONFLICT DO NOTHING`
   discarded it. Held IDs are now content-based like contract IDs:
   `local:held:` + SHA-256 of (raw envelope timestamp, which includes the
   date, victim GUID, occurrence of that pair in the process). Re-reading the
   same log from a copy, a restore, or into a fresh database gives the same
   IDs and does not duplicate held deaths. Only when the timestamp is missing
   does the ID fall back to the log position (file identity, generation,
   line); `files.line_number` now persists the line counter so that fallback
   is stable across restarts. Existing old-format IDs are left as they are.
3. **Two held deaths of one character could wedge capture.** With an
   unresolved (empty) instant they collided on
   `UNIQUE(run_id, character_guid, death_instant, ordinal)`, which is not the
   `ON CONFLICT` target, so the commit failed. Held events now get a negative
   local ordinal (`-1, -2, …`); contract ordinals are `>= 0`, and held events
   are never uploaded.

## State machine

Outbox events follow [IMPLEMENTATION_PLAN.md §7.1](./IMPLEMENTATION_PLAN.md#71-upload-state-machine)
exactly. Held events have no canonical ID and no outbox row; they have a
local pair of states.

| Action | Allowed from | To | Reason |
| ------ | ------------ | -- | ------ |
| `requeue` | `failed`, `needs_review` | `pending` (leaves its old batch, new `batchId`, attempt history kept) | optional |
| `ignore` | `needs_review` | `ignored` | **required** |
| `ignore` | `held` | `ignored` (held) | **required** |
| `restore` | `ignored` (outbox) | `pending` | optional |
| `restore` | `ignored` (held) | `held` | optional |

Everything else is refused with no change, including `ignore` from `failed`
(§7.1 only allows `failed → pending`), anything on `pending`, `uploading` or
`uploaded`, and `requeue` on a held event (it has no canonical ID).

- Every applied action writes one `review_actions` row (event, action, from,
  to, reason, time) in the same transaction as the state change. Rows are only
  inserted.
- Several items in one command apply **all or nothing**.
- Ignoring never deletes: the event, its causes, and its history stay.
- The Phase 4 commands `requeue --state`, `ignore --event`, `restore --event`
  use the same audited path. `ignore --event` now needs `--reason`.
- Review actions never modify `events` or `event_causes` (tested).

## Cause confidence and `possible_yeet`

`internal/review.Assess` derives an event-level confidence from the persisted
ranked causes ([§6.6](./IMPLEMENTATION_PLAN.md#66-death-cause-inference)).
Rank 1 is the last damage before death.

| Confidence | Rule |
| ---------- | ---- |
| high | rank 1 is a non-environmental hit with overkill |
| medium | rank 1 is non-environmental with an amount but no overkill: several recent hits or a delayed effect are plausible |
| low | no damage seen before death; rank 1 is environmental (fall, lava, drowning, …); rank 1 has no amount; or the context is incomplete (held, or no run) |

**`possible_yeet` (conservative):** rank 1 is environmental **and** no
non-environmental cause in the ranked evidence shows overkill. A death with no
visible damage at all is low confidence but *not* a possible yeet, because
void and knockback evidence is still unverified
([COMBAT_LOG_CAPABILITIES.md](./COMBAT_LOG_CAPABILITIES.md)).

Both appear only in `review list` (CONF and HINT columns), `review show`,
`review list --hints`, and the `status` review section. The upload payload is
unchanged: `TestPossibleYeetHintDoesNotChangeUploadPayload` compares the
uploaded event with a golden JSON (no `category`, the detector's per-cause
`confidence: "high"` for a lethal fall), and checks that the bytes are
identical after `ignore → restore → retry` and `requeue → retry`.

## Commands

All commands read and write the local SQLite database only (`--db-path`, or
`COMPANION_DB_PATH`, default `./data/companion.db`). `review requeue` and
`review restore` only move items to `pending`; a running companion, the next
`--once` capture, or `retry` sends them.

```text
yeetcraft-companion review                       items needing review (held, needs_review, failed)
yeetcraft-companion review list --state <state>  one state: held, needs_review, failed, ignored, pending, uploaded, …
yeetcraft-companion review list --all            every captured event
yeetcraft-companion review list --hints          outbox events (not held or ignored) with low confidence or possible_yeet
yeetcraft-companion review show <id>             reason, next step, run, encounter, upload, confidence,
                                                 hint, ranked causes, action history
yeetcraft-companion review requeue <id>... [--reason <text>]
yeetcraft-companion review ignore  <id>... --reason <text>
yeetcraft-companion review ignore  --code <reason-code> --reason <text>   e.g. --code run_context_incomplete
yeetcraft-companion review restore <id>... [--reason <text>]
yeetcraft-companion review help
```

`<id>` is the local number in the first column of `review list`, a full
`clientEventId`, or a unique prefix of one with at least 8 characters after
the `sha256:` or `local:held:` scheme (the constant scheme text does not
count). Action output prints the full `clientEventId` each ref resolved to,
and the "upload on the next poll" hint appears only when an item went to
`pending`. An item named twice in one command acts once. `--state` rejects unknown states
instead of printing an empty list.

`review ignore --code` matches any part of a `;`-joined hold reason (so
`--code run_context_incomplete` also covers
`run_context_incomplete;missing_log_timezone`) and only selects `held` and
`needs_review` items, the states ignore is allowed from; matching `failed`
items are left alone.

Example:

```text
$ yeetcraft-companion review
Review queue: 3 need review (held 1, needs_review 1, failed 1)
ID  STATE         REASON                  TIME (UTC)                DUNGEON                RUN                          PLAYER                CONF  HINT
1   held          run_context_incomplete  2026-01-15T20:00:00.000Z  (no run)               -                            Player-9999-00000003  low   -
2   needs_review  unknown_character       2026-01-15T20:00:02.000Z  Synthetic Dungeon +12  sha256:1ab6063b4b50… active  Player-9999-00000001  high  -
3   failed        invalid_ordinal         2026-01-15T20:00:03.000Z  Synthetic Dungeon +12  sha256:1ab6063b4b50… active  Player-9999-00000002  high  -
```

The player column is the character GUID: the companion stores no names or
realms. The dungeon name comes from `CHALLENGE_MODE_START` and is kept in
`runs.metadata_json` for local display only (the wire carries
`challengeMapId`).

### Status

`status` now has three separate sections:

```text
Capture health      events captured (held), runs, untracked deaths, last commit,
                    combat log followed, skipped lines (oversized, malformed)
Review              needs review: N (held a, needs_review b, failed c); ignored locally; hints (local only)
Sync health         upload config, pending/in flight, uploaded, needs review, failed, ignored, last sync, errors, pause
```

The review count is the number of items waiting for a person, whatever stage
they are in; sync health keeps the raw outbox counts.

## Schema (migration v3)

| Change | Purpose |
| ------ | ------- |
| `review_actions` | Audit log of operator transitions (`requeue` / `ignore` / `restore`, from, to, reason, time); insert only |
| `files.line_number` | Persisted parser line counter (the resume state used to drop it), so position-based IDs stay stable across restarts |
| `runs.untracked_deaths` | Per-run count of untracked party deaths (no identity stored) |
| `events.review_status = 'ignored'` | Held event ignored locally (no `CHECK` change needed) |

Local-only context also written by capture (never uploaded):
`events.payload_json = {"logTimestamp": "<raw envelope time>"}` and
`runs.metadata_json = {"dungeonName": "<name>"}`.

## Alignment with the website review (Yeetcraft PR #9)

Run on 2026-12-01 against Yeetcraft PR #9 (`phase-5-website-review`, head
`b91ac54`): the real server bound to `127.0.0.1`, a dedicated freshly
prepared and seeded `_test` database in the testdb container (dropped
afterwards), a random 48-character companion key, and the real companion CLI
over synthetic logs (season 2025, map 9001). Totals are
`player_dungeon_totals` for the affected cell.

| Scenario | Server | Companion | Totals |
| -------- | ------ | --------- | ------ |
| Unknown GUID → editor **Assign character** (re-checks) | held item `open` → `resolved`, one canonical event | still `needs_review` (no channel back); `review requeue` + `retry` → `duplicate`, same `serverEventId`, `uploaded` | +1 death, once |
| Requeue while still unmapped, then Assign, then **death → yeet**, then requeue | repeated sends keep **one** held item; correction revision 2 | `duplicate`, `uploaded` | category stays `yeet`; deaths −1 / yeets +1, sum unchanged |
| Mapping fixed in SQL without Re-check, companion requeues first | ingest `accepted`, held item closes `resolved`; a later Re-check finds nothing open | `uploaded` directly | +1, once |
| Accepted death → **yeet → ignored**, then a second installation resends | `duplicate`; category stays `ignored`, revision 3 | `uploaded` | unchanged by the resend |
| Companion **ignores locally**, website then accepts the held copy (Re-check) | `accepted` | `ignored`; `restore` + `retry` → `duplicate`, `uploaded` | +1, once |

What matched: re-check and companion resend use the same ingest rules, a
resend of an event the website already accepted is always `duplicate`
with the original `serverEventId`, website corrections survive every resend,
and nothing counted twice. **No server-side mismatch was found.**

What changed in the companion as a result:

- The v1 contract has no channel from the website back to the companion, so
  after a website Assign / Re-check the local item stays `needs_review` until
  it is sent again. It is not stuck: `review requeue` (or
  `requeue --state needs_review`) clears it as `duplicate`. The `review show`
  next step now says exactly that for `unknown_character`,
  `unmapped_challenge_map`, `season_needs_review`, and other server holds.
- A local `ignore` cannot withdraw the copy the server already holds; the
  website can still accept it and it then counts. `review ignore` and
  `review show` now say so for server-held items.

## Decisions (made while the owner was unavailable)

- **Untracked party deaths are counted, not stored.** Only deaths during an
  active run with a resolved start count. This keeps the §6.4 privacy rule
  while making a mistyped `YEETCRAFT_TRACKED_GUIDS` or a new alt visible.
- **Deaths outside runs stay captured and held.** They can be bulk-ignored by
  code. Whether to capture them at all is an open question (below).
- **No `failed → ignored`.** The plan's state machine is followed strictly;
  a permanently rejected event stays visible until requeued.
- **Low confidence does not by itself put an event in the review queue.** It
  still uploads as a death (§4.4: an ambiguous cause never makes a death
  disappear) and is counted under hints; the website decides.
- **Hints count outbox events only.** Held and ignored events never reach
  the website, and held events are always low confidence (incomplete
  context), so counting them would bury the hints that matter.
- **The `local:unbound` placeholder run stays** (code-review finding, kept on
  purpose). Making `events.run_id` nullable needs a table rebuild with
  foreign keys on, where `DROP TABLE` cascades into `event_causes`; the
  placeholder is excluded by `client_run_id` in `CaptureStatus` and by status
  in `GetActiveRun`. Any new query over `runs` must exclude it too.
- **No-damage deaths are not `possible_yeet`** until void/knockback evidence
  exists.

## Open questions

- **Out-of-run deaths:** every tracked death outside a Mythic+ run (open
  world, raids) is held and counts toward "needs review". If that is noisy in
  practice, either stop capturing deaths with no run at all, or exclude
  `run_context_incomplete` on the placeholder run from the review count.
- **`failed → ignored`:** amend §7.1 if permanently rejected events should be
  dismissible locally.
- **Recapture tooling:** held `missing_log_timezone` and
  `local_encounter_unknown` events need a recapture into a fresh database. A
  `rescan` command that reuses the existing database is not implemented.
- **Website handoff:** the website review page does not see local hints. If
  it should, `possible_yeet` would need a contract change (v2); v1 must not
  carry it.
- **Sync after a website re-check:** the companion learns about a website
  Assign / Re-check only by resending. An automatic periodic requeue of
  server-held items, or a v2 status endpoint, would remove the manual
  `review requeue`; §7.1 currently makes `needs_review → pending` an operator
  action, so this is not automatic.
