# RFC-0013: Compaction Storage Foundation & Deterministic Tool-Output Pruning

- **Status**: Implemented
- **Author**: WillYii / Antigravity
- **Created**: 2026-12-25
- **Updated**: 2026-12-25
- **Depends on**: [RFC-0011](./0011-session-store-and-sqlite-backend.md), [RFC-0012](./0012-session-cli-management-and-jsonl-interop.md)
- **Supersedes / Superseded by**: Split from [RFC-0008](./0008-context-compaction-and-summarization.md) (Part 1 of 3)

## 1. Summary

This RFC establishes the non-destructive SQLite persistence layer for context compaction (migration v2 `compactions` table + dual-view `Store` APIs) and implements **Tier 1 deterministic tool-output pruning** in a new DB-free `internal/compact` package, exposed via `nano-harness sessions compact <id>`. Resumed sessions immediately load the persisted pruned context for the model while preserving 100% of raw chat history and tool outputs in `messages`.

## 2. Problem & Goals

- In tool-heavy coding sessions, 70%–90% of context growth comes from verbose `PartToolResult` payloads (`read_file`, `bash`) from earlier turns that are no longer needed verbatim.
- Compaction must be **persisted** in SQLite so resuming a session reuses the compacted boundary (keeping prompt prefixes stable for KV/prompt caching) without deleting or mutating raw `messages`.
- **Goals**:
  1. Add SQLite migration v2 (`compactions` table) anchored to `through_message_id` (tree-safe for `RFC-0009`) and `parent_compaction_id` (ready for stacked compactions in `RFC-0014`).
  2. Expose dual views on `Store`: `LoadHistory` (complete raw user history) vs. `LoadActiveContext` (model-ready compacted context), and make `RunWriter` / `ListEvents` compaction-aware so synthetic/pruned content never pollutes `messages`.
  3. Build `internal/compact` with token estimation, safe cut-boundary detection, and deterministic Tier 1 tool-output pruning.
  4. Add manual `nano-harness sessions compact` CLI support and show compaction metadata in `sessions show`.

## 3. Non-Goals

- **No LLM-generated summarization** — deferred to [RFC-0014](./0014-llm-structured-summarization-compaction.md).
- **No automatic pre-run or mid-loop triggers** and **no changes to `internal/loop`** — deferred to [RFC-0015](./0015-automatic-and-mid-loop-compaction.md).
- **No `Provider.CountTokens` API additions** — use fast offline byte/token heuristics.
- **No mutating or deleting raw `messages` rows**.

## 4. Proposed Design

### SQLite Schema Migration v2 (`internal/store/sqlite/migrate.go`)

```sql
CREATE TABLE compactions (
    id                   INTEGER PRIMARY KEY AUTOINCREMENT,
    session_id           TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    parent_compaction_id INTEGER REFERENCES compactions(id) ON DELETE SET NULL,
    through_message_id   INTEGER NOT NULL REFERENCES messages(id) ON DELETE CASCADE,
    strategy             TEXT NOT NULL,               -- 'tool_prune' (RFC-0013) | 'llm_summary' (RFC-0014)
    summary_text         TEXT NOT NULL DEFAULT '',    -- unused for 'tool_prune'; populated in RFC-0014
    model                TEXT NOT NULL DEFAULT '',    -- empty for deterministic strategies
    metadata_json        TEXT NOT NULL DEFAULT '{}',  -- strategy parameters (e.g., max_tool_bytes)
    tokens_before        INTEGER NOT NULL DEFAULT 0,
    tokens_after         INTEGER NOT NULL DEFAULT 0,
    created_at           TEXT NOT NULL
);
CREATE INDEX idx_compactions_session_id ON compactions(session_id, id DESC);
CREATE INDEX idx_compactions_session_through ON compactions(session_id, through_message_id);
```

### Dual-View `Store` Types & Methods (`internal/store/store.go`)

Keep `LoadHistory` returning the complete raw conversation history (with `RFC-0011` crash-safe tail rollback). Add:

```go
const (
    CompactionStrategyToolPrune  = "tool_prune"
    CompactionStrategyLLMSummary = "llm_summary"
)

type StoredMessage struct {
    ID        int64
    RunID     string
    ParentID  int64
    Seq       int
    Message   provider.Message
    CreatedAt time.Time
}

type Compaction struct {
    ID                 int64
    SessionID          string
    ParentCompactionID int64
    ThroughMessageID   int64
    Strategy           string
    SummaryText        string
    Model              string
    MetadataJSON       string
    TokensBefore       int
    TokensAfter        int
    CreatedAt          time.Time
}

type ActiveContext struct {
    Messages     []provider.Message // model-ready context with latest compaction applied
    Compaction   *Compaction        // nil if no compaction applies to active branch
    TailMessages []StoredMessage    // verbatim raw messages after ThroughMessageID
    RawCount     int                // total raw messages on active chain
    LastRawRole  provider.Role      // role of last raw message (for resume validation)
}
```

Add to `Store`:
- `ListMessages(ctx context.Context, sessionID string) ([]StoredMessage, error)` — active raw chain with DB IDs (after crash-safe tail rollback).
- `LoadActiveContext(ctx context.Context, sessionID string) (ActiveContext, error)` — loads raw active chain, selects the deepest `Compaction` whose `through_message_id` is on the chain, and projects the model-ready `Messages`.
- `SaveCompaction(ctx context.Context, c Compaction) (Compaction, error)` — validates `through_message_id` belongs to `session_id` and persists the checkpoint.
- `ListCompactions(ctx context.Context, sessionID string) ([]Compaction, error)` — returns compactions ordered by `id ASC`.

### `RunWriter` & `ListEvents` Compaction Safety (`internal/store/sqlite/sqlite.go`)

- `main.go` loads `ActiveContext` (instead of raw `LoadHistory`) for SQLite sessions when building the initial `history` passed to `runner.Run`, while checking `ActiveContext.LastRawRole` for no-`--prompt` resume validation.
- `BeginRun` continues chaining `parent_id` off the raw tail of `messages`, and records the active `compaction_id` (if any) on `RunWriter`.
- In `RunWriter.resolveRequestMessageIDsLocked`: match request messages against the active context's message IDs (never inserting pruned/synthetic messages back into `messages`). Store `compaction_id` in `model_request`'s `events.payload_json` alongside `message_ids` so `ListEvents` and `ExportJSONL` reconstruct the exact pruned `provider.Request` sent to the model in O(N) storage.

### Pure Compaction Engine (`internal/compact/`)

Zero database dependencies; operates purely on `[]store.StoredMessage` / `[]provider.Message`:

- **Token Estimator (`estimate.go`)**: Conservative offline heuristic (`ceil(jsonBytes / 3)` per message, floored at 1) for measuring prefix/context size and before/after savings.
- **Safe Cut Boundary (`boundary.go`)**: Given `messages []StoredMessage` and `keepTurns int` (default `4`):
  - Walks backward to protect the last `keepTurns` user-initiated turns (or message pairs).
  - Enforces hard protocol invariants:
    1. Never cut between a `RoleAssistant` message containing `PartToolCall` and its subsequent `RoleTool` message.
    2. Never leave a `RoleTool` message at the start of the kept tail.
    3. Never modify or strip `PartThought` or `ThoughtSignature` on any message.
  - Returns the `ThroughMessageID` (or `0, false` if the session is too short to compact safely).
- **Tier 1 Tool-Output Pruning (`prune.go`)**:
  - For messages at or before `ThroughMessageID`, inspects `PartToolResult` parts whose serialized `Content` exceeds `MaxToolBytes` (default `2048` bytes).
  - Replaces `ToolResult.Content` (including `IsError: true` results) with a structured stub, e.g. `{"pruned": true, "tool": "<name>", "original_bytes": 14820, "note": "Tool output pruned during compaction; raw output preserved in session history."}`.
  - Keeps `CallID`, `Name`, `IsError`, and all non-tool-result parts (`PartText`, `PartThought`, `ThoughtSignature`, `PartToolCall`) 100% intact.
  - Persisted `metadata_json` stores `{"max_tool_bytes": 2048}` so `LoadActiveContext` reproduces the exact pruned prefix deterministically on every resume.

### CLI Surface (`cmd/nano-harness/sessions.go`)

```text
nano-harness sessions compact [--db <path>] [--keep-turns N] [--max-tool-bytes N] [--dry-run] [--json] <session-id>
```

- Default: `--keep-turns 4`, `--max-tool-bytes 2048`.
- Prints before/after estimated tokens, number of pruned tool results, and `through_message_id` (or `Nothing to compact.` if no tool outputs exceed threshold or session is too short).
- `--dry-run`: computes and prints the plan without writing to SQLite.
- `sessions show <id>`: displays compaction summary (count, latest strategy, `through_message_id`, estimated token savings) alongside existing session metadata and runs table.

### Edge Cases & Failure Modes

- **Session or DB does not exist**: Fail cleanly with exit `1` without creating an empty DB file.
- **Nothing eligible to prune**: Do not write a redundant no-op row to `compactions`; print a clean message and exit `0`.
- **Re-compacting after more turns**: Persists a new `compactions` row with `parent_compaction_id` pointing to the previous compaction and an advanced `through_message_id`.
- **Crash-safe tail rollback interaction**: `LoadActiveContext` runs `RFC-0011` incomplete tool-call rollback on the raw chain *before* applying compaction; if a compaction's `through_message_id` is not on the surviving active chain, it is ignored and an earlier ancestor compaction (if any) is selected.

## 5. Alternatives & Trade-offs

| Option | Pros | Cons | Decision |
| :--- | :--- | :--- | :--- |
| **Persisted `through_message_id` watermark for tool pruning** | Deterministic across resumes; keeps prompt prefix byte-stable for KV/prompt caching; shared schema for `RFC-0014` | Slightly more code than ephemeral read-time pruning | **Chosen** |
| Ephemeral read-time sliding-window pruning | No DB table needed for Tier 1 | Prefix shifts every turn (busts prompt cache); still need `compactions` table in `RFC-0014` | Rejected |
| Storing pruned copies of every message in `compactions` | Fast reads | Duplicates text payloads in DB; unnecessary when deterministic rule + `max_tool_bytes` reproduces exact output | Rejected |

## 6. Implementation Plan

1. **SQLite Migration v2 & Store Dual Views**: Add `compactions` table in `internal/store/sqlite/migrate.go`, add types/methods in `internal/store/store.go`, and implement `ListMessages`, `LoadActiveContext`, `SaveCompaction`, `ListCompactions`, and compaction-aware `RunWriter` / `ListEvents` in `internal/store/sqlite/sqlite.go`.
2. **Pure `internal/compact` Package**: Implement token estimator, safe cut-boundary finder, and Tier 1 deterministic tool-output pruner with offline unit tests.
3. **CLI & Resume Integration**: Wire `LoadActiveContext` into `cmd/nano-harness/main.go`, implement `sessions compact` and compaction info in `sessions show` in `cmd/nano-harness/sessions.go`, and add integration tests.
4. **Documentation**: Update `README.md` with `sessions compact` usage examples.

## 7. Acceptance Criteria & Verification

- [x] `gofmt -l .` outputs nothing.
- [x] `go vet ./...` exits `0` with zero warnings.
- [x] `go test -race -count=1 ./...` passes completely offline.
- [x] Migration v1 → v2 test verifies existing v1 SQLite databases upgrade cleanly with zero data loss.
- [x] Dual-view test verifies:
  1. After `sessions compact`, `store.LoadHistory` still returns the complete, unpruned raw tool outputs verbatim.
  2. `store.LoadActiveContext` returns pruned tool results before `through_message_id` and verbatim messages after it.
  3. Resuming a compacted session persists only newly generated messages in `messages` (zero synthetic/pruned rows inserted into `messages`).
- [x] Safe-boundary unit tests confirm `PartToolCall`/`PartToolResult` pairs are never split and `ThoughtSignature` is never stripped.
- [x] CLI smoke checks pass for `sessions compact --dry-run`, `sessions compact`, `sessions show` (displaying compaction metadata), and `sessions export`.

## 8. Open Questions

- [x] Should `sessions show` also support an optional `--messages` flag to print the full raw conversation transcript with compaction checkpoint markers, or keep `sessions show` focused on metadata/runs for now? *(Resolved: defer `--messages` to a follow-up so RFC-0013 stays tightly focused.)*
- [x] Should compaction methods be added directly to `store.Store` or split into a separate `CompactionStore` interface? *(Resolved: add directly to `store.Store`.)*
- [x] Should `IsError: true` tool results exceeding `MaxToolBytes` be replaced with the same full stub? *(Resolved: yes, uniform full stub replacement while preserving `IsError: true`.)*
- [x] Are default `--keep-turns 4` and `--max-tool-bytes 2048` acceptable? *(Resolved: yes.)*

## 9. Implementation Notes

- **Added files**:
  - `internal/compact/estimate.go`, `boundary.go`, `prune.go`, `compact_test.go`: zero-DB compaction engine (offline token estimation, safe cut-boundary detection, deterministic Tier 1 tool-output pruning with uniform stub replacement including `IsError: true`).
  - `internal/store/sqlite/compaction_test.go`: v1 → v2 migration, dual-view persistence, crash-rollback ancestor fallback, and `ListEvents` / `ExportJSONL` tests.
  - `cmd/nano-harness/sessions_compact_test.go`: CLI integration tests for `sessions compact`, `--dry-run`, `--json`, re-compaction chaining, `sessions show`, resumed runs, and `sessions export`.
- **Modified files**:
  - `internal/store/store.go`: added `StoredMessage`, `Compaction`, `ActiveContext`, strategy constants, and `ListMessages`, `LoadActiveContext`, `SaveCompaction`, `ListCompactions` directly on `store.Store`.
  - `internal/store/sqlite/migrate.go` & `sqlite.go`: migration v2 (`compactions` table + indexes), dual-view projection, and compaction-aware `RunWriter` / `ListEvents`.
  - `cmd/nano-harness/main.go` & `sessions.go`: wired `LoadActiveContext` for SQLite resume, added `sessions compact`, and added compaction metadata to `sessions show`.
  - `README.md`: documented `sessions compact` usage examples.
- **Verification**: `gofmt -l .` (clean), `go vet ./...` (exit 0), `go test -race -count=1 ./...` (all 10 packages passed offline), plus end-to-end CLI smoke checks.
- **Next**: Proceed to [RFC-0014](./0014-llm-structured-summarization-compaction.md) for Tier 2 LLM-driven structured summarization.
