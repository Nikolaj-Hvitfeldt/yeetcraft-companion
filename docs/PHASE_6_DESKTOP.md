# Phase 6 — Wails desktop app (Windows)

> **Status:** implemented on the Phase 6 branch (PR #12). The executable was
> smoke-tested locally against Yeetcraft `dev` (`fcc5640`) on a local test
> database; the installer is built and install/upgrade/uninstall-checked in CI.
> **The clean-machine exit criterion was waived by the owner on 2026-12-01**:
> the app runs only on the owner's own PC for now. The steps are kept for when
> it is shared: see [Clean-machine test](#clean-machine-test-waived-for-now).

Phase 6 packages the proven headless core as a minimal Windows desktop app.
It is an operational dashboard (plan §12), not a second website: it makes
capture state and failure recovery obvious and leaves classification to the
Yeetcraft website.

---

## Layout

```text
cmd/yeetcraft-companion-desktop/   Wails v2 shell (windows-only build tag)
  main.go, app.go                  window, bound methods (thin calls into appservice)
  tray.go, icon.go                 notification-area icon and menu (fyne.io/systray)
  quit_signal.go                   --quit: named event the installer uses to stop a running copy
  assets_production.go / _dev.go   embedded frontend in release builds; disk in go build/vet/test
  frontend/                        plain HTML/CSS/JS, no npm dependencies (build.mjs copies src → dist)
  build/                           app icon, Windows manifest/info templates, customised NSIS script
internal/appservice/               the app-service layer (no Wails or GUI dependency; fully unit-tested)
internal/capture/                  capture engine extracted from the CLI, shared by CLI and desktop
internal/applog/                   rotating JSON logs with redaction
internal/version/                  version, commit, supported ingest schema (set by -ldflags)
scripts/build-desktop.ps1          release build, installer, SHA256SUMS.txt
.github/workflows/desktop.yml      CI build + silent install / upgrade / uninstall check
```

The headless CLI (`cmd/yeetcraft-companion`) is unchanged in behaviour and
output: its capture loop moved to `internal/capture` and three review
formatters to `internal/review`, and its tests now drive the shared engine.

`go build ./...`, `go vet ./...`, and `go test ./...` need neither the Wails
CLI nor Node: every desktop file is `//go:build windows`, and outside the
`production` tag the frontend is read from disk instead of embedded. On Linux
CI the desktop package is skipped entirely.

## Screens

| Screen | What it shows | Where the data comes from |
| ------ | ------------- | ------------------------- |
| First-run setup / Settings | WoW Logs folder (auto-discovered from the Blizzard registry key and usual install paths; Browse…), tracked character GUIDs, log timezone (pre-filled from the PC's IANA zone), API URL, companion key, website, retention | `appservice.ValidateSetup` with the same rules as the CLI (`config.Load`, `config.LoadUpload`, `uploader.EndpointURL`) |
| Home | Monitoring / Paused, **capture health** (state, logs folder, current file, current run, last event, last saved, counts, skipped lines) and **sync health** (state, endpoint, waiting, acknowledged, last successful sync, next attempt, last error) as separate cards, plus the review card | SQLite (`CaptureStatus`, `UploadStatus`, `ReviewCounts`); only "is the loop running / which file" is in memory |
| Review | Needs review / Hints / Ignored / All; per item: why, next step, run, encounter, upload history, ranked causes, local confidence and `possible_yeet` hint, audit history; Requeue, Ignore (reason required), Restore, single or bulk | Phase 5 `storage.ListReviewItems`, `ApplyReviewActions`, `internal/review` |
| Diagnostics | Versions (companion + commit, ingest schema, local DB schema, WebView2, Go), paths, DB size, key stored yes/no, installation ID, tracked count (not the GUIDs), retention, the last 200 redacted log lines; Export summary…, Open data folder, Clear diagnostic history… | `appservice.Diagnostics`, `DiagnosticSummary`, `ClearDiagnosticHistory` |
| Tray | Coloured status dot (green / amber / red / grey), capture / sync / review lines, Open, Pause/Resume monitoring, Retry uploads now, Open Yeetcraft website, Quit. Left-click opens the window | `Service.Status` every 3 s |

**UX rule (plan §12).** No state is called "Connected". Sync health says
**Up to date** only when SQLite has no pending, needs-review, or failed upload
and at least one acknowledgement; a test asserts no status label or detail
contains "connected". A rejected key is a red **Upload paused** on sync
health while capture stays green.

**Window and process.** Closing the window hides it to the tray; Quit (tray)
exits. A second launch focuses the running window (Wails single-instance
lock), so two captures never run over one database. `--minimized` starts
hidden (for a future autostart entry). The service opens the database after
the single-instance check.

## Data and secrets

| Item | Where | Notes |
| ---- | ----- | ----- |
| Settings | `%LOCALAPPDATA%\YeetcraftCompanion\config.json` | Written atomically. Never contains the key. An unreadable file is moved to `config.json.unreadable` and setup runs again. |
| Database | `%LOCALAPPDATA%\YeetcraftCompanion\companion.db` | Same schema (v4) and code as the CLI. Upgrades replace only the program folder. |
| Logs | `%LOCALAPPDATA%\YeetcraftCompanion\logs\companion*.log` | JSON lines, 1 MiB per file, current + 4 rotated (≤ 5 MiB). |
| WebView2 profile | `%LOCALAPPDATA%\YeetcraftCompanion\webview` | Kept with the rest of the app data. |
| Companion key | Windows Credential Manager, generic credential `YeetcraftCompanion/companion-api-key`, local-machine persistence (this user, not roamed) | Behind `appservice.CredentialStore`; Windows protects it with the user's logon (DPAPI). Never sent to the UI (the form only learns "a key is stored"). |

`YEETCRAFT_COMPANION_DATA_DIR` overrides the data folder (tests, smoke runs,
portable use). The CLI keeps its own environment-variable configuration and
does not read the desktop settings.

**Log privacy.** The log carries codes, counts, batch IDs, and file paths
only. Defence in depth: `config.Secret` now redacts itself in `log/slog` and
JSON too; every string attribute passes `applog.Redact`, which masks the
registered key literally, any `Player-…` GUID, and credential-like tokens
(32+ characters) while keeping UUIDs and content hashes. Tests check that the
key and GUIDs never reach `config.json`, the log, or the exported summary.

## Retention (plan §7.4)

`storage.PruneAcknowledged(before)` deletes, in one transaction, only history
the server already acknowledged: `uploaded` events with their causes, outbox
rows, and audit rows; acknowledged or failed batch bodies no outbox row still
references; and completed or abandoned runs left without events. Pending,
uploading, needs-review, failed, held, and ignored events, the active run, the
file offsets, and the last-sync timestamp always stay. It runs at start,
every 12 hours, and after settings change, with the window from Settings
(default **90 days**, 1–3650).

**Clear diagnostic history** (Diagnostics, with a confirmation) truncates the
log and runs the same prune with a cutoff of now.

Pruning cannot double-count: if a pruned death is read again (for example
from a copied log), it is captured as new and the server answers `duplicate`.

## Packaging and release (plan §13)

`scripts/build-desktop.ps1` runs `wails build -platform windows/amd64 -clean
-trimpath -nsis -installscope user` with `-ldflags "-s -w -buildid= -X
…version.Version=<wails.json productVersion> -X …version.Commit=<git HEAD>"`
and writes `SHA256SUMS.txt` (LF, `sha256sum -c` compatible).

- **Deterministic executable.** Two local builds of the same tree with the
  same Go toolchain produced the same SHA-256. A different Go patch release
  gives different bytes (CI uses the `go.mod` version, 1.26.0; the local smoke
  build used 1.26.4), so release builds should come from CI or pin the same
  toolchain. The NSIS installer embeds file times and is not
  byte-reproducible; its checksum identifies the published file only.
- **Sizes (CI, commit `8d6f872`):** executable 16.3 MB, installer 8.3 MB.
- **Version source.** `cmd/yeetcraft-companion-desktop/wails.json`
  `info.productVersion` (currently `0.1.0`) feeds the executable, its Windows
  version resource, and the installer. The supported ingest schema version
  (`1`) comes from `uploader.SchemaVersion`.
- **Installer.** Per-user (no administrator, no UAC prompt) into
  `%LOCALAPPDATA%\Programs\Yeetcraft Companion`, Start-menu and desktop
  shortcuts, "Start Yeetcraft Companion" on the finish page, uninstall entry
  under HKCU. There is no directory page. Install and uninstall first run
  `yeetcraft-companion-desktop.exe --quit`, which asks a running copy to
  close its database and exit (closing the window would only hide it); if it
  does not exit within 20 s the installer stops with a message instead of
  overwriting a locked file.
- **Uninstall data policy.** Uninstall deletes only the files it installed
  (executable, uninstaller, shortcuts, uninstall entry) and then the program
  folder only if it is empty, never recursively. A page explains where the data lives; the user can tick
  "Also delete my local data and the stored companion key". Silent uninstall
  (`/S`) always keeps data. Reinstalling carries on where the old install
  stopped, including deaths not uploaded yet.
- **WebView2.** Windows 11 ships it; on Windows 10 without it the installer
  runs Microsoft's bootstrapper (needs internet).
- **Not done (deferred by plan §13):** code signing and auto-update. Expect a
  SmartScreen "unrecognised app" prompt on first run.
- Release notes: [RELEASE_NOTE_TEMPLATE.md](RELEASE_NOTE_TEMPLATE.md).

**CI** (`.github/workflows/desktop.yml`, `windows-latest`): installs the Wails
CLI pinned to the `go.mod` version and NSIS, runs the build script, then a
silent install, a reinstall over it (upgrade), and a silent uninstall,
checking that a pre-existing `companion.db` survives all three, that the
program files and uninstall entry are gone, and that a file the installer did
not write is left in the program folder. It uploads the executable,
installer, and checksums as a 14-day artifact. The existing Go verification
workflow also compiles and vets the desktop package on Windows.

## Decisions made while the owner was unavailable

1. **Folder:** `cmd/yeetcraft-companion-desktop/` (matches `cmd/` layout; the
   Wails project and `wails.json` live there, the Go module stays at the root).
2. **Dependencies added:** `github.com/wailsapp/wails/v2` v2.17.1 (approved;
   it requires Go 1.26, so `go.mod` moves from 1.25 to 1.26),
   `github.com/danieljoos/wincred` (approved Credential Manager library), and
   **`fyne.io/systray`**: Wails v2 has no tray API and the task requires a
   tray, so a small pure-Go tray library was the least code. It runs on its
   own locked OS thread with its own message loop. Flagged for review since it
   was not named in the approval.
3. **No npm dependencies.** The UI is plain HTML/CSS/JS copied to `dist` by a
   15-line Node script; nothing to audit or update. Wails injects its runtime.
4. **Capture loop extracted** to `internal/capture` instead of duplicating it.
   The desktop loop, unlike the CLI, never exits on a capture error: it shows
   the error as capture health and rebuilds the engine from SQLite after 10 s
   (every write is one transaction).
5. **Logs folder, not a file.** Setup stores the WoW `Logs` folder; the app
   resumes the file it last committed there, otherwise takes the newest
   `WoWCombatLog*.txt`, and follows newer files as the CLI does. Before WoW
   has written a log it shows "Waiting for a combat log". Setup accepts a
   folder that holds a combat log or is named `Logs`; picking the WoW folder
   or `_retail_` resolves to its `Logs` subfolder, and any other folder is
   refused.
6. **Log timezone is required in the desktop setup** (optional in the CLI) and
   pre-filled from the PC's IANA zone, because timezone-less retail stamps
   without it are held instead of uploaded.
7. **Installation ID:** setup generates a random UUID v4 (contract
   `installationId`, diagnostics only).
8. **Pause persists** across restarts. Retry now keeps attempt history (like
   `retry`), clears a 401/403 pause, and wakes the uploader at once; saving a
   new key also clears the pause.
9. **Per-user installer**, uninstall keeps data unless the user opts in (see
   above).
10. **Retention default 90 days** for acknowledged history; held, ignored, and
    undelivered items are never pruned.

## Tests

| Area | Tests |
| ---- | ----- |
| Setup validation (paths, file → folder, GUIDs, timezone, URL rules, key length/characters, keep stored key, capture-only, website, retention bounds) | `internal/appservice/setup_test.go` `TestValidateSetup` (21 cases), `TestValidateSetupKeepsInstallationAndPause` |
| Settings round trip, corrupt file set aside, `%LOCALAPPDATA%` path, discovery | `TestSettingsRoundTripAndCorruptFile`, `TestDefaultPathsUseLocalAppData`, `TestDiscoverFromFindsNewestLog` |
| Credential round trip behind the interface; real Credential Manager under a throwaway target (Windows) | `TestMemoryCredentialsRoundTrip`, `TestWindowsCredentialsRoundTrip` |
| Status mapping (every capture and sync state; no "connected"; only acknowledged rows say up to date) | `TestMapCapture`, `TestMapSync`, `TestTrayLine` |
| Service lifecycle against a mock ingest server: setup → waiting for log → capture → upload → pause (nothing read) → resume → restart (nothing re-sent) → clear history; key absent from config, log, and summary | `TestServiceLifecycle` |
| Wrong key pauses sync only; new key recovers; empty key keeps the stored one | `TestServiceWrongKeyPausesUntilFixed` |
| Review actions (ignore needs a reason, audited, restore) | `TestServiceReviewActions` |
| Retention keeps undelivered work, removes finished runs, never the active run | `internal/storage/retention_test.go` |
| Rotation bound, tail, clear; redaction; slog/JSON redaction of `Secret` | `internal/applog/applog_test.go`, `TestSecretIsRedactedInSlogAndJSON` |

## Local smoke test (2026-12-01)

Backend: a local clone of Yeetcraft `dev` at `fcc5640` (no open PRs), server
on `127.0.0.1:18090`, its own database `yeetcraft_phase6_companion_test` in
the testdb container (prepared and seeded with `testdb prepare`), synthetic
48-character companion key. Companion: the release-built executable (not the
installer, see below), synthetic combat log (map 9001, June 2025, seeded
GUIDs). Results:

| Step | Result |
| ---- | ------ |
| First run | Setup found the WoW Logs folder and timezone automatically; validation messages shown inline |
| Save | Key stored in Credential Manager (`cmdkey /list` shows the generic credential); `config.json` and the log do not contain it; Home shows "Waiting for a combat log" |
| Log appears | 3 tracked deaths captured: 2 uploaded and **accepted** by Yeetcraft (`death_events` = 2), 1 held (died before the key) in Review; 1 untracked death counted, not stored |
| Review | Held item explained; Ignore with a reason; history shows the audited action; Hints lists the environmental death as `possible_yeet` |
| Pause / resume | New lines not read while paused; read on resume |
| Server stopped | Capture stays green; sync "Retrying" with the death safe locally |
| Server back, Retry now | Delivered at once; "recovered since" |
| Wrong key | Sync "Upload paused" (HTTP 401 `invalid_api_key`), capture unaffected; right key → delivered |
| Close window | Process keeps running in the tray; second launch shows the same window (one process) |
| `--quit` | Clean shutdown in ~1 s ("companion stopped" logged) |
| Restart | Resumed from the saved offset; server count unchanged (nothing re-sent) |
| Second installation (fresh data folder, same log) | Server answered `duplicate` for every death, totals unchanged |

**Not run locally:** the installer. Building it needs NSIS; installing NSIS
here needed an administrator prompt nobody could approve, and running a
downloaded portable NSIS was refused by the session's safety rules. The
installer is therefore built and install/upgrade/uninstall-checked in CI only,
and the interactive uninstall page (data checkbox) is untested.

## Clean-machine test (waived for now)

**Decision (owner, 2026-12-01):** not required while the app runs only on the
owner's own PC. That PC is covered by the local smoke test above and CI's
install / upgrade / uninstall check. Run these steps before sharing the
installer with anyone else (for example guildmates). Windows Sandbox is not
enabled on the development PC (enabling it needs an administrator and a
reboot). Steps:

1. Enable Windows Sandbox once (admin PowerShell, then reboot):
   `Enable-WindowsOptionalFeature -Online -FeatureName Containers-DisposableClientVM -All`.
   A fresh VM or a second PC without Go, Node, or Wails works too.
2. Download the `yeetcraft-companion-desktop-windows-amd64` artifact from the
   PR's **Desktop build** run and check it: in PowerShell,
   `Get-FileHash yeetcraft-companion-desktop-amd64-installer.exe` must match
   `SHA256SUMS.txt`.
3. Copy the installer into the sandbox (paste works) and run it. Expect the
   SmartScreen prompt (unsigned): More info → Run anyway. Expect **no** UAC
   prompt. Finish with "Start Yeetcraft Companion" ticked.
4. Backend: the sandbox cannot reach the host's `127.0.0.1`, and the
   companion allows plain `http://` only for loopback. Use the hosted backend
   (HTTPS) once its ingest migration is applied, with a real companion key, or
   test capture only by leaving the API URL empty (upload is then verified by
   the local smoke above).
5. In setup, create `C:\Users\WDAGUtilityAccount\Desktop\Logs`, put a synthetic
   log there (for example `testdata/logs/synthetic/spell-damage-death.txt`
   renamed to `WoWCombatLog-011526_200000.txt`), add `Player-9999-00000001`,
   pick a timezone, save. Expect Home → Monitoring and the death captured.
6. Check the tray icon and menu, close-to-tray, Pause/Resume, Diagnostics →
   Export summary.
7. Quit from the tray, start again from the Start menu: settings and counts
   are kept.
8. Uninstall from Settings → Apps: the data page appears. Uninstall once
   **without** the checkbox (data folder `%LOCALAPPDATA%\YeetcraftCompanion`
   and `cmdkey /list:YeetcraftCompanion*` remain), reinstall (data is picked
   up again), then uninstall **with** the checkbox (both are gone).

When it is run, record the result in the release notes; it is the plan's
Phase 6 exit criterion ("Clean-machine test succeeds without developer
tooling"), deferred until the app is distributed.

## Open questions and follow-ups

- **Clean-machine test** waived while the app runs only on the owner's PC;
  run it before distributing the installer.
- **Hosted backend.** Untested against Render until Yeetcraft applies the
  ingest migration there (unchanged from Phase 4).
- **Autostart** with Windows is not implemented (`--minimized` exists for it).
- **Upgrade with pending uploads and an active run** (plan §13) is covered by
  design (data outside the program folder; CI reinstall keeps the database)
  but not yet by a real two-version upgrade, because there is no previous
  release.
- **Tray library** `fyne.io/systray` needs owner approval (decision 2).
- **Retention UI** shows the window in Settings; there is no per-item purge.
