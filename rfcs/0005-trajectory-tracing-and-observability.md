# RFC-0005: Trajectory Tracing & Prompt Observability

- **Status**: Implemented
- **Author**: WillYii / Antigravity
- **Created**: 2026-12-24
- **Updated**: 2026-12-24
- **Supersedes / Superseded by**: None

## 1. Summary

This RFC adds lightweight, structured **trajectory tracing** (`internal/trace`) on top of the existing `internal/loop` event stream (`RFC-0003`). By introducing a dedicated `EventModelRequest` event carrying a cloned `*provider.Request` snapshot and a zero-dependency JSONL `trace.Writer` (append-friendly so a full multi-turn conversation can live in one file), every agent run can record the exact prompts, tool definitions, model responses (including `PartThought` and `ThoughtSignature`), tool calls/results, token usage, and stop reasons to disk for prompt debugging, auditing, and future replay/evaluation.

## 2. Problem & Goals

With `RFC-0004`, `nano-harness` runs multi-turn tool-using loops end-to-end from the CLI, and `--verbose` prints concise step summaries to `stderr`. However, developers cannot yet inspect the **exact payload sent to the model** on each turn (full message transcript, system prompt, tool schemas, prior thoughts/signatures) or persist full run trajectories for offline inspection.

- **Exact prompt & context visibility**: Expose the full `provider.Request` sent to the model on every turn via `loop.Event` so debugging prompt assembly and multi-turn state requires zero guesswork.
- **Unified event-stream JSONL format**: Record the complete lifecycle (`run_started`, `turn_started`, `model_request`, `model_response`, `tool_call_start`, `tool_call_result`, `run_completed`) in a single versioned, append-only `.jsonl` file per conversation (one JSON object per line) that works cleanly with `jq`, `grep`, and future replay/eval tools.
- **Minimal, decoupled runtime footprint**: Keep `internal/trace` strictly stdlib + `internal/loop` + `internal/provider` with zero external observability SDKs; when `--trace` is not passed, tracing has zero I/O overhead.
- **Composable CLI ergonomics**: Add `--trace <path>` to `cmd/nano-harness` so `--trace`, `--verbose`, and `--show-thoughts` can be combined freely without interfering with clean `stdout` output.

## 3. Non-Goals

- **No OpenTelemetry (OTel), Langfuse, or remote telemetry exporters** — keep v0 strictly local JSONL files with zero extra dependencies.
- **No interactive Web UI / trace viewer** — `jq` and plain text editors suffice for v0; a viewer or replay CLI belongs in a follow-up RFC.
- **No raw HTTP wire-level logging inside `internal/provider/gemini`** — tracing captures the vendor-neutral `provider.Request` and `provider.Response` contract so it stays portable across future providers.
- **No automatic secret redaction engine for arbitrary tool outputs** — `GEMINI_API_KEY` is already excluded from `provider.Request` and stripped from `bash` (`RFC-0004`); broader PII/secret scrubbing is deferred to a future security RFC.
- **No trajectory replay or evaluation runner** — this RFC defines the durable `.jsonl` schema that future eval/replay RFCs will consume.

## 4. Proposed Design

### Architecture & Data Flow

```mermaid
flowchart LR
    CLI["cmd/nano-harness\n(--trace, --verbose, --show-thoughts)"]
    Runner["internal/loop\nRunner"]
    Provider["internal/provider\nProvider"]
    Tools["internal/tool\nRegistry"]
    FanOut["EventHandler Fan-out\n(stderr + trace.Writer)"]
    Trace["internal/trace\nJSONL Writer"]
    File[("trace.jsonl\n(1 event per line)")]

    CLI -->|"Run(ctx, history)"| Runner
    Runner -->|"Generate(ctx, req)"| Provider
    Runner -->|"Execute(ctx, call)"| Tools
    Runner -->|"Event\n(model_request includes *provider.Request)"| FanOut
    FanOut -->|"--verbose / --show-thoughts"| CLI
    FanOut -->|"Record(event)"| Trace
    Trace -->|"flush JSON line"| File
```

### Core Abstractions & Interfaces

#### 1. Backwards-Compatible Addition to `internal/loop`

Add a 7th event type (`EventModelRequest`) and an optional `Request` field to `loop.Event` in `internal/loop/events.go` (giving clean symmetry between `model_request` / `model_response` and `tool_call_start` / `tool_call_result`):

```go
const (
	EventRunStarted     EventType = "run_started"
	EventTurnStarted    EventType = "turn_started"
	EventModelRequest   EventType = "model_request"
	EventModelResponse  EventType = "model_response"
	EventToolCallStart  EventType = "tool_call_start"
	EventToolCallResult EventType = "tool_call_result"
	EventRunCompleted   EventType = "run_completed"
)

type Event struct {
	Type       EventType
	Step       int
	Timestamp  time.Time
	Request    *provider.Request    // set for EventModelRequest (cloned snapshot sent to Provider.Generate)
	Response   *provider.Response   // set for EventModelResponse
	ToolCall   *provider.ToolCall   // set for EventToolCallStart
	ToolResult *provider.ToolResult // set for EventToolCallResult
	StopReason StopReason           // set for EventRunCompleted
	Err        error                // set for EventRunCompleted on error/cancel/max_steps
}
```

In `internal/loop/loop.go`:
- Emit `EventTurnStarted` (`Step: step`), then build `req := r.buildRequest(transcript)` and emit `EventModelRequest` with a cloned copy (`cloneRequest(req)`) right before calling `Provider.Generate(ctx, req)` so observers cannot mutate the request sent to the provider.
- Update existing `internal/loop/loop_test.go` event-sequence assertions to include `EventModelRequest` between `EventTurnStarted` and `EventModelResponse`.

#### 2. Package Layout (`internal/trace`)

```text
internal/
└── trace/
    ├── trace.go       # SchemaVersion, Record, Writer, NewWriter, OpenFile, Record/Handler, Close
    └── trace_test.go  # JSONL round-trip, schema fields, error handling, concurrency tests
```

*(Depends only on Go stdlib, `internal/loop`, and `internal/provider`.)*

#### 3. JSONL Schema & `trace.Writer` (`internal/trace/trace.go`)

```go
package trace

import (
	"io"
	"time"

	"github.com/WillYii/nano-harness/internal/loop"
	"github.com/WillYii/nano-harness/internal/provider"
)

const SchemaVersion = 1

// Record is the JSONL wire representation of a single loop.Event.
type Record struct {
	SchemaVersion int                  `json:"schema_version"`
	RunID         string               `json:"run_id"`
	Seq           int                  `json:"seq"`
	Timestamp     time.Time            `json:"timestamp"`
	Step          int                  `json:"step"`
	Type          loop.EventType       `json:"type"`
	Request       *provider.Request    `json:"request,omitempty"`
	Response      *provider.Response   `json:"response,omitempty"`
	ToolCall      *provider.ToolCall   `json:"tool_call,omitempty"`
	ToolResult    *provider.ToolResult `json:"tool_result,omitempty"`
	StopReason    loop.StopReason      `json:"stop_reason,omitempty"`
	Error         string               `json:"error,omitempty"`
}

// Writer encodes loop.Event values as newline-delimited JSON (JSONL).
type Writer struct { /* mutex-guarded encoder + optional owned file + first write error */ }

func NewWriter(w io.Writer, runID string) (*Writer, error)
func OpenFile(path string, runID string) (*Writer, error) // creates parent dirs; opens in append mode (one file per conversation)

func (w *Writer) Record(ev loop.Event) // implements loop.EventHandler
func (w *Writer) Err() error           // returns the first encoding/write error, if any
func (w *Writer) Close() error         // flushes and closes owned file (if opened via OpenFile)
```

- **Run ID**: Generated with `crypto/rand` (e.g., 16-char hex string) when `runID == ""`, allowing multiple runs or external tools to correlate records cleanly.
- **JSON tags on `provider` types**: Add explicit `snake_case` `json:"..."` tags on `provider.Request`, `provider.Response`, `provider.Message`, `provider.Part`, `provider.ToolCall`, `provider.ToolResult`, `provider.ToolDefinition`, and `provider.Usage` in `internal/provider/provider.go` so the JSONL output is clean, readable, and stable (note: `[]byte` `ThoughtSignature` encodes as standard base64 in JSON for lossless persistence).
- **Immediate flushing**: Flush the underlying buffered writer (or encode directly per line) on each `Record(ev)` so partial trajectories are preserved on disk even if a run is interrupted via `Ctrl+C` or crashes mid-loop.

#### 4. CLI Integration (`cmd/nano-harness/main.go`)

- Add `--trace <path>` flag (default `""`, disabled):
  - When set, opens `trace.OpenFile(*tracePath, "")` in append mode (`os.O_CREATE|os.O_WRONLY|os.O_APPEND`) so all runs belonging to the same conversation can accumulate in one conversation trace file (distinguished by `run_id`), defers `Close()`, and composes `w.Record` alongside the existing `--verbose` / `--show-thoughts` `OnEvent` handler.
  - After `runner.Run` finishes, check `w.Err()` and `w.Close()` and report any trace I/O error clearly to `stderr`.
- Add `traces/` to `.gitignore` so local debug traces are never accidentally committed.

### Behavior & Data Flow

1. User runs `go run ./cmd/nano-harness --trace traces/conv-001.jsonl --verbose --prompt "..."`.
2. `cmd/nano-harness` creates a `trace.Writer` via `trace.OpenFile` (append mode) and wires a combined `OnEvent` callback (`traceWriter.Record` + `stderr` logger).
3. On each turn, `loop.Runner` emits `EventTurnStarted`, constructs `req`, emits `EventModelRequest` with a cloned `Request`, and calls `Provider.Generate`.
4. `trace.Writer` appends one complete JSON line per event (`run_started`, `turn_started`, `model_request`, `model_response`, `tool_call_start`, `tool_call_result`, `run_completed`) and flushes immediately.
5. Developer inspects the exact prompt sent on step 2 with standard CLI tools, e.g.:
   ```bash
   jq 'select(.type == "model_request" and .step == 2) | .request' traces/conv-001.jsonl
   ```

### Edge Cases & Failure Modes

- **Write error mid-run (e.g., disk full or closed writer)**: `Record(ev)` records the first error internally without panicking or aborting the agent loop; caller checks `w.Err()` / `w.Close()` at run completion.
- **Interrupted run (`Ctrl+C` / timeout)**: Because each JSONL record is flushed as events arrive, every completed step prior to cancellation plus the final `run_completed` (`StopReasonCanceled`) event is safely persisted.
- **Concurrent `Record` calls**: Guarded by an internal `sync.Mutex` so `Writer` is safe even if shared or called concurrently (verified under `-race`).
- **Mutation isolation**: `Event.Request` is deep-cloned (`Messages`, `Tools`, `Temperature`) before emission so neither `trace.Writer` nor any custom `OnEvent` handler can mutate the request sent to `Provider.Generate`.
- **Large tool outputs / binary signatures**: Tool outputs are already bounded by `RFC-0004` (`32 KiB` / `16 KiB`); `ThoughtSignature` (`[]byte`) serializes cleanly as base64 without corrupting JSON.

## 5. Alternatives & Trade-offs

| Option | Pros | Cons | Decision |
| :--- | :--- | :--- | :--- |
| **Event-stream JSONL Tracer (`EventModelRequest` + `internal/trace`)** | Single unified timeline covering prompts, model responses, tool calls/results, stop reasons, and errors; clean symmetry (`model_request`/`model_response`); append-friendly one file per conversation; zero extra dependencies | Requires adding `EventModelRequest` + `Request` to `loop.Event` and JSON tags on `internal/provider` structs | **Chosen** |
| **`Provider` Decorator Wrapper (`loggingProvider`)** | Zero changes to `internal/loop` | Captures only `Request`/`Response` pairs; misses `tool_call_start`/`tool_call_result`, `run_started`/`run_completed`, and `StopReason` unless stitched together separately | Rejected |
| **OpenTelemetry / External Tracing Backend (OTel, Langfuse)** | Rich production dashboards out of the box | Heavy dependency tree and setup overhead; violates `nano-harness`'s minimal, hackable, offline-first ethos | Rejected (can be added as a separate `OnEvent` adapter later) |

## 6. Implementation Plan

1. Add clean `snake_case` `json` struct tags to `internal/provider/provider.go` (and verify JSON round-trip in `internal/provider/provider_test.go`).
2. Add `EventModelRequest` and `Request *provider.Request` to `loop.Event` in `internal/loop/events.go`, emit `EventModelRequest` with a cloned `Request` before `Provider.Generate` in `internal/loop/loop.go`, and update/expand unit tests in `internal/loop/loop_test.go`.
3. Implement `internal/trace/trace.go` and race-checked unit tests in `internal/trace/trace_test.go`.
4. Wire `--trace <path>` into `cmd/nano-harness/main.go` (with `EventHandler` fan-out), add offline CLI tests in `cmd/nano-harness/main_test.go`, add `traces/` to `.gitignore`, and update `README.md` (examples + check off Roadmap item for tracing / trajectory logging).

## 7. Acceptance Criteria & Verification

- [x] `gofmt -l .` outputs nothing.
- [x] `go vet ./...` exits 0 with no warnings.
- [x] `go test -race -count=1 -v ./...` passes completely offline, covering:
  - `provider` JSON serialization round-trip (including `PartThought`, `ThoughtSignature`, `ToolCall`, `ToolResult`),
  - `loop` emitting `EventModelRequest` with a cloned `Event.Request` without mutating provider input,
  - `trace.Writer` writing valid, sequential, schema-versioned JSONL records in append mode (preserving prior runs in the same conversation file), handling write errors safely, and concurrent safety under `-race`,
  - `cmd/nano-harness --trace <path>` producing a readable JSONL trajectory file alongside `--verbose` and `--show-thoughts`.
- [x] Dependency boundary check: `go list -f '{{.Imports}}' ./internal/trace` confirms only Go stdlib, `internal/loop`, and `internal/provider` (no `google.golang.org/genai`, no external SDKs).
- [x] `git status` confirms no secrets, `.env`, or local `traces/` files are tracked.

## 8. Open Questions

- [x] Introduce a 7th event type (`EventModelRequest = "model_request"`) carrying `Request *provider.Request` for clean symmetry with `EventModelResponse`.
- [x] Use one JSONL file per conversation: `trace.OpenFile` opens in append mode (`os.O_CREATE|os.O_WRONLY|os.O_APPEND`) so multi-turn conversation history stays in one file (distinguished per run via `run_id`).
- [x] Add `traces/` to `.gitignore` so local debug traces are never accidentally committed.

## 9. Implementation Notes

- **Files added**:
  - `internal/trace/trace.go`: `SchemaVersion = 1`, `Record`, mutex-guarded `Writer` (`NewWriter`, append-mode `OpenFile`, `Record`, `Err`, idempotent `Close`, 16-char hex `run_id`, per-line `bufio.Writer` flush, first-error retention).
  - `internal/trace/trace_test.go`: Offline unit and `-race` tests covering JSONL round-trip, schema fields, parent-dir creation & multi-run append, write error capture, and concurrent `Record` calls.
- **Files modified**:
  - `internal/provider/provider.go` & `provider_test.go`: Added `snake_case` `json` struct tags across all provider types and added `TestJSONRoundTrip` (including `PartThought`, base64 `ThoughtSignature`, `ToolCall`, `ToolResult`, `Usage`).
  - `internal/loop/events.go`, `loop.go`, `loop_test.go`: Added `EventModelRequest = "model_request"` and `Event.Request *provider.Request`, emitting a deep-cloned `Request` right before `Provider.Generate`, with updated event-sequence and mutation-isolation tests.
  - `cmd/nano-harness/main.go`, `main_test.go`, `README.md`: Wired `--trace <path>` alongside `--verbose` and `--show-thoughts`, added offline CLI trace tests (including multi-run append), documented `--trace` + `jq` usage, and checked off tracing in the Roadmap (`traces/` already ignored in `.gitignore`).
- **Verification**: All acceptance checks passed (`gofmt -l .`, `go vet ./...`, `go test -race -count=1 -v ./...`, `go list -f '{{.Imports}}' ./internal/trace`, clean `git status`).
- **Follow-up ideas**: Trajectory replay/evaluation harness, interactive multi-turn CLI REPL, progressive-disclosure `internal/skill` loader, or permission/approval hooks for write tools.
