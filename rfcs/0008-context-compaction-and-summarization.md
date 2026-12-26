# RFC-0008: Context Compaction & Summarization

- **Status**: Draft (TODO)
- **Author**: WillYii / Antigravity
- **Created**: 2026-12-25
- **Updated**: 2026-12-25
- **Supersedes / Superseded by**: None

## 1. Summary

**TODO**: Add context compaction and history summarization so long-running conversations and tool-heavy agent trajectories stay within model context limits without degrading quality or ballooning token usage.

## 2. Problem & Goals

- As multi-turn sessions (`RFC-0006`) accumulate tool outputs (such as large `read_file` or `bash` results), passing the full raw history on every turn increases latency, cost, and eventually exceeds the model's context window.
- **Goal**: Automatically or explicitly compact older turns and verbose tool outputs into concise summaries while preserving recent working context and full raw history for auditing.

## 3. Non-Goals

- *(TODO — define scope boundaries when drafting full design.)*

## 4. Proposed Design

- *(TODO — design token-budget triggers, tool-result pruning vs. LLM-generated summaries, non-destructive compaction checkpoints, and CLI flags/commands.)*

## 5. Alternatives & Trade-offs

- *(TODO — compare sliding-window truncation, tool-output pruning, and LLM summarization checkpoints.)*

## 6. Implementation Plan

- *(TODO)*

## 7. Acceptance Criteria & Verification

- *(TODO)*

## 8. Open Questions

- [ ] Should compaction be triggered automatically by a token/message threshold, manually via a CLI flag/command, or both?
- [ ] How should compaction checkpoints be represented in the session log/database so raw history remains auditable while active context stays compact?

## 9. Implementation Notes

*(To be filled in during/after implementation.)*
