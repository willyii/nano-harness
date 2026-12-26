# RFC-0016: Long-Horizon Context Engineering & Anti-Degradation

- **Status**: Draft (TODO)
- **Author**: WillYii / Antigravity
- **Created**: 2026-12-25
- **Updated**: 2026-12-25
- **Depends on**: [RFC-0015](./0015-automatic-and-mid-loop-compaction.md)
- **Supersedes / Superseded by**: None

## 1. Summary

**TODO**: Address long-horizon context failures that persist even with automatic Tier 1/Tier 2 compaction (`RFC-0013`–`RFC-0015`) — specifically post-compaction context overflow from oversized tool outputs, repeated-compaction quality degradation (summary-of-a-summary drift), and monolithic single-window bloat during multi-hour coding sessions.

## 2. Problem & Goals

- Even with rolling $O(\Delta)$ compaction and fixed summary budgets, very long sessions still encounter three structural limits:
  1. **Post-compaction overflow**: A single massive tool result or repeated file reads appended after compaction can immediately push context over the model window again.
  2. **Repeated compaction degradation**: Stacking 5–10+ summaries progressively dilutes hard user constraints, exact identifiers, and negative rules (e.g., "do not modify directory X").
  3. **Main-window pollution**: Broad codebase exploration, multi-file debugging, and verbose test runs crowd the primary working memory.
- **Goal**: Introduce complementary context-engineering primitives that prevent bloat at the source and keep durable constraints outside the lossy rolling-summary path.

## 3. Non-Goals

- *(TODO — define scope boundaries when drafting full design; likely split into incremental child RFCs.)*

## 4. Proposed Directions

*(TODO — evaluate, prioritize, and potentially split into dedicated RFCs:)*

1. **Observation Offloading & Reference Pointers**: Intercept oversized tool outputs at the tool-runtime boundary (above a configurable byte/token threshold), persist the raw output to a session-scoped scratch file, and return a compact pointer (e.g., file path + line count + preview) so the model can selectively `read_file` / `grep` only the slices it needs.
2. **Pinned Scratchpad / External Working Memory**: Maintain a structured, editable state block (core goal, non-negotiable constraints, task checklist, key file paths) stored outside the rolling compaction summary and pinned at a stable position in every request so repeated compactions never dilute critical invariants.
3. **Deterministic File-Read Deduplication**: Detect repeated `read_file` calls targeting the same path within active context and deterministically supersede older snapshots with compact stubs before triggering LLM summarization.
4. **Subagent Context Isolation**: Delegate heavy read-only exploration, log triage, or test debugging to short-lived subagents with isolated context windows that return only concise synthesized findings to the parent session.
5. **Emergency Context Recovery**: Define deterministic recovery behavior when even minimum-tail compaction cannot fit within the hard model window (e.g., structured session handoff / clean bootstrap prompt).

## 5. Alternatives & Trade-offs

- *(TODO — compare disk-backed offloading vs. SQLite blob pointers, and automatic vs. tool-driven scratchpad updates.)*

## 6. Implementation Plan

- *(TODO)*

## 7. Acceptance Criteria & Verification

- *(TODO)*

## 8. Open Questions

- [ ] Which direction gives the highest leverage first — Observation Offloading at the tool boundary, Pinned Scratchpad, or File-Read Deduplication?
- [ ] Should Subagent Context Isolation be its own standalone RFC separate from single-agent context engineering?
- [ ] Where should offloaded tool outputs live on disk (e.g., `~/.nano-harness/artifacts/<session-id>/`) and what should their retention/cleanup policy be on `sessions delete`?

## 9. Implementation Notes

*(To be filled in during/after implementation.)*
