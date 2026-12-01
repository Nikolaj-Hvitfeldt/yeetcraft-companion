package review

import (
	"strings"
	"testing"

	"github.com/Nikolaj-Hvitfeldt/yeetcraft-companion/internal/storage"
)

func spell(overkill, amount int64) storage.CauseRecord {
	return storage.CauseRecord{SourceType: "spell", SpellID: 900001, CreatureID: 900001, HasCreatureID: true, Amount: amount, Overkill: overkill, Confidence: "high"}
}

func env(kind string, overkill int64) storage.CauseRecord {
	return storage.CauseRecord{SourceType: "environmental", EnvironmentalType: kind, Amount: 100000, Overkill: overkill, Confidence: "high"}
}

func ranked(causes ...storage.CauseRecord) []storage.CauseRecord {
	for i := range causes {
		causes[i].Rank = i + 1
	}
	return causes
}

func TestAssess(t *testing.T) {
	cases := []struct {
		name       string
		item       storage.ReviewItem
		confidence Confidence
		reason     string
		yeet       bool
	}{
		{name: "lethal overkill", item: storage.ReviewItem{Causes: ranked(spell(20000, 120000))}, confidence: ConfidenceHigh, reason: "overkill"},
		{name: "no overkill", item: storage.ReviewItem{Causes: ranked(spell(0, 50000), spell(0, 40000))}, confidence: ConfidenceMedium, reason: "delayed effect"},
		{name: "no amount", item: storage.ReviewItem{Causes: ranked(spell(0, 0))}, confidence: ConfidenceLow, reason: "no damage amount"},
		{name: "no causes", item: storage.ReviewItem{}, confidence: ConfidenceLow, reason: "no damage seen"},
		{name: "fall", item: storage.ReviewItem{Causes: ranked(env("Falling", 5000))}, confidence: ConfidenceLow, reason: "Falling", yeet: true},
		{name: "lava without overkill", item: storage.ReviewItem{Causes: ranked(env("Lava", 0), spell(0, 3000))}, confidence: ConfidenceLow, yeet: true},
		{name: "fall but a creature hit was lethal", item: storage.ReviewItem{Causes: ranked(env("Falling", 0), spell(9000, 120000))}, confidence: ConfidenceLow, yeet: false},
		{name: "creature last, fall earlier", item: storage.ReviewItem{Causes: ranked(spell(20000, 120000), env("Falling", 0))}, confidence: ConfidenceHigh, yeet: false},
		{name: "environmental without type", item: storage.ReviewItem{Causes: ranked(env("", 1))}, confidence: ConfidenceLow, reason: "unknown type", yeet: true},
		{name: "held downgrades to low", item: storage.ReviewItem{HoldReason: "run_context_incomplete", Causes: ranked(spell(20000, 120000))}, confidence: ConfidenceLow, reason: "incomplete context (run_context_incomplete)"},
		{name: "unbound run downgrades to low", item: storage.ReviewItem{Run: storage.ReviewRun{Unbound: true}, Causes: ranked(spell(0, 1))}, confidence: ConfidenceLow, reason: "incomplete context"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := Assess(tc.item)
			if a.Confidence != tc.confidence || a.PossibleYeet != tc.yeet {
				t.Fatalf("Assess = %+v, want confidence %s, yeet %v", a, tc.confidence, tc.yeet)
			}
			if !strings.Contains(a.ConfidenceReason, tc.reason) {
				t.Fatalf("reason %q does not mention %q", a.ConfidenceReason, tc.reason)
			}
			if a.PossibleYeet && a.YeetReason == "" {
				t.Fatal("possible_yeet without a reason")
			}
		})
	}
}

// Assess must not modify the evidence it reads (the causes are uploaded as
// stored).
func TestAssessDoesNotMutateCauses(t *testing.T) {
	item := storage.ReviewItem{Causes: ranked(env("Falling", 5000), spell(0, 1))}
	before := append([]storage.CauseRecord(nil), item.Causes...)
	Assess(item)
	for i := range before {
		if before[i] != item.Causes[i] {
			t.Fatalf("cause %d changed: %+v → %+v", i, before[i], item.Causes[i])
		}
	}
}

func TestExplain(t *testing.T) {
	cases := []struct {
		item    storage.ReviewItem
		summary string
		next    string
	}{
		{storage.ReviewItem{Disposition: storage.DispositionHeld, Code: "run_context_incomplete"}, "outside an active Mythic+ run", "ignore"},
		{storage.ReviewItem{Disposition: storage.DispositionHeld, Code: "run_context_incomplete;missing_log_timezone"}, "WOW_LOG_TIMEZONE", "recapture"},
		{storage.ReviewItem{Disposition: storage.DispositionNeedsReview, Code: "unknown_character"}, "no Yeetcraft character", "comes back as duplicate"},
		{storage.ReviewItem{Disposition: storage.DispositionNeedsReview, Code: storage.LocalCodeEncounterUnknown}, "encounter", "recapture"},
		{storage.ReviewItem{Disposition: storage.DispositionNeedsReview, Code: "event_id_conflict"}, "409", "website"},
		{storage.ReviewItem{Disposition: storage.DispositionNeedsReview, Code: storage.LocalCodeRetryExhausted}, "stopped retrying", "requeue"},
		{storage.ReviewItem{Disposition: storage.DispositionFailed, Code: "local_invalid_amount"}, "local contract validation", "requeue"},
		{storage.ReviewItem{Disposition: storage.DispositionFailed, Code: "invalid_ordinal"}, "rejected", "requeue"},
		{storage.ReviewItem{Disposition: storage.DispositionNeedsReview, Code: "something_new"}, "something_new", "requeue"},
		{storage.ReviewItem{Disposition: storage.DispositionFailed}, "no code recorded", "requeue"},
	}
	for _, tc := range cases {
		r := Explain(tc.item)
		if !strings.Contains(r.Summary, tc.summary) || !strings.Contains(r.Next, tc.next) {
			t.Errorf("Explain(%s/%s) = %+v", tc.item.Disposition, tc.item.Code, r)
		}
	}
}

func TestSummarize(t *testing.T) {
	up := &storage.ReviewUpload{}
	items := []storage.ReviewItem{
		// Held events are always low confidence; they must not inflate hints.
		{Disposition: storage.DispositionHeld, HoldReason: "run_context_incomplete", Causes: ranked(env("Falling", 1))},
		{Disposition: storage.DispositionNeedsReview, Upload: up, Causes: ranked(spell(1, 1))},
		{Disposition: storage.DispositionFailed, Upload: up, Causes: ranked(spell(0, 0))},
		{Disposition: storage.DispositionUploaded, Upload: up, Causes: ranked(env("Falling", 1))},
		{Disposition: storage.DispositionPending, Upload: up, Causes: ranked(spell(1, 1))},
		// Ignored items are neither waiting nor hinted.
		{Disposition: storage.DispositionIgnored, Upload: up, Causes: ranked(env("Falling", 1))},
	}
	s := Summarize(CountDispositions(items), items)
	if s.TotalNeedsReview() != 3 || s.FormatBreakdown() != "held 1, needs_review 1, failed 1" {
		t.Fatalf("needs review = %d (%s)", s.TotalNeedsReview(), s.FormatBreakdown())
	}
	if s.Ignored != 1 || s.LowConfidence != 2 || s.PossibleYeet != 1 {
		t.Fatalf("summary = %+v", s)
	}
	if Hintable(items[0]) || Hintable(items[5]) || !Hintable(items[3]) {
		t.Fatal("Hintable must accept outbox events only, not held or ignored")
	}
}

func TestServerHeld(t *testing.T) {
	held := storage.ReviewItem{Upload: &storage.ReviewUpload{Outcome: storage.OutcomeNeedsReview}}
	if !ServerHeld(held) {
		t.Fatal("server needs_review outcome not detected")
	}
	for _, it := range []storage.ReviewItem{
		{},
		{Upload: &storage.ReviewUpload{Outcome: storage.OutcomeAccepted}},
		{Upload: &storage.ReviewUpload{LastErrorCode: storage.LocalCodeEncounterUnknown}},
	} {
		if ServerHeld(it) {
			t.Fatalf("ServerHeld(%+v) = true", it)
		}
	}
}
