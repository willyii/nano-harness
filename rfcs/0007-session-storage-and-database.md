# RFC-0007: Session Storage Abstraction & Database Backend

- **Status**: Implemented
- **Author**: WillYii / Antigravity
- **Created**: 2026-12-25
- **Updated**: 2026-12-25
- **Supersedes / Superseded by**: Split into [RFC-0011](./0011-session-store-and-sqlite-backend.md) and [RFC-0012](./0012-session-cli-management-and-jsonl-interop.md)

## 1. Summary

This RFC completed the architecture investigation, technology selection, and scoping for abstracting `nano-harness` conversation and trajectory persistence behind a storage interface backed by SQLite.

Because the full scope (storage interface, SQLite backend & migrations, CLI dual-mode `--session`, session management subcommands, and lossless JSONL import/export) is roughly twice the size of a typical `nano-harness` RFC, implementation has been **split into two incremental RFCs**:

1. **[RFC-0011: Session Store Interface & SQLite Backend](./0011-session-store-and-sqlite-backend.md)** — `internal/store` interface, `internal/store/sqlite` backend (`github.com/ncruces/go-sqlite3`), `PRAGMA user_version` migrations, `NANO_HARNESS_DB` / `--db` config, and dual-mode `--session <id-or-path>` CLI integration.
2. **[RFC-0012: Session CLI Management & JSONL Interop](./0012-session-cli-management-and-jsonl-interop.md)** — `nano-harness sessions` CLI subcommands (`list`, `show`, `delete`) and lossless `RFC-0005` JSONL `export` / `import`.

> **Note for Downstream Dependencies**: Any RFC or module that depends on `RFC-0007` (including [RFC-0008: Context Compaction & Summarization](./0008-context-compaction-and-summarization.md), [RFC-0009: Conversation Branching & Time-Travel Editing](./0009-branching-and-time-travel-editing.md), and [RFC-0010: Agent Service & Conversation Management API](./0010-agent-service-and-conversation-api.md)) should treat `RFC-0007` as split into two RFCs and depend on:
> - [RFC-0011](./0011-session-store-and-sqlite-backend.md) for the `internal/store` contract, SQLite schema (`sessions`, `runs`, `messages`, `events`), and migration framework.
> - [RFC-0012](./0012-session-cli-management-and-jsonl-interop.md) for session inspection/management CLI UX and JSONL import/export compatibility.

## 2. Problem & Goals

- Under `RFC-0005` and `RFC-0006`, `nano-harness` persisted raw JSONL trace files directly to user-specified file paths.
- Every `model_request` duplicated the full conversation transcript and tool definitions (O(N²) disk growth and full-file rescanning on resume), and there was no session metadata, listing, concurrency protection, or relational foundation for compaction (`RFC-0008`) and branching (`RFC-0009`).
- **Goal**: Select the storage architecture and Go embedded database backend, define the core schema and compatibility strategy, and decompose delivery into cleanly reviewable RFCs.

## 3. Non-Goals

- Implementing code directly under `RFC-0007` (all code changes are tracked and verified in [RFC-0011](./0011-session-store-and-sqlite-backend.md) and [RFC-0012](./0012-session-cli-management-and-jsonl-interop.md)).
- Implementing compaction checkpoints (`RFC-0008`) or branching/time-travel (`RFC-0009`), beyond reserving clean schema extension points (`messages.parent_id`, immutable `messages`, and `events.payload_json.message_ids`).

## 4. Architecture & Technology Selection Decisions

The following decisions were finalized and carry forward into `RFC-0011` and `RFC-0012`:

1. **Architecture — SQLite Primary Store + JSONL Import/Export**:
   - SQLite serves as the single ACID source of truth (WAL mode, foreign keys enabled), eliminating dual-write drift while preserving `RFC-0005` / `RFC-0006` hackability via JSONL export/import and backwards-compatible `.jsonl` path mode for `--session`.
2. **Go SQLite Driver — `github.com/ncruces/go-sqlite3` via stdlib `database/sql`**:
   - Zero-CGO (`CGO_ENABLED=0` cross-compiles cleanly), minimal `go.mod` footprint (aligning with `nano-harness`'s minimal dependency ethos), modern SQLite with WAL / JSON1 / FTS5 / recursive CTEs, and clean `-race` behavior.
   - Driver import and DSN pragmas are isolated in a single file inside `internal/store/sqlite` so swapping drivers (e.g., to `modernc.org/sqlite`) remains a ~5-line change.
3. **O(N) Storage with Full Prompt Observability**:
   - Store canonical `provider.Message` rows once in `messages` and per-run `system_prompt` / `tools_json` once in `runs`.
   - `model_request` events store ordered `message_ids` references rather than duplicating message payloads, reducing storage from O(N²) to O(N) while reconstructing exact `provider.Request` snapshots losslessly.
4. **Default Database Path**:
   - `~/.nano-harness/sessions.db` (overridable via `NANO_HARNESS_DB` env var or `--db <path>` flag; falls back to `.nano-harness/sessions.db` if `$HOME` is unavailable), opened lazily so stateless `--prompt` invocations perform zero DB I/O.

## 5. Alternatives & Trade-offs

| Option | Pros | Cons | Decision |
| :--- | :--- | :--- | :--- |
| **SQLite primary (`ncruces/go-sqlite3`) + JSONL interop** | Zero-CGO, minimal `go.mod` deps, ACID single source of truth, native SQL/CTEs for `RFC-0008`/`RFC-0009`, `sqlite3` + `jq` inspectable | First cold build compiles generated Go code (cached thereafter) | **Chosen** |
| `modernc.org/sqlite` | Zero-CGO, wide adoption, fast cold builds | ~15+ indirect `modernc.org/*` modules, occasional `libc`/`checkptr` friction under `-race` | Runner-up (easy swap via `database/sql`) |
| `mattn/go-sqlite3` (CGO) | Fastest raw speed, tiny Go dep | Requires C toolchain / breaks `CGO_ENABLED=0` | Rejected |
| Embedded KV (`bbolt`) | Zero-CGO, tiny binary | No SQL/indexes/joins; heavy manual work for listing, compaction, and DAGs | Rejected |
| Hybrid JSONL SoT + SQLite index | Keeps raw `.jsonl` as primary | Dual-write sync-drift risk; append-only files conflict with DAG branching | Rejected |

## 6. Implementation Plan

Tracked in the two split RFCs:

1. [RFC-0011: Session Store Interface & SQLite Backend](./0011-session-store-and-sqlite-backend.md)
2. [RFC-0012: Session CLI Management & JSONL Interop](./0012-session-cli-management-and-jsonl-interop.md)

## 7. Acceptance Criteria & Verification

- [x] Codebase audit completed covering `internal/trace`, `internal/loop`, `internal/provider`, `cmd/nano-harness`, `RFC-0008`, and `RFC-0009`.
- [x] Storage architecture and Go embedded database driver selected and documented.
- [x] Implementation split into [RFC-0011](./0011-session-store-and-sqlite-backend.md) and [RFC-0012](./0012-session-cli-management-and-jsonl-interop.md) with explicit downstream dependency links.

## 8. Open Questions

- [x] Should this RFC be split into smaller incremental RFCs? **Decision**: Yes — split into [RFC-0011](./0011-session-store-and-sqlite-backend.md) (core store + SQLite + dual-mode `--session`) and [RFC-0012](./0012-session-cli-management-and-jsonl-interop.md) (`sessions` CLI + JSONL import/export).
- [x] Which SQLite driver and default DB path should be used? **Decision**: `github.com/ncruces/go-sqlite3` via `database/sql` and `~/.nano-harness/sessions.db` (`NANO_HARNESS_DB` / `--db` override).

## 9. Implementation Notes

- **Status rationale**: Marked `Implemented` as the completed investigation, technology-selection, and architecture-decision record; concrete code delivery and verification live in [RFC-0011](./0011-session-store-and-sqlite-backend.md) and [RFC-0012](./0012-session-cli-management-and-jsonl-interop.md).
- **Downstream RFCs**: [RFC-0008](./0008-context-compaction-and-summarization.md), [RFC-0009](./0009-branching-and-time-travel-editing.md), and [RFC-0010](./0010-agent-service-and-conversation-api.md) depend on [RFC-0011](./0011-session-store-and-sqlite-backend.md) (and optionally [RFC-0012](./0012-session-cli-management-and-jsonl-interop.md) for CLI/export workflows).
