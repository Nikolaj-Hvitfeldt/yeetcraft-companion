package detection

import (
	"fmt"
	"testing"
	"time"
	"unsafe"

	"github.com/Nikolaj-Hvitfeldt/yeetcraft-companion/internal/parser"
)

const (
	regVersion   = "COMBAT_LOG_VERSION,22,ADVANCED_LOG_ENABLED,1,BUILD_VERSION,12.0.0,PROJECT_ID,1"
	regTracked   = "Player-9999-00000001"
	regUntracked = "Player-9999-00000077"
	// Marker lines run a callback instead of being observed.
	regCallEnd   = "<call:EndRun>"
	regCallReset = "<call:ResetFileState>"
)

func regStart(clock string) string {
	return "1/15/2026 " + clock + ` CHALLENGE_MODE_START,"Synthetic Dungeon",501,100,12,[1]`
}

func regEnd(clock string, success int, key int) string {
	return fmt.Sprintf("1/15/2026 %s CHALLENGE_MODE_END,501,%d,%d,1800000,1800,1800", clock, success, key)
}

func regEncounterStart(clock string, id int) string {
	return fmt.Sprintf(`1/15/2026 %s ENCOUNTER_START,%d,"Synthetic Boss",8,5,9999`, clock, id)
}

func regEncounterEnd(clock string, id int) string {
	return fmt.Sprintf(`1/15/2026 %s ENCOUNTER_END,%d,"Synthetic Boss",8,5,1,30000`, clock, id)
}

func regSpell(clock, dest string, spellID int) string {
	return fmt.Sprintf(`1/15/2026 %s SPELL_DAMAGE,Creature-0-9999-9999-99999-900001-0000000001,"Synthetic Caster",0xa48,0x0,%s,"Victim-SyntheticRealm",0x512,0x0,%d,"Synthetic Bolt",0x40,%s,0000000000000000,0,100000,0,50000,1000,0,0,0,0,100,100,0,10.00,20.00,9999,0.0000,500,120000,120000,20000,0x40,0,0,0,nil,nil,nil,ST`, clock, dest, spellID, dest)
}

func regDied(clock, victim string) string {
	return fmt.Sprintf(`1/15/2026 %s UNIT_DIED,0000000000000000,nil,0x80000000,0x80000000,%s,"Victim-SyntheticRealm",0x512,0x0,0,0`, clock, victim)
}

func regFeed(t *testing.T, tracker *Tracker, lines []string) {
	t.Helper()
	state := &parser.ParserState{}
	for i, line := range lines {
		switch line {
		case regCallEnd:
			tracker.EndRun()
			continue
		case regCallReset:
			tracker.ResetFileState()
			continue
		}
		if err := tracker.Observe(parser.ParseLine(i+1, line, state)); err != nil {
			t.Fatal(err)
		}
	}
}

func regTracker(t *testing.T) *Tracker {
	t.Helper()
	tracker, err := NewTracker([]string{regTracked}, testLogTimezone(t))
	if err != nil {
		t.Fatal(err)
	}
	return tracker
}

// C1-01: the run must end on a failed END with a key level, and on EndRun
// (session inactivity or shutdown), so later deaths never bind to the old run.
func TestTrackerRunEndsOnFailedEndAndEndRun(t *testing.T) {
	tests := []struct {
		name     string
		lines    []string
		wantHold []DeathHoldReason
	}{
		{
			name:     "failed END with key level ends the run",
			lines:    []string{regVersion, regStart("20:00:00.0000"), regDied("20:01:00.0000", regTracked), regEnd("20:02:00.0000", 0, 12), regDied("20:30:00.0000", regTracked)},
			wantHold: []DeathHoldReason{DeathHoldNone, DeathHoldRunContextIncomplete},
		},
		{
			name:     "zeroed END does not end a run",
			lines:    []string{regVersion, regStart("20:00:00.0000"), regEnd("20:00:30.0000", 0, 0), regDied("20:01:00.0000", regTracked)},
			wantHold: []DeathHoldReason{DeathHoldNone},
		},
		{
			name:     "EndRun from the session ends the run",
			lines:    []string{regVersion, regStart("20:00:00.0000"), regCallEnd, regDied("20:31:00.0000", regTracked)},
			wantHold: []DeathHoldReason{DeathHoldRunContextIncomplete},
		},
		{
			name:     "successful END still ends the run",
			lines:    []string{regVersion, regStart("20:00:00.0000"), regEnd("20:20:00.0000", 1, 12), regDied("20:21:00.0000", regTracked)},
			wantHold: []DeathHoldReason{DeathHoldRunContextIncomplete},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tracker := regTracker(t)
			regFeed(t, tracker, tt.lines)
			deaths := tracker.Deaths()
			if len(deaths) != len(tt.wantHold) {
				t.Fatalf("deaths = %d, want %d", len(deaths), len(tt.wantHold))
			}
			for i, want := range tt.wantHold {
				if deaths[i].HoldReason != want {
					t.Fatalf("death %d hold = %q, want %q", i, deaths[i].HoldReason, want)
				}
				if want != DeathHoldNone && deaths[i].CanComputeIDs() {
					t.Fatalf("death %d outside a run must not produce IDs", i)
				}
			}
		})
	}
}

// C1-06: encounter context is cleared on START, END, a mismatched
// ENCOUNTER_END and a file reset.
func TestTrackerEncounterResets(t *testing.T) {
	tests := []struct {
		name  string
		lines []string
	}{
		{"new key after disconnect mid-boss", []string{regVersion, regStart("20:00:00.0000"), regEncounterStart("20:05:00.0000", 9001), regStart("21:00:00.0000"), regDied("21:01:00.0000", regTracked)}},
		{"failed END", []string{regVersion, regStart("20:00:00.0000"), regEncounterStart("20:05:00.0000", 9001), regEnd("20:06:00.0000", 0, 12), regDied("20:07:00.0000", regTracked)}},
		{"mismatched ENCOUNTER_END", []string{regVersion, regStart("20:00:00.0000"), regEncounterStart("20:05:00.0000", 9001), regEncounterEnd("20:06:00.0000", 9002), regDied("20:07:00.0000", regTracked)}},
		{"file reset", []string{regVersion, regStart("20:00:00.0000"), regEncounterStart("20:05:00.0000", 9001), regCallReset, regDied("20:07:00.0000", regTracked)}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tracker := regTracker(t)
			regFeed(t, tracker, tt.lines)
			deaths := tracker.Deaths()
			if len(deaths) != 1 {
				t.Fatalf("deaths = %d", len(deaths))
			}
			if deaths[0].Encounter.Active || deaths[0].Encounter.EncounterID != 0 {
				t.Fatalf("encounter = %+v, want none", deaths[0].Encounter)
			}
		})
	}
}

// The encounter is still reported while it is open (unchanged behaviour).
func TestTrackerEncounterKeptWhileOpen(t *testing.T) {
	tracker := regTracker(t)
	regFeed(t, tracker, []string{regVersion, regStart("20:00:00.0000"), regEncounterStart("20:05:00.0000", 9001), regDied("20:06:00.0000", regTracked)})
	if got := tracker.Deaths()[0].Encounter; !got.Active || got.EncounterID != 9001 {
		t.Fatalf("encounter = %+v, want 9001", got)
	}
}

// C1-04: only tracked players get damage buffers.
func TestTrackerBuffersOnlyTrackedPlayers(t *testing.T) {
	tracker := regTracker(t)
	lines := []string{regVersion, regStart("20:00:00.0000")}
	for i := 0; i < 50; i++ {
		lines = append(lines, regSpell("20:00:01.0000", fmt.Sprintf("Player-9999-%08d", 1000+i), 900001))
	}
	lines = append(lines, regSpell("20:00:02.0000", regTracked, 900001))
	regFeed(t, tracker, lines)
	if len(tracker.buffers) != 1 || tracker.buffers[regTracked] == nil {
		t.Fatalf("buffers = %d, want only the tracked player", len(tracker.buffers))
	}
}

// C1-04: kept strings must not share memory with the raw log line.
func TestTrackerDetachesKeptStrings(t *testing.T) {
	tracker := regTracker(t)
	state := &parser.ParserState{}
	_ = parser.ParseLine(1, regVersion, state)
	hitLine := regSpell("20:00:01.0000", regTracked, 900001)
	deathLine := regDied("20:00:02.0000", regTracked)
	for i, line := range []string{hitLine, deathLine} {
		if err := tracker.Observe(parser.ParseLine(i+2, line, state)); err != nil {
			t.Fatal(err)
		}
	}
	within := func(s, line string) bool {
		if s == "" {
			return false
		}
		start := uintptr(unsafe.Pointer(unsafe.StringData(line)))
		p := uintptr(unsafe.Pointer(unsafe.StringData(s)))
		return p >= start && p < start+uintptr(len(line))
	}
	hit := tracker.buffers[regTracked].entries[0]
	for _, s := range []string{hit.Timestamp, hit.SourceGUID, hit.SourceName, hit.SpellName, hit.EventType} {
		if within(s, hitLine) {
			t.Fatalf("buffered hit field %q still points into the raw line", s)
		}
	}
	death := tracker.Deaths()[0]
	if within(death.Timestamp, deathLine) || within(death.VictimGUID, deathLine) {
		t.Fatal("death candidate still points into the raw line")
	}
}

// C1-07: lookback is bounded by log time, and buffers do not survive a file
// reset where line numbers restart.
func TestTrackerCauseLookback(t *testing.T) {
	filler := make([]string, 600)
	for i := range filler {
		filler[i] = regSpell("20:00:05.0000", regUntracked, 1)
	}
	longGap := append([]string{regVersion, regStart("20:00:00.0000"), regSpell("20:00:04.0000", regTracked, 900001)}, filler...)
	longGap = append(longGap, regDied("20:00:06.0000", regTracked))
	tests := []struct {
		name       string
		lines      []string
		wantCauses int
	}{
		{"hit 600 lines earlier but 2s before death counts", longGap, 1},
		{"hit 30s before death is too old", []string{regVersion, regStart("20:00:00.0000"), regSpell("20:00:01.0000", regTracked, 900001), regDied("20:00:31.0000", regTracked)}, 0},
		{"hit 9s before death counts", []string{regVersion, regStart("20:00:00.0000"), regSpell("20:00:01.0000", regTracked, 900001), regDied("20:00:10.0000", regTracked)}, 1},
		{"file reset drops old-file hits", []string{regVersion, regStart("20:00:00.0000"), regSpell("20:00:01.0000", regTracked, 900001), regCallReset, regDied("20:00:02.0000", regTracked)}, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tracker := regTracker(t)
			regFeed(t, tracker, tt.lines)
			deaths := tracker.Deaths()
			if len(deaths) != 1 {
				t.Fatalf("deaths = %d", len(deaths))
			}
			if len(deaths[0].Causes) != tt.wantCauses {
				t.Fatalf("causes = %d, want %d", len(deaths[0].Causes), tt.wantCauses)
			}
		})
	}
}

// When timestamps do not parse the old 500-line bound still applies.
func TestDamageBufferLineFallback(t *testing.T) {
	buf := newDamageBuffer(4)
	buf.add(DamageHit{LineNumber: 10})
	buf.add(DamageHit{LineNumber: 900})
	got := buf.snapshotBefore(1000, time.Time{})
	if len(got) != 1 || got[0].LineNumber != 900 {
		t.Fatalf("snapshot = %+v, want only line 900", got)
	}
}

// C1-08: released candidates are dropped and ordinals are pruned at run end.
func TestTrackerReleaseAndOrdinalPruning(t *testing.T) {
	tracker := regTracker(t)
	regFeed(t, tracker, []string{
		regVersion, regStart("20:00:00.0000"),
		regDied("20:01:00.0000", regTracked), regDied("20:02:00.0000", regTracked), regDied("20:02:00.0000", regUntracked),
	})
	if len(tracker.ordinals) != 2 {
		t.Fatalf("ordinals = %d, want 2", len(tracker.ordinals))
	}
	tracker.ReleaseDeaths(1)
	if got := tracker.Deaths(); len(got) != 1 || got[0].Timestamp != "1/15/2026 20:02:00.0000" {
		t.Fatalf("after release: %+v", got)
	}
	tracker.ReleaseDeaths(5)
	if tracker.Deaths() != nil {
		t.Fatal("release beyond length should empty the list")
	}
	tracker.ReleaseUntrackedDeaths(1)
	if tracker.UntrackedDeaths() != nil {
		t.Fatal("untracked deaths not released")
	}
	tracker.EndRun()
	if len(tracker.ordinals) != 0 {
		t.Fatalf("ordinals after run end = %d", len(tracker.ordinals))
	}
}

// C1-09: integer fields must not wrap on overflow.
func TestParseInt64(t *testing.T) {
	tests := []struct {
		raw    string
		want   int64
		wantOK bool
	}{
		{"501", 501, true},
		{"-7", -7, true},
		{"0", 0, true},
		{"9223372036854775807", 9223372036854775807, true},
		{"9223372036854775808", 0, false},
		{"99999999999999999999", 0, false},
		{"", 0, false},
		{"-", 0, false},
		{"+5", 0, false},
		{"12a", 0, false},
	}
	for _, tt := range tests {
		got, ok := parseInt64(tt.raw)
		if got != tt.want || ok != tt.wantOK {
			t.Fatalf("parseInt64(%q) = %d, %v; want %d, %v", tt.raw, got, ok, tt.want, tt.wantOK)
		}
	}
}

// A corrupt START with an overflowing map ID must not start a run.
func TestTrackerIgnoresOverflowingStart(t *testing.T) {
	tracker := regTracker(t)
	regFeed(t, tracker, []string{
		regVersion,
		`1/15/2026 20:00:00.0000 CHALLENGE_MODE_START,"Synthetic Dungeon",99999999999999999999,100,12,[1]`,
		regDied("20:01:00.0000", regTracked),
	})
	if tracker.RunActive() || tracker.Deaths()[0].HoldReason != DeathHoldRunContextIncomplete {
		t.Fatal("overflowing START must not activate a run")
	}
}
