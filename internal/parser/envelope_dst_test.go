package parser

import (
	"testing"
	"time"
)

// bruteForceDuplicateWallTime is the original per-second scan, kept as the
// reference for the offset-based hasDuplicateWallTime (C1-10).
func bruteForceDuplicateWallTime(loc *time.Location, t time.Time) bool {
	local := t.In(loc)
	start := t.UTC().Add(-time.Hour)
	for offset := time.Duration(0); offset <= 2*time.Hour; offset += time.Second {
		candidate := start.Add(offset)
		if sameWallClock(candidate.In(loc), local) && !candidate.Equal(t.UTC()) {
			return true
		}
	}
	return false
}

func TestHasDuplicateWallTimeMatchesBruteForce(t *testing.T) {
	zones := []struct {
		name       string
		transition time.Time // a UTC instant near a DST change
	}{
		{"America/New_York", time.Date(2026, 11, 1, 6, 0, 0, 0, time.UTC)},    // fall back
		{"America/New_York", time.Date(2026, 3, 8, 7, 0, 0, 0, time.UTC)},     // spring forward
		{"Europe/Copenhagen", time.Date(2026, 10, 25, 1, 0, 0, 0, time.UTC)},  // fall back
		{"Australia/Lord_Howe", time.Date(2026, 4, 4, 15, 0, 0, 0, time.UTC)}, // 30 min shift
		{"UTC", time.Date(2026, 1, 15, 20, 0, 0, 0, time.UTC)},
	}
	sawDuplicate := false
	for _, zone := range zones {
		loc, err := time.LoadLocation(zone.name)
		if err != nil {
			t.Skipf("tz database lacks %s: %v", zone.name, err)
		}
		for delta := -3 * time.Hour; delta <= 3*time.Hour; delta += 7*time.Minute + 500*time.Millisecond {
			instant := zone.transition.Add(delta)
			want := bruteForceDuplicateWallTime(loc, instant)
			sawDuplicate = sawDuplicate || want
			if got := hasDuplicateWallTime(loc, instant); got != want {
				t.Fatalf("%s at %s: got %v, want %v", zone.name, instant.Format(time.RFC3339Nano), got, want)
			}
		}
	}
	if !sawDuplicate {
		t.Fatal("sample never hit a DST overlap; the comparison proves nothing")
	}
}
