package detection

import (
	"strconv"
	"strings"
	"time"

	"github.com/Nikolaj-Hvitfeldt/yeetcraft-companion/internal/parser"
)

type runTracker struct {
	active           bool
	mapID            int64
	keystoneLevel    int64
	dungeonName      string
	startInstant     string
	startInstantHold parser.InstantHoldReason
}

// RestoreRun rehydrates active Mythic+ context after process restart.
func (t *Tracker) RestoreRun(run RunContext) {
	t.run.active = run.Active
	t.run.mapID = run.MapID
	t.run.keystoneLevel = run.KeystoneLevel
	t.run.dungeonName = strings.Clone(run.DungeonName)
	t.run.startInstant = run.StartInstant
	t.run.startInstantHold = run.StartInstantHold
}

// EndRun ends the active run, if any. Capture calls it when the session
// manager closes a run the tracker cannot see in the log itself (inactivity
// timeout, shutdown), so deaths after that point are held as
// run_context_incomplete instead of binding to the stale run.
func (t *Tracker) EndRun() {
	if !t.run.active {
		return
	}
	t.run.active = false
	t.endRunScopedState()
}

// RunActive reports whether the tracker currently binds deaths to a run.
func (t *Tracker) RunActive() bool {
	return t.run.active
}

// ResetFileState drops state tied to line positions in the current file. Call
// it when the watcher starts a new file generation or switches files: line
// numbers restart there, and buffered hits or an open encounter from the old
// content must not be attributed to new deaths. The run itself is kept; a new
// combat-log file does not end a Mythic+ key.
func (t *Tracker) ResetFileState() {
	t.encounter.reset()
	clear(t.buffers)
}

// endRunScopedState clears what must not outlive a run boundary.
func (t *Tracker) endRunScopedState() {
	t.encounter.reset()
	// Ordinal keys include the run start, so entries for an ended run can
	// never match again; dropping them bounds the map to one run.
	clear(t.ordinals)
}

func (r *runTracker) context() RunContext {
	return RunContext{
		Active:           r.active,
		MapID:            r.mapID,
		KeystoneLevel:    r.keystoneLevel,
		DungeonName:      r.dungeonName,
		StartInstant:     r.startInstant,
		StartInstantHold: r.startInstantHold,
	}
}

func (r *runTracker) hasCompleteStart() bool {
	return r.startInstant != "" && r.startInstantHold == ""
}

// observe applies START/END and reports whether a run boundary was crossed.
func (r *runTracker) observe(event parser.Event, loc *time.Location) bool {
	switch event.EventType {
	case "CHALLENGE_MODE_START":
		return r.observeStart(event, loc)
	case "CHALLENGE_MODE_END":
		return r.observeEnd(event)
	}
	return false
}

func (r *runTracker) observeStart(event parser.Event, loc *time.Location) bool {
	fields := event.Fields
	if len(fields) < 5 {
		return false
	}
	mapID, ok := parseInt64(fields[2])
	if !ok {
		return false
	}
	keyLevel, ok := parseInt64(fields[4])
	if !ok {
		return false
	}
	res := parser.ResolveCanonicalInstant(event.Envelope.Raw, loc)
	r.active = true
	r.mapID = mapID
	r.dungeonName = strings.Clone(fields[1])
	r.keystoneLevel = keyLevel
	r.startInstant = res.Canonical
	r.startInstantHold = res.HoldReason
	return true
}

func (r *runTracker) observeEnd(event parser.Event) bool {
	if event.Typed.Status != parser.TypedStatusParsed {
		return false
	}
	payload, ok := event.Typed.Payload.(parser.ChallengeModeEndPayload)
	if !ok {
		return false
	}
	// Retail logs emit zeroed END lines when entering an instance before START.
	if !payload.Success && payload.KeystoneLevel == 0 {
		return false
	}
	// A failed END with a keystone level ends the run too (abandoned or
	// depleted; session.Manager records it as abandoned). Assumption: retail
	// writes no further events for that key after any non-zeroed END.
	wasActive := r.active
	r.active = false
	return wasActive
}

type encounterTracker struct {
	active        bool
	encounterID   int64
	encounterName string
}

func (e *encounterTracker) reset() {
	*e = encounterTracker{}
}

func (e *encounterTracker) context() EncounterContext {
	if !e.active {
		return EncounterContext{}
	}
	return EncounterContext{
		Active:        e.active,
		EncounterID:   e.encounterID,
		EncounterName: e.encounterName,
	}
}

func (e *encounterTracker) observe(event parser.Event) {
	switch event.EventType {
	case "ENCOUNTER_START":
		if event.Typed.Status != parser.TypedStatusParsed {
			return
		}
		payload, ok := event.Typed.Payload.(parser.EncounterStartPayload)
		if !ok {
			return
		}
		e.active = true
		e.encounterID = payload.EncounterID
		e.encounterName = strings.Clone(payload.EncounterName)
	case "ENCOUNTER_END":
		// Any END closes the open encounter, even one with another ID: only
		// one boss encounter is in progress at a time, and a missed END (for
		// example after a disconnect) must not leak the old boss into later
		// deaths. An unparsable END line closes it too.
		e.reset()
	}
}

// parseInt64 parses a base-10 integer field with overflow checking.
func parseInt64(raw string) (int64, bool) {
	// The previous hand-rolled parser rejected a leading plus sign; keep that.
	if strings.HasPrefix(raw, "+") {
		return 0, false
	}
	value, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0, false
	}
	return value, true
}
