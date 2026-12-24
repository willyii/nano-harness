# RFC-0003: Core Agent Loop & Event Stream

- **Status**: Implemented
- **Author**: WillYii / Antigravity
- **Created**: 2026-12-24
- **Updated**: 2026-12-24
- **Supersedes / Superseded by**: None

## 1. Summary

This RFC defines the core multi-turn agent loop (`internal/loop`) — the heart of `nano-harness`. It orchestrates the `Model -> Action (ToolCall) -> Observation (ToolResult) -> Model` cycle using a consumer-defined `ToolExecutor` interface, emits a structured event stream usable by both the CLI and a future backend service, and enforces deterministic stop conditions (`MaxSteps`, `context.Context` cancellation, and provider stop reasons).

## 2. Problem & Goals

`RFC-0002` gave us a single-turn `provider.Provider` interface and Gemini adapter. To turn an LLM into an agent, we need a clean, transport-agnostic runtime loop that can run multi-step tool-calling trajectories reliably and concurrently across multiple conversations.

- **Consumer-driven tool boundary**: Define the minimal `ToolExecutor` interface that the loop actually needs (`Definitions` + `Execute`), keeping `internal/loop` completely decoupled from concrete local tool implementations (`RFC-0004`).
- **Concurrency-safe, stateless runner**: Make `Runner.Run(ctx, history)` safe for concurrent calls across multiple goroutines/conversations without shared mutable state, and support optional concurrent execution of multiple tool calls within a single turn while preserving deterministic result order.
- **Structured event stream**: Emit typed lifecycle events (`Event`) via a callback so a CLI (`cmd/nano-harness`) or a future HTTP/SSE server (`cmd/server`) can observe thoughts, tool calls, and results without coupling `internal/loop` to stdio or HTTP.
- **Lossless multi-turn fidelity**: Append raw assistant `provider.Message` objects (including `PartThought` and `ThoughtSignature`) directly into the running transcript so Gemini 3.x multi-turn function calling works cleanly.

## 3. Non-Goals

- **No concrete local tools (`read_file`, `list_dir`, `bash`) or tool registry implementation** — deferred to `RFC-0004`.
- **No CLI wiring yet** — `RFC-0003` is verified through thorough unit tests with mock providers and mock tools; CLI integration lands in `RFC-0004` once real tools exist.
- **No streaming token output** — uses the synchronous `provider.Provider.Generate` contract from `RFC-0002`.
- **No context compaction, persistent storage, or disk tracing** — deferred to dedicated future RFCs.
- **No automatic LLM retry/backoff or human-in-the-loop approval prompts** — keep the v0 state machine small and transparent.

## 4. Proposed Design

### Architecture & Loop Diagrams

#### Component Boundaries & Event Stream

```mermaid
flowchart LR
    Caller["Caller\n(CLI / Future HTTP+SSE Server)"]
    Runner["internal/loop\nRunner"]
    Provider["internal/provider\nProvider (RFC-0002)"]
    ToolExec["loop.ToolExecutor\n(Consumer Interface)"]
    ToolReg["internal/tool\nRegistry (RFC-0004)"]
    Observer["EventHandler\n(OnEvent Callback)"]

    Caller -->|"Run(ctx, history)"| Runner
    Runner -->|"Generate(ctx, req)"| Provider
    Runner -->|"Definitions() / Execute()"| ToolExec
    ToolReg -.->|"implements implicitly"| ToolExec
    Runner -->|"Event stream\n(run/turn/model/tool)"| Observer
    Observer -.->|"renders / streams"| Caller
```

#### Core Agent Loop State Machine

```mermaid
flowchart TD
    Start(["Run(ctx, history)"]) --> Init["Clone history\nEmit EventRunStarted"]
    Init --> CheckStep{"step <= MaxSteps?"}

    CheckStep -- "No" --> MaxSteps["Emit EventRunCompleted\n(StopReasonMaxSteps)"]
    MaxSteps --> ReturnErr(["Return partial Result + ErrMaxStepsReached"])

    CheckStep -- "Yes" --> CheckCtx{"ctx.Err() != nil?"}
    CheckCtx -- "Yes" --> Canceled["Emit EventRunCompleted\n(StopReasonCanceled)"]
    Canceled --> ReturnCtxErr(["Return partial Result + ctx.Err()"])

    CheckCtx -- "No" --> TurnStart["Emit EventTurnStarted\nCall Provider.Generate(ctx, req)"]
    TurnStart --> GenOK{"Generate succeeded?"}

    GenOK -- "No" --> GenErr["Emit EventRunCompleted\n(StopReasonCanceled / StopReasonError)"]
    GenErr --> ReturnGenErr(["Return partial Result + err"])

    GenOK -- "Yes" --> AppendMsg["Sum Usage + Append resp.Message\n(keep PartThought & ThoughtSignature)\nEmit EventModelResponse"]
    AppendMsg --> HasTools{"resp.Message.ToolCalls() > 0?"}

    HasTools -- "No" --> Done["Map StopReason\n(completed / max_tokens / safety)\nEmit EventRunCompleted"]
    Done --> ReturnOK(["Return Result, nil"])

    HasTools -- "Yes" --> ExecTools["Execute ToolCalls\n(Sequential or Parallel, ordered)\nEmit EventToolCallStart / Result"]
    ExecTools --> AppendToolRes["Append ToolResultMessage\n(tool errors fed back as IsError: true)"]
    AppendToolRes --> NextStep["step++"]
    NextStep --> CheckStep
```

### Core Abstractions & Interfaces

#### Package Layout

```text
internal/
└── loop/
    ├── events.go       # Structured EventType, Event, and EventHandler types
    ├── loop.go         # ToolExecutor interface, Options, StopReason, Result, Runner
    └── loop_test.go    # Unit tests (multi-turn, parallel tools, max steps, cancel, errors, race)
```

*(Depends only on `internal/provider` and the Go standard library. Zero `os.Stdin`/`os.Stdout` usage.)*

#### Consumer Tool Interface (`internal/loop/loop.go`)

```go
package loop

import (
	"context"
	"errors"

	"github.com/WillYii/nano-harness/internal/provider"
)

var (
	ErrNilProvider    = errors.New("loop: provider must not be nil")
	ErrEmptyHistory   = errors.New("loop: initial history must contain at least one message")
	ErrMaxStepsReached = errors.New("loop: reached maximum step limit")
)

// ToolExecutor exposes callable tools to the agent loop.
// Concrete registries (such as internal/tool.Registry in RFC-0004) satisfy this
// interface implicitly without importing internal/loop.
type ToolExecutor interface {
	Definitions() []provider.ToolDefinition
	Execute(ctx context.Context, call provider.ToolCall) provider.ToolResult
}
```

#### Structured Events (`internal/loop/events.go`)

```go
package loop

import (
	"time"

	"github.com/WillYii/nano-harness/internal/provider"
)

type EventType string

const (
	EventRunStarted     EventType = "run_started"
	EventTurnStarted    EventType = "turn_started"
	EventModelResponse  EventType = "model_response"
	EventToolCallStart  EventType = "tool_call_start"
	EventToolCallResult EventType = "tool_call_result"
	EventRunCompleted   EventType = "run_completed"
)

type Event struct {
	Type       EventType
	Step       int
	Timestamp  time.Time
	Response   *provider.Response   // set for EventModelResponse
	ToolCall   *provider.ToolCall   // set for EventToolCallStart
	ToolResult *provider.ToolResult // set for EventToolCallResult
	StopReason StopReason           // set for EventRunCompleted
	Err        error                // set for EventRunCompleted on error/cancel/max_steps
}

// EventHandler receives lifecycle events during a Run.
// Handlers are invoked synchronously; when ParallelTools is enabled,
// tool events are serialized so handlers do not need internal locking.
type EventHandler func(Event)
```

#### Runner, Options & Result (`internal/loop/loop.go`)

```go
const DefaultMaxSteps = 10

type StopReason string

const (
	StopReasonCompleted StopReason = "completed"
	StopReasonMaxSteps  StopReason = "max_steps"
	StopReasonMaxTokens StopReason = "max_tokens"
	StopReasonSafety    StopReason = "safety"
	StopReasonCanceled  StopReason = "canceled"
	StopReasonError     StopReason = "error"
)

type Options struct {
	Model         string
	SystemPrompt  string
	MaxSteps      int          // defaults to DefaultMaxSteps (10) when <= 0
	ParallelTools bool         // execute multiple tool calls in a single turn concurrently
	Temperature   *float32
	MaxTokens     int32
	OnEvent       EventHandler // optional observer callback
}

type Result struct {
	FinalMessage provider.Message
	Messages     []provider.Message // full transcript (cloned initial history + all loop turns)
	Steps        int
	StopReason   StopReason
	Usage        provider.Usage     // summed across all model turns
}

type Runner struct { /* immutable after New */ }

func New(p provider.Provider, tools ToolExecutor, opts Options) (*Runner, error)
func (r *Runner) Run(ctx context.Context, history []provider.Message) (Result, error)
```

### Behavior & Data Flow

1. **Initialization**:
   - `New` validates `p != nil` (`ErrNilProvider`) and sets `MaxSteps = DefaultMaxSteps` when `opts.MaxSteps <= 0`. `tools` may be `nil` (runs as a tool-less conversation).
   - `Run` validates `len(history) > 0` (`ErrEmptyHistory`), clones `history` into a local working transcript so caller slices are never mutated, and emits `EventRunStarted`.
2. **Turn Loop** (for `step := 1; step <= maxSteps; step++`):
   - Check `ctx.Err()` before starting the turn; if canceled/expired, emit `EventRunCompleted` (`StopReasonCanceled`, `ctx.Err()`) and return partial `Result` + `ctx.Err()`.
   - Emit `EventTurnStarted` (`Step: step`).
   - Build `provider.Request` with `Model`, `SystemPrompt`, current `Messages`, `Tools` (from `tools.Definitions()` if `tools != nil`), `Temperature`, and `MaxTokens`.
   - Call `resp, err := r.provider.Generate(ctx, req)`.
     - On error: map `context.Canceled`/`context.DeadlineExceeded` to `StopReasonCanceled`, otherwise `StopReasonError`; emit `EventRunCompleted` and return partial `Result` + error.
   - Accumulate `resp.Usage` into total `Usage`, append `resp.Message` verbatim (preserving `PartThought` and `ThoughtSignature`) to the transcript, and emit `EventModelResponse`.
   - Inspect tool calls via `calls := resp.Message.ToolCalls()`:
     - If `len(calls) == 0`:
       - Map `resp.StopReason` (`StopReasonMaxTokens` -> `StopReasonMaxTokens`, `StopReasonSafety` -> `StopReasonSafety`, otherwise `StopReasonCompleted`), set `FinalMessage = resp.Message`, emit `EventRunCompleted`, and return `Result, nil`.
     - If `len(calls) > 0`:
       - Execute every `ToolCall` (sequentially by default, or concurrently with goroutines when `ParallelTools == true`, collecting results in the **exact original order** of `calls`).
       - Emit `EventToolCallStart` before each execution and `EventToolCallResult` after each completes (serialized under a mutex when parallel so `OnEvent` is always race-free).
       - Append `provider.NewToolResultMessage(results...)` to the transcript and continue to the next step.
3. **Max Steps Exhausted**:
   - If the loop completes `maxSteps` turns and the last turn still requested tool calls, emit `EventRunCompleted` (`StopReasonMaxSteps`, `ErrMaxStepsReached`) and return partial `Result` (including the full transcript so far) alongside `ErrMaxStepsReached`.

### Edge Cases & Failure Modes

- **Tool execution errors**: `ToolExecutor.Execute` returns `provider.ToolResult` (with `IsError: true` on failure) rather than aborting the loop, allowing the model to inspect the error and recover on the next turn.
- **Model emits tool calls when `tools == nil`**: Synthesize an error `provider.ToolResult{CallID: call.ID, Name: call.Name, Content: map[string]any{"error": "no tools are configured"}, IsError: true}` and feed it back so the model can finish gracefully instead of panicking.
- **Context canceled during tool execution**: Check `ctx.Err()` after tool execution before starting the next provider turn so canceled runs terminate promptly.
- **Concurrent `Run` invocations**: `Runner` holds only immutable configuration and interfaces; every `Run` call allocates its own transcript, usage counters, and step state (verified under `go test -race`).
- **Event handler safety**: `OnEvent == nil` is a safe no-op; `Event` pointers (`Response`, `ToolCall`, `ToolResult`) point to copied values so observers cannot corrupt loop state.

## 5. Alternatives & Trade-offs

| Option | Pros | Cons | Decision |
| :--- | :--- | :--- | :--- |
| **Consumer-defined `loop.ToolExecutor` interface (separate from `RFC-0004`)** | Idiomatic Go ("accept interfaces, return structs"); prevents over-engineering tools; `internal/loop` has zero dependency on `internal/tool`; trivial to unit-test with mocks | CLI end-to-end tool demo waits until `RFC-0004` | **Chosen** |
| **Combine Loop + Local Tools into one RFC** | Fewer RFC documents | Mixes two distinct design domains (state machine vs. OS/filesystem security); larger diff to review | Rejected |
| **Push events over a `chan Event` instead of `OnEvent func(Event)`** | Idiomatic for async consumers | Easy to deadlock if caller forgets to drain channel; harder to guarantee ordering | Rejected (HTTP/SSE server can wrap `OnEvent` into a channel later) |

## 6. Implementation Plan

1. Implement structured event types in `internal/loop/events.go`.
2. Implement `ToolExecutor`, `Options`, `StopReason`, `Result`, and `Runner` (including sequential & ordered parallel tool execution) in `internal/loop/loop.go`.
3. Write comprehensive race-checked unit tests in `internal/loop/loop_test.go` covering:
   - single-turn completion (no tool calls),
   - multi-turn `Model -> Tool -> Model -> Final Answer` preserving `PartThought` and `ThoughtSignature`,
   - multiple tool calls in one turn (both sequential and `ParallelTools: true` verifying deterministic order),
   - tool error (`IsError: true`) fed back to model for recovery,
   - `MaxSteps` exhaustion returning partial transcript + `ErrMaxStepsReached`,
   - `context.Context` cancellation before model call and during tool call,
   - `tools == nil` handling,
   - concurrent `Runner.Run` calls across goroutines under `-race`,
   - exact event sequence verification via `OnEvent`.

## 7. Acceptance Criteria & Verification

- [x] `gofmt -l .` outputs nothing.
- [x] `go vet ./...` exits 0 with no warnings.
- [x] `go test -race -count=1 -v ./...` passes completely offline, including all `internal/loop` unit and concurrency tests.
- [x] Dependency boundary check: `go list -f '{{.Imports}}' ./internal/loop` confirms `internal/loop` imports only stdlib and `internal/provider` (no `google.golang.org/genai`, no `os`, no `internal/tool`).
- [x] `git status` confirms no secrets or `.env` files are tracked.

## 8. Open Questions

- [x] Confirm splitting Loop (`RFC-0003`) before Local Tools (`RFC-0004`) using a consumer-defined `ToolExecutor` interface.
- [x] Confirm default `MaxSteps = 10` and `ParallelTools = false` by default (opt-in concurrent tool execution per `Runner`).
- [x] Confirm using synchronous `OnEvent func(Event)` callback (rather than a Go channel) for v0 event observation.

## 9. Implementation Notes

- **Files added**:
  - `internal/loop/events.go`: `EventType`, `Event`, and `EventHandler` definitions.
  - `internal/loop/loop.go`: `ToolExecutor`, `Options`, `StopReason`, `Result`, immutable `Runner`, `New`, and `(*Runner).Run` with deep cloning of history/requests/events, ordered sequential & parallel tool execution, serialized `OnEvent` dispatch, `tools == nil` error synthesis, and prompt `ctx.Err()` checks before each turn and after tool execution.
  - `internal/loop/loop_test.go`: Offline unit and `-race` tests covering validation/defaults, single-turn stop reasons, multi-turn `PartThought`/`ThoughtSignature` preservation & `Usage` accumulation, sequential and barrier-verified parallel tool execution ordering, tool error recovery, `MaxSteps` exhaustion, context cancellation/provider errors, `tools == nil` handling, immutability guarantees, concurrent `Runner.Run` calls, and exact event sequences.
- **Verification**: All acceptance criteria passed (`gofmt -l .`, `go vet ./...`, `go test -race -count=1 -v ./...`, `go list -f '{{.Imports}}' ./internal/loop` -> `[context errors github.com/WillYii/nano-harness/internal/provider slices sync time]`, and clean `git status`).
- **Next step**: Implement `RFC-0004` (`internal/tool` local tools & CLI loop integration).
