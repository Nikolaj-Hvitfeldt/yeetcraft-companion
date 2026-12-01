package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Local dispositions. Every persisted event has exactly one, derived from
// events.review_status and the upload outbox row (see dispositionSQL). The
// upload states keep their §7.1 names; held and unqueued are local-only.
const (
	DispositionHeld        = "held"
	DispositionIgnored     = UploadStateIgnored
	DispositionPending     = UploadStatePending
	DispositionUploading   = UploadStateUploading
	DispositionUploaded    = UploadStateUploaded
	DispositionFailed      = UploadStateFailed
	DispositionNeedsReview = UploadStateNeedsReview
	// DispositionUnqueued is a pending event without an outbox row. Capture
	// never produces one; it is reported (not hidden) if it ever exists.
	DispositionUnqueued = "unqueued"
)

// AttentionDispositions need a person: they are neither delivered nor
// excluded, and nothing automatic will move them on.
var AttentionDispositions = []string{DispositionHeld, DispositionNeedsReview, DispositionFailed, DispositionUnqueued}

// AllDispositions lists every disposition, for validating user input.
var AllDispositions = []string{DispositionHeld, DispositionIgnored, DispositionPending, DispositionUploading,
	DispositionUploaded, DispositionFailed, DispositionNeedsReview, DispositionUnqueued}

// IgnorableDispositions are the attention dispositions an operator may ignore
// (§7.1 allows ignore only from needs_review; held events have their own pair).
var IgnorableDispositions = []string{DispositionHeld, DispositionNeedsReview}

// ValidDisposition reports whether d is a known disposition.
func ValidDisposition(d string) bool {
	for _, v := range AllDispositions {
		if v == d {
			return true
		}
	}
	return false
}

// HasCode reports whether code is the item's reason code or one part of a
// ";"-joined hold reason (for example run_context_incomplete;missing_log_timezone).
func (it ReviewItem) HasCode(code string) bool {
	if code == "" {
		return false
	}
	for _, part := range strings.Split(it.Code, ";") {
		if part == code {
			return true
		}
	}
	return false
}

// LocalCodeNotQueued is the reason code reported for DispositionUnqueued.
const LocalCodeNotQueued = "local_not_queued"

// Review actions recorded in review_actions.
const (
	ReviewActionRequeue = "requeue"
	ReviewActionIgnore  = "ignore"
	ReviewActionRestore = "restore"
)

// maxReviewReason bounds the stored operator reason.
const maxReviewReason = 200

// ErrEventNotFound is returned when a review reference matches no event.
var ErrEventNotFound = errors.New("event not found")

// ErrAmbiguousEventRef is returned when a clientEventId prefix matches several events.
var ErrAmbiguousEventRef = errors.New("event reference is ambiguous")

// ErrReviewReasonRequired is returned when ignore is requested without a reason.
var ErrReviewReasonRequired = errors.New("a reason is required to ignore an event")

// ReviewRun is the run context shown in review.
type ReviewRun struct {
	ClientRunID   string
	StartInstant  string
	MapID         int64
	KeystoneLevel int64
	Status        string
	DungeonName   string
	// Unbound is true for the UnboundRunID placeholder (no run was active).
	Unbound bool
}

// ReviewUpload is the outbox detail shown in review; nil for held events.
type ReviewUpload struct {
	State          string
	Attempts       int
	LastHTTPStatus int
	LastErrorCode  string
	LastMessage    string
	Outcome        string
	OutcomeCode    string
	ServerEventID  string
}

// ReviewItem is one persisted event with everything local review shows.
type ReviewItem struct {
	EventID       int64
	ClientEventID string
	Disposition   string
	// Code is the stable reason for Disposition: the hold reason for held
	// events, the last error or server outcome code for uploads.
	Code           string
	HoldReason     string
	CharacterGUID  string
	DeathInstant   string
	LogTimestamp   string
	Ordinal        int
	CreatedAt      time.Time
	HasEncounter   bool
	EncounterID    int64
	EncounterKnown bool
	Confidence     string
	Run            ReviewRun
	Upload         *ReviewUpload
	Causes         []CauseRecord
	// LastAction is the most recent operator action, if any.
	LastAction *ReviewActionRecord
}

// NeedsAttention reports whether the item waits for a person.
func (it ReviewItem) NeedsAttention() bool {
	for _, d := range AttentionDispositions {
		if it.Disposition == d {
			return true
		}
	}
	return false
}

// ReviewActionRecord is one audited operator transition.
type ReviewActionRecord struct {
	ID            int64
	EventID       int64
	ClientEventID string
	Action        string
	FromState     string
	ToState       string
	Reason        string
	CreatedAt     time.Time
}

// ReviewFilter selects review items. Empty fields select everything.
type ReviewFilter struct {
	Dispositions []string
	EventIDs     []int64
}

const dispositionSQL = `CASE
	WHEN e.review_status = 'held' THEN 'held'
	WHEN e.review_status = 'ignored' THEN 'ignored'
	WHEN u.state IS NULL THEN 'unqueued'
	ELSE u.state END`

// ListReviewItems returns events with their local disposition, run, upload,
// causes, and last operator action, ordered by event ID.
func (db *DB) ListReviewItems(ctx context.Context, filter ReviewFilter) ([]ReviewItem, error) {
	query := `
		SELECT e.id, e.client_event_id, ` + dispositionSQL + `, e.hold_reason,
		       e.character_guid, e.death_instant, e.ordinal, e.created_at, e.payload_json,
		       e.encounter_id, e.encounter_known, e.confidence,
		       r.client_run_id, r.challenge_mode_start_instant, r.challenge_map_id, r.keystone_level,
		       r.status, r.metadata_json,
		       u.state, u.attempts, u.last_http_status, u.last_error_code, u.last_error_message,
		       u.outcome, u.outcome_code, u.server_event_id
		FROM events e
		JOIN runs r ON r.id = e.run_id
		LEFT JOIN uploads u ON u.event_id = e.id`
	var where []string
	var args []any
	if len(filter.Dispositions) > 0 {
		where = append(where, dispositionSQL+` IN (?`+strings.Repeat(", ?", len(filter.Dispositions)-1)+`)`)
		for _, d := range filter.Dispositions {
			args = append(args, d)
		}
	}
	if len(filter.EventIDs) > 0 {
		where = append(where, `e.id IN (?`+strings.Repeat(", ?", len(filter.EventIDs)-1)+`)`)
		for _, id := range filter.EventIDs {
			args = append(args, id)
		}
	}
	if len(where) > 0 {
		query += " WHERE " + strings.Join(where, " AND ")
	}
	query += " ORDER BY e.id"

	rows, err := db.sql.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list review items: %w", err)
	}
	var items []ReviewItem
	for rows.Next() {
		item, err := scanReviewItem(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		items = append(items, item)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate review items: %w", err)
	}
	if len(items) == 0 {
		return nil, nil
	}

	ids := make([]int64, len(items))
	for i := range items {
		ids[i] = items[i].EventID
	}
	causes, err := db.causesFor(ctx, ids)
	if err != nil {
		return nil, err
	}
	actions, err := db.lastActionsFor(ctx, ids)
	if err != nil {
		return nil, err
	}
	for i := range items {
		items[i].Causes = causes[items[i].EventID]
		if a, ok := actions[items[i].EventID]; ok {
			a := a
			items[i].LastAction = &a
		}
	}
	return items, nil
}

func scanReviewItem(rows *sql.Rows) (ReviewItem, error) {
	var it ReviewItem
	var createdAt, payload, metadata string
	var encounterID sql.NullInt64
	var encounterKnown int
	var uState, uErrCode, uMsg, uOutcome, uOutcomeCode, uServer sql.NullString
	var uAttempts, uHTTP sql.NullInt64
	if err := rows.Scan(
		&it.EventID, &it.ClientEventID, &it.Disposition, &it.HoldReason,
		&it.CharacterGUID, &it.DeathInstant, &it.Ordinal, &createdAt, &payload,
		&encounterID, &encounterKnown, &it.Confidence,
		&it.Run.ClientRunID, &it.Run.StartInstant, &it.Run.MapID, &it.Run.KeystoneLevel,
		&it.Run.Status, &metadata,
		&uState, &uAttempts, &uHTTP, &uErrCode, &uMsg, &uOutcome, &uOutcomeCode, &uServer,
	); err != nil {
		return it, fmt.Errorf("scan review item: %w", err)
	}
	if t, err := time.Parse(time.RFC3339Nano, createdAt); err == nil {
		it.CreatedAt = t
	}
	if encounterID.Valid {
		it.HasEncounter = true
		it.EncounterID = encounterID.Int64
	}
	it.EncounterKnown = encounterKnown != 0
	it.Run.Unbound = it.Run.ClientRunID == UnboundRunID
	it.Run.DungeonName = jsonStringField(metadata, "dungeonName")
	it.LogTimestamp = jsonStringField(payload, "logTimestamp")
	if uState.Valid {
		it.Upload = &ReviewUpload{
			State:          uState.String,
			Attempts:       int(uAttempts.Int64),
			LastHTTPStatus: int(uHTTP.Int64),
			LastErrorCode:  uErrCode.String,
			LastMessage:    uMsg.String,
			Outcome:        uOutcome.String,
			OutcomeCode:    uOutcomeCode.String,
			ServerEventID:  uServer.String,
		}
	}
	switch {
	case it.Disposition == DispositionHeld || (it.Disposition == DispositionIgnored && it.Upload == nil):
		it.Code = it.HoldReason
	case it.Disposition == DispositionUnqueued:
		it.Code = LocalCodeNotQueued
	case it.Upload != nil:
		// last_error_code is current for needs_review and failed rows (an ack
		// copies the server's per-event code into it); outcome_code may be
		// left over from an earlier delivery.
		it.Code = it.Upload.LastErrorCode
		if it.Code == "" && (it.Upload.Outcome == OutcomeNeedsReview || it.Upload.Outcome == OutcomeRejected) {
			it.Code = it.Upload.OutcomeCode
		}
	}
	return it, nil
}

// jsonStringField reads one string field of a local JSON object column,
// returning "" for anything malformed (these columns are local context only).
func jsonStringField(raw, field string) string {
	if raw == "" || raw == "{}" {
		return ""
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return ""
	}
	s, _ := m[field].(string)
	return s
}

func (db *DB) causesFor(ctx context.Context, ids []int64) (map[int64][]CauseRecord, error) {
	out := make(map[int64][]CauseRecord, len(ids))
	const chunk = 500
	for start := 0; start < len(ids); start += chunk {
		end := start + chunk
		if end > len(ids) {
			end = len(ids)
		}
		part, err := loadCausesForEvents(ctx, db.sql, ids[start:end])
		if err != nil {
			return nil, err
		}
		for id, c := range part {
			out[id] = c
		}
	}
	return out, nil
}

// lastActionsFor loads the latest audit row of each requested event, using
// the review_actions(event_id, id) index, in chunks.
func (db *DB) lastActionsFor(ctx context.Context, ids []int64) (map[int64]ReviewActionRecord, error) {
	out := make(map[int64]ReviewActionRecord)
	const chunk = 500
	for start := 0; start < len(ids); start += chunk {
		end := start + chunk
		if end > len(ids) {
			end = len(ids)
		}
		part := ids[start:end]
		args := make([]any, len(part))
		for i, id := range part {
			args[i] = id
		}
		rows, err := db.sql.QueryContext(ctx, `
			SELECT a.id, a.event_id, a.client_event_id, a.action, a.from_state, a.to_state, a.reason, a.created_at
			FROM review_actions a
			WHERE a.id IN (
				SELECT MAX(id) FROM review_actions
				WHERE event_id IN (?`+strings.Repeat(", ?", len(part)-1)+`)
				GROUP BY event_id)`, args...)
		if err != nil {
			return nil, fmt.Errorf("load review actions: %w", err)
		}
		for rows.Next() {
			rec, err := scanReviewAction(rows)
			if err != nil {
				rows.Close()
				return nil, err
			}
			out[rec.EventID] = rec
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("iterate review actions: %w", err)
		}
	}
	return out, nil
}

// ListReviewActions returns the audit log for one event, oldest first.
func (db *DB) ListReviewActions(ctx context.Context, eventID int64) ([]ReviewActionRecord, error) {
	rows, err := db.sql.QueryContext(ctx, `
		SELECT id, event_id, client_event_id, action, from_state, to_state, reason, created_at
		FROM review_actions WHERE event_id = ? ORDER BY id`, eventID)
	if err != nil {
		return nil, fmt.Errorf("list review actions: %w", err)
	}
	defer rows.Close()
	var out []ReviewActionRecord
	for rows.Next() {
		rec, err := scanReviewAction(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate review actions: %w", err)
	}
	return out, nil
}

func scanReviewAction(rows *sql.Rows) (ReviewActionRecord, error) {
	var rec ReviewActionRecord
	var created string
	if err := rows.Scan(&rec.ID, &rec.EventID, &rec.ClientEventID, &rec.Action, &rec.FromState, &rec.ToState, &rec.Reason, &created); err != nil {
		return rec, fmt.Errorf("scan review action: %w", err)
	}
	if t, err := parseUploadTime(created); err == nil {
		rec.CreatedAt = t
	}
	return rec, nil
}

// ReviewCounts returns the number of events per disposition. The counts
// always sum to the number of persisted events.
func (db *DB) ReviewCounts(ctx context.Context) (map[string]int, error) {
	rows, err := db.sql.QueryContext(ctx, `
		SELECT `+dispositionSQL+` AS d, COUNT(*)
		FROM events e LEFT JOIN uploads u ON u.event_id = e.id
		GROUP BY d`)
	if err != nil {
		return nil, fmt.Errorf("count dispositions: %w", err)
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var d string
		var n int
		if err := rows.Scan(&d, &n); err != nil {
			return nil, fmt.Errorf("scan disposition count: %w", err)
		}
		out[d] = n
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate disposition counts: %w", err)
	}
	return out, nil
}

// Event ID schemes that every stored clientEventId starts with. A prefix ref
// must carry minRefPrefixChars after the scheme, so the constant scheme text
// does not count toward the uniqueness rule.
const (
	contractEventIDScheme = "sha256:"
	heldEventIDScheme     = "local:held:"
	minRefPrefixChars     = 8
)

// significantRefChars counts the characters of ref after a known ID scheme.
func significantRefChars(ref string) int {
	for _, scheme := range []string{heldEventIDScheme, contractEventIDScheme} {
		if strings.HasPrefix(ref, scheme) {
			return len(ref) - len(scheme)
		}
	}
	return len(ref)
}

// ResolveEventRef finds one event by local numeric ID, full clientEventId, or
// a unique clientEventId prefix with at least 8 characters after the
// "sha256:" or "local:held:" scheme.
func (db *DB) ResolveEventRef(ctx context.Context, ref string) (int64, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return 0, ErrEventNotFound
	}
	if n, err := strconv.ParseInt(strings.TrimPrefix(ref, "#"), 10, 64); err == nil {
		var id int64
		err := db.sql.QueryRowContext(ctx, `SELECT id FROM events WHERE id = ?`, n).Scan(&id)
		if err == sql.ErrNoRows {
			return 0, fmt.Errorf("%w: %s", ErrEventNotFound, ref)
		}
		if err != nil {
			return 0, fmt.Errorf("resolve event: %w", err)
		}
		return id, nil
	}
	var id int64
	err := db.sql.QueryRowContext(ctx, `SELECT id FROM events WHERE client_event_id = ?`, ref).Scan(&id)
	if err == nil {
		return id, nil
	}
	if err != sql.ErrNoRows {
		return 0, fmt.Errorf("resolve event: %w", err)
	}
	if significantRefChars(ref) < minRefPrefixChars {
		return 0, fmt.Errorf("%w: %s (a prefix needs %d+ characters after %q or %q)",
			ErrEventNotFound, ref, minRefPrefixChars, contractEventIDScheme, heldEventIDScheme)
	}
	rows, err := db.sql.QueryContext(ctx, `SELECT id FROM events WHERE substr(client_event_id, 1, ?) = ? LIMIT 2`, len(ref), ref)
	if err != nil {
		return 0, fmt.Errorf("resolve event: %w", err)
	}
	defer rows.Close()
	var found []int64
	for rows.Next() {
		var v int64
		if err := rows.Scan(&v); err != nil {
			return 0, fmt.Errorf("resolve event: %w", err)
		}
		found = append(found, v)
	}
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("resolve event: %w", err)
	}
	switch len(found) {
	case 0:
		return 0, fmt.Errorf("%w: %s", ErrEventNotFound, ref)
	case 1:
		return found[0], nil
	default:
		return 0, fmt.Errorf("%w: %s", ErrAmbiguousEventRef, ref)
	}
}

// ReviewActionInput is one requested operator transition.
type ReviewActionInput struct {
	EventID int64
	Action  string
	Reason  string
}

// ReviewTransition is an applied, audited transition.
type ReviewTransition struct {
	EventID       int64
	ClientEventID string
	Action        string
	From          string
	To            string
}

// ApplyReviewActions applies operator transitions in one transaction: either
// all apply and are audited, or none do. Allowed transitions follow the
// upload state machine (docs/IMPLEMENTATION_PLAN.md §7.1) for events in the
// outbox, plus the local held ⇄ ignored pair for events without a canonical
// ID:
//
//	requeue: failed → pending, needs_review → pending
//	ignore:  needs_review → ignored, held → ignored   (reason required)
//	restore: ignored → pending (outbox), ignored → held (held event)
//
// Nothing is deleted. Requeued events leave their old batch and go out under a
// new batchId; the event itself and its causes are never modified.
func (db *DB) ApplyReviewActions(ctx context.Context, now time.Time, inputs []ReviewActionInput) ([]ReviewTransition, error) {
	tx, err := db.sql.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin review transaction: %w", err)
	}
	defer tx.Rollback()
	out := make([]ReviewTransition, 0, len(inputs))
	for _, in := range inputs {
		tr, err := applyReviewActionTx(ctx, tx, now, in)
		if err != nil {
			return nil, err
		}
		out = append(out, tr)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit review actions: %w", err)
	}
	return out, nil
}

func applyReviewActionTx(ctx context.Context, tx *sql.Tx, now time.Time, in ReviewActionInput) (ReviewTransition, error) {
	reason := truncateUTF8(truncateMessage(strings.TrimSpace(in.Reason)), maxReviewReason)
	if in.Action == ReviewActionIgnore && reason == "" {
		return ReviewTransition{}, ErrReviewReasonRequired
	}

	var clientEventID, reviewStatus string
	var uploadState sql.NullString
	err := tx.QueryRowContext(ctx, `
		SELECT e.client_event_id, e.review_status, u.state
		FROM events e LEFT JOIN uploads u ON u.event_id = e.id
		WHERE e.id = ?`, in.EventID).Scan(&clientEventID, &reviewStatus, &uploadState)
	if err == sql.ErrNoRows {
		return ReviewTransition{}, fmt.Errorf("%w: #%d", ErrEventNotFound, in.EventID)
	}
	if err != nil {
		return ReviewTransition{}, fmt.Errorf("load event for review: %w", err)
	}
	tr := ReviewTransition{EventID: in.EventID, ClientEventID: clientEventID, Action: in.Action}
	stamp := formatUploadTime(now)

	if !uploadState.Valid {
		// Held (or held-then-ignored) events: no canonical ID, no outbox row.
		switch {
		case in.Action == ReviewActionIgnore && reviewStatus == ReviewStatusHeld:
			tr.From, tr.To = DispositionHeld, DispositionIgnored
		case in.Action == ReviewActionRestore && reviewStatus == ReviewStatusIgnored:
			tr.From, tr.To = DispositionIgnored, DispositionHeld
		case in.Action == ReviewActionRequeue && (reviewStatus == ReviewStatusHeld || reviewStatus == ReviewStatusIgnored):
			return tr, fmt.Errorf("%w: #%d is held locally and has no canonical event ID, so it cannot be uploaded; fix the hold cause and recapture, or ignore it", ErrUploadTransition, in.EventID)
		default:
			return tr, fmt.Errorf("%w: %s from %s (#%d)", ErrUploadTransition, in.Action, dispositionOf(reviewStatus, ""), in.EventID)
		}
		targetStatus := ReviewStatusIgnored
		fromStatus := ReviewStatusHeld
		if tr.To == DispositionHeld {
			targetStatus, fromStatus = ReviewStatusHeld, ReviewStatusIgnored
		}
		res, err := tx.ExecContext(ctx, `UPDATE events SET review_status = ? WHERE id = ? AND review_status = ?`,
			targetStatus, in.EventID, fromStatus)
		if err != nil {
			return tr, fmt.Errorf("update held event: %w", err)
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return tr, fmt.Errorf("%w: #%d changed concurrently", ErrUploadTransition, in.EventID)
		}
	} else {
		from := uploadState.String
		var to string
		switch {
		case in.Action == ReviewActionRequeue && (from == UploadStateFailed || from == UploadStateNeedsReview):
			to = UploadStatePending
		case in.Action == ReviewActionIgnore && from == UploadStateNeedsReview:
			to = UploadStateIgnored
		case in.Action == ReviewActionRestore && from == UploadStateIgnored:
			to = UploadStatePending
		case in.Action == ReviewActionIgnore && from == UploadStateFailed:
			return tr, fmt.Errorf("%w: ignore from failed (#%d); the upload state machine only allows requeue from failed", ErrUploadTransition, in.EventID)
		default:
			return tr, fmt.Errorf("%w: %s from %s (#%d)", ErrUploadTransition, in.Action, from, in.EventID)
		}
		tr.From, tr.To = from, to
		var res sql.Result
		if to == UploadStatePending {
			res, err = tx.ExecContext(ctx, `
				UPDATE uploads
				SET state = ?, batch_id = NULL, batch_position = NULL, next_attempt_at = ?, updated_at = ?
				WHERE event_id = ? AND state = ?`, to, stamp, stamp, in.EventID, from)
		} else {
			res, err = tx.ExecContext(ctx, `UPDATE uploads SET state = ?, updated_at = ? WHERE event_id = ? AND state = ?`,
				to, stamp, in.EventID, from)
		}
		if err != nil {
			return tr, fmt.Errorf("transition upload: %w", err)
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return tr, fmt.Errorf("%w: #%d changed concurrently", ErrUploadTransition, in.EventID)
		}
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO review_actions(event_id, client_event_id, action, from_state, to_state, reason, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)`,
		in.EventID, clientEventID, in.Action, tr.From, tr.To, reason, stamp); err != nil {
		return tr, fmt.Errorf("audit review action: %w", err)
	}
	return tr, nil
}

func dispositionOf(reviewStatus, uploadState string) string {
	switch reviewStatus {
	case ReviewStatusHeld:
		return DispositionHeld
	case ReviewStatusIgnored:
		return DispositionIgnored
	}
	if uploadState == "" {
		return DispositionUnqueued
	}
	return uploadState
}

// eventIDsInUploadState lists outbox event IDs in one state.
func eventIDsInUploadState(ctx context.Context, q queryer, state string) ([]int64, error) {
	rows, err := q.QueryContext(ctx, `SELECT event_id FROM uploads WHERE state = ? ORDER BY event_id`, state)
	if err != nil {
		return nil, fmt.Errorf("list uploads: %w", err)
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan upload: %w", err)
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// ReviewChangeToken returns a cheap fingerprint of everything review hints
// depend on: captured events, outbox state changes, and operator actions. It
// changes whenever an event is added or pruned, an upload changes state, or
// a review action is recorded, so callers can cache derived hint counts.
func (db *DB) ReviewChangeToken(ctx context.Context) (string, error) {
	var evMax, evCount, actMax, upCount int64
	var upUpdated string
	if err := db.sql.QueryRowContext(ctx, `
		SELECT
			(SELECT COALESCE(MAX(id), 0) FROM events),
			(SELECT COUNT(*) FROM events),
			(SELECT COALESCE(MAX(id), 0) FROM review_actions),
			(SELECT COALESCE(MAX(updated_at), '') FROM uploads),
			(SELECT COUNT(*) FROM uploads)
	`).Scan(&evMax, &evCount, &actMax, &upUpdated, &upCount); err != nil {
		return "", fmt.Errorf("review change token: %w", err)
	}
	return fmt.Sprintf("%d/%d/%d/%s/%d", evMax, evCount, actMax, upUpdated, upCount), nil
}
