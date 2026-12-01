package detection

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/Nikolaj-Hvitfeldt/yeetcraft-companion/internal/parser"
)

// ErrNoTrackedGUIDs is returned when NewTracker is called with an empty or nil GUID list.
var ErrNoTrackedGUIDs = errors.New("tracked guids required")

// ErrInvalidTrackedGUID is returned when a tracked GUID does not match the Player- prefix shape.
var ErrInvalidTrackedGUID = errors.New("invalid tracked player guid")

var playerGUIDPattern = regexp.MustCompile(`^Player-[0-9A-Za-z]+-[0-9A-Za-z]+$`)

type ordinalKey struct {
	victim       string
	deathInstant string
	runStart     string
}

// Tracker consumes parsed combat-log events and accumulates death candidates.
type Tracker struct {
	tracked     map[string]struct{}
	allPlayers  bool
	logTimezone *time.Location

	run       runTracker
	encounter encounterTracker
	buffers   map[string]*damageBuffer
	ordinals  map[ordinalKey]int
	deaths    []DeathCandidate
	untracked []UntrackedDeath
}

// UntrackedDeath is a death of an untracked player during an active run. It
// deliberately carries no identity.
type UntrackedDeath struct {
	LineNumber int
	Run        RunContext
}

// UntrackedDeaths returns untracked deaths observed during runs and not yet
// released, in order.
func (t *Tracker) UntrackedDeaths() []UntrackedDeath {
	if len(t.untracked) == 0 {
		return nil
	}
	out := make([]UntrackedDeath, len(t.untracked))
	copy(out, t.untracked)
	return out
}

// ReleaseUntrackedDeaths drops the first n untracked deaths, which the caller
// has persisted, so a long-running process does not keep them forever.
func (t *Tracker) ReleaseUntrackedDeaths(n int) {
	t.untracked = releasePrefix(t.untracked, n)
}

// NewTracker returns a tracker that records deaths only for the listed player GUIDs.
// An empty or nil list is an error; production capture must never default to track-all.
// logTimezone resolves timezone-less envelope stamps; nil yields missing_log_timezone holds.
func NewTracker(trackedGUIDs []string, logTimezone *time.Location) (*Tracker, error) {
	if len(trackedGUIDs) == 0 {
		return nil, ErrNoTrackedGUIDs
	}
	t := &Tracker{
		buffers:     make(map[string]*damageBuffer),
		tracked:     make(map[string]struct{}, len(trackedGUIDs)),
		ordinals:    make(map[ordinalKey]int),
		logTimezone: logTimezone,
	}
	for _, guid := range trackedGUIDs {
		if guid == "" {
			return nil, ErrNoTrackedGUIDs
		}
		if !playerGUIDPattern.MatchString(guid) {
			return nil, fmt.Errorf("%w: %s", ErrInvalidTrackedGUID, guid)
		}
		t.tracked[guid] = struct{}{}
	}
	return t, nil
}

// NewDiagnosticTracker returns a tracker that records every player death.
// It is the only supported path to track-all behavior and is intended for logprobe diagnostics.
func NewDiagnosticTracker(logTimezone *time.Location) *Tracker {
	return &Tracker{
		allPlayers:  true,
		buffers:     make(map[string]*damageBuffer),
		ordinals:    make(map[ordinalKey]int),
		logTimezone: logTimezone,
	}
}

// Observe ingests one parsed event.
func (t *Tracker) Observe(event parser.Event) error {
	if event.Kind == parser.KindMetadata {
		if t.run.observe(event, t.logTimezone) {
			// START or END is a run boundary: a boss encounter, ordinals,
			// and (on START) pre-key damage do not carry across it.
			t.endRunScopedState()
			if event.EventType == "CHALLENGE_MODE_START" {
				clear(t.buffers)
			}
		}
		t.encounter.observe(event)
		return nil
	}
	if event.Kind != parser.KindCommonHeader || event.Common == nil {
		return nil
	}
	if hit, ok := extractDamageHit(event); ok {
		dest := event.Common.DestGUID
		// Only tracked players need cause evidence; buffering every player
		// in a city or battleground would grow without bound.
		if !isPlayerGUID(dest) || !t.tracks(dest) {
			return nil
		}
		buf := t.bufferFor(dest)
		buf.add(hit)
	}
	if event.EventType == "UNIT_DIED" {
		t.observeDeath(event)
	}
	return nil
}

// Deaths returns accumulated candidates not yet released, in encounter order.
func (t *Tracker) Deaths() []DeathCandidate {
	if len(t.deaths) == 0 {
		return nil
	}
	out := make([]DeathCandidate, len(t.deaths))
	copy(out, t.deaths)
	return out
}

// ReleaseDeaths drops the first n candidates, which the caller has persisted,
// so a long-running process does not keep or re-copy them on every poll.
func (t *Tracker) ReleaseDeaths(n int) {
	t.deaths = releasePrefix(t.deaths, n)
}

// releasePrefix drops the first n elements without pinning the old array.
func releasePrefix[T any](s []T, n int) []T {
	if n <= 0 {
		return s
	}
	if n >= len(s) {
		return nil
	}
	rest := make([]T, len(s)-n)
	copy(rest, s[n:])
	return rest
}

func (t *Tracker) bufferFor(guid string) *damageBuffer {
	buf, ok := t.buffers[guid]
	if !ok {
		buf = newDamageBuffer(defaultDamageCapacity)
		t.buffers[strings.Clone(guid)] = buf
	}
	return buf
}

func (t *Tracker) observeDeath(event parser.Event) {
	victim := event.Common.DestGUID
	if !isPlayerGUID(victim) {
		return
	}
	if !t.tracks(victim) {
		// Untracked party members never become statistics, but their deaths
		// during a run are counted so a misconfigured or new character of a
		// tracked person cannot vanish without a trace. Only the run context
		// is kept: no GUID, name, or realm.
		if t.run.active && t.run.hasCompleteStart() {
			t.untracked = append(t.untracked, UntrackedDeath{LineNumber: event.LineNumber, Run: t.run.context()})
		}
		return
	}
	// Kept strings are cloned so they do not pin the whole raw log line.
	victim = strings.Clone(victim)
	timestamp := strings.Clone(event.Envelope.Raw)

	deathRes := parser.ResolveCanonicalInstant(timestamp, t.logTimezone)
	runCtx := t.run.context()

	hold := DeathHoldNone
	if !t.run.active || !t.run.hasCompleteStart() {
		hold = DeathHoldRunContextIncomplete
	}

	diedAt, _ := parser.TryParseEnvelopeTimestamp(timestamp)
	candidate := DeathCandidate{
		LineNumber:       event.LineNumber,
		Timestamp:        timestamp,
		DeathInstant:     deathRes.Canonical,
		DeathInstantHold: deathRes.HoldReason,
		HoldReason:       hold,
		VictimGUID:       victim,
		Run:              runCtx,
		Encounter:        t.encounter.context(),
		Causes:           rankCauses(t.damageBeforeDeath(victim, event.LineNumber, diedAt)),
	}

	if hold == DeathHoldNone && deathRes.HoldReason == "" && t.run.hasCompleteStart() {
		key := ordinalKey{
			victim:       victim,
			deathInstant: deathRes.Canonical,
			runStart:     t.run.startInstant,
		}
		candidate.Ordinal = t.ordinals[key]
		candidate.OrdinalAssigned = true
		t.ordinals[key] = candidate.Ordinal + 1
	}

	t.deaths = append(t.deaths, candidate)
}

func (t *Tracker) damageBeforeDeath(victim string, lineNumber int, diedAt time.Time) []DamageHit {
	if buf := t.buffers[victim]; buf != nil {
		return buf.snapshotBefore(lineNumber, diedAt)
	}
	return nil
}

func (t *Tracker) tracks(guid string) bool {
	if t.allPlayers {
		return true
	}
	_, ok := t.tracked[guid]
	return ok
}
