package storage

import (
	"context"
	"errors"
	"testing"
	"time"
)

// Regression (C2-03): two processes open an old database at once. Both read
// the old version outside a transaction; the second must not re-apply the
// non-idempotent statements (ALTER TABLE ADD COLUMN) after the first commits.
func TestApplyMigrationSkipsVersionAppliedByAnotherProcess(t *testing.T) {
	db := openTestDB(t)
	defer db.Close()
	ctx := context.Background()
	for _, m := range migrations {
		// The database is already at currentSchemaVersion, as if another
		// process migrated it between our version read and our write lock.
		if err := applyMigration(ctx, db.sql, m); err != nil {
			t.Fatalf("re-applying migration %d: %v", m.version, err)
		}
	}
	var rows int
	if err := db.sql.QueryRow(`SELECT COUNT(*) FROM schema_migrations`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != currentSchemaVersion {
		t.Fatalf("schema_migrations rows = %d, want %d", rows, currentSchemaVersion)
	}
}

func commitPendingEvents(t *testing.T, db *DB, n int) []string {
	t.Helper()
	var events []EventInput
	var ids []string
	for i := 0; i < n; i++ {
		death := time.Date(2026, 2, 10, 18, 40+i, 0, 0, time.UTC).Format("2006-01-02T15:04:05.000000000Z")
		id := mustClientEventID(t, death, 0)
		ids = append(ids, id)
		events = append(events, testEventInput(id, death, 0))
	}
	if err := db.Commit(context.Background(), CommitInput{Run: testRunInput(), Events: events, File: testFileState(int64(n))}); err != nil {
		t.Fatal(err)
	}
	return ids
}

func claimIDs(t *testing.T, db *DB, now time.Time, max int) *ClaimedBatch {
	t.Helper()
	claimed, err := db.ClaimUploadBatch(context.Background(), ClaimOptions{Now: now, Lease: time.Minute, MaxEvents: max},
		func(c []UploadCandidate) (BuiltBatch, error) {
			ids := make([]int64, len(c))
			for i := range c {
				ids[i] = c[i].EventID
			}
			batchID, _ := newLeaseToken()
			return BuiltBatch{BatchID: batchID, Body: []byte(`{}`), EventIDs: ids}, nil
		})
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	return claimed
}

// X-01: a split limits later claims to the suspects (events up to the highest
// member of the conflicting batch) in batches of at most the limit, and ends
// once no suspect waits; newer events then batch normally again.
func TestSplitUploadBatchLimitsClaimsUntilSuspectsAreSent(t *testing.T) {
	db := openTestDB(t)
	defer db.Close()
	ctx := context.Background()
	ids := commitPendingEvents(t, db, 4)
	now := time.Now().UTC().Add(time.Second)

	first := claimIDs(t, db, now, 3)
	if len(first.ClientEventIDs) != 3 {
		t.Fatalf("first claim = %v", first.ClientEventIDs)
	}
	conflict := BatchFailure{HTTPStatus: 409, Code: "event_id_conflict", Message: "conflict"}
	if err := db.SplitUploadBatch(ctx, first, now, 2, conflict); err != nil {
		t.Fatal(err)
	}
	if rec, _ := db.GetUpload(ctx, ids[0]); rec.State != UploadStatePending || rec.BatchID != "" || rec.LastErrorCode != "event_id_conflict" {
		t.Fatalf("split member = %+v", rec)
	}
	if batch, _ := db.GetUploadBatch(ctx, first.BatchID); batch.State != BatchStateFailed {
		t.Fatalf("split batch state = %s", batch.State)
	}
	if s, _ := db.UploadStatus(ctx); s.SplitLimit != 2 || s.LastErrorCode != "event_id_conflict" {
		t.Fatalf("status = %+v", s)
	}
	// A stale attempt cannot split the batch twice.
	if err := db.SplitUploadBatch(ctx, first, now, 1, conflict); !errors.Is(err, ErrBatchNotOpen) {
		t.Fatalf("second split err = %v", err)
	}

	second := claimIDs(t, db, now, 10)
	if got := second.ClientEventIDs; len(got) != 2 || got[0] != ids[0] || got[1] != ids[1] {
		t.Fatalf("second claim = %v, want the first two suspects", got)
	}
	if err := db.AcknowledgeUploadBatch(ctx, second.BatchID, now, acceptAll(second)); err != nil {
		t.Fatal(err)
	}
	// The fourth event was never in the conflicting batch: not a suspect.
	third := claimIDs(t, db, now, 10)
	if got := third.ClientEventIDs; len(got) != 1 || got[0] != ids[2] {
		t.Fatalf("third claim = %v, want only the last suspect", got)
	}
	if err := db.AcknowledgeUploadBatch(ctx, third.BatchID, now, acceptAll(third)); err != nil {
		t.Fatal(err)
	}
	fourth := claimIDs(t, db, now, 10)
	if got := fourth.ClientEventIDs; len(got) != 1 || got[0] != ids[3] {
		t.Fatalf("fourth claim = %v", got)
	}
	if s, _ := db.UploadStatus(ctx); s.SplitLimit != 0 {
		t.Fatalf("split not cleared: %+v", s)
	}
}

func acceptAll(c *ClaimedBatch) []EventResult {
	out := make([]EventResult, len(c.ClientEventIDs))
	for i, id := range c.ClientEventIDs {
		out[i] = EventResult{ClientEventID: id, Outcome: OutcomeAccepted, Code: "accepted", ServerEventID: "d4000004-0004-4000-8000-000000000001"}
	}
	return out
}

// C2-01: a builder failure rolls the claim back, so it is recorded as the
// last sync error in its own transaction for status.
func TestBuilderFailureIsRecordedForStatus(t *testing.T) {
	db := openTestDB(t)
	defer db.Close()
	ctx := context.Background()
	commitPendingEvents(t, db, 1)
	now := time.Now().UTC().Add(time.Second)
	_, err := db.ClaimUploadBatch(ctx, ClaimOptions{Now: now, Lease: time.Minute, MaxEvents: 5},
		func([]UploadCandidate) (BuiltBatch, error) { return BuiltBatch{}, errors.New("boom") })
	if err == nil {
		t.Fatal("expected a build error")
	}
	s, err := db.UploadStatus(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if s.LastErrorCode != LocalCodeBuildFailed || s.LastErrorAt == nil || s.Counts[UploadStatePending] != 1 {
		t.Fatalf("status = %+v", s)
	}
}

// C2-01: a hold flagged RecordLastError shows as the last sync error.
func TestHoldCanRecordLastError(t *testing.T) {
	db := openTestDB(t)
	defer db.Close()
	ctx := context.Background()
	ids := commitPendingEvents(t, db, 1)
	now := time.Now().UTC().Add(time.Second)
	claimed, err := db.ClaimUploadBatch(ctx, ClaimOptions{Now: now, Lease: time.Minute, MaxEvents: 5},
		func(c []UploadCandidate) (BuiltBatch, error) {
			return BuiltBatch{Holds: []LocalHold{{
				EventID: c[0].EventID, State: UploadStateFailed, Code: "local_schema_validation_failed",
				Message: "self-check", RecordLastError: true,
			}}}, nil
		})
	if err != nil || claimed != nil {
		t.Fatalf("claim = %+v, %v", claimed, err)
	}
	if rec, _ := db.GetUpload(ctx, ids[0]); rec.State != UploadStateFailed || rec.LastErrorCode != "local_schema_validation_failed" {
		t.Fatalf("held upload = %+v", rec)
	}
	if s, _ := db.UploadStatus(ctx); s.LastErrorCode != "local_schema_validation_failed" || s.LastErrorStatus != "0" {
		t.Fatalf("status = %+v", s)
	}
}

// C2-02: status reports the oldest open batch's attempts and creation time.
func TestUploadStatusReportsOpenBatchAttemptsAndAge(t *testing.T) {
	db := openTestDB(t)
	defer db.Close()
	ctx := context.Background()
	commitPendingEvents(t, db, 1)
	now := time.Now().UTC().Add(time.Second).Truncate(time.Microsecond)
	claimed := claimIDs(t, db, now, 5)
	if !claimed.CreatedAt.Equal(now) {
		t.Fatalf("claimed.CreatedAt = %v, want %v", claimed.CreatedAt, now)
	}
	if err := db.RescheduleUploadBatch(ctx, claimed, now, now, BatchFailure{HTTPStatus: 500, Code: "http_500"}); err != nil {
		t.Fatal(err)
	}
	resumed := claimIDs(t, db, now.Add(time.Minute), 5)
	if resumed.Attempt != 2 || !resumed.CreatedAt.Equal(now) {
		t.Fatalf("resumed = %+v", resumed)
	}
	if err := db.RescheduleUploadBatch(ctx, resumed, now, now.Add(time.Hour), BatchFailure{HTTPStatus: 500, Code: "http_500"}); err != nil {
		t.Fatal(err)
	}
	s, err := db.UploadStatus(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if s.OpenBatches != 1 || s.OpenBatchAttempts != 2 || s.OpenBatchCreatedAt == nil || !s.OpenBatchCreatedAt.Equal(now) {
		t.Fatalf("status = %+v", s)
	}
}

// Server-provided messages are stored without C0/C1 control characters, so
// they cannot carry terminal escape sequences into review or status output.
func TestTruncateMessageStripsControlCharacters(t *testing.T) {
	for in, want := range map[string]string{
		"plain":                  "plain",
		"esc \x1b[31mred":        "esc  [31mred",
		"csi \u009b31m":          "csi  31m",
		"bad \xff utf8":          "bad � utf8",
		"line\r\nbreak\ttab\x7f": "line  break tab ",
	} {
		if got := truncateMessage(in); got != want {
			t.Errorf("truncateMessage(%q) = %q, want %q", in, got, want)
		}
	}
}
