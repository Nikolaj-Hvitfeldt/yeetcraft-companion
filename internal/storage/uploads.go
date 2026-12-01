package storage

import (
	"context"
	cryptorand "crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Upload outbox states (see docs/IMPLEMENTATION_PLAN.md §7.1).
const (
	UploadStatePending     = "pending"
	UploadStateUploading   = "uploading"
	UploadStateUploaded    = "uploaded"
	UploadStateFailed      = "failed"
	UploadStateNeedsReview = "needs_review"
	UploadStateIgnored     = "ignored"
)

// Upload batch states. A batch is the retry unit: its batchId and exact body
// bytes are persisted before the first send and reused for every retry.
const (
	BatchStateOpen         = "open"
	BatchStateAcknowledged = "acknowledged"
	BatchStateFailed       = "failed"
)

// LocalCodeEncounterUnknown marks events captured before encounter context was
// persisted. They cannot be uploaded without guessing an immutable field.
const LocalCodeEncounterUnknown = "local_encounter_unknown"

// LocalCodeBuildFailed is recorded as the last sync error when the batch
// builder fails for a reason it cannot pin on one event, so status shows why
// nothing is uploading instead of only a growing pending count.
const LocalCodeBuildFailed = "local_build_failed"

// LocalCodeRetryExhausted moves an open batch to needs_review after the server
// failed to acknowledge it for too long (see the uploader's retry limits), so
// one batch the server never accepts cannot hold back every later death.
const LocalCodeRetryExhausted = "local_retry_exhausted"

// Settings keys for sync health. They are read from SQLite, never from
// in-memory uploader state, so status survives restarts.
const (
	SettingUploadLastSuccessAt   = "upload_last_success_at"
	SettingUploadLastErrorCode   = "upload_last_error_code"
	SettingUploadLastErrorStatus = "upload_last_error_status"
	SettingUploadLastErrorAt     = "upload_last_error_at"
	SettingUploadPausedCode      = "upload_paused_code"
	SettingUploadPausedAt        = "upload_paused_at"
	// SettingUploadSplitLimit and SettingUploadSplitUntil drive conflict
	// isolation: after a 409 event_id_conflict on a multi-event batch, events
	// up to SplitUntil (local event ID) are sent in batches of at most
	// SplitLimit, halving on every further conflict, until the conflicting
	// event is alone in its batch.
	SettingUploadSplitLimit = "upload_split_limit"
	SettingUploadSplitUntil = "upload_split_until_event"
)

// uploadTimeLayout is fixed width so lexicographic comparison in SQL matches
// chronological order.
const uploadTimeLayout = "2006-01-02T15:04:05.000000000Z"

// ErrUploadNotFound is returned when a manual transition names an unknown event.
var ErrUploadNotFound = errors.New("upload not found")

// ErrUploadTransition is returned when a manual transition is not allowed from
// the upload's current state.
var ErrUploadTransition = errors.New("upload state transition not allowed")

// ErrBatchNotOpen is returned when a result arrives for a batch that another
// attempt already finished, or whose lease now belongs to a later attempt (for example after a lease expired and a second
// worker delivered the same batch).
var ErrBatchNotOpen = errors.New("upload batch is not open")

func formatUploadTime(t time.Time) string {
	return t.UTC().Format(uploadTimeLayout)
}

func parseUploadTime(value string) (time.Time, error) {
	return time.Parse(uploadTimeLayout, value)
}

func isContractEventID(id string) bool {
	return len(id) == len("sha256:")+64 && strings.HasPrefix(id, "sha256:")
}

func enqueueUploadTx(ctx context.Context, tx *sql.Tx, eventID int64, clientEventID string, now time.Time) error {
	stamp := formatUploadTime(now)
	_, err := tx.ExecContext(ctx, `
		INSERT INTO uploads(event_id, client_event_id, state, next_attempt_at, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(event_id) DO NOTHING
	`, eventID, clientEventID, UploadStatePending, stamp, stamp, stamp)
	if err != nil {
		return fmt.Errorf("enqueue upload: %w", err)
	}
	return nil
}

// UploadRun is the run context needed to build a wire event.
type UploadRun struct {
	ClientRunID               string
	ChallengeModeStartInstant string
	ChallengeMapID            int64
	KeystoneLevel             int64
}

// UploadCandidate is a pending outbox event with everything needed to build
// its wire representation.
type UploadCandidate struct {
	EventID        int64
	ClientEventID  string
	CharacterGUID  string
	DeathInstant   string
	Ordinal        int
	EncounterKnown bool
	HasEncounter   bool
	EncounterID    int64
	Run            UploadRun
	Causes         []CauseRecord
}

// LocalHold keeps a candidate out of a batch and moves it to State with a
// local stable code (for example a failed pre-send validation).
type LocalHold struct {
	EventID int64
	State   string
	Code    string
	Message string
	// RecordLastError also records Code as the last sync error, for holds
	// that mean the uploader itself misjudged an event (not routine holds).
	RecordLastError bool
}

// BuiltBatch is the output of a BatchBuilder: the exact request body and the
// candidate event IDs it contains, in request order.
type BuiltBatch struct {
	BatchID  string
	Body     []byte
	EventIDs []int64
	Holds    []LocalHold
}

// BatchBuilder turns candidates into a request body. It runs inside the claim
// transaction, so the body and batchId are persisted before anything is sent.
type BatchBuilder func(candidates []UploadCandidate) (BuiltBatch, error)

// ClaimOptions controls ClaimUploadBatch.
type ClaimOptions struct {
	Now       time.Time
	Lease     time.Duration
	MaxEvents int
}

// ClaimedBatch is a batch reserved for one send attempt.
type ClaimedBatch struct {
	BatchID        string
	Body           []byte
	ClientEventIDs []string
	// Attempt is the 1-based send attempt number for this batch.
	Attempt int
	// CreatedAt is when the batch was first built (its first attempt).
	CreatedAt time.Time
	// Resumed is true when the batch was created by an earlier attempt.
	Resumed bool
	// LeaseToken identifies this claim. Reschedule, pause, and fail calls must
	// present it, so a stale attempt cannot release a later attempt's lease.
	LeaseToken string
}

// ClaimUploadBatch reserves the next batch to send, or returns nil when there
// is nothing due. Only one batch is in flight at a time, and an open batch
// (created earlier, awaiting retry) always goes before new events so retries
// reuse the same batchId and body. Expired leases from a crashed or stuck
// worker are released first.
func (db *DB) ClaimUploadBatch(ctx context.Context, opts ClaimOptions, build BatchBuilder) (*ClaimedBatch, error) {
	if opts.Lease <= 0 {
		return nil, fmt.Errorf("claim upload batch: lease must be positive")
	}
	if opts.MaxEvents <= 0 {
		return nil, fmt.Errorf("claim upload batch: max events must be positive")
	}
	if due, err := db.uploadWorkDue(ctx, formatUploadTime(opts.Now)); err != nil || !due {
		return nil, err
	}
	tx, err := db.sql.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin claim transaction: %w", err)
	}
	claimed, err := claimUploadBatchTx(ctx, tx, opts, build)
	if err != nil {
		tx.Rollback()
		var be *buildError
		if errors.As(err, &be) {
			// The claim rolled back, so nothing else records why the outbox is
			// stuck. Record it in its own transaction for status.
			if recErr := db.recordLocalError(ctx, opts.Now, LocalCodeBuildFailed); recErr != nil {
				return nil, fmt.Errorf("%w (and %v)", err, recErr)
			}
		}
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit claim transaction: %w", err)
	}
	return claimed, nil
}

func claimUploadBatchTx(ctx context.Context, tx *sql.Tx, opts ClaimOptions, build BatchBuilder) (*ClaimedBatch, error) {
	now := formatUploadTime(opts.Now)
	leaseUntil := formatUploadTime(opts.Now.Add(opts.Lease))
	leaseToken, err := newLeaseToken()
	if err != nil {
		return nil, err
	}

	if _, err := tx.ExecContext(ctx, `
		UPDATE uploads
		SET state = ?, lease_expires_at = NULL, updated_at = ?
		WHERE state = ? AND lease_expires_at <= ?
	`, UploadStatePending, now, UploadStateUploading, now); err != nil {
		return nil, fmt.Errorf("release expired upload leases: %w", err)
	}

	var inFlight int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM uploads WHERE state = ?`, UploadStateUploading).Scan(&inFlight); err != nil {
		return nil, fmt.Errorf("count in-flight uploads: %w", err)
	}
	if inFlight > 0 {
		return nil, nil
	}

	resumed, err := claimOpenBatchTx(ctx, tx, now, leaseUntil, leaseToken)
	if err != nil || resumed != nil {
		return resumed, err
	}
	var openBatches int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM upload_batches WHERE state = ?`, BatchStateOpen).Scan(&openBatches); err != nil {
		return nil, fmt.Errorf("count open batches: %w", err)
	}
	if openBatches > 0 {
		// An open batch is waiting for its retry time. New events wait behind
		// it: the server is unlikely to accept them sooner.
		return nil, nil
	}

	split, err := loadSplitTx(ctx, tx)
	if err != nil {
		return nil, err
	}
	for {
		limit, until := opts.MaxEvents, int64(0)
		if split.active() {
			if split.limit < limit {
				limit = split.limit
			}
			until = split.until
		}
		candidates, err := loadUploadCandidatesTx(ctx, tx, now, limit, until)
		if err != nil {
			return nil, err
		}
		if len(candidates) == 0 {
			if !split.active() {
				return nil, nil
			}
			// Isolation is over once no conflict suspect is still waiting to
			// be batched; a suspect that is merely not due keeps it going.
			done, err := splitFinishedTx(ctx, tx, split.until)
			if err != nil || !done {
				return nil, err
			}
			if err := clearSplitTx(ctx, tx); err != nil {
				return nil, err
			}
			split = splitState{}
			continue
		}
		built, err := build(candidates)
		if err != nil {
			return nil, &buildError{err: err}
		}
		if err := applyHoldsTx(ctx, tx, now, candidates, built.Holds); err != nil {
			return nil, err
		}
		if len(built.EventIDs) == 0 {
			if len(built.Holds) == 0 {
				return nil, fmt.Errorf("build upload batch: builder neither included nor held any candidate")
			}
			continue
		}
		return createBatchTx(ctx, tx, now, leaseUntil, leaseToken, candidates, built)
	}
}

func claimOpenBatchTx(ctx context.Context, tx *sql.Tx, now, leaseUntil, leaseToken string) (*ClaimedBatch, error) {
	var batchID, body, nextAttempt, createdAt string
	var attempts int
	err := tx.QueryRowContext(ctx, `
		SELECT batch_id, body, attempts, next_attempt_at, created_at
		FROM upload_batches
		WHERE state = ?
		ORDER BY created_at, batch_id
		LIMIT 1
	`, BatchStateOpen).Scan(&batchID, &body, &attempts, &nextAttempt, &createdAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("load open batch: %w", err)
	}
	if nextAttempt > now {
		return nil, nil
	}

	rows, err := tx.QueryContext(ctx, `
		SELECT client_event_id FROM uploads
		WHERE batch_id = ? AND state = ?
		ORDER BY batch_position
	`, batchID, UploadStatePending)
	if err != nil {
		return nil, fmt.Errorf("load open batch members: %w", err)
	}
	var members []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, fmt.Errorf("scan open batch member: %w", err)
		}
		members = append(members, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate open batch members: %w", err)
	}
	if len(members) == 0 {
		// Nothing left to deliver (should not happen: open batch members are
		// never moved manually). Close it so it cannot block the queue.
		if _, err := tx.ExecContext(ctx, `
			UPDATE upload_batches SET state = ?, last_error_code = ?, completed_at = ?
			WHERE batch_id = ?
		`, BatchStateFailed, "local_batch_empty", now, batchID); err != nil {
			return nil, fmt.Errorf("close empty batch: %w", err)
		}
		return nil, nil
	}

	if _, err := tx.ExecContext(ctx, `
		UPDATE upload_batches SET attempts = attempts + 1, last_attempt_at = ?, lease_token = ?
		WHERE batch_id = ?
	`, now, leaseToken, batchID); err != nil {
		return nil, fmt.Errorf("mark batch attempt: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE uploads
		SET state = ?, lease_expires_at = ?, attempts = attempts + 1, last_attempt_at = ?, updated_at = ?
		WHERE batch_id = ? AND state = ?
	`, UploadStateUploading, leaseUntil, now, now, batchID, UploadStatePending); err != nil {
		return nil, fmt.Errorf("lease batch members: %w", err)
	}
	return &ClaimedBatch{
		BatchID:        batchID,
		Body:           []byte(body),
		ClientEventIDs: members,
		Attempt:        attempts + 1,
		CreatedAt:      parseUploadTimeOrZero(createdAt),
		Resumed:        true,
		LeaseToken:     leaseToken,
	}, nil
}

// loadUploadCandidatesTx loads due, unbatched outbox events oldest first.
// until > 0 restricts them to local event IDs <= until (conflict isolation).
func loadUploadCandidatesTx(ctx context.Context, tx *sql.Tx, now string, limit int, until int64) ([]UploadCandidate, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT u.event_id, e.client_event_id, e.character_guid, e.death_instant, e.ordinal,
		       e.encounter_id, e.encounter_known,
		       r.client_run_id, r.challenge_mode_start_instant, r.challenge_map_id, r.keystone_level
		FROM uploads u
		JOIN events e ON e.id = u.event_id
		JOIN runs r ON r.id = e.run_id
		WHERE u.state = ? AND u.batch_id IS NULL AND u.next_attempt_at <= ?
		  AND (? = 0 OR u.event_id <= ?)
		ORDER BY u.event_id
		LIMIT ?
	`, UploadStatePending, now, until, until, limit)
	if err != nil {
		return nil, fmt.Errorf("load upload candidates: %w", err)
	}
	var out []UploadCandidate
	for rows.Next() {
		var c UploadCandidate
		var encounterID sql.NullInt64
		var encounterKnown int
		if err := rows.Scan(
			&c.EventID, &c.ClientEventID, &c.CharacterGUID, &c.DeathInstant, &c.Ordinal,
			&encounterID, &encounterKnown,
			&c.Run.ClientRunID, &c.Run.ChallengeModeStartInstant, &c.Run.ChallengeMapID, &c.Run.KeystoneLevel,
		); err != nil {
			rows.Close()
			return nil, fmt.Errorf("scan upload candidate: %w", err)
		}
		c.EncounterKnown = encounterKnown != 0
		if encounterID.Valid {
			c.HasEncounter = true
			c.EncounterID = encounterID.Int64
		}
		out = append(out, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate upload candidates: %w", err)
	}
	ids := make([]int64, len(out))
	for i := range out {
		ids[i] = out[i].EventID
	}
	causes, err := loadCausesForEvents(ctx, tx, ids)
	if err != nil {
		return nil, err
	}
	for i := range out {
		out[i].Causes = causes[out[i].EventID]
	}
	return out, nil
}

func applyHoldsTx(ctx context.Context, tx *sql.Tx, now string, candidates []UploadCandidate, holds []LocalHold) error {
	known := make(map[int64]bool, len(candidates))
	for _, c := range candidates {
		known[c.EventID] = true
	}
	for _, hold := range holds {
		if !known[hold.EventID] {
			return fmt.Errorf("build upload batch: hold for unknown event %d", hold.EventID)
		}
		if hold.State != UploadStateFailed && hold.State != UploadStateNeedsReview {
			return fmt.Errorf("build upload batch: invalid hold state %q", hold.State)
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE uploads
			SET state = ?, last_error_code = ?, last_error_message = ?, last_http_status = 0, updated_at = ?
			WHERE event_id = ? AND state = ?
		`, hold.State, hold.Code, truncateMessage(hold.Message), now, hold.EventID, UploadStatePending); err != nil {
			return fmt.Errorf("hold upload: %w", err)
		}
		if hold.RecordLastError {
			if err := recordLastErrorTx(ctx, tx, now, BatchFailure{Code: hold.Code}); err != nil {
				return err
			}
		}
	}
	return nil
}

func createBatchTx(ctx context.Context, tx *sql.Tx, now, leaseUntil, leaseToken string, candidates []UploadCandidate, built BuiltBatch) (*ClaimedBatch, error) {
	if built.BatchID == "" || len(built.Body) == 0 {
		return nil, fmt.Errorf("build upload batch: batch id and body are required")
	}
	byID := make(map[int64]string, len(candidates))
	for _, c := range candidates {
		byID[c.EventID] = c.ClientEventID
	}
	held := make(map[int64]bool, len(built.Holds))
	for _, h := range built.Holds {
		held[h.EventID] = true
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO upload_batches(
			batch_id, body, event_count, state, attempts, next_attempt_at, last_attempt_at, lease_token, created_at
		) VALUES (?, ?, ?, ?, 1, ?, ?, ?, ?)
	`, built.BatchID, string(built.Body), len(built.EventIDs), BatchStateOpen, now, now, leaseToken, now); err != nil {
		return nil, fmt.Errorf("persist upload batch: %w", err)
	}

	clientIDs := make([]string, 0, len(built.EventIDs))
	seen := make(map[int64]bool, len(built.EventIDs))
	for position, eventID := range built.EventIDs {
		clientID, ok := byID[eventID]
		if !ok || held[eventID] || seen[eventID] {
			return nil, fmt.Errorf("build upload batch: invalid event %d in batch", eventID)
		}
		seen[eventID] = true
		if _, err := tx.ExecContext(ctx, `
			UPDATE uploads
			SET batch_id = ?, batch_position = ?, state = ?, lease_expires_at = ?,
			    attempts = attempts + 1, last_attempt_at = ?, updated_at = ?
			WHERE event_id = ? AND state = ?
		`, built.BatchID, position, UploadStateUploading, leaseUntil, now, now, eventID, UploadStatePending); err != nil {
			return nil, fmt.Errorf("assign upload to batch: %w", err)
		}
		clientIDs = append(clientIDs, clientID)
	}
	return &ClaimedBatch{
		BatchID:        built.BatchID,
		Body:           built.Body,
		ClientEventIDs: clientIDs,
		Attempt:        1,
		CreatedAt:      parseUploadTimeOrZero(now),
		LeaseToken:     leaseToken,
	}, nil
}

// EventResult is one per-event acknowledgement from an HTTP 200 response.
type EventResult struct {
	ClientEventID string
	Outcome       string
	Code          string
	ServerEventID string
}

// Server per-event outcomes (contract "Per-event outcomes").
const (
	OutcomeAccepted    = "accepted"
	OutcomeDuplicate   = "duplicate"
	OutcomeNeedsReview = "needs_review"
	OutcomeRejected    = "rejected"
)

// AcknowledgeUploadBatch stores per-event outcomes from an HTTP 200 response
// and records a successful sync. Accepted and duplicate events become
// uploaded; needs_review stays visible for review; rejected is quarantined as
// failed. Acknowledging an already acknowledged batch is a no-op.
func (db *DB) AcknowledgeUploadBatch(ctx context.Context, batchID string, now time.Time, results []EventResult) error {
	tx, err := db.sql.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin acknowledge transaction: %w", err)
	}
	defer tx.Rollback()

	state, err := batchStateTx(ctx, tx, batchID)
	if err != nil {
		return err
	}
	if state == BatchStateAcknowledged {
		return tx.Commit()
	}

	stamp := formatUploadTime(now)
	for _, result := range results {
		var newState string
		var uploadedAt any
		errorCode := ""
		switch result.Outcome {
		case OutcomeAccepted, OutcomeDuplicate:
			newState = UploadStateUploaded
			uploadedAt = stamp
		case OutcomeNeedsReview:
			newState = UploadStateNeedsReview
			errorCode = result.Code
		case OutcomeRejected:
			newState = UploadStateFailed
			errorCode = result.Code
		default:
			return fmt.Errorf("acknowledge batch: unknown outcome %q", result.Outcome)
		}
		res, err := tx.ExecContext(ctx, `
			UPDATE uploads
			SET state = ?, outcome = ?, outcome_code = ?, server_event_id = ?, lease_expires_at = NULL,
			    last_http_status = 200, last_error_code = ?, last_error_message = '',
			    uploaded_at = COALESCE(?, uploaded_at), updated_at = ?
			WHERE batch_id = ? AND client_event_id = ? AND state IN (?, ?)
		`, newState, result.Outcome, result.Code, result.ServerEventID,
			errorCode, uploadedAt, stamp,
			batchID, result.ClientEventID, UploadStateUploading, UploadStatePending)
		if err != nil {
			return fmt.Errorf("acknowledge upload: %w", err)
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return fmt.Errorf("acknowledge batch %s: event %s is not an in-flight member", batchID, result.ClientEventID)
		}
	}

	if _, err := tx.ExecContext(ctx, `
		UPDATE upload_batches
		SET state = ?, completed_at = ?, last_http_status = 200, last_error_code = ''
		WHERE batch_id = ?
	`, BatchStateAcknowledged, stamp, batchID); err != nil {
		return fmt.Errorf("acknowledge batch: %w", err)
	}
	if err := setSettingTx(ctx, tx, SettingUploadLastSuccessAt, stamp); err != nil {
		return err
	}
	if err := endFinishedSplitTx(ctx, tx); err != nil {
		return err
	}
	return tx.Commit()
}

// BatchFailure describes a non-200 outcome or transport error for a batch.
type BatchFailure struct {
	HTTPStatus int
	Code       string
	Message    string
}

// RescheduleUploadBatch returns an in-flight batch to pending for a later
// retry with the same batchId and body. Attempt history is kept.
func (db *DB) RescheduleUploadBatch(ctx context.Context, claim *ClaimedBatch, now, nextAttempt time.Time, failure BatchFailure) error {
	return db.rescheduleBatch(ctx, claim, now, nextAttempt, failure, false)
}

// PauseUploads reschedules the batch and pauses the whole uploader until an
// operator fixes configuration and asks for a retry (401/403 credentials).
func (db *DB) PauseUploads(ctx context.Context, claim *ClaimedBatch, now time.Time, failure BatchFailure) error {
	return db.rescheduleBatch(ctx, claim, now, now, failure, true)
}

func (db *DB) rescheduleBatch(ctx context.Context, claim *ClaimedBatch, now, nextAttempt time.Time, failure BatchFailure, pause bool) error {
	tx, err := db.sql.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin reschedule transaction: %w", err)
	}
	defer tx.Rollback()

	batchID := claim.BatchID
	if err := checkLeaseTx(ctx, tx, claim); err != nil {
		return err
	}
	stamp := formatUploadTime(now)
	next := formatUploadTime(nextAttempt)
	if _, err := tx.ExecContext(ctx, `
		UPDATE uploads
		SET state = ?, lease_expires_at = NULL, next_attempt_at = ?,
		    last_http_status = ?, last_error_code = ?, last_error_message = ?, updated_at = ?
		WHERE batch_id = ? AND state IN (?, ?)
	`, UploadStatePending, next, failure.HTTPStatus, failure.Code, truncateMessage(failure.Message), stamp,
		batchID, UploadStateUploading, UploadStatePending); err != nil {
		return fmt.Errorf("reschedule uploads: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE upload_batches SET next_attempt_at = ?, last_http_status = ?, last_error_code = ?
		WHERE batch_id = ?
	`, next, failure.HTTPStatus, failure.Code, batchID); err != nil {
		return fmt.Errorf("reschedule batch: %w", err)
	}
	if err := recordLastErrorTx(ctx, tx, stamp, failure); err != nil {
		return err
	}
	if pause {
		if err := setSettingTx(ctx, tx, SettingUploadPausedCode, failure.Code); err != nil {
			return err
		}
		if err := setSettingTx(ctx, tx, SettingUploadPausedAt, stamp); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// FailUploadBatch ends a batch that the server will never accept as sent.
// Members move to state (failed for permanent rejects, needs_review for 409
// conflicts) and stay in local storage for review.
func (db *DB) FailUploadBatch(ctx context.Context, claim *ClaimedBatch, now time.Time, state string, failure BatchFailure) error {
	if state != UploadStateFailed && state != UploadStateNeedsReview {
		return fmt.Errorf("fail batch: invalid target state %q", state)
	}
	tx, err := db.sql.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin fail transaction: %w", err)
	}
	defer tx.Rollback()

	batchID := claim.BatchID
	if err := checkLeaseTx(ctx, tx, claim); err != nil {
		return err
	}
	stamp := formatUploadTime(now)
	if _, err := tx.ExecContext(ctx, `
		UPDATE uploads
		SET state = ?, lease_expires_at = NULL, last_http_status = ?, last_error_code = ?,
		    last_error_message = ?, updated_at = ?
		WHERE batch_id = ? AND state IN (?, ?)
	`, state, failure.HTTPStatus, failure.Code, truncateMessage(failure.Message), stamp,
		batchID, UploadStateUploading, UploadStatePending); err != nil {
		return fmt.Errorf("fail uploads: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE upload_batches
		SET state = ?, completed_at = ?, last_http_status = ?, last_error_code = ?
		WHERE batch_id = ?
	`, BatchStateFailed, stamp, failure.HTTPStatus, failure.Code, batchID); err != nil {
		return fmt.Errorf("fail batch: %w", err)
	}
	if err := recordLastErrorTx(ctx, tx, stamp, failure); err != nil {
		return err
	}
	if err := endFinishedSplitTx(ctx, tx); err != nil {
		return err
	}
	return tx.Commit()
}

// SplitUploadBatch ends a multi-event batch the server rejected with 409
// event_id_conflict. The response does not name the conflicting event, so the
// members go back to pending outside any batch (due now), and later claims
// send events up to the highest member in batches of at most limit. Each
// further conflict halves the limit again, until the conflicting event is
// alone in its batch and FailUploadBatch holds just that one. Members are
// resent under new batchIds; the events themselves do not change.
func (db *DB) SplitUploadBatch(ctx context.Context, claim *ClaimedBatch, now time.Time, limit int, failure BatchFailure) error {
	if limit < 1 {
		return fmt.Errorf("split batch: limit must be positive")
	}
	tx, err := db.sql.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin split transaction: %w", err)
	}
	defer tx.Rollback()

	batchID := claim.BatchID
	if err := checkLeaseTx(ctx, tx, claim); err != nil {
		return err
	}
	var maxEventID sql.NullInt64
	if err := tx.QueryRowContext(ctx, `
		SELECT MAX(event_id) FROM uploads WHERE batch_id = ? AND state IN (?, ?)
	`, batchID, UploadStateUploading, UploadStatePending).Scan(&maxEventID); err != nil {
		return fmt.Errorf("split batch members: %w", err)
	}
	stamp := formatUploadTime(now)
	if _, err := tx.ExecContext(ctx, `
		UPDATE uploads
		SET state = ?, batch_id = NULL, batch_position = NULL, lease_expires_at = NULL, next_attempt_at = ?,
		    last_http_status = ?, last_error_code = ?, last_error_message = ?, updated_at = ?
		WHERE batch_id = ? AND state IN (?, ?)
	`, UploadStatePending, stamp, failure.HTTPStatus, failure.Code, truncateMessage(failure.Message), stamp,
		batchID, UploadStateUploading, UploadStatePending); err != nil {
		return fmt.Errorf("split uploads: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE upload_batches
		SET state = ?, completed_at = ?, last_http_status = ?, last_error_code = ?
		WHERE batch_id = ?
	`, BatchStateFailed, stamp, failure.HTTPStatus, failure.Code, batchID); err != nil {
		return fmt.Errorf("split batch: %w", err)
	}
	split, err := loadSplitTx(ctx, tx)
	if err != nil {
		return err
	}
	until := maxEventID.Int64
	if split.until > until {
		until = split.until
	}
	if err := setSettingTx(ctx, tx, SettingUploadSplitLimit, strconv.Itoa(limit)); err != nil {
		return err
	}
	if err := setSettingTx(ctx, tx, SettingUploadSplitUntil, strconv.FormatInt(until, 10)); err != nil {
		return err
	}
	if err := recordLastErrorTx(ctx, tx, stamp, failure); err != nil {
		return err
	}
	return tx.Commit()
}

// splitState is the persisted conflict-isolation state (zero when inactive).
type splitState struct {
	limit int
	until int64
}

func (s splitState) active() bool { return s.limit > 0 && s.until > 0 }

func loadSplitTx(ctx context.Context, tx *sql.Tx) (splitState, error) {
	rows, err := tx.QueryContext(ctx, `SELECT key, value FROM settings WHERE key IN (?, ?)`,
		SettingUploadSplitLimit, SettingUploadSplitUntil)
	if err != nil {
		return splitState{}, fmt.Errorf("load split state: %w", err)
	}
	defer rows.Close()
	values := map[string]int64{}
	for rows.Next() {
		var key, value string
		if err := rows.Scan(&key, &value); err != nil {
			return splitState{}, fmt.Errorf("scan split state: %w", err)
		}
		// A damaged value must not wedge the outbox: it reads as no split.
		if n, err := strconv.ParseInt(value, 10, 64); err == nil && n > 0 {
			values[key] = n
		}
	}
	if err := rows.Err(); err != nil {
		return splitState{}, fmt.Errorf("iterate split state: %w", err)
	}
	limit, until := values[SettingUploadSplitLimit], values[SettingUploadSplitUntil]
	if limit > math.MaxInt32 {
		limit = math.MaxInt32
	}
	return splitState{limit: int(limit), until: until}, nil
}

// splitFinishedTx reports whether no conflict suspect (event ID <= until) is
// still pending outside a batch.
func splitFinishedTx(ctx context.Context, tx *sql.Tx, until int64) (bool, error) {
	var waiting bool
	if err := tx.QueryRowContext(ctx, `
		SELECT EXISTS(SELECT 1 FROM uploads WHERE state = ? AND batch_id IS NULL AND event_id <= ?)
	`, UploadStatePending, until).Scan(&waiting); err != nil {
		return false, fmt.Errorf("check split progress: %w", err)
	}
	return !waiting, nil
}

// endFinishedSplitTx clears conflict isolation once its last suspect has
// left pending (the claim path also clears it, but only runs when work is
// due, and status should not report an isolation that is over).
func endFinishedSplitTx(ctx context.Context, tx *sql.Tx) error {
	split, err := loadSplitTx(ctx, tx)
	if err != nil || !split.active() {
		return err
	}
	done, err := splitFinishedTx(ctx, tx, split.until)
	if err != nil || !done {
		return err
	}
	return clearSplitTx(ctx, tx)
}

func clearSplitTx(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM settings WHERE key IN (?, ?)`,
		SettingUploadSplitLimit, SettingUploadSplitUntil); err != nil {
		return fmt.Errorf("clear split state: %w", err)
	}
	return nil
}

// UploadPause reports whether the uploader is paused and why.
func (db *DB) UploadPause(ctx context.Context) (code string, paused bool, err error) {
	code, err = db.GetSetting(ctx, SettingUploadPausedCode)
	if err != nil {
		return "", false, err
	}
	return code, code != "", nil
}

// ClearUploadPause resumes a paused uploader without touching attempt history.
func (db *DB) ClearUploadPause(ctx context.Context) error {
	_, err := db.sql.ExecContext(ctx, `DELETE FROM settings WHERE key IN (?, ?)`,
		SettingUploadPausedCode, SettingUploadPausedAt)
	if err != nil {
		return fmt.Errorf("clear upload pause: %w", err)
	}
	return nil
}

// RetryUploadsNow makes every pending upload and open batch due immediately and
// clears a pause. Attempt counts and error history are kept. It returns the
// number of pending uploads.
func (db *DB) RetryUploadsNow(ctx context.Context, now time.Time) (int, error) {
	tx, err := db.sql.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin retry transaction: %w", err)
	}
	defer tx.Rollback()

	stamp := formatUploadTime(now)
	if _, err := tx.ExecContext(ctx, `
		UPDATE uploads SET next_attempt_at = ?, updated_at = ?
		WHERE state = ? AND next_attempt_at > ?
	`, stamp, stamp, UploadStatePending, stamp); err != nil {
		return 0, fmt.Errorf("retry uploads: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE upload_batches SET next_attempt_at = ?
		WHERE state = ? AND next_attempt_at > ?
	`, stamp, BatchStateOpen, stamp); err != nil {
		return 0, fmt.Errorf("retry batches: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM settings WHERE key IN (?, ?)`,
		SettingUploadPausedCode, SettingUploadPausedAt); err != nil {
		return 0, fmt.Errorf("clear upload pause: %w", err)
	}
	var pending int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM uploads WHERE state = ?`, UploadStatePending).Scan(&pending); err != nil {
		return 0, fmt.Errorf("count pending uploads: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit retry: %w", err)
	}
	return pending, nil
}

// RequeueUploads moves every upload in fromState (failed or needs_review) back
// to pending after a correction. They leave their old batch and will be sent
// in a new batch with a new batchId. Attempt history is kept, and each moved
// upload gets its own review_actions audit row in the same transaction.
func (db *DB) RequeueUploads(ctx context.Context, now time.Time, fromState string) (int64, error) {
	if fromState != UploadStateFailed && fromState != UploadStateNeedsReview {
		return 0, fmt.Errorf("%w: requeue from %q", ErrUploadTransition, fromState)
	}
	tx, err := db.sql.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin requeue transaction: %w", err)
	}
	defer tx.Rollback()
	ids, err := eventIDsInUploadState(ctx, tx, fromState)
	if err != nil {
		return 0, err
	}
	for _, id := range ids {
		if _, err := applyReviewActionTx(ctx, tx, now, ReviewActionInput{
			EventID: id, Action: ReviewActionRequeue, Reason: "requeue --state " + fromState,
		}); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit requeue: %w", err)
	}
	return int64(len(ids)), nil
}

// IgnoreUpload explicitly excludes a needs_review upload locally. Only an
// operator does this, with a reason; the uploader never ignores anything and
// the event is never deleted.
func (db *DB) IgnoreUpload(ctx context.Context, now time.Time, clientEventID, reason string) error {
	return db.transitionUpload(ctx, now, clientEventID, ReviewActionIgnore, reason)
}

// RestoreIgnoredUpload moves an ignored upload back to pending.
func (db *DB) RestoreIgnoredUpload(ctx context.Context, now time.Time, clientEventID, reason string) error {
	return db.transitionUpload(ctx, now, clientEventID, ReviewActionRestore, reason)
}

func (db *DB) transitionUpload(ctx context.Context, now time.Time, clientEventID, action, reason string) error {
	rec, err := db.GetUpload(ctx, clientEventID)
	if err != nil {
		return err
	}
	if rec == nil {
		return ErrUploadNotFound
	}
	_, err = db.ApplyReviewActions(ctx, now, []ReviewActionInput{{EventID: rec.EventID, Action: action, Reason: reason}})
	return err
}

// UploadRecord is one outbox row.
type UploadRecord struct {
	EventID          int64
	ClientEventID    string
	State            string
	BatchID          string
	Attempts         int
	NextAttemptAt    time.Time
	LeaseExpiresAt   *time.Time
	LastHTTPStatus   int
	LastErrorCode    string
	LastErrorMessage string
	Outcome          string
	OutcomeCode      string
	ServerEventID    string
}

// GetUpload returns the outbox row for clientEventID, or nil.
func (db *DB) GetUpload(ctx context.Context, clientEventID string) (*UploadRecord, error) {
	var rec UploadRecord
	var batchID, lease sql.NullString
	var next string
	err := db.sql.QueryRowContext(ctx, `
		SELECT event_id, client_event_id, state, batch_id, attempts, next_attempt_at, lease_expires_at,
		       last_http_status, last_error_code, last_error_message, outcome, outcome_code, server_event_id
		FROM uploads WHERE client_event_id = ?
	`, clientEventID).Scan(
		&rec.EventID, &rec.ClientEventID, &rec.State, &batchID, &rec.Attempts, &next, &lease,
		&rec.LastHTTPStatus, &rec.LastErrorCode, &rec.LastErrorMessage, &rec.Outcome, &rec.OutcomeCode, &rec.ServerEventID,
	)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get upload: %w", err)
	}
	rec.BatchID = batchID.String
	if rec.NextAttemptAt, err = parseUploadTime(next); err != nil {
		return nil, fmt.Errorf("parse next_attempt_at: %w", err)
	}
	if lease.Valid {
		t, err := parseUploadTime(lease.String)
		if err != nil {
			return nil, fmt.Errorf("parse lease_expires_at: %w", err)
		}
		rec.LeaseExpiresAt = &t
	}
	return &rec, nil
}

// UploadBatchRecord is one persisted batch.
type UploadBatchRecord struct {
	BatchID        string
	Body           []byte
	EventCount     int
	State          string
	Attempts       int
	NextAttemptAt  time.Time
	LastHTTPStatus int
	LastErrorCode  string
}

// GetUploadBatch returns a persisted batch, or nil.
func (db *DB) GetUploadBatch(ctx context.Context, batchID string) (*UploadBatchRecord, error) {
	var rec UploadBatchRecord
	var body, next string
	err := db.sql.QueryRowContext(ctx, `
		SELECT batch_id, body, event_count, state, attempts, next_attempt_at, last_http_status, last_error_code
		FROM upload_batches WHERE batch_id = ?
	`, batchID).Scan(&rec.BatchID, &body, &rec.EventCount, &rec.State, &rec.Attempts, &next, &rec.LastHTTPStatus, &rec.LastErrorCode)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get upload batch: %w", err)
	}
	rec.Body = []byte(body)
	if rec.NextAttemptAt, err = parseUploadTime(next); err != nil {
		return nil, fmt.Errorf("parse batch next_attempt_at: %w", err)
	}
	return &rec, nil
}

// UploadStatus is sync health read from SQLite.
type UploadStatus struct {
	Counts      map[string]int
	OpenBatches int
	// OpenBatchAttempts and OpenBatchCreatedAt describe the oldest open
	// batch (the one sent next), so status shows how long it has been stuck.
	OpenBatchAttempts  int
	OpenBatchCreatedAt *time.Time
	// SplitLimit is non-zero while a 409 event_id_conflict is being isolated.
	SplitLimit      int
	NextAttemptAt   *time.Time
	LastSuccessAt   *time.Time
	LastErrorCode   string
	LastErrorStatus string
	LastErrorAt     *time.Time
	PausedCode      string
	PausedAt        *time.Time
}

// UploadStatus summarizes the outbox. It never reflects in-memory state.
func (db *DB) UploadStatus(ctx context.Context) (UploadStatus, error) {
	status := UploadStatus{Counts: map[string]int{}}
	rows, err := db.sql.QueryContext(ctx, `SELECT state, COUNT(*) FROM uploads GROUP BY state`)
	if err != nil {
		return status, fmt.Errorf("count uploads: %w", err)
	}
	for rows.Next() {
		var state string
		var n int
		if err := rows.Scan(&state, &n); err != nil {
			rows.Close()
			return status, fmt.Errorf("scan upload count: %w", err)
		}
		status.Counts[state] = n
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return status, fmt.Errorf("iterate upload counts: %w", err)
	}

	if err := db.sql.QueryRowContext(ctx, `SELECT COUNT(*) FROM upload_batches WHERE state = ?`, BatchStateOpen).Scan(&status.OpenBatches); err != nil {
		return status, fmt.Errorf("count open batches: %w", err)
	}
	if status.OpenBatches > 0 {
		var created string
		err := db.sql.QueryRowContext(ctx, `
			SELECT attempts, created_at FROM upload_batches WHERE state = ? ORDER BY created_at, batch_id LIMIT 1
		`, BatchStateOpen).Scan(&status.OpenBatchAttempts, &created)
		if err != nil {
			return status, fmt.Errorf("oldest open batch: %w", err)
		}
		status.OpenBatchCreatedAt = optionalUploadTime(created)
	}
	var next sql.NullString
	if err := db.sql.QueryRowContext(ctx, `SELECT MIN(next_attempt_at) FROM uploads WHERE state = ?`, UploadStatePending).Scan(&next); err != nil {
		return status, fmt.Errorf("next attempt: %w", err)
	}
	if next.Valid {
		if t, err := parseUploadTime(next.String); err == nil {
			status.NextAttemptAt = &t
		}
	}

	settings := map[string]string{}
	for _, key := range []string{
		SettingUploadLastSuccessAt, SettingUploadLastErrorCode, SettingUploadLastErrorStatus,
		SettingUploadLastErrorAt, SettingUploadPausedCode, SettingUploadPausedAt, SettingUploadSplitLimit,
	} {
		value, err := db.GetSetting(ctx, key)
		if err != nil {
			return status, err
		}
		settings[key] = value
	}
	status.LastSuccessAt = optionalUploadTime(settings[SettingUploadLastSuccessAt])
	status.LastErrorCode = settings[SettingUploadLastErrorCode]
	status.LastErrorStatus = settings[SettingUploadLastErrorStatus]
	status.LastErrorAt = optionalUploadTime(settings[SettingUploadLastErrorAt])
	status.PausedCode = settings[SettingUploadPausedCode]
	status.PausedAt = optionalUploadTime(settings[SettingUploadPausedAt])
	if n, err := strconv.Atoi(settings[SettingUploadSplitLimit]); err == nil && n > 0 {
		status.SplitLimit = n
	}
	return status, nil
}

// CaptureStatus is capture health read from SQLite, independent of sync.
type CaptureStatus struct {
	Events int
	// HeldEvents counts events without a canonical ID (held or held and then
	// ignored locally); they never enter the outbox.
	HeldEvents int
	// Runs excludes the UnboundRunID placeholder.
	Runs int
	// UntrackedDeaths counts deaths of untracked party members during runs.
	// Who died is not stored.
	UntrackedDeaths int
	ActiveRunID     string
	LastCommitAt    *time.Time
}

// CaptureStatus summarizes local capture state.
func (db *DB) CaptureStatus(ctx context.Context) (CaptureStatus, error) {
	var status CaptureStatus
	if err := db.sql.QueryRowContext(ctx, `
		SELECT COUNT(*), COALESCE(SUM(CASE WHEN review_status IN (?, ?) THEN 1 ELSE 0 END), 0) FROM events
	`, ReviewStatusHeld, ReviewStatusIgnored).Scan(&status.Events, &status.HeldEvents); err != nil {
		return status, fmt.Errorf("count events: %w", err)
	}
	if err := db.sql.QueryRowContext(ctx, `
		SELECT COALESCE(SUM(CASE WHEN client_run_id = ? THEN 0 ELSE 1 END), 0), COALESCE(SUM(untracked_deaths), 0) FROM runs
	`, UnboundRunID).Scan(&status.Runs, &status.UntrackedDeaths); err != nil {
		return status, fmt.Errorf("count runs: %w", err)
	}
	active, err := db.GetActiveRun(ctx)
	if err != nil {
		return status, err
	}
	if active != nil {
		status.ActiveRunID = active.ClientRunID
	}
	var last sql.NullString
	if err := db.sql.QueryRowContext(ctx, `SELECT MAX(updated_at) FROM files`).Scan(&last); err != nil {
		return status, fmt.Errorf("last capture commit: %w", err)
	}
	if last.Valid {
		if t, err := time.Parse(time.RFC3339Nano, last.String); err == nil {
			status.LastCommitAt = &t
		}
	}
	return status, nil
}

func parseUploadTimeOrZero(value string) time.Time {
	t, err := parseUploadTime(value)
	if err != nil {
		return time.Time{}
	}
	return t
}

// buildError marks a BatchBuilder failure, so ClaimUploadBatch can record it.
type buildError struct{ err error }

func (e *buildError) Error() string { return "build upload batch: " + e.err.Error() }
func (e *buildError) Unwrap() error { return e.err }

// recordLocalError stores a local sync error (no HTTP status) for status.
func (db *DB) recordLocalError(ctx context.Context, now time.Time, code string) error {
	tx, err := db.sql.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin record error transaction: %w", err)
	}
	defer tx.Rollback()
	if err := recordLastErrorTx(ctx, tx, formatUploadTime(now), BatchFailure{Code: code}); err != nil {
		return err
	}
	return tx.Commit()
}

func optionalUploadTime(value string) *time.Time {
	if value == "" {
		return nil
	}
	t, err := parseUploadTime(value)
	if err != nil {
		return nil
	}
	return &t
}

func batchStateTx(ctx context.Context, tx *sql.Tx, batchID string) (string, error) {
	var state string
	err := tx.QueryRowContext(ctx, `SELECT state FROM upload_batches WHERE batch_id = ?`, batchID).Scan(&state)
	if err == sql.ErrNoRows {
		return "", fmt.Errorf("upload batch %s not found", batchID)
	}
	if err != nil {
		return "", fmt.Errorf("load batch state: %w", err)
	}
	return state, nil
}

func recordLastErrorTx(ctx context.Context, tx *sql.Tx, stamp string, failure BatchFailure) error {
	if err := setSettingTx(ctx, tx, SettingUploadLastErrorCode, failure.Code); err != nil {
		return err
	}
	if err := setSettingTx(ctx, tx, SettingUploadLastErrorStatus, fmt.Sprintf("%d", failure.HTTPStatus)); err != nil {
		return err
	}
	return setSettingTx(ctx, tx, SettingUploadLastErrorAt, stamp)
}

func setSettingTx(ctx context.Context, tx *sql.Tx, key, value string) error {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	_, err := tx.ExecContext(ctx, `
		INSERT INTO settings(key, value, updated_at)
		VALUES (?, ?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at
	`, key, value, now)
	if err != nil {
		return fmt.Errorf("set setting %q: %w", key, err)
	}
	return nil
}

// truncateMessage bounds stored server or local messages. Messages never
// contain request bodies or credentials; the bound is defensive. Control
// characters (C0, DEL and C1) become spaces, so a stored message cannot carry
// terminal escape sequences to the operator's console.
func truncateMessage(message string) string {
	const max = 256
	message = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, strings.ToValidUTF8(message, "�"))
	return truncateUTF8(message, max)
}

// truncateUTF8 cuts s to at most max bytes without splitting a rune.
func truncateUTF8(s string, max int) string {
	if len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// checkLeaseTx confirms the batch is still open and still leased by claim.
// After a lease expires another attempt re-claims the batch with a new token;
// a late result from the old attempt must not release that newer lease.
func checkLeaseTx(ctx context.Context, tx *sql.Tx, claim *ClaimedBatch) error {
	var state, token string
	err := tx.QueryRowContext(ctx, `SELECT state, lease_token FROM upload_batches WHERE batch_id = ?`, claim.BatchID).Scan(&state, &token)
	if err == sql.ErrNoRows {
		return fmt.Errorf("upload batch %s not found", claim.BatchID)
	}
	if err != nil {
		return fmt.Errorf("load batch lease: %w", err)
	}
	if state != BatchStateOpen {
		return fmt.Errorf("%w: %s is %s", ErrBatchNotOpen, claim.BatchID, state)
	}
	if token != claim.LeaseToken {
		return fmt.Errorf("%w: %s is leased by a later attempt", ErrBatchNotOpen, claim.BatchID)
	}
	return nil
}

func newLeaseToken() (string, error) {
	var b [16]byte
	if _, err := cryptorand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generate lease token: %w", err)
	}
	return hex.EncodeToString(b[:]), nil
}

// uploadWorkDue is a read-only check run before ClaimUploadBatch opens its
// write transaction, so an idle uploader does not take the SQLite write lock
// (and delay capture commits) on every poll.
func (db *DB) uploadWorkDue(ctx context.Context, now string) (bool, error) {
	var expiredLease, inFlight, openDue, openAny, newDue bool
	err := db.sql.QueryRowContext(ctx, `
		SELECT
			EXISTS(SELECT 1 FROM uploads WHERE state = ? AND lease_expires_at <= ?),
			EXISTS(SELECT 1 FROM uploads WHERE state = ?),
			EXISTS(SELECT 1 FROM upload_batches WHERE state = ? AND next_attempt_at <= ?),
			EXISTS(SELECT 1 FROM upload_batches WHERE state = ?),
			EXISTS(SELECT 1 FROM uploads WHERE state = ? AND batch_id IS NULL AND next_attempt_at <= ?)
	`, UploadStateUploading, now, UploadStateUploading, BatchStateOpen, now, BatchStateOpen, UploadStatePending, now,
	).Scan(&expiredLease, &inFlight, &openDue, &openAny, &newDue)
	if err != nil {
		return false, fmt.Errorf("check due uploads: %w", err)
	}
	if expiredLease {
		return true, nil
	}
	if inFlight {
		return false, nil
	}
	return openDue || (!openAny && newDue), nil
}
