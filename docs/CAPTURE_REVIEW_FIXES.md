# Capture and CLI fixes from the 2026-12 review (C1, C3)

Decisions and assumptions behind the capture fixes. Finding IDs refer to the
companion code and security review (sections C1 capture, C3 CLI).

## Run lifecycle (C1-01, C3-01)

- `session.Manager` owns the run lifecycle. Capture feeds each event to the
  session first and ends the detection tracker's run whenever the session has
  no current run, so the two can no longer disagree.
- A `CHALLENGE_MODE_END` with `success=0` and a keystone level above zero now
  ends the run. The session records it as `abandoned`.
  **Assumption:** WoW writes nothing more for that key after such a line. We
  have not checked whether a key finished over time writes `success=0` or
  `success=1`. If it writes `success=0`, the run is stored as `abandoned`
  instead of `completed`. Its deaths keep their IDs and still upload.
- Deaths after a run ends (successful or failed END, inactivity timeout) are
  held as `run_context_incomplete`. As before, they are filed under the last
  run for review context and are never uploadable.
- Shutdown (Ctrl+C, SIGTERM, closing the console) no longer abandons the
  active run. Capture exits 0, and a `context.Canceled` from a poll that raced
  the signal counts as a clean exit. The run stays `active`, so a restart
  mid-key re-binds later deaths. The inactivity timeout or the next
  `CHALLENGE_MODE_START` closes it if the key really ended.
- Known gap, not changed here: the inactivity timer resets on every
  non-metadata line. With logging left on it rarely fires.

## Log reading (C1-02, C1-03, C1-05)

- A line over 256 KiB no longer stops capture. The parser skips to the next
  `\n`, counts the line in the parser state (`oversizedLines`), and carries on.
  If the input ends inside such a line, `discardingLine` is persisted so the
  next poll keeps skipping. Lines parsed as malformed are counted too
  (`malformedLines`). `status` shows both counts for the current log
  generation. Skipped content is never printed.
- **Following a new log file.** Capture follows a newer `WoWCombatLog*.txt`
  only when `--log-file` itself has a combat-log name. After the current file
  has had an idle poll (`--once` does not wait for one), capture switches to
  the newest file in the same folder with a strictly later modification time.
  It starts that file at its own committed offset, or offset 0. The active run
  carries over, and line-scoped detection state (damage buffers, open
  encounter) is reset. If the followed file is deleted, capture moves to the
  newest remaining combat log instead of exiting.
  Behaviour change: `--once --log-file <old log>` also reads any newer logs in
  that folder. IDs are content-hashed, so nothing is duplicated.
  **Assumption:** retail starts a new timestamped file each time logging
  starts and never writes to the old one again (evidence backlog in
  [COMBAT_LOG_CAPABILITIES.md](./COMBAT_LOG_CAPABILITIES.md)).
- The SHA-256 of the first 4096 bytes is stored with the file offset
  (`files.head_fingerprint`, migration v4). When the stored and current
  fingerprints both cover the full 4096 bytes and differ, the file was
  rewritten, whatever its size. This includes a rewrite that happened while
  the companion was stopped. The truncation check now includes the buffered
  partial line (`size < offset + len(partial)`).

## Detection (C1-04, C1-06 to C1-09)

- Damage is buffered only for tracked players. Strings that are kept are
  cloned so they do not pin whole log lines in memory.
- The encounter context is cleared on `CHALLENGE_MODE_START`, on any
  `CHALLENGE_MODE_END` that ends a run, on any `ENCOUNTER_END` (even one with
  a different ID), and on a file reset.
- Cause lookback is bounded to 10 s of log time. The old 500-line bound
  applies only when a timestamp does not parse. Damage buffers are cleared on
  a new file generation or file switch, and on `CHALLENGE_MODE_START`.
- The tracker releases candidates after capture persists them. Ordinals are
  pruned at run boundaries.
- Integer fields use `strconv.ParseInt`, so an overflowing map ID no longer
  wraps into a bogus run.

## CLI (C3-04, C3-06)

- `--poll-interval` accepts any Go duration (`1h` included), and a bare
  number still means milliseconds. Zero or a negative value is refused. So is
  `--inactivity-timeout` of zero or less. Both checks run before anything is
  written.
- `logprobe --deaths` redacts victim GUIDs (`Player-<redacted>-0004`) unless
  `--show-guids` is given.

## Storage touchpoints

Migration v4 adds only `files.head_fingerprint`, plus the read-only
`GetLatestFileState` used by `status`. No upload code changed.
