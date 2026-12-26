# RFC-0019: Client UI & Interactive Frontend

- **Status**: Draft (TODO)
- **Author**: WillYii / Antigravity
- **Created**: 2026-12-26
- **Updated**: 2026-12-26
- **Depends on**: [RFC-0018](./0018-http-sse-agent-server.md)
- **Supersedes / Superseded by**: None

## 1. Summary

**TODO**: Design and build an interactive **Client / UI** on top of the `nano-harness` HTTP + SSE Agent Server (`RFC-0018`), giving users a rich visual way to browse sessions, send turns, observe live tool calls and reasoning events over SSE, cancel active runs, inspect compaction checkpoints, and manage workspaces.

> **Note**: This is a large architectural milestone. When revisiting this RFC for full design, expect to explore UI form factors (Web UI, TUI, and/or thin remote CLI `--server` mode), static hosting / CORS boundaries, and potentially split delivery into incremental child RFCs.

## 2. Problem & Goals

- With `RFC-0017` and `RFC-0018` shipped, `nano-harness` exposes a full `/v1` HTTP REST + SSE API, but interacting with it currently requires raw `curl` commands or one-shot CLI invocations.
- Multi-step tool trajectories, reasoning thoughts, compaction state, and concurrent sessions are much easier to inspect and steer through a dedicated interactive client UI.
- **Goals**:
  - Explore and select the primary client form factor(s) (e.g., local Web UI, TUI, or remote CLI client).
  - Connect cleanly to `nano-harness serve` using `/v1` REST + `Last-Event-ID` SSE streaming without bypassing the service API.
  - Provide intuitive workflows for session switching, live step/tool event rendering, cancellation, and history/compaction inspection.

## 3. Non-Goals

- *(TODO — define scope boundaries when drafting full design or splitting into child RFCs.)*

## 4. Proposed Design

- *(TODO — explore frontend stack/packaging, embedded static asset serving vs. standalone dev client, CORS/auth token UX for localhost, real-time SSE event rendering, and session/run/compaction views.)*

## 5. Alternatives & Trade-offs

- *(TODO — compare embedded minimal Web UI vs. separate SPA app vs. Go TUI vs. remote CLI `--server` client.)*

## 6. Implementation Plan

- *(TODO — likely to be decomposed into smaller RFCs when explored in detail.)*

## 7. Acceptance Criteria & Verification

- *(TODO)*

## 8. Open Questions

- [ ] What primary UI form factor should we build first — a local Web UI served by `nano-harness serve`, a terminal TUI, or both?
- [ ] If building a Web UI, should it stay zero-build / lightweight static assets embedded via `embed.FS`, or use a modern frontend toolchain (e.g., Vite + React/TypeScript)?
- [ ] How should CORS and optional Bearer token authentication (`NANO_HARNESS_API_TOKEN`) work ergonomically for a local UI?
- [ ] Should this RFC be split into a backend UI-enabling RFC (CORS / static serving / remote client) and a frontend application RFC?

## 9. Implementation Notes

*(To be filled in during/after implementation.)*
