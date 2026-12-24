# RFC-0002: Model Provider Interface & Gemini Adapter

- **Status**: Implemented
- **Author**: WillYii / Antigravity
- **Created**: 2026-12-24
- **Updated**: 2026-12-24
- **Supersedes / Superseded by**: None

## 1. Summary

This RFC defines a vendor-neutral model provider abstraction (`internal/provider`) covering messages, reasoning/thought parts, tool definitions, and tool calls/results, along with our first concrete adapter (`internal/provider/gemini`) backed by the official Google Gen AI Go SDK (`google.golang.org/genai`). It also adds a single-turn `--prompt` flag to `cmd/nano-harness` so live Gemini connectivity can be verified from the command line.

## 2. Problem & Goals

`RFC-0001` established the Go layout and config loader, but `nano-harness` cannot yet talk to an LLM. Before building the multi-turn agent loop (`RFC-0003`), we need a clean, testable boundary between the harness runtime and model vendors.

- **Vendor-neutral core contract**: Keep all `google.golang.org/genai` types strictly isolated inside `internal/provider/gemini` so `internal/loop` (`RFC-0003`) and future providers (OpenAI, Anthropic, etc.) depend only on `internal/provider`.
- **First-class reasoning & multi-turn tool-calling fidelity**: Model responses as ordered `Parts` supporting text, thought traces (`Thought`), opaque `ThoughtSignature` round-tripping (required by Gemini 3.x multi-turn function calling), `ToolCall`, and `ToolResult`.
- **Offline testability + live smoke check**: Test request/response translation and HTTP round-trips fully offline without spending API quota, while adding a single-turn `--prompt` CLI flag to verify real Gemini calls.
- **Minimal, maintainable Gemini integration**: Use the official `google.golang.org/genai` SDK instead of hand-rolling REST schemas and auth handling.

## 3. Non-Goals

- **No streaming (`GenerateStream` / SSE)** — v0 is synchronous request/response only; streaming will be introduced in a dedicated future RFC when needed for CLI/frontend UX.
- **No agent loop, retry loop, or tool execution** — deferred to `RFC-0003`.
- **No other model providers** (OpenAI, Anthropic, Ollama) — interfaces are designed to support them, but only Gemini is implemented here.
- **No multimodal inputs** (images, audio, PDFs) — text, thoughts, and tool calls/results only in v0.
- **No automatic retry/backoff policy or rate limiter** — keep transport behavior transparent and predictable for now; callers see explicit errors.

## 4. Proposed Design

### Core Abstractions & Interfaces

#### Package Layout

```text
internal/
└── provider/
    ├── provider.go           # Provider interface, Message/Part/Tool/Request/Response types & helpers
    ├── provider_test.go      # Unit tests for helpers and request validation
    └── gemini/
        ├── gemini.go         # Gemini Provider implementation using google.golang.org/genai
        ├── convert.go        # Bidirectional mapping between provider types and genai types
        └── gemini_test.go    # Offline unit + httptest.Server tests (plus opt-in live test)
```

*(Also updates `go.mod` / `go.sum` with `google.golang.org/genai` and extends `cmd/nano-harness/main.go` + `main_test.go` with `--prompt`.)*

#### Vendor-Neutral Types (`internal/provider/provider.go`)

```go
package provider

import (
	"context"
	"errors"
)

var (
	ErrMissingAPIKey  = errors.New("provider: missing API key")
	ErrEmptyMessages  = errors.New("provider: request must contain at least one message")
	ErrInvalidRequest = errors.New("provider: invalid request")
)

// Provider executes a single non-streaming model turn.
type Provider interface {
	Generate(ctx context.Context, req Request) (Response, error)
}

type Role string

const (
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
	RoleTool      Role = "tool"
)

type PartKind string

const (
	PartText       PartKind = "text"
	PartThought    PartKind = "thought"
	PartToolCall   PartKind = "tool_call"
	PartToolResult PartKind = "tool_result"
)

type Part struct {
	Kind             PartKind
	Text             string      // populated for PartText and PartThought
	ToolCall         *ToolCall   // populated for PartToolCall
	ToolResult       *ToolResult // populated for PartToolResult
	ThoughtSignature []byte      // opaque vendor reasoning signature; echoed back verbatim on multi-turn calls
}

type ToolCall struct {
	ID   string
	Name string
	Args map[string]any
}

type ToolResult struct {
	CallID  string
	Name    string
	Content map[string]any // structured tool output payload
	IsError bool
}

type Message struct {
	Role  Role
	Parts []Part
}

// ToolDefinition describes a callable tool using standard JSON Schema.
type ToolDefinition struct {
	Name        string
	Description string
	Parameters  map[string]any // JSON Schema object (e.g., {"type": "object", "properties": ...})
}

type Request struct {
	Model        string // optional override; falls back to provider default model
	SystemPrompt string
	Messages     []Message
	Tools        []ToolDefinition
	Temperature  *float32
	MaxTokens    int32
}

type StopReason string

const (
	StopReasonEndTurn   StopReason = "end_turn"
	StopReasonToolCalls StopReason = "tool_calls"
	StopReasonMaxTokens StopReason = "max_tokens"
	StopReasonSafety    StopReason = "safety"
	StopReasonUnknown   StopReason = "unknown"
)

type Usage struct {
	InputTokens   int32
	OutputTokens  int32
	ThoughtTokens int32
	TotalTokens   int32
}

type Response struct {
	Message    Message
	StopReason StopReason
	Usage      Usage
	Model      string
}
```

Convenience helpers on `Message`:
- `NewTextMessage(role Role, text string) Message`
- `NewToolResultMessage(results ...ToolResult) Message`
- `(m Message) Text() string` — joins all `PartText` parts.
- `(m Message) Thoughts() string` — joins all `PartThought` parts.
- `(m Message) ToolCalls() []ToolCall` — returns all `PartToolCall` parts in order.

#### Gemini Adapter (`internal/provider/gemini`)

```go
package gemini

type Options struct {
	APIKey       string
	DefaultModel string
	HTTPClient   *http.Client // optional; allows offline httptest verification
	BaseURL      string       // optional; overrides Gemini API endpoint for testing
}

type Client struct { /* wraps *genai.Client and defaultModel */ }

func New(ctx context.Context, opts Options) (*Client, error)
func (c *Client) Generate(ctx context.Context, req provider.Request) (provider.Response, error)
```

### Behavior & Data Flow

#### Conversion Mapping (`internal/provider/gemini/convert.go`)
1. **Model selection**: Use `req.Model` if non-empty, otherwise `c.defaultModel`. Return `provider.ErrInvalidRequest` if still empty.
2. **System prompt**: If `req.SystemPrompt != ""`, set `GenerateContentConfig.SystemInstruction`.
3. **Tools**: Map each `provider.ToolDefinition` to `&genai.FunctionDeclaration{Name, Description, ParametersJsonSchema: def.Parameters}` inside a single `&genai.Tool{FunctionDeclarations: ...}`.
4. **Messages -> `[]*genai.Content`**:
   - `RoleUser` -> `genai.RoleUser` (`"user"`)
   - `RoleAssistant` -> `genai.RoleModel` (`"model"`)
   - `RoleTool` -> `genai.RoleUser` (`"user"`, as Gemini expects `FunctionResponse` parts under the user role)
   - `PartText` -> `&genai.Part{Text: p.Text, ThoughtSignature: cloneBytes(p.ThoughtSignature)}`
   - `PartThought` -> `&genai.Part{Text: p.Text, Thought: true, ThoughtSignature: cloneBytes(p.ThoughtSignature)}`
   - `PartToolCall` -> `&genai.Part{FunctionCall: &genai.FunctionCall{ID: tc.ID, Name: tc.Name, Args: tc.Args}, ThoughtSignature: cloneBytes(p.ThoughtSignature)}`
   - `PartToolResult` -> `&genai.Part{FunctionResponse: &genai.FunctionResponse{ID: tr.CallID, Name: tr.Name, Response: responsePayload}}` (copying `tr.Content` into a fresh map so caller data is never mutated, and adding `"is_error": true` when `tr.IsError` is set).
5. **`*genai.GenerateContentResponse` -> `provider.Response`**:
   - Extract candidate 0 parts in order, preserving `PartThought` (`p.Thought == true`), `PartText`, `PartToolCall` (`p.FunctionCall != nil`), and `p.ThoughtSignature` verbatim.
   - Derive `StopReason`:
     - If the response contains any `PartToolCall`, set `StopReasonToolCalls` (takes precedence even when Gemini reports `FinishReasonStop`).
     - Otherwise map `FinishReasonStop` -> `StopReasonEndTurn`, `FinishReasonMaxTokens` -> `StopReasonMaxTokens`, safety/recitation/blocklist reasons -> `StopReasonSafety`, fallback -> `StopReasonUnknown`.
   - Map `UsageMetadata` (`PromptTokenCount`, `CandidatesTokenCount`, `ThoughtsTokenCount`, `TotalTokenCount`) when present.

#### CLI Single-Turn Prompt (`cmd/nano-harness/main.go`)
- Add flags:
  - `--prompt` (`string`): send a single-turn user prompt to the configured Gemini model and print the text reply to `stdout`.
  - `--model` (`string`): optional model override for this invocation.
  - `--show-thoughts` (`bool`): if set and the model returns `PartThought` parts, print them to `stderr` before the final answer.
- Inject a `providerFactory` helper in `main.go` so `cmd/nano-harness/main_test.go` can test `--prompt`, `--model`, `--show-thoughts`, and missing API key behavior completely offline.
- Use a bounded `context.WithTimeout` (e.g., 60s) and `signal.NotifyContext` for clean `Ctrl+C` cancellation.
- Existing `--version`, `--help`, and no-flag status commands continue to work without `GEMINI_API_KEY`.

### Edge Cases & Failure Modes

- **Missing `GEMINI_API_KEY`**: `gemini.New` returns `provider.ErrMissingAPIKey` (never logging or echoing any key material).
- **Empty `req.Messages` or invalid `Part` (e.g. `PartToolCall` with nil `ToolCall`)**: Rejected before making any network call with `provider.ErrEmptyMessages` / `provider.ErrInvalidRequest`.
- **Empty candidates from Gemini**: Return a clear wrapped error rather than panicking on `resp.Candidates[0]`.
- **Context cancellation / timeout**: Propagate `ctx` directly into `genai.Client.Models.GenerateContent` and return the wrapped error.
- **ThoughtSignature preservation**: Copy byte slices on conversion so callers cannot accidentally mutate signatures shared with request history.
- **No secret leakage**: Never include API keys in error messages, debug strings, or CLI output.

## 5. Alternatives & Trade-offs

| Option | Pros | Cons | Decision |
| :--- | :--- | :--- | :--- |
| **Official `google.golang.org/genai` SDK isolated behind `internal/provider`** | Handles auth, endpoint versions, Gemini 3.x `Thought`/`ThoughtSignature`, and tool schema serialization cleanly; low maintenance; vendor types never leak outside `internal/provider/gemini` | Adds our first external dependency (`go.mod` / `go.sum`) | **Chosen** |
| **Hand-rolled `net/http` Gemini REST client** | Zero third-party dependencies | High maintenance burden tracking Gemini REST schema changes, thinking fields, and error formats | Rejected |
| **Flat `Message{Content string, ToolCalls []ToolCall}`** | Slightly simpler struct for text-only chat | Loses ordering between thoughts, text, and tool calls; awkward/lossy for `ThoughtSignature` attachment per part | Rejected |
| **Include Streaming (`GenerateStream`) in RFC-0002** | Ready for live token rendering sooner | Adds channel/iterator complexity before the core non-streaming agent loop (`RFC-0003`) even exists | Rejected (defer to future RFC) |

## 6. Implementation Plan

1. Add `google.golang.org/genai` to `go.mod` (`go get google.golang.org/genai`).
2. Implement vendor-neutral types, helpers, and validation in `internal/provider/provider.go` with unit tests in `internal/provider/provider_test.go`.
3. Implement `internal/provider/gemini/convert.go` and `internal/provider/gemini/gemini.go` with offline unit tests + `httptest.Server` round-trip tests (and an opt-in live test skipped unless `GEMINI_API_KEY` and `RUN_LIVE_TESTS=1` are set) in `internal/provider/gemini/gemini_test.go`.
4. Extend `cmd/nano-harness/main.go` and `cmd/nano-harness/main_test.go` with `--prompt`, `--model`, and `--show-thoughts` using an injectable provider factory.
5. Update `README.md` with `--prompt` usage example.

## 7. Acceptance Criteria & Verification

- [x] `gofmt -l .` outputs nothing.
- [x] `go vet ./...` exits 0 with no warnings.
- [x] `go test -race -v ./...` passes completely offline without `GEMINI_API_KEY`, covering:
  - `internal/provider` helpers and invalid request errors,
  - bidirectional Gemini conversion (`SystemPrompt`, `PartText`, `PartThought`, `ThoughtSignature` round-trip, `PartToolCall`, `PartToolResult`, `ToolDefinition`, `StopReason`, `Usage`),
  - `httptest.Server` end-to-end test through `gemini.Client.Generate` (implemented via `httptest.NewRecorder` + custom `http.RoundTripper` to stay sandbox-safe without binding loopback TCP sockets while exercising the full `genai.Client` HTTP/JSON wire path),
  - `cmd/nano-harness` `--prompt`, `--model`, `--show-thoughts`, and missing API key handling.
- [x] Isolation check: `go list -f '{{.Imports}}' ./internal/provider ./cmd/...` confirms `google.golang.org/genai` is NOT imported outside `internal/provider/gemini`.
- [x] `env -u GEMINI_API_KEY go run ./cmd/nano-harness --version` still exits 0.
- [x] *(Optional live check when `GEMINI_API_KEY` is configured in `.env`)*: `go run ./cmd/nano-harness --prompt "Reply with the single word: pong"` returns a valid model response (`pong`).
- [x] `git status` confirms no secrets or `.env` files are tracked.

## 8. Open Questions

- [x] Confirm `Part`-based `Message` representation with explicit `PartThought` and per-part `ThoughtSignature []byte`.
- [x] Confirm adding `--show-thoughts` (prints model thoughts to `stderr` when present) alongside `--prompt` and `--model` in the CLI.

## 9. Implementation Notes

- **Key files added**:
  - `internal/provider/provider.go` & `internal/provider/provider_test.go` — vendor-neutral `Provider` interface, ordered `Part`-based `Message` (`PartText`, `PartThought`, `PartToolCall`, `PartToolResult`, per-part `ThoughtSignature []byte`), `ToolDefinition`, `Request.Validate()`, `StopReason`, `Usage`, `Response`, and sentinel errors.
  - `internal/provider/gemini/convert.go`, `internal/provider/gemini/gemini.go`, & `internal/provider/gemini/gemini_test.go` — official `google.golang.org/genai v1.85.0` adapter with defensive `ThoughtSignature` cloning, safe `ToolResult.Content` copying, `StopReasonToolCalls` precedence, offline HTTP round-trip tests, and opt-in `TestClientGenerateLive`.
  - `go.sum` — dependency checksums for `google.golang.org/genai v1.85.0`.
- **Key files modified**:
  - `go.mod` — added `google.golang.org/genai v1.85.0` (which required upgrading Go directive from `1.24` to `1.25.0`).
  - `cmd/nano-harness/main.go` & `cmd/nano-harness/main_test.go` — added `--prompt`, `--model`, `--show-thoughts`, `signal.NotifyContext` + 60s timeout, and injectable `providerFactory` for offline CLI tests.
  - `README.md` — updated Go prerequisite to 1.25+ and added `--prompt` / `--show-thoughts` examples.
- **Minor adjustments**:
  - `google.golang.org/genai v1.85.0` bumped `go.mod` from `go 1.24` to `go 1.25.0`.
  - Offline HTTP round-trip tests use `httptest.NewRecorder` + custom `http.RoundTripper` rather than `httptest.NewServer` so tests run cleanly in loopback-restricted sandboxes while exercising the full `genai.Client` JSON wire path.
- **Workflow & verification**: Implemented and independently audited via `/swarm` (`rfc2-builder` + `rfc2-reviewer`), plus verified live against Gemini API (`go run ./cmd/nano-harness --prompt "Reply with the single word: pong"` -> `pong`).
- **Follow-up RFCs**:
  - `RFC-0003`: Minimal Agent Loop & Local Tools (`read_file`, `list_dir`, `bash`).
