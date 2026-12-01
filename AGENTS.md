# Agent instructions — yeetcraft-companion

Operational guide for AI coding assistants working in this repository.

## Repository boundaries

- **This repository** owns the standalone Yeetcraft companion application (`github.com/Nikolaj-Hvitfeldt/yeetcraft-companion`).
- **Write scope:** only files under `yeetcraft-companion/`.
- **Read-only reference:** sibling `./yeetcraft` is a separate repository. Inspect it for architecture, API conventions, data model, authentication, and tests. Do **not** modify, format, rename, or delete files there unless a task explicitly grants write access.
- **No cross-repo Go imports.** Never import `yeetcraft/backend` or other Yeetcraft packages.
- **No runtime coupling.** The companion must not depend on Yeetcraft source, PostgreSQL, local Yeetcraft build output, or filesystem paths into the Yeetcraft repo at runtime.
- **Runtime integration** uses a **versioned HTTP API** only.
- **Cross-repository work:** if changes are needed in both repositories, describe an explicit cross-repository task with separate changes in each repo. Do not edit `./yeetcraft` from a companion-only task.
- **Git and Go commands** run from `yeetcraft-companion/`. Do not nest a Git repository inside Yeetcraft.
- **Commits and pushes** only when the user explicitly requests them.

## Branch workflow

- `dev` is the integration and default development branch.
- Create feature branches from the latest `dev` and target pull requests to
  `dev`.
- `main` is the stable/release branch. Promote reviewed changes with a pull
  request from `dev` to `main`; do not develop directly on `main`.
- Keep coordinated Yeetcraft work in separate branches, commits, and pull
  requests in that repository.
- CI must pass before merging into either protected branch.

## Contract ownership

- The **canonical companion API contract** is owned by the Yeetcraft repository.
- **Canonical location:** `../yeetcraft/contracts/companion/v1/` in a sibling checkout ([on GitHub](https://github.com/Nikolaj-Hvitfeldt/Yeetcraft/tree/dev/contracts/companion/v1)). v1 is frozen and implemented by the Yeetcraft backend (Phase 3). Inspect it before describing routes or tables.
- Contract tests read the canonical files at test time through `internal/contracttest` and verify them against [`testdata/contract/v1/CANONICAL_CHECKSUMS.sha256`](testdata/contract/v1/README.md). CI checks the contract out read-only at a pinned Yeetcraft commit. Do **not** copy the contract directory into this repository; any derived copy must never become an alternative source of truth.
- Phase 2 file map: [`docs/PHASE_2_FILE_MAP.md`](docs/PHASE_2_FILE_MAP.md). Yeetcraft Phase 3 map: `../yeetcraft/contracts/companion/v1/IMPLEMENTATION_MAP.md`.
- Contract changes must be **coordinated explicitly** across both repositories.
- Treat Yeetcraft `docs/API.md` as the reference for Yeetcraft's routes; the companion upload spec is `CONTRACT.md` above.

## Development behavior

- Work only within the **phase and scope** requested by the user.
- **Inspect** relevant existing files before making changes.
- **Preserve** unrelated user changes; avoid unrelated refactors.
- Use **`rg`** for repository searches where available.
- Keep packages **focused**; put parsing, persistence, and upload logic in the appropriate `internal/` package.
- Prefer the Go **standard library** until a feature truly needs a third-party dependency.
- Do **not** add dependencies without a concrete need.
- Do **not** create speculative abstractions for unimplemented features.
- Direct third-party dependencies: the pure-Go SQLite driver `modernc.org/sqlite`; since Phase 6, `github.com/wailsapp/wails/v2`, `github.com/danieljoos/wincred` (Credential Manager), and `fyne.io/systray` (tray; Wails v2 has none), used only by the desktop shell and `internal/appservice`. Do not add filesystem-watcher libraries (log reading polls), non-stdlib HTTP clients, or npm packages for the desktop frontend without an approving task.

## Architecture constraints

- Core parsing and domain logic must remain **testable without Wails or a GUI**.
- UI code must **not** own parsing, persistence, or upload logic.
- **SQLite** holds local companion state; it is not a replica of Yeetcraft's PostgreSQL database.
- Upload behavior is **retryable and idempotent** (persisted `batchId` and body, content-hashed event IDs); keep it that way.
- Combat-log lines and API payloads are **untrusted input**.
- **Unknown combat-log events** must not crash ingestion; skip or record safely.
- **WoW addon** support is deferred until after the companion MVP works. Do not implement addon code unless a future task requests it.
- **Out of scope for companion-only tasks:** implementing or changing the Yeetcraft API. Stop and describe required Yeetcraft-side work instead.

## Privacy and repository hygiene

Combat logs contain player names and other identifiable information.

- Never commit credentials, access tokens, personal data, raw user combat logs, `.env` files, SQLite databases, diagnostics, or build output.
- Test fixtures under `testdata/` must be **small, synthetic, and anonymized**. Do not copy complete production logs into `testdata/`.
- Never include secrets in documentation, examples, test output, or error messages.
- Upload sends only structured death events for configured tracked characters, and only when the operator enables upload (`YEETCRAFT_API_BASE_URL`). Never raw log lines, names, realms, or untracked GUIDs.
- Avoid printing full combat-log lines in production diagnostic paths.

## Testing expectations

- Use Go's `testing` package.
- Use **table-driven tests** for parser behavior where appropriate.
- Add **regression tests** for fixed bugs where practical.
- Test **failure paths and malformed input**, not only successful cases.
- Place synthetic log snippets in `testdata/logs/synthetic/` (provenance in its `README.md`).
- Guard integration tests that hit the Yeetcraft API so CI does not call production without explicit credentials (the live tests in `internal/uploader/live_e2e_test.go` use the `e2e` build tag and refuse non-loopback URLs).
- Do not invent verified combat-log behavior; mark unknowns as assumptions until fixtures prove them.
- Before finishing substantive Go changes, run on changed files where applicable:
  - `gofmt`
  - `go test ./...`
  - `go vet ./...`
  - any additional repository checks relevant to the changed files
- **Report checks that could not be run.**

## Package layout

```text
cmd/yeetcraft-companion/   Headless capture CLI plus status/retry/requeue/ignore/restore/review commands
cmd/yeetcraft-companion-desktop/  Wails v2 Windows shell (windows build tag): window, bindings, tray, installer files, plain-JS frontend
cmd/logprobe/              Privacy-safe diagnostic CLI for reading a combat log
internal/config/           Environment lookup: tracked GUIDs, log timezone, upload settings
internal/logwatcher/       Polling combat-log reader: offsets, truncation/replacement, following newer WoWCombatLog*.txt
internal/parser/           Streaming V22 parsing and selected typed payloads
internal/detection/        Run and encounter context, recent-damage buffers, death candidates with ranked causes
internal/session/          Run state machine and contract clientRunId/clientEventId recipes
internal/storage/          Local SQLite persistence, upload outbox, review audit log
internal/uploader/         Yeetcraft HTTP client and outbox worker
internal/contracttest/     Test-only access to the canonical contract (checksum-verified)
internal/review/           Local review hints: cause confidence, possible_yeet, reason text, formatters (Phase 5)
internal/capture/          Capture engine shared by the CLI and the desktop app
internal/appservice/       Desktop app-service layer: settings, credential store, setup validation, loops, status, retention (no GUI dependency)
internal/applog/           Rotating, redacted JSON logs for the desktop app
internal/version/          Version, commit, and supported ingest schema (set via -ldflags)
testdata/logs/synthetic/   Synthetic log fixtures
testdata/contract/v1/      Recorded canonical contract checksums (no contract copies)
scripts/                   verify.ps1 (gofmt, test, vet), the checksum check, build-desktop.ps1
docs/                      Plans, phase notes, and integration notes
```

## Documentation

- Update README or `docs/` when an architectural decision, API contract, schema, setup process, or implementation phase changes.
- Keep TODO sections honest — distinguish **assumptions**, **open questions**, and **verified facts**.
- Do not describe assumptions as verified behavior.
- Record unresolved decisions explicitly instead of silently guessing.
- See [docs/YEETCRAFT_INTEGRATION.md](docs/YEETCRAFT_INTEGRATION.md) for companion-side integration notes.

## Phased work

Follow [docs/IMPLEMENTATION_PLAN.md](docs/IMPLEMENTATION_PLAN.md). **Phase 0
was accepted for MVP progression on 2026-09-18. Phase 1 contract review merged.
Phases 2, 4, and 5 (companion side) are merged to `dev`, followed by the
2026-12 review fixes ([docs/CAPTURE_REVIEW_FIXES.md](docs/CAPTURE_REVIEW_FIXES.md)).
The uploader was verified locally against Yeetcraft's Phase 3 ingest (Yeetcraft
PR #8). Phase 6 (Wails desktop app) is implemented
([docs/PHASE_6_DESKTOP.md](docs/PHASE_6_DESKTOP.md)); it runs on the owner's
PC only for now, so the clean-machine test is waived until it is shared.**

- Phase 2 delivers CLI-first headless capture (`cmd/yeetcraft-companion`), SQLite
  persistence, log watching, contract IDs, and fail-closed config. **No HTTP
  upload, review UI, or Wails.**
- Phase 4 adds the SQLite upload outbox, `internal/uploader`, and the `status` /
  `retry` / `requeue` / `ignore` / `restore` commands
  ([docs/PHASE_4_UPLOAD_QUEUE.md](docs/PHASE_4_UPLOAD_QUEUE.md)). Contract tests
  read the canonical Yeetcraft files through `internal/contracttest`
  (checksum-verified, read-only); never copy them into this repo.
- Phase 5 (companion side) adds `internal/review` (local cause confidence and a
  `possible_yeet` hint), the audited `review` commands, and the `status`
  review section ([docs/PHASE_5_LOCAL_REVIEW.md](docs/PHASE_5_LOCAL_REVIEW.md)).
  Local hints never change the upload payload; the Yeetcraft website is the
  only classification authority.
- Phase 3 (Yeetcraft ingest) and Phase 5 website classification are
  Yeetcraft-side work, merged to Yeetcraft `dev`. Phase 7+ remain deferred per
  the implementation plan unless explicitly scoped.
- Phase 6 adds the Wails desktop app (`cmd/yeetcraft-companion-desktop`) over
  `internal/appservice`. The UI holds no business logic; keep parsing,
  persistence, upload, and retention in `internal/` packages. Desktop files
  carry `//go:build windows` so `go test ./...` stays green on Linux and
  without the Wails CLI.
- Operating rule: each tracked character belongs in exactly one installation's
  `YEETCRAFT_TRACKED_GUIDS` ([why](docs/YEETCRAFT_INTEGRATION.md#one-installation-per-tracked-character)).
- The desktop app keeps the companion key only in Windows Credential Manager; never write it to `config.json`, logs, or the UI.

## Definition of done

Before marking a task complete:

1. Code **compiles**; relevant tests **pass**.
2. Expected **failure states** are handled.
3. Documentation reflects **material decisions**.
4. No secrets, databases, raw logs, diagnostics, or build output are included in changes.
5. Confirm only `yeetcraft-companion/` was modified (unless an explicit cross-repo task says otherwise).
6. Run and report validation (`gofmt`, `go test ./...`, `go vet ./...`, plus any other relevant checks).
7. Final response lists **changed files**, **validation performed**, and remaining **risks or open questions**.

## Open questions

Do not guess locked protocol in production code. Remaining items are evidence
or packaging, not a second ingest spec:

- Canonical ingest contract: `../yeetcraft/contracts/companion/v1/` (v1,
  frozen, implemented by Yeetcraft).
- Combat-log evidence backlog (timestamp envelope, `UNIT_DIED` suffix,
  abandonment): [`docs/COMBAT_LOG_CAPABILITIES.md`](docs/COMBAT_LOG_CAPABILITIES.md).
  `yeet` / `ignored` are website post-ingest classifications, not combat-log
  events.
