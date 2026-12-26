# RFC-0007: Session Storage Abstraction & Database Backend

- **Status**: Draft (TODO)
- **Author**: WillYii / Antigravity
- **Created**: 2026-12-25
- **Updated**: 2026-12-25
- **Supersedes / Superseded by**: None

## 1. Summary

**TODO**: Abstract conversation and trajectory persistence behind a storage interface and introduce a structured database backend (e.g., SQLite) instead of storing only raw append-only JSONL files on disk.

> **Note**: This is a larger architectural change. When revisiting this RFC, consider splitting it into smaller, incremental RFCs (e.g., storage interface + migration, SQLite backend, session indexing/querying).

## 2. Problem & Goals

- Today (`RFC-0005` / `RFC-0006`), `nano-harness` persists raw JSONL trace files directly to user-specified file paths.
- Raw JSONL files are great for hackability and inspection, but become harder to query, index, list, migrate, and deduplicate as conversations grow and features like compaction or branching are added.
- **Goal**: Define a clean storage abstraction (`Store` interface) and evaluate/implement a lightweight local database backend while preserving exportability/observability.

## 3. Non-Goals

- *(TODO — define scope boundaries when drafting full design or splitting into sub-RFCs.)*

## 4. Proposed Design

- *(TODO — design storage interface, schema for sessions/runs/messages/events, JSONL import/export compatibility, and CLI UX such as session IDs and listing.)*

## 5. Alternatives & Trade-offs

- *(TODO — compare SQLite, embedded KV stores, and hybrid JSONL + index approaches.)*

## 6. Implementation Plan

- *(TODO — likely to be decomposed into smaller RFCs when revisited.)*

## 7. Acceptance Criteria & Verification

- *(TODO)*

## 8. Open Questions

- [ ] Should this RFC be split into a storage-interface RFC and a concrete database-backend RFC?
- [ ] Should SQLite (e.g., pure-Go `modernc.org/sqlite` vs. CGO) be the default local backend, and how should existing `.jsonl` traces be imported or exported?

## 9. Implementation Notes

*(To be filled in during/after implementation.)*
