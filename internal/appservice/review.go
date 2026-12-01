package appservice

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Nikolaj-Hvitfeldt/yeetcraft-companion/internal/review"
	"github.com/Nikolaj-Hvitfeldt/yeetcraft-companion/internal/storage"
)

// Review list scopes.
const (
	ScopeAttention = "attention" // items waiting for a person (default)
	ScopeHints     = "hints"     // outbox items with a low-confidence or possible_yeet hint
	ScopeIgnored   = "ignored"
	ScopeAll       = "all"
)

// ReviewItemView is one captured death as the Review screen shows it. Hints
// are local only: the Yeetcraft website classifies death / yeet / ignored.
type ReviewItemView struct {
	ID               int64    `json:"id"`
	ClientEventID    string   `json:"clientEventId"`
	State            string   `json:"state"`
	Code             string   `json:"code"`
	Why              string   `json:"why"`
	Next             string   `json:"next"`
	Player           string   `json:"player"`
	DiedAt           string   `json:"diedAt"`
	Dungeon          string   `json:"dungeon"`
	RunStatus        string   `json:"runStatus"`
	Encounter        string   `json:"encounter"`
	Confidence       string   `json:"confidence"`
	ConfidenceReason string   `json:"confidenceReason"`
	PossibleYeet     bool     `json:"possibleYeet"`
	YeetReason       string   `json:"yeetReason"`
	Upload           string   `json:"upload"`
	Causes           []string `json:"causes"`
	History          []string `json:"history"`
	ServerHeldNote   string   `json:"serverHeldNote"`
	CanRequeue       bool     `json:"canRequeue"`
	CanIgnore        bool     `json:"canIgnore"`
	CanRestore       bool     `json:"canRestore"`
}

// ReviewList returns review items for scope.
func (s *Service) ReviewList(ctx context.Context, scope string) ([]ReviewItemView, error) {
	filter := storage.ReviewFilter{}
	switch scope {
	case "", ScopeAttention:
		filter.Dispositions = storage.AttentionDispositions
	case ScopeHints:
		filter.Dispositions = review.HintDispositions
	case ScopeIgnored:
		filter.Dispositions = []string{storage.DispositionIgnored}
	case ScopeAll:
	default:
		return nil, fmt.Errorf("unknown review scope %q", scope)
	}
	items, err := s.db.ListReviewItems(ctx, filter)
	if err != nil {
		return nil, err
	}
	out := make([]ReviewItemView, 0, len(items))
	// Newest first: the most recent session is what a person looks at.
	for i := len(items) - 1; i >= 0; i-- {
		it := items[i]
		if scope == ScopeHints {
			if !review.Hintable(it) {
				continue
			}
			if a := review.Assess(it); a.Confidence != review.ConfidenceLow && !a.PossibleYeet {
				continue
			}
		}
		out = append(out, reviewView(it, nil))
	}
	return out, nil
}

// ReviewDetail returns one item with its audit history.
func (s *Service) ReviewDetail(ctx context.Context, id int64) (ReviewItemView, error) {
	items, err := s.db.ListReviewItems(ctx, storage.ReviewFilter{EventIDs: []int64{id}})
	if err != nil {
		return ReviewItemView{}, err
	}
	if len(items) != 1 {
		return ReviewItemView{}, storage.ErrEventNotFound
	}
	history, err := s.db.ListReviewActions(ctx, id)
	if err != nil {
		return ReviewItemView{}, err
	}
	return reviewView(items[0], history), nil
}

func reviewView(it storage.ReviewItem, history []storage.ReviewActionRecord) ReviewItemView {
	a := review.Assess(it)
	v := ReviewItemView{
		ID:               it.EventID,
		ClientEventID:    it.ClientEventID,
		State:            it.Disposition,
		Code:             it.Code,
		Player:           it.CharacterGUID,
		DiedAt:           review.EventTime(it),
		Dungeon:          review.DungeonLabel(it.Run),
		RunStatus:        it.Run.Status,
		Confidence:       string(a.Confidence),
		ConfidenceReason: a.ConfidenceReason,
		PossibleYeet:     a.PossibleYeet,
		YeetReason:       a.YeetReason,
		CanRequeue:       it.Disposition == storage.DispositionFailed || it.Disposition == storage.DispositionNeedsReview,
		CanIgnore:        it.Disposition == storage.DispositionHeld || it.Disposition == storage.DispositionNeedsReview,
		CanRestore:       it.Disposition == storage.DispositionIgnored,
	}
	if it.Run.Unbound {
		v.RunStatus = "no run"
	}
	if it.NeedsAttention() || it.Disposition == storage.DispositionIgnored {
		r := review.Explain(it)
		v.Why, v.Next = r.Summary, r.Next
		if it.Disposition == storage.DispositionIgnored {
			v.Next = "Restore puts it back."
		}
	}
	if review.ServerHeld(it) && (v.CanIgnore || it.Disposition == storage.DispositionIgnored) {
		v.ServerHeldNote = review.ServerHeldIgnoreNote
	}
	switch {
	case !it.EncounterKnown:
		v.Encounter = "not captured"
	case it.HasEncounter:
		v.Encounter = fmt.Sprintf("boss encounter %d", it.EncounterID)
	default:
		v.Encounter = "trash"
	}
	if u := it.Upload; u != nil {
		line := fmt.Sprintf("%s, %d attempts", u.State, u.Attempts)
		if u.LastHTTPStatus != 0 {
			line += fmt.Sprintf(", last HTTP %d", u.LastHTTPStatus)
		}
		if u.Outcome != "" {
			line += ", server outcome " + u.Outcome
		}
		v.Upload = line
	} else {
		v.Upload = "never (held locally, no canonical event ID)"
	}
	for _, c := range it.Causes {
		v.Causes = append(v.Causes, fmt.Sprintf("%d. %s", c.Rank, review.FormatCause(c)))
	}
	for _, h := range history {
		line := fmt.Sprintf("%s  %s  %s → %s", h.CreatedAt.UTC().Format("2006-01-02 15:04"), h.Action, h.FromState, h.ToState)
		if h.Reason != "" {
			line += fmt.Sprintf("  “%s”", h.Reason)
		}
		v.History = append(v.History, line)
	}
	return v
}

// ReviewActionResult reports what an action changed.
type ReviewActionResult struct {
	Changed []string `json:"changed"`
	Note    string   `json:"note"`
}

// ErrReviewInput is a user-input problem with a review action.
var ErrReviewInput = errors.New("invalid review action")

// ReviewAction applies requeue, ignore (reason required), or restore to ids
// in one audited transaction; nothing changes if any transition is not
// allowed. Requeued items are sent right away when upload runs.
func (s *Service) ReviewAction(ctx context.Context, action string, ids []int64, reason string) (ReviewActionResult, error) {
	switch action {
	case storage.ReviewActionRequeue, storage.ReviewActionIgnore, storage.ReviewActionRestore:
	default:
		return ReviewActionResult{}, fmt.Errorf("%w: unknown action %q", ErrReviewInput, action)
	}
	reason = strings.TrimSpace(reason)
	if action == storage.ReviewActionIgnore && reason == "" {
		return ReviewActionResult{}, fmt.Errorf("%w: a reason is required to ignore (it is kept in the audit log)", ErrReviewInput)
	}
	if len(ids) == 0 {
		return ReviewActionResult{}, fmt.Errorf("%w: no items selected", ErrReviewInput)
	}
	seen := map[int64]bool{}
	var inputs []storage.ReviewActionInput
	for _, id := range ids {
		if !seen[id] {
			seen[id] = true
			inputs = append(inputs, storage.ReviewActionInput{EventID: id, Action: action, Reason: reason})
		}
	}
	applied, err := s.db.ApplyReviewActions(ctx, time.Now().UTC(), inputs)
	if err != nil {
		return ReviewActionResult{}, err
	}
	var res ReviewActionResult
	toPending := false
	for _, tr := range applied {
		res.Changed = append(res.Changed, fmt.Sprintf("#%d %s → %s", tr.EventID, tr.From, tr.To))
		toPending = toPending || tr.To == storage.DispositionPending
	}
	s.log.Info("review action", "action", action, "items", len(applied))
	if action == storage.ReviewActionIgnore {
		if items, err := s.db.ListReviewItems(ctx, storage.ReviewFilter{EventIDs: ids}); err == nil {
			for _, it := range items {
				if review.ServerHeld(it) {
					res.Note = review.ServerHeldIgnoreNote
					break
				}
			}
		}
	}
	if toPending {
		select {
		case s.wake <- struct{}{}:
		default:
		}
	}
	return res, nil
}
