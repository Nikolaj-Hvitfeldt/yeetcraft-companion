// Package logwatcher polls combat-log files with resumable byte offsets.
//
// Offsets are authoritative; polling is only a hint. Truncation and in-place
// replacement (detected by file identity and a persisted head fingerprint)
// create a new file generation and restart from offset zero. NewerCombatLog
// finds a newer WoWCombatLog*.txt in the same folder so capture can follow a
// new logging session; see docs/CAPTURE_REVIEW_FIXES.md.
package logwatcher
