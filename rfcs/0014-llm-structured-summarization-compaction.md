# RFC-0014: LLM-Driven Structured Summarization Compaction

- **Status**: Implemented
- **Author**: WillYii / Antigravity
- **Created**: 2026-12-25
- **Updated**: 2026-12-25
- **Depends on**: [RFC-0013](./0013-compaction-storage-and-tool-output-pruning.md)
- **Supersedes / Superseded by**: Split from [RFC-0008](./0008-context-compaction-and-summarization.md) (Part 2 of 3)

## 1. Summary

This RFC adds **Tier 2 LLM-driven structured summarization** on top of the `compactions` table and dual-view storage foundation from [RFC-0013](./0013-compaction-storage-and-tool-output-pruning.md) with **zero database schema changes**. Older conversation turns up to a safe boundary are condensed into a structured handoff summary persisted in `compactions`, supporting O(delta) stacked compactions and full Gemini protocol safety while keeping raw `messages` untouched.

## 2. Problem & Goals

- Deterministic tool-output pruning (`RFC-0013`) removes large tool payloads, but very long multi-turn sessions still accumulate hundreds of conversational turns, reasoning summaries, and small tool exchanges that eventually crowd the context window.
- Re-summarizing from message 1 on every compaction wastes tokens and loses continuity; repeated compactions should fold the previous summary plus only the newly accumulated turns (**O(delta)**).
- **Goals**:
  1. Implement structured LLM summarization in `internal/compact` using `provider.Provider.Generate` with `Tools: nil`.
  2. Support stacked compactions (`parent_compaction_id`) where a new `llm_summary` checkpoint subsumes prior `tool_prune` or `llm_summary` checkpoints cleanly.
  3. Project `llm_summary` checkpoints in `Store.LoadActiveContext` while preserving Gemini `user`/`model` role alternation, atomic tool call/result pairs, and verbatim tail `ThoughtSignature`s.
  4. Extend `nano-harness sessions compact` with `--strategy auto|prune|summarize` and `--model <model>`, keeping CLI tests 100% offline via `providerFactory` injection.

## 3. Non-Goals

- **No SQLite schema changes** — reuses `compactions.summary_text`, `compactions.model`, and `compactions.parent_compaction_id` from `RFC-0013`.
- **No automatic pre-run or mid-loop triggers** — deferred to [RFC-0015](./0015-automatic-and-mid-loop-compaction.md).
- **No changes to `internal/loop` or `provider.Provider` interface**.
- **No custom user-defined prompt templates on disk** — use a single clear, built-in structured handoff prompt (customizable later if needed).

## 4. Proposed Design

### Structured Summarizer (`internal/compact/summarize.go`)

```go
package compact

type SummarizeOptions struct {
    Model          string // optional summarizer model override
    KeepTurns      int    // recent turns kept verbatim (default: 4)
    MaxToolBytes   int    // prune huge tool outputs before sending to summarizer (default: 2048)
    MaxOutputTokens int   // cap summary size (default: 2048)
}

type SummarizeResult struct {
    ThroughMessageID   int64
    ParentCompactionID int64
    SummaryText        string
    Model              string
    TokensBefore       int
    TokensAfter        int
}

// Summarize condenses messages up to a safe cut boundary into a structured handoff summary.
// If prev is non-nil and is an llm_summary, Summarize folds prev.SummaryText + messages after
// prev.ThroughMessageID up to the new cut boundary (O(delta)).
func Summarize(
    ctx context.Context,
    p provider.Provider,
    messages []store.StoredMessage,
    prev *store.Compaction,
    opts SummarizeOptions,
) (SummarizeResult, error)
```

- **Built-in structured handoff prompt**: Instructs the model (with `Tools: nil`) to produce a concise, factual handoff with fixed sections:
  1. **User Goal & Requirements**
  2. **Key Decisions & Findings**
  3. **Files & Artifacts Touched**
  4. **Current State & Open Next Steps**
- **Summarizer input format**: Format the pre-pruned messages (plus `[Previous Summary]` when stacking) into a single structured `RoleUser` transcript message (`[User]`, `[Assistant]`, `[ToolCall]`, `[ToolResult]`) so the summarizer call is immune to role-alternation edge cases and never mistakes history for a turn to answer directly.
- **Pre-pruning summarizer input**: Before sending the prefix to the summarizer model, apply Tier 1 tool-output pruning in-memory so a single 200 KB file read does not blow up the summarization call itself.
- **Stacked compaction (O(delta))**:
  - When `prev != nil && prev.Strategy == store.CompactionStrategyLLMSummary`: feed `[prev.SummaryText, messages(prev.ThroughMessageID < id <= newCutID)]` to the summarizer and set `ParentCompactionID = prev.ID`.
  - When `prev != nil && prev.Strategy == store.CompactionStrategyToolPrune`: feed the pruned prefix up to `newCutID` and set `ParentCompactionID = prev.ID`.

### Active Context Projection & Gemini Role Safety (`internal/store/sqlite/sqlite.go`)

When `LoadActiveContext` encounters a latest applicable `Compaction` with `Strategy == "llm_summary"`:

1. **Prefix projection**: Construct a synthetic `RoleUser` message wrapping `SummaryText` (clearly delimited, e.g., `[Conversation summary through message #<id>]\n\n<summary_text>`).
2. **Role alternation invariant**: Gemini maps `RoleUser` and `RoleTool` → `"user"` and `RoleAssistant` → `"model"`.
   - If the first verbatim tail message is `RoleAssistant`, `[Summary(RoleUser), Tail...]` already alternates cleanly (`user` → `model`).
   - If the first verbatim tail message is `RoleUser`, insert a minimal synthetic `RoleAssistant` acknowledgment (e.g., `"Understood. I have the context from the summary above and am ready to continue."`) between the summary and the tail so `user` → `model` → `user` alternation is preserved without mutating raw tail messages.
3. **Verbatim tail**: All messages after `ThroughMessageID` are appended verbatim with `PartThought` and `ThoughtSignature` intact.
4. **`RunWriter` & `ListEvents`**: `model_request` events store `compaction_id` plus tail `message_ids` in `events.payload_json`; `RunWriter` never writes synthetic summary or acknowledgment messages into `messages`. `ListEvents` / `ExportJSONL` reconstructs the exact request sent to the model.

### CLI Extension (`cmd/nano-harness/sessions.go`)

```text
nano-harness sessions compact [--db <path>] [--strategy auto|prune|summarize] [--keep-turns N] [--max-tool-bytes N] [--model <model>] [--dry-run] [--json] <session-id>
```

- Thread `providerFactory` into `runSessions` (mirroring `runWithFactory` in `main.go`) so `sessions compact --strategy summarize` is 100% testable with mock providers offline.
- Strategy behavior:
  - `prune`: Tier 1 deterministic tool-output pruning only (`RFC-0013`, zero LLM calls).
  - `summarize`: Tier 2 LLM structured summarization.
  - `auto` (new default): Run Tier 1 pruning if eligible and sufficient to reduce context meaningfully; otherwise run Tier 2 summarization (or if `--dry-run`, preview which tier would run).
- `--dry-run` with `summarize`: reports the cut boundary (`through_message_id`), message count to summarize, and estimated input tokens **without** calling the LLM or writing to SQLite.

### Edge Cases & Failure Modes

- **Provider / API error during summarization**: Return error cleanly with exit `1`; never persist a partial or empty `compactions` row.
- **Empty summary response from model**: Reject as an error rather than persisting an empty summary that would erase prior context.
- **Missing `GEMINI_API_KEY` on `--strategy summarize`**: Fail cleanly with the same actionable hint as `main.go` (`set GEMINI_API_KEY in environment or .env`).
- **Shadowing guard**: If an active `llm_summary` checkpoint already exists on the active chain, manual `--strategy prune` returns an actionable error (recommending `--strategy summarize` or `auto`) instead of shadowing the earlier summary; `--strategy auto` escalates directly to `summarize` for O(delta) folding.
- **No new messages since previous `llm_summary`**: Detect no-op (`newCutID <= prev.ThroughMessageID`), skip LLM call, and report `Nothing new to compact.` with exit `0`.

## 5. Alternatives & Trade-offs

| Option | Pros | Cons | Decision |
| :--- | :--- | :--- | :--- |
| **Synthetic `RoleUser` summary (+ `RoleAssistant` ack when tail starts with `RoleUser`)** | Works with every provider including strict Gemini role alternation; keeps `system_prompt` clean and static | Adds one short synthetic ack message when tail starts with `RoleUser` | **Chosen** |
| Inject summary into `Request.SystemPrompt` | No role alternation needed | Mutates `system_prompt` per compaction (breaks prompt caching and diverges from `runs.system_prompt`) | Rejected |
| Re-summarize from message 1 every time | Simple implementation | O(N) cost on every compaction; eventually exceeds summarizer's own context window | Rejected |

## 6. Implementation Plan

1. **Structured Summarizer (`internal/compact/summarize.go`)**: Implement `Summarize`, built-in handoff prompt, pre-pruning of summarizer input, and O(delta) stacked summarization with mock-provider unit tests.
2. **SQLite `LoadActiveContext` & `ListEvents` Projection**: Extend `internal/store/sqlite` to project `llm_summary` checkpoints with Gemini role-alternation safety and `RunWriter` / `ExportJSONL` round-trip tests.
3. **CLI Integration**: Pass `providerFactory` into `runSessions`, add `--strategy auto|prune|summarize` and `--model` to `sessions compact`, and add offline CLI tests in `cmd/nano-harness/sessions_test.go`.
4. **Documentation**: Update `README.md` with `--strategy summarize` and `--strategy auto` examples.

## 7. Acceptance Criteria & Verification

- [x] `gofmt -l .` outputs nothing.
- [x] `go vet ./...` exits `0` with zero warnings.
- [x] `go test -race -count=1 ./...` passes completely offline.
- [x] Stacked summarization test verifies:
  1. First compaction summarizes `m1..mN` into `C1`; second compaction folds `C1.SummaryText` + `m(N+1)..mM` into `C2` (`parent_compaction_id = C1.id`) without re-reading `m1..mN`.
  2. `store.LoadHistory` still returns all raw messages `m1..end` verbatim.
  3. `store.LoadActiveContext` produces valid alternating roles for Gemini whether the tail starts with `RoleUser` or `RoleAssistant`, preserving tail `ThoughtSignature`s.
- [x] CLI tests verify `sessions compact --strategy summarize`, `--strategy auto`, `--dry-run` (zero LLM calls), and error handling on provider failure (zero DB writes).

## 8. Open Questions

- [x] For `sessions compact --strategy auto`, what concrete heuristic should decide when Tier 1 (`prune`) is "enough" vs. escalating to Tier 2 (`summarize`)? *(Resolved: run Tier 1 first if it saves at least 20% of estimated tokens; otherwise escalate to Tier 2. `--strategy auto` is the new default.)*
- [x] What should happen if a user runs `--strategy prune` on a session that already has an active `llm_summary` checkpoint? *(Resolved: return an actionable error recommending `--strategy summarize` or `auto` so an earlier summary is never shadowed; `--strategy auto` goes directly to `summarize` for O(delta) folding.)*
- [x] Should the summarizer receive a single formatted `RoleUser` transcript message or raw multi-turn `[]provider.Message`? *(Resolved: single structured `RoleUser` transcript message after in-memory Tier 1 pre-pruning.)*

## 9. Implementation Notes

- **Added files**:
  - `internal/compact/summarize.go` & `summarize_test.go`: Tier 2 structured LLM summarizer with 4-section built-in handoff prompt, `Tools: nil`, in-memory Tier 1 pre-pruning, single `RoleUser` transcript input, O(delta) stacked compaction (`parent_compaction_id`), `ProjectLLMSummary` / `FormatSummaryMessage` / `SummaryAckMessage` projection helpers, no-op detection, and accurate before/after token estimates.
- **Modified files**:
  - `internal/store/sqlite/sqlite.go` & `compaction_test.go`: zero schema changes; added `llm_summary` projection in `LoadActiveContext` with Gemini role-alternation safety (`RoleAssistant` ack when tail starts with `RoleUser`), synthetic prefix skipping in `BeginRun`/`runWriter.resolveRequestMessageIDsLocked` (zero synthetic rows persisted in `messages`), and `ListEvents`/`ExportJSONL` request reconstruction.
  - `cmd/nano-harness/main.go`, `sessions.go`, & `sessions_compact_test.go`: threaded `providerFactory` into `runSessions`, added `--strategy auto|prune|summarize` (default `auto` with 20% Tier 1 threshold), `--model`, `--env-file`, `--dry-run` (zero LLM calls/DB writes), shadowing guard on `--strategy prune` after `llm_summary`, and actionable `ErrMissingAPIKey`/provider failure handling.
  - `README.md`: documented `--strategy auto|prune|summarize` and `--model` examples.
- **Verification**: `gofmt -l .` (clean), `go vet ./...` (exit 0), `go test -race -count=1 ./...` (all 10 packages passed offline).
- **Next**: Proceed to [RFC-0015](./0015-automatic-and-mid-loop-compaction.md) for automatic pre-run and mid-loop context compaction.
