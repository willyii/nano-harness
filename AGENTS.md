# AGENTS.md

Instructions for AI coding agents working in `nano-harness`.

## 1. Project Principles

- **Minimal & Hackable**: Favor clarity, small modules, and explicit data flow over premature abstraction or heavy frameworks.
- **English Only**: Write all documentation, RFCs, code comments, and commit messages in clear, concise English.
- **Single Source of Truth**: Architectural decisions live in `rfcs/`. Code and RFCs must stay aligned.

## 2. RFC-First Development Workflow

This repository uses a lightweight **RFC-driven workflow** where humans own direction and design decisions, and agents draft specs and implement approved designs.

### When an RFC IS Required
- Choosing or changing the tech stack or core dependencies
- Adding a new core module (e.g., agent loop, tool runtime, memory, tracing, evals)
- Changing public interfaces, schemas, or execution protocols
- Major architectural refactors

### When an RFC is NOT Required
- Typos, formatting, or small documentation edits
- Small, isolated bug fixes that do not alter design contracts
- Adding unit tests for existing behavior
- Routine cleanup or dependency bumps

### Non-Negotiable Rules
1. **No Code Before Approval**: For any RFC-scoped change, never write implementation code until the RFC exists in `rfcs/` and has been explicitly approved by the repository owner (`Status: Approved`).
2. **Respect Dependency Gates**: Never implement an RFC if any hard prerequisite listed in its `Depends on` header is not yet `Implemented`. When checking prerequisites, read only their metadata headers (first ~15 lines) to conserve context, and follow `Split into` links recursively if a prerequisite was split.
3. **Respect Non-Goals**: Treat each RFC's `Non-Goals` section as a hard boundary against scope creep.
4. **No Silent Spec Drift**: If implementation uncovers a flaw, edge case, or better design that conflicts with an approved RFC, stop and propose an update to the RFC before diverging.
5. **Verify Against Acceptance Criteria**: Before marking an RFC `Implemented`, run and verify every check listed in its `Acceptance Criteria & Verification` section.
6. **Never Commit Secrets**: Keep API keys and credentials in `.env` (gitignored); document required variables in `.env.example`.
7. **Use Swarm for RFC Implementation**: When implementing an approved RFC, always coordinate execution using the `swarm` tool (loading `swarm_pane` first for the Overview plan) with dedicated builder and independent verifier/reviewer workers.

## 3. Repository Workflow Assets

- `rfcs/README.md` — RFC index and lifecycle guide
- `rfcs/0000-template.md` — Standard lightweight RFC template
- `.agents/skills/draft-rfc/SKILL.md` — Procedure for aligning on and drafting a new RFC
- `.agents/skills/implement-rfc/SKILL.md` — Procedure for implementing and closing an approved RFC
