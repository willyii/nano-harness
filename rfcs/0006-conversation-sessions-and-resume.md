# RFC-0006: Conversation Sessions & Resume

- **Status**: Draft (TODO)
- **Author**: WillYii / Antigravity
- **Created**: 2026-12-24
- **Updated**: 2026-12-24
- **Supersedes / Superseded by**: None

## 1. Summary

**TODO**: Enable `nano-harness` to persist and **resume an existing conversation** across CLI invocations (continuing from prior conversation history instead of starting from scratch on every `--prompt` call).

## 2. Problem & Goals

- Today, each `nano-harness --prompt "..."` invocation starts a fresh conversation from scratch.
- Even when `--trace traces/conv-001.jsonl` appends multiple runs to the same file (`RFC-0005`), the CLI does not load prior turns back into `Runner.Run(ctx, history)`.
- **Goal**: Allow users to pick up an existing conversation where they left off and append new user turns/prompts cleanly.

## 3. Non-Goals

- *(TODO — define scope boundaries when drafting full design.)*

## 4. Proposed Design

- *(TODO — design session storage vs. trace-based history reconstruction, CLI flags such as `--session` / `--resume`, and edge cases.)*

## 5. Alternatives & Trade-offs

- *(TODO)*

## 6. Implementation Plan

- *(TODO)*

## 7. Acceptance Criteria & Verification

- *(TODO)*

## 8. Open Questions

- [ ] Decide whether to reconstruct history directly from a conversation's `.jsonl` trace file or maintain a dedicated session state file.
- [ ] Decide CLI UX for resuming a conversation (e.g., `--session <path>`, `--resume <id>`, or interactive REPL mode).

## 9. Implementation Notes

*(To be filled in during/after implementation.)*
