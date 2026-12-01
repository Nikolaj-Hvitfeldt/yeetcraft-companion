package storage

import (
	"context"
	"fmt"
	"time"
)

// PruneResult counts what PruneAcknowledged removed.
type PruneResult struct {
	Events  int64
	Batches int64
	Runs    int64
}

// PruneAcknowledged deletes local history the server has already
// acknowledged and that is older than before (Phase 6 retention, plan §7.4):
//
//   - events whose upload is `uploaded` (server `accepted` or `duplicate`)
//     with uploaded_at before the cutoff, with their causes, outbox row, and
//     review audit rows;
//   - acknowledged or failed batch bodies completed before the cutoff that no
//     remaining outbox row references;
//   - completed or abandoned runs that ended before the cutoff and no longer
//     have events.
//
// Nothing that still needs delivery or a person is touched: pending,
// uploading, needs_review, failed, ignored, and held events stay, and so does
// the active run. A pruned death that is read again (for example from a
// copied log) is captured as new and the server answers `duplicate`, so
// pruning can never double-count.
func (db *DB) PruneAcknowledged(ctx context.Context, before time.Time) (PruneResult, error) {
	var result PruneResult
	cutoff := formatUploadTime(before)

	tx, err := db.sql.BeginTx(ctx, nil)
	if err != nil {
		return result, fmt.Errorf("begin prune transaction: %w", err)
	}
	defer tx.Rollback()

	const doomed = `SELECT event_id FROM uploads WHERE state = 'uploaded' AND uploaded_at IS NOT NULL AND uploaded_at < ?`
	if _, err := tx.ExecContext(ctx, `DELETE FROM review_actions WHERE event_id IN (`+doomed+`)`, cutoff); err != nil {
		return result, fmt.Errorf("prune review actions: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `CREATE TEMP TABLE IF NOT EXISTS prune_events (id INTEGER PRIMARY KEY)`); err != nil {
		return result, fmt.Errorf("prune scratch table: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM prune_events`); err != nil {
		return result, fmt.Errorf("prune scratch table: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO prune_events (id) `+doomed, cutoff); err != nil {
		return result, fmt.Errorf("select events to prune: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM uploads WHERE event_id IN (SELECT id FROM prune_events)`); err != nil {
		return result, fmt.Errorf("prune uploads: %w", err)
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM events WHERE id IN (SELECT id FROM prune_events)`)
	if err != nil {
		return result, fmt.Errorf("prune events: %w", err)
	}
	result.Events, _ = res.RowsAffected()
	if _, err := tx.ExecContext(ctx, `DELETE FROM prune_events`); err != nil {
		return result, fmt.Errorf("prune scratch table: %w", err)
	}

	res, err = tx.ExecContext(ctx, `
		DELETE FROM upload_batches
		WHERE state IN (?, ?) AND completed_at IS NOT NULL AND completed_at < ?
		  AND NOT EXISTS (SELECT 1 FROM uploads u WHERE u.batch_id = upload_batches.batch_id)
	`, BatchStateAcknowledged, BatchStateFailed, cutoff)
	if err != nil {
		return result, fmt.Errorf("prune batches: %w", err)
	}
	result.Batches, _ = res.RowsAffected()

	// ended_at is RFC 3339 with variable fractional digits, which does not
	// sort as text, so the cutoff is applied in Go.
	rows, err := tx.QueryContext(ctx, `
		SELECT r.id, r.ended_at FROM runs r
		WHERE r.status IN (?, ?) AND r.ended_at IS NOT NULL
		  AND NOT EXISTS (SELECT 1 FROM events e WHERE e.run_id = r.id)
	`, RunStatusCompleted, RunStatusAbandoned)
	if err != nil {
		return result, fmt.Errorf("select runs to prune: %w", err)
	}
	var runIDs []int64
	for rows.Next() {
		var id int64
		var ended string
		if err := rows.Scan(&id, &ended); err != nil {
			rows.Close()
			return result, fmt.Errorf("scan run: %w", err)
		}
		if t, err := time.Parse(time.RFC3339Nano, ended); err == nil && t.Before(before) {
			runIDs = append(runIDs, id)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return result, fmt.Errorf("iterate runs: %w", err)
	}
	for _, id := range runIDs {
		if _, err := tx.ExecContext(ctx, `DELETE FROM runs WHERE id = ?`, id); err != nil {
			return result, fmt.Errorf("prune run: %w", err)
		}
		result.Runs++
	}

	if err := tx.Commit(); err != nil {
		return result, fmt.Errorf("commit prune: %w", err)
	}
	return result, nil
}
