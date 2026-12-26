# RFCs (Request for Comments)

Design documents for `nano-harness`. Every significant architectural decision, new core module, or interface change starts here before code is written.

## Lifecycle

| Status | Meaning |
| :--- | :--- |
| `Draft` | Under discussion and refinement. **Do not implement yet.** |
| `Approved` | Signed off by the repository owner. Ready for implementation. |
| `Implemented` | Shipped in code and verified against acceptance criteria. |
| `Superseded` | Replaced by a newer RFC (link the replacement in the header). |
| `Rejected` | Explicitly decided against; kept for historical context. |

## Conventions

- File naming: `NNNN-short-kebab-title.md` (zero-padded 4-digit sequence starting at `0001`).
- Start from [0000-template.md](./0000-template.md).
- Keep RFCs lightweight and concrete — aim for 1–2 pages focused on interfaces, trade-offs, non-goals, and verifiable acceptance criteria.
- **No number collisions (append-only numbering)**: Always check `rfcs/` immediately before creating a new file. If a number is already occupied (e.g., by another concurrent conversation), never overwrite or collide — append using the next unused sequential number.
- **Splitting large RFCs**: An RFC may be split into multiple smaller, incremental RFCs. Keep the original RFC as the decision/umbrella record with links to the new child RFCs (appended at the end of `rfcs/`), and explicitly note the split for any downstream RFCs that depend on it.
- **Explicit hard dependencies**: Record blocking prerequisite RFCs in the `Depends on` header (and the `Depends On` column below). Do not add a separate `Blocked` status — readiness is derived from whether all hard prerequisites are `Implemented`.

## RFC Index

> **Append-only numbering**: Files remain flat in `rfcs/NNNN-*.md` with sequential IDs, grouped below by milestone/theme for readability. Next unused RFC number: `0022`.

### Template

| RFC | Title | Status | Depends On | Created | Updated |
| :--- | :--- | :--- | :--- | :--- | :--- |
| [0000](./0000-template.md) | RFC Template | Template | — | 2026-12-24 | 2026-12-25 |

### v0.1 — Core Foundation

| RFC | Title | Status | Depends On | Created | Updated |
| :--- | :--- | :--- | :--- | :--- | :--- |
| [0001](./0001-go-foundation-and-layout.md) | Go Project Foundation & Repository Layout | Implemented | — | 2026-12-24 | 2026-12-24 |
| [0002](./0002-model-provider-and-gemini.md) | Model Provider Interface & Gemini Adapter | Implemented | 0001 | 2026-12-24 | 2026-12-24 |
| [0003](./0003-core-agent-loop.md) | Core Agent Loop & Event Stream | Implemented | 0002 | 2026-12-24 | 2026-12-24 |
| [0004](./0004-tool-runtime-and-local-tools.md) | Tool Runtime, Local Tools & CLI Loop Integration | Implemented | 0003 | 2026-12-24 | 2026-12-24 |
| [0005](./0005-trajectory-tracing-and-observability.md) | Trajectory Tracing & Prompt Observability | Implemented | 0004 | 2026-12-24 | 2026-12-24 |

### v0.2 — Sessions & SQLite Storage

| RFC | Title | Status | Depends On | Created | Updated |
| :--- | :--- | :--- | :--- | :--- | :--- |
| [0006](./0006-conversation-sessions-and-resume.md) | Conversation Sessions & Resume | Implemented | 0005 | 2026-12-24 | 2026-12-25 |
| [0007](./0007-session-storage-and-database.md) | Session Storage Abstraction & Database Backend (Split → 0011, 0012) | Implemented | 0006 | 2026-12-25 | 2026-12-25 |
| [0011](./0011-session-store-and-sqlite-backend.md) | Session Store Interface & SQLite Backend | Implemented | 0006 | 2026-12-25 | 2026-12-25 |
| [0012](./0012-session-cli-management-and-jsonl-interop.md) | Session CLI Management & JSONL Interop | Implemented | 0011 | 2026-12-25 | 2026-12-25 |

### v0.2 — Context Compaction

| RFC | Title | Status | Depends On | Created | Updated |
| :--- | :--- | :--- | :--- | :--- | :--- |
| [0008](./0008-context-compaction-and-summarization.md) | Context Compaction & Summarization (Split → 0013, 0014, 0015) | Implemented | 0011, 0012 | 2026-12-25 | 2026-12-25 |
| [0013](./0013-compaction-storage-and-tool-output-pruning.md) | Compaction Storage Foundation & Deterministic Tool-Output Pruning | Implemented | 0011, 0012 | 2026-12-25 | 2026-12-25 |
| [0014](./0014-llm-structured-summarization-compaction.md) | LLM-Driven Structured Summarization Compaction | Implemented | 0013 | 2026-12-25 | 2026-12-25 |
| [0015](./0015-automatic-and-mid-loop-compaction.md) | Automatic & Mid-Loop Context Compaction | Implemented | 0014 | 2026-12-25 | 2026-12-25 |

### v0.3 — Agent Service & HTTP API

| RFC | Title | Status | Depends On | Created | Updated |
| :--- | :--- | :--- | :--- | :--- | :--- |
| [0010](./0010-agent-service-and-conversation-api.md) | Agent Service & Conversation Management API (Split → 0017, 0018) | Implemented | 0011, 0012, 0015 | 2026-12-25 | 2026-12-26 |
| [0017](./0017-in-process-agent-service.md) | In-Process Agent Service & Concurrency Control | Implemented | 0011, 0012, 0015 | 2026-12-26 | 2026-12-26 |
| [0018](./0018-http-sse-agent-server.md) | Localhost HTTP + SSE Agent Server | Implemented | 0017 | 2026-12-26 | 2026-12-26 |

### Upcoming / Planned

| RFC | Title | Status | Depends On | Created | Updated |
| :--- | :--- | :--- | :--- | :--- | :--- |
| [0009](./0009-branching-and-time-travel-editing.md) | Conversation Branching & Time-Travel Editing | Draft (TODO) | 0011 | 2026-12-25 | 2026-12-25 |
| [0016](./0016-long-horizon-context-engineering.md) | Long-Horizon Context Engineering & Anti-Degradation | Draft (TODO) | 0015 | 2026-12-25 | 2026-12-25 |
| [0019](./0019-client-ui-and-frontend.md) | Client UI & Interactive Frontend | Draft (TODO) | 0018 | 2026-12-26 | 2026-12-26 |
| [0020](./0020-harness-test-scripts-and-verification-suite.md) | Harness Test Scripts & Repeatable Verification Suite | Draft (TODO) | 0004 | 2026-12-26 | 2026-12-26 |
| [0021](./0021-system-prompts-tools-and-skills.md) | System Prompts, Built-in Tools & Skills | Draft (TODO) | 0004 | 2026-12-26 | 2026-12-26 |
