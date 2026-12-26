package sqlite

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/WillYii/nano-harness/internal/compact"
	"github.com/WillYii/nano-harness/internal/loop"
	"github.com/WillYii/nano-harness/internal/provider"
	"github.com/WillYii/nano-harness/internal/store"
)

func TestOpenCloseAndUniqueErrorHelpers(t *testing.T) {
	// Nil store Close is a safe no-op.
	var nilStore *Store
	if err := nilStore.Close(); err != nil {
		t.Fatalf("(*Store)(nil).Close() = %v, want nil", err)
	}

	// Open fails when parent directory is an existing regular file.
	blocker := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatalf("write blocker: %v", err)
	}
	if _, err := Open(filepath.Join(blocker, "sessions.db")); err == nil {
		t.Fatal("Open under file parent: expected error")
	}

	if isUniqueConstraintError(nil) {
		t.Error("isUniqueConstraintError(nil) = true, want false")
	}
	if !isUniqueConstraintError(errors.New("UNIQUE constraint failed: sessions.id")) {
		t.Error("isUniqueConstraintError(UNIQUE text) = false, want true")
	}
	if isUniqueConstraintError(errors.New("some other error")) {
		t.Error("isUniqueConstraintError(other) = true, want false")
	}
}

func TestCreateSessionAutoIDAndListSessionsOffsetOnly(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)

	loc := time.FixedZone("UTC+8", 8*3600)
	base := time.Date(2026, 5, 1, 10, 0, 0, 0, loc)

	// Empty ID generates a random ID and normalizes timestamps to UTC.
	autoSess, err := s.CreateSession(ctx, store.Session{
		Title:     "auto",
		CreatedAt: base,
		UpdatedAt: base.Add(time.Minute),
	})
	if err != nil {
		t.Fatalf("CreateSession(auto): %v", err)
	}
	if strings.TrimSpace(autoSess.ID) == "" {
		t.Fatal("expected generated session ID")
	}
	if autoSess.CreatedAt.Location() != time.UTC || autoSess.UpdatedAt.Location() != time.UTC {
		t.Errorf("expected UTC timestamps, got %v / %v", autoSess.CreatedAt.Location(), autoSess.UpdatedAt.Location())
	}

	for i, id := range []string{"s-1", "s-2", "s-3"} {
		ts := base.Add(time.Duration(i+2) * time.Minute)
		if _, err := s.CreateSession(ctx, store.Session{ID: id, CreatedAt: ts, UpdatedAt: ts}); err != nil {
			t.Fatalf("CreateSession(%s): %v", id, err)
		}
	}

	// Offset without Limit exercises LIMIT -1 OFFSET ?.
	got, err := s.ListSessions(ctx, store.ListOptions{Offset: 2})
	if err != nil {
		t.Fatalf("ListSessions(Offset:2): %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("ListSessions(Offset:2) len = %d, want 2", len(got))
	}
}

func TestSaveCompactionAndLoadActiveContextErrors(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)

	if _, err := s.CreateSession(ctx, store.Session{ID: "sess-a"}); err != nil {
		t.Fatalf("CreateSession(sess-a): %v", err)
	}
	if _, err := s.CreateSession(ctx, store.Session{ID: "sess-b"}); err != nil {
		t.Fatalf("CreateSession(sess-b): %v", err)
	}

	// Seed one message in sess-a and one in sess-b.
	for _, sid := range []string{"sess-a", "sess-b"} {
		rw, err := s.BeginRun(ctx, sid, store.Run{Model: "m"}, []provider.Message{
			provider.NewTextMessage(provider.RoleUser, "hello "+sid),
		})
		if err != nil {
			t.Fatalf("BeginRun(%s): %v", sid, err)
		}
		if err := rw.Finish(ctx, loop.Result{StopReason: loop.StopReasonCompleted}, nil); err != nil {
			t.Fatalf("Finish(%s): %v", sid, err)
		}
	}

	msgsA, err := s.ListMessages(ctx, "sess-a")
	if err != nil || len(msgsA) != 1 {
		t.Fatalf("ListMessages(sess-a) = (%d, %v)", len(msgsA), err)
	}
	msgsB, err := s.ListMessages(ctx, "sess-b")
	if err != nil || len(msgsB) != 1 {
		t.Fatalf("ListMessages(sess-b) = (%d, %v)", len(msgsB), err)
	}

	// Validation errors.
	if _, err := s.SaveCompaction(ctx, store.Compaction{
		SessionID:        "sess-a",
		ThroughMessageID: 0,
		Strategy:         store.CompactionStrategyToolPrune,
	}); err == nil {
		t.Fatal("SaveCompaction(ThroughMessageID=0): expected error")
	}
	if _, err := s.SaveCompaction(ctx, store.Compaction{
		SessionID:        "sess-a",
		ThroughMessageID: msgsA[0].ID,
		Strategy:         "   ",
	}); err == nil {
		t.Fatal("SaveCompaction(empty strategy): expected error")
	}

	// Save a valid compaction in sess-b, then try to use it as ParentCompactionID in sess-a.
	compB, err := s.SaveCompaction(ctx, store.Compaction{
		SessionID:        "sess-b",
		ThroughMessageID: msgsB[0].ID,
		Strategy:         store.CompactionStrategyToolPrune,
		MetadataJSON:     `{"max_tool_bytes":256}`,
		CreatedAt:        time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatalf("SaveCompaction(sess-b): %v", err)
	}
	if _, err := s.SaveCompaction(ctx, store.Compaction{
		SessionID:          "sess-a",
		ParentCompactionID: compB.ID,
		ThroughMessageID:   msgsA[0].ID,
		Strategy:           store.CompactionStrategyToolPrune,
	}); err == nil {
		t.Fatal("SaveCompaction(cross-session parent): expected error")
	}

	// Valid parent chaining within sess-a.
	compA1, err := s.SaveCompaction(ctx, store.Compaction{
		SessionID:        "sess-a",
		ThroughMessageID: msgsA[0].ID,
		Strategy:         store.CompactionStrategyToolPrune,
		MetadataJSON:     `{"max_tool_bytes":256}`,
	})
	if err != nil {
		t.Fatalf("SaveCompaction(compA1): %v", err)
	}
	compA2, err := s.SaveCompaction(ctx, store.Compaction{
		SessionID:          "sess-a",
		ParentCompactionID: compA1.ID,
		ThroughMessageID:   msgsA[0].ID,
		Strategy:           store.CompactionStrategyLLMSummary,
		SummaryText:        "summary",
	})
	if err != nil {
		t.Fatalf("SaveCompaction(compA2): %v", err)
	}
	if compA2.ParentCompactionID != compA1.ID {
		t.Errorf("ParentCompactionID = %d, want %d", compA2.ParentCompactionID, compA1.ID)
	}

	// Corrupt tool_prune metadata_json triggers LoadActiveContext error.
	if _, err := s.SaveCompaction(ctx, store.Compaction{
		SessionID:        "sess-a",
		ThroughMessageID: msgsA[0].ID,
		Strategy:         store.CompactionStrategyToolPrune,
		MetadataJSON:     `{not-json`,
	}); err != nil {
		t.Fatalf("SaveCompaction(corrupt metadata): %v", err)
	}
	if _, err := s.LoadActiveContext(ctx, "sess-a"); err == nil {
		t.Fatal("LoadActiveContext with corrupt tool_prune metadata: expected error")
	}

	// Unsupported strategy triggers LoadActiveContext error.
	if _, err := s.SaveCompaction(ctx, store.Compaction{
		SessionID:        "sess-a",
		ThroughMessageID: msgsA[0].ID,
		Strategy:         "unknown_strategy",
	}); err != nil {
		t.Fatalf("SaveCompaction(unknown_strategy): %v", err)
	}
	if _, err := s.LoadActiveContext(ctx, "sess-a"); err == nil {
		t.Fatal("LoadActiveContext with unsupported strategy: expected error")
	}

	// Direct projectCompactedMessages check when through_message_id is absent.
	if _, err := projectCompactedMessages(msgsA, store.Compaction{
		ID:               99,
		ThroughMessageID: 999999,
		Strategy:         store.CompactionStrategyLLMSummary,
	}); err == nil {
		t.Fatal("projectCompactedMessages(missing through_message_id): expected error")
	}
}

func TestSetActiveCompactionToolPruneErrorsAndAutoSwitch(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)

	if _, err := s.CreateSession(ctx, store.Session{ID: "sess-live"}); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	userMsg := provider.NewTextMessage(provider.RoleUser, "run tool")
	rwIface, err := s.BeginRun(ctx, "sess-live", store.Run{}, []provider.Message{userMsg})
	if err != nil {
		t.Fatalf("BeginRun: %v", err)
	}
	rw := rwIface.(*runWriter)

	// Record assistant tool call + large tool result.
	asstCall := provider.Message{
		Role: provider.RoleAssistant,
		Parts: []provider.Part{
			{Kind: provider.PartToolCall, ToolCall: &provider.ToolCall{ID: "tc1", Name: "read_file"}},
		},
	}
	rw.Record(loop.Event{
		Type:     loop.EventModelResponse,
		Step:     1,
		Response: &provider.Response{Message: asstCall, StopReason: provider.StopReasonToolCalls, Model: "inferred-model"},
	})
	big := strings.Repeat("Z", 4000)
	tr := provider.ToolResult{CallID: "tc1", Name: "read_file", Content: map[string]any{"content": big}}
	rw.Record(loop.Event{Type: loop.EventToolCallResult, Step: 1, ToolResult: &tr})

	// Verify run.Model was populated from EventModelResponse when run.Model was empty.
	if rw.run.Model != "inferred-model" {
		t.Errorf("rw.run.Model = %q, want inferred-model", rw.run.Model)
	}

	msgs, err := s.ListMessages(ctx, "sess-live")
	if err != nil || len(msgs) != 3 {
		t.Fatalf("ListMessages = (%d, %v), want 3", len(msgs), err)
	}

	// Error cases on SetActiveCompaction.
	if err := rw.SetActiveCompaction(ctx, 0); err == nil {
		t.Fatal("SetActiveCompaction(0): expected error")
	}
	if err := rw.SetActiveCompaction(ctx, 99999); err == nil {
		t.Fatal("SetActiveCompaction(not found): expected error")
	}

	// Save an unsupported-strategy compaction and verify SetActiveCompaction rejects it.
	badStratComp, err := s.SaveCompaction(ctx, store.Compaction{
		SessionID:        "sess-live",
		ThroughMessageID: msgs[2].ID,
		Strategy:         "bogus_strategy",
	})
	if err != nil {
		t.Fatalf("SaveCompaction(bogus): %v", err)
	}
	if err := rw.SetActiveCompaction(ctx, badStratComp.ID); err == nil {
		t.Fatal("SetActiveCompaction(bogus strategy): expected error")
	}

	// Save a valid tool_prune compaction and switch mid-run.
	metaJSON, err := compact.EncodeToolPruneMetadata(128)
	if err != nil {
		t.Fatalf("EncodeToolPruneMetadata: %v", err)
	}
	pruneComp, err := s.SaveCompaction(ctx, store.Compaction{
		SessionID:        "sess-live",
		ThroughMessageID: msgs[2].ID,
		Strategy:         store.CompactionStrategyToolPrune,
		MetadataJSON:     metaJSON,
	})
	if err != nil {
		t.Fatalf("SaveCompaction(tool_prune): %v", err)
	}
	if err := rw.SetActiveCompaction(ctx, pruneComp.ID); err != nil {
		t.Fatalf("SetActiveCompaction(tool_prune): %v", err)
	}
	// Idempotent repeat call with same compactionID.
	if err := rw.SetActiveCompaction(ctx, pruneComp.ID); err != nil {
		t.Fatalf("SetActiveCompaction(repeat): %v", err)
	}

	// Record a request containing the pruned view + an untracked message to exercise fallback append.
	activeCtx, err := s.LoadActiveContext(ctx, "sess-live")
	if err != nil {
		t.Fatalf("LoadActiveContext: %v", err)
	}
	// Note: activeCtx picks bogus_strategy because it has higher ID? No, pruneComp has higher ID!
	if activeCtx.Compaction == nil || activeCtx.Compaction.ID != pruneComp.ID {
		t.Fatalf("expected activeCtx compaction %d, got %+v", pruneComp.ID, activeCtx.Compaction)
	}
	extraUser := provider.NewTextMessage(provider.RoleUser, "follow up untracked")
	rw.Record(loop.Event{
		Type: loop.EventModelRequest,
		Step: 2,
		Request: &provider.Request{
			Model:    "inferred-model",
			Messages: append(activeCtx.Messages, extraUser),
		},
	})
	if err := rw.Err(); err != nil {
		t.Fatalf("rw.Err() after pruned request: %v", err)
	}

	// Save an llm_summary compaction and let EventContextCompacted auto-switch without explicit SetActiveCompaction.
	msgsNow, err := s.ListMessages(ctx, "sess-live")
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	// Cut through tool result (msgsNow[2]), leaving tail [extraUser] which starts with RoleUser (2-msg synthetic prefix!).
	sumComp, err := s.SaveCompaction(ctx, store.Compaction{
		SessionID:        "sess-live",
		ThroughMessageID: msgsNow[2].ID,
		Strategy:         store.CompactionStrategyLLMSummary,
		SummaryText:      "pruned summary",
	})
	if err != nil {
		t.Fatalf("SaveCompaction(llm_summary): %v", err)
	}
	rw.Record(loop.Event{
		Type: loop.EventContextCompacted,
		Step: 2,
		Compaction: &loop.CompactionInfo{
			Strategy:     store.CompactionStrategyLLMSummary,
			CompactionID: sumComp.ID,
		},
	})
	if err := rw.Err(); err != nil {
		t.Fatalf("rw.Err() after EventContextCompacted auto-switch: %v", err)
	}

	// Step 3 request has 2-message synthetic prefix [Summary, Ack] + [extraUser].
	sumCtx, err := s.LoadActiveContext(ctx, "sess-live")
	if err != nil {
		t.Fatalf("LoadActiveContext(llm_summary): %v", err)
	}
	if len(sumCtx.Messages) != 3 {
		t.Fatalf("sumCtx.Messages len = %d, want 3 ([Summary, Ack, extraUser])", len(sumCtx.Messages))
	}
	rw.Record(loop.Event{
		Type:    loop.EventModelRequest,
		Step:    3,
		Request: &provider.Request{Model: "inferred-model", Messages: sumCtx.Messages},
	})
	rw.Record(loop.Event{
		Type:       loop.EventRunCompleted,
		Step:       3,
		StopReason: loop.StopReasonError,
		Err:        errors.New("simulated run failure"),
	})

	runErr := errors.New("simulated run failure")
	if err := rw.Finish(ctx, loop.Result{Steps: 3, StopReason: loop.StopReasonError}, runErr); err != nil {
		t.Fatalf("Finish: %v", err)
	}
	// Second Finish is idempotent.
	if err := rw.Finish(ctx, loop.Result{Steps: 3, StopReason: loop.StopReasonError}, runErr); err != nil {
		t.Fatalf("Finish(second): %v", err)
	}

	// SetActiveCompaction and Record after Finish report already-finished error.
	if err := rw.SetActiveCompaction(ctx, sumComp.ID); err == nil {
		t.Fatal("SetActiveCompaction after Finish: expected error")
	}
	rw.Record(loop.Event{Type: loop.EventRunCompleted, Step: 4})
	if rw.Err() == nil {
		t.Fatal("Record after Finish: expected rw.Err() != nil")
	}
	// Calling SetActiveCompaction when rw.err != nil returns rw.err.
	if err := rw.SetActiveCompaction(ctx, sumComp.ID); !errors.Is(err, rw.Err()) {
		t.Fatalf("SetActiveCompaction with rw.err: got %v, want %v", err, rw.Err())
	}

	// Verify run.Error was persisted.
	runs, err := s.ListRuns(ctx, "sess-live")
	if err != nil || len(runs) != 1 {
		t.Fatalf("ListRuns = (%d, %v)", len(runs), err)
	}
	if runs[0].Error != "simulated run failure" {
		t.Errorf("runs[0].Error = %q, want simulated run failure", runs[0].Error)
	}
}

func TestSetActiveCompactionThroughMessageNotOnActiveChain(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)

	if _, err := s.CreateSession(ctx, store.Session{ID: "sess-orphan"}); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	rwIface, err := s.BeginRun(ctx, "sess-orphan", store.Run{Model: "m"}, []provider.Message{
		provider.NewTextMessage(provider.RoleUser, "u1"),
	})
	if err != nil {
		t.Fatalf("BeginRun: %v", err)
	}
	rw := rwIface.(*runWriter)

	// Insert an orphaned assistant tool-call tail that loadActiveMessages rolls back.
	asstCall := provider.Message{
		Role: provider.RoleAssistant,
		Parts: []provider.Part{
			{Kind: provider.PartToolCall, ToolCall: &provider.ToolCall{ID: "c1", Name: "bash"}},
		},
	}
	rw.Record(loop.Event{
		Type:     loop.EventModelResponse,
		Step:     1,
		Response: &provider.Response{Message: asstCall, StopReason: provider.StopReasonToolCalls, Model: "m"},
	})

	// Find the assistant message ID directly from SQLite (it's rolled back by loadActiveMessages).
	var rolledBackID int64
	if err := s.db.QueryRowContext(ctx,
		`SELECT id FROM messages WHERE session_id = ? AND role = 'assistant'`, "sess-orphan",
	).Scan(&rolledBackID); err != nil {
		t.Fatalf("select rolled back message: %v", err)
	}

	comp, err := s.SaveCompaction(ctx, store.Compaction{
		SessionID:        "sess-orphan",
		ThroughMessageID: rolledBackID,
		Strategy:         store.CompactionStrategyLLMSummary,
		SummaryText:      "orphan summary",
	})
	if err != nil {
		t.Fatalf("SaveCompaction: %v", err)
	}

	if err := rw.SetActiveCompaction(ctx, comp.ID); err == nil || !strings.Contains(err.Error(), "not on active chain") {
		t.Fatalf("SetActiveCompaction(off-chain) err = %v, want 'not on active chain'", err)
	}
}

func TestMatchPendingToolSlotFallbacks(t *testing.T) {
	batch := &pendingToolBatch{
		expected: []provider.ToolCall{
			{ID: "id-1", Name: "read_file"},
			{ID: "id-2", Name: "list_dir"},
			{ID: "id-3", Name: "bash"},
		},
		results: make([]*provider.ToolResult, 3),
	}

	// 1. Exact CallID match.
	if slot := matchPendingToolSlot(batch, provider.ToolResult{CallID: "id-2", Name: "list_dir"}); slot != 1 {
		t.Fatalf("match by CallID = %d, want 1", slot)
	}
	batch.results[1] = &provider.ToolResult{CallID: "id-2", Name: "list_dir"}

	// 2. Fallback match by Name when CallID is empty.
	if slot := matchPendingToolSlot(batch, provider.ToolResult{Name: "bash"}); slot != 2 {
		t.Fatalf("match by Name = %d, want 2", slot)
	}
	batch.results[2] = &provider.ToolResult{Name: "bash"}

	// 3. Fallback match to first unfilled slot when neither CallID nor Name matches.
	if slot := matchPendingToolSlot(batch, provider.ToolResult{CallID: "unknown", Name: "unknown"}); slot != 0 {
		t.Fatalf("match first unfilled = %d, want 0", slot)
	}
	batch.results[0] = &provider.ToolResult{CallID: "unknown", Name: "unknown"}

	// 4. All slots filled -> -1.
	if slot := matchPendingToolSlot(batch, provider.ToolResult{CallID: "id-1", Name: "read_file"}); slot != -1 {
		t.Fatalf("match when full = %d, want -1", slot)
	}
}

func TestListEventsErrorsAndMetadataReconstruction(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)

	if _, err := s.CreateSession(ctx, store.Session{ID: "sess-ev"}); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	// Nonexistent runID returns ErrRunNotFound.
	if _, err := s.ListEvents(ctx, "sess-ev", "missing-run"); !errors.Is(err, store.ErrRunNotFound) {
		t.Fatalf("ListEvents(missing run) err = %v, want %v", err, store.ErrRunNotFound)
	}

	// BeginRun with nonexistent session returns ErrSessionNotFound.
	if _, err := s.BeginRun(ctx, "missing-sess", store.Run{}, nil); !errors.Is(err, store.ErrSessionNotFound) {
		t.Fatalf("BeginRun(missing sess) err = %v, want %v", err, store.ErrSessionNotFound)
	}

	temp := 0.25
	fin := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	rw, err := s.BeginRun(ctx, "sess-ev", store.Run{
		Model:       "m",
		Temperature: &temp,
		FinishedAt:  &fin,
		Tools: []provider.ToolDefinition{
			{Name: "read_file", Description: "read"},
		},
	}, []provider.Message{provider.NewTextMessage(provider.RoleUser, "hi")})
	if err != nil {
		t.Fatalf("BeginRun: %v", err)
	}
	rw.Record(loop.Event{
		Type:    loop.EventModelRequest,
		Step:    1,
		Request: &provider.Request{Model: "m", Messages: []provider.Message{provider.NewTextMessage(provider.RoleUser, "hi")}},
	})
	rw.Record(loop.Event{
		Type:     loop.EventModelResponse,
		Step:     1,
		Response: &provider.Response{Message: provider.NewTextMessage(provider.RoleAssistant, "hello"), StopReason: provider.StopReasonEndTurn, Model: "m"},
	})
	if err := rw.Finish(ctx, loop.Result{Steps: 1, StopReason: loop.StopReasonCompleted}, nil); err != nil {
		t.Fatalf("Finish: %v", err)
	}

	events, err := s.ListEvents(ctx, "sess-ev", rw.RunID())
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	if len(events) != 2 || events[0].Request == nil || events[0].Request.Temperature == nil || len(events[0].Request.Tools) != 1 {
		t.Fatalf("unexpected reconstructed events: %+v", events)
	}

	// Corrupt payload_json on a context_compacted event -> ListEvents returns error.
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO events (session_id, run_id, seq, step, type, timestamp, payload_json)
		 VALUES (?, ?, 99, 1, ?, ?, '{bad-json')`,
		"sess-ev", rw.RunID(), string(loop.EventContextCompacted), formatTime(time.Now().UTC()),
	); err != nil {
		t.Fatalf("insert corrupt event: %v", err)
	}
	if _, err := s.ListEvents(ctx, "sess-ev", rw.RunID()); err == nil {
		t.Fatal("ListEvents with corrupt context_compacted payload: expected error")
	}
}

func TestImportSessionEdgeCases(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)

	// Empty session ID rejected.
	if _, err := s.ImportSession(ctx, store.ImportedSession{Session: store.Session{ID: "  "}}); err == nil {
		t.Fatal("ImportSession(empty ID): expected error")
	}

	// Pre-create a session with a run ID "collide-run" so ImportSession must remap it.
	if _, err := s.CreateSession(ctx, store.Session{ID: "existing"}); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	rw, err := s.BeginRun(ctx, "existing", store.Run{ID: "collide-run", Model: "m"}, nil)
	if err != nil {
		t.Fatalf("BeginRun: %v", err)
	}
	if err := rw.Finish(ctx, loop.Result{StopReason: loop.StopReasonCompleted}, nil); err != nil {
		t.Fatalf("Finish: %v", err)
	}

	// Duplicate session ID returns ErrSessionExists.
	if _, err := s.ImportSession(ctx, store.ImportedSession{Session: store.Session{ID: "existing"}}); !errors.Is(err, store.ErrSessionExists) {
		t.Fatalf("ImportSession(duplicate) err = %v, want %v", err, store.ErrSessionExists)
	}

	temp := 0.5
	fin := time.Date(2026, 5, 2, 12, 0, 0, 0, time.UTC)
	userMsg := provider.NewTextMessage(provider.RoleUser, "run two tools")
	asstMsg := provider.Message{
		Role: provider.RoleAssistant,
		Parts: []provider.Part{
			{Kind: provider.PartToolCall, ToolCall: &provider.ToolCall{ID: "c1", Name: "read_file"}},
			{Kind: provider.PartToolCall, ToolCall: &provider.ToolCall{ID: "c2", Name: "list_dir"}},
		},
	}

	imported, err := s.ImportSession(ctx, store.ImportedSession{
		Session: store.Session{ID: "imported-edge", Title: "edge"},
		Runs: []store.Run{
			{ID: "", Model: "m0"}, // empty run ID auto-generated
			{
				ID:          "collide-run", // collides with existing -> remapped
				Model:       "m1",
				Temperature: &temp,
				FinishedAt:  &fin,
				Tools:       []provider.ToolDefinition{{Name: "read_file"}},
			},
		},
		Events: []store.EventRecord{
			{
				RunID:   "collide-run",
				Seq:     0, // <= 0 -> auto-assigned
				Step:    1,
				Type:    loop.EventModelRequest,
				Request: &provider.Request{Model: "m1", Messages: []provider.Message{userMsg}},
			},
			{
				RunID:    "collide-run",
				Seq:      1, // collides with auto-assigned 1 -> bumped
				Step:     1,
				Type:     loop.EventModelResponse,
				Response: &provider.Response{Message: asstMsg, StopReason: provider.StopReasonToolCalls, Model: "m1"},
			},
			{
				RunID:    "collide-run",
				Seq:      1, // duplicate seq -> bumped
				Step:     1,
				Type:     loop.EventToolCallStart,
				ToolCall: asstMsg.Parts[0].ToolCall,
			},
			{
				RunID:      "collide-run",
				Seq:        0,
				Step:       1,
				Type:       loop.EventToolCallResult,
				ToolResult: &provider.ToolResult{CallID: "c2", Name: "list_dir", Content: map[string]any{"ok": true}},
			},
			{
				RunID:      "collide-run",
				Seq:        0,
				Step:       1,
				Type:       loop.EventToolCallResult,
				ToolResult: &provider.ToolResult{CallID: "c1", Name: "read_file", Content: map[string]any{"ok": true}},
			},
			{
				RunID: "collide-run",
				Seq:   0,
				Step:  1,
				Type:  loop.EventContextCompacted,
				Compaction: &loop.CompactionInfo{
					Strategy:     store.CompactionStrategyToolPrune,
					TokensBefore: 1000,
					TokensAfter:  300,
				},
			},
			{
				RunID:      "collide-run",
				Seq:        0,
				Step:       1,
				Type:       loop.EventRunCompleted,
				StopReason: loop.StopReasonCompleted,
			},
		},
	})
	if err != nil {
		t.Fatalf("ImportSession: %v", err)
	}
	if imported.RunCount != 2 {
		t.Errorf("imported.RunCount = %d, want 2", imported.RunCount)
	}

	// Verify tool results were reordered into [c1, c2] message and history has 3 messages: [user, asst, tool].
	hist, err := s.LoadHistory(ctx, "imported-edge")
	if err != nil {
		t.Fatalf("LoadHistory: %v", err)
	}
	if len(hist) != 3 {
		t.Fatalf("LoadHistory len = %d, want 3", len(hist))
	}
	if hist[2].Parts[0].ToolResult.CallID != "c1" || hist[2].Parts[1].ToolResult.CallID != "c2" {
		t.Errorf("tool result order = [%s, %s], want [c1, c2]", hist[2].Parts[0].ToolResult.CallID, hist[2].Parts[1].ToolResult.CallID)
	}

	// Verify EventContextCompacted survived import.
	evs, err := s.ListEvents(ctx, "imported-edge", "")
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	var sawCompacted bool
	for _, ev := range evs {
		if ev.Type == loop.EventContextCompacted && ev.Compaction != nil && ev.Compaction.Strategy == store.CompactionStrategyToolPrune {
			sawCompacted = true
		}
	}
	if !sawCompacted {
		t.Fatal("expected EventContextCompacted in imported events")
	}
}

func TestLoadActiveMessagesSingleToolCallRollbackAndCycleDetection(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)

	if _, err := s.CreateSession(ctx, store.Session{ID: "sess-single-tc"}); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	// Insert a single unanswered assistant tool call with NULL parent_id.
	asstParts, err := encodeParts([]provider.Part{
		{Kind: provider.PartToolCall, ToolCall: &provider.ToolCall{ID: "c1", Name: "bash"}},
	})
	if err != nil {
		t.Fatalf("encodeParts: %v", err)
	}
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO messages (session_id, parent_id, seq, role, parts_json, created_at)
		 VALUES (?, NULL, 1, 'assistant', ?, ?)`,
		"sess-single-tc", asstParts, formatTime(time.Now().UTC()),
	); err != nil {
		t.Fatalf("insert single tool call: %v", err)
	}

	// Both LoadHistory and ListMessages roll back to empty chain.
	hist, err := s.LoadHistory(ctx, "sess-single-tc")
	if err != nil {
		t.Fatalf("LoadHistory: %v", err)
	}
	if len(hist) != 0 {
		t.Fatalf("LoadHistory len = %d, want 0", len(hist))
	}
	stored, err := s.ListMessages(ctx, "sess-single-tc")
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	if len(stored) != 0 {
		t.Fatalf("ListMessages len = %d, want 0", len(stored))
	}

	// Cycle detection in parent_id chain.
	if _, err := s.CreateSession(ctx, store.Session{ID: "sess-cycle"}); err != nil {
		t.Fatalf("CreateSession(cycle): %v", err)
	}
	userParts, _ := encodeParts([]provider.Part{{Kind: provider.PartText, Text: "hi"}})
	now := formatTime(time.Now().UTC())
	res1, err := s.db.ExecContext(ctx,
		`INSERT INTO messages (session_id, parent_id, seq, role, parts_json, created_at)
		 VALUES (?, NULL, 1, 'user', ?, ?)`, "sess-cycle", userParts, now,
	)
	if err != nil {
		t.Fatalf("insert msg1: %v", err)
	}
	id1, _ := res1.LastInsertId()
	res2, err := s.db.ExecContext(ctx,
		`INSERT INTO messages (session_id, parent_id, seq, role, parts_json, created_at)
		 VALUES (?, ?, 2, 'assistant', ?, ?)`, "sess-cycle", id1, userParts, now,
	)
	if err != nil {
		t.Fatalf("insert msg2: %v", err)
	}
	id2, _ := res2.LastInsertId()
	if _, err := s.db.ExecContext(ctx, `UPDATE messages SET parent_id = ? WHERE id = ?`, id2, id1); err != nil {
		t.Fatalf("create cycle: %v", err)
	}

	if _, err := s.LoadHistory(ctx, "sess-cycle"); err == nil || !strings.Contains(err.Error(), "cycle") {
		t.Fatalf("LoadHistory(cycle) err = %v, want cycle error", err)
	}
	if _, err := s.ListMessages(ctx, "sess-cycle"); err == nil || !strings.Contains(err.Error(), "cycle") {
		t.Fatalf("ListMessages(cycle) err = %v, want cycle error", err)
	}
}

func TestEncodeDecodeHelpers(t *testing.T) {
	if got, err := encodeParts(nil); err != nil || got != "[]" {
		t.Fatalf("encodeParts(nil) = (%q, %v), want ([], nil)", got, err)
	}
	if _, err := decodeMessage(provider.RoleUser, "{invalid"); err == nil {
		t.Fatal("decodeMessage(invalid): expected error")
	}
	if got, err := decodeTools("[]"); err != nil || got != nil {
		t.Fatalf("decodeTools([]) = (%v, %v), want (nil, nil)", got, err)
	}
	if got, err := decodeTools("  "); err != nil || got != nil {
		t.Fatalf("decodeTools(blank) = (%v, %v), want (nil, nil)", got, err)
	}
	if _, err := decodeTools("{invalid"); err == nil {
		t.Fatal("decodeTools(invalid): expected error")
	}
}
