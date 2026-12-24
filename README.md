# nano-harness

> A minimal, hackable AI agent harness built from scratch.

> **Status:** Early development (private WIP). Architecture, tech stack, and core modules are actively being designed.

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

    Caller -->|"Run(ctx, history)"| Runner
    Runner -->|"Generate(ctx, req)"| Provider
    Runner -->|"Definitions() / Execute()"| ToolExec
    ToolReg -.->|"implements implicitly"| ToolExec
    Runner -->|"Lifecycle Events"| Observer
    Observer -.->|"renders / streams"| Caller
```

*(See [RFC-0003](./rfcs/0003-core-agent-loop.md) for the full agent loop state machine and design details.)*

## Planned Building Blocks

- **Agent Loop**: Turn orchestration, stop conditions, retries, and streaming.
- **Tool Runtime**: Tool schema definitions, structured execution, validation, and safety boundaries.
- **Context & Memory**: Prompt assembly, conversation state, compaction, and working memory.
- **Observability**: Lightweight tracing, logging, and replay of agent trajectories.
- **Evaluation**: Reproducible harnesses for testing agent behavior on sample tasks.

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

# Send a single-turn prompt to Gemini (requires GEMINI_API_KEY in env or .env)
go run ./cmd/nano-harness --prompt "Reply with the single word: pong"

# Print model reasoning thoughts to stderr (if returned by the model)
go run ./cmd/nano-harness --prompt "Explain Go interfaces in one sentence" --show-thoughts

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
- [ ] Implement minimal agent loop + first tool
- [ ] Add tracing / trajectory logging
- [ ] Add evaluation harness & examples
- [ ] Prepare for public open-source release

## License

MIT © 2026 WillYii
