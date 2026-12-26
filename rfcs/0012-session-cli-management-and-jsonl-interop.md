# RFC-0012: Session CLI Management & JSONL Interop

- **Status**: Implemented
- **Author**: WillYii / Antigravity
- **Created**: 2026-12-25
- **Updated**: 2026-12-25
- **Depends on**: [RFC-0011](./0011-session-store-and-sqlite-backend.md)
- **Supersedes / Superseded by**: Split from [RFC-0007](./0007-session-storage-and-database.md) (Part 2 of 2; depends on [RFC-0011](./0011-session-store-and-sqlite-backend.md))

## 1. Summary

This RFC layers user-facing session management subcommands (`nano-harness sessions list|show|delete`) and lossless `RFC-0005` JSONL interoperability (`nano-harness sessions export|import`) on top of the `internal/store` and SQLite backend introduced in [RFC-0011](./0011-session-store-and-sqlite-backend.md). It uses Go stdlib `flag.FlagSet` dispatch (zero CLI framework dependencies) so developers can inspect, clean up, share, and `jq`-analyze SQLite-backed sessions or migrate existing `.jsonl` traces into the database.

## 2. Problem & Goals

- **Discoverability & lifecycle management**: Once sessions live in `~/.nano-harness/sessions.db` (`RFC-0011`), users need a quick way to list recent sessions, inspect run/token summaries, and delete old sessions without writing manual SQL.
- **Preserve `RFC-0005` hackability**: Exporting any SQLite session back to a valid `SchemaVersion = 1` `.jsonl` file keeps `jq`, `grep`, and future eval/replay scripts working identically.
- **Smooth migration path**: Importing existing `RFC-0005` / `RFC-0006` `.jsonl` files into SQLite lets users bring historical conversations into the database without losing prompts, thoughts, `ThoughtSignature` bytes, or tool trajectories.
- **Zero extra dependencies**: Implement subcommand routing with Go stdlib `flag.FlagSet` and `text/tabwriter`.

## 3. Non-Goals

- **No interactive TUI / fuzzy picker** (e.g., Bubble Tea, fzf integration) — plain tabular stdout (`--json` optional) keeps CLI output composable in shell pipes.
- **No full-text search across message contents** — can be added later with SQLite FTS5 if needed.
- **No branching / checkpoint commands** — deferred to `RFC-0008` and `RFC-0009`.
- **No external CLI libraries** (`cobra`, `urfave/cli`) — keep `go.mod` minimal.

## 4. Proposed Design

### CLI Subcommand Surface (`cmd/nano-harness/sessions.go`)

Dispatch when `len(args) > 0 && args[0] == "sessions"` before parsing top-level run flags (so existing `nano-harness --prompt ...` behavior is 100% unchanged):

```text
nano-harness sessions list   [--db <path>] [--limit N] [--workdir <dir>] [--json]
nano-harness sessions show   [--db <path>] [--json] <session-id>
nano-harness sessions delete [--db <path>] <session-id>
nano-harness sessions export [--db <path>] [--out <path>] <session-id>
nano-harness sessions import [--db <path>] [--id <session-id>] <path.jsonl>
```

| Command | Behavior |
| :--- | :--- |
| `sessions list` | Lists sessions ordered by `updated_at DESC` (default `--limit 20`) with columns `ID`, `UPDATED`, `RUNS`, `MODEL`, `WORKDIR`, `TITLE` via `text/tabwriter`. Prints a clean message when empty. |
| `sessions show <id>` | Prints session metadata, message count, and a table of runs (`RUN_ID`, `STEPS`, `STOP_REASON`, `TOKENS`, `STARTED_AT`, `ERROR`). Exits non-zero if session does not exist. |
| `sessions delete <id>` | Deletes the session (cascading `runs`, `messages`, `events`) and prints confirmation. Exits non-zero if session does not exist. |
| `sessions export <id>` | Reads `store.ListEvents(ctx, id, "")` and writes valid `RFC-0005` `trace.Record` (`SchemaVersion = 1`) JSONL lines to `--out <path>` (or `stdout` if `--out` is omitted). |
| `sessions import <path.jsonl>` | Parses an `RFC-0005` JSONL file via `internal/store/interop`, creates a new session (`--id` or derived from filename without `.jsonl`), deduplicates canonical `messages`, and populates `runs` + `events` atomically inside a single transaction. |

### Interop Package (`internal/store/interop.go`)

Add a small, driver-agnostic helper file in `internal/store`:

```go
package store

// ExportJSONL writes all events for sessionID as RFC-0005 SchemaVersion=1 JSONL lines.
func ExportJSONL(ctx context.Context, s Store, sessionID string, w io.Writer) error

// ImportJSONL reads an RFC-0005 JSONL stream and persists it as a new session in s.
// Returns ErrSessionExists if sessionID already exists, or trace.ErrUnsupportedSchema
// on unknown schema_version.
func ImportJSONL(ctx context.Context, s Store, sessionID string, r io.Reader) (Session, error)
```

- **Export fidelity**: Because `RFC-0011`'s `ListEvents` reconstructs full `provider.Request` and `provider.Response` objects, `ExportJSONL` emits standard `trace.Record` lines that pass `trace.LoadHistoryFromReader` identically to a natively recorded JSONL trace.
- **Import deduplication**: Streams JSONL with `bufio.Reader` (no 64 KiB line limit), groups records by `run_id`, deduplicates repeated `model_request` message prefixes into canonical `messages` rows with linear `parent_id`, and stores `events` with `message_ids` references.

### Edge Cases & Failure Modes

- **Unknown subcommand or missing required argument**: Print concise subcommand usage to `stderr` and exit `2`.
- **`sessions export` to stdout**: Emit strictly JSONL lines to `stdout` (no extra banners) so `nano-harness sessions export demo | jq ...` works cleanly.
- **`sessions import` on malformed JSON or unsupported `schema_version`**: Fail fast before committing any rows (transactional rollback); report line number and error to `stderr` with exit `1`.
- **`sessions import` with existing `--id`**: Return `store.ErrSessionExists` (do not silently overwrite or merge into an existing session).
- **`sessions list` when DB file does not exist yet**: Do not fail with a raw SQL error; either report `no sessions found` cleanly (without creating an empty DB on read-only `list`) or handle gracefully.

## 5. Alternatives & Trade-offs

| Option | Pros | Cons | Decision |
| :--- | :--- | :--- | :--- |
| **Stdlib `flag.FlagSet` subcommands (`sessions ...`)** | Zero new dependencies; clean Unix-pipeable stdout; matches `nano-harness` minimalism | Slightly more boilerplate than `cobra` | **Chosen** |
| Add `cobra` / `urfave/cli` | Auto-generated help/completions | Unnecessary dependency weight for 5 subcommands | Rejected |
| Flat top-level flags (`--list-sessions`, `--export-session`) | No subcommand router | Clutters top-level `--help` and awkward flag combinations | Rejected |

## 6. Implementation Plan

1. **Add `ExportJSONL` and `ImportJSONL` in `internal/store/interop.go`** (plus any small `ImportSession` batch method on `Store` if needed for transactional import) with round-trip unit tests (`JSONL -> SQLite -> JSONL -> trace.LoadHistory`).
2. **Implement `cmd/nano-harness/sessions.go`** for `list`, `show`, `delete`, `export`, and `import` subcommands using `flag.FlagSet` and `text/tabwriter`.
3. **Add CLI integration tests** in `cmd/nano-harness/sessions_test.go` covering all 5 subcommands, `--json` output, missing-session errors, and lossless JSONL round-trip.
4. **Update `README.md`** with `sessions` subcommand examples and `jq` export pipe usage.

## 7. Acceptance Criteria & Verification

- [x] `gofmt -l .` outputs nothing.
- [x] `go vet ./...` exits `0` with zero warnings.
- [x] `go test -race -count=1 ./...` passes completely offline.
- [x] Round-trip JSONL interoperability test verifies:
  1. `sessions import` loads an existing multi-run `RFC-0005` `.jsonl` trace (including `PartThought`, `ThoughtSignature`, and tool calls) into SQLite.
  2. `sessions export <id>` produces valid `SchemaVersion = 1` JSONL whose `trace.LoadHistoryFromReader` output equals `store.LoadHistory(ctx, id)` verbatim.
- [x] CLI smoke checks pass for `sessions list`, `sessions show <id>`, `sessions export <id> | jq`, `sessions import`, and `sessions delete <id>`.

## 8. Open Questions

- [x] Should `sessions list` avoid creating the SQLite DB file if it does not exist yet (printing `No sessions found.` cleanly)? *(Resolved: yes — read-only inspection does not create empty DB files.)*

## 9. Implementation Notes

- **Key files added/modified**:
  - `internal/store/interop.go` & `internal/store/interop_test.go`: Added `ExportJSONL`, `ImportJSONL`, `ImportedSession`, and optional `SessionImporter` interface for driver-agnostic JSONL interoperability using `bufio.Reader` (no 64 KiB line limit), line-numbered parse/schema validation, and RFC-0005 `SchemaVersion = 1` export.
  - `internal/store/sqlite/sqlite.go` & `internal/store/sqlite/sqlite_test.go`: Implemented `(*Store).ImportSession` inside a single atomic SQLite transaction with `ErrSessionExists` guard, prefix-based canonical message deduplication with linear `parent_id` chains, and collision-safe `run_id` remapping.
  - `cmd/nano-harness/main.go`, `cmd/nano-harness/sessions.go`, & `cmd/nano-harness/sessions_test.go`: Added stdlib `flag.FlagSet` + `text/tabwriter` dispatch for `sessions list|show|delete|export|import` with `--json` support, clean non-existent DB handling (no empty DB creation on read-only/delete/export commands), exit code `2` on usage errors, and end-to-end CLI integration tests.
  - `README.md`: Documented `sessions` subcommands and `jq` export pipe usage.
- **Verification**: Independently verified via `gofmt -l .`, `go vet ./...`, `go test -race -count=1 ./...` (all 9 packages passing offline), lossless multi-run JSONL round-trip tests (preserving `PartThought`, `ThoughtSignature`, and tool calls/results), and CLI binary smoke checks including `sessions export <id> | jq`.
- **Minor follow-up notes**:
  - `validateSessionID` currently permits IDs containing `/` or ending in `.jsonl`, which `nano-harness --session` routes to legacy JSONL mode; consider tightening session ID validation if stricter SQLite ID rules are desired.
