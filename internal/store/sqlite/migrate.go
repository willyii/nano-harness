package sqlite

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/WillYii/nano-harness/internal/store"
)

type migration struct {
	version int
	sql     string
}

var migrations = []migration{
	{
		version: 1,
		sql: `
CREATE TABLE sessions (
    id         TEXT PRIMARY KEY,
    title      TEXT NOT NULL DEFAULT '',
    workdir    TEXT NOT NULL DEFAULT '',
    model      TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);
CREATE INDEX idx_sessions_updated_at ON sessions(updated_at DESC);

CREATE TABLE runs (
    id             TEXT PRIMARY KEY,
    session_id     TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    model          TEXT NOT NULL DEFAULT '',
    system_prompt  TEXT NOT NULL DEFAULT '',
    tools_json     TEXT NOT NULL DEFAULT '[]',
    temperature    REAL,
    max_tokens     INTEGER NOT NULL DEFAULT 0,
    stop_reason    TEXT NOT NULL DEFAULT '',
    error          TEXT NOT NULL DEFAULT '',
    steps          INTEGER NOT NULL DEFAULT 0,
    input_tokens   INTEGER NOT NULL DEFAULT 0,
    output_tokens  INTEGER NOT NULL DEFAULT 0,
    thought_tokens INTEGER NOT NULL DEFAULT 0,
    total_tokens   INTEGER NOT NULL DEFAULT 0,
    started_at     TEXT NOT NULL,
    finished_at    TEXT
);
CREATE INDEX idx_runs_session_started ON runs(session_id, started_at);

CREATE TABLE messages (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    run_id     TEXT REFERENCES runs(id) ON DELETE SET NULL,
    parent_id  INTEGER REFERENCES messages(id) ON DELETE SET NULL,
    seq        INTEGER NOT NULL,
    role       TEXT NOT NULL,
    parts_json TEXT NOT NULL,
    created_at TEXT NOT NULL,
    UNIQUE(session_id, seq)
);
CREATE INDEX idx_messages_session_seq ON messages(session_id, seq);

CREATE TABLE events (
    id           INTEGER PRIMARY KEY AUTOINCREMENT,
    session_id   TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    run_id       TEXT NOT NULL REFERENCES runs(id) ON DELETE CASCADE,
    seq          INTEGER NOT NULL,
    step         INTEGER NOT NULL,
    type         TEXT NOT NULL,
    timestamp    TEXT NOT NULL,
    payload_json TEXT NOT NULL DEFAULT '{}',
    UNIQUE(run_id, seq)
);
CREATE INDEX idx_events_session_id ON events(session_id, id);
CREATE INDEX idx_events_run_seq ON events(run_id, seq);
`,
	},
	{
		version: 2,
		sql: `
CREATE TABLE compactions (
    id                   INTEGER PRIMARY KEY AUTOINCREMENT,
    session_id           TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    parent_compaction_id INTEGER REFERENCES compactions(id) ON DELETE SET NULL,
    through_message_id   INTEGER NOT NULL REFERENCES messages(id) ON DELETE CASCADE,
    strategy             TEXT NOT NULL,
    summary_text         TEXT NOT NULL DEFAULT '',
    model                TEXT NOT NULL DEFAULT '',
    metadata_json        TEXT NOT NULL DEFAULT '{}',
    tokens_before        INTEGER NOT NULL DEFAULT 0,
    tokens_after         INTEGER NOT NULL DEFAULT 0,
    created_at           TEXT NOT NULL
);
CREATE INDEX idx_compactions_session_id ON compactions(session_id, id DESC);
CREATE INDEX idx_compactions_session_through ON compactions(session_id, through_message_id);
`,
	},
}

func latestSchemaVersion() int {
	if len(migrations) == 0 {
		return 0
	}
	return migrations[len(migrations)-1].version
}

func migrate(ctx context.Context, db *sql.DB) error {
	latest := latestSchemaVersion()

	var version int
	if err := db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return fmt.Errorf("sqlite: read user_version: %w", err)
	}
	if version > latest {
		return fmt.Errorf("%w: database version %d is newer than supported version %d", store.ErrUnsupportedSchema, version, latest)
	}
	if version == latest {
		return nil
	}

	conn, err := db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("sqlite: acquire connection for migration: %w", err)
	}
	defer func() { _ = conn.Close() }()

	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return fmt.Errorf("sqlite: begin migration transaction: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.Background(), "ROLLBACK")
		}
	}()

	if err := conn.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return fmt.Errorf("sqlite: re-read user_version: %w", err)
	}
	if version > latest {
		return fmt.Errorf("%w: database version %d is newer than supported version %d", store.ErrUnsupportedSchema, version, latest)
	}

	for _, m := range migrations {
		if m.version <= version {
			continue
		}
		if _, err := conn.ExecContext(ctx, m.sql); err != nil {
			return fmt.Errorf("sqlite: apply migration v%d: %w", m.version, err)
		}
		if _, err := conn.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", m.version)); err != nil {
			return fmt.Errorf("sqlite: update user_version to %d: %w", m.version, err)
		}
	}

	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return fmt.Errorf("sqlite: commit migration transaction: %w", err)
	}
	committed = true
	return nil
}
