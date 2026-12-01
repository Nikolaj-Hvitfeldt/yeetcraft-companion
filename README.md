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
- During development, the sibling `Yeetcraft` checkout may be opened in the same workspace **for reference only** (architecture, auth patterns, data model). It is read-only unless a task explicitly grants write access.
- Runtime communication uses the **versioned companion ingest API (v1)**, whose contract Yeetcraft owns at [`contracts/companion/v1/`](https://github.com/Nikolaj-Hvitfeldt/Yeetcraft/tree/dev/contracts/companion/v1). Yeetcraft implemented it in its Phase 3.

## Current status

**Phase 0 was accepted for MVP progression on 2026-09-18. Phase 1 contract
review merged. Phase 2 (headless capture), Phase 4 (upload queue), and Phase 5
(companion local review) are merged to `dev`, followed by the 2026-12 review
fixes ([docs/CAPTURE_REVIEW_FIXES.md](docs/CAPTURE_REVIEW_FIXES.md)). The
uploader was verified end to end against Yeetcraft's Phase 3 ingest on a local
server. Phase 6 adds a Windows desktop app (Wails) around the same core
([docs/PHASE_6_DESKTOP.md](docs/PHASE_6_DESKTOP.md)); it runs on the owner's
PC only for now, so its clean-machine test is waived.** The repository contains a bounded streaming V22 parser, source-backed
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
  log is read, and skips (and counts) lines over 256 KiB instead of stopping
  (see [docs/CAPTURE_REVIEW_FIXES.md](docs/CAPTURE_REVIEW_FIXES.md))

**Implemented (Phase 4, see [docs/PHASE_4_UPLOAD_QUEUE.md](docs/PHASE_4_UPLOAD_QUEUE.md)):**

- SQLite upload outbox with retryable, idempotent batches (`internal/uploader`)
- `status`, `retry`, `requeue`, `ignore`, `restore` commands

**Implemented (Phase 5 companion side, see [docs/PHASE_5_LOCAL_REVIEW.md](docs/PHASE_5_LOCAL_REVIEW.md)):**

- `review` commands: list, show (ranked causes, confidence, history), requeue,
  ignore with a reason, restore; every action audited in SQLite
- Local cause confidence and a conservative `possible_yeet` hint (`internal/review`);
  display only, never uploaded
- `status` counts items needing review apart from capture and sync health

**Implemented (Phase 6, see [docs/PHASE_6_DESKTOP.md](docs/PHASE_6_DESKTOP.md)):**

- Windows desktop app `cmd/yeetcraft-companion-desktop` (Wails v2): first-run
  setup, Home with capture health and sync health apart, Review, Diagnostics,
  tray (status, pause/resume, retry now, open Yeetcraft, quit), close to tray
- Settings and SQLite in `%LOCALAPPDATA%\YeetcraftCompanion`, the companion key
  in Windows Credential Manager, rotating redacted logs, 90-day retention of
  acknowledged history, "clear diagnostic history"
- Reproducible windows/amd64 build and per-user NSIS installer with checksums
  (`scripts/build-desktop.ps1`, CI workflow `Desktop build`)

**Not implemented yet:**

- Run against the deployed (Render) Yeetcraft backend. Yeetcraft keeps
  companion writes off in production until its ingest migration is applied to
  the hosted database.
- Clean-machine test of the installer (waived while the app runs only on the
  owner's PC; needed before sharing it, steps in
  [docs/PHASE_6_DESKTOP.md](docs/PHASE_6_DESKTOP.md#clean-machine-test-waived-for-now))
- Code signing, auto-update, autostart (deferred)
- WoW addon integration (deferred)

Typed parsing is synthetically tested and partially validated against local
retail 12.1.0 logs kept under `local-data/` (gitignored). Use `logprobe --file
<path> --deaths [--track-guid <Player-GUID>]` to inspect death candidates
without uploading raw logs.

See [docs/IMPLEMENTATION_PLAN.md](docs/IMPLEMENTATION_PLAN.md) for the phased roadmap and Phase 2 acceptance evidence.

## Prerequisites

- Go 1.26 or later (the version in `go.mod`; Wails v2.17 requires it)
- Desktop app only: Node.js (no npm packages are installed), the Wails CLI
  (`go install github.com/wailsapp/wails/v2/cmd/wails@v2.17.1`), and NSIS for
  the installer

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
Other capture flags: `--db-path` (default `COMPANION_DB_PATH` or
`./data/companion.db`), `--poll-interval` (default 250ms),
`--inactivity-timeout` (default 30m), and `--version`. Run with `-h` for the
full usage, including the subcommands.

Point `--log-file` at a `WoWCombatLog*.txt` file in the WoW `Logs` folder. Only
then does capture follow newer combat-log files in that folder.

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
`*api_key*.txt`, `*apikey*.txt` and `*.secret` as a backstop. The file holds the
key on one line, saved as ASCII or UTF-8. A UTF-16 file is rejected, and Windows
PowerShell 5.1 `>` and `Out-File` write UTF-16, so use
`Set-Content -Encoding ascii`. The key itself must be at least 32 printable ASCII
characters. Full credential rules:
[docs/PHASE_4_UPLOAD_QUEUE.md](docs/PHASE_4_UPLOAD_QUEUE.md#credential-and-privacy).

### Desktop app (Windows)

```powershell
.\scripts\build-desktop.ps1                  # executable, installer, SHA256SUMS.txt in cmd\yeetcraft-companion-desktop\build\bin
.\scripts\build-desktop.ps1 -SkipInstaller   # without NSIS
```

Run the installer (per user, no administrator prompt) or the executable, and
complete first-run setup. The desktop app keeps its own settings and does not
read the environment variables below; see
[docs/PHASE_6_DESKTOP.md](docs/PHASE_6_DESKTOP.md).

### One installation per tracked character

Run **one companion installation per tracked character**: each GUID should
appear in exactly one installation's `YEETCRAFT_TRACKED_GUIDS`. A character
tracked by two installations has every death uploaded twice, because the event
IDs hash timestamps from each PC's own combat log. The companion prints a
reminder at startup when upload is enabled. The reasoning is in
[docs/YEETCRAFT_INTEGRATION.md](docs/YEETCRAFT_INTEGRATION.md#one-installation-per-tracked-character).

## Test and lint

```bash
gofmt -w .
go test ./...
go vet ./...
```

On Windows, `scripts/verify.ps1` runs the same checks (formatting with
`gofmt -l`, so it reports files instead of rewriting them) and exits non-zero
when any of them fails. `scripts/verify-canonical-checksums.ps1` compares the
recorded contract checksums with Yeetcraft (see
[testdata/contract/v1/README.md](testdata/contract/v1/README.md)).

## Configuration

The companion reads process environment variables only; it does not load a
`.env` file. [`.env.example`](.env.example) lists every variable with
placeholder values. Set them in your shell or launcher. Never commit real API
keys or combat logs.

## Documentation

- [Implementation plan](docs/IMPLEMENTATION_PLAN.md)
- [Yeetcraft integration](docs/YEETCRAFT_INTEGRATION.md)
- [Phase 2 file map](docs/PHASE_2_FILE_MAP.md)
- [Phase 4 upload queue](docs/PHASE_4_UPLOAD_QUEUE.md)
- [Phase 5 local review](docs/PHASE_5_LOCAL_REVIEW.md)
- [Phase 6 desktop app](docs/PHASE_6_DESKTOP.md) and [release note template](docs/RELEASE_NOTE_TEMPLATE.md)
- [Capture and CLI fixes from the 2026-12 review](docs/CAPTURE_REVIEW_FIXES.md)
- [Character and encounter handoff](docs/CHARACTER_AND_ENCOUNTER_HANDOFF.md)
- [Combat-log capabilities](docs/COMBAT_LOG_CAPABILITIES.md) and [V22 format reference](docs/COMBAT_LOG_FORMAT_V22.md)
- [Agent instructions](AGENTS.md) — for AI coding assistants working in this repo

## License

MIT — see [LICENSE](LICENSE). The GitHub repository is public; Yeetcraft uses the same license family.
