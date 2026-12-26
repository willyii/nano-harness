# RFC-0020: Harness Test Scripts & Repeatable Verification Suite

- **Status**: Draft (TODO)
- **Author**: WillYii / Antigravity
- **Created**: 2026-12-26
- **Updated**: 2026-12-26
- **Depends on**: [RFC-0004](./0004-tool-runtime-and-local-tools.md)
- **Supersedes / Superseded by**: None

## 1. Summary

**TODO**: Create a dedicated folder of lightweight, repeatable **test & verification scripts** that invoke `nano-harness` directly (via CLI and/or `nano-harness serve` HTTP+SSE API) to exercise real end-to-end agent workflows — such as repo verification checks, targeted file edits in isolated scratch workspaces, multi-turn resume, and iterative loop testing.

## 2. Problem & Goals

- Today, automated unit/integration tests use mock providers, while ad-hoc live testing against real models requires manually re-typing CLI flags or `curl` commands every time.
- As prompts, tools, compaction, and service behavior evolve, we need a simple, repeatable set of runnable scripts in a dedicated folder to verify end-to-end agent behavior in a loop without polluting the main repository or default session database.
- **Goals**:
  - Organize runnable scenario scripts in a dedicated repository directory (e.g., `scripts/verify/` or `evals/`).
  - Cover basic practical agent tasks out of the box (read-only verification, targeted file modification in a temp workspace, multi-turn session resume, compaction, and HTTP+SSE server smoke tests).
  - Support iterative / looped execution (`N` runs or watch/repeat) with clear pass/fail assertions and trace capture for debugging.

## 3. Non-Goals

- *(TODO — define scope boundaries when drafting full design; e.g., keep separate from heavy benchmark frameworks or CI-blocking live LLM tests.)*

## 4. Proposed Design

- *(TODO — define folder layout, script language such as shell vs. Go helper runner, isolated temp workspace + temp SQLite DB setup, scenario definitions, assertion checks, and loop/iteration flags.)*

## 5. Alternatives & Trade-offs

- *(TODO — compare plain POSIX/bash scripts vs. small Go CLI runner under `scripts/` or `evals/` vs. Makefile/task runner targets.)*

## 6. Implementation Plan

- *(TODO)*

## 7. Acceptance Criteria & Verification

- *(TODO)*

## 8. Open Questions

- [ ] Where should the scripts live (e.g., `scripts/verify/`, `evals/`, or `examples/verify/`)?
- [ ] Should scripts be plain shell scripts (`bash` + `jq`/`curl`), a small Go runner, or a hybrid?
- [ ] Which starter scenarios are highest value first (e.g., file-edit task in a temp repo copy, multi-turn memory/resume, tool-heavy verification, HTTP+SSE server loop)?
- [ ] How should pass/fail assertions and trace/cost reporting look when running a scenario repeatedly in a loop?

## 9. Implementation Notes

*(To be filled in during/after implementation.)*
