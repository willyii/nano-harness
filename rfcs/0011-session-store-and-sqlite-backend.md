# RFC-0011: Session Store Interface & SQLite Backend

- **Status**: Implemented
- **Author**: WillYii / Antigravity
- **Created**: 2026-12-25
- **Updated**: 2026-12-25
- **Depends on**: [RFC-0006](./0006-conversation-sessions-and-resume.md)
- **Supersedes / Superseded by**: Split from [RFC-0007](./0007-session-storage-and-database.md) (Part 1 of 2; see [RFC-0012](./0012-session-cli-management-and-jsonl-interop.md) for CLI management & JSONL interop)

## 1. Summary

This RFC introduces a clean `internal/store` persistence abstraction and a zero-CGO SQLite backend (`internal/store/sqlite` using `github.com/ncruces/go-sqlite3` via stdlib `database/sql`) for `nano-harness`. It replaces O(N²) JSONL `model_request` snapshot duplication with normalized relational tables (`sessions`, `runs`, `messages`, `events`) while preserving 100% lossless prompt observability, keeping `internal/loop` and `internal/provider` untouched, and maintaining full backwards compatibility with `RFC-0006` `.jsonl` file paths via dual-mode `--session <id-or-path>`.

## 2. Problem & Goals

- **Eliminate O(N²) storage & scan overhead**: Store each `provider.Message` once and each run's `system_prompt` / `tools` once, while still reconstructing exact `provider.Request` snapshots per step.
- **Clean storage boundary**: Decouple persistence behind `internal/store` interfaces so `internal/loop` and `internal/provider` remain database-agnostic and the SQLite driver is isolated in `internal/store/sqlite`.
- **Zero-CGO local durability**: Persist sessions in `~/.nano-harness/sessions.db` (overridable via `NANO_HARNESS_DB` or `--db`) using SQLite WAL mode and versioned SQL migrations (`PRAGMA user_version`).
- **Future-ready without over-engineering**: Reserve `messages.parent_id` and `events.payload_json.message_ids` so `RFC-0008` (compaction) and `RFC-0009` (branching) can layer on via future migrations without rewriting existing rows.
- **Backwards-compatible CLI**: Support `--session <id>` against SQLite while preserving existing `--session path/to/file.jsonl` behavior from `RFC-0006`.

## 3. Non-Goals

- **No `sessions` management subcommands (`list`, `show`, `delete`) or JSONL `export` / `import` CLI commands** — deferred to [RFC-0012](./0012-session-cli-management-and-jsonl-interop.md).
- **No context compaction or summarization** — deferred to [RFC-0008](./0008-context-compaction-and-summarization.md).
- **No conversation branching, rewind, or time-travel editing** — deferred to [RFC-0009](./0009-branching-and-time-travel-editing.md).
- **No changes to `internal/loop` or `internal/provider` public contracts** — `RunWriter.Record(loop.Event)` implements `loop.EventHandler` directly.
- **No ORM, query builder, or remote/multi-host database** — plain SQL via `database/sql` and local SQLite only.

## 4. Proposed Design

### Package Layout

```text
internal/
├── config/
│   └── config.go          # add DBPath (NANO_HARNESS_DB, default ~/.nano-harness/sessions.db)
├── store/
│   ├── store.go           # Store, RunWriter, Session, Run, EventRecord, ListOptions, sentinel errors
│   └── sqlite/
│       ├── driver.go      # isolated ncruces/go-sqlite3 import + Open/DSN/PRAGMA setup
│       ├── migrate.go     # PRAGMA user_version ordered SQL migrations
│       ├── sqlite.go      # SQLite Store + RunWriter implementation
│       └── sqlite_test.go # unit, concurrency (-race), crash-recovery, migration tests
└── trace/                 # unchanged RFC-0005/0006 JSONL writer & loader
```

*(Dependency rule: `internal/store` imports only Go stdlib, `internal/loop`, and `internal/provider`. Only `internal/store/sqlite` imports `github.com/ncruces/go-sqlite3`.)*

### Core Interfaces (`internal/store/store.go`)

```go
package store

import (
	"context"
	"errors"
	"io"
	"time"

	"github.com/WillYii/nano-harness/internal/loop"
	"github.com/WillYii/nano-harness/internal/provider"
)

var (
	ErrSessionNotFound   = errors.New("store: session not found")
	ErrSessionExists     = errors.New("store: session already exists")
	ErrRunNotFound       = errors.New("store: run not found")
	ErrUnsupportedSchema = errors.New("store: unsupported database schema version")
)

type Session struct {
	ID        string
	Title     string
	WorkDir   string
	Model     string
	CreatedAt time.Time
	UpdatedAt time.Time
	RunCount  int
}

type Run struct {
	ID           string
	SessionID    string
	Model        string
	SystemPrompt string
	Tools        []provider.ToolDefinition
	Temperature  *float64
	MaxTokens    int
	StopReason   loop.StopReason
	Error        string
	Steps        int
	Usage        provider.Usage
	StartedAt    time.Time
	FinishedAt   *time.Time
}

// EventRecord mirrors trace.Record so events can be exported losslessly to RFC-0005 JSONL.
type EventRecord struct {
	SessionID  string
	RunID      string
	Seq        int
	Timestamp  time.Time
	Step       int
	Type       loop.EventType
	Request    *provider.Request
	Response   *provider.Response
	ToolCall   *provider.ToolCall
	ToolResult *provider.ToolResult
	StopReason loop.StopReason
	Error      string
}

type ListOptions struct {
	Limit   int
	Offset  int
	WorkDir string
}

type Store interface {
	io.Closer
	CreateSession(ctx context.Context, s Session) (Session, error)
	GetSession(ctx context.Context, id string) (Session, error)
	ListSessions(ctx context.Context, opts ListOptions) ([]Session, error)
	DeleteSession(ctx context.Context, id string) error

	// LoadHistory returns the active conversation history for a session, applying
	// crash-safe tail rollback if the last run stopped mid-tool execution.
	LoadHistory(ctx context.Context, sessionID string) ([]provider.Message, error)

	// BeginRun opens a RunWriter for recording a single Runner.Run execution.
	// initialMessages are any newly appended user message(s) not yet persisted in the session.
	BeginRun(ctx context.Context, sessionID string, run Run, initialMessages []provider.Message) (RunWriter, error)

	ListRuns(ctx context.Context, sessionID string) ([]Run, error)
	ListEvents(ctx context.Context, sessionID string, runID string) ([]EventRecord, error)
}

type RunWriter interface {
	RunID() string
	Record(ev loop.Event) // implements loop.EventHandler; mutex-safe, retains first error
	Err() error
	Finish(ctx context.Context, res loop.Result, runErr error) error
}
```

### SQLite Schema (`user_version = 1`)

Connections enable `PRAGMA journal_mode=WAL`, `PRAGMA foreign_keys=ON`, `PRAGMA busy_timeout=5000`, and `PRAGMA synchronous=NORMAL`. All timestamps are stored as `RFC3339Nano` UTC strings.

```sql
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
```

### Behavior & Data Flow

1. **Migrations**: On `sqlite.Open(path)`, create parent directories if needed, open the DB, read `PRAGMA user_version`, reject `version > latest` with `store.ErrUnsupportedSchema`, and apply pending migrations inside `BEGIN IMMEDIATE ... COMMIT`.
2. **O(N) Recording & Lossless Reconstruction**:
   - `BeginRun` inserts the `runs` row and persists any new `initialMessages` (e.g., the new `RoleUser` prompt) into `messages` with sequential `seq` and linear `parent_id` pointing to the previous tail message.
   - On `EventModelRequest`: captures `system_prompt` / `tools_json` / `temperature` / `max_tokens` onto the `runs` row if not yet set, and records the `events` row with `payload_json = {"model": "...", "message_ids": [1, 2, ...]}` (mapping the request's messages to their persisted `messages.id`s instead of duplicating message bodies).
   - On `EventModelResponse`: persists `ev.Response.Message` as a single `messages` row (`parts_json` preserves `PartThought`, base64 `ThoughtSignature`, `ToolCall`, `ToolResult`), and records `events` with `{"message_id": <id>, "stop_reason": "...", "usage": {...}, "model": "..."}`.
   - On `EventToolCallResult`: buffers tool results for the current step; once all tool calls for the step complete (or on `EventTurnStarted` / `Finish` if complete), persists the single `RoleTool` message (`provider.NewToolResultMessage(...)`) into `messages`, while still logging each `tool_call_start` and `tool_call_result` event individually in `events`.
   - On `Finish`: updates `runs` (`stop_reason`, `error`, `steps`, token totals, `finished_at`) and `sessions.updated_at`.
   - `ListEvents` reconstructs exact `provider.Request` and `provider.Response` structs by joining `events` with `runs` and `messages` (ready for `RFC-0012` JSONL export).
3. **Crash-Safe `LoadHistory`**:
   - Loads `messages` for `session_id` ordered by `seq ASC`, deep-cloning `Parts`.
   - If the trailing message is `RoleAssistant` with `len(msg.ToolCalls()) > 0` (process crashed or was canceled mid-tool execution before the matching `RoleTool` message was written), omits that trailing `RoleAssistant` message so no dangling unanswered tool call is ever sent to the provider.
4. **CLI Integration (`cmd/nano-harness/main.go` & `internal/config/config.go`)**:
   - Add `DBPath` to `config.Config`: reads `NANO_HARNESS_DB`, defaults to `~/.nano-harness/sessions.db` (falling back to `.nano-harness/sessions.db` if `os.UserHomeDir()` fails).
   - Add `--db <path>` flag to override `cfg.DBPath`. Open the DB **lazily** (only when a DB-backed session is requested).
   - **Dual-mode `--session <value>`**:
     - If `<value>` ends with `.jsonl` or contains a path separator (`/` or `filepath.Separator`) → legacy `RFC-0006` JSONL file path mode (mutually exclusive with `--trace`).
     - Otherwise → SQLite session ID mode: auto-creates the session on first `--prompt` if it does not exist, resumes seamlessly after `max_steps` with `nano-harness --session <id>`, and **may be combined with `--trace <path>`** to tee raw JSONL alongside SQLite persistence.

### Edge Cases & Failure Modes

| Scenario | Behavior |
| :--- | :--- |
| DB opened by older binary (`user_version > latest`) | Fail fast with `store.ErrUnsupportedSchema`. |
| Process killed mid-tool execution | Unanswered trailing `RoleAssistant` tool-call message is rolled back by `LoadHistory`; `events` still retains partial `tool_call_start`/`tool_call_result` rows for debugging. |
| Mid-run DB write error inside `Record(ev)` | Retain first error on `RunWriter` without panicking; surface error after `Runner.Run` via `rw.Err()` / `rw.Finish(...)`. |
| Stateless `nano-harness --prompt "hi"` (no `--session`) | Does not touch or create `~/.nano-harness/sessions.db`. |
| `--session traces/foo.jsonl` + `--trace other.jsonl` | Rejected with exit code `2` (preserves `RFC-0006` contract). |
| `--session my-task` + `--trace traces/debug.jsonl` | Allowed; writes to SQLite session `my-task` and tees JSONL to `traces/debug.jsonl`. |

## 5. Alternatives & Trade-offs

See [RFC-0007](./0007-session-storage-and-database.md) Section 5 for the full storage and SQLite driver comparison (`ncruces/go-sqlite3` vs `modernc.org/sqlite` vs `mattn/go-sqlite3` vs `bbolt` vs hybrid JSONL).

## 6. Implementation Plan

1. **Add `DBPath` to `internal/config`**:
   - Support `NANO_HARNESS_DB` and default `~/.nano-harness/sessions.db` (plus `.env.example` documentation and unit tests).
2. **Create `internal/store/store.go`**:
   - Define `Store`, `RunWriter`, value types, and sentinel errors (zero external deps).
3. **Implement `internal/store/sqlite`**:
   - Add `github.com/ncruces/go-sqlite3` to `go.mod`.
   - Implement `driver.go`, `migrate.go` (`PRAGMA user_version`), and `sqlite.go` (`Store` + `RunWriter` + O(N) `message_ids` event reconstruction + crash-safe `LoadHistory`).
   - Add comprehensive tests in `sqlite_test.go` (CRUD, multi-run history, `PartThought`/`ThoughtSignature` fidelity, `max_steps` `RoleTool` tail, mid-tool crash rollback, `ListEvents` request/response reconstruction, schema downgrade error, concurrent `-race` safety).
4. **Wire `--db` and dual-mode `--session` into `cmd/nano-harness/main.go`**:
   - Add `--db` flag, dual-mode `--session` routing, lazy DB opening, and DB-backed `RunWriter` fan-out.
   - Add offline CLI integration tests in `cmd/nano-harness/main_test.go` covering SQLite session creation, multi-turn resume, `max_steps` continuation, `--session <id>` + `--trace <path>`, and legacy `.jsonl` backwards compatibility.
5. **Update docs**:
   - Document `--session <id>`, `--db`, and `NANO_HARNESS_DB` in `README.md` and `.env.example`.

## 7. Acceptance Criteria & Verification

- [x] `gofmt -l .` outputs nothing.
- [x] `go vet ./...` exits `0` with zero warnings.
- [x] `go test -race -count=1 ./...` passes completely offline across all packages (including `internal/store/sqlite` and `cmd/nano-harness`).
- [x] `CGO_ENABLED=0 go build ./cmd/nano-harness` succeeds cleanly.
- [x] Dependency boundary check:
  - `go list -f '{{.Imports}}' ./internal/store` contains only Go stdlib, `internal/loop`, and `internal/provider`.
  - `go list -f '{{.Imports}}' ./internal/loop` and `./internal/provider` have zero `store` or SQLite imports.
- [x] Round-trip SQLite CLI verification (offline fake or live provider):
  1. `nano-harness --db /tmp/test.db --session demo --prompt "Remember code word: MANGO."`
  2. `nano-harness --db /tmp/test.db --session demo --prompt "What was the code word?"` → recalls `MANGO`.
  3. Inspect `/tmp/test.db` with `sqlite3` to verify `sessions`, `runs`, `messages`, and `events` rows exist and `model_request` stores `message_ids` without duplicating message bodies.
- [x] Legacy `.jsonl` backwards compatibility: `nano-harness --session /tmp/legacy.jsonl --prompt "..."` still uses `internal/trace` without creating a SQLite DB.

## 8. Open Questions

- [x] Should session IDs be validated with a simple character rule (e.g., non-empty, no path separators, max 128 chars, trimmed) to avoid accidental whitespace/control characters? *(Decision: yes — trim whitespace and reject empty/whitespace-only, path separators, control characters, or >128 chars with exit code `2`.)*

## 9. Implementation Notes

- **Files added**:
  - `internal/store/store.go` — zero-external-dep `Store`, `RunWriter`, value types, and sentinel errors (`internal/loop` and `internal/provider` untouched).
  - `internal/store/sqlite/driver.go` — isolated `github.com/ncruces/go-sqlite3` (v0.39.0) driver setup, `Open(path)`, `SetMaxOpenConns(1)`, and WAL/foreign_keys/busy_timeout/synchronous PRAGMAs. Note: `ncruces/go-sqlite3` v0.39.0 embeds its WASM binary automatically without importing `ncruces/go-sqlite3/embed`.
  - `internal/store/sqlite/migrate.go` — `PRAGMA user_version` migrations inside `BEGIN IMMEDIATE ... COMMIT` with `store.ErrUnsupportedSchema` guard.
  - `internal/store/sqlite/sqlite.go` — normalized `sessions`/`runs`/`messages`/`events` persistence, O(N) `model_request` `message_ids` recording + lossless `ListEvents` reconstruction, ordered `RoleTool` batching, and active `parent_id` chain walking (`loadActiveMessages`) for crash-safe `LoadHistory` and `BeginRun` across multi-run recovery.
  - `internal/store/sqlite/sqlite_test.go` — comprehensive unit, crash-recovery, schema-version, lossless reconstruction, and `-race` concurrency tests.
- **Files modified**:
  - `internal/config/config.go` & `internal/config/config_test.go` — added `DBPath` (`NANO_HARNESS_DB`, default `~/.nano-harness/sessions.db` with `.nano-harness/sessions.db` fallback).
  - `cmd/nano-harness/main.go` & `cmd/nano-harness/main_test.go` — added `--db`, dual-mode `--session <id-or-path>`, lazy DB open, session ID validation (trimmed, non-empty, ≤128 chars, no control characters), and `--session <id> --trace <path>` teeing.
  - `go.mod`, `go.sum`, `.env.example`, `README.md`.
- **Follow-up**: Implement [RFC-0012](./0012-session-cli-management-and-jsonl-interop.md) for `sessions list|show|delete|export|import` CLI subcommands.
