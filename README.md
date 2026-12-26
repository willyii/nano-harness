# nano-harness

> A minimal, hackable AI agent harness built from scratch.

> **Status:** v0.3 (active development). Core agent loop, Gemini provider, local tools, JSONL trajectory tracing, SQLite-backed session management, 3-tier automatic context compaction, in-process Agent Service, and localhost HTTP + SSE server (`nano-harness serve`) are implemented; RFC-driven iteration is ongoing.

## Overview

`nano-harness` is a personal open-source project exploring how to build a clean, understandable **agent harness** from first principles — the runtime scaffolding that turns an LLM into a reliable, long-running, tool-using agent.

## Architecture

```mermaid
flowchart LR
    CLI["CLI\n(cmd/nano-harness)"]
    HTTP["HTTP + SSE Server\ninternal/server (RFC-0018)"]
    Service["Agent Service\ninternal/service (RFC-0017)"]
    Runner["Core Agent Loop\ninternal/loop (RFC-0003)"]
    Provider["Model Provider\ninternal/provider (RFC-0002)"]
    ToolExec["loop.ToolExecutor\n(Consumer Interface)"]
    ToolReg["Local Tools\ninternal/tool (RFC-0004)"]
    CompHook["loop.Compactor\n(Optional Hook)"]
    Compact["Context Compaction\ninternal/compact (RFC-0013..0015)"]
    Observer["EventHandler\n(OnEvent Stream)"]
    Trace["JSONL Tracer\ninternal/trace (RFC-0005)"]
    Store["SQLite Session Store\ninternal/store/sqlite (RFC-0011)"]

    CLI -->|"in-process API"| Service
    HTTP -->|"/v1 REST + SSE"| Service
    Service -->|"Run(ctx, history)"| Runner
    Service -->|"sessions, runs, compactions"| Store
    Runner -->|"Generate(ctx, req)"| Provider
    Runner -->|"Definitions() / Execute()"| ToolExec
    ToolReg -.->|"implements implicitly"| ToolExec
    Runner -->|"Compact(ctx, msgs, meta)"| CompHook
    Compact -.->|"implements implicitly"| CompHook
    Runner -->|"Lifecycle Events"| Observer
    Observer -.->|"fan-out / SSE replay+live"| Service
    Observer -.->|"records trajectory"| Trace
    Observer -.->|"persists events & messages"| Store
```

*(See [RFC-0003](./rfcs/0003-core-agent-loop.md) for the full agent loop state machine and [rfcs/](./rfcs/README.md) for all design docs.)*

## Building Blocks

- **Model Provider (`internal/provider`)** *(Implemented — RFC-0002)*: Vendor-neutral `Provider` interface and Gemini adapter with lossless multi-turn thought signatures.
- **Agent Loop (`internal/loop`)** *(Implemented — RFC-0003, RFC-0015)*: Zero-DB, concurrency-safe multi-turn `Runner` with deterministic stop conditions, structured lifecycle events, and an optional `Compactor` hook.
- **Tool Runtime (`internal/tool`)** *(Implemented — RFC-0004)*: `Tool` registry and workspace-confined local tools (`read_file`, `list_dir`, `bash`) wired into the CLI.
- **Observability (`internal/trace`)** *(Implemented — RFC-0005)*: Zero-dependency, append-friendly JSONL trajectory tracing (`--trace`) capturing full requests, responses, tool calls, and compaction events.
- **Sessions & SQLite Store (`internal/store`, `internal/store/sqlite`)** *(Implemented — RFC-0006, RFC-0011, RFC-0012)*: Durable multi-turn sessions (`--session <id>`) in a zero-CGO SQLite database (`~/.nano-harness/sessions.db`, configurable via `NANO_HARNESS_DB` or `--db`), crash-safe resume, `sessions` CLI management (`list`, `show`, `delete`, `export`, `import`), optional `--trace` teeing, and backwards-compatible `.jsonl` file sessions.
- **Context Compaction (`internal/compact`)** *(Implemented — RFC-0013, RFC-0014, RFC-0015)*: Non-destructive SQLite compaction checkpoints (`messages` raw history stays 100% intact) with deterministic Tier 1 tool-output pruning, Tier 2 O(delta) LLM structured summarization (`sessions compact --strategy auto|prune|summarize`), and automatic pre-run + mid-loop token-budget compaction with progressive intra-turn cut boundaries (`--context-limit`, `--no-auto-compact`).
- **Agent Service (`internal/service`)** *(Implemented — RFC-0017)*: Transport-agnostic in-process conversation orchestrator shared by the CLI and HTTP server with session CRUD, symlink-safe `AllowedWorkDirs` containment, detached async runs, per-session mutual exclusion (`ErrSessionBusy`), explicit cancellation, gapless `SubscribeRun` (replay + live fan-out with slow-consumer drop), manual compaction, JSONL interop, and graceful shutdown.
- **HTTP + SSE Agent Server (`internal/server`)** *(Implemented — RFC-0018)*: Zero-dependency stdlib `net/http` `/v1` JSON REST + Server-Sent Events daemon (`nano-harness serve`) bound to `127.0.0.1:8080` by default, with optional static Bearer token auth (mandatory on non-loopback binds), `Last-Event-ID` / `?after_seq=N` reconnectable SSE streaming, keepalive heartbeats, and ordered graceful shutdown.
- **Next Up** *(Planned)*: Conversation branching & time-travel (`RFC-0009`), Long-Horizon Context Engineering (`RFC-0016`), and evaluation harnesses.

## Development Workflow

`nano-harness` follows a lightweight **RFC-first, agent-assisted** development workflow:

- Read [AGENTS.md](./AGENTS.md) for project principles and workflow rules.
- Browse [rfcs/](./rfcs/README.md) for design docs and the [RFC template](./rfcs/0000-template.md).
- Workspace skills live in `.agents/skills/` (`draft-rfc`, `implement-rfc`).

## Getting Started

### Prerequisites

- [Go 1.25+](https://go.dev/dl/)

### Setup

```bash
# Copy environment variable template and configure GEMINI_API_KEY
cp .env.example .env
```

### Quick Start

```bash
# Print version or CLI flags (does not require GEMINI_API_KEY)
go run ./cmd/nano-harness --version
go run ./cmd/nano-harness --help

# Run the multi-turn agent loop with local tools (read_file, list_dir, bash)
go run ./cmd/nano-harness --verbose --prompt "List the files in this repo and tell me the Go module name from go.mod"

# Single-turn chat without local tools
go run ./cmd/nano-harness --no-tools --prompt "Reply with the single word: pong"

# Record a full JSONL trajectory and inspect step 1's exact model request
go run ./cmd/nano-harness --trace traces/conv-001.jsonl --verbose --prompt "List the files in this repo"
jq 'select(.type == "model_request" and .step == 1) | .request' traces/conv-001.jsonl
```

### Sessions & Resume

```bash
# Multi-turn SQLite sessions (defaults to ~/.nano-harness/sessions.db; override via --db or NANO_HARNESS_DB)
go run ./cmd/nano-harness --session demo --prompt "Remember the code word: MANGO."
go run ./cmd/nano-harness --session demo --prompt "What was the code word?"

# Resume seamlessly after hitting --max-steps (omit --prompt to continue from saved tool results)
go run ./cmd/nano-harness --session maxsteps-demo --max-steps 2 --verbose --prompt "Inspect the repository and summarize its packages"
go run ./cmd/nano-harness --session maxsteps-demo --verbose

# Manage SQLite sessions and interop with JSONL traces
go run ./cmd/nano-harness sessions list --limit 10
go run ./cmd/nano-harness sessions show demo
go run ./cmd/nano-harness sessions export --out traces/demo-export.jsonl demo
go run ./cmd/nano-harness sessions import --id demo-imported traces/demo-export.jsonl
go run ./cmd/nano-harness sessions delete demo-imported

# Legacy RFC-0006 JSONL file session mode (when --session ends with .jsonl or contains a path separator)
go run ./cmd/nano-harness --session traces/demo.jsonl --prompt "Remember the code word: MANGO."
```

### Context Compaction

```bash
# Automatic pre-run & mid-loop compaction (default limit: 128000 tokens at 75% threshold)
go run ./cmd/nano-harness --session demo --context-limit 64000 --verbose --prompt "Inspect all Go files and summarize"
go run ./cmd/nano-harness --session demo --no-auto-compact --prompt "Continue without automatic compaction"

# Manual compaction: dry-run preview, auto cascade, Tier 1 prune, or Tier 2 LLM summary
go run ./cmd/nano-harness sessions compact --dry-run demo
go run ./cmd/nano-harness sessions compact --strategy auto --keep-turns 4 --max-tool-bytes 2048 demo
go run ./cmd/nano-harness sessions compact --strategy prune --keep-turns 4 --max-tool-bytes 2048 demo
go run ./cmd/nano-harness sessions compact --strategy summarize --model gemini-2.5-flash --keep-turns 4 demo
```

### Agent Service (HTTP + SSE)

```bash
# Start the local HTTP + SSE agent server (binds 127.0.0.1:8080 by default;
# set NANO_HARNESS_API_TOKEN or --api-token for Bearer auth — required on non-loopback binds)
go run ./cmd/nano-harness serve --addr 127.0.0.1:8080

# Create a session, dispatch an async run, and stream live SSE events
curl -s -X POST http://127.0.0.1:8080/v1/sessions \
  -H "Content-Type: application/json" \
  -d '{"id":"api-demo","title":"API Demo"}'

RUN_ID=$(curl -s -X POST http://127.0.0.1:8080/v1/sessions/api-demo/runs \
  -H "Content-Type: application/json" \
  -d '{"prompt":"List the files in this repo and summarize the layout"}' \
  | jq -r '.run_id')

curl -N "http://127.0.0.1:8080/v1/sessions/api-demo/runs/${RUN_ID}/events"

# Inspect messages (raw or compacted active view), cancel an active run, or compact
curl -s "http://127.0.0.1:8080/v1/sessions/api-demo/messages?view=raw" | jq .
curl -s -X POST "http://127.0.0.1:8080/v1/sessions/api-demo/runs/${RUN_ID}/cancel" | jq .
curl -s -X POST "http://127.0.0.1:8080/v1/sessions/api-demo/compact" \
  -H "Content-Type: application/json" -d '{"dry_run":true}' | jq .
```

### Build & Verify

```bash
go build -o bin/nano-harness ./cmd/nano-harness
gofmt -l .
go vet ./...
go test -race -cover ./...
```

## Roadmap

- [x] Core Go foundation, Gemini provider, agent loop, local tools & JSONL tracing (`v0.1.0-starter`, `RFC-0001`–`0005`)
- [x] Conversation sessions, SQLite store backend & session CLI / JSONL interop (`RFC-0006`, `0011`, `0012`)
- [x] Non-destructive 3-tier context compaction: tool pruning, O(delta) LLM summarization & automatic mid-loop compaction (`RFC-0013`–`0015`)
- [x] Agent service & localhost HTTP + SSE conversation API (`RFC-0010`, `0017`, `0018`)
- [ ] Conversation branching & time-travel editing (`RFC-0009`)
- [ ] Long-horizon context engineering: observation offloading, pinned scratchpad & subagent isolation (`RFC-0016`)
- [ ] Evaluation harness & examples

## License

[MIT + NO CLAUDE (MITNC-1.0)](./LICENSE) © 2026 WillYii
