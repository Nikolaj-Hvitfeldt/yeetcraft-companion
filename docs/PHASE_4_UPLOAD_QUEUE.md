# Phase 4 — upload queue (companion side)

> **Status:** implemented on branch `claude/phase-4-uploader-805a01`; tested
> against an `httptest` mock of the contract and, on 2026-12-01, **end to end
> against the Yeetcraft Phase 3 backend (Yeetcraft PR #8, head `4c4e1ac`) on a
> local PostgreSQL `_test` database** (see [Local end-to-end run](#local-end-to-end-run-against-yeetcraft-pr-8)).
> Not yet run against a deployed (Render) backend.

This is a design and evidence note, not a contract. The wire contract is
[`../yeetcraft/contracts/companion/v1/CONTRACT.md`](../../yeetcraft/contracts/companion/v1/CONTRACT.md)
(Yeetcraft-owned). Retry rules follow
[IMPLEMENTATION_PLAN.md §5.3](./IMPLEMENTATION_PLAN.md#53-acknowledgement-and-retry-frozen-uploader-is-phase-4)
and [§7](./IMPLEMENTATION_PLAN.md#7-reliability-and-operational-behavior).

---

## Data flow

```text
capture commit (one SQLite transaction)
  ├─ events / event_causes   (encounter_id now persisted)
  ├─ files offset
  └─ uploads row, state=pending          ← outbox, same transaction
uploader (own goroutine, never inside a DB transaction while on the network)
  claim:  release expired leases → resume open batch, else build a new one
          batchId + exact body persisted in upload_batches, members → uploading
  send:   POST /api/companion/v1/deaths/batch, X-API-Key
  record: ack / reschedule / pause / needs_review / failed
```

Capture, persistence, and delivery are separate stages. An offline or
cold-starting server delays sync; it never fails or blocks capture.

## Local schema (migration v2)

`internal/storage/migrations.go` now runs numbered migrations, each in its own
transaction. v1 is the Phase 2 schema; v2 adds:

| Table / column | Purpose |
| -------------- | ------- |
| `events.encounter_id`, `events.encounter_known` | Encounter is part of the server's immutable event fingerprint. Phase 2 did not persist it. |
| `upload_batches` | `batch_id` (UUID), exact `body`, `state` (`open` / `acknowledged` / `failed`), `attempts`, `next_attempt_at`, last HTTP status and code |
| `uploads` | One row per uploadable event: `state`, `batch_id` + `batch_position`, `attempts`, `next_attempt_at`, `lease_expires_at`, last HTTP status / error code / message, server `outcome`, `outcome_code`, `server_event_id` |

Only events with `review_status = pending` and a contract `sha256:` ID enter
the outbox. Locally held events (`local:held:…`, no canonical IDs) never do.

**Decision — legacy events.** Events captured before v2 have no encounter
context. The migration enqueues them as `needs_review` with code
`local_encounter_unknown` rather than guessing (a wrong `encounter` would be
frozen into the server fingerprint and later cause `event_id_conflict`).
Re-capturing the log into a fresh database reproduces the same IDs with
encounter context. Phase 2 was never released, so this only affects dev DBs.

## State machine

| State | Meaning | Leaves by |
| ----- | ------- | --------- |
| `pending` | Due at `next_attempt_at`; may belong to an open batch awaiting retry | claim → `uploading` |
| `uploading` | Leased by a worker until `lease_expires_at` | ack → `uploaded` / `needs_review` / `failed`; retry or pause → `pending`; 409 → `needs_review` (multi-event `event_id_conflict` → `pending`, split); retries exhausted → `needs_review`; permanent reject → `failed`; lease expiry → `pending` |
| `uploaded` | Server `accepted` or `duplicate`; `server_event_id` stored | — (retained locally) |
| `failed` | Server `rejected`, or 400/413/415/422, or failed local validation or the body self-check | `requeue --state failed` → `pending` |
| `needs_review` | Server `needs_review` (unknown character, unmapped map, season), 409 conflict, `local_retry_exhausted`, or local hold | `requeue --state needs_review` → `pending`; `ignore` → `ignored` |
| `ignored` | Operator excluded it | `restore` → `pending` |

`ignored` is only ever set by an operator command. Requeued events leave their
old batch and go out under a new `batchId`.

## Batches, idempotency, and leases

- **One batch in flight**, and an open batch (created earlier, awaiting retry)
  always goes before new events. Retries resend the **persisted bytes** under
  the **same `batchId`**, so the server can replay its stored results.
- `batchId` is a random lowercase UUID v4, generated and persisted inside the
  claim transaction **before** the first send.
- Every event is validated locally (including UTF-8: `json.Marshal` would turn
  each invalid byte into a 3-byte U+FFFD, so a raw `environmentalType` under
  64 bytes could exceed the limit on the wire), and every body is self-checked
  with the same strict decoder the mock server uses (unknown fields, hash
  recomputation, rank contiguity, limits) before it is persisted. Events that
  fail are held as `failed` with `local_<code>`. A self-check failure names
  the offending event, which is held and recorded as the last sync error; the
  batch is rebuilt from the rest, so one bad event never blocks the outbox. A
  builder failure that cannot be pinned on one event fails the claim and is
  recorded as `local_build_failed` so `status` shows it.
- **Retry limit.** A batch that the server keeps failing to acknowledge (5xx,
  timeouts, a 200 that fails the response checks) moves to `needs_review`
  with `local_retry_exhausted` once it has had at least **30 attempts and** was
  first sent at least **6 hours** ago (both must hold, so a computer that was
  off for a weekend or a burst of fast retries does not trip it; a shutdown
  interruption never counts). Later events then upload in new batches;
  `review requeue` sends the exhausted ones again in a new batch. `status`
  shows the open batch's attempt count and age.
- Batches hold at most **25 events** (configurable, contract max 500) and stay
  under 1 MiB.
- **Lease** = request timeout + 60 s (150 s by default). A crashed worker's
  batch is reclaimed after the lease and resent byte-for-byte; a live lease
  blocks a second worker from double-sending.
- Each claim gets a random **lease token** stored on the batch. Reschedule,
  pause, and fail must present it, so a late result from an attempt whose
  lease already expired cannot release the lease of the attempt that
  re-claimed the batch. (Acknowledgements are accepted from either: a 200 is
  the same replayed result.)
- An idle uploader checks for due work with a read-only query first and only
  then opens the write transaction, so polling does not hold the SQLite write
  lock that capture needs.
- `category` and `run.seasonId` are omitted (server default `death`; the
  companion does not track Yeetcraft season IDs yet). `installationId` is sent
  only when `COMPANION_INSTALLATION_ID` is a lowercase UUID.

## Response handling

| Response | Action |
| -------- | ------ |
| 200, results valid (same `batchId`, one result per event, same order, `serverEventId` on accepted/duplicate) | Per event: `accepted`/`duplicate` → `uploaded`; `needs_review` → `needs_review`; `rejected` → `failed`. Record last successful sync. |
| 200 that cannot be matched to the request | Retry with backoff (`invalid_response`); safe because replay is idempotent |
| 401, 403, 3xx redirect, TLS certificate verification failure (`tls_certificate_invalid`) | **Pause** the whole uploader (`upload_paused_code` setting); members back to `pending` |
| 409 `batch_conflict`, or `event_id_conflict` on a one-event batch | Whole batch → `needs_review` |
| 409 `event_id_conflict` on a multi-event batch | **Split** (see below): members back to `pending`, resent in smaller batches until the conflicting event is alone; only it → `needs_review` |
| 429 | Retry after `Retry-After` (seconds or HTTP date, capped at 1 h), else backoff |
| 5xx (incl. `companion_api_unconfigured`), 408, 425, 404, 405, timeout, connection reset | Retry with backoff. 404/405 cover "route not deployed yet". |
| 400, 413, 415, 422, other 4xx | Batch → `failed` (quarantined, no blind retry) |
| Shutdown mid-request | Back to `pending`, due immediately |

**Conflict isolation (X-01).** The v1 contract rejects the whole request on
`event_id_conflict` and does not name the event, so the companion bisects
without any contract change. The conflicting batch is closed as `failed`, its
members go back to `pending` outside any batch, and two settings are stored:
`upload_split_until_event` (the highest local event ID in the batch) and
`upload_split_limit` (half the batch, rounded up). While they are set, claims
take only events up to that ID, at most the limit at a time; each further
conflict halves the limit. When a one-event batch conflicts, only that event
goes to `needs_review`. The settings are cleared once no suspect is still
pending. Each smaller batch gets a new `batchId`; the event bytes do not
change. `status` shows the isolation while it runs.

**Server-provided text.** Error and per-event codes, `serverEventId`, and
messages are stored without control characters (C0, DEL, C1) or invalid
UTF-8, and `status` strips them again when printing, so the server cannot send
terminal escape sequences to the operator's console.

**Backoff:** capped exponential with equal jitter: `d = min(15 min, 5 s × 2^(attempt−1))`,
wait uniformly in `[d/2, d)`.

**Request timeout:** 90 s (whole request). Render's free tier spins idle
services down, and waking one can take on the order of a minute (assumption,
not measured for this backend yet); 90 s covers that plus the ingest
transaction. A cold start that still times out is just a retry. The uploader
runs in its own goroutine, so a long request never blocks capture.

**Pause and retry now.** A paused uploader sends nothing until
`yeetcraft-companion retry` (or a process restart, which may carry a corrected
credential). `retry` makes every pending upload and open batch due now and
clears the pause **without resetting attempt history**.

## Credential and privacy

- Upload is enabled only when `YEETCRAFT_API_BASE_URL` is set. The key comes
  from `COMPANION_API_KEY`, or from a local file named by
  `COMPANION_API_KEY_FILE` (one line, outside Git). Missing key with a base URL
  is a configuration error (exit 2) before any file is written. The browser
  `YEETCRAFT_API_KEY` / `API_KEY` is never read.
- The key file may start with a UTF-8 BOM (stripped). A UTF-16 file (what
  Windows PowerShell 5.1 `>` and `Out-File` write by default) is rejected with
  an error that says so; write it with `Set-Content -Encoding ascii`. At most
  4 KiB is read, so a wrong path cannot load a large file.
- The key must be printable ASCII without spaces (it travels in an HTTP
  header) and at least 32 characters (the Yeetcraft server refuses to enable
  ingest with a shorter `COMPANION_API_KEY`, so a shorter key can never
  authenticate); anything else is a configuration error at startup instead of
  an endless retry.
- The base URL must be `https` (plain `http` only for loopback) and may not
  contain credentials, a query (even an empty `?`), or a fragment. Redirects are not followed
  (Go would forward the custom `X-API-Key` header).
- `config.Secret` redacts itself in every `fmt` verb, and the key stays a
  `Secret` through `uploader.Config` and the HTTP client; it is revealed only
  when the `X-API-Key` header is set. Logs carry batch IDs,
  counts, HTTP statuses, and stable codes only — never the key, request bodies,
  GUIDs, or raw log lines. Tests assert the key never appears in logs, stored
  error messages, or CLI output.

## Commands

```text
yeetcraft-companion --log-file <path> [--once]     capture; uploads in the background when enabled
yeetcraft-companion status                         capture health and sync health, from SQLite
yeetcraft-companion retry [--no-send]              retry now (keeps attempt history, clears pause)
yeetcraft-companion requeue --state failed|needs_review
yeetcraft-companion ignore  --event <clientEventId> --reason <text>   needs_review → ignored
yeetcraft-companion restore --event <clientEventId>   ignored → pending
```

Since Phase 5 these transitions are audited in `review_actions`, `ignore`
requires `--reason`, and the per-item `review` commands cover held events too
([PHASE_5_LOCAL_REVIEW.md](./PHASE_5_LOCAL_REVIEW.md)).

**Exit codes** (all subcommands): `0` success (including `-h` / `--help`),
`1` runtime failure (database, I/O, upload), `2` configuration error, `64`
usage error (unknown flag, missing or extra argument). The top-level capture
command (`--log-file …`) is unchanged here: its usage errors still exit `1`.

`status` reports **capture health** (events, held events, runs, active run,
last capture commit) separately from **sync health** (pending + in flight,
uploaded, needs review, failed, ignored, open batches, next attempt, last
successful sync, last error, pause). Everything is read from SQLite; nothing
is reported as synced from in-memory state.

## File map

| Path | Role |
| ---- | ---- |
| `internal/storage/migrations.go` | Numbered migrations; v2 outbox + encounter columns + legacy backfill |
| `internal/storage/uploads.go` | Outbox API: claim (lease, open-batch resume, builder in-transaction), acknowledge, reschedule, pause, fail, retry-now, requeue/ignore/restore, status |
| `internal/storage/events.go` | Persists encounter; enqueues the outbox row in the capture transaction |
| `internal/storage/sqlite.go` | `_txlock=immediate` so capture and uploader writers wait instead of failing with `SQLITE_BUSY` |
| `internal/config/upload.go` | `YEETCRAFT_API_BASE_URL`, `COMPANION_API_KEY`, `COMPANION_API_KEY_FILE`; redacted `Secret` |
| `internal/uploader/wire.go` | Go mirrors of the v1 wire shapes (derived; tested against canonical schemas) |
| `internal/uploader/validate.go` | Local contract validation with the contract's stable codes; strict `DecodeRequest` |
| `internal/uploader/build.go` | Outbox candidate → wire event; batch builder; UUID v4 `batchId` |
| `internal/uploader/client.go` | HTTP client, response classification, `Retry-After` |
| `internal/uploader/uploader.go` | Worker: `RunOnce`, `Drain`, `Run`; backoff; response checks |
| `internal/contracttest/` | Test-only: locates the canonical contract, verifies checksums, minimal JSON Schema validator |
| `cmd/yeetcraft-companion/upload.go` | `status`, `retry`, `requeue`, `ignore`, `restore`; uploader wiring |
| `.github/workflows/go.yml` | Read-only sparse checkout of Yeetcraft `contracts/companion/v1/`; `YEETCRAFT_CONTRACT_REQUIRED=1` |

## Test evidence

All with an `httptest` server; the mock (`internal/uploader/mock_server_test.go`)
implements auth, strict validation, batch replay / `batch_conflict`, per-event
duplicate detection by immutable fingerprint, and ordered results. When a
Yeetcraft checkout is available (always in CI), **every request and every mock
response is validated against the canonical JSON Schemas**.

| Scenario | Test |
| -------- | ---- |
| Accepted → uploaded, last sync recorded, no `Idempotency-Key`, no `category` | `TestAcceptedBatchMarksUploadedAndRecordsSync` |
| Duplicate → uploaded, no server count change | `TestDuplicateAcknowledgementIsUploaded` |
| Mixed accepted / duplicate / needs_review / rejected; requeue after fix | `TestMixedOutcomes` |
| 400 / 413 / 415 / 422 quarantined, never retried | `TestPermanentRejectsAreQuarantined` |
| 401 (missing/invalid key) and 403 pause until retry; same batchId and bytes | `TestAuthFailurePausesUntilRetryNow` |
| 409 `batch_conflict` / one-event `event_id_conflict` → needs_review | `TestConflictMovesBatchToNeedsReview` |
| Multi-event `event_id_conflict` split until only the conflicting event needs review | `TestEventIDConflictFromRealFingerprintMismatch`, `TestEventIDConflictIsIsolatedInALargeBatch`, storage `TestSplitUploadBatchLimitsClaimsUntilSuspectsAreSent` |
| Invalid UTF-8 `environmentalType` held locally, outbox keeps moving; self-check failure holds one event | `TestInvalidUTF8EnvironmentalTypeIsHeldNotWedged`, `TestSelfCheckFailureHoldsOnlyTheOffendingEvent` |
| Retry limit → `local_retry_exhausted`, later deaths upload | `TestRetryExhaustedBatchMovesToNeedsReview` |
| Untrusted certificate → `tls_certificate_invalid`, paused | `TestUntrustedCertificatePausesWithStableCode` |
| Server codes stripped of control characters; key redacted in every `fmt` form | `TestServerCodesAreStrippedOfControlCharacters`, `TestCredentialIsRedactedInConfigAndClient` |
| Concurrent migration skips a version another process applied | storage `TestApplyMigrationSkipsVersionAppliedByAnotherProcess` |
| 429 honours `Retry-After` | `TestRateLimitHonoursRetryAfter` |
| 503 / 502 capped backoff with jitter, identical resends | `TestServiceUnavailableRetriesWithCappedBackoff` |
| Timeout after server commit: replay and per-event duplicate, no double count | `TestTimeoutAfterServerCommitDoesNotDoubleCount` |
| Crash before send / after server commit; lease blocks double send; resume same batch | `TestCrashMidUploadResumesSameBatchAfterLease` |
| Unmatchable 200, connection refused, shutdown mid-request | `TestInvalidResponseIsRetriedSafely`, `TestNetworkFailureRetries`, `TestShutdownMidRequestReschedulesImmediately` |
| Built requests equal canonical request examples | `TestBuiltRequestsMatchCanonicalExamples` |
| All 17 canonical invalid requests get the documented code locally | `TestLocalValidationMatchesCanonicalInvalidExamples` |
| All 18 canonical error examples classify per the retry table | `TestClientClassifiesCanonicalErrorExamples` |
| Canonical mixed response bytes acknowledged correctly | `TestCanonicalMixedResponseIsAcknowledged` |
| Mini validator agrees with ajv on every canonical fixture | `internal/contracttest` `TestValidatorAgreesWithCanonicalFixtures` |
| v1 → v2 migration, outbox atomic with capture, transitions | `internal/storage/uploads_test.go` |
| CLI: capture uploads, status separates capture/sync, offline then `retry`, fail-closed config, key never printed | `cmd/yeetcraft-companion/upload_test.go` |

## Local end-to-end run against Yeetcraft PR #8

Run on 2026-12-01 against Yeetcraft PR #8 (`claude/phase-3-ingest-backend-af78a9`,
head `4c4e1ac`): the real server bound to `127.0.0.1`, a freshly prepared and
seeded PostgreSQL `_test` database in the testdb container, and a random
64-character `COMPANION_API_KEY`. The companion ran as the real CLI over a
synthetic combat log (seeded map 9001, season 2025, seeded GUIDs).

| Scenario | Result |
| -------- | ------ |
| First upload (`--once`): two tracked deaths plus one GUID unknown to the server; one untracked GUID in the log | 2 `accepted`, 1 `needs_review` / `unknown_character` (quarantined); the untracked death never left the machine. Seb and Martin Alpha deaths +1 each, cell revisions +1 once. Boss death carried `encounterId`, trash death `null`. |
| Resend from a second installation (fresh companion DB, same log) | 2 `duplicate`, totals and revisions unchanged |
| Server stopped, new death captured, server restarted, `retry` | Capture succeeded offline (`network_error`, 1 pending, batch awaiting retry); `retry` delivered the **same batchId** on attempt 2 exactly once; a second `retry` sent nothing |
| Wrong key (64 chars) | `401 invalid_api_key` → uploader paused, `status` showed the pause; `retry` with the right key delivered the same batch once |
| Crash after server commit (live `e2e` test) | Resend after the lease was answered as `replayed`; totals counted once |
| Same `batchId`, different body | `409 batch_conflict` |
| Known `clientEventId`, changed encounter | `409 event_id_conflict`, nothing written |
| Rate limit | `429 rate_limit_exceeded` with `Retry-After`; next attempt scheduled exactly at `Retry-After` |
| Server-side GUID mapping, then `requeue --state needs_review` | Re-evaluated and `accepted`; review item `resolved` |
| Credential exposure | Neither key appeared in the server log or companion output |

Contract alignment checked against PR #8: route, `X-API-Key`, error envelope
`{error:{code,message,retryable}}`, HTTP status per code, per-event outcomes and
codes, replay / `batch_conflict` / `event_id_conflict`, and 429 `Retry-After`
all match the frozen contract and the companion. PR #8 additionally requires a
`COMPANION_API_KEY` of at least 32 characters; the companion now enforces the
same minimum at startup.

The live scenarios that the CLI cannot trigger directly are in
`internal/uploader/live_e2e_test.go` (build tag `e2e`, never part of
`go test ./...`). They refuse non-loopback URLs and write to the server's
database, so use a disposable prepared `_test` database:

```bash
YEETCRAFT_E2E_BASE_URL=http://127.0.0.1:18080 \
YEETCRAFT_E2E_API_KEY_FILE=/path/to/companion-key.txt \
go test -tags e2e -run TestLive -v ./internal/uploader/
```

## What is left for real end to end

1. **Deployed route.** Run against the Render deployment with
   `COMPANION_API_KEY` (≥ 32 characters) set on both sides. Until the route is
   deployed, the companion gets 404 and keeps retrying with backoff.
2. **Production mappings.** Real `characters.guid`, `dungeons.challenge_map_id`,
   and season `starts_at`/`ends_at` must cover the captured runs, or events
   come back `needs_review`. After mapping, run `requeue --state needs_review`
   (verified locally above).
3. **Cold start.** Measure a real Render cold start; adjust the 90 s timeout if
   it is too short.
4. **Real logs.** Capture a real session with upload enabled and compare
   Yeetcraft totals with the local `status` counts.

## Follow-ups and open questions

- **Yeetcraft (separate task):** `CHECKSUMS.sha256` records
  `examples/error/invalid-json.txt` hashed from a CRLF working tree, but the
  committed blob is LF (`.gitattributes` has no `*.txt eol=lf`). Linux
  checkouts therefore hash differently. `internal/contracttest` tolerates a
  line-ending-only difference (content changes still fail). Fix upstream by
  adding `*.txt text eol=lf` and regenerating checksums on LF.
- **Season hint:** the companion never sends `run.seasonId`. Server-side
  timestamp resolution is authoritative; a hint can be added once the
  companion can read Yeetcraft season IDs.
- **Credential storage:** environment variable or local file for the headless
  phase; Windows Credential Manager with the Wails shell (Phase 6).
- **Bisecting 409s:** an `event_id_conflict` moves the whole batch to
  `needs_review`, including innocent members. `requeue` sends them again in a
  new batch; automatic isolation of the conflicting event is not implemented.
- **Encounter after restart:** capture restores the active run after a
  restart but not an active boss encounter, so a death right after a restart
  mid-boss is recorded as trash. That is a Phase 2 capture limitation; the
  uploader sends what capture persisted.
- **Retention:** uploaded rows and acknowledged batch bodies are kept
  indefinitely for diagnostics; a pruning policy belongs with the Phase 6
  retention UI.
- `go test -race` needs cgo and was not run locally (Windows, no C compiler).
