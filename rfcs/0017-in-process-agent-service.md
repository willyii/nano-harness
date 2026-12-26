# RFC-0017: In-Process Agent Service & Concurrency Control

- **Status**: Implemented
- **Author**: WillYii / Antigravity
- **Created**: 2026-12-26
- **Updated**: 2026-12-26
- **Depends on**: [RFC-0011](./0011-session-store-and-sqlite-backend.md), [RFC-0012](./0012-session-cli-management-and-jsonl-interop.md), [RFC-0015](./0015-automatic-and-mid-loop-compaction.md)
- **Supersedes / Superseded by**: Split from [RFC-0010](./0010-agent-service-and-conversation-api.md) (Part 1 of 2)

## 1. Summary

This RFC introduces `internal/service`, a transport-agnostic in-process **Agent Service** that coordinates sessions, asynchronous agent runs, per-session concurrency locking, cancellation, reconnectable event subscriptions, manual compaction, and JSONL interop on top of `internal/store`, `internal/loop`, `internal/compact`, and `internal/tool`. It also refactors `cmd/nano-harness` SQLite session commands to reuse `internal/service` directly so CLI and future HTTP server (`RFC-0018`) share one orchestration layer.

## 2. Problem & Goals

- Session and run orchestration is currently duplicated and embedded inside `cmd/nano-harness/main.go` and `cmd/nano-harness/sessions.go` (session validation, `LoadActiveContext`, `BeginRun`, `AutoCompactor` wiring, `Runner.Run`, `RunWriter.Finish`, manual compaction, and session inspection).
- `internal/store.Store` lacks `UpdateSession` (for editing title/model) and `GetRun` (currently unexported in `internal/store/sqlite`), and there is no in-memory coordinator to prevent overlapping runs on the same session, cancel active runs, or fan out live `loop.Event` streams to multiple subscribers.
- **Goals**:
  1. Add minimal additive methods (`UpdateSession`, `GetRun`) to `internal/store.Store` and `internal/store/sqlite` with zero schema changes.
  2. Implement `internal/service` with full session lifecycle management, detached async `StartRun`, per-session mutual exclusion (`ErrSessionBusy`), `CancelRun`, gapless `SubscribeRun` (replay + live tail), `CompactSession`, JSONL export/import, and graceful `Shutdown`.
  3. Enforce configurable `AllowedWorkDirs` containment (symlink-safe) before constructing local tools for a session.
  4. Refactor `cmd/nano-harness` SQLite `--session` and `sessions` subcommands to delegate to `internal/service` while keeping legacy `.jsonl` and stateless `--prompt` behavior unchanged.

## 3. Non-Goals

- HTTP endpoints, SSE encoding, authentication, or `nano-harness serve` (covered in [RFC-0018](./0018-http-sse-agent-server.md)).
- SQLite schema migrations — reuses existing schema v2 (`sessions`, `runs`, `messages`, `events`, `compactions`).
- Multi-process locking across separate OS processes sharing the same SQLite file (mutual exclusion is in-process; SQLite WAL + `busy_timeout` continue to protect DB integrity).
- Per-session run queuing (overlapping runs fail fast with `ErrSessionBusy`).
- Token-by-token streaming from `provider.Provider` (subscriptions stream `store.EventRecord` at `loop.Event` granularity).

## 4. Proposed Design

### Small Additive `internal/store` Extensions (`internal/store/store.go`, `internal/store/sqlite/sqlite.go`)

Add two methods to `store.Store` (no schema changes required):

```go
type SessionPatch struct {
	Title *string
	Model *string
}

// Added to store.Store:
UpdateSession(ctx context.Context, id string, patch SessionPatch) (Session, error)
GetRun(ctx context.Context, sessionID, runID string) (Run, error)
```

- `UpdateSession` updates only non-nil fields in `patch`, refreshes `updated_at`, returns `ErrSessionNotFound` if `id` does not exist, and returns the updated `Session` (including `RunCount`).
- `GetRun` promotes SQLite's existing internal `getRun(ctx, sessionID, runID)` helper to the `store.Store` contract, returning `ErrSessionNotFound` if the session is missing or `ErrRunNotFound` if the run does not belong to `sessionID`.

### Package Layout (`internal/service/`)

- `internal/service/errors.go` — Typed sentinel errors (`ErrInvalidInput`, `ErrSessionNotFound`, `ErrSessionExists`, `ErrSessionBusy`, `ErrRunNotFound`, `ErrWorkDirNotAllowed`, `ErrServiceClosed`, `ErrProviderNotConfigured`).
- `internal/service/types.go` — Request/response DTOs, `RunState`, `RunStatus`, `SessionDetail`, `CompactRequest`/`CompactResult`, `EventSubscription`.
- `internal/service/service.go` — `Service` construction, session CRUD, message/run/compaction queries, `CompactSession`, JSONL export/import, `workdir` validation, and `Shutdown`.
- `internal/service/run.go` — Per-session active run coordinator, async execution goroutine, `StartRun`, `CancelRun`, `SubscribeRun` (replay + live broadcast), and backpressure handling.
- `internal/service/service_test.go` — Comprehensive unit & `-race` tests (concurrency, cancellation, replay+live handoff, workdir containment, compaction, shutdown).

### Core Abstractions & Interfaces

```go
package service

type ProviderFactory func(ctx context.Context) (provider.Provider, error)
type ToolFactory func(workDir string) (loop.ToolExecutor, error)

type Options struct {
	Store            store.Store     // required
	ProviderFactory  ProviderFactory // lazy; only invoked for runs and LLM summarization
	ToolFactory      ToolFactory     // defaults to tool.DefaultLocalTools
	DefaultModel     string          // default model when session/request omits model
	DefaultWorkDir   string          // default workdir when CreateSession omits workdir
	AllowedWorkDirs  []string        // when non-empty, session workdirs must resolve inside one of these roots
	ContextLimit     int             // default: compact.DefaultContextLimit
	CompactThreshold float64         // default: compact.DefaultCompactThreshold
	DefaultMaxSteps  int             // default: loop.DefaultMaxSteps
	DefaultRunTimeout time.Duration  // default: 3 * time.Minute (0 uses default; < 0 disables timeout)
	FinishTimeout    time.Duration   // default: 5 * time.Second for RunWriter.Finish on cancel/shutdown
}

type RunState string

const (
	RunStateRunning     RunState = "running"
	RunStateCompleted   RunState = "completed"
	RunStateCanceled    RunState = "canceled"
	RunStateError       RunState = "error"
	RunStateInterrupted RunState = "interrupted" // persisted row with finished_at == nil and not active in memory
)

type RunStatus struct {
	Run   store.Run
	State RunState
}

type SessionDetail struct {
	Session      store.Session
	ActiveRunID  string // empty if idle
	MessageCount int
	Compactions  []store.Compaction
	Runs         []RunStatus
}

type CreateSessionRequest struct {
	ID      string // optional; auto-generated if empty
	Title   string
	WorkDir string // defaults to Options.DefaultWorkDir
	Model   string // defaults to Options.DefaultModel
}

type StartRunRequest struct {
	Prompt          string
	Model           string        // optional override for this run
	SystemPrompt    string        // optional system prompt
	MaxSteps        int           // defaults to Options.DefaultMaxSteps
	NoTools         bool          // disable local tools for this run
	NoAutoCompact   bool          // disable automatic pre-run and mid-loop compaction
	ContextLimit    int           // optional override for this run
	Timeout         time.Duration // optional override; <= 0 uses Options.DefaultRunTimeout
	CreateIfMissing bool          // when true (used by CLI --session), auto-creates session on first run
	// Optional in-process hooks (used by CLI for --trace, --verbose, --show-thoughts):
	OnEvent   loop.EventHandler
	OnWarning func(msg string)
}

type RunHandle struct {
	SessionID string
	RunID     string
	// Wait blocks until the run goroutine and RunWriter.Finish complete, or ctx is canceled.
	// Canceling Wait's ctx stops waiting without canceling the underlying run.
	Wait(ctx context.Context) (RunOutcome, error)
}

type RunOutcome struct {
	Run      store.Run
	Result   loop.Result
	RunErr   error // error returned by loop.Runner.Run (e.g., ErrMaxStepsReached, context.Canceled)
	StoreErr error // any persistence error from RunWriter.Err() / RunWriter.Finish()
}

type EventSubscription struct { /* ... */ }
func (s *EventSubscription) Events() <-chan store.EventRecord
func (s *EventSubscription) Err() error // non-nil if closed due to slow-consumer overflow or storage error
func (s *EventSubscription) Close()
```

**`Service` Methods**:

```go
func New(opts Options) (*Service, error)
func (s *Service) Close() error
func (s *Service) Shutdown(ctx context.Context) error

// Sessions
func (s *Service) CreateSession(ctx context.Context, req CreateSessionRequest) (store.Session, error)
func (s *Service) GetSession(ctx context.Context, id string) (SessionDetail, error)
func (s *Service) ListSessions(ctx context.Context, opts store.ListOptions) ([]store.Session, error)
func (s *Service) UpdateSession(ctx context.Context, id string, patch store.SessionPatch) (store.Session, error)
func (s *Service) DeleteSession(ctx context.Context, id string) error

// History & Inspection
func (s *Service) ListMessages(ctx context.Context, sessionID string) ([]store.StoredMessage, error)
func (s *Service) LoadActiveContext(ctx context.Context, sessionID string) (store.ActiveContext, error)
func (s *Service) ListRuns(ctx context.Context, sessionID string) ([]RunStatus, error)
func (s *Service) GetRun(ctx context.Context, sessionID, runID string) (RunStatus, error)
func (s *Service) ListEvents(ctx context.Context, sessionID, runID string, afterSeq int) ([]store.EventRecord, error)
func (s *Service) ListCompactions(ctx context.Context, sessionID string) ([]store.Compaction, error)

// Execution & Streaming
func (s *Service) StartRun(ctx context.Context, sessionID string, req StartRunRequest) (*RunHandle, error)
func (s *Service) CancelRun(ctx context.Context, sessionID, runID string) (RunStatus, error)
func (s *Service) SubscribeRun(ctx context.Context, sessionID, runID string, afterSeq int) (*EventSubscription, error)

// Compaction & JSONL Interop
func (s *Service) CompactSession(ctx context.Context, sessionID string, req CompactRequest) (CompactResult, error)
func (s *Service) ExportJSONL(ctx context.Context, sessionID string, w io.Writer) error
func (s *Service) ImportJSONL(ctx context.Context, sessionID string, r io.Reader) (store.Session, error)
```

### Behavior & Data Flow

1. **Per-Session Mutual Exclusion**:
   - `Service` maintains `mu sync.Mutex` guarding `closed bool`, `activeBySession map[string]*activeRun`, and `busySessions map[string]struct{}` (a lightweight reservation used by `StartRun`, `CompactSession`, and `DeleteSession` so no two mutating operations race on the same session).
   - If a session is already reserved/active, concurrent `StartRun`, `CompactSession`, or `DeleteSession` returns `ErrSessionBusy` immediately.
2. **Synchronous Preflight + Detached Background Run (`StartRun`)**:
   - Validate `sessionID` (non-empty, `<= 128` chars, no control characters), `MaxSteps`, and `ContextLimit`.
   - Reserve `sessionID` in `busySessions` (releasing on any preflight error).
   - Load session (or create when `CreateIfMissing` is true and `req.Prompt != ""`), verify `session.WorkDir` against `AllowedWorkDirs`, load `ActiveContext`, validate prompt vs. `LastRawRole` (promptless resume allowed only when raw history exists and `LastRawRole` is `RoleUser` or `RoleTool`).
   - Lazily resolve `provider.Provider` (caching only after first success so transient init errors are retryable) and construct `loop.ToolExecutor` for `session.WorkDir` (when `!req.NoTools`).
   - Call `store.BeginRun(ctx, sessionID, runMeta, initialMessages)` **synchronously** before returning `*RunHandle`, so `runID` is immediately queryable in SQLite.
   - Launch the run goroutine with a **detached** `context.Background()` (wrapped with `req.Timeout` / `DefaultRunTimeout` and an explicit `cancelFunc` stored on `activeRun`).
3. **Gapless Event Fan-Out & Terminal Ordering**:
   - Every `loop.Event` passed to `onEvent` is first written via `runWriter.Record(ev)` (and optional `req.OnEvent`), converted to a `store.EventRecord` with 1-based monotonic `Seq`, and appended to `activeRun.buffer`.
   - **Terminal ordering invariant**: When `EventRunCompleted` fires, the runner holds broadcasting that final event until `runWriter.Finish(finishCtx, res, runErr)` commits the final `runs` row (`stop_reason`, `steps`, `usage`, `finished_at`, `error`) to SQLite. It then broadcasts `EventRunCompleted`, removes the session from `activeBySession`/`busySessions`, and closes `activeRun.done` and all subscriber channels. Any client that receives `run_completed` and immediately calls `GetRun` is guaranteed to observe the finalized database row.
   - `SubscribeRun(ctx, sessionID, runID, afterSeq)`:
     - If the run is active in memory: atomically snapshots `activeRun.buffer` items with `Seq > afterSeq` and registers a buffered subscriber channel (capacity 256) under `activeRun.mu`, replays the snapshot, then forwards live events with `Seq > lastSentSeq` until terminal close or `ctx.Done()`.
     - If the run is not active in memory: verifies `GetRun` exists, loads `store.ListEvents(ctx, sessionID, runID)`, emits records with `Seq > afterSeq`, and closes cleanly.
   - **Slow-consumer backpressure**: Live broadcasts use non-blocking sends. If a subscriber's buffer is full, `activeRun` unregisters and closes that subscriber with `ErrSlowConsumer` so a stalled client can never block `Runner.Run` or SQLite writes; the client can reconnect with its last seen `Seq` and replay from SQLite.
4. **WorkDir Containment**:
   - When `Options.AllowedWorkDirs` is non-empty, each allowed root is canonicalized once in `New` (`filepath.Abs` + `filepath.EvalSymlinks`, must be an existing directory).
   - Both `CreateSession` and `StartRun` (when `!NoTools`) canonicalize the target `workDir` and verify it is inside at least one allowed root; otherwise they return `ErrWorkDirNotAllowed`.
   - When `Options.AllowedWorkDirs` is empty (CLI mode), any valid existing directory is accepted (matching existing `tool.DefaultLocalTools` behavior).
5. **Graceful `Shutdown(ctx)`**:
   - Marks `closed = true`, cancels all active runs' contexts, waits for all run goroutines (including bounded `RunWriter.Finish` persistence) until either all exit or `ctx.Done()`, then returns `ctx.Err()` (or `nil`).
6. **CLI Refactor (`cmd/nano-harness`)**:
   - `main.go` (SQLite `--session` mode) creates an in-process `*service.Service` (`AllowedWorkDirs: nil`), calls `StartRun` with `CreateIfMissing: true` and CLI `OnEvent`/`OnWarning` hooks, forwards `SIGINT`/`SIGTERM` to `CancelRun`, and waits via `handle.Wait`.
   - `sessions.go` (`list`, `show`, `compact`, `delete`, `export`, `import`) delegates to `Service` methods instead of orchestrating `sqlite.Store` and `compact` directly.
   - Legacy `.jsonl` `--session` mode and stateless `--prompt` mode remain untouched.

### Edge Cases & Failure Modes

- **Read-only calls without `GEMINI_API_KEY`**: `ProviderFactory` is never called for `CreateSession`, `GetSession`, `ListSessions`, `UpdateSession`, `DeleteSession`, `ListMessages`, `ListRuns`, `GetRun`, `ListEvents`, `ListCompactions`, `ExportJSONL`, `ImportJSONL`, or Tier 1 `prune` / `--dry-run` compactions.
- **Panic inside run goroutine**: A `defer recover()` inside the run goroutine converts any unexpected panic into a clean `StopReasonError`, calls `runWriter.Finish`, emits a synthetic `EventRunCompleted`, and releases the session lock so a session is never wedged busy.
- **Orphaned DB runs from a prior crash**: `ListRuns` / `GetRun` classify any DB row with `FinishedAt == nil` that is not present in `activeBySession` as `RunStateInterrupted` rather than `RunStateRunning`.
- **SQLite `dbFileExists` lazy-open in CLI `sessions list/show/delete`**: Preserve existing CLI behavior of not creating an empty SQLite file on `sessions list` when the DB does not exist yet.

## 5. Alternatives & Trade-offs

| Option | Pros | Cons | Decision |
| :--- | :--- | :--- | :--- |
| **In-process `internal/service` shared by CLI & Server** | Single source of truth for validation, compaction, and run lifecycle; easy offline unit testing | Requires small refactor in `cmd/nano-harness` | **Chosen** |
| Put orchestration directly in `internal/server` | No CLI changes | Duplicates ~400 lines of run/compaction orchestration between CLI and HTTP server | Rejected |
| Per-session in-memory buffer + atomic snapshot for `SubscribeRun` | Zero gaps/duplicates between replay and live events; simple implementation | Holds one run's events in memory while running (bounded by `MaxSteps`) | **Chosen** |
| Polling SQLite `events` table from `SubscribeRun` | Zero in-memory fan-out state | Adds polling latency and read contention during active runs | Rejected |
| Non-blocking subscriber delivery + drop slow consumers | Slow HTTP/SSE client can never stall agent loop or SQLite writes; client can reconnect via `afterSeq` | Slow client must reconnect to catch up | **Chosen** |

## 6. Implementation Plan

1. **Store Extensions**: Add `SessionPatch`, `UpdateSession`, and `GetRun` to `internal/store/store.go` and `internal/store/sqlite/sqlite.go` with unit tests.
2. **Core `internal/service` CRUD, Compaction & WorkDir Guard**: Implement `Service` construction, lazy provider caching, `AllowedWorkDirs` symlink-safe containment, session CRUD, message/run/compaction queries, `CompactSession` (preserving exact `auto`/`prune`/`summarize`/`dry-run` semantics from `RFC-0013`/`RFC-0014`), and JSONL export/import.
3. **Async Run Coordinator & Event Fan-Out**: Implement `StartRun`, `CancelRun`, `SubscribeRun` (replay + live tail + slow-consumer drop), panic recovery, terminal ordering invariant, and `Shutdown`.
4. **CLI Refactor & Verification**: Wire `cmd/nano-harness/main.go` and `cmd/nano-harness/sessions.go` to `internal/service`, add thorough `-race` concurrency tests, and verify all existing CLI/store/compact tests remain green.

## 7. Acceptance Criteria & Verification

- [x] `go test -race ./...` passes across the entire repository, including new `internal/service` tests covering:
  - Session CRUD (`CreateSession`, `GetSession`, `ListSessions`, `UpdateSession`, `DeleteSession`) and read-only calls with nil/missing provider.
  - Concurrent `StartRun` on the same session returns `ErrSessionBusy` while runs on different sessions execute concurrently.
  - `CompactSession` and `DeleteSession` return `ErrSessionBusy` while a run is active on that session.
  - `CancelRun` cancels an in-flight run, persists `StopReasonCanceled` + `FinishedAt` in SQLite, and unblocks `Wait()` / `SubscribeRun`.
  - `SubscribeRun` delivers every event in monotonic `Seq` order with zero gaps/duplicates when attaching mid-run (`afterSeq == 0` and `afterSeq > 0`) and when replaying a finished run.
  - Slow subscriber overflow drops the slow subscriber cleanly without blocking `Runner.Run` or other subscribers.
  - `AllowedWorkDirs` accepts subdirectories inside allowed roots and rejects symlink/parent-traversal escapes with `ErrWorkDirNotAllowed`.
  - `Shutdown` rejects new runs (`ErrServiceClosed`), cancels in-flight runs, and waits for `RunWriter.Finish` before returning.
- [x] All existing `cmd/nano-harness` tests (`main_test.go`, `sessions_test.go`, `sessions_compact_test.go`, `auto_compact_test.go`) pass unchanged after refactoring CLI onto `internal/service`.
- [x] `gofmt -l .` produces no output and `go vet ./...` passes cleanly.
- [x] Zero new external dependencies added to `go.mod`.

## 8. Open Questions

None — all core decisions were aligned in [RFC-0010](./0010-agent-service-and-conversation-api.md).

## 9. Implementation Notes

- **Key files added/modified**:
  - `internal/store/store.go`, `internal/store/sqlite/sqlite.go`, `internal/store/sqlite/sqlite_test.go`: added `SessionPatch`, `UpdateSession`, and `GetRun` with zero SQLite schema changes.
  - `internal/service/errors.go`, `internal/service/types.go`, `internal/service/service.go`, `internal/service/run.go`, `internal/service/service_test.go`: implemented the in-process `Service`, lazy provider caching, symlink-safe `AllowedWorkDirs` containment, per-session locking (`ErrSessionBusy`), `startingSessions` publication barrier (preventing false `RunStateInterrupted` across concurrent `StartRun` / `GetRun` / `CancelRun` interleavings), detached async execution with panic recovery and `RunWriter.Finish`-before-`run_completed` terminal ordering, gapless `SubscribeRun` (snapshot + live tail + slow-consumer drop), `CompactSession`, JSONL interop, and graceful `Shutdown`.
  - `cmd/nano-harness/main.go`, `cmd/nano-harness/sessions.go`, `cmd/nano-harness/service_cli_test.go`: refactored SQLite `--session` execution and all 6 `sessions` subcommands (`list`, `show`, `compact`, `delete`, `export`, `import`) to delegate to `internal/service` while keeping legacy `.jsonl` and stateless `--prompt` modes and all existing CLI tests unchanged.
- **Minor spec alignment**: Clarified `Options.DefaultRunTimeout` so `0` applies the default (`3 * time.Minute`) and negative values disable the timeout (idiomatic Go zero-value semantics).
- **Next step**: Implement [RFC-0018](./0018-http-sse-agent-server.md) (`internal/server` + `nano-harness serve`) on top of `internal/service`.
