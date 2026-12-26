# nano-harness

> A minimal, hackable AI agent harness built from scratch.

> **Status:** v0.1 MVP (active development). Core agent loop, Gemini provider, local tools, JSONL trajectory tracing, and SQLite-backed session storage are implemented; RFC-driven iteration is ongoing.

## Overview

`nano-harness` is a personal open-source toy project exploring how to build a clean, understandable **agent harness** from first principles — the runtime scaffolding that turns an LLM into a reliable, tool-using agent.

## Architecture

```mermaid
flowchart LR
    Caller["Caller\n(CLI / Future HTTP+SSE Server)"]
    Runner["internal/loop\nCore Agent Loop (RFC-0003)"]
    Provider["internal/provider\nModel Provider (RFC-0002)"]
    ToolExec["loop.ToolExecutor\n(Consumer Interface)"]
    ToolReg["internal/tool\nLocal Tools (RFC-0004)"]
    Observer["EventHandler\n(OnEvent Stream)"]
    Trace["internal/trace\nJSONL Tracer (RFC-0005)"]
    Store["internal/store/sqlite\nSQLite Session Store (RFC-0011)"]

    Caller -->|"Run(ctx, history)"| Runner
    Runner -->|"Generate(ctx, req)"| Provider
    Runner -->|"Definitions() / Execute()"| ToolExec
    ToolReg -.->|"implements implicitly"| ToolExec
    Runner -->|"Lifecycle Events"| Observer
    Observer -.->|"renders / streams"| Caller
    Observer -.->|"records trajectory"| Trace
    Observer -.->|"persists sessions"| Store
```

*(See [RFC-0003](./rfcs/0003-core-agent-loop.md) for the full agent loop state machine and [rfcs/](./rfcs/README.md) for all design docs.)*

## Building Blocks

- **Model Provider (`internal/provider`)** *(Implemented — RFC-0002)*: Vendor-neutral `Provider` interface and Gemini adapter with lossless multi-turn thought signatures.
- **Agent Loop (`internal/loop`)** *(Implemented — RFC-0003)*: Stateless, concurrency-safe multi-turn `Runner` with deterministic stop conditions and structured lifecycle events.
- **Tool Runtime (`internal/tool`)** *(Implemented — RFC-0004)*: `Tool` registry and workspace-confined local tools (`read_file`, `list_dir`, `bash`) wired into the CLI.
- **Observability (`internal/trace`)** *(Implemented — RFC-0005)*: Zero-dependency, append-friendly JSONL trajectory tracing (`--trace`) capturing full requests, responses, and tool calls.
- **Conversation Sessions, SQLite Store & Compaction (`internal/store`, `internal/store/sqlite`, `internal/compact`, CLI)** *(Implemented — RFC-0006, RFC-0011, RFC-0012, RFC-0013, RFC-0014, RFC-0015)*: Durable multi-turn sessions (`--session <id>`) stored in a zero-CGO SQLite database (`~/.nano-harness/sessions.db`, configurable via `NANO_HARNESS_DB` or `--db`), with seamless `--max-steps` continuation, optional `--trace` teeing, `sessions` management subcommands (`list`, `show`, `compact`, `delete`, `export`, `import`), non-destructive Tier 1 tool-output pruning and Tier 2 LLM-driven structured summarization (`--strategy auto|prune|summarize`), automatic pre-run and mid-loop context compaction (`--context-limit`, `--no-auto-compact`, `NANO_HARNESS_CONTEXT_LIMIT`, `NANO_HARNESS_COMPACT_THRESHOLD`), and backwards-compatible `.jsonl` file sessions (`--session path/to/file.jsonl`).
- **Evaluation** *(Planned)*: Reproducible harnesses for replaying and evaluating agent trajectories.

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

### Build & Run

```bash
# Print version (does not require GEMINI_API_KEY)
go run ./cmd/nano-harness --version

# Show CLI flags
go run ./cmd/nano-harness --help

# Send a prompt using the multi-turn agent loop with local tools (read_file, list_dir, bash)
go run ./cmd/nano-harness --verbose --prompt "List the files in this repo and tell me the Go module name from go.mod"

# Run a single-turn prompt without local tools
go run ./cmd/nano-harness --no-tools --prompt "Reply with the single word: pong"

# Limit agent loop steps and print model reasoning thoughts to stderr
go run ./cmd/nano-harness --max-steps 5 --show-thoughts --prompt "Explain Go interfaces in one sentence"

# Record a full JSONL trajectory (append-friendly per conversation) and inspect the exact prompt sent on step 1
go run ./cmd/nano-harness --trace traces/conv-001.jsonl --verbose --prompt "List the files in this repo"
jq 'select(.type == "model_request" and .step == 1) | .request' traces/conv-001.jsonl

# Multi-turn conversation sessions backed by SQLite (defaults to ~/.nano-harness/sessions.db; override via --db or NANO_HARNESS_DB)
go run ./cmd/nano-harness --session demo --prompt "Remember the code word: MANGO."
go run ./cmd/nano-harness --session demo --prompt "What was the code word?"

# Use a custom SQLite database path and tee raw JSONL trajectory events to --trace at the same time
go run ./cmd/nano-harness --db /tmp/sessions.db --session demo --trace traces/demo.jsonl --prompt "Summarize our conversation"

# Resume seamlessly after hitting --max-steps (omit --prompt to continue from saved tool results)
go run ./cmd/nano-harness --session maxsteps-demo --max-steps 2 --verbose --prompt "Inspect the repository and summarize its packages"
go run ./cmd/nano-harness --session maxsteps-demo --verbose

# Configure automatic pre-run and mid-loop context compaction (or disable it)
go run ./cmd/nano-harness --session demo --context-limit 64000 --verbose --prompt "Inspect all Go files and summarize"
go run ./cmd/nano-harness --session demo --no-auto-compact --prompt "Continue without automatic compaction"

# Legacy RFC-0006 JSONL file session mode (triggered when --session ends with .jsonl or contains a path separator)
go run ./cmd/nano-harness --session traces/demo.jsonl --prompt "Remember the code word: MANGO."
go run ./cmd/nano-harness --session traces/demo.jsonl --prompt "What was the code word?"

# Manage SQLite sessions and interop with RFC-0005 JSONL traces
go run ./cmd/nano-harness sessions list
go run ./cmd/nano-harness sessions list --limit 10 --json
go run ./cmd/nano-harness sessions show demo
go run ./cmd/nano-harness sessions compact --dry-run demo
go run ./cmd/nano-harness sessions compact --strategy auto --keep-turns 4 --max-tool-bytes 2048 demo
go run ./cmd/nano-harness sessions compact --strategy prune --keep-turns 4 --max-tool-bytes 2048 demo
go run ./cmd/nano-harness sessions compact --strategy summarize --model gemini-2.5-flash --keep-turns 4 demo
go run ./cmd/nano-harness sessions export demo | jq 'select(.type == "model_request" and .step == 1) | .request'
go run ./cmd/nano-harness sessions export --out traces/demo-export.jsonl demo
go run ./cmd/nano-harness sessions import --id demo-imported traces/demo-export.jsonl
go run ./cmd/nano-harness sessions delete demo-imported

# Build local binary
go build -o bin/nano-harness ./cmd/nano-harness
```

### Verify

```bash
gofmt -l .
go vet ./...
go test -race -v ./...
```

## Roadmap

- [x] Basic repository setup
- [x] Choose tech stack & core design
- [x] Implement minimal agent loop + first tool
- [x] Add tracing / trajectory logging
- [x] Prepare for public open-source release
- [x] Add conversation sessions & resume (`RFC-0006`)
- [x] Add SQLite session store backend (`RFC-0011`)
- [x] Add session CLI management & JSONL interop (`RFC-0012`)
- [ ] Add evaluation harness & examples

## License

[MIT + NO CLAUDE (MITNC-1.0)](./LICENSE) © 2026 WillYii
