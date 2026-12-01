package storage

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// FileState is the persisted read position for a combat-log file generation.
type FileState struct {
	Path            string
	FileIdentity    string
	Generation      int64
	ByteOffset      int64
	PartialLine     string
	ParserStateJSON string
	// LineNumber is the parser's line counter at ByteOffset. It is persisted
	// so line-derived local IDs stay stable when capture resumes.
	LineNumber int
	// HeadFingerprint is the SHA-256 of the file's first 4096 bytes, or empty
	// while the file is shorter than that. It detects in-place rewrites on
	// restart.
	HeadFingerprint string
}

// GetLatestFileState returns the most recently committed file state, or nil
// when nothing has been captured yet. Status uses it to report the log that
// capture is currently following.
func (db *DB) GetLatestFileState(ctx context.Context) (*FileState, error) {
	row := db.sql.QueryRowContext(ctx, `
		SELECT path, file_identity, generation, byte_offset, partial_line, parser_state_json, line_number, head_fingerprint
		FROM files
		ORDER BY julianday(updated_at) DESC, id DESC
		LIMIT 1
	`)
	var state FileState
	if err := row.Scan(
		&state.Path,
		&state.FileIdentity,
		&state.Generation,
		&state.ByteOffset,
		&state.PartialLine,
		&state.ParserStateJSON,
		&state.LineNumber,
		&state.HeadFingerprint,
	); err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, fmt.Errorf("get latest file state: %w", err)
	}
	return &state, nil
}

// CommitInput atomically persists runs, events, causes, and the file offset derived from those bytes.
type CommitInput struct {
	Run    RunInput
	Runs   []RunInput
	Events []EventInput
	File   FileState
	// UntrackedDeaths counts deaths of untracked party members per
	// client_run_id. Only the count is stored, never who died.
	UntrackedDeaths map[string]int
}

// Commit persists runs, events, causes, and the file offset in a single transaction.
// Offset advancement and event persistence succeed or fail together.
func (db *DB) Commit(ctx context.Context, input CommitInput) error {
	tx, err := db.sql.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin commit transaction: %w", err)
	}
	if err := commitTx(ctx, tx, input); err != nil {
		if rbErr := tx.Rollback(); rbErr != nil {
			return fmt.Errorf("%w (rollback failed: %v)", err, rbErr)
		}
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit transaction: %w", err)
	}
	return nil
}

// CommitUncommitted writes input inside an open transaction without committing.
// It exists for crash-before-ack tests that need to roll back a partial write.
func (db *DB) CommitUncommitted(ctx context.Context, tx *sql.Tx, input CommitInput) error {
	return commitTx(ctx, tx, input)
}

// BeginTx starts a database transaction.
func (db *DB) BeginTx(ctx context.Context) (*sql.Tx, error) {
	return db.sql.BeginTx(ctx, nil)
}

// GetFileState returns the latest committed file state for path and identity.
func (db *DB) GetFileState(ctx context.Context, path, fileIdentity string) (*FileState, error) {
	row := db.sql.QueryRowContext(ctx, `
		SELECT path, file_identity, generation, byte_offset, partial_line, parser_state_json, line_number, head_fingerprint
		FROM files
		WHERE path = ? AND file_identity = ?
		ORDER BY generation DESC
		LIMIT 1
	`, path, fileIdentity)

	var state FileState
	if err := row.Scan(
		&state.Path,
		&state.FileIdentity,
		&state.Generation,
		&state.ByteOffset,
		&state.PartialLine,
		&state.ParserStateJSON,
		&state.LineNumber,
		&state.HeadFingerprint,
	); err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, fmt.Errorf("get file state: %w", err)
	}
	return &state, nil
}

func commitTx(ctx context.Context, tx *sql.Tx, input CommitInput) error {
	runIDs := make(map[string]int64)

	upsert := func(run RunInput) error {
		if run.ClientRunID == "" {
			return nil
		}
		id, err := upsertRunTx(ctx, tx, run)
		if err != nil {
			return err
		}
		runIDs[run.ClientRunID] = id
		return nil
	}
	if err := upsert(input.Run); err != nil {
		return err
	}
	for _, run := range input.Runs {
		if err := upsert(run); err != nil {
			return err
		}
	}

	for _, event := range input.Events {
		key := event.ClientRunID
		if key == "" {
			key = input.Run.ClientRunID
		}
		if key == "" {
			return fmt.Errorf("commit events: run client_run_id required")
		}
		runID, ok := runIDs[key]
		if !ok {
			return fmt.Errorf("commit events: unknown run %q", key)
		}
		if _, _, err := insertEventTx(ctx, tx, runID, event); err != nil {
			return err
		}
	}

	for clientRunID, n := range input.UntrackedDeaths {
		if n <= 0 {
			continue
		}
		runID, ok := runIDs[clientRunID]
		if !ok {
			return fmt.Errorf("commit untracked deaths: unknown run %q", clientRunID)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE runs SET untracked_deaths = untracked_deaths + ? WHERE id = ?`, n, runID); err != nil {
			return fmt.Errorf("count untracked deaths: %w", err)
		}
	}

	if err := upsertFileStateTx(ctx, tx, input.File); err != nil {
		return err
	}
	return nil
}

func upsertFileStateTx(ctx context.Context, tx *sql.Tx, state FileState) error {
	if state.ParserStateJSON == "" {
		state.ParserStateJSON = "{}"
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	_, err := tx.ExecContext(ctx, `
		INSERT INTO files(
			path, file_identity, generation, byte_offset, partial_line, parser_state_json, updated_at, line_number, head_fingerprint
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(path, file_identity, generation) DO UPDATE SET
			byte_offset = excluded.byte_offset,
			partial_line = excluded.partial_line,
			parser_state_json = excluded.parser_state_json,
			updated_at = excluded.updated_at,
			line_number = excluded.line_number,
			head_fingerprint = excluded.head_fingerprint
	`,
		state.Path,
		state.FileIdentity,
		state.Generation,
		state.ByteOffset,
		state.PartialLine,
		state.ParserStateJSON,
		now,
		state.LineNumber,
		state.HeadFingerprint,
	)
	if err != nil {
		return fmt.Errorf("upsert file state: %w", err)
	}
	return nil
}
