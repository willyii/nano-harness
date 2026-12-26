# RFC-0018: Localhost HTTP + SSE Agent Server

- **Status**: Implemented
- **Author**: WillYii / Antigravity
- **Created**: 2026-12-26
- **Updated**: 2026-12-26
- **Depends on**: [RFC-0017](./0017-in-process-agent-service.md)
- **Supersedes / Superseded by**: Split from [RFC-0010](./0010-agent-service-and-conversation-api.md) (Part 2 of 2)

## 1. Summary

This RFC adds a zero-dependency localhost **HTTP JSON + Server-Sent Events (SSE)** server package (`internal/server`) and a `nano-harness serve` CLI command layered directly over `internal/service` (`RFC-0017`). Clients (Web UIs, TUIs, scripts, or `curl`) can manage sessions, dispatch asynchronous agent turns, stream live/replayed trajectory events via SSE, cancel runs, trigger compaction, and export/import JSONL traces over a clean `/v1` HTTP API with safe local defaults.

## 2. Problem & Goals

- With `RFC-0017`, `internal/service` provides full in-process conversation orchestration, but only Go callers in the same process can access it.
- External frontends and automations need a language-agnostic, inspectable API with real-time event streaming and safe local defaults (preventing accidental exposure of local filesystem/bash tools).
- **Goals**:
  1. Expose a clean, predictable `/v1` HTTP JSON API + SSE event stream using Go stdlib `net/http` (zero new dependencies in `go.mod`).
  2. Add `nano-harness serve` with localhost-only default binding (`127.0.0.1:8080`), optional static Bearer token authentication (mandatory when binding non-loopback), and default `AllowedWorkDirs` containment.
  3. Support reconnectable SSE streaming (`Last-Event-ID` / `?after_seq=N`), keepalive heartbeats, and clean `SIGINT`/`SIGTERM` graceful shutdown without hanging on open SSE connections.

## 3. Non-Goals

- Remote CLI client mode (`nano-harness --server <url>`) — deferred to a follow-up RFC.
- CORS headers, Web UI static file serving, or browser cookie/session auth (deferred until a Web UI RFC exists).
- TLS/HTTPS termination, multi-user accounts, OAuth, or rate limiting.
- Unix domain socket listener (can be added later as an alternative `net.Listener` without changing `internal/server.Handler`).
- OpenAPI code generation or third-party HTTP routers/frameworks.

## 4. Proposed Design

### Package Layout

- `internal/server/server.go` — `Server` / `Options`, `http.ServeMux` routing, middleware (panic recovery, Bearer token auth, request body size cap), and `Serve` / `Shutdown` lifecycle.
- `internal/server/handlers.go` — JSON handlers for health, sessions, messages, runs, compactions, and JSONL export/import.
- `internal/server/sse.go` — SSE streaming handler (`text/event-stream`), `Last-Event-ID` / `after_seq` cursor parsing, keepalive heartbeat, and `http.ResponseController` flushing/deadline handling.
- `internal/server/errors.go` — Consistent JSON error envelope and `service.Err*` → HTTP status mapping.
- `internal/server/server_test.go` — End-to-end `httptest.Server` tests covering REST CRUD, auth, `workdir` guard, `409` concurrency conflict, SSE replay + live tail + reconnect, cancel, and graceful shutdown.
- `cmd/nano-harness/serve.go` — `nano-harness serve` subcommand wiring `config`, `sqlite.Open`, `service.New`, and `server.New`.

### Configuration & CLI (`nano-harness serve`)

Extend `internal/config` (and document in `.env.example`) with:

| Env Var | CLI Flag | Default | Notes |
| :--- | :--- | :--- | :--- |
| `NANO_HARNESS_ADDR` | `--addr` | `127.0.0.1:8080` | Bind `host:port` |
| `NANO_HARNESS_API_TOKEN` | `--api-token` | `""` (disabled on loopback) | Static Bearer token; **redacted** in `Config.String()` / `GoString()` |
| `NANO_HARNESS_ALLOWED_WORKDIRS` | `--allow-workdir` (repeatable) | `[effectiveWorkDir]` | Comma-separated in env; restricts session `workdir` roots |
| `NANO_HARNESS_DB` | `--db` | `~/.nano-harness/sessions.db` | Existing config |
| `NANO_HARNESS_CONTEXT_LIMIT` | `--context-limit` | `128000` | Existing config |
| — | `--workdir` | current directory | Default `workdir` for new sessions |
| — | `--run-timeout` | `10m` | Default per-run execution timeout |
| — | `--env-file` | `.env` | Optional `.env` path |

**Non-loopback safety guard**:
- At startup, parse `--addr` host. If the host is not loopback (`127.0.0.1`, `::1`, or `localhost`) and `apiToken == ""`, `nano-harness serve` **refuses to start** (exit code `2`) with a clear error requiring `NANO_HARNESS_API_TOKEN` / `--api-token`.

### Core Server Interface (`internal/server`)

```go
package server

type Options struct {
	Service           *service.Service // required
	Version           string           // exposed by GET /healthz
	APIToken          string           // optional; when non-empty, required as Bearer token on /v1/*
	KeepAliveInterval time.Duration    // default: 15 * time.Second for SSE heartbeats
	MaxJSONBodyBytes  int64            // default: 1 << 20 (1 MiB)
	MaxImportBytes    int64            // default: 32 << 20 (32 MiB)
	Logger            *slog.Logger     // optional structured server logger (defaults to stderr text logger)
}

type Server struct { /* ... */ }

func New(opts Options) (*Server, error)
func (s *Server) Handler() http.Handler // exposed for httptest.Server and custom listeners
```

### HTTP API Endpoints

All `/v1/*` endpoints require `Authorization: Bearer <token>` (compared via `crypto/subtle.ConstantTimeCompare`) when `APIToken` is configured. `GET /healthz` is always unauthenticated.

| Method & Route | Description | Success | Common Errors |
| :--- | :--- | :--- | :--- |
| `GET /healthz` | Health check: `{"status":"ok","version":"..."}` | `200 OK` | — |
| `POST /v1/sessions` | Create session (`id?`, `title?`, `workdir?`, `model?`) | `201 Created` | `400`, `403`, `409` |
| `GET /v1/sessions` | List sessions (`?limit=20&offset=0&workdir=...`) | `200 OK` | `400` |
| `GET /v1/sessions/{id}` | Get session detail (`session`, `active_run_id`, `message_count`, `compactions`, `runs`) | `200 OK` | `404` |
| `PATCH /v1/sessions/{id}` | Update session metadata (`title?`, `model?`) | `200 OK` | `400`, `404` |
| `DELETE /v1/sessions/{id}` | Delete session (fails if active run) | `204 No Content` | `404`, `409` |
| `GET /v1/sessions/{id}/messages` | Get messages (`?view=raw\|active`, default `raw`) | `200 OK` | `400`, `404` |
| `GET /v1/sessions/{id}/runs` | List session runs with `state` (`running\|completed\|canceled\|error\|interrupted`) | `200 OK` | `404` |
| `POST /v1/sessions/{id}/runs` | Start async run (`prompt?`, `model?`, `system_prompt?`, `max_steps?`, `no_tools?`, `no_auto_compact?`, `context_limit?`) | `202 Accepted` | `400`, `403`, `404`, `409`, `503` |
| `GET /v1/sessions/{id}/runs/{run_id}` | Get run status, usage, stop reason, error | `200 OK` | `404` |
| `POST /v1/sessions/{id}/runs/{run_id}/cancel` | Cancel active run (idempotent on terminal runs) | `200 OK` | `404` |
| `GET /v1/sessions/{id}/runs/{run_id}/events` | Stream run events via SSE (`text/event-stream`), or JSON array when `?format=json` or `Accept: application/json` (without `text/event-stream`). Supports `Last-Event-ID` and `?after_seq=N` | `200 OK` | `400`, `404` |
| `GET /v1/sessions/{id}/compactions` | List persisted compactions | `200 OK` | `404` |
| `POST /v1/sessions/{id}/compact` | Trigger manual compaction (`strategy?`, `keep_turns?`, `max_tool_bytes?`, `model?`, `dry_run?`) | `200 OK` | `400`, `404`, `409`, `503` |
| `GET /v1/sessions/{id}/export` | Stream lossless `RFC-0005` JSONL (`Content-Type: application/x-ndjson`) | `200 OK` | `404` |
| `POST /v1/sessions/import` | Import `RFC-0005` JSONL request body (`?id=<session-id>` required) | `201 Created` | `400`, `409` |

**`POST /v1/sessions/{id}/runs` Response (`202 Accepted`)**:
```json
{
  "session_id": "demo",
  "run_id": "run-a1b2c3d4",
  "state": "running",
  "events_url": "/v1/sessions/demo/runs/run-a1b2c3d4/events"
}
```

### SSE Wire Protocol (`GET /v1/sessions/{id}/runs/{run_id}/events`)

- Response headers:
  - `Content-Type: text/event-stream`
  - `Cache-Control: no-cache`
  - `Connection: keep-alive`
  - `X-Accel-Buffering: no`
- Uses `rc := http.NewResponseController(w)`: clears the connection write deadline (`rc.SetWriteDeadline(time.Time{})`) so `http.Server.WriteTimeout` never terminates long-lived SSE streams, and flushes via `rc.Flush()` after every event or keepalive.
- **Cursor resolution**:
  - Parse `?after_seq=<int>` if present, else `Last-Event-ID` header if present (must be integer `>= 0`, else `400 Bad Request`).
- **Frame format**:
  ```
  id: 3
  event: tool_call_start
  data: {"session_id":"demo","run_id":"run-1","seq":3,"step":1,"type":"tool_call_start","timestamp":"...","tool_call":{...}}

  ```
- **Keepalive**: When no event arrives within `KeepAliveInterval` (default 15s), writes `: keepalive\n\n` and flushes.
- **Completion & Disconnect**:
  - Stream ends cleanly immediately after flushing `run_completed` (or immediately after replaying persisted events of an already-finished run).
  - If the HTTP client disconnects (`r.Context().Done()`), the handler closes its `EventSubscription` and returns **without** canceling the underlying agent run.
  - If `sub.Err()` reports `service.ErrSlowConsumer`, the handler writes a final `event: error\ndata: {"code":"slow_consumer","message":"..."}\n\n` frame and closes so the client knows to reconnect with `Last-Event-ID`.

### Error Envelope & Status Mapping

All non-2xx JSON errors follow a uniform structure:

```json
{
  "error": {
    "code": "session_busy",
    "message": "session \"demo\" already has an active run"
  }
}
```

| Service / HTTP Condition | HTTP Status | `error.code` |
| :--- | :--- | :--- |
| Malformed JSON / invalid query or body / `service.ErrInvalidInput` | `400 Bad Request` | `invalid_input` |
| Missing or invalid Bearer token | `401 Unauthorized` | `unauthorized` |
| `service.ErrWorkDirNotAllowed` | `403 Forbidden` | `workdir_not_allowed` |
| `service.ErrSessionNotFound` | `404 Not Found` | `session_not_found` |
| `service.ErrRunNotFound` | `404 Not Found` | `run_not_found` |
| `service.ErrSessionExists` | `409 Conflict` | `session_exists` |
| `service.ErrSessionBusy` | `409 Conflict` | `session_busy` |
| Body exceeds `MaxJSONBodyBytes` / `MaxImportBytes` | `413 Request Entity Too Large` | `payload_too_large` |
| `service.ErrServiceClosed` / `service.ErrProviderNotConfigured` | `503 Service Unavailable` | `service_unavailable` |
| Unhandled internal error | `500 Internal Server Error` | `internal_error` |

### Edge Cases & Graceful Shutdown

- **Graceful `SIGINT` / `SIGTERM` shutdown (`nano-harness serve`)**:
  1. Receive signal and create a bounded `shutdownCtx` (e.g., 15s).
  2. Call `svc.Shutdown(shutdownCtx)` first — this immediately rejects new runs (`503`), cancels all active agent runs, waits for `RunWriter.Finish` to commit to SQLite, and closes all live SSE subscriber channels so open SSE handlers flush their terminal `run_completed` frame and return cleanly.
  3. Call `httpServer.Shutdown(shutdownCtx)` to stop accepting connections and drain any remaining short-lived REST requests.
  4. Close the SQLite store.
- **HTTP server timeouts**: Configure `ReadHeaderTimeout: 10 * time.Second` and `IdleTimeout: 60 * time.Second`; leave `WriteTimeout: 0` (or per-handler deadlines via `http.ResponseController`) so SSE streams are never severed prematurely.
- **Request body decoding**: Reject unknown/trailing garbage JSON objects cleanly and enforce `http.MaxBytesReader`.

## 5. Alternatives & Trade-offs

| Option | Pros | Cons | Decision |
| :--- | :--- | :--- | :--- |
| **Go stdlib `net/http` (`http.ServeMux`)** | Zero new deps in `go.mod`, native `{id}` path params in Go 1.22+, `ResponseController` SSE support | Slightly more boilerplate for JSON helpers | **Chosen** |
| Third-party router (`chi`, `gin`, `echo`) | Conveniences out of the box | Adds external dependencies for ~15 simple routes | Rejected |
| **Dedicated `GET .../events` SSE endpoint (replay + live)** | Supports reconnect via `Last-Event-ID`, browser refresh safe, works for both live and historical runs | Client makes 2 requests (`POST /runs`, then `GET .../events`) | **Chosen** |
| Inline SSE response from `POST /runs` | Single request | Breaks `EventSource` API, awkward reconnect/reattach semantics | Rejected |
| **Require Bearer token on non-loopback bind** | Prevents accidental unauthenticated RCE via `bash` tool on LAN/public interface | Extra flag if intentionally binding `0.0.0.0` | **Chosen** |

## 6. Implementation Plan

1. **Config & Redaction**: Add `ServerAddr`, `APIToken` (redacted in `String()`/`GoString()`), and `AllowedWorkDirs` to `internal/config/config.go` and `.env.example` with tests.
2. **HTTP Core, Auth & REST Handlers**: Implement `internal/server/server.go`, `errors.go`, and `handlers.go` covering `/healthz`, session CRUD, messages, runs, cancel, compactions, and JSONL export/import.
3. **SSE Streaming**: Implement `internal/server/sse.go` with `Last-Event-ID` / `after_seq` replay + live tail, keepalive comments, `ResponseController` flushing, and disconnect isolation.
4. **`nano-harness serve` & E2E Tests**: Implement `cmd/nano-harness/serve.go` with non-loopback safety guard and ordered graceful shutdown; add full `httptest.Server` integration tests and update `README.md`.

## 7. Acceptance Criteria & Verification

- [x] `go test -race ./...` passes, including `internal/server` integration tests (with mock provider + temp SQLite DB) verifying:
  - Full session lifecycle (`POST`, `GET`, `PATCH`, `DELETE`, `GET /messages?view=raw|active`).
  - `POST /v1/sessions/{id}/runs` returns `202` and streams all events (`run_started` .. `run_completed`) over `GET .../events` SSE.
  - Disconnecting an SSE client mid-run does **not** cancel the run; reconnecting with `Last-Event-ID` replays missed events with zero duplicates and receives `run_completed`.
  - Overlapping `POST /runs` or `DELETE /sessions/{id}` while a run is active returns `409 Conflict` (`session_busy`).
  - `POST .../cancel` stops an active run and persists `stop_reason: "canceled"`.
  - Bearer token middleware rejects missing/wrong tokens with `401` on `/v1/*` while leaving `/healthz` accessible.
  - Creating a session with a `workdir` outside `AllowedWorkDirs` returns `403` (`workdir_not_allowed`).
  - Manual compaction (`POST .../compact`), JSONL `GET .../export`, and `POST /v1/sessions/import` round-trip cleanly.
  - Graceful shutdown drains an active run + open SSE client cleanly without hanging.
- [x] `nano-harness serve --addr 0.0.0.0:8080` without `NANO_HARNESS_API_TOKEN` exits with code `2` and an actionable error message.
- [x] Smoke test with `nano-harness serve` + `curl` verifies creating a session, starting a run, and streaming SSE events locally.
- [x] `gofmt -l .` produces no output, `go vet ./...` passes, and `go.mod` has zero new dependencies.

## 8. Open Questions

None — all core decisions were aligned in [RFC-0010](./0010-agent-service-and-conversation-api.md).

## 9. Implementation Notes

- **Key files added/modified**:
  - `internal/config/config.go`, `internal/config/config_test.go`, `.env.example`: added `DefaultServerAddr` (`127.0.0.1:8080`), `ServerAddr` (`NANO_HARNESS_ADDR`), `APIToken` (`NANO_HARNESS_API_TOKEN`, redacted in `String()`/`GoString()`), and `AllowedWorkDirs` (`NANO_HARNESS_ALLOWED_WORKDIRS`).
  - `internal/server/server.go`, `internal/server/errors.go`, `internal/server/handlers.go`, `internal/server/sse.go`, `internal/server/server_test.go`: zero-dependency `net/http` `/v1` REST + SSE server (`http.ServeMux` Go 1.22+ pattern routing, `responseTracker.Unwrap()` for `http.ResponseController` SSE flush/deadline control, constant-time Bearer auth protecting all non-`/healthz` paths when enabled, strict JSON decoding, `http.MaxBytesReader` caps with `413 payload_too_large`, SSE `Last-Event-ID`/`?after_seq=N` cursor replay + live tail + `: keepalive` + `sseFieldSanitizer` frame-injection defense + `slow_consumer` handling + `?format=json`/`Accept` negotiation).
  - `cmd/nano-harness/main.go`, `cmd/nano-harness/serve.go`, `cmd/nano-harness/serve_test.go`: added `nano-harness serve` subcommand with pre-bind non-loopback auth guard (exit `2`), repeatable `--allow-workdir` defaulting to `[effectiveWorkDir]`, `provider.ErrMissingAPIKey` -> `503 service_unavailable` wrapping, secret-free startup logging, and ordered graceful shutdown (`svc.Shutdown` -> `httpServer.Shutdown` -> `store.Close`).
  - `README.md`: updated architecture diagram, building blocks, `nano-harness serve` quick start, and roadmap for the completed `RFC-0010` (`0017` + `0018`) milestone.
- **Follow-up ideas**: Remote CLI client mode (`--server <url>`), Unix domain socket listener option, and CORS / Web UI static hosting in a dedicated frontend RFC.
