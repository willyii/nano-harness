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

## RFC Index

| RFC | Title | Status | Created | Updated |
| :--- | :--- | :--- | :--- | :--- |
| [0000](./0000-template.md) | RFC Template | Template | 2026-12-24 | 2026-12-24 |
| [0001](./0001-go-foundation-and-layout.md) | Go Project Foundation & Repository Layout | Implemented | 2026-12-24 | 2026-12-24 |
| [0002](./0002-model-provider-and-gemini.md) | Model Provider Interface & Gemini Adapter | Implemented | 2026-12-24 | 2026-12-24 |
| [0003](./0003-core-agent-loop.md) | Core Agent Loop & Event Stream | Implemented | 2026-12-24 | 2026-12-24 |
| [0004](./0004-tool-runtime-and-local-tools.md) | Tool Runtime, Local Tools & CLI Loop Integration | Implemented | 2026-12-24 | 2026-12-24 |
| [0005](./0005-trajectory-tracing-and-observability.md) | Trajectory Tracing & Prompt Observability | Implemented | 2026-12-24 | 2026-12-24 |
| [0006](./0006-conversation-sessions-and-resume.md) | Conversation Sessions & Resume | Implemented | 2026-12-24 | 2026-12-25 |
| [0007](./0007-session-storage-and-database.md) | Session Storage Abstraction & Database Backend (Split → 0011, 0012) | Implemented | 2026-12-25 | 2026-12-25 |
| [0008](./0008-context-compaction-and-summarization.md) | Context Compaction & Summarization | Draft (TODO) | 2026-12-25 | 2026-12-25 |
| [0009](./0009-branching-and-time-travel-editing.md) | Conversation Branching & Time-Travel Editing | Draft (TODO) | 2026-12-25 | 2026-12-25 |
| [0010](./0010-agent-service-and-conversation-api.md) | Agent Service & Conversation Management API | Draft (TODO) | 2026-12-25 | 2026-12-25 |
| [0011](./0011-session-store-and-sqlite-backend.md) | Session Store Interface & SQLite Backend | Draft | 2026-12-25 | 2026-12-25 |
| [0012](./0012-session-cli-management-and-jsonl-interop.md) | Session CLI Management & JSONL Interop | Draft | 2026-12-25 | 2026-12-25 |
| [0010](./0010-agent-service-and-conversation-api.md) | Agent Service & Conversation Management API *(depends on 0007)* | Draft (TODO) | 2026-12-25 | 2026-12-25 |
