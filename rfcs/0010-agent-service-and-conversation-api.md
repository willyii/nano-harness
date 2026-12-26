# RFC-0010: Agent Service & Conversation Management API

- **Status**: Implemented
- **Author**: WillYii / Antigravity
- **Created**: 2026-12-25
- **Updated**: 2026-12-26
- **Depends on**: [RFC-0011](./0011-session-store-and-sqlite-backend.md), [RFC-0012](./0012-session-cli-management-and-jsonl-interop.md), [RFC-0015](./0015-automatic-and-mid-loop-compaction.md)
- **Supersedes / Superseded by**: Split into [RFC-0017](./0017-in-process-agent-service.md) and [RFC-0018](./0018-http-sse-agent-server.md)

## 1. Summary

This RFC records the architecture decisions and incremental decomposition for wrapping `nano-harness`'s agent loop (`internal/loop`), compaction engine (`internal/compact`), tool runtime (`internal/tool`), and SQLite session store (`internal/store/sqlite`) behind a clean **Agent Service** and **Localhost HTTP + SSE API**.

Because the full scope spans two distinct architectural layers — transport-agnostic conversation/run orchestration (with per-session mutual exclusion, background execution, cancellation, and live event fan-out) and network transport (`net/http` REST + SSE server, local security boundary, and daemon lifecycle) — implementation has been **split into two incremental RFCs**:

1. **[RFC-0017: In-Process Agent Service & Concurrency Control](./0017-in-process-agent-service.md)** — `internal/service` Go API unifying session CRUD, async run dispatch, per-session single-active-run locking, cancellation, reconnectable event subscription (replay + live tail), manual compaction, JSONL interop, graceful shutdown, and refactoring `cmd/nano-harness` CLI to reuse `internal/service` in-process.
2. **[RFC-0018: Localhost HTTP + SSE Agent Server](./0018-http-sse-agent-server.md)** — Zero-dependency `net/http` JSON REST + Server-Sent Events (SSE) API in `internal/server`, `nano-harness serve` daemon command, localhost-by-default binding, optional Bearer token authentication, allowed `workdir` containment, and graceful shutdown draining.

> **Note for Downstream Dependencies**: Any RFC or module that depends on `RFC-0010` should reference the specific split RFC(s) it requires:
> - [RFC-0017](./0017-in-process-agent-service.md) for the transport-agnostic `internal/service` Go API, run lifecycle/concurrency model, and event subscription contract.
> - [RFC-0018](./0018-http-sse-agent-server.md) for the HTTP JSON + SSE wire protocol, authentication/security boundary, and `nano-harness serve` daemon.

## 2. Problem & Goals

- Today, `nano-harness` is a single-shot CLI process: orchestration logic for loading sessions, validating resume state, wiring `RunWriter` + `AutoCompactor` + `ToolExecutor` + `loop.Runner`, and running manual compactions lives directly inside `cmd/nano-harness/main.go` and `cmd/nano-harness/sessions.go`.
- External frontends (Web UI, TUI, editor integrations, or local automation scripts) cannot drive conversations, observe live step/tool events, cancel running agents, or manage sessions without shelling out to the CLI or coupling directly to SQLite internals.
- **Goals**:
  1. Establish a single, transport-agnostic `internal/service` boundary shared by the CLI and future servers/frontends.
  2. Support long-running asynchronous agent turns with deterministic per-session concurrency control, explicit cancellation, and reconnectable event streaming.
  3. Expose a clean, zero-dependency localhost HTTP JSON + SSE API (`nano-harness serve`) with safe local security defaults.
  4. Ship in two small, independently reviewable and testable RFCs.

## 3. Non-Goals

- Implementing code directly under `RFC-0010` (all code changes and acceptance verification are tracked in [RFC-0017](./0017-in-process-agent-service.md) and [RFC-0018](./0018-http-sse-agent-server.md)).
- Remote CLI client mode (`nano-harness --server <url>`) — existing CLI commands remain in-process on top of `internal/service`; a thin remote client can be added in a follow-up RFC once the HTTP API settles.
- Multi-tenant auth, user accounts, RBAC, TLS termination, or internet-facing deployment hardening.
- Web UI static asset hosting or CORS configuration (deferred until a frontend RFC exists).
- Conversation branching/time-travel endpoints (`RFC-0009`) or token-level LLM text streaming (event streaming operates at the existing `loop.Event` granularity).

## 4. Architecture Decisions

The following decisions were finalized and carry forward into `RFC-0017` and `RFC-0018`:

1. **Two-Layer Separation (`internal/service` + `internal/server`)**:
   - All orchestration, validation, concurrency control, and storage coordination live in `internal/service`, keeping `internal/loop`, `internal/compact`, and `internal/store` decoupled from one another and from HTTP.
   - `internal/server` is a thin transport adapter translating HTTP/SSE requests to `internal/service` calls.
   - `cmd/nano-harness` CLI commands reuse `internal/service` directly in-process so CLI and HTTP behavior stay consistent without code duplication.
2. **Transport & Streaming — Stdlib `net/http` JSON REST + SSE**:
   - Uses Go standard library `net/http` (Go 1.22+ `http.ServeMux` method/path routing) with **zero new third-party dependencies** in `go.mod`.
   - Server-Sent Events (`text/event-stream`) stream `loop.Event` records to browsers, `curl`, TUIs, and scripts with native `Last-Event-ID` reconnection.
3. **Detached Async Runs + Reconnectable SSE + Per-Session Mutual Exclusion (`409 Conflict`)**:
   - Starting a run creates and persists the `runs` record synchronously, launches `loop.Runner.Run` in a background goroutine detached from the caller's HTTP request context, and returns immediately with the `run_id`.
   - At most **one active run per session** is allowed at a time; overlapping start, manual compact, or delete requests fail fast with `ErrSessionBusy` (`409 Conflict`).
   - Clients subscribe to events via a dedicated endpoint (`GET .../runs/{run_id}/events`) that replays persisted/buffered events after an optional cursor (`after_seq` / `Last-Event-ID`) and seamlessly tails live events. Disconnecting a client does **not** kill the running agent; cancellation is explicit (`CancelRun` / `POST .../cancel`).
4. **Local-First Security Boundary**:
   - `nano-harness serve` binds to `127.0.0.1:8080` by default.
   - Supports an optional static Bearer token (`NANO_HARNESS_API_TOKEN` / `--api-token`), redacted in logs and `Config.String()`, and **required** if binding to any non-loopback address.
   - Session `workdir` values are canonicalized (symlink-resolved) and constrained within configured allowed root directory(ies) in server mode (defaulting to the server's own working directory), preventing API clients from escaping into arbitrary filesystem paths via local tools.

## 5. Alternatives & Trade-offs

| Option | Pros | Cons | Decision |
| :--- | :--- | :--- | :--- |
| **Split into `RFC-0017` (`internal/service`) + `RFC-0018` (HTTP+SSE)** | Clean layering, CLI reuses service immediately, smaller reviewable PRs, mirrors `RFC-0007`/`RFC-0008` | Two RFCs instead of one | **Chosen** |
| Single monolithic RFC covering service + HTTP server | Fewer RFC files | Mixes concurrency/orchestration design with HTTP/SSE/auth wire details | Rejected |
| **Stdlib `net/http` JSON + SSE** | Zero new deps, works with `curl`/browsers/TUIs, easy `Last-Event-ID` reconnect | No binary framing or bidirectional RPC | **Chosen** |
| Unix Domain Socket HTTP+SSE first | Strong local filesystem permissions | Harder to use directly from browsers/Web UIs without a proxy | Deferred (easy future listener option) |
| gRPC / ConnectRPC | Strongly typed streaming | Adds protobuf toolchain & heavy dependencies against minimal ethos | Rejected |
| **Detached async run + `409` mutex + reconnectable SSE** | Browser refresh / network blip never kills long agent runs; simple predictable concurrency | Requires two requests (`POST /runs` + `GET .../events`) | **Chosen** |
| Synchronous `POST /runs` returning SSE stream | Single request | Client disconnect kills or orphans run; hard to reattach | Rejected |
| Per-session FIFO run queue | Overlapping prompts wait instead of failing | Adds queue management, stale-prompt surprises, and cancellation ambiguity | Rejected |

## 6. Implementation Plan

Tracked in the two split RFCs:

1. [RFC-0017: In-Process Agent Service & Concurrency Control](./0017-in-process-agent-service.md)
2. [RFC-0018: Localhost HTTP + SSE Agent Server](./0018-http-sse-agent-server.md)

## 7. Acceptance Criteria & Verification

- [x] Codebase audit completed covering `internal/store`, `internal/loop`, `internal/compact`, `internal/tool`, `internal/config`, and `cmd/nano-harness`.
- [x] Core architecture decisions (layering, transport, concurrency/streaming semantics, local security boundary) finalized and documented.
- [x] Implementation split into [RFC-0017](./0017-in-process-agent-service.md) and [RFC-0018](./0018-http-sse-agent-server.md) with explicit dependency ordering.

## 8. Open Questions

- [x] Should this RFC be split into an in-process `Service` layer RFC and a separate HTTP+SSE API server RFC? **Decision**: Yes — split into [RFC-0017](./0017-in-process-agent-service.md) and [RFC-0018](./0018-http-sse-agent-server.md).
- [x] What transport and streaming mechanism should the service expose first? **Decision**: Localhost HTTP JSON REST + SSE using Go stdlib `net/http` (zero new dependencies).
- [x] How should concurrent requests, streaming, and cancellation be coordinated? **Decision**: Detached async runs with single-active-run per-session mutual exclusion (`409 Conflict`), explicit cancellation, and reconnectable `replay + live` SSE streaming.
- [x] What local security boundary and CLI integration scope should ship first? **Decision**: `127.0.0.1` default bind, optional static Bearer token (required on non-loopback), allowed `workdir` root containment in server mode, and in-process CLI reuse of `internal/service` (no remote `--server` CLI yet).

## 9. Implementation Notes

- **Status rationale**: Marked `Implemented` now that both split child RFCs — [RFC-0017](./0017-in-process-agent-service.md) (`internal/service` + CLI reuse) and [RFC-0018](./0018-http-sse-agent-server.md) (`internal/server` + `nano-harness serve`) — are shipped and verified. See each child RFC for detailed file lists and verification notes.
