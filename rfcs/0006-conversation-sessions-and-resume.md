# RFC-0006: Conversation Sessions & Resume

- **Status**: Implemented
- **Author**: WillYii / Antigravity
- **Created**: 2026-12-24
- **Updated**: 2026-12-25
- **Supersedes / Superseded by**: None

## 1. Summary

This RFC adds durable **conversation sessions and resume** to `nano-harness` by reconstructing prior `[]provider.Message` history directly from the append-only JSONL trajectory files introduced in `RFC-0005`. A new `--session <path>` CLI flag loads existing conversation history before calling `Runner.Run(ctx, history)` and appends the new run's events back to the same file, enabling both multi-turn follow-up prompts and seamless continuation after `max_steps` or interrupted runs.

## 2. Problem & Goals

Today, every `nano-harness --prompt "..."` invocation starts from a single-message history. Even when `--trace traces/conv-001.jsonl` appends multiple runs to one file (`RFC-0005`), the CLI never reads prior turns back into `Runner.Run`, and hitting `--max-steps` discards all accumulated context and tool results.

- **Single source of truth**: Reconstruct conversation history directly from `RFC-0005` JSONL trace files (`internal/trace`) rather than introducing a second session state format that can drift out of sync.
- **Lossless multi-turn continuity**: Preserve `RoleUser`, `RoleAssistant` (including `PartThought` and `ThoughtSignature`), and `RoleTool` messages faithfully across CLI invocations.
- **Seamless `max_steps` continuation**: Allow resuming a session that stopped at `max_steps` (ending on `RoleTool` results) either with a follow-up `--prompt` or with `--session <path>` alone to keep going without wasting prior work.
- **Crash-safe tail handling**: Recover cleanly from runs interrupted by `Ctrl-C`, API errors, or partial tool execution without leaving dangling unanswered tool calls that violate provider turn-ordering rules.

## 3. Non-Goals

- **No interactive REPL / TUI mode** — this RFC focuses on stateless CLI invocations (`--session <path>`); an interactive terminal loop can be layered on top in a follow-up RFC.
- **No session registry, database, or ID lookup** (e.g., `~/.nano-harness/sessions.db`, `--resume <id>`, `sessions list`) — explicit file paths keep state transparent, portable, and hackable.
- **No context compaction / summarization / token-budget truncation** — full reconstructed history is passed as-is; context window management belongs in a dedicated future RFC.
- **No branching / time-travel editing** of past turns — sessions are strictly append-only.
- **No changes to `internal/loop` or `internal/provider` contracts** — `Runner.Run(ctx, history)` already accepts arbitrary prior history.

## 4. Proposed Design

### Architecture & Data Flow

```mermaid
flowchart LR
    File[("session.jsonl\n(RFC-0005 JSONL)")]
    Loader["internal/trace\nLoadHistory(path)"]
    CLI["cmd/nano-harness\n(--session, --prompt)"]
    Runner["internal/loop\nRunner.Run(ctx, history)"]
    Writer["internal/trace\nWriter (append)"]

    File -->|"1. read prior records\n(if file exists)"| Loader
    Loader -->|"2. []provider.Message"| CLI
    CLI -->|"3. append user prompt\n(if provided)"| Runner
    Runner -->|"4. loop.Event stream"| Writer
    Writer -->|"5. append new run records"| File
```

### Core Abstractions & Interfaces

#### 1. History Reconstruction in `internal/trace`

Extend `internal/trace` with a reader/loader API alongside the existing `Writer`:

```text
internal/
└── trace/
    ├── trace.go        # existing SchemaVersion, Record, Writer
    ├── load.go         # LoadHistory, LoadHistoryFromReader, ErrUnsupportedSchema
    ├── trace_test.go   # existing writer tests
    └── load_test.go    # reconstruction, max_steps, crash-recovery, large-line tests
```

Public API in `internal/trace/load.go`:

```go
var (
	// ErrUnsupportedSchema indicates a trace record has an unknown schema_version.
	ErrUnsupportedSchema = errors.New("trace: unsupported schema version")
)

// LoadHistory reconstructs the latest valid conversation transcript from a
// JSONL trace file. If the file does not exist or contains no model requests,
// it returns (nil, nil).
func LoadHistory(path string) ([]provider.Message, error)

// LoadHistoryFromReader reconstructs the latest valid conversation transcript
// from an arbitrary JSONL stream.
func LoadHistoryFromReader(r io.Reader) ([]provider.Message, error)
```

#### 2. Reconstruction Algorithm

Because every `EventModelRequest` already records the full `Request.Messages` snapshot sent to the provider on that turn, reconstructing the latest state requires only a single forward pass over the JSONL stream:

1. **Stream line-by-line without fixed token limits**: Use `bufio.Reader` (`ReadBytes('\n')`) rather than `bufio.Scanner` so large `model_request` records (e.g., multi-file tool outputs) never fail a 64 KiB buffer limit. Skip blank lines; return a line-numbered error on malformed JSON or unsupported `schema_version != SchemaVersion`.
2. **Track the last `model_request` checkpoint**:
   - Whenever `rec.Type == loop.EventModelRequest && rec.Request != nil`, reset the checkpoint:
     - `baseMessages = rec.Request.Messages`
     - `checkpointRunID = rec.RunID`
     - `checkpointStep = rec.Step`
     - `lastResponse = nil`
     - `toolResults = nil`
   - For subsequent records matching `(rec.RunID == checkpointRunID && rec.Step == checkpointStep)`:
     - On `loop.EventModelResponse` (when `rec.Response != nil`): set `lastResponse = rec.Response`.
     - On `loop.EventToolCallResult` (when `rec.ToolResult != nil`): append `*rec.ToolResult` to `toolResults`.
3. **Finalize the tail safely**:
   - If no `model_request` was seen: return `nil, nil`.
   - Start with `history := baseMessages` (cloned).
   - If `lastResponse == nil` (the last run failed or was canceled before the model replied): return `history` as-is.
   - Let `calls := lastResponse.Message.ToolCalls()`.
   - If `len(calls) == 0`: append `lastResponse.Message` and return `history` (normal completed turn).
   - If `len(calls) > 0`:
     - If `len(toolResults) == len(calls)`: append `lastResponse.Message` followed by `provider.NewToolResultMessage(toolResults...)` and return `history` (completed tool turn — e.g., right before `max_steps`).
     - If `len(toolResults) < len(calls)` (process crashed or was canceled mid-tool execution): **roll back** by omitting both `lastResponse.Message` and the partial `toolResults`, returning `history` at the last clean turn boundary so no dangling unanswered tool call is sent to the provider.

#### 3. CLI Integration (`cmd/nano-harness/main.go`)

Add a `--session <path>` flag:

- **Mutual exclusion with `--trace`**: If both `--session` and `--trace` are non-empty, print an error to `stderr` and exit with code `2`. (`--session` automatically appends trajectory records to `<path>`.)
- **Loading history**:
  - When `--session <path>` is set, call `trace.LoadHistory(path)` **before** opening the trace writer for appending.
  - If `--prompt` is non-empty, append `provider.NewTextMessage(provider.RoleUser, *prompt)` to `history`.
  - If `--prompt` is empty:
    - If `len(history) == 0`: print an error (`--prompt is required when starting a new session`) and exit with code `2`.
    - If the last message in `history` has role `RoleTool` or `RoleUser` (e.g., prior run stopped at `max_steps` after tool execution, or failed before model reply): run `Runner.Run(ctx, history)` directly to continue the loop!
    - If the last message in `history` has role `RoleAssistant`: print an error (`session already ended with an assistant reply; pass --prompt to continue`) and exit with code `2`.
- **Helpful `max_steps` hint**:
  - When `errors.Is(runErr, loop.ErrMaxStepsReached)` and `--session <path>` is set, print an actionable hint to `stderr`:
    ```text
    hint: session saved to <path>; resume with: nano-harness --session <path>
    ```

### Edge Cases & Failure Modes

| Scenario | Behavior |
| :--- | :--- |
| `--session` points to a non-existent file | Treated as a new session (`LoadHistory` returns `nil, nil`); requires `--prompt`; creates file + parent dirs on run. |
| `--session` file is corrupted (invalid JSON line) | Fail fast before calling provider; print line number and error to `stderr`; exit `1`. |
| Previous run hit `max_steps` on step N | `LoadHistory` includes step N's assistant tool calls and tool results (`RoleTool` tail). Re-running `nano-harness --session <path>` resumes seamlessly at step 1 of the new run. |
| Previous run was interrupted mid-tool execution (`Ctrl-C`) | Incomplete trailing tool-call turn is rolled back to the last complete checkpoint; provider never sees a dangling `PartToolCall`. |
| Model switched between runs (`--model`) | Allowed; reconstructed `[]provider.Message` is vendor-neutral (`internal/provider`). |
| `--no-tools` used when resuming a tool-using session | History is still loaded; if the last turn is `RoleTool`, `Runner` sends it without tool definitions so the model can synthesize a final text reply. |

## 5. Alternatives & Trade-offs

| Option | Pros | Cons | Decision |
| :--- | :--- | :--- | :--- |
| **Reconstruct from RFC-0005 `.jsonl` trace (`--session`)** | Single source of truth; zero new file formats; works with existing traces; preserves thoughts/signatures and full audit trail. | Trace files are larger than bare message-only snapshots because each `model_request` repeats prior messages. | **Chosen** |
| Separate `session.json` state file alongside `.jsonl` trace | Compact snapshot of `[]provider.Message`; fast to load. | Two files per conversation that can drift out of sync on crash; extra serialization schema to maintain. | Rejected |
| Managed session directory + `--resume <id>` | Shorter CLI invocation (`--resume abc123`). | Requires session index/storage conventions, cleanup/listing UX, and hidden state directory. | Deferred (can layer on top later) |

## 6. Implementation Plan

1. **Implement `internal/trace/load.go`**:
   - Add `ErrUnsupportedSchema`, `LoadHistory(path string)`, and `LoadHistoryFromReader(r io.Reader)`.
   - Implement streaming line-by-line JSONL parsing with `bufio.Reader` (no 64 KiB limit) and the checkpoint + tail-finalization algorithm.
2. **Add unit tests in `internal/trace/load_test.go`**:
   - Cover: missing/empty file, single-run completed turn, multi-run conversation accumulation, `max_steps` termination ending in `RoleTool`, crash/cancel mid-tool rollback, failed `model_request` recovery, preservation of `PartThought` + `ThoughtSignature`, large JSONL lines (>128 KiB), invalid JSON, and unsupported `schema_version`.
3. **Wire `--session` into `cmd/nano-harness/main.go`**:
   - Add `--session` flag and enforce mutual exclusion with `--trace`.
   - Load history before opening `trace.OpenFile(sessionPath, "")`, handle optional `--prompt` continuation rules, and emit the `max_steps` resume hint to `stderr`.
4. **Add CLI integration tests in `cmd/nano-harness/main_test.go`**:
   - Test creating a new session, resuming with a follow-up `--prompt` (verifying prior messages are passed to `Provider.Generate`), resuming after `max_steps` without `--prompt`, rejecting `--session` + `--trace`, and rejecting empty `--prompt` on a completed assistant turn.
5. **Update documentation**:
   - Document `--session` usage and `max_steps` continuation example in `README.md`.
   - Update `rfcs/0006-conversation-sessions-and-resume.md` status and `rfcs/README.md` index upon completion.

## 7. Acceptance Criteria & Verification

- [x] `go test -race ./...` passes across all packages (`internal/trace`, `internal/loop`, `internal/provider`, `internal/tool`, `cmd/nano-harness`).
- [x] `go vet ./...` passes with zero warnings.
- [x] Round-trip multi-turn CLI verification (live or fake provider):
  1. `go run ./cmd/nano-harness --session traces/demo.jsonl --prompt "Remember the code word: MANGO."`
  2. `go run ./cmd/nano-harness --session traces/demo.jsonl --prompt "What was the code word?"` -> replies `MANGO`.
- [x] `max_steps` continuation verification:
  1. Run a tool-using prompt with `--session traces/maxsteps.jsonl --max-steps 2` that hits `max_steps` and prints the resume hint.
  2. Run `go run ./cmd/nano-harness --session traces/maxsteps.jsonl` (without `--prompt`) -> resumes from the saved tool results and completes cleanly.

## 8. Open Questions

- [x] Should `--session <path>` and `--trace <path>` be mutually exclusive (proposed), or should passing both be allowed when they point to different paths? **Decision**: Mutually exclusive (exit code `2` if both are set).
- [x] When resuming a `max_steps` session without `--prompt`, is running `nano-harness --session <path>` directly (proposed) preferred, or would an explicit `--continue` flag feel safer? **Decision**: Running `nano-harness --session <path>` directly resumes without requiring `--continue`.

## 9. Implementation Notes

- **Files added**:
  - `internal/trace/load.go` (`ErrUnsupportedSchema`, `LoadHistory`, `LoadHistoryFromReader`)
  - `internal/trace/load_test.go` (unit tests for reconstruction, `max_steps` `RoleTool` tails, mid-tool rollback, failed `model_request` recovery, `PartThought`/`ThoughtSignature` preservation, >128 KiB lines, and schema/JSON errors)
- **Files modified**:
  - `cmd/nano-harness/main.go` (`--session <path>` flag, mutual exclusion with `--trace`, load-before-open ordering, empty-prompt continuation rules, and `ErrMaxStepsReached` resume hint)
  - `cmd/nano-harness/main_test.go` (CLI integration tests covering session creation, multi-turn resume, `max_steps` continuation without `--prompt`, and flag/validation error cases)
  - `README.md` (documented `--session` usage and `max_steps` continuation)
- **Verification**:
  - `go test -race ./...` and `go vet ./...` passed across all 7 packages.
  - Independent verifier confirmed live multi-turn round-trip (`MANGO` recalled on turn 2) and `--max-steps 1` interruption + seamless `--session <path>` continuation without `--prompt`.
- **Follow-up ideas**:
  - `RFC-0007`: Storage abstraction & database backend (e.g., SQLite).
  - `RFC-0008`: Context compaction & summarization.
  - `RFC-0009`: Conversation branching & time-travel editing.
  - If `ParallelTools` is enabled in the CLI in the future, consider matching/reordering loaded `tool_call_result` records by `CallID` in `internal/trace/load.go`.
