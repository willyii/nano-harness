# RFC-0009: Conversation Branching & Time-Travel Editing

- **Status**: Draft (TODO)
- **Author**: WillYii / Antigravity
- **Created**: 2026-12-25
- **Updated**: 2026-12-25
- **Supersedes / Superseded by**: None

## 1. Summary

**TODO**: Enable conversation branching, rewind/rollback to earlier turns, and time-travel editing so users can fork a session from any prior point or revise an earlier prompt without losing the original trajectory.

## 2. Problem & Goals

- Linear, append-only sessions (`RFC-0006`) do not let users undo a bad turn, retry a different approach from an earlier checkpoint, or compare alternative agent trajectories from the same state.
- **Goal**: Represent conversation history as a tree/DAG of turns (or checkpoints) so users can rewind, edit an earlier message, and branch into a new timeline while keeping prior branches inspectable.

## 3. Non-Goals

- *(TODO — define scope boundaries when drafting full design.)*

## 4. Proposed Design

- *(TODO — design parent-turn/branch pointers, rewind/fork semantics, interaction with RFC-0007 storage layer, and CLI UX for inspecting and switching branches.)*

## 5. Alternatives & Trade-offs

- *(TODO — compare file-copy forking vs. parent-linked tree/DAG turns in a database.)*

## 6. Implementation Plan

- *(TODO)*

## 7. Acceptance Criteria & Verification

- *(TODO)*

## 8. Open Questions

- [ ] Should branching depend on the database/storage abstraction in `RFC-0007`, or also support lightweight file-based forks?
- [ ] What should the CLI UX look like for listing checkpoints, rewinding/discarding turns, and switching between branches?

## 9. Implementation Notes

*(To be filled in during/after implementation.)*
