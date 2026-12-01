# Yeetcraft Companion

Desktop companion for capturing World of Warcraft combat-log data, reviewing session results locally, and uploading stats to [Yeetcraft](https://github.com/Nikolaj-Hvitfeldt/Yeetcraft).

Yeetcraft is a season-aware Hall of Shame for tracking Mythic+ deaths and yeets. The companion automates the path from in-game combat logs to Yeetcraft’s leaderboard — without requiring manual spreadsheet work mid-session.

## Relationship to Yeetcraft

| Repository | Role |
| ---------- | ---- |
| [Yeetcraft](https://github.com/Nikolaj-Hvitfeldt/Yeetcraft) | Web app + Go API + PostgreSQL (canonical product and API contract owner) |
| **yeetcraft-companion** (this repo) | Standalone desktop companion; independent Go module and release |

These are **separate products**:

- This repository does **not** import Yeetcraft Go packages or depend on Yeetcraft source, PostgreSQL, or build artifacts at runtime.
- During development, the sibling `Yeetcraft` checkout may be opened in the same Cursor workspace **for reference only** (architecture, auth patterns, data model). It is read-only unless a task explicitly grants write access.
- Runtime communication will use a **versioned HTTP API** defined and owned by the Yeetcraft repository. No API implementation or contract generation is part of the companion bootstrap.

## Current status

**Phase 0 was accepted for MVP progression on 2026-09-18. Phase 1 contract
review merged. Phase 2 headless capture and Phase 4 (upload queue) are merged
to `dev`; the uploader was verified end to end against the Yeetcraft Phase 3
backend locally. Phase 5 companion local review is implemented on
`claude/phase-5-companion-review-df6181`.** The repository contains a bounded streaming V22 parser, source-backed
typed parsing for selected damage and metadata events, fail-closed tracked-character
configuration, death detection with contract ID recipes, local SQLite persistence,
combat-log tailing with restart/truncation/rotation handling, the headless
`cmd/yeetcraft-companion` capture command, and the privacy-safe `cmd/logprobe`
diagnostic CLI.

Two reviewed local retail sessions cover five completed runs and 43 deaths
(35 tracked, eight untracked), including boss/trash attribution, a failed pull,
a full-party wipe, repeated death after resurrection, and high/medium cause
confidence. Detected deaths default to ordinary deaths; the **Yeetcraft
website** reclassifies them as `yeet` or `ignored` (companion local review is
not classification authority). Automatic yeet detection is
not an MVP gate.

**Implemented (Phase 2):**

- Fail-closed tracked-character config (`YEETCRAFT_TRACKED_GUIDS`, `WOW_LOG_TIMEZONE`)
- Local SQLite storage with persist-once offsets
- File watching / resume (`internal/logwatcher`)
- Headless capture command (`cmd/yeetcraft-companion --log-file <path> [--once]`);
  it follows a newer `WoWCombatLog*.txt` in the same folder once the current
  log is read (see [docs/CAPTURE_REVIEW_FIXES.md](docs/CAPTURE_REVIEW_FIXES.md))

**Implemented (Phase 4, see [docs/PHASE_4_UPLOAD_QUEUE.md](docs/PHASE_4_UPLOAD_QUEUE.md)):**

- SQLite upload outbox with retryable, idempotent batches (`internal/uploader`)
- `status`, `retry`, `requeue`, `ignore`, `restore` commands

**Implemented (Phase 5 companion side, see [docs/PHASE_5_LOCAL_REVIEW.md](docs/PHASE_5_LOCAL_REVIEW.md)):**

- `review` commands: list, show (ranked causes, confidence, history), requeue,
  ignore with a reason, restore; every action audited in SQLite
- Local cause confidence and a conservative `possible_yeet` hint (`internal/review`);
  display only, never uploaded
- `status` counts items needing review apart from capture and sync health

**Not implemented yet:**

- Run against the deployed (Render) Yeetcraft backend
- Wails desktop shell (Phase 6)
- WoW addon integration (deferred)

Typed parsing is synthetically tested and partially validated against local
retail 12.1.0 logs kept under `local-data/` (gitignored). Use `logprobe --file
<path> --deaths [--track-guid <Player-GUID>]` to inspect death candidates
without uploading raw logs.

See [docs/IMPLEMENTATION_PLAN.md](docs/IMPLEMENTATION_PLAN.md) for the phased roadmap and Phase 2 acceptance evidence.

## Prerequisites

- Go 1.22 or later

## Build and run

From the repository root:

```bash
go build -o bin/yeetcraft-companion ./cmd/yeetcraft-companion
export YEETCRAFT_TRACKED_GUIDS=Player-0001-00000001
export WOW_LOG_TIMEZONE=America/New_York
./bin/yeetcraft-companion --log-file /path/to/WoWCombatLog.txt
```

For a single poll (tests and debugging):

```bash
./bin/yeetcraft-companion --once --log-file /path/to/WoWCombatLog.txt --db-path ./data/companion.db
```

Without `--log-file`, the command prints usage and exits non-zero. Production
capture requires tracked GUID configuration and fails closed when it is missing.

### Upload to Yeetcraft

Upload is off unless `YEETCRAFT_API_BASE_URL` is set. It then needs the
dedicated companion key in `COMPANION_API_KEY` (or `COMPANION_API_KEY_FILE`, a
local file outside Git). Captured deaths go into a local outbox in the same
transaction and upload in the background; an offline or sleeping server only
delays sync.

```bash
export YEETCRAFT_API_BASE_URL=https://<your-api-host>
export COMPANION_API_KEY=<companion key>
./bin/yeetcraft-companion --log-file /path/to/WoWCombatLog.txt
./bin/yeetcraft-companion status    # capture health and sync health
./bin/yeetcraft-companion retry     # retry now (keeps attempt history)
./bin/yeetcraft-companion requeue --state needs_review   # after a server-side mapping fix
./bin/yeetcraft-companion review     # items needing review; review show <id>, review ignore <id> --reason ...
```

Keep the key file outside the repository, for example
`%LOCALAPPDATA%\yeetcraft-companion\companion-api-key.txt`, and point
`COMPANION_API_KEY_FILE` at it. `.gitignore` also ignores `*api-key*.txt`,
`*api_key*.txt`, `*apikey*.txt` and `*.secret` as a backstop.

### One installation per tracked character

Run **one companion installation per tracked character**: each GUID should
appear in exactly one installation's `YEETCRAFT_TRACKED_GUIDS`. Normally each
player runs the companion on their own PC and tracks only their own
character(s).

Why: the run and event IDs (`clientRunId`, `clientEventId`) hash the key-start
and death instants read from that PC's combat log, which uses the PC's local
clock and `WOW_LOG_TIMEZONE`. Two PCs that log the same key a few milliseconds
apart produce different IDs, and Yeetcraft deduplicates by `clientEventId`, so
a character tracked by two installations has every death uploaded twice. The
companion prints a reminder at startup when upload is enabled. See
[docs/YEETCRAFT_INTEGRATION.md](docs/YEETCRAFT_INTEGRATION.md#one-installation-per-tracked-character).

## Test and lint

```bash
gofmt -w .
go test ./...
go vet ./...
```

On Windows, `scripts/verify.ps1` runs the same three checks and exits non-zero
when any of them fails. `scripts/verify-canonical-checksums.ps1` compares the
recorded contract checksums with Yeetcraft (see
[testdata/contract/v1/README.md](testdata/contract/v1/README.md)).

## Configuration

Copy `.env.example` to `.env` and adjust the placeholders. Never commit real API keys or combat logs.

## Documentation

- [Implementation plan](docs/IMPLEMENTATION_PLAN.md)
- [Yeetcraft integration](docs/YEETCRAFT_INTEGRATION.md)
- [Phase 4 upload queue](docs/PHASE_4_UPLOAD_QUEUE.md)
- [Character and encounter handoff](docs/CHARACTER_AND_ENCOUNTER_HANDOFF.md)
- [Combat-log capabilities](docs/COMBAT_LOG_CAPABILITIES.md)
- [Agent instructions](AGENTS.md) — for AI coding assistants working in this repo

## License

MIT — see [LICENSE](LICENSE). The GitHub repository is public; Yeetcraft uses the same license family.
