package review

import (
	"fmt"
	"strings"

	"github.com/Nikolaj-Hvitfeldt/yeetcraft-companion/internal/storage"
)

// Confidence is the local, event-level cause confidence (§6.6).
type Confidence string

const (
	ConfidenceHigh   Confidence = "high"
	ConfidenceMedium Confidence = "medium"
	ConfidenceLow    Confidence = "low"
)

// Assessment is the local review hint for one event. It is shown in review
// and status output only and is never uploaded.
type Assessment struct {
	Confidence       Confidence
	ConfidenceReason string
	// PossibleYeet is a conservative suggestion for the person who classifies
	// on the website; it is not a classification.
	PossibleYeet bool
	YeetReason   string
}

const sourceEnvironmental = "environmental"

// Assess derives the local cause confidence and possible_yeet hint from the
// persisted evidence. It reads causes ranked by detection (rank 1 is the last
// damage before death) and never changes them.
//
// Confidence (§6.6):
//   - low: held context (no run or unresolved instant), no damage seen before
//     death, the last damage was environmental (fall, lava, drowning, …), or
//     the last hit carried no amount.
//   - high: the last hit was a non-environmental hit with overkill.
//   - medium: the last hit was non-environmental without overkill, so several
//     recent hits or a delayed effect are plausible.
//
// possible_yeet (conservative): the last damage was environmental and no
// non-environmental cause in the ranked evidence shows overkill. A death with
// no visible damage at all is low confidence but not a possible yeet: void and
// knockback evidence is unverified (docs/COMBAT_LOG_CAPABILITIES.md).
func Assess(item storage.ReviewItem) Assessment {
	var a Assessment
	switch {
	case len(item.Causes) == 0:
		a.Confidence, a.ConfidenceReason = ConfidenceLow, "no damage seen before death"
	case item.Causes[0].SourceType == sourceEnvironmental:
		a.Confidence, a.ConfidenceReason = ConfidenceLow, "last damage was environmental ("+envLabel(item.Causes[0])+")"
	case item.Causes[0].Overkill > 0:
		a.Confidence, a.ConfidenceReason = ConfidenceHigh, "lethal hit with overkill immediately before death"
	case item.Causes[0].Amount > 0:
		a.Confidence, a.ConfidenceReason = ConfidenceMedium, "last hit had no overkill; several recent hits or a delayed effect are plausible"
	default:
		a.Confidence, a.ConfidenceReason = ConfidenceLow, "last hit carried no damage amount"
	}
	if isHeldContext(item) && a.Confidence != ConfidenceLow {
		a.Confidence = ConfidenceLow
		a.ConfidenceReason = "incomplete context (" + item.HoldReason + "); " + a.ConfidenceReason
	}

	if len(item.Causes) > 0 && item.Causes[0].SourceType == sourceEnvironmental {
		lethalElsewhere := false
		for _, c := range item.Causes {
			if c.SourceType != sourceEnvironmental && c.Overkill > 0 {
				lethalElsewhere = true
				break
			}
		}
		if !lethalElsewhere {
			a.PossibleYeet = true
			a.YeetReason = "last damage was environmental (" + envLabel(item.Causes[0]) + ") with no lethal creature or spell hit"
		}
	}
	return a
}

func isHeldContext(item storage.ReviewItem) bool {
	return item.HoldReason != "" || item.Run.Unbound
}

func envLabel(c storage.CauseRecord) string {
	if c.EnvironmentalType == "" {
		return "unknown type"
	}
	return c.EnvironmentalType
}

// Reason explains a disposition code to a person.
type Reason struct {
	Code    string
	Summary string
	Next    string
}

// Explain returns the human explanation for a review reason code. Hold
// reasons may be ";"-joined; each part is explained.
func Explain(item storage.ReviewItem) Reason {
	code := item.Code
	if strings.Contains(code, ";") {
		parts := strings.Split(code, ";")
		var summaries, nexts []string
		for _, p := range parts {
			r := explainCode(p, item.Disposition)
			summaries = append(summaries, r.Summary)
			nexts = append(nexts, r.Next)
		}
		return Reason{Code: code, Summary: strings.Join(summaries, "; "), Next: dedupeJoin(nexts)}
	}
	return explainCode(code, item.Disposition)
}

func explainCode(code, disposition string) Reason {
	r := Reason{Code: code}
	switch code {
	case "run_context_incomplete":
		r.Summary = "died outside an active Mythic+ run (no CHALLENGE_MODE_START seen, or after the run ended)"
		r.Next = "ignore it if this was not a Mythic+ death; it has no run context and cannot be uploaded"
	case "missing_log_timezone":
		r.Summary = "the log timestamp has no timezone and WOW_LOG_TIMEZONE was not set"
		r.Next = "set WOW_LOG_TIMEZONE and recapture the log into a fresh database, or ignore it"
	case "dst_ambiguous":
		r.Summary = "the local log time falls in a daylight-saving change and is ambiguous"
		r.Next = "cannot be resolved automatically; ignore it, or record the death on the website by hand"
	case "invalid_instant":
		r.Summary = "the log timestamp could not be parsed"
		r.Next = "ignore it, or record the death on the website by hand"
	case storage.LocalCodeEncounterUnknown:
		r.Summary = "captured before encounter context was stored; uploading would guess an immutable field"
		r.Next = "recapture the log into a fresh database to upload it, or ignore it"
	case "unknown_character":
		r.Summary = "the server has no Yeetcraft character for this GUID"
		r.Next = "assign the character on the website Review page; " + ServerHeldNext
	case "unmapped_challenge_map":
		r.Summary = "the server has no dungeon for this challenge map ID"
		r.Next = "assign the dungeon on the website Review page; " + ServerHeldNext
	case "season_needs_review":
		r.Summary = "the server could not resolve the season from the run start"
		r.Next = "fix the season dates, then Re-check on the website; " + ServerHeldNext
	case "batch_conflict":
		r.Summary = "the server already stored this batch ID with a different body (HTTP 409)"
		r.Next = "requeue to send it in a new batch"
	case "event_id_conflict":
		r.Summary = "the server already has this event ID with different immutable fields (HTTP 409)"
		r.Next = "check the event on the website; requeue sends it again, ignore keeps it local"
	case storage.LocalCodeRetryExhausted:
		r.Summary = "the server kept failing to acknowledge its batch, so the companion stopped retrying it to let later deaths upload"
		r.Next = "check `status` and the server; requeue sends it again in a new batch, ignore keeps it local"
	case storage.LocalCodeNotQueued:
		r.Summary = "pending event without an outbox row (should not happen)"
		r.Next = "report this; the event is kept locally"
	default:
		switch {
		case strings.HasPrefix(code, "local_"):
			r.Summary = "failed local contract validation before upload (" + strings.TrimPrefix(code, "local_") + ")"
			r.Next = "requeue after updating the companion; it stays visible here if it fails again"
		case disposition == storage.DispositionFailed:
			r.Summary = "the server rejected this event or batch (" + orUnknown(code) + ")"
			r.Next = "requeue after the cause is fixed; it stays visible here if it fails again"
		case disposition == storage.DispositionNeedsReview:
			r.Summary = "the server holds this event for review (" + orUnknown(code) + ")"
			r.Next = "fix it on the website Review page; " + ServerHeldNext
		default:
			r.Summary = orUnknown(code)
		}
	}
	return r
}

// ServerHeldNext is the follow-up for events the server quarantined
// (needs_review outcome). The v1 contract has no channel from the website
// back to the companion, so a website Assign / Re-check is invisible here
// until the event is sent again. Verified against Yeetcraft PR #9: a resend
// of an event the website already accepted answers duplicate with the same
// serverEventId and never counts twice or undoes a website correction.
const ServerHeldNext = "the companion is not told when the website resolves it, so then run `review requeue` (or `requeue --state needs_review`): " +
	"an event the website already accepted comes back as duplicate and clears without counting twice"

// ServerHeldIgnoreNote explains what a local ignore cannot do for an event the
// server holds in its review queue.
const ServerHeldIgnoreNote = "ignore only stops this companion from sending it; the server still holds a copy that the website can accept, " +
	"and the website decides whether it counts"

// ServerHeld reports whether the server holds a quarantined copy of the item
// (its last per-event outcome was needs_review).
func ServerHeld(it storage.ReviewItem) bool {
	return it.Upload != nil && it.Upload.Outcome == storage.OutcomeNeedsReview
}

func orUnknown(code string) string {
	if code == "" {
		return "no code recorded"
	}
	return code
}

func dedupeJoin(parts []string) string {
	seen := map[string]bool{}
	var out []string
	for _, p := range parts {
		if p == "" || seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p)
	}
	return strings.Join(out, "; ")
}

// Summary is the review section of status.
type Summary struct {
	// NeedsReview counts items waiting for a person, by disposition.
	NeedsReview   map[string]int
	Ignored       int
	LowConfidence int
	PossibleYeet  int
}

// TotalNeedsReview is the number of items waiting for a person.
func (s Summary) TotalNeedsReview() int {
	n := 0
	for _, v := range s.NeedsReview {
		n += v
	}
	return n
}

// HintDispositions are the outbox dispositions whose events reach (or will
// reach) the website, so a classification hint can matter there. Held and
// ignored events are excluded: held events are always low confidence
// (incomplete context) and would bury the hints that matter.
var HintDispositions = []string{storage.DispositionPending, storage.DispositionUploading,
	storage.DispositionUploaded, storage.DispositionFailed, storage.DispositionNeedsReview}

// Hintable reports whether hints are counted and listed for the item.
func Hintable(it storage.ReviewItem) bool {
	if it.Upload == nil {
		return false
	}
	for _, d := range HintDispositions {
		if it.Disposition == d {
			return true
		}
	}
	return false
}

// CountDispositions counts items per disposition.
func CountDispositions(items []storage.ReviewItem) map[string]int {
	out := map[string]int{}
	for _, it := range items {
		out[it.Disposition]++
	}
	return out
}

// Summarize builds the status review section from per-disposition counts
// (storage.ReviewCounts) and the items to derive hints from. Only Hintable
// items contribute hints, including uploaded ones: the website may still
// reclassify them.
func Summarize(counts map[string]int, items []storage.ReviewItem) Summary {
	s := Summary{NeedsReview: map[string]int{}, Ignored: counts[storage.DispositionIgnored]}
	for _, d := range storage.AttentionDispositions {
		if n := counts[d]; n > 0 {
			s.NeedsReview[d] = n
		}
	}
	for _, it := range items {
		if !Hintable(it) {
			continue
		}
		a := Assess(it)
		if a.Confidence == ConfidenceLow {
			s.LowConfidence++
		}
		if a.PossibleYeet {
			s.PossibleYeet++
		}
	}
	return s
}

// FormatBreakdown renders "held 1, needs_review 2" in a stable order.
func (s Summary) FormatBreakdown() string {
	var parts []string
	for _, d := range storage.AttentionDispositions {
		if n := s.NeedsReview[d]; n > 0 {
			parts = append(parts, fmt.Sprintf("%s %d", d, n))
		}
	}
	return strings.Join(parts, ", ")
}
