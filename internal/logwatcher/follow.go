package logwatcher

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// IsCombatLogName reports whether name looks like a retail combat-log file:
// WoWCombatLog.txt or WoWCombatLog-<stamp>.txt, case-insensitively.
//
// Assumption (not yet verified against fixtures, see
// docs/COMBAT_LOG_CAPABILITIES.md): retail starts a new timestamped
// WoWCombatLog-*.txt each time logging starts, and never writes to the old one
// again.
func IsCombatLogName(name string) bool {
	lower := strings.ToLower(name)
	return strings.HasPrefix(lower, "wowcombatlog") && strings.HasSuffix(lower, ".txt")
}

// NewerCombatLog looks in the directory of current for a combat-log file
// modified strictly later than current. It returns the newest such file, or
// ok=false when current is still the newest. Only files matching
// IsCombatLogName are considered, and only when current itself matches, so a
// log given by an unrelated name is never swapped out.
//
// When current no longer exists, the newest combat log in the directory is
// returned.
func NewerCombatLog(current string) (string, bool, error) {
	if !IsCombatLogName(filepath.Base(current)) {
		return "", false, nil
	}
	dir := filepath.Dir(current)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", false, fmt.Errorf("list combat log directory: %w", err)
	}

	var threshold int64 = -1 << 63
	if info, err := os.Stat(current); err == nil {
		threshold = info.ModTime().UnixNano()
	} else if !os.IsNotExist(err) {
		return "", false, fmt.Errorf("stat combat log: %w", err)
	}

	best := ""
	bestTime := threshold
	for _, entry := range entries {
		if entry.IsDir() || !IsCombatLogName(entry.Name()) {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		if sameLogPath(path, current) {
			continue
		}
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() {
			continue // removed while listing, or not a plain file
		}
		modTime := info.ModTime().UnixNano()
		// Strictly newer only: equal modification times never switch, so
		// two logs written in the same clock tick cannot flap.
		if modTime > bestTime {
			best, bestTime = path, modTime
		}
	}
	if best == "" {
		return "", false, nil
	}
	return best, true, nil
}

func sameLogPath(a, b string) bool {
	return strings.EqualFold(filepath.Clean(a), filepath.Clean(b))
}
