package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/Nikolaj-Hvitfeldt/yeetcraft-companion/internal/review"
	"github.com/Nikolaj-Hvitfeldt/yeetcraft-companion/internal/storage"
)

const reviewUsage = `usage:
  review [list] [--state <state>] [--all] [--hints]   items needing review (default)
  review show <id>                                    one item: reason, ranked causes, confidence, history
  review requeue <id>... [--reason <text>]            failed|needs_review → pending
  review ignore  <id>... --reason <text>              needs_review|held → ignored (kept locally, never deleted)
  review ignore  --code <reason-code> --reason <text> ignore every item needing review with that reason code
  review restore <id>... [--reason <text>]            ignored → pending (held events: ignored → held)
<id> is the local number from review list, a clientEventId, or a unique prefix of one (8+ chars).
All commands accept --db-path <path>.`

// runReview dispatches review subcommands.
func runReview(ctx context.Context, args []string, cio commandIO) int {
	sub := "list"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		sub, args = args[0], args[1:]
	}
	switch sub {
	case "list":
		return runReviewList(ctx, args, cio)
	case "show":
		return runReviewShow(ctx, args, cio)
	case storage.ReviewActionRequeue, storage.ReviewActionIgnore, storage.ReviewActionRestore:
		return runReviewAction(ctx, sub, args, cio)
	case "help":
		fmt.Fprintln(cio.Stdout, reviewUsage)
		return exitOK
	default:
		fmt.Fprintf(cio.Stderr, "review: unknown command %q\n%s\n", sub, reviewUsage)
		return exitFailure
	}
}

// parseInterleaved parses flags that may follow positional arguments
// ("review ignore 12 --reason x") and returns the positional arguments.
func parseInterleaved(flags *flag.FlagSet, args []string) ([]string, error) {
	var positional []string
	for {
		if err := flags.Parse(args); err != nil {
			return nil, err
		}
		rest := flags.Args()
		if len(rest) == 0 {
			return positional, nil
		}
		positional = append(positional, rest[0])
		args = rest[1:]
	}
}

func runReviewList(ctx context.Context, args []string, cio commandIO) int {
	flags, dbFlag := newFlags("review list", cio.Stderr)
	state := flags.String("state", "", "only this state: held, needs_review, failed, ignored, pending, uploaded, …")
	all := flags.Bool("all", false, "every captured event, including uploaded and ignored")
	hints := flags.Bool("hints", false, "outbox events (not held or ignored) with a low-confidence cause or a possible_yeet hint")
	pos, err := parseInterleaved(flags, args)
	if err != nil || len(pos) != 0 {
		fmt.Fprintln(cio.Stderr, reviewUsage)
		return exitFailure
	}
	if *state != "" && !storage.ValidDisposition(*state) {
		// A typo must not look like an empty queue.
		fmt.Fprintf(cio.Stderr, "review list: unknown state %q (one of: %s)\n", *state, strings.Join(storage.AllDispositions, ", "))
		return exitFailure
	}
	db, code := openExistingDB(resolveDBPath(*dbFlag, cio.Lookup), cio.Stderr)
	if db == nil {
		return code
	}
	defer db.Close()

	filter := storage.ReviewFilter{}
	switch {
	case *state != "":
		filter.Dispositions = []string{*state}
	case *hints:
		filter.Dispositions = review.HintDispositions
	case *all:
	default:
		filter.Dispositions = storage.AttentionDispositions
	}
	items, err := db.ListReviewItems(ctx, filter)
	if err != nil {
		fmt.Fprintf(cio.Stderr, "review: %v\n", err)
		return exitFailure
	}
	if *hints {
		var kept []storage.ReviewItem
		for _, it := range items {
			if !review.Hintable(it) {
				continue
			}
			if a := review.Assess(it); a.Confidence == review.ConfidenceLow || a.PossibleYeet {
				kept = append(kept, it)
			}
		}
		items = kept
	}

	switch {
	case *hints:
		fmt.Fprintf(cio.Stdout, "Review hints: %d events (local only; the Yeetcraft website classifies death / yeet / ignored)\n", len(items))
	case *state != "" || *all:
		fmt.Fprintf(cio.Stdout, "Events: %d\n", len(items))
	default:
		s := review.Summarize(review.CountDispositions(items), nil)
		if len(items) == 0 {
			fmt.Fprintln(cio.Stdout, "Review queue: nothing needs review")
			return exitOK
		}
		fmt.Fprintf(cio.Stdout, "Review queue: %d need review (%s)\n", len(items), s.FormatBreakdown())
	}
	if len(items) == 0 {
		return exitOK
	}
	writeReviewTable(cio.Stdout, items)
	fmt.Fprintf(cio.Stdout, "Details: %s review show <id>\n", appName)
	return exitOK
}

func writeReviewTable(w io.Writer, items []storage.ReviewItem) {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tSTATE\tREASON\tTIME (UTC)\tDUNGEON\tRUN\tPLAYER\tCONF\tHINT")
	for _, it := range items {
		a := review.Assess(it)
		hint := "-"
		if a.PossibleYeet {
			hint = "possible_yeet"
		}
		fmt.Fprintf(tw, "%d\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			it.EventID, it.Disposition, dash(it.Code), eventTime(it), dungeonLabel(it.Run), runLabel(it.Run),
			it.CharacterGUID, a.Confidence, hint)
	}
	tw.Flush()
}

func runReviewShow(ctx context.Context, args []string, cio commandIO) int {
	flags, dbFlag := newFlags("review show", cio.Stderr)
	pos, err := parseInterleaved(flags, args)
	if err != nil || len(pos) != 1 {
		fmt.Fprintln(cio.Stderr, "usage: review show <id> [--db-path <path>]")
		return exitFailure
	}
	db, code := openExistingDB(resolveDBPath(*dbFlag, cio.Lookup), cio.Stderr)
	if db == nil {
		return code
	}
	defer db.Close()
	id, err := db.ResolveEventRef(ctx, pos[0])
	if err != nil {
		fmt.Fprintf(cio.Stderr, "review show: %v\n", err)
		return exitFailure
	}
	items, err := db.ListReviewItems(ctx, storage.ReviewFilter{EventIDs: []int64{id}})
	if err != nil || len(items) != 1 {
		fmt.Fprintf(cio.Stderr, "review show: %v\n", err)
		return exitFailure
	}
	history, err := db.ListReviewActions(ctx, id)
	if err != nil {
		fmt.Fprintf(cio.Stderr, "review show: %v\n", err)
		return exitFailure
	}
	writeReviewItem(cio.Stdout, items[0], history)
	return exitOK
}

func writeReviewItem(w io.Writer, it storage.ReviewItem, history []storage.ReviewActionRecord) {
	a := review.Assess(it)
	fmt.Fprintf(w, "Item %d  %s\n", it.EventID, it.ClientEventID)
	state := it.Disposition
	if it.Code != "" {
		state += " (" + it.Code + ")"
	}
	fmt.Fprintf(w, "  state:          %s\n", state)
	if it.NeedsAttention() || it.Disposition == storage.DispositionIgnored {
		r := review.Explain(it)
		if r.Summary != "" {
			fmt.Fprintf(w, "  why:            %s\n", r.Summary)
		}
		if it.Disposition == storage.DispositionIgnored {
			fmt.Fprintf(w, "  next step:      `%s review restore %d` puts it back\n", appName, it.EventID)
			if review.ServerHeld(it) {
				fmt.Fprintf(w, "  note:           %s\n", review.ServerHeldIgnoreNote)
			}
		} else if r.Next != "" {
			fmt.Fprintf(w, "  next step:      %s\n", r.Next)
		}
	}
	fmt.Fprintf(w, "  player:         %s\n", it.CharacterGUID)
	fmt.Fprintf(w, "  died at:        %s\n", eventTime(it))
	if it.Run.Unbound {
		fmt.Fprintln(w, "  run:            none (no Mythic+ run was active)")
	} else {
		fmt.Fprintf(w, "  run:            %s, map %d, +%d, started %s, %s\n",
			dungeonLabel(it.Run), it.Run.MapID, it.Run.KeystoneLevel, dash(it.Run.StartInstant), it.Run.Status)
		fmt.Fprintf(w, "  clientRunId:    %s\n", it.Run.ClientRunID)
	}
	switch {
	case !it.EncounterKnown:
		fmt.Fprintln(w, "  encounter:      not captured")
	case it.HasEncounter:
		fmt.Fprintf(w, "  encounter:      %d (boss)\n", it.EncounterID)
	default:
		fmt.Fprintln(w, "  encounter:      none (trash)")
	}
	if u := it.Upload; u != nil {
		line := fmt.Sprintf("%d attempts", u.Attempts)
		if u.LastHTTPStatus != 0 {
			line += fmt.Sprintf(", last HTTP %d", u.LastHTTPStatus)
		}
		if u.Outcome != "" {
			line += ", server outcome " + u.Outcome
			if u.OutcomeCode != "" && u.OutcomeCode != u.Outcome {
				line += " (" + u.OutcomeCode + ")"
			}
		}
		if u.ServerEventID != "" {
			line += ", serverEventId " + u.ServerEventID
		}
		fmt.Fprintf(w, "  upload:         %s\n", line)
	} else {
		fmt.Fprintln(w, "  upload:         never (held locally, no canonical event ID)")
	}
	fmt.Fprintf(w, "  confidence:     %s: %s\n", a.Confidence, a.ConfidenceReason)
	if a.PossibleYeet {
		fmt.Fprintf(w, "  hint:           possible_yeet: %s\n", a.YeetReason)
	} else {
		fmt.Fprintln(w, "  hint:           none")
	}
	fmt.Fprintln(w, "                  (local hints, never uploaded: events upload as plain deaths and the Yeetcraft website classifies)")
	if len(it.Causes) == 0 {
		fmt.Fprintln(w, "  causes:         none seen before death")
	} else {
		fmt.Fprintln(w, "  causes (rank 1 = last damage before death):")
		for _, c := range it.Causes {
			fmt.Fprintf(w, "    %d. %s\n", c.Rank, formatCause(c))
		}
	}
	if len(history) == 0 {
		fmt.Fprintln(w, "  history:        no operator actions")
		return
	}
	fmt.Fprintln(w, "  history:")
	for _, h := range history {
		line := fmt.Sprintf("    %s  %s  %s → %s", h.CreatedAt.UTC().Format(time.RFC3339), h.Action, h.FromState, h.ToState)
		if h.Reason != "" {
			line += fmt.Sprintf("  %q", h.Reason)
		}
		fmt.Fprintln(w, line)
	}
}

func formatCause(c storage.CauseRecord) string {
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

func runReviewAction(ctx context.Context, action string, args []string, cio commandIO) int {
	flags, dbFlag := newFlags("review "+action, cio.Stderr)
	reason := flags.String("reason", "", "why (required for ignore; stored in the audit log)")
	var codeFilter *string
	if action == storage.ReviewActionIgnore {
		codeFilter = flags.String("code", "", "ignore every item needing review with this reason code")
	}
	refs, err := parseInterleaved(flags, args)
	bulk := codeFilter != nil && *codeFilter != ""
	if err != nil || (len(refs) == 0 && !bulk) || (len(refs) > 0 && bulk) {
		fmt.Fprintln(cio.Stderr, reviewUsage)
		return exitFailure
	}
	if action == storage.ReviewActionIgnore && strings.TrimSpace(*reason) == "" {
		fmt.Fprintln(cio.Stderr, "review ignore: --reason is required (it is kept in the audit log)")
		return exitFailure
	}
	db, code := openExistingDB(resolveDBPath(*dbFlag, cio.Lookup), cio.Stderr)
	if db == nil {
		return code
	}
	defer db.Close()

	var inputs []storage.ReviewActionInput
	if bulk {
		// Only dispositions ignore is allowed from, so one failed item with
		// the same code cannot abort the whole bulk action. Composite hold
		// reasons match on any part.
		items, err := db.ListReviewItems(ctx, storage.ReviewFilter{Dispositions: storage.IgnorableDispositions})
		if err != nil {
			fmt.Fprintf(cio.Stderr, "review %s: %v\n", action, err)
			return exitFailure
		}
		for _, it := range items {
			if it.HasCode(*codeFilter) {
				inputs = append(inputs, storage.ReviewActionInput{EventID: it.EventID, Action: action, Reason: *reason})
			}
		}
		if len(inputs) == 0 {
			fmt.Fprintf(cio.Stdout, "review %s: no held or needs_review item has code %s\n", action, *codeFilter)
			return exitOK
		}
	} else {
		seen := map[int64]bool{}
		for _, ref := range refs {
			id, err := db.ResolveEventRef(ctx, ref)
			if err != nil {
				fmt.Fprintf(cio.Stderr, "review %s: %v\n", action, err)
				return exitFailure
			}
			if seen[id] {
				continue // the same item named twice (number and clientEventId) acts once
			}
			seen[id] = true
			inputs = append(inputs, storage.ReviewActionInput{EventID: id, Action: action, Reason: *reason})
		}
	}
	applied, err := db.ApplyReviewActions(ctx, time.Now().UTC(), inputs)
	if err != nil {
		fmt.Fprintf(cio.Stderr, "review %s: %v (nothing changed)\n", action, err)
		return exitFailure
	}
	ids := make([]int64, 0, len(applied))
	for _, tr := range applied {
		fmt.Fprintf(cio.Stdout, "review %s: #%d %s → %s\n", action, tr.EventID, tr.From, tr.To)
		ids = append(ids, tr.EventID)
	}
	if action == storage.ReviewActionIgnore {
		// A local ignore cannot withdraw the server's quarantined copy.
		if items, err := db.ListReviewItems(ctx, storage.ReviewFilter{EventIDs: ids}); err == nil {
			for _, it := range items {
				if review.ServerHeld(it) {
					fmt.Fprintf(cio.Stdout, "Note: %s.\n", review.ServerHeldIgnoreNote)
					break
				}
			}
		}
	}
	if action != storage.ReviewActionIgnore {
		fmt.Fprintln(cio.Stdout, "Pending items upload on the next capture poll or `"+appName+" retry`.")
	}
	return exitOK
}

// writeReviewStatus prints the review section of status: items needing a
// person, counted apart from capture health and sync health.
func writeReviewStatus(ctx context.Context, w io.Writer, db *storage.DB) error {
	counts, err := db.ReviewCounts(ctx)
	if err != nil {
		return err
	}
	// Hints need the cause evidence, but only for outbox events.
	hintItems, err := db.ListReviewItems(ctx, storage.ReviewFilter{Dispositions: review.HintDispositions})
	if err != nil {
		return err
	}
	s := review.Summarize(counts, hintItems)
	fmt.Fprintln(w, "Review")
	if n := s.TotalNeedsReview(); n > 0 {
		fmt.Fprintf(w, "  needs review:         %d (%s); run `%s review`\n", n, s.FormatBreakdown(), appName)
	} else {
		fmt.Fprintln(w, "  needs review:         0")
	}
	fmt.Fprintf(w, "  ignored locally:      %d\n", s.Ignored)
	fmt.Fprintf(w, "  hints (local only):   low confidence %d, possible yeet %d; the Yeetcraft website classifies\n",
		s.LowConfidence, s.PossibleYeet)
	return nil
}

func eventTime(it storage.ReviewItem) string {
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

func dungeonLabel(run storage.ReviewRun) string {
	switch {
	case run.Unbound:
		return "(no run)"
	case run.DungeonName != "":
		return fmt.Sprintf("%s +%d", run.DungeonName, run.KeystoneLevel)
	default:
		return fmt.Sprintf("map %d +%d", run.MapID, run.KeystoneLevel)
	}
}

func runLabel(run storage.ReviewRun) string {
	if run.Unbound {
		return "-"
	}
	id := run.ClientRunID
	if len(id) > 19 {
		id = id[:19] + "…"
	}
	return id + " " + run.Status
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}
