# RFC-0021: System Prompts, Built-in Tools & Skills

- **Status**: Draft (TODO)
- **Author**: WillYii / Antigravity
- **Created**: 2026-12-26
- **Updated**: 2026-12-26
- **Depends on**: [RFC-0004](./0004-tool-runtime-and-local-tools.md)
- **Supersedes / Superseded by**: None

## 1. Summary

**TODO**: Explore and design three core agent-capability layers for `nano-harness`: configurable **system prompts** (whether and how default/custom system instructions should be composed), an expanded set of **built-in local tools** (beyond `read_file`, `list_dir`, and `bash`), and a lightweight **skills** mechanism for loading reusable domain instructions and workflows on demand.

> **Note**: This RFC spans three closely related capability areas. When exploring details, consider whether to keep them unified or split into focused child RFCs (e.g., system prompt composition, built-in editing/search tools, and skills discovery/loading).

## 2. Problem & Goals

- Currently, `nano-harness` runs with an empty default system prompt (unless passed programmatically via `loop.Options` or `POST /runs`), only three local tools (`read_file`, `list_dir`, `bash`), and no built-in way to discover or load reusable skill files.
- Performing reliable file edits, codebase search, or specialized workflows requires either ad-hoc `bash` commands or repeating instructions manually in every prompt.
- **Goals**:
  - Evaluate whether `nano-harness` should ship a minimal default system prompt, support user/project instruction files (e.g., `AGENTS.md` / CLI `--system-prompt`), or keep system prompts strictly opt-in.
  - Design clean, safe built-in tools (such as structured file editing/writing and workspace search/grep) that follow `RFC-0004` workspace confinement.
  - Explore a minimal, hackable **skills** format and loading mechanism (e.g., `SKILL.md` discovery + lazy injection) so capabilities can be extended without bloating the base prompt.

## 3. Non-Goals

- *(TODO — define scope boundaries when drafting full design or splitting into child RFCs.)*

## 4. Proposed Design

- *(TODO — explore system prompt layering & CLI/API/session persistence, new built-in tool schemas and safety guards, and skill discovery/activation lifecycle.)*

## 5. Alternatives & Trade-offs

- *(TODO — compare minimal/empty default prompt vs. opinionated coding-agent prompt; dedicated `edit_file`/`write_file`/`grep` tools vs. relying on `bash`; static skill injection vs. progressive on-demand skill loading.)*

## 6. Implementation Plan

- *(TODO — likely to be decomposed into incremental child RFCs once design decisions are settled.)*

## 7. Acceptance Criteria & Verification

- *(TODO)*

## 8. Open Questions

- [ ] Should `nano-harness` have a built-in default system prompt, stay empty by default unless configured, or load workspace files (like `AGENTS.md`) automatically?
- [ ] Should system prompts be configured per-session (persisted in SQLite `sessions`), per-run, or layered (base + workspace + per-run)?
- [ ] Which new built-in tools should be prioritized first (e.g., `write_file`, `edit_file`, `search_files` / `grep`, `glob`)?
- [ ] What skills format and discovery paths should `nano-harness` adopt (e.g., standard `SKILL.md` frontmatter with lazy loading via tool or prompt catalog)?
- [ ] Should this RFC be split into separate child RFCs for System Prompts, Built-in Tools, and Skills?

## 9. Implementation Notes

*(To be filled in during/after implementation.)*
