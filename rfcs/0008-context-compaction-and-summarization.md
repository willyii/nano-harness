# RFC-0008: Context Compaction & Summarization

- **Status**: Implemented
- **Author**: WillYii / Antigravity
- **Created**: 2026-12-25
- **Updated**: 2026-12-25
- **Depends on**: [RFC-0011](./0011-session-store-and-sqlite-backend.md), [RFC-0012](./0012-session-cli-management-and-jsonl-interop.md)
- **Supersedes / Superseded by**: Split into [RFC-0013](./0013-compaction-storage-and-tool-output-pruning.md), [RFC-0014](./0014-llm-structured-summarization-compaction.md), and [RFC-0015](./0015-automatic-and-mid-loop-compaction.md)

## 1. Summary

This RFC records the architecture decisions and decomposition for persistent, non-destructive context compaction in `nano-harness`. Rather than performing throwaway in-memory truncation on every run, compaction checkpoints are persisted in SQLite (`RFC-0011`) as an append-only overlay over immutable raw `messages` — keeping the complete original chat history intact for users while feeding a compact active context to the model across resumes.

Because the complete scope spans five subsystems (SQLite schema v2, dual-view `Store` APIs, deterministic pruning, LLM summarization, and `internal/loop` auto-compaction hooks), implementation has been **split into three incremental RFCs**:

1. **[RFC-0013: Compaction Storage Foundation & Deterministic Tool-Output Pruning](./0013-compaction-storage-and-tool-output-pruning.md)** — SQLite migration v2 (`compactions` table), dual views (`LoadHistory` raw vs. `LoadActiveContext` model-ready), compaction-aware `RunWriter` / `ListEvents`, pure `internal/compact` foundation (token estimator, safe cut boundary, Tier 1 tool-output pruning), and manual `nano-harness sessions compact` CLI.
2. **[RFC-0014: LLM-Driven Structured Summarization Compaction](./0014-llm-structured-summarization-compaction.md)** — Tier 2 LLM-generated structured handoff summaries in `internal/compact`, stacked O(delta) compactions via `parent_compaction_id`, Gemini role-alternation and `ThoughtSignature` safety, and `sessions compact --strategy summarize|auto`.
3. **[RFC-0015: Automatic & Mid-Loop Context Compaction](./0015-automatic-and-mid-loop-compaction.md)** — Optional `loop.Compactor` hook and `EventCompacted` lifecycle event in `internal/loop` (zero DB dependency), automatic pre-run and mid-loop Tier 1 → Tier 2 cascade triggers, configuration/CLI budget controls, and JSONL import/export handling for compacted traces.

> **Note for Downstream Dependencies**: Any RFC or module that depends on `RFC-0008` should reference the specific split RFC(s) it requires:
> - [RFC-0013](./0013-compaction-storage-and-tool-output-pruning.md) for the `compactions` table, `Store` dual-view contract, and deterministic tool-output pruning.
> - [RFC-0014](./0014-llm-structured-summarization-compaction.md) for LLM summarization checkpoints and stacked summaries.
> - [RFC-0015](./0015-automatic-and-mid-loop-compaction.md) for automatic budget-triggered and mid-loop compaction.

## 2. Problem & Goals

- Long-running agent sessions accumulate large tool outputs (`read_file`, `bash`) and multi-turn history, increasing token cost, latency, and risk of exceeding model context limits.
- Performing one-time in-memory compaction inside `internal/loop` without persistence forces re-compaction on every `--session` resume and wastes tokens/time.
- Mutating or deleting rows in `messages` would destroy auditability, break user-facing history inspection, and conflict with future branching/rewind (`RFC-0009`).
- **Goal**: Persist compaction checkpoints non-destructively in SQLite, separate raw user history from model active context, and ship deterministic pruning, LLM summarization, and automatic mid-loop compaction in three clean incremental milestones.

## 3. Non-Goals

- Implementing code directly under `RFC-0008` (all implementation and acceptance verification are tracked in [RFC-0013](./0013-compaction-storage-and-tool-output-pruning.md), [RFC-0014](./0014-llm-structured-summarization-compaction.md), and [RFC-0015](./0015-automatic-and-mid-loop-compaction.md)).
- Semantic retrieval / RAG / vector memory over compacted history (can be layered later as a separate RFC).
- Modifying or deleting raw `messages` rows.

## 4. Architecture Decisions

1. **Append-Only `compactions` Overlay (SQLite Migration v2)**:
   - Raw `messages` remain immutable. Compaction checkpoints live in a dedicated `compactions` table anchored to `through_message_id` (a foreign key to `messages.id`, not `seq`) with `parent_compaction_id` for stacked compactions.
   - Anchoring to `messages.id` ensures native forward compatibility with `RFC-0009` tree branching and rewind: rewinding before a compaction automatically falls back to an earlier checkpoint or raw history.
2. **Dual Views (`LoadHistory` vs. `LoadActiveContext`)**:
   - `LoadHistory` always returns the complete raw conversation history (with `RFC-0011` crash-safe tail rollback) for users, `sessions show`, and future UIs (`RFC-0010`).
   - `LoadActiveContext` projects the latest applicable compaction checkpoint plus verbatim tail messages for the model.
   - `RunWriter` records active `compaction_id` references in `events.payload_json` and never inserts synthetic summaries or pruned stubs into `messages`.
3. **Pure `internal/compact` Engine + Two-Tier Cascade**:
   - Compaction logic (token estimation, safe cut-point selection, Tier 1 tool-output pruning, Tier 2 LLM summarization) lives in a DB-free `internal/compact` package for simple unit testing.
   - Tier 1 (zero-LLM deterministic tool-output pruning) runs before Tier 2 (LLM structured summarization), and both persist their watermark (`through_message_id`) so resumed sessions keep a stable prompt prefix for KV/prompt caching.
4. **Decoupled `internal/loop` Hook**:
   - `internal/loop` stays database-free; automatic mid-loop compaction is injected via an optional `Compactor` interface in `loop.Options` (mirroring `ToolExecutor` and `EventHandler`).

## 5. Alternatives & Trade-offs

| Option | Pros | Cons | Decision |
| :--- | :--- | :--- | :--- |
| **Dedicated `compactions` table + dual views** | 100% pure raw history, O(N) events, native `RFC-0009` branching support, persistent across resumes | Requires compaction-aware `RunWriter` & `LoadActiveContext` | **Chosen** |
| Special synthetic rows in `messages` (`role='compaction'`) | Single-table reads | Pollutes raw history; complicates `parent_id` rewind and `RFC-0009` | Rejected |
| Ephemeral in-memory compaction in `internal/loop` | No DB changes | Re-compacts on every resume; wastes LLM calls and breaks prompt caching | Rejected |
| Single monolithic RFC for all compaction features | Fewer RFC files | Too large (5 subsystems at once); harder to review and verify cleanly | Rejected (Split into 0013–0015) |

## 6. Implementation Plan

Tracked in the three split RFCs:

1. [RFC-0013: Compaction Storage Foundation & Deterministic Tool-Output Pruning](./0013-compaction-storage-and-tool-output-pruning.md)
2. [RFC-0014: LLM-Driven Structured Summarization Compaction](./0014-llm-structured-summarization-compaction.md)
3. [RFC-0015: Automatic & Mid-Loop Context Compaction](./0015-automatic-and-mid-loop-compaction.md)

## 7. Acceptance Criteria & Verification

- [x] Architecture research completed covering SQLite schema, dual views, `RunWriter` safety, Gemini invariants, two-tier compaction, and `internal/loop` decoupling.
- [x] Implementation split into [RFC-0013](./0013-compaction-storage-and-tool-output-pruning.md), [RFC-0014](./0014-llm-structured-summarization-compaction.md), and [RFC-0015](./0015-automatic-and-mid-loop-compaction.md) with explicit dependency ordering.

## 8. Open Questions

- [x] Should compaction be triggered manually, automatically, or both? **Decision**: Both — manual `sessions compact` in `RFC-0013`/`RFC-0014`, automatic pre-run and mid-loop triggers in `RFC-0015`.
- [x] How should compaction checkpoints be represented so raw history remains auditable while active context stays compact? **Decision**: Append-only `compactions` table (migration v2) anchored to `through_message_id` with dual `Store` views (`LoadHistory` raw vs. `LoadActiveContext` model-ready).

## 9. Implementation Notes

*(Umbrella design record; concrete implementation notes will live in RFC-0013, RFC-0014, and RFC-0015.)*
