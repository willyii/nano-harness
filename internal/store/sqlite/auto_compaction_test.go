package sqlite_test

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/WillYii/nano-harness/internal/compact"
	"github.com/WillYii/nano-harness/internal/loop"
	"github.com/WillYii/nano-harness/internal/provider"
	"github.com/WillYii/nano-harness/internal/store"
	"github.com/WillYii/nano-harness/internal/store/sqlite"
)

func TestRunWriterLiveCompactionSwitchAndJSONLRoundTrip(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "sessions.db")
	s, err := sqlite.Open(dbPath)
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	defer func() { _ = s.Close() }()

	const sessID = "live-switch"
	if _, err := s.CreateSession(ctx, store.Session{ID: sessID, Model: "mock-model"}); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	userMsg := provider.NewTextMessage(provider.RoleUser, "inspect big files")
	rw, err := s.BeginRun(ctx, sessID, store.Run{Model: "mock-model"}, []provider.Message{userMsg})
	if err != nil {
		t.Fatalf("BeginRun: %v", err)
	}
	notifier, ok := rw.(compact.ActiveCompactionNotifier)
	if !ok {
		t.Fatal("runWriter does not implement compact.ActiveCompactionNotifier")
	}

	// Step 1: request -> tool call -> large tool result
	rw.Record(loop.Event{
		Type:    loop.EventModelRequest,
		Step:    1,
		Request: &provider.Request{Model: "mock-model", Messages: []provider.Message{userMsg}},
	})
	asst1 := provider.Message{
		Role: provider.RoleAssistant,
		Parts: []provider.Part{
			{Kind: provider.PartToolCall, ToolCall: &provider.ToolCall{ID: "c1", Name: "read_file"}},
		},
	}
	rw.Record(loop.Event{
		Type:     loop.EventModelResponse,
		Step:     1,
		Response: &provider.Response{Message: asst1, StopReason: provider.StopReasonToolCalls, Model: "mock-model"},
	})
	bigPayload := strings.Repeat("A", 5000)
	tr1 := provider.ToolResult{CallID: "c1", Name: "read_file", Content: map[string]any{"content": bigPayload}}
	rw.Record(loop.Event{Type: loop.EventToolCallStart, Step: 1, ToolCall: asst1.Parts[0].ToolCall})
	rw.Record(loop.Event{Type: loop.EventToolCallResult, Step: 1, ToolResult: &tr1})

	// Step 2: request -> tool call -> tool result
	toolMsg1 := provider.NewToolResultMessage(tr1)
	rw.Record(loop.Event{
		Type:    loop.EventModelRequest,
		Step:    2,
		Request: &provider.Request{Model: "mock-model", Messages: []provider.Message{userMsg, asst1, toolMsg1}},
	})
	asst2 := provider.Message{
		Role: provider.RoleAssistant,
		Parts: []provider.Part{
			{Kind: provider.PartToolCall, ToolCall: &provider.ToolCall{ID: "c2", Name: "read_file"}},
		},
	}
	rw.Record(loop.Event{
		Type:     loop.EventModelResponse,
		Step:     2,
		Response: &provider.Response{Message: asst2, StopReason: provider.StopReasonToolCalls, Model: "mock-model"},
	})
	tr2 := provider.ToolResult{CallID: "c2", Name: "read_file", Content: map[string]any{"content": "small-2"}}
	rw.Record(loop.Event{Type: loop.EventToolCallStart, Step: 2, ToolCall: asst2.Parts[0].ToolCall})
	rw.Record(loop.Event{Type: loop.EventToolCallResult, Step: 2, ToolResult: &tr2})

	// Mid-run compaction: save llm_summary through toolMsg1 (intra-turn cut keeping step 2 tail [asst2, toolMsg2]).
	rawMsgs, err := s.ListMessages(ctx, sessID)
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	if len(rawMsgs) != 5 {
		t.Fatalf("rawMsgs len = %d, want 5", len(rawMsgs))
	}
	throughID := rawMsgs[2].ID // toolMsg1

	savedComp, err := s.SaveCompaction(ctx, store.Compaction{
		SessionID:        sessID,
		ThroughMessageID: throughID,
		Strategy:         store.CompactionStrategyLLMSummary,
		SummaryText:      "## User Goal & Requirements\nRead file 1 successfully.",
		Model:            "mock-model",
		TokensBefore:     2000,
		TokensAfter:      200,
	})
	if err != nil {
		t.Fatalf("SaveCompaction: %v", err)
	}

	if err := notifier.SetActiveCompaction(ctx, savedComp.ID); err != nil {
		t.Fatalf("SetActiveCompaction: %v", err)
	}

	rw.Record(loop.Event{
		Type: loop.EventContextCompacted,
		Step: 2,
		Compaction: &loop.CompactionInfo{
			Strategy:     store.CompactionStrategyLLMSummary,
			TokensBefore: 2000,
			TokensAfter:  200,
			CompactionID: savedComp.ID,
		},
	})

	// Step 3: send compacted active context (note tail starts with RoleAssistant, so no Ack message).
	activeCtx, err := s.LoadActiveContext(ctx, sessID)
	if err != nil {
		t.Fatalf("LoadActiveContext: %v", err)
	}
	rw.Record(loop.Event{
		Type:    loop.EventModelRequest,
		Step:    3,
		Request: &provider.Request{Model: "mock-model", Messages: activeCtx.Messages},
	})
	finalMsg := provider.NewTextMessage(provider.RoleAssistant, "all done")
	rw.Record(loop.Event{
		Type:     loop.EventModelResponse,
		Step:     3,
		Response: &provider.Response{Message: finalMsg, StopReason: provider.StopReasonEndTurn, Model: "mock-model"},
	})
	rw.Record(loop.Event{
		Type:       loop.EventRunCompleted,
		Step:       3,
		StopReason: loop.StopReasonCompleted,
	})
	if err := rw.Finish(ctx, loop.Result{FinalMessage: finalMsg, Steps: 3, StopReason: loop.StopReasonCompleted}, nil); err != nil {
		t.Fatalf("Finish: %v", err)
	}

	// 1. Verify raw LoadHistory has ZERO synthetic/pruned rows and preserves bigPayload verbatim.
	rawHistory, err := s.LoadHistory(ctx, sessID)
	if err != nil {
		t.Fatalf("LoadHistory: %v", err)
	}
	if len(rawHistory) != 6 {
		t.Fatalf("rawHistory len = %d, want 6 (no synthetic rows inserted)", len(rawHistory))
	}
	if got := rawHistory[2].Parts[0].ToolResult.Content["content"]; got != bigPayload {
		t.Errorf("raw tool output was mutated; got len=%d, want %d", len(got.(string)), len(bigPayload))
	}

	// 2. Verify ListEvents reconstructs EventContextCompacted and compacted step 3 request.
	events, err := s.ListEvents(ctx, sessID, "")
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	var foundCompacted bool
	var step3Req *provider.Request
	for _, ev := range events {
		if ev.Type == loop.EventContextCompacted {
			foundCompacted = true
			if ev.Compaction == nil || ev.Compaction.Strategy != store.CompactionStrategyLLMSummary || ev.Compaction.CompactionID != savedComp.ID {
				t.Errorf("unexpected EventContextCompacted payload: %+v", ev.Compaction)
			}
		}
		if ev.Type == loop.EventModelRequest && ev.Step == 3 {
			step3Req = ev.Request
		}
	}
	if !foundCompacted {
		t.Fatal("EventContextCompacted not found in ListEvents")
	}
	if step3Req == nil || len(step3Req.Messages) != 3 {
		t.Fatalf("step 3 reconstructed request messages = %d, want 3 ([Summary, asst2, toolMsg2])", len(step3Req.Messages))
	}
	if !strings.Contains(step3Req.Messages[0].Text(), "Read file 1 successfully.") {
		t.Errorf("step 3 request[0] = %q, want summary", step3Req.Messages[0].Text())
	}

	// 3. Verify ExportJSONL -> ImportJSONL round-trip preserves EventContextCompacted cleanly.
	var buf bytes.Buffer
	if err := store.ExportJSONL(ctx, s, sessID, &buf); err != nil {
		t.Fatalf("ExportJSONL: %v", err)
	}
	if _, err := store.ImportJSONL(ctx, s, "live-switch-imported", &buf); err != nil {
		t.Fatalf("ImportJSONL: %v", err)
	}
	importedEvents, err := s.ListEvents(ctx, "live-switch-imported", "")
	if err != nil {
		t.Fatalf("ListEvents(imported): %v", err)
	}
	var foundImportedCompacted bool
	for _, ev := range importedEvents {
		if ev.Type == loop.EventContextCompacted {
			foundImportedCompacted = true
			if ev.Compaction == nil || ev.Compaction.Strategy != store.CompactionStrategyLLMSummary || ev.Compaction.TokensBefore != 2000 || ev.Compaction.TokensAfter != 200 {
				t.Errorf("imported EventContextCompacted mismatch: %+v", ev.Compaction)
			}
		}
	}
	if !foundImportedCompacted {
		t.Fatal("EventContextCompacted lost in ExportJSONL -> ImportJSONL round-trip")
	}
}
