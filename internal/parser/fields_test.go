package parser

import "testing"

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
		got, ok := ParseInt64(tt.raw)
		if got != tt.want || ok != tt.wantOK {
			t.Fatalf("ParseInt64(%q) = %d, %v; want %d, %v", tt.raw, got, ok, tt.want, tt.wantOK)
		}
	}
}

func TestParseChallengeModeStart(t *testing.T) {
	tests := []struct {
		name   string
		fields []string
		want   ChallengeModeStart
		wantOK bool
	}{
		{"valid", []string{"CHALLENGE_MODE_START", "Synthetic Dungeon", "2290", "375", "12", "[1]"}, ChallengeModeStart{"Synthetic Dungeon", 2290, 12}, true},
		{"exactly five fields", []string{"CHALLENGE_MODE_START", "", "1", "2", "3"}, ChallengeModeStart{"", 1, 3}, true},
		{"too few fields", []string{"CHALLENGE_MODE_START", "D", "1", "2"}, ChallengeModeStart{}, false},
		{"overflowing map ID", []string{"CHALLENGE_MODE_START", "D", "99999999999999999999", "2", "3"}, ChallengeModeStart{}, false},
		{"plus-signed key level", []string{"CHALLENGE_MODE_START", "D", "1", "2", "+3"}, ChallengeModeStart{}, false},
		{"non-numeric key level", []string{"CHALLENGE_MODE_START", "D", "1", "2", "x"}, ChallengeModeStart{}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := ParseChallengeModeStart(tt.fields)
			if ok != tt.wantOK || got != tt.want {
				t.Fatalf("ParseChallengeModeStart() = %+v, %v; want %+v, %v", got, ok, tt.want, tt.wantOK)
			}
		})
	}
}
