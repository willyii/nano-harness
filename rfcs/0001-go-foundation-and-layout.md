# RFC-0001: Go Project Foundation & Repository Layout

- **Status**: Implemented
- **Author**: WillYii / Antigravity
- **Created**: 2026-12-24
- **Updated**: 2026-12-24
- **Supersedes / Superseded by**: None

## 1. Summary

This RFC establishes **Go (1.24+)** as the implementation language for `nano-harness`, defines an `internal/`-first repository layout with thin `cmd/` entrypoints, and specifies a zero-dependency configuration loader. This foundation enables rapid iteration on the core agent harness today via a CLI while keeping a clean boundary for a future long-running backend service serving a frontend UI.

## 2. Problem & Goals

The repository currently has documentation and RFC workflows, but no language, module structure, or build/test conventions. Before designing the model provider (`RFC-0002`) and agent loop (`RFC-0003`), we need a minimal, idiomatic foundation.

- **Concurrency-ready runtime**: Choose a language whose native concurrency model (`goroutines`, `channels`, `context.Context`) cleanly supports future multi-agent and multi-conversation execution without heavy process/thread overhead.
- **Transport-agnostic core**: Enforce a strict separation between core runtime logic (`internal/`) and delivery layers (`cmd/`), so adding a long-running backend service (HTTP/SSE/WebSocket) for a future frontend requires zero rewrites of the core loop.
- **Iteration freedom**: Keep all packages under `internal/` in v0 so we can learn, experiment, and refactor freely without premature public-API compatibility burdens.
- **Minimal & verifiable**: Prefer the Go standard library and define deterministic local verification commands (`gofmt`, `go vet`, `go test -race`).

## 3. Non-Goals

- **No Model Provider interfaces or Gemini client** — deferred to `RFC-0002`.
- **No Agent Loop, Tool Runtime, or local tools (`read_file`, `list_dir`, `bash`)** — deferred to `RFC-0003`.
- **No HTTP/SSE/WebSocket server or frontend UI** — deferred to future RFCs after the core loop is verified via CLI.
- **No public Go SDK / external import guarantees** — packages stay under `internal/` until core abstractions stabilize.
- **No heavy third-party frameworks** (e.g., Cobra, Viper, DI containers) in v0.

## 4. Proposed Design

### Core Abstractions & Interfaces

#### Module & Toolchain
- **Go version**: `go 1.24` (matching local toolchain `go1.24.1`).
- **Module path**: `github.com/WillYii/nano-harness`.
- **Dependency policy**: Standard library by default; any third-party dependency must be justified in an RFC.

#### Repository Layout

```text
nano-harness/
├── go.mod
├── cmd/
│   └── nano-harness/          # v0 CLI entrypoint (future: cmd/server/ for backend service)
│       └── main.go
├── internal/
│   └── config/                # Environment & .env loading (created in this RFC)
│       ├── config.go
│       └── config_test.go
├── rfcs/
├── .editorconfig              # Add [*.go] tab rule for gofmt compatibility
├── .env.example               # Document supported env vars
└── README.md                  # Update Getting Started with Go commands
```

*(Future RFCs will add `internal/provider/` in RFC-0002 and `internal/loop/` + `internal/tool/` in RFC-0003. Empty placeholder directories will not be committed in this RFC.)*

#### Architectural Boundaries (Service-Readiness Rules)
To guarantee that the core runtime works identically under both a CLI (`cmd/nano-harness`) and a future long-running backend service (`cmd/server`):

1. **No direct stdio in `internal/`**: Packages under `internal/` must not read from `os.Stdin` or write user-facing output directly to `os.Stdout`.
2. **Context everywhere**: All I/O-bound or long-running functions must accept `ctx context.Context` as their first parameter to support timeouts and per-conversation cancellation.
3. **Thin entrypoints**: `cmd/*` packages only wire dependencies, parse flags/requests, and translate structured runtime events into terminal output (today) or HTTP/SSE streams (later).

#### Configuration Loader (`internal/config`)

```go
package config

// Config holds runtime configuration loaded from the environment.
type Config struct {
	GeminiAPIKey string
	DefaultModel string
	WorkDir      string
}

// Load reads Config from process environment variables.
// If envFile is non-empty and exists on disk, key=value pairs from envFile are
// used as fallbacks without overwriting already-set process environment variables.
func Load(envFile string) (Config, error)
```

- Defaults:
  - `GEMINI_MODEL` (optional): defaults to `"gemini-3.5-flash-lite"` (configurable via env var, e.g., `"gemini-3.8-flash"` for heavier agentic tasks).
  - `WorkDir`: defaults to `os.Getwd()`.
- Secret safety: `Config` must provide a redacted `String()` / `GoString()` representation (or avoid logging raw fields) so `GeminiAPIKey` is never accidentally printed in logs or debug output.

### Behavior & Data Flow

1. `cmd/nano-harness/main.go` parses minimal stdlib `flag` arguments (in RFC-0001: `--version`, `--help`, and optional `--env-file`, defaulting to `.env`).
2. `config.Load(envFile)` reads `.env` (if present), merges missing keys with `os.Getenv`, resolves defaults, and returns a `Config` value.
3. Eager validation of provider credentials (e.g., requiring non-empty `GEMINI_API_KEY`) is **not** performed during `config.Load`; instead, provider construction (`RFC-0002`) validates credentials when a provider is actually instantiated. This keeps `--help`, `--version`, and mock-based tests working without an API key.

### Edge Cases & Failure Modes

- **Missing `.env` file**: Treated as a normal no-op (`os.IsNotExist`), since production/CI environments inject environment variables directly.
- **Malformed `.env` line**: Non-empty, non-comment (`#`) lines without `=` return an explicit error including the file path and 1-based line number.
- **Quoted `.env` values**: Strip matching surrounding single or double quotes (`KEY="value"` -> `value`); trim surrounding whitespace around keys and unquoted values.
- **Process env precedence**: Existing OS environment variables always override `.env` entries (including when an env var is explicitly set via `os.LookupEnv`).
- **EditorConfig vs `gofmt`**: Add `[*.go]` with `indent_style = tab` to `.editorconfig` so editor defaults do not conflict with `gofmt`.

## 5. Alternatives & Trade-offs

| Option | Pros | Cons | Decision |
| :--- | :--- | :--- | :--- |
| **Go (`internal/`-first + `cmd/`)** | Lightweight goroutines & `context.Context` for multi-agent/multi-conversation concurrency; single binary; fast refactoring with zero public-API lock-in; clean path to `cmd/server/` backend service | Smaller AI/ML ecosystem than Python; slightly more boilerplate for JSON schemas | **Chosen** |
| **Python / TypeScript** | Larger AI SDK ecosystem and rapid prototyping | Python GIL/async split complicates true multi-agent concurrency; Node/TS single-threaded event loop requires extra care for CPU/process isolation | Rejected |
| **Public top-level Go packages from Day 1** | External Go projects can `go get` and `import` packages immediately | Premature API commitment while learning; unnecessary if frontend consumes a backend service over HTTP/SSE | Rejected (can promote later) |
| **Third-party config (`godotenv` / Viper)** | Feature-rich config formats | Adds external dependency and magic behavior before we need it | Rejected |

## 6. Implementation Plan

1. Initialize `go.mod` (`module github.com/WillYii/nano-harness`, `go 1.24`) and add `[*.go]` tab indentation settings to `.editorconfig`.
2. Update `.env.example` to document `GEMINI_API_KEY` and `GEMINI_MODEL`.
3. Implement `internal/config/config.go` and unit tests in `internal/config/config_test.go`.
4. Create minimal `cmd/nano-harness/main.go` supporting `--version` and `--help` via stdlib `flag`.
5. Update `README.md` with Go prerequisites, setup, and verification commands.

## 7. Acceptance Criteria & Verification

- [x] `gofmt -l .` outputs nothing (all Go files properly formatted).
- [x] `go vet ./...` exits 0 with no warnings.
- [x] `go test -race -v ./...` passes, covering:
  - loading from OS env vars,
  - loading fallback values from `.env`,
  - OS env vars taking precedence over `.env`,
  - missing `.env` handled gracefully,
  - malformed `.env` returning a clear error,
  - redacted `GeminiAPIKey` in string formatting.
- [x] `go run ./cmd/nano-harness --version` exits 0 without requiring `GEMINI_API_KEY`.
- [x] `git status` confirms no secrets or `.env` files are tracked.

## 8. Open Questions

- [x] Confirm module path: `github.com/WillYii/nano-harness`.
- [x] Confirm `internal/`-first layout (with `cmd/nano-harness/` now and `cmd/server/` later for the frontend).
- [x] Confirm default `GEMINI_MODEL` value: `gemini-3.5-flash-lite` (fast & low-cost default; overridable via `GEMINI_MODEL` env var, e.g., `gemini-3.8-flash`).

## 9. Implementation Notes

- **Key files added**:
  - `go.mod` (`module github.com/WillYii/nano-harness`, `go 1.24`, stdlib only)
  - `internal/config/config.go` & `internal/config/config_test.go` (zero-dependency `.env` parser, `os.LookupEnv` precedence, `DefaultGeminiModel = "gemini-3.5-flash-lite"`, redacted `String()`/`GoString()`)
  - `cmd/nano-harness/main.go` & `cmd/nano-harness/main_test.go` (thin stdlib `flag` CLI with `--version`, `--help`, `--env-file`)
- **Key files updated**:
  - `.editorconfig` (added `[*.go]` tab indentation rule for `gofmt`)
  - `.env.example` (documented `GEMINI_API_KEY` and `GEMINI_MODEL`)
  - `README.md` (added Go 1.24+ setup, build/run, and verification commands; checked Roadmap tech stack item)
- **Workflow note**: Implemented and independently audited via `/swarm` (`builder` + `reviewer`), with all acceptance criteria verified (`gofmt`, `go vet`, `go test -race -count=1 -v ./...`, `--version` without API key, `git status`).
- **Follow-up RFCs**:
  - `RFC-0002`: Model Provider Interface & Gemini Adapter (`internal/provider/`)
  - `RFC-0003`: Minimal Agent Loop & Local Tools (`internal/loop/`, `internal/tool/`)
