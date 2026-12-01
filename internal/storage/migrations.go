package storage

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// currentSchemaVersion is the newest local schema this build understands.
const currentSchemaVersion = 4

// migration upgrades the schema from version-1 to version inside one transaction.
type migration struct {
	version int
	apply   func(ctx context.Context, tx *sql.Tx, now time.Time) error
}

var migrations = []migration{
	{version: 1, apply: execStatements(v1Statements)},
	{version: 2, apply: migrateV2UploadOutbox},
	{version: 3, apply: execStatements(v3Statements)},
	{version: 4, apply: execStatements(v4Statements)},
}

// v4Statements persist the combat-log head fingerprint with the file offset,
// so a log rewritten in place while the companion was stopped is detected on
// restart (empty until the head window has been filled once).
var v4Statements = []string{
	`ALTER TABLE files ADD COLUMN head_fingerprint TEXT NOT NULL DEFAULT ''`,
}

// v3Statements add Phase 5 local review:
//   - review_actions is the audit log of every operator transition (requeue,
//     ignore, restore). Rows are only ever inserted.
//   - files.line_number persists the parser line counter, so position-based
//     held-event IDs (used when a death has no timestamp) stay stable on resume.
//   - runs.untracked_deaths counts deaths of untracked party members per run
//     without storing who died (no GUIDs, names, or realms).
var v3Statements = []string{
	`ALTER TABLE files ADD COLUMN line_number INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE runs ADD COLUMN untracked_deaths INTEGER NOT NULL DEFAULT 0`,
	`CREATE TABLE review_actions (
		id INTEGER PRIMARY KEY,
		event_id INTEGER NOT NULL REFERENCES events(id),
		client_event_id TEXT NOT NULL,
		action TEXT NOT NULL CHECK (action IN ('requeue', 'ignore', 'restore')),
		from_state TEXT NOT NULL,
		to_state TEXT NOT NULL,
		reason TEXT NOT NULL DEFAULT '',
		created_at TEXT NOT NULL
	)`,
	`CREATE INDEX review_actions_event ON review_actions(event_id, id)`,
}

// v1Statements is the Phase 2 capture schema. Statements are idempotent so a
// database created before versioned migrations still upgrades cleanly.
var v1Statements = []string{
	`CREATE TABLE IF NOT EXISTS files (
		id INTEGER PRIMARY KEY,
		path TEXT NOT NULL,
		file_identity TEXT NOT NULL,
		generation INTEGER NOT NULL DEFAULT 0,
		byte_offset INTEGER NOT NULL DEFAULT 0,
		partial_line TEXT NOT NULL DEFAULT '',
		parser_state_json TEXT NOT NULL DEFAULT '{}',
		updated_at TEXT NOT NULL,
		UNIQUE(path, file_identity, generation)
	)`,
	`CREATE TABLE IF NOT EXISTS runs (
		id INTEGER PRIMARY KEY,
		client_run_id TEXT NOT NULL UNIQUE,
		challenge_mode_start_instant TEXT NOT NULL,
		challenge_map_id INTEGER NOT NULL,
		keystone_level INTEGER NOT NULL,
		status TEXT NOT NULL,
		metadata_json TEXT NOT NULL DEFAULT '{}',
		started_at TEXT NOT NULL,
		ended_at TEXT
	)`,
	`CREATE TABLE IF NOT EXISTS events (
		id INTEGER PRIMARY KEY,
		client_event_id TEXT NOT NULL UNIQUE,
		run_id INTEGER NOT NULL REFERENCES runs(id),
		character_guid TEXT NOT NULL,
		death_instant TEXT NOT NULL,
		ordinal INTEGER NOT NULL,
		hold_reason TEXT NOT NULL DEFAULT '',
		review_status TEXT NOT NULL DEFAULT 'pending',
		category TEXT NOT NULL DEFAULT '',
		confidence TEXT NOT NULL DEFAULT '',
		payload_json TEXT NOT NULL DEFAULT '{}',
		created_at TEXT NOT NULL,
		UNIQUE(run_id, character_guid, death_instant, ordinal)
	)`,
	`CREATE TABLE IF NOT EXISTS event_causes (
		id INTEGER PRIMARY KEY,
		event_id INTEGER NOT NULL REFERENCES events(id) ON DELETE CASCADE,
		rank INTEGER NOT NULL,
		source_type TEXT NOT NULL,
		spell_id INTEGER,
		creature_id INTEGER,
		environmental_type TEXT NOT NULL DEFAULT '',
		amount INTEGER NOT NULL DEFAULT 0,
		overkill INTEGER NOT NULL DEFAULT 0,
		player_origin INTEGER NOT NULL DEFAULT 0,
		confidence TEXT NOT NULL,
		UNIQUE(event_id, rank)
	)`,
	`CREATE TABLE IF NOT EXISTS settings (
		key TEXT PRIMARY KEY,
		value TEXT NOT NULL,
		updated_at TEXT NOT NULL
	)`,
}

// v2Statements add the Phase 4 upload outbox. Encounter context is persisted
// on events because it is part of the server's immutable event fingerprint.
var v2Statements = []string{
	`ALTER TABLE events ADD COLUMN encounter_id INTEGER`,
	`ALTER TABLE events ADD COLUMN encounter_known INTEGER NOT NULL DEFAULT 0`,
	`CREATE TABLE upload_batches (
		batch_id TEXT PRIMARY KEY,
		body TEXT NOT NULL,
		event_count INTEGER NOT NULL,
		state TEXT NOT NULL CHECK (state IN ('open', 'acknowledged', 'failed')),
		attempts INTEGER NOT NULL DEFAULT 0,
		next_attempt_at TEXT NOT NULL,
		last_attempt_at TEXT,
		last_http_status INTEGER NOT NULL DEFAULT 0,
		last_error_code TEXT NOT NULL DEFAULT '',
		lease_token TEXT NOT NULL DEFAULT '',
		created_at TEXT NOT NULL,
		completed_at TEXT
	)`,
	`CREATE TABLE uploads (
		event_id INTEGER PRIMARY KEY REFERENCES events(id),
		client_event_id TEXT NOT NULL UNIQUE,
		state TEXT NOT NULL CHECK (state IN ('pending', 'uploading', 'uploaded', 'failed', 'needs_review', 'ignored')),
		batch_id TEXT REFERENCES upload_batches(batch_id),
		batch_position INTEGER,
		attempts INTEGER NOT NULL DEFAULT 0,
		next_attempt_at TEXT NOT NULL,
		lease_expires_at TEXT,
		last_attempt_at TEXT,
		last_http_status INTEGER NOT NULL DEFAULT 0,
		last_error_code TEXT NOT NULL DEFAULT '',
		last_error_message TEXT NOT NULL DEFAULT '',
		outcome TEXT NOT NULL DEFAULT '',
		outcome_code TEXT NOT NULL DEFAULT '',
		server_event_id TEXT NOT NULL DEFAULT '',
		created_at TEXT NOT NULL,
		updated_at TEXT NOT NULL,
		uploaded_at TEXT
	)`,
	`CREATE INDEX uploads_state_due ON uploads(state, next_attempt_at)`,
	`CREATE INDEX uploads_batch ON uploads(batch_id, batch_position)`,
	`CREATE INDEX upload_batches_state ON upload_batches(state, created_at)`,
}

func migrateV2UploadOutbox(ctx context.Context, tx *sql.Tx, now time.Time) error {
	if err := execStatements(v2Statements)(ctx, tx, now); err != nil {
		return err
	}
	// Events captured before v2 have no persisted encounter context. Sending
	// them with a guessed encounter would freeze a wrong immutable fingerprint
	// on the server, so they wait for local review instead.
	stamp := formatUploadTime(now)
	_, err := tx.ExecContext(ctx, `
		INSERT INTO uploads(
			event_id, client_event_id, state, next_attempt_at,
			last_error_code, last_error_message, created_at, updated_at
		)
		SELECT id, client_event_id, ?, ?, ?, ?, ?, ?
		FROM events
		WHERE review_status = ? AND client_event_id LIKE 'sha256:%'
	`,
		UploadStateNeedsReview, stamp,
		LocalCodeEncounterUnknown, "captured before encounter context was persisted; rescan the combat log to upload",
		stamp, stamp,
		ReviewStatusPending,
	)
	if err != nil {
		return fmt.Errorf("backfill upload outbox: %w", err)
	}
	return nil
}

func execStatements(statements []string) func(ctx context.Context, tx *sql.Tx, now time.Time) error {
	return func(ctx context.Context, tx *sql.Tx, _ time.Time) error {
		for _, stmt := range statements {
			if _, err := tx.ExecContext(ctx, stmt); err != nil {
				return fmt.Errorf("apply migration statement: %w", err)
			}
		}
		return nil
	}
}

func migrate(ctx context.Context, db *sql.DB) error {
	if _, err := db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version INTEGER PRIMARY KEY,
		applied_at TEXT NOT NULL
	)`); err != nil {
		return fmt.Errorf("create schema_migrations: %w", err)
	}

	var version int
	err := db.QueryRowContext(ctx, `SELECT COALESCE(MAX(version), 0) FROM schema_migrations`).Scan(&version)
	if err != nil {
		return fmt.Errorf("read schema version: %w", err)
	}
	if version > currentSchemaVersion {
		return fmt.Errorf("database schema version %d is newer than supported %d", version, currentSchemaVersion)
	}

	for _, m := range migrations {
		if m.version <= version {
			continue
		}
		if err := applyMigration(ctx, db, m); err != nil {
			return err
		}
	}
	return nil
}

func applyMigration(ctx context.Context, db *sql.DB, m migration) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin migration %d: %w", m.version, err)
	}
	// Another process may have applied this migration between migrate's
	// unlocked version read and this write lock (_txlock=immediate). The
	// statements are not idempotent (ALTER TABLE ADD COLUMN), so re-check.
	var current int
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(version), 0) FROM schema_migrations`).Scan(&current); err != nil {
		tx.Rollback()
		return fmt.Errorf("re-read schema version for migration %d: %w", m.version, err)
	}
	if current >= m.version {
		tx.Rollback()
		return nil
	}
	now := time.Now().UTC()
	if err := m.apply(ctx, tx, now); err != nil {
		tx.Rollback()
		return fmt.Errorf("migration %d: %w", m.version, err)
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO schema_migrations(version, applied_at) VALUES (?, ?)`,
		m.version, now.Format(time.RFC3339Nano),
	); err != nil {
		tx.Rollback()
		return fmt.Errorf("record schema version %d: %w", m.version, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit migration %d: %w", m.version, err)
	}
	return nil
}

// SchemaVersion returns the highest applied migration (for diagnostics).
func (db *DB) SchemaVersion(ctx context.Context) (int, error) {
	var v int
	if err := db.sql.QueryRowContext(ctx, `SELECT COALESCE(MAX(version), 0) FROM schema_migrations`).Scan(&v); err != nil {
		return 0, fmt.Errorf("schema version: %w", err)
	}
	return v, nil
}
