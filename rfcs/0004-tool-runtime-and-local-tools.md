# RFC-0004: Tool Runtime, Local Tools & CLI Loop Integration

- **Status**: Implemented
- **Author**: WillYii / Antigravity
- **Created**: 2026-12-24
- **Updated**: 2026-12-24
- **Supersedes / Superseded by**: None

## 1. Summary

This RFC introduces the tool runtime (`internal/tool`) with a `Tool` interface, a `Registry` that implicitly satisfies `loop.ToolExecutor` (`RFC-0003`), and three practical local tools (`read_file`, `list_dir`, `bash`) guarded by workspace path confinement, output truncation, and execution timeouts. It also wires `loop.Runner` + `tool.Registry` into `cmd/nano-harness` so the full `User -> Model -> Tool -> Observation -> Final Answer` loop runs end-to-end from the CLI.

## 2. Problem & Goals

With `RFC-0003` providing the core agent loop, the agent needs real tools to inspect and interact with the local workspace environment safely and predictably.

- **Clean tool abstraction & registry**: Define a minimal `Tool` interface and a `Registry` that exposes deterministic JSON Schema definitions and safely dispatches `provider.ToolCall` invocations (converting errors and panics into structured `IsError: true` `provider.ToolResult` values).
- **Practical built-in local tools**: Provide `read_file`, `list_dir`, and `bash` so the agent can immediately answer real codebase and environment questions.
- **Sensible v0 guardrails**: Confine `read_file` and `list_dir` to `WorkDir` (preventing path traversal), enforce per-command timeouts and process-group cleanup on `bash`, and cap output sizes so large files or noisy commands cannot blow up model context.
- **End-to-end CLI loop**: Upgrade `cmd/nano-harness --prompt` to run the full multi-turn agent loop with optional `--verbose` event output on `stderr` and `--no-tools` / `--max-steps` controls.

## 3. Non-Goals

- **No write/edit tools** (`write_file`, `edit_file`, `delete_file`) — keep v0 read-only for filesystem tools; file mutation tools belong in a follow-up RFC with explicit review/approval semantics.
- **No OS-level container/sandbox isolation for `bash`** (e.g., Seatbelt, Bubblewrap, Docker) — `bash` executes with the local user's permissions inside `WorkDir`; full sandboxing and interactive confirmation prompts are deferred to a dedicated security RFC.
- **No MCP (Model Context Protocol) or dynamic plugin loading** — all tools are statically registered in Go for v0.
- **No interactive multi-turn REPL or HTTP/SSE server** — CLI remains single-invocation (`--prompt`) for now.

## 4. Proposed Design

### Core Abstractions & Interfaces

#### Package Layout

```text
internal/
└── tool/
    ├── tool.go            # Tool interface, Registry, DefaultLocalTools, path & truncation helpers
    ├── tool_test.go       # Registry dispatch, unknown tool, panic recovery, path confinement tests
    ├── read_file.go       # read_file tool
    ├── list_dir.go        # list_dir tool
    ├── bash.go            # bash tool (timeout + process-group kill + stdout/stderr caps)
    └── local_test.go      # Unit tests for read_file, list_dir, and bash
```

*(Depends only on `internal/provider` and the Go standard library. Does NOT import `internal/loop` — `Registry` satisfies `loop.ToolExecutor` via Go structural typing.)*

#### Tool Interface & Registry (`internal/tool/tool.go`)

```go
package tool

import (
	"context"

	"github.com/WillYii/nano-harness/internal/provider"
)

// Tool is a single executable capability exposed to the model.
type Tool interface {
	Definition() provider.ToolDefinition
	Execute(ctx context.Context, args map[string]any) (map[string]any, error)
}

// Registry holds named tools and implements loop.ToolExecutor.
type Registry struct { /* immutable after NewRegistry */ }

func NewRegistry(tools ...Tool) (*Registry, error)
func (r *Registry) Definitions() []provider.ToolDefinition
func (r *Registry) Execute(ctx context.Context, call provider.ToolCall) provider.ToolResult

// DefaultLocalTools constructs a Registry with read_file, list_dir, and bash
// scoped to workDir.
func DefaultLocalTools(workDir string) (*Registry, error)
```

#### Built-in Local Tool Contracts

1. **`read_file`**
   - **Parameters (JSON Schema)**:
     - `path` (`string`, required): path relative to `WorkDir` (or absolute path within `WorkDir`).
     - `offset` (`integer`, optional): 1-based starting line number (default `1`).
     - `limit` (`integer`, optional): max number of lines to return (default `200`).
   - **Result**: `{"path": "<rel>", "content": "...", "start_line": 1, "end_line": 42, "total_lines": 100, "truncated": false}`.
   - **Guardrails**:
     - Path must resolve inside `WorkDir` (including after symlink evaluation via `filepath.EvalSymlinks`).
     - Rejects directories and unreadable/missing files with clear errors.
     - Hard output cap of `32 KiB` (`MaxReadBytes = 32 * 1024`), setting `"truncated": true` when exceeded.

2. **`list_dir`**
   - **Parameters (JSON Schema)**:
     - `path` (`string`, optional): directory path relative to `WorkDir` (default `"."`).
   - **Result**: `{"path": "<rel>", "entries": [{"name": "go.mod", "type": "file", "size": 123}, ...], "total": 8, "truncated": false}`.
   - **Guardrails**:
     - Path must resolve inside `WorkDir` (including symlinks).
     - Non-recursive, sorted deterministically by entry name.
     - Hard entry cap of `200` entries (`MaxListEntries = 200`), setting `"truncated": true` when exceeded.

3. **`bash`**
   - **Parameters (JSON Schema)**:
     - `command` (`string`, required): shell command executed via `bash -c <command>` with `cmd.Dir = workDir`.
     - `timeout_seconds` (`integer`, optional): per-command timeout in seconds (default `15`, clamped to `1..60`).
   - **Result**: `{"stdout": "...", "stderr": "...", "exit_code": 0, "timed_out": false, "truncated": false}`.
   - **Guardrails**:
     - Runs inside a child process group (`SysProcAttr{Setpgid: true}` on Unix) and kills the entire process group (`-pid`) on timeout or parent `ctx` cancellation so background subprocesses do not leak.
     - Caps `stdout` and `stderr` independently at `16 KiB` each (`MaxBashOutputBytes = 16 * 1024`), setting `"truncated": true` when either stream is truncated.
     - Non-zero exit codes return structured output with `exit_code` and `IsError: true` so the model sees both stderr and the failure signal.

#### CLI Integration (`cmd/nano-harness/main.go`)

- Upgrade `--prompt` to execute via `loop.Runner` instead of calling `p.Generate` directly:
  - Default behavior: registers `tool.DefaultLocalTools(cfg.WorkDir)` and runs up to `--max-steps` (default `10`) with a bounded run timeout (e.g., 3 minutes, cancelable via `Ctrl+C`).
  - Add flags:
    - `--max-steps` (`int`, default `10`): maximum agent loop steps.
    - `--no-tools` (`bool`, default `false`): disable local tools for single-turn pure chat.
    - `--verbose` (`bool`, default `false`): render concise step/tool lifecycle events (`[step N] tool_call ...`, `[step N] tool_result ...`) to `stderr` while keeping `stdout` strictly the final assistant answer.
  - Preserve `--version`, `--help`, `--model`, `--show-thoughts`, and no-flag status behavior.

### Behavior & Data Flow

1. `cmd/nano-harness` loads `config.Config`, constructs `gemini.Client` (via injectable factory), builds `tool.DefaultLocalTools(cfg.WorkDir)` (unless `--no-tools`), and constructs `loop.Runner` with an `OnEvent` handler (writing thoughts when `--show-thoughts` and tool progress when `--verbose` to `stderr`).
2. `Runner.Run` sends the user prompt + tool definitions to Gemini.
3. When Gemini returns `PartToolCall` parts (e.g., `list_dir` -> `read_file`), `loop.Runner` dispatches each call to `Registry.Execute`.
4. `Registry.Execute` looks up the tool, validates arguments, executes with `ctx`, catches any error or panic, and returns a structured `provider.ToolResult`.
5. `loop.Runner` appends the tool results and loops until Gemini produces a final answer (or hits `MaxSteps` / cancellation), which `cmd/nano-harness` prints cleanly to `stdout`.

### Edge Cases & Failure Modes

- **Unknown tool name**: `Registry.Execute` returns `provider.ToolResult{CallID: call.ID, Name: call.Name, Content: map[string]any{"error": "unknown tool: ..."}, IsError: true}` (never panics or aborts the loop).
- **Invalid / wrong-typed JSON arguments** (e.g., `offset` arrives as `float64` from JSON decoding or wrong type): Handle Go JSON numeric decoding (`float64`/`int`/`json.Number`) cleanly and return clear `IsError: true` validation messages when required args are missing or invalid.
- **Path traversal & symlink escape**: Reject `../` escapes and symlinks pointing outside `WorkDir` with an explicit `"path escapes workspace"` error.
- **Tool panic**: `Registry.Execute` uses `defer recover()` to convert unexpected tool panics into an `IsError: true` `ToolResult` instead of crashing the harness process.
- **Secret protection**: Never print `GEMINI_API_KEY` in CLI output or `--verbose` logs; note that `bash` inherits process env by default, so we explicitly strip `GEMINI_API_KEY` from the child process environment in `bash` so a shell command cannot accidentally echo the API key into model context!

## 5. Alternatives & Trade-offs

| Option | Pros | Cons | Decision |
| :--- | :--- | :--- | :--- |
| **`Registry` implicitly satisfies `loop.ToolExecutor`** | Zero dependency from `internal/tool` to `internal/loop`; clean unidirectional package graph | Must keep method signatures aligned (enforced via compile-time assertion `var _ loop.ToolExecutor = (*tool.Registry)(nil)` in `cmd/` or integration test) | **Chosen** |
| **Include `write_file` / `edit_file` in v0** | Enables coding-agent edits immediately | Adds destructive side effects before approval/permission hooks exist | Rejected (defer to follow-up RFC) |
| **Strip `GEMINI_API_KEY` from `bash` child env** | Prevents accidental API key leakage into tool output / LLM transcript | Commands inside `bash` cannot invoke Gemini API directly (rarely desired) | **Chosen** |

## 6. Implementation Plan

1. Implement `Tool`, `Registry`, workspace path-confinement helper, and byte-truncation helper in `internal/tool/tool.go` + `internal/tool/tool_test.go`.
2. Implement `read_file` (`read_file.go`), `list_dir` (`list_dir.go`), and `bash` (`bash.go`, with `GEMINI_API_KEY` stripped from child env, timeout, and process-group kill) + comprehensive unit tests in `internal/tool/local_test.go`.
3. Wire `loop.Runner` and `tool.DefaultLocalTools` into `cmd/nano-harness/main.go` (adding `--max-steps`, `--no-tools`, `--verbose` + compile-time check `var _ loop.ToolExecutor = (*tool.Registry)(nil)`) and expand offline CLI tests in `cmd/nano-harness/main_test.go`.
4. Update `README.md` with multi-turn agent loop examples (`--prompt`, `--verbose`, `--no-tools`, `--max-steps`) and check off the Roadmap item for minimal agent loop + first tool.

## 7. Acceptance Criteria & Verification

- [x] `gofmt -l .` outputs nothing.
- [x] `go vet ./...` exits 0 with no warnings.
- [x] `go test -race -count=1 -v ./...` passes completely offline, covering:
  - `Registry` registration errors, deterministic definition ordering, unknown tool handling, and panic recovery,
  - `read_file` (offset/limit, truncation, directory rejection, `../` and symlink escape rejection),
  - `list_dir` (sorted entries, entry cap truncation, path escape rejection),
  - `bash` (stdout/stderr capture, non-zero exit code, timeout + subprocess cleanup, output truncation, `GEMINI_API_KEY` stripped from child env),
  - `cmd/nano-harness` multi-turn mock loop run (`--prompt`, `--verbose`, `--no-tools`, `--max-steps`, `--show-thoughts`).
- [x] Dependency boundary check: `go list -f '{{.Imports}}' ./internal/tool` confirms zero `internal/loop` and zero `google.golang.org/genai` imports.
- [x] *(Live end-to-end verification with `GEMINI_API_KEY`)*: `go run ./cmd/nano-harness --verbose --prompt "List the files in this repo and tell me the Go module name from go.mod"` triggers `list_dir` / `read_file` tool calls and prints `github.com/WillYii/nano-harness`.
- [x] `git status` confirms no secrets or `.env` files are tracked.

## 8. Open Questions

- [x] Confirm keeping v0 local tools read-only for filesystem (`read_file`, `list_dir`) plus `bash` (deferring `write_file`/`edit_file` until we design permission/approval hooks).
- [x] Confirm stripping `GEMINI_API_KEY` from `bash` child process environment to prevent accidental key leakage into model context.
- [x] Confirm making `--prompt` run the full agent loop with local tools enabled by default (with `--no-tools` to opt out, and `--verbose` to inspect tool calls on `stderr`).

## 9. Implementation Notes

- **Files added**:
  - `internal/tool/tool.go`: `Tool` interface, immutable `Registry` (`NewRegistry`, `Definitions`, `Execute` with unknown-tool handling, `defer recover()` panic recovery, and structured error preservation), `DefaultLocalTools`, symlink-aware workspace path confinement (`ErrPathEscapesWorkspace`), UTF-8-safe byte truncation, and JSON numeric argument decoding.
  - `internal/tool/read_file.go`, `internal/tool/list_dir.go`, `internal/tool/bash.go`: Built-in local tools (`32 KiB` read cap, `200` entry cap, `16 KiB` per-stream bash cap, `Setpgid: true` + `-pid` cleanup on timeout/cancel, and explicit `GEMINI_API_KEY` stripping from `bash` child env).
  - `internal/tool/tool_test.go`, `internal/tool/local_test.go`: Offline unit and `-race` tests covering all guardrails and edge cases.
- **Files modified**:
  - `cmd/nano-harness/main.go` & `cmd/nano-harness/main_test.go`: Wired `loop.Runner` + `tool.DefaultLocalTools(cfg.WorkDir)` with compile-time assertion `var _ loop.ToolExecutor = (*tool.Registry)(nil)`, added `--max-steps`, `--no-tools`, and `--verbose`, and expanded offline multi-turn loop tests.
  - `README.md`: Added multi-turn CLI examples and checked off the minimal agent loop + first tool roadmap item.
- **Verification**: All offline checks (`gofmt`, `go vet`, `go test -race -count=1 -v ./...`, `go list` dependency boundary, `git status`) and the live Gemini end-to-end check (`list_dir` -> `read_file` -> `github.com/WillYii/nano-harness`) passed.
- **Follow-up ideas**: Trajectory tracing/JSONL logging, write/edit tools with permission/approval hooks, or progressive-disclosure `internal/skill` loading.
