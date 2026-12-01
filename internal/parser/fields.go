package parser

import (
	"strconv"
	"strings"
)

// ParseInt64 parses a base-10 integer field with overflow checking. Unlike
// the typed-payload parseIntField, it rejects a leading plus sign.
func ParseInt64(raw string) (int64, bool) {
	if strings.HasPrefix(raw, "+") {
		return 0, false
	}
	value, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0, false
	}
	return value, true
}

// ChallengeModeStart is the run identity read from a CHALLENGE_MODE_START
// line's fields.
type ChallengeModeStart struct {
	DungeonName   string
	MapID         int64
	KeystoneLevel int64
}

// ParseChallengeModeStart reads the dungeon name, map ID and keystone level
// from CHALLENGE_MODE_START fields. It needs at least five fields and ignores
// any extra ones; ok is false when the map ID or keystone level is not a
// base-10 integer. DungeonName aliases fields[1].
func ParseChallengeModeStart(fields []string) (ChallengeModeStart, bool) {
	if len(fields) < 5 {
		return ChallengeModeStart{}, false
	}
	mapID, ok := ParseInt64(fields[2])
	if !ok {
		return ChallengeModeStart{}, false
	}
	keyLevel, ok := ParseInt64(fields[4])
	if !ok {
		return ChallengeModeStart{}, false
	}
	return ChallengeModeStart{DungeonName: fields[1], MapID: mapID, KeystoneLevel: keyLevel}, true
}
