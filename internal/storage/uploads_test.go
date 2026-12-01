package storage

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func TestMigrateV1DatabaseAddsOutboxAndHoldsLegacyEvents(t *testing.T) {
	path := filepath.Join(t.TempDir(), "companion.db")
	ctx := context.Background()

	// Build a Phase 2 (schema v1) database by hand.
	raw, err := sql.Open("sqlite", pragmaDSN(path))
	if err != nil {
		t.Fatal(err)
	}
	stmts := append([]string{`CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, applied_at TEXT NOT NULL)`}, v1Statements...)
	for _, s := range stmts {
		if _, err := raw.Exec(s); err != nil {
			t.Fatal(err)
		}
	}
	legacyID := mustClientEventID(t, "2026-02-10T18:45:12.123456789Z", 0)
	now := time.Now().UTC().Format(time.RFC3339Nano)
	for _, s := range []string{
		`INSERT INTO schema_migrations(version, applied_at) VALUES (1, '` + now + `')`,
		`INSERT INTO runs(id, client_run_id, challenge_mode_start_instant, challenge_map_id, keystone_level, status, started_at)
		 VALUES (1, 'sha256:8de6d05a987d9230788f5a56957a80c8608335bbc509ca5fac1a1bf17336b30d', '` + testRunStart + `', 375, 12, 'completed', '` + now + `')`,
		`INSERT INTO events(client_event_id, run_id, character_guid, death_instant, ordinal, review_status, created_at)
		 VALUES ('` + legacyID + `', 1, '` + testGUID + `', '2026-02-10T18:45:12.123456789Z', 0, 'pending', '` + now + `')`,
		`INSERT INTO events(client_event_id, run_id, character_guid, death_instant, ordinal, review_status, hold_reason, created_at)
		 VALUES ('local:held:7:` + testGUID + `', 1, '` + testGUID + `', '', 0, 'held', 'run_context_incomplete', '` + now + `')`,
	} {
		if _, err := raw.Exec(s); err != nil {
			t.Fatal(err)
		}
	}
	raw.Close()

	db, err := Open(path)
	if err != nil {
		t.Fatalf("Open (migrate v1 → v2): %v", err)
	}
	defer db.Close()

	var version int
	if err := db.SQL().QueryRow(`SELECT MAX(version) FROM schema_migrations`).Scan(&version); err != nil || version != currentSchemaVersion {
		t.Fatalf("schema version = %d, %v", version, err)
	}
	rec, err := db.GetUpload(ctx, legacyID)
	if err != nil || rec == nil {
		t.Fatalf("legacy upload row: %v %v", rec, err)
	}
	if rec.State != UploadStateNeedsReview || rec.LastErrorCode != LocalCodeEncounterUnknown {
		t.Fatalf("legacy upload = %+v", rec)
	}
	var total int
	db.SQL().QueryRow(`SELECT COUNT(*) FROM uploads`).Scan(&total)
	if total != 1 {
		t.Fatalf("uploads = %d; held events must not enter the outbox", total)
	}
	ev, err := db.GetEventByClientEventID(ctx, legacyID)
	if err != nil || ev.EncounterKnown {
		t.Fatalf("legacy event encounter_known = %v, %v", ev, err)
	}

	// Reopening is a no-op.
	db.Close()
	db, err = Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer db.Close()
}

func TestCommitEnqueuesOutboxRowAtomically(t *testing.T) {
	db := openTestDB(t)
	defer db.Close()
	ctx := context.Background()

	pendingID := mustClientEventID(t, "2026-02-10T18:45:12.123456789Z", 0)
	held := testEventInput("local:held:3:"+testGUID, "", 0)
	held.ReviewStatus = ReviewStatusHeld
	boss := testEventInput(pendingID, "2026-02-10T18:45:12.123456789Z", 0)
	boss.HasEncounter, boss.EncounterID = true, 2901

	// A rolled-back capture transaction leaves neither event nor outbox row.
	tx, err := db.BeginTx(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.CommitUncommitted(ctx, tx, CommitInput{Run: testRunInput(), Events: []EventInput{boss, held}, File: testFileState(10)}); err != nil {
		t.Fatal(err)
	}
	tx.Rollback()
	if rec, _ := db.GetUpload(ctx, pendingID); rec != nil {
		t.Fatal("outbox row survived rollback")
	}

	if err := db.Commit(ctx, CommitInput{Run: testRunInput(), Events: []EventInput{boss, held}, File: testFileState(10)}); err != nil {
		t.Fatal(err)
	}
	rec, err := db.GetUpload(ctx, pendingID)
	if err != nil || rec == nil || rec.State != UploadStatePending || rec.Attempts != 0 {
		t.Fatalf("upload = %+v, %v", rec, err)
	}
	if rec, _ := db.GetUpload(ctx, held.ClientEventID); rec != nil {
		t.Fatal("held event entered the outbox")
	}
	ev, _ := db.GetEventByClientEventID(ctx, pendingID)
	if !ev.EncounterKnown || !ev.HasEncounter || ev.EncounterID != 2901 {
		t.Fatalf("encounter not persisted: %+v", ev)
	}

	// Replaying the same capture does not create a second outbox row.
	if err := db.Commit(ctx, CommitInput{Run: testRunInput(), Events: []EventInput{boss}, File: testFileState(10)}); err != nil {
		t.Fatal(err)
	}
	status, _ := db.UploadStatus(ctx)
	if status.Counts[UploadStatePending] != 1 {
		t.Fatalf("counts = %v", status.Counts)
	}
}

func TestManualTransitions(t *testing.T) {
	db := openTestDB(t)
	defer db.Close()
	ctx := context.Background()
	id := mustClientEventID(t, "2026-02-10T18:45:12.123456789Z", 0)
	if err := db.Commit(ctx, CommitInput{Run: testRunInput(), Events: []EventInput{testEventInput(id, "2026-02-10T18:45:12.123456789Z", 0)}, File: testFileState(1)}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()

	// Only needs_review can be ignored; pending cannot.
	if err := db.IgnoreUpload(ctx, now, id); !errors.Is(err, ErrUploadTransition) {
		t.Fatalf("ignore pending err = %v", err)
	}
	if _, err := db.SQL().Exec(`UPDATE uploads SET state = 'needs_review' WHERE client_event_id = ?`, id); err != nil {
		t.Fatal(err)
	}
	if err := db.IgnoreUpload(ctx, now, id); err != nil {
		t.Fatalf("ignore: %v", err)
	}
	if rec, _ := db.GetUpload(ctx, id); rec.State != UploadStateIgnored {
		t.Fatalf("state = %s", rec.State)
	}
	if err := db.RestoreIgnoredUpload(ctx, now, id); err != nil {
		t.Fatalf("restore: %v", err)
	}
	if rec, _ := db.GetUpload(ctx, id); rec.State != UploadStatePending {
		t.Fatalf("state = %s", rec.State)
	}
	if err := db.IgnoreUpload(ctx, now, mustClientEventID(t, "2026-02-10T18:50:00.000000000Z", 0)); !errors.Is(err, ErrUploadNotFound) {
		t.Fatalf("unknown id err = %v", err)
	}
	if _, err := db.RequeueUploads(ctx, now, UploadStateUploaded); !errors.Is(err, ErrUploadTransition) {
		t.Fatalf("requeue uploaded err = %v", err)
	}
}

func TestUploadTimesSortChronologically(t *testing.T) {
	a := formatUploadTime(time.Date(2026, 1, 1, 0, 0, 9, 900000000, time.UTC))
	b := formatUploadTime(time.Date(2026, 1, 1, 0, 0, 10, 0, time.UTC))
	if !(a < b) {
		t.Fatalf("%s should sort before %s", a, b)
	}
}
