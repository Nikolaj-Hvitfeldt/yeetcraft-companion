package storage

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func columnExists(t *testing.T, db *DB, table, column string) bool {
	t.Helper()
	rows, err := db.SQL().Query(`SELECT name FROM pragma_table_info(?)`, table)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		rows.Scan(&name)
		if name == column {
			return true
		}
	}
	return false
}

func TestMigrationV3AddsReviewSchema(t *testing.T) {
	db := openTestDB(t)
	defer db.Close()
	for _, c := range [][2]string{
		{"files", "line_number"}, {"runs", "untracked_deaths"},
		{"review_actions", "from_state"}, {"review_actions", "reason"},
	} {
		if !columnExists(t, db, c[0], c[1]) {
			t.Fatalf("missing %s.%s", c[0], c[1])
		}
	}
	// The audit log only accepts the three operator actions.
	_, err := db.SQL().Exec(`INSERT INTO review_actions(event_id, client_event_id, action, from_state, to_state, created_at)
		VALUES (1, 'x', 'delete', 'a', 'b', 'now')`)
	if err == nil {
		t.Fatal("review_actions accepted an unknown action")
	}
}

// reviewFixture commits one outbox event and one held event.
func reviewFixture(t *testing.T) (*DB, int64, int64) {
	t.Helper()
	db := openTestDB(t)
	ctx := context.Background()
	id := mustClientEventID(t, "2026-02-10T18:45:12.123456789Z", 0)
	held := testEventInput("local:held:fixture", "", 0)
	held.ReviewStatus = ReviewStatusHeld
	held.HoldReason = "run_context_incomplete"
	if err := db.Commit(ctx, CommitInput{Run: testRunInput(), Events: []EventInput{testEventInput(id, "2026-02-10T18:45:12.123456789Z", 0), held}, File: testFileState(1)}); err != nil {
		t.Fatal(err)
	}
	upload, err := db.ResolveEventRef(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	heldID, err := db.ResolveEventRef(ctx, held.ClientEventID)
	if err != nil {
		t.Fatal(err)
	}
	return db, upload, heldID
}

func dispositionOfEvent(t *testing.T, db *DB, id int64) string {
	t.Helper()
	items, err := db.ListReviewItems(context.Background(), ReviewFilter{EventIDs: []int64{id}})
	if err != nil || len(items) != 1 {
		t.Fatalf("items = %v, %v", items, err)
	}
	return items[0].Disposition
}

func auditCount(t *testing.T, db *DB) int {
	t.Helper()
	var n int
	db.SQL().QueryRow(`SELECT COUNT(*) FROM review_actions`).Scan(&n)
	return n
}

// The allowed operator transitions are exactly the §7.1 upload state machine
// (plus held ⇄ ignored for held events); everything else is refused without
// a state change or an audit row.
func TestReviewTransitionMatrix(t *testing.T) {
	type key struct{ from, action string }
	allowed := map[key]string{
		{UploadStateFailed, ReviewActionRequeue}:      UploadStatePending,
		{UploadStateNeedsReview, ReviewActionRequeue}: UploadStatePending,
		{UploadStateNeedsReview, ReviewActionIgnore}:  UploadStateIgnored,
		{UploadStateIgnored, ReviewActionRestore}:     UploadStatePending,
		{DispositionHeld, ReviewActionIgnore}:         DispositionIgnored,
		{"held-ignored", ReviewActionRestore}:         DispositionHeld,
	}
	froms := []string{UploadStatePending, UploadStateUploading, UploadStateUploaded, UploadStateFailed,
		UploadStateNeedsReview, UploadStateIgnored, DispositionHeld, "held-ignored"}
	actions := []string{ReviewActionRequeue, ReviewActionIgnore, ReviewActionRestore}
	for _, from := range froms {
		for _, action := range actions {
			t.Run(from+"/"+action, func(t *testing.T) {
				db, uploadID, heldID := reviewFixture(t)
				defer db.Close()
				target := uploadID
				switch from {
				case DispositionHeld:
					target = heldID
				case "held-ignored":
					target = heldID
					db.SQL().Exec(`UPDATE events SET review_status = 'ignored' WHERE id = ?`, heldID)
				default:
					db.SQL().Exec(`UPDATE uploads SET state = ?, batch_id = NULL WHERE event_id = ?`, from, uploadID)
				}
				before := dispositionOfEvent(t, db, target)
				_, err := db.ApplyReviewActions(context.Background(), time.Now(), []ReviewActionInput{{EventID: target, Action: action, Reason: "because"}})
				want, ok := allowed[key{from, action}]
				if !ok {
					if !errors.Is(err, ErrUploadTransition) {
						t.Fatalf("err = %v, want ErrUploadTransition", err)
					}
					if got := dispositionOfEvent(t, db, target); got != before || auditCount(t, db) != 0 {
						t.Fatalf("refused transition changed state %s → %s or audited", before, got)
					}
					return
				}
				if err != nil {
					t.Fatalf("allowed transition failed: %v", err)
				}
				if got := dispositionOfEvent(t, db, target); got != want {
					t.Fatalf("disposition = %s, want %s", got, want)
				}
				history, _ := db.ListReviewActions(context.Background(), target)
				if len(history) != 1 || history[0].Action != action || history[0].FromState != before || history[0].ToState != want || history[0].Reason != "because" {
					t.Fatalf("audit = %+v", history)
				}
			})
		}
	}
}

func TestRequeueLeavesOldBatchAndKeepsEvent(t *testing.T) {
	db, uploadID, _ := reviewFixture(t)
	defer db.Close()
	ctx := context.Background()
	db.SQL().Exec(`INSERT INTO upload_batches(batch_id, body, event_count, state, next_attempt_at, created_at)
		VALUES ('b1', '{}', 1, 'acknowledged', '2026-01-01T00:00:00.000000000Z', 'x')`)
	db.SQL().Exec(`UPDATE uploads SET state = 'needs_review', batch_id = 'b1', batch_position = 0, attempts = 3 WHERE event_id = ?`, uploadID)
	if _, err := db.ApplyReviewActions(ctx, time.Now(), []ReviewActionInput{{EventID: uploadID, Action: ReviewActionRequeue}}); err != nil {
		t.Fatal(err)
	}
	var batch *string
	var attempts int
	db.SQL().QueryRow(`SELECT batch_id, attempts FROM uploads WHERE event_id = ?`, uploadID).Scan(&batch, &attempts)
	if batch != nil || attempts != 3 {
		t.Fatalf("batch = %v, attempts = %d; requeue must leave the batch and keep attempt history", batch, attempts)
	}
}

func TestIgnoreRequiresReasonAndBatchIsAtomic(t *testing.T) {
	db, uploadID, heldID := reviewFixture(t)
	defer db.Close()
	ctx := context.Background()
	db.SQL().Exec(`UPDATE uploads SET state = 'needs_review' WHERE event_id = ?`, uploadID)

	if _, err := db.ApplyReviewActions(ctx, time.Now(), []ReviewActionInput{{EventID: heldID, Action: ReviewActionIgnore, Reason: "  "}}); !errors.Is(err, ErrReviewReasonRequired) {
		t.Fatalf("err = %v", err)
	}
	// The second action is refused (pending cannot be restored), so the first
	// must roll back too.
	_, err := db.ApplyReviewActions(ctx, time.Now(), []ReviewActionInput{
		{EventID: heldID, Action: ReviewActionIgnore, Reason: "open world"},
		{EventID: uploadID, Action: ReviewActionRestore},
	})
	if !errors.Is(err, ErrUploadTransition) {
		t.Fatalf("err = %v", err)
	}
	if dispositionOfEvent(t, db, heldID) != DispositionHeld || auditCount(t, db) != 0 {
		t.Fatal("partial batch applied")
	}
	if _, err := db.ApplyReviewActions(ctx, time.Now(), []ReviewActionInput{{EventID: 999, Action: ReviewActionRequeue}}); !errors.Is(err, ErrEventNotFound) {
		t.Fatalf("err = %v", err)
	}
	// Ignoring never deletes: the event and its causes stay.
	if _, err := db.ApplyReviewActions(ctx, time.Now(), []ReviewActionInput{{EventID: heldID, Action: ReviewActionIgnore, Reason: strings.Repeat("r", 500)}}); err != nil {
		t.Fatal(err)
	}
	items, _ := db.ListReviewItems(ctx, ReviewFilter{EventIDs: []int64{heldID}})
	if len(items) != 1 || len(items[0].Causes) != 1 || items[0].LastAction == nil || len(items[0].LastAction.Reason) != maxReviewReason {
		t.Fatalf("ignored item = %+v", items)
	}
	// A multi-byte reason is cut on a rune boundary.
	if _, err := db.ApplyReviewActions(ctx, time.Now(), []ReviewActionInput{{EventID: heldID, Action: ReviewActionRestore, Reason: "x" + strings.Repeat("æ", 150)}}); err != nil {
		t.Fatal(err)
	}
	history, _ := db.ListReviewActions(ctx, heldID)
	last := history[len(history)-1].Reason
	if !utf8.ValidString(last) || len(last) > maxReviewReason || len(last) < maxReviewReason-1 {
		t.Fatalf("restore reason = %d bytes, valid %v", len(last), utf8.ValidString(last))
	}
}

func TestReviewItemHasCode(t *testing.T) {
	it := ReviewItem{Code: "run_context_incomplete;missing_log_timezone"}
	for code, want := range map[string]bool{
		"run_context_incomplete": true, "missing_log_timezone": true, "run_context": false, "": false,
	} {
		if it.HasCode(code) != want {
			t.Errorf("HasCode(%q) = %v", code, !want)
		}
	}
	if !ValidDisposition(DispositionNeedsReview) || ValidDisposition("needs-review") {
		t.Fatal("ValidDisposition")
	}
}

func TestRequeueUploadsAuditsEveryRow(t *testing.T) {
	db, uploadID, _ := reviewFixture(t)
	defer db.Close()
	db.SQL().Exec(`UPDATE uploads SET state = 'failed' WHERE event_id = ?`, uploadID)
	n, err := db.RequeueUploads(context.Background(), time.Now(), UploadStateFailed)
	if err != nil || n != 1 {
		t.Fatalf("requeue = %d, %v", n, err)
	}
	history, _ := db.ListReviewActions(context.Background(), uploadID)
	if len(history) != 1 || history[0].Reason != "requeue --state failed" || history[0].ToState != UploadStatePending {
		t.Fatalf("audit = %+v", history)
	}
}

// Two held deaths of the same character in the same run with the same (empty)
// instant used to violate UNIQUE(run, character, instant, ordinal).
func TestHeldEventsGetDistinctNegativeOrdinals(t *testing.T) {
	db := openTestDB(t)
	defer db.Close()
	ctx := context.Background()
	var inputs []EventInput
	for _, id := range []string{"local:held:a", "local:held:b"} {
		in := testEventInput(id, "", 0)
		in.ReviewStatus = ReviewStatusHeld
		inputs = append(inputs, in)
	}
	for i := 0; i < 2; i++ { // the replay must not duplicate
		if err := db.Commit(ctx, CommitInput{Run: testRunInput(), Events: inputs, File: testFileState(1)}); err != nil {
			t.Fatal(err)
		}
	}
	items, _ := db.ListReviewItems(ctx, ReviewFilter{})
	if len(items) != 2 || items[0].Ordinal != -1 || items[1].Ordinal != -2 {
		t.Fatalf("held items = %+v", items)
	}
}

func TestCaptureStatusCountsUntrackedAndSkipsUnboundRun(t *testing.T) {
	db := openTestDB(t)
	defer db.Close()
	ctx := context.Background()
	held := testEventInput("local:held:u", "", 0)
	held.ReviewStatus = ReviewStatusHeld
	held.ClientRunID = UnboundRunID
	run := testRunInput()
	err := db.Commit(ctx, CommitInput{
		Runs:            []RunInput{run, UnboundRunInput()},
		Events:          []EventInput{held},
		File:            testFileState(1),
		UntrackedDeaths: map[string]int{run.ClientRunID: 2},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Commit(ctx, CommitInput{Runs: []RunInput{run}, File: testFileState(2), UntrackedDeaths: map[string]int{run.ClientRunID: 1}}); err != nil {
		t.Fatal(err)
	}
	if err := db.Commit(ctx, CommitInput{File: testFileState(3), UntrackedDeaths: map[string]int{"sha256:unknown": 1}}); err == nil {
		t.Fatal("untracked count for an unknown run was accepted")
	}
	status, err := db.CaptureStatus(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if status.Runs != 1 || status.UntrackedDeaths != 3 || status.HeldEvents != 1 || status.ActiveRunID != run.ClientRunID {
		t.Fatalf("capture status = %+v", status)
	}
	items, _ := db.ListReviewItems(ctx, ReviewFilter{})
	if len(items) != 1 || !items[0].Run.Unbound {
		t.Fatalf("items = %+v", items)
	}
}

func TestFileLineNumberIsPersisted(t *testing.T) {
	db := openTestDB(t)
	defer db.Close()
	ctx := context.Background()
	fs := testFileState(10)
	fs.LineNumber = 42
	if err := db.Commit(ctx, CommitInput{File: fs}); err != nil {
		t.Fatal(err)
	}
	got, err := db.GetFileState(ctx, fs.Path, fs.FileIdentity)
	if err != nil || got == nil || got.LineNumber != 42 {
		t.Fatalf("file state = %+v, %v", got, err)
	}
}

func TestResolveEventRef(t *testing.T) {
	db, uploadID, heldID := reviewFixture(t)
	defer db.Close()
	ctx := context.Background()
	full := mustClientEventID(t, "2026-02-10T18:45:12.123456789Z", 0)
	for ref, want := range map[string]int64{
		"1": uploadID, "#2": heldID, full: uploadID, full[:len("sha256:")+8]: uploadID,
		"local:held:fixture": heldID,
	} {
		got, err := db.ResolveEventRef(ctx, ref)
		if err != nil || got != want {
			t.Errorf("ResolveEventRef(%q) = %d, %v; want %d", ref, got, err, want)
		}
	}
	// Regression (C3-07): the constant scheme does not count toward the 8
	// characters, so a 1-character ref cannot pick the only matching event.
	for _, ref := range []string{"", "99", "sha256", "sha256:ffffffff", full[:len("sha256:")+7], "local:held:f", "local:held:fixtur"} {
		if _, err := db.ResolveEventRef(ctx, ref); !errors.Is(err, ErrEventNotFound) {
			t.Errorf("ResolveEventRef(%q) err = %v", ref, err)
		}
	}
	var others []EventInput
	for _, id := range []string{"local:held:abcdefgh-1", "local:held:abcdefgh-2"} {
		ev := testEventInput(id, "", 0)
		ev.ReviewStatus = ReviewStatusHeld
		others = append(others, ev)
	}
	if err := db.Commit(ctx, CommitInput{Run: testRunInput(), Events: others, File: testFileState(2)}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ResolveEventRef(ctx, "local:held:abcdefgh"); !errors.Is(err, ErrAmbiguousEventRef) {
		t.Errorf("ambiguous prefix err = %v", err)
	}
	if got, err := db.ResolveEventRef(ctx, "local:held:abcdefgh-2"); err != nil || got == heldID {
		t.Errorf("unique held prefix = %d, %v", got, err)
	}
}

func TestReviewCountsCoverEveryEvent(t *testing.T) {
	db, uploadID, _ := reviewFixture(t)
	defer db.Close()
	ctx := context.Background()
	// An outbox-eligible event without an outbox row is reported, not hidden.
	db.SQL().Exec(`DELETE FROM uploads WHERE event_id = ?`, uploadID)
	counts, err := db.ReviewCounts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if counts[DispositionUnqueued] != 1 || counts[DispositionHeld] != 1 {
		t.Fatalf("counts = %v", counts)
	}
	items, _ := db.ListReviewItems(ctx, ReviewFilter{Dispositions: AttentionDispositions})
	if len(items) != 2 || items[0].Code != LocalCodeNotQueued || !items[0].NeedsAttention() {
		t.Fatalf("attention items = %+v", items)
	}
}
