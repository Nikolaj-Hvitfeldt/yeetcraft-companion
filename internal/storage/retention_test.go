package storage

import (
	"context"
	"testing"
	"time"
)

func countRows(t *testing.T, db *DB, table string) int {
	t.Helper()
	var n int
	if err := db.SQL().QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// Retention removes only history the server acknowledged before the cutoff;
// everything still waiting for delivery or a person stays.
func TestPruneAcknowledgedKeepsUndeliveredWork(t *testing.T) {
	db := openTestDB(t)
	defer db.Close()
	ctx := context.Background()

	accepted := mustClientEventID(t, "2026-02-10T18:45:12.123456789Z", 0)
	quarantined := mustClientEventID(t, "2026-02-10T18:46:00.000000000Z", 0)
	if err := db.Commit(ctx, CommitInput{Run: testRunInput(), Events: []EventInput{
		testEventInput(accepted, "2026-02-10T18:45:12.123456789Z", 0),
		testEventInput(quarantined, "2026-02-10T18:46:00.000000000Z", 0),
	}, File: testFileState(1)}); err != nil {
		t.Fatal(err)
	}
	ackAt := time.Now().UTC().Add(time.Minute)
	claimed := claimAll(t, db, ackAt)
	if err := db.AcknowledgeUploadBatch(ctx, claimed.BatchID, ackAt, []EventResult{
		{ClientEventID: accepted, Outcome: OutcomeAccepted, Code: "accepted", ServerEventID: "d4000004-0004-4000-8000-000000000001"},
		{ClientEventID: quarantined, Outcome: OutcomeNeedsReview, Code: "unknown_character"},
	}); err != nil {
		t.Fatal(err)
	}

	pending := mustClientEventID(t, "2026-02-10T18:50:00.000000000Z", 0)
	held := testEventInput("local:held:prune-test", "", -1)
	held.ReviewStatus = ReviewStatusHeld
	held.HoldReason = "run_context_incomplete"
	if err := db.Commit(ctx, CommitInput{Run: testRunInput(), Events: []EventInput{
		testEventInput(pending, "2026-02-10T18:50:00.000000000Z", 0), held,
	}, File: testFileState(2)}); err != nil {
		t.Fatal(err)
	}

	// A cutoff before the acknowledgement removes nothing.
	if res, err := db.PruneAcknowledged(ctx, ackAt.Add(-time.Hour)); err != nil || res != (PruneResult{}) {
		t.Fatalf("early prune = %+v, %v", res, err)
	}

	res, err := db.PruneAcknowledged(ctx, ackAt.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if res.Events != 1 || res.Batches != 0 || res.Runs != 0 {
		t.Fatalf("prune = %+v, want only the accepted event (batch still referenced, run still has events)", res)
	}
	if ev, _ := db.GetEventByClientEventID(ctx, accepted); ev != nil {
		t.Fatal("accepted event should be pruned")
	}
	for _, id := range []string{quarantined, pending, "local:held:prune-test"} {
		if ev, err := db.GetEventByClientEventID(ctx, id); err != nil || ev == nil {
			t.Fatalf("event %s must stay: %v", id, err)
		}
	}
	if n := countRows(t, db, "event_causes"); n != 3 {
		t.Fatalf("causes = %d, want 3 (the pruned event's cause cascades)", n)
	}
	if n := countRows(t, db, "upload_batches"); n != 1 {
		t.Fatalf("batches = %d", n)
	}
}

// Once every event of an ended run is acknowledged, the run, its batch body,
// and its audit rows go too.
func TestPruneAcknowledgedRemovesFinishedRuns(t *testing.T) {
	db := openTestDB(t)
	defer db.Close()
	ctx := context.Background()

	id := mustClientEventID(t, "2026-02-10T18:45:12.123456789Z", 0)
	if err := db.Commit(ctx, CommitInput{Run: testRunInput(), Events: []EventInput{
		testEventInput(id, "2026-02-10T18:45:12.123456789Z", 0),
	}, File: testFileState(1)}); err != nil {
		t.Fatal(err)
	}
	ackAt := time.Now().UTC().Add(time.Minute)
	// An audited requeue round trip leaves review_actions rows to prune.
	if _, err := db.SQL().Exec(`UPDATE uploads SET state = 'needs_review' WHERE client_event_id = ?`, id); err != nil {
		t.Fatal(err)
	}
	if _, err := db.RequeueUploads(ctx, ackAt, UploadStateNeedsReview); err != nil {
		t.Fatal(err)
	}
	claimed := claimAll(t, db, ackAt)
	if err := db.AcknowledgeUploadBatch(ctx, claimed.BatchID, ackAt, acceptAll(claimed)); err != nil {
		t.Fatal(err)
	}
	if err := db.CloseRun(ctx, testRunInput(), RunStatusCompleted, ackAt.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}

	res, err := db.PruneAcknowledged(ctx, ackAt.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if res != (PruneResult{Events: 1, Batches: 1, Runs: 1}) {
		t.Fatalf("prune = %+v", res)
	}
	for _, table := range []string{"events", "event_causes", "uploads", "upload_batches", "review_actions", "runs"} {
		if n := countRows(t, db, table); n != 0 {
			t.Fatalf("%s rows = %d after prune", table, n)
		}
	}
	// Sync health still remembers the last successful sync.
	status, err := db.UploadStatus(ctx)
	if err != nil || status.LastSuccessAt == nil {
		t.Fatalf("last success lost: %+v %v", status, err)
	}
}

// The active run is never pruned, even with no events.
func TestPruneAcknowledgedKeepsActiveRun(t *testing.T) {
	db := openTestDB(t)
	defer db.Close()
	ctx := context.Background()
	if err := db.Commit(ctx, CommitInput{Run: testRunInput(), File: testFileState(1)}); err != nil {
		t.Fatal(err)
	}
	if res, err := db.PruneAcknowledged(ctx, time.Now().Add(time.Hour)); err != nil || res.Runs != 0 {
		t.Fatalf("prune = %+v, %v", res, err)
	}
	if active, err := db.GetActiveRun(ctx); err != nil || active == nil {
		t.Fatalf("active run lost: %v", err)
	}
}

// The review change token moves whenever hint inputs change.
func TestReviewChangeTokenTracksChanges(t *testing.T) {
	db := openTestDB(t)
	defer db.Close()
	ctx := context.Background()
	token := func() string {
		t.Helper()
		s, err := db.ReviewChangeToken(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	empty := token()
	id := mustClientEventID(t, "2026-02-10T18:45:12.123456789Z", 0)
	if err := db.Commit(ctx, CommitInput{Run: testRunInput(), Events: []EventInput{testEventInput(id, "2026-02-10T18:45:12.123456789Z", 0)}, File: testFileState(1)}); err != nil {
		t.Fatal(err)
	}
	afterCommit := token()
	if afterCommit == empty || token() != afterCommit {
		t.Fatalf("token should change on commit and be stable otherwise: %q %q", empty, afterCommit)
	}
	if _, err := db.SQL().Exec(`UPDATE uploads SET state = 'needs_review' WHERE client_event_id = ?`, id); err != nil {
		t.Fatal(err)
	}
	if err := db.IgnoreUpload(ctx, time.Now().Add(time.Second), id, "test"); err != nil {
		t.Fatal(err)
	}
	if token() == afterCommit {
		t.Fatal("token should change after an audited review action")
	}
}
