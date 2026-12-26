# RFC-0015: Automatic & Mid-Loop Context Compaction

- **Status**: Implemented
- **Author**: WillYii / Antigravity
- **Created**: 2026-12-25
- **Updated**: 2026-12-25
- **Depends on**: [RFC-0014](./0014-llm-structured-summarization-compaction.md)
- **Supersedes / Superseded by**: Split from [RFC-0008](./0008-context-compaction-and-summarization.md) (Part 3 of 3)

## 1. Summary

This RFC adds **automatic token-budget compaction** both before a run starts (pre-run) and during long multi-step tool trajectories (mid-loop) by introducing a minimal, DB-free `Compactor` hook in `internal/loop`. When context exceeds the configured budget, `nano-harness` cascades **Tier 1 (tool-output pruning)** → **Tier 2 (LLM summarization)**, persists the checkpoint to SQLite immediately, and emits a structured `context_compacted` lifecycle event for tracing and `--verbose` visibility.

## 2. Problem & Goals

- With `RFC-0013` and `RFC-0014`, users must manually run `nano-harness sessions compact <id>` between turns.
- A single multi-step `Runner.Run` (e.g., 10+ consecutive `read_file` and `bash` calls) can bloat context past the budget mid-run before the turn ever finishes.
- `internal/loop` must remain clean, minimal, and completely decoupled from `internal/store` / SQLite.
- **Goals**:
  1. Add an optional `Compactor` interface to `loop.Options` and `EventContextCompacted` to `loop.EventType` without adding any storage imports to `internal/loop`.
  2. Trigger automatic Tier 1 → Tier 2 compaction when estimated tokens exceed a configurable threshold (both pre-run and mid-loop), persisting checkpoints to SQLite when running in SQLite session mode.
  3. Expose simple configuration (`NANO_HARNESS_CONTEXT_LIMIT`, `NANO_HARNESS_COMPACT_THRESHOLD`) and CLI flags (`--context-limit`, `--no-auto-compact`), plus `--verbose` compaction logs.
  4. Ensure `RFC-0012` `ImportJSONL` / `ExportJSONL` handle `context_compacted` events cleanly without breaking trace round-trips.

## 3. Non-Goals

- **No SQLite schema changes** — reuses `compactions` from `RFC-0013` and `events` from `RFC-0011`.
- **No `Provider.CountTokens` API** — uses hybrid `lastResp.Usage.InputTokens` + byte heuristic.
- **No automatic compaction for stateless `--prompt` runs without tools** (only triggers when context actually exceeds budget).
- **No per-model online pricing/context-window registry fetching** — use a sensible default context budget with explicit config/flag overrides.

## 4. Proposed Design

### `internal/loop` Decoupled Hook (`internal/loop/loop.go`, `internal/loop/event.go`)

Mirror the existing `ToolExecutor` and `EventHandler` pattern so `internal/loop` remains zero-DB and unit-testable in memory:

```go
package loop

const (
    // Existing events: model_request, model_response, tool_call_start, tool_call_result, run_end
    EventContextCompacted EventType = "context_compacted"
)

type CompactionInfo struct {
    Strategy     string `json:"strategy"`
    TokensBefore int    `json:"tokens_before"`
    TokensAfter  int    `json:"tokens_after"`
    CompactionID int64  `json:"compaction_id,omitempty"`
}

type CompactionMeta struct {
    Step      int
    LastUsage provider.Usage // usage from the most recent model response (zero before step 1)
}

type Compactor interface {
    Compact(ctx context.Context, messages []provider.Message, meta CompactionMeta) (next []provider.Message, info *CompactionInfo, err error)
}
```

- Add `Compactor Compactor` to `loop.Options` and `Compaction *CompactionInfo` to `loop.Event`.
- **Execution point in `Runner.Run`**:
  - Immediately after tool results are appended (before the next `buildRequest`), if `r.compactor != nil`, call `Compact(ctx, messages, CompactionMeta{Step: step, LastUsage: lastUsage})`.
  - If `info != nil`, replace in-flight `messages = next` and emit `EventContextCompacted`.
  - `RunWriter.Record(ev)` still receives every raw `EventModelResponse` and `EventToolCallResult` append-only, so raw `messages` in SQLite stay complete while subsequent `model_request` steps use the compacted context.

### Auto-Compactor Orchestrator (`internal/compact/auto.go`)

Implements `loop.Compactor` with two modes:
- **SQLite-backed mode** (used by `main.go` for `--session <id>`): reads current `ListMessages` / latest `Compaction`, persists the new checkpoint via `store.SaveCompaction`, notifies `RunWriter` of the new active `compaction_id`, and returns the projected `LoadActiveContext` messages.
- **In-memory fallback mode** (for legacy `.jsonl` `--session` or stateless runs with tools): performs Tier 1 → Tier 2 compaction in memory without SQLite.

**Trigger & Cascade Policy**:
1. Estimate current tokens:
   - Mid-loop: `lastUsage.InputTokens + lastUsage.OutputTokens + estimate(newlyAppendedMessages)`.
   - Pre-run: `estimate(activeContext.Messages)` (or last run's `InputTokens` if no compaction occurred since).
2. Trigger when `estimatedTokens >= int(float64(contextLimit) * threshold)` (defaults: `contextLimit = 128000`, `threshold = 0.75`).
3. Cascade & Progressive Cut Boundary:
   - Cut boundary selection: start with standard turn-based `FindCutBoundary(messages, keepTurns=4)`. In mid-loop mode, if no turn boundary is available (e.g., a single long tool-heavy turn) or compacting at the turn boundary still leaves estimated tokens at or above the trigger threshold, fall back progressively to intra-turn step-pair boundaries (`FindIntraTurnCutBoundary(messages, keepRecentSteps=2)`, then `keepRecentSteps=1` if still over threshold), preserving all protocol invariants (`PartToolCall`/`RoleTool` atomicity, no `RoleTool` at tail start, verbatim `PartThought`/`ThoughtSignature`).
   - Step A: Attempt **Tier 1 (`tool_prune`)**. If the resulting estimated tokens drop below the trigger threshold, persist/apply Tier 1 and return (zero LLM cost).
   - Step B: If still above threshold, run **Tier 2 (`llm_summary`)** (with a safe input size cap on the formatted summarizer transcript so the summarizer call itself cannot overflow the context window, preserving `[Previous Summary]` and newest delta if truncation is ever required) and persist/apply.
4. **Cooldown / anti-thrashing guard**: Never run more than once on the same cut boundary; if compaction cannot reduce tokens further (e.g., a single giant user prompt), continue the run without infinite retry loops.

### Configuration, CLI & Observability

- **Config (`internal/config/config.go` & `.env.example`)**:
  - `NANO_HARNESS_CONTEXT_LIMIT` (default `128000`)
  - `NANO_HARNESS_COMPACT_THRESHOLD` (default `0.75`, valid range `(0.1, 0.99]`)
- **CLI flags (`cmd/nano-harness/main.go`)**:
  - `--context-limit <tokens>` (overrides `NANO_HARNESS_CONTEXT_LIMIT`)
  - `--no-auto-compact` (disables automatic pre-run and mid-loop compaction for this invocation)
- **`--verbose` output**: `[step N] context_compacted strategy=tool_prune tokens=98200->41300` to `stderr`.
- **Trace & JSONL Interop (`internal/trace`, `internal/store/interop.go`)**:
  - Add optional `Compaction *loop.CompactionInfo` field to `trace.Record` (additive to `SchemaVersion = 1`).
  - Update `sqlite.ImportSession` to handle `context_compacted` events cleanly when re-importing exported compacted JSONL traces.

### Edge Cases & Failure Modes

- **Mid-loop summarizer error (e.g., transient API error)**: Log a warning to `stderr` (when `--verbose`), do **not** corrupt in-flight `messages` or SQLite, and allow the run to continue with Tier 1 pruned context (or uncompacted context) rather than crashing a recoverable run.
- **Context cancellation during compaction**: Respect `ctx.Done()` promptly and abort cleanly.
- **Invalid `--context-limit <= 0` or out-of-range threshold**: Fail fast with clear error and exit `2`.

## 5. Alternatives & Trade-offs

| Option | Pros | Cons | Decision |
| :--- | :--- | :--- | :--- |
| **Optional `loop.Compactor` interface in `loop.Options`** | Keeps `internal/loop` zero-DB and pure; supports both SQLite-persisted and in-memory modes cleanly | Small adapter wiring in `main.go` | **Chosen** |
| Pass `store.Store` directly into `internal/loop` | Less wiring in `main.go` | Violates `RFC-0011` boundary (couples loop to persistence layer) | Rejected |
| Pre-run compaction only (no mid-loop hook) | Zero `internal/loop` changes | Fails when a single multi-step tool run reads many large files and hits context limits mid-run | Rejected |

## 6. Implementation Plan

1. **`internal/loop` Hook & Event**: Add `EventContextCompacted`, `CompactionInfo`, `CompactionMeta`, and optional `Compactor` to `internal/loop` with pure in-memory unit tests.
2. **Auto-Compactor & `RunWriter` Live Switch**: Implement `internal/compact/auto.go` (Tier 1 → Tier 2 cascade + cooldown guard) and allow `RunWriter` to switch active `compaction_id` mid-run without polluting `messages`.
3. **Config, CLI & Trace Interop**: Add config env vars, `--context-limit` / `--no-auto-compact` flags, `--verbose` logging, and `trace.Record` / `ImportJSONL` support for `context_compacted`.
4. **Tests & Documentation**: Add end-to-end offline tests (pre-run trigger, mid-loop trigger with mock provider + large tool outputs, persistence across resume, and JSONL export/import round-trip) and update `README.md` and `.env.example`.

## 7. Acceptance Criteria & Verification

- [x] `gofmt -l .` outputs nothing.
- [x] `go vet ./...` exits `0` with zero warnings.
- [x] `go test -race -count=1 ./...` passes completely offline.
- [x] `internal/loop` has zero imports of `internal/store` or `database/sql`.
- [x] Mid-loop auto-compaction test verifies:
  1. A multi-step tool run exceeding `--context-limit` triggers Tier 1 pruning first and escalates to Tier 2 summarization only when still over budget.
  2. The compaction checkpoint is persisted in SQLite and automatically active on the next `--session` resume.
  3. `store.LoadHistory` retains all raw messages and tool outputs verbatim.
  4. `EventContextCompacted` is recorded in `events` and survives `sessions export` / `sessions import` round-trip.
- [x] `--no-auto-compact` disables automatic compaction completely.

## 8. Open Questions

- [x] What default `NANO_HARNESS_CONTEXT_LIMIT` and `NANO_HARNESS_COMPACT_THRESHOLD` should we ship? *(Resolved: `128000` tokens and `0.75` threshold, easily overridden via env or `--context-limit`.)*
- [x] If mid-loop Tier 2 LLM summarization fails transiently, should we fall back to continuing the run (with Tier 1 pruning if available) and warn, or abort the run? *(Resolved: best-effort warn to stderr and continue with Tier 1 pruned or uncompacted context without corrupting SQLite or in-flight messages.)*
- [x] How should mid-loop compaction handle single-turn marathon tool runs or oversized tails? *(Resolved: progressive cut boundary `keepTurns=4` → intra-turn `keepRecentSteps=2` → `keepRecentSteps=1`, plus a safe input size cap on the summarizer transcript to prevent summarizer self-overflow.)*

## 9. Implementation Notes

- **Added files**:
  - `internal/compact/auto.go` & `auto_test.go`: `AutoCompactor` implementing `loop.Compactor` in both SQLite-backed and in-memory modes, with hybrid token estimation, progressive cut boundaries (`keepTurns=4` → intra-turn `keepRecentSteps=2` → `keepRecentSteps=1`), Tier 1 → Tier 2 cascade, `llm_summary` shadowing guard, cooldown anti-thrashing guard, and best-effort Tier 2 error fallback.
  - `internal/loop/compactor_test.go`, `internal/store/sqlite/auto_compaction_test.go`, `cmd/nano-harness/auto_compact_test.go`: offline unit and end-to-end tests.
- **Modified files**:
  - `internal/loop/events.go` & `loop.go`: added `EventContextCompacted`, `CompactionInfo`, `CompactionMeta`, `Compactor` interface, `Options.Compactor`, `Event.Compaction`, and unified pre-run + mid-loop hook with zero DB/store/compact imports.
  - `internal/compact/boundary.go` & `summarize.go`: added `FindCutIndex`, `FindIntraTurnCutBoundary`, `FindIntraTurnCutIndex`, and UTF-8-safe `MaxInputBytes` transcript capping preserving `[Previous Summary]` and newest delta.
  - `internal/store/store.go`, `interop.go`, `internal/trace/trace.go`, `internal/store/sqlite/sqlite.go`: added `Compaction` on `EventRecord` / `trace.Record`, `RunWriter.SetActiveCompaction` live mid-run switch, and `context_compacted` persistence & JSONL export/import round-trip (zero schema changes).
  - `internal/config/config.go`, `config_test.go`, `cmd/nano-harness/main.go`, `.env.example`, `README.md`: added `NANO_HARNESS_CONTEXT_LIMIT` (`128000`), `NANO_HARNESS_COMPACT_THRESHOLD` (`0.75`), `--context-limit`, `--no-auto-compact`, and `--verbose` compaction logs.
- **Verification**: `gofmt -l .` (clean), `go vet ./...` (exit 0), `go test -race -count=1 ./...` (all 10 packages passed offline), `go list -f '{{.Imports}}' ./internal/loop` verified zero DB/store/compact imports.
- **Follow-up**: Long-horizon context engineering directions (observation offloading, pinned scratchpad, file-read dedup, subagent isolation) captured in [RFC-0016](./0016-long-horizon-context-engineering.md).
