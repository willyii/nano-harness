# RFC-0010: Agent Service & Conversation Management API

- **Status**: Draft (TODO)
- **Author**: WillYii / Antigravity
- **Created**: 2026-12-25
- **Updated**: 2026-12-25
- **Depends on**: [RFC-0011](./0011-session-store-and-sqlite-backend.md) (Session Store Interface & SQLite Backend, split from [RFC-0007](./0007-session-storage-and-database.md))
- **Supersedes / Superseded by**: None

## 1. Summary

**TODO**: Wrap the core agent loop (`internal/loop`) and database-backed session store (`RFC-0007`) inside a long-running **Agent Service** layer that manages conversations end-to-end—allowing clients to create, resume, drive new turns, stream events, and read/manage persisted conversation data through a clean service API.

> **Note**: This is a large architectural change with a hard prerequisite on `RFC-0007`. When revisiting this RFC, consider splitting it into smaller, incremental RFCs (e.g., in-process `Service` / conversation manager abstraction, network/IPC API transport + event streaming, concurrency/cancellation, and CLI/client integration).

## 2. Problem & Goals

- Today, `nano-harness` is a single-shot CLI process: each invocation starts a process, loads state, runs `Runner.Run`, and exits.
- Once conversation state and trajectories are backed by a database (`RFC-0007`), the agent loop can be hosted as a persistent service rather than coupled directly to a one-off CLI process.
- **Goal**: Expose a clean service boundary around the agent loop and storage layer to:
  - Create, list, inspect, update, and delete conversations.
  - Dispatch new user turns / resume existing conversations continuously through the service.
  - Read and manage stored conversation history, runs, and trajectory data without touching storage internals directly.
  - Enable multiple frontends (CLI, TUI, Web UI, or external automations) to share the same agent runtime.

## 3. Non-Goals

- *(TODO — define scope boundaries when drafting full design or splitting into sub-RFCs.)*

## 4. Proposed Design

- *(TODO — design core `Service` / `ConversationManager` Go interfaces, transport protocol such as HTTP+SSE / Unix socket / gRPC, per-conversation locking & concurrency control, event streaming, and lifecycle/shutdown semantics.)*

## 5. Alternatives & Trade-offs

- *(TODO — compare in-process library service vs. local daemon over Unix socket / localhost HTTP vs. full client-server architecture.)*

## 6. Implementation Plan

- *(TODO — blocked on `RFC-0007`; likely to be decomposed into smaller RFCs when revisited.)*

## 7. Acceptance Criteria & Verification

- *(TODO)*

## 8. Open Questions

- [ ] Should this RFC be split into an in-process `Service` layer RFC and a separate daemon / HTTP+SSE API server RFC?
- [ ] What transport and streaming mechanism should the service expose first (e.g., localhost HTTP + SSE, Unix domain socket, or gRPC)?
- [ ] How should concurrent requests to the same conversation (e.g., overlapping turns, cancellation, graceful shutdown) be coordinated?

## 9. Implementation Notes

*(To be filled in during/after implementation.)*
