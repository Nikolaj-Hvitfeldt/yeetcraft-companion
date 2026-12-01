package review

import (
	"fmt"
	"strings"
	"time"

	"github.com/Nikolaj-Hvitfeldt/yeetcraft-companion/internal/storage"
)

// FormatCause renders one ranked cause for a person (CLI and desktop).
func FormatCause(c storage.CauseRecord) string {
	var parts []string
	switch c.SourceType {
	case "environmental":
		parts = append(parts, "environmental "+dash(c.EnvironmentalType))
	default:
		label := c.SourceType
		if c.SpellID != 0 {
			label += fmt.Sprintf(" %d", c.SpellID)
		}
		parts = append(parts, label)
	}
	switch {
	case c.PlayerOrigin:
		parts = append(parts, "from a player")
	case c.HasCreatureID:
		parts = append(parts, fmt.Sprintf("from creature %d", c.CreatureID))
	}
	parts = append(parts, fmt.Sprintf("amount %d", c.Amount), fmt.Sprintf("overkill %d", c.Overkill),
		"detector confidence "+dash(c.Confidence))
	return strings.Join(parts, ", ")
}

// EventTime renders when an item died: the canonical instant in UTC, or the
// raw log time when the instant could not be resolved.
func EventTime(it storage.ReviewItem) string {
	if it.DeathInstant != "" {
		if t, err := time.Parse(time.RFC3339Nano, it.DeathInstant); err == nil {
			return t.UTC().Format("2006-01-02T15:04:05.000Z")
		}
		return it.DeathInstant
	}
	if it.LogTimestamp != "" {
		return "log " + it.LogTimestamp + " (unresolved)"
	}
	return "unknown"
}

// DungeonLabel renders the dungeon and keystone level of a run.
func DungeonLabel(run storage.ReviewRun) string {
	switch {
	case run.Unbound:
		return "(no run)"
	case run.DungeonName != "":
		return fmt.Sprintf("%s +%d", run.DungeonName, run.KeystoneLevel)
	default:
		return fmt.Sprintf("map %d +%d", run.MapID, run.KeystoneLevel)
	}
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}
