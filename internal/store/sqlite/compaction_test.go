package sqlite

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/WillYii/nano-harness/internal/compact"
	"github.com/WillYii/nano-harness/internal/loop"
	"github.com/WillYii/nano-harness/internal/provider"
	"github.com/WillYii/nano-harness/internal/store"
	"github.com/WillYii/nano-harness/internal/trace"
)

func TestMigrationV1ToV2PreservesData(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "v1.db")

	// Manually create a v1 database using migrations[0].
	rawDB, err := sql.Open("sqlite3", dbPath)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, "PRAGMA foreign_keys = ON;"); err != nil {
		t.Fatalf("enable fk: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, migrations[0].sql); err != nil {
		t.Fatalf("apply v1 sql: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, "PRAGMA user_version = 1;"); err != nil {
		t.Fatalf("set user_version=1: %v", err)
	}

	now := formatTime(time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC))
	if _, err := rawDB.ExecContext(ctx,
		`INSERT INTO sessions (id, title, workdir, model, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?)`,
		"v1-sess", "Legacy Session", "/repo", "gemini-test", now, now,
	); err != nil {
		t.Fatalf("insert v1 session: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx,
		`INSERT INTO runs (id, session_id, model, stop_reason, steps, started_at, finished_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		"v1-run", "v1-sess", "gemini-test", string(loop.StopReasonCompleted), 1, now, now,
	); err != nil {
		t.Fatalf("insert v1 run: %v", err)
	}
	userParts, _ := encodeParts(provider.NewTextMessage(provider.RoleUser, "hello v1").Parts)
	asstParts, _ := encodeParts(provider.NewTextMessage(provider.RoleAssistant, "hi from v1").Parts)
	res, err := rawDB.ExecContext(ctx,
		`INSERT INTO messages (session_id, run_id, parent_id, seq, role, parts_json, created_at) VALUES (?, ?, NULL, 1, 'user', ?, ?)`,
		"v1-sess", "v1-run", userParts, now,
	)
	if err != nil {
		t.Fatalf("insert v1 msg 1: %v", err)
	}
	msg1ID, _ := res.LastInsertId()
	if _, err := rawDB.ExecContext(ctx,
		`INSERT INTO messages (session_id, run_id, parent_id, seq, role, parts_json, created_at) VALUES (?, ?, ?, 2, 'assistant', ?, ?)`,
		"v1-sess", "v1-run", msg1ID, asstParts, now,
	); err != nil {
		t.Fatalf("insert v1 msg 2: %v", err)
	}
	if err := rawDB.Close(); err != nil {
		t.Fatalf("close raw v1 db: %v", err)
	}

	// Open with sqlite.Open -> should upgrade v1 -> v2 cleanly.
	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open upgraded DB: %v", err)
	}
	defer func() { _ = st.Close() }()

	var version int
	if err := st.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		t.Fatalf("read user_version: %v", err)
	}
	if version != 2 {
		t.Fatalf("user_version = %d, want 2", version)
	}

	// Verify existing data is intact.
	sess, err := st.GetSession(ctx, "v1-sess")
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	if sess.Title != "Legacy Session" || sess.RunCount != 1 {
		t.Errorf("unexpected migrated session: %+v", sess)
	}
	hist, err := st.LoadHistory(ctx, "v1-sess")
	if err != nil {
		t.Fatalf("LoadHistory: %v", err)
	}
	if len(hist) != 2 || hist[0].Text() != "hello v1" || hist[1].Text() != "hi from v1" {
		t.Fatalf("migrated history mismatch: %+v", hist)
	}

	// Verify compactions table & indexes work on upgraded DB.
	stored, err := st.ListMessages(ctx, "v1-sess")
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	if len(stored) != 2 {
		t.Fatalf("ListMessages len = %d, want 2", len(stored))
	}
	comp, err := st.SaveCompaction(ctx, store.Compaction{
		SessionID:        "v1-sess",
		ThroughMessageID: stored[1].ID,
		Strategy:         store.CompactionStrategyToolPrune,
		MetadataJSON:     `{"max_tool_bytes":2048}`,
		TokensBefore:     100,
		TokensAfter:      80,
	})
	if err != nil {
		t.Fatalf("SaveCompaction on upgraded DB: %v", err)
	}
	if comp.ID <= 0 {
		t.Errorf("expected positive compaction ID, got %d", comp.ID)
	}
}

type capturingProvider struct {
	reqs      []provider.Request
	responses []provider.Response
	idx       int
}

func (c *capturingProvider) Generate(_ context.Context, req provider.Request) (provider.Response, error) {
	c.reqs = append(c.reqs, req)
	if c.idx >= len(c.responses) {
		return provider.Response{}, errors.New("capturingProvider: out of responses")
	}
	resp := c.responses[c.idx]
	c.idx++
	return resp, nil
}

func TestDualViewCompactionResumeAndEventReconstruction(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	if _, err := st.CreateSession(ctx, store.Session{ID: "comp-sess", WorkDir: "/repo", Model: "gemini-test"}); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	largePayload := strings.Repeat("A", 3500)
	tailPayload := strings.Repeat("B", 3500)
	sig := []byte{0xca, 0xfe, 0xba, 0xbe}

	// Run 1: Turn 1 with a large tool result.
	tools1 := &fixedToolExecutor{
		defs: []provider.ToolDefinition{{Name: "read_file"}},
		results: map[string]provider.ToolResult{
			"call-1": {CallID: "call-1", Name: "read_file", Content: map[string]any{"content": largePayload}},
			"call-2": {CallID: "call-2", Name: "read_file", Content: map[string]any{"content": tailPayload}},
		},
	}
	p1 := &capturingProvider{
		responses: []provider.Response{
			{
				Model:      "gemini-test",
				StopReason: provider.StopReasonToolCalls,
				Message: provider.Message{
					Role: provider.RoleAssistant,
					Parts: []provider.Part{
						{Kind: provider.PartThought, Text: "reading big file", ThoughtSignature: sig},
						{Kind: provider.PartToolCall, ToolCall: &provider.ToolCall{ID: "call-1", Name: "read_file"}},
					},
				},
			},
			{
				Model:      "gemini-test",
				StopReason: provider.StopReasonEndTurn,
				Message:    provider.NewTextMessage(provider.RoleAssistant, "Turn 1 done."),
			},
		},
	}

	u1 := provider.NewTextMessage(provider.RoleUser, "Read file 1")
	rw1, err := st.BeginRun(ctx, "comp-sess", store.Run{Model: "gemini-test"}, []provider.Message{u1})
	if err != nil {
		t.Fatalf("BeginRun 1: %v", err)
	}
	runner1, err := loop.New(p1, tools1, loop.Options{OnEvent: rw1.Record})
	if err != nil {
		t.Fatalf("loop.New 1: %v", err)
	}
	res1, err := runner1.Run(ctx, []provider.Message{u1})
	if err != nil {
		t.Fatalf("runner1.Run: %v", err)
	}
	if err := rw1.Finish(ctx, res1, nil); err != nil {
		t.Fatalf("rw1.Finish: %v", err)
	}

	// Run 2: Turn 2 (will be protected tail) also has a large tool result.
	histBefore2, err := st.LoadHistory(ctx, "comp-sess")
	if err != nil {
		t.Fatalf("LoadHistory before run 2: %v", err)
	}
	u2 := provider.NewTextMessage(provider.RoleUser, "Read file 2")
	rw2, err := st.BeginRun(ctx, "comp-sess", store.Run{Model: "gemini-test"}, []provider.Message{u2})
	if err != nil {
		t.Fatalf("BeginRun 2: %v", err)
	}
	p2 := &capturingProvider{
		responses: []provider.Response{
			{
				Model:      "gemini-test",
				StopReason: provider.StopReasonToolCalls,
				Message: provider.Message{
					Role: provider.RoleAssistant,
					Parts: []provider.Part{
						{Kind: provider.PartToolCall, ToolCall: &provider.ToolCall{ID: "call-2", Name: "read_file"}},
					},
				},
			},
			{
				Model:      "gemini-test",
				StopReason: provider.StopReasonEndTurn,
				Message:    provider.NewTextMessage(provider.RoleAssistant, "Turn 2 done."),
			},
		},
	}
	runner2, err := loop.New(p2, tools1, loop.Options{OnEvent: rw2.Record})
	if err != nil {
		t.Fatalf("loop.New 2: %v", err)
	}
	res2, err := runner2.Run(ctx, append(histBefore2, u2))
	if err != nil {
		t.Fatalf("runner2.Run: %v", err)
	}
	if err := rw2.Finish(ctx, res2, nil); err != nil {
		t.Fatalf("rw2.Finish: %v", err)
	}

	// Compact with keepTurns=1, maxToolBytes=2048.
	rawMsgs, err := st.ListMessages(ctx, "comp-sess")
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	if len(rawMsgs) != 8 {
		t.Fatalf("expected 8 raw messages before compaction, got %d", len(rawMsgs))
	}

	plan, err := compact.PruneToolOutputs(rawMsgs, compact.PruneOptions{KeepTurns: 1, MaxToolBytes: 2048})
	if err != nil {
		t.Fatalf("PruneToolOutputs: %v", err)
	}
	if plan.PrunedCount != 1 || plan.ThroughMessageID != rawMsgs[3].ID {
		t.Fatalf("unexpected plan: PrunedCount=%d ThroughMessageID=%d (want 1, %d)", plan.PrunedCount, plan.ThroughMessageID, rawMsgs[3].ID)
	}

	savedComp, err := st.SaveCompaction(ctx, store.Compaction{
		SessionID:        "comp-sess",
		ThroughMessageID: plan.ThroughMessageID,
		Strategy:         store.CompactionStrategyToolPrune,
		MetadataJSON:     plan.MetadataJSON,
		TokensBefore:     plan.TokensBefore,
		TokensAfter:      plan.TokensAfter,
	})
	if err != nil {
		t.Fatalf("SaveCompaction: %v", err)
	}

	// 1. Verify LoadHistory still returns 100% verbatim raw tool outputs.
	rawHist, err := st.LoadHistory(ctx, "comp-sess")
	if err != nil {
		t.Fatalf("LoadHistory after compact: %v", err)
	}
	if got := rawHist[2].Parts[0].ToolResult.Content["content"]; got != largePayload {
		t.Fatalf("LoadHistory tool result 1 was altered; got len=%d", len(got.(string)))
	}

	// 2. Verify LoadActiveContext returns pruned prefix + verbatim tail.
	activeCtx, err := st.LoadActiveContext(ctx, "comp-sess")
	if err != nil {
		t.Fatalf("LoadActiveContext: %v", err)
	}
	if activeCtx.Compaction == nil || activeCtx.Compaction.ID != savedComp.ID {
		t.Fatalf("activeCtx.Compaction = %+v, want ID %d", activeCtx.Compaction, savedComp.ID)
	}
	if activeCtx.RawCount != 8 || activeCtx.LastRawRole != provider.RoleAssistant {
		t.Errorf("activeCtx RawCount=%d LastRawRole=%q, want 8, assistant", activeCtx.RawCount, activeCtx.LastRawRole)
	}
	if len(activeCtx.TailMessages) != 4 {
		t.Errorf("len(TailMessages) = %d, want 4", len(activeCtx.TailMessages))
	}
	// Turn 1 tool result is pruned.
	if activeCtx.Messages[2].Parts[0].ToolResult.Content["pruned"] != true {
		t.Errorf("expected turn 1 tool result to be pruned in ActiveContext, got %+v", activeCtx.Messages[2].Parts[0].ToolResult.Content)
	}
	// ThoughtSignature on turn 1 assistant message is preserved.
	if !bytes.Equal(activeCtx.Messages[1].Parts[0].ThoughtSignature, sig) {
		t.Errorf("ThoughtSignature lost in ActiveContext")
	}
	// Turn 2 tool result (in tail) is verbatim.
	if got := activeCtx.Messages[6].Parts[0].ToolResult.Content["content"]; got != tailPayload {
		t.Errorf("tail tool result should remain verbatim")
	}

	// 3. Resume the compacted session (Run 3) and verify zero synthetic rows are inserted into messages.
	u3 := provider.NewTextMessage(provider.RoleUser, "Follow-up question")
	rw3, err := st.BeginRun(ctx, "comp-sess", store.Run{Model: "gemini-test"}, []provider.Message{u3})
	if err != nil {
		t.Fatalf("BeginRun 3: %v", err)
	}
	p3 := &capturingProvider{
		responses: []provider.Response{
			{
				Model:      "gemini-test",
				StopReason: provider.StopReasonEndTurn,
				Message:    provider.NewTextMessage(provider.RoleAssistant, "Follow-up answer."),
			},
		},
	}
	runner3, err := loop.New(p3, nil, loop.Options{OnEvent: rw3.Record})
	if err != nil {
		t.Fatalf("loop.New 3: %v", err)
	}
	res3, err := runner3.Run(ctx, append(activeCtx.Messages, u3))
	if err != nil {
		t.Fatalf("runner3.Run: %v", err)
	}
	if err := rw3.Finish(ctx, res3, nil); err != nil {
		t.Fatalf("rw3.Finish: %v", err)
	}

	// Count total rows in messages table: must be 8 (prior) + 2 (u3 + assistant reply) = 10!
	var totalRows int
	if err := st.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM messages WHERE session_id = ?`, "comp-sess").Scan(&totalRows); err != nil {
		t.Fatalf("count messages: %v", err)
	}
	if totalRows != 10 {
		t.Fatalf("messages row count = %d, want 10 (no synthetic/pruned rows inserted)", totalRows)
	}

	// Raw LoadHistory still has unpruned Turn 1 tool output + all 10 messages.
	rawAfter3, err := st.LoadHistory(ctx, "comp-sess")
	if err != nil {
		t.Fatalf("LoadHistory after run 3: %v", err)
	}
	if len(rawAfter3) != 10 {
		t.Fatalf("len(rawAfter3) = %d, want 10", len(rawAfter3))
	}
	if got := rawAfter3[2].Parts[0].ToolResult.Content["content"]; got != largePayload {
		t.Errorf("raw history corrupted after resumed run")
	}

	// Verify ListEvents reconstructs the exact pruned provider.Request sent to p3!
	run3Events, err := st.ListEvents(ctx, "comp-sess", rw3.RunID())
	if err != nil {
		t.Fatalf("ListEvents run 3: %v", err)
	}
	var reqEvent *store.EventRecord
	for i := range run3Events {
		if run3Events[i].Type == loop.EventModelRequest {
			reqEvent = &run3Events[i]
			break
		}
	}
	if reqEvent == nil || reqEvent.Request == nil {
		t.Fatalf("missing EventModelRequest in run 3 events")
	}
	if !reflect.DeepEqual(reqEvent.Request.Messages, p3.reqs[0].Messages) {
		t.Errorf("ListEvents reconstructed request differs from actual provider request")
	}
	if reqEvent.Request.Messages[2].Parts[0].ToolResult.Content["pruned"] != true {
		t.Errorf("reconstructed run 3 request should have pruned turn 1 tool output")
	}

	// Verify ExportJSONL also exports the exact pruned request for run 3.
	var exported bytes.Buffer
	if err := store.ExportJSONL(ctx, st, "comp-sess", &exported); err != nil {
		t.Fatalf("ExportJSONL: %v", err)
	}
	foundRun3Req := false
	for _, line := range strings.Split(strings.TrimSpace(exported.String()), "\n") {
		var rec trace.Record
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("unmarshal exported line: %v", err)
		}
		if rec.RunID == rw3.RunID() && rec.Type == loop.EventModelRequest {
			foundRun3Req = true
			if rec.Request == nil || len(rec.Request.Messages) != 9 {
				t.Fatalf("unexpected exported run 3 request: %+v", rec.Request)
			}
			if rec.Request.Messages[2].Parts[0].ToolResult.Content["pruned"] != true {
				t.Errorf("exported run 3 request missing pruned stub")
			}
		}
	}
	if !foundRun3Req {
		t.Errorf("did not find run 3 model_request in exported JSONL")
	}
}

func TestLoadActiveContextCrashRollbackFallsBackToAncestorCompaction(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	if _, err := st.CreateSession(ctx, store.Session{ID: "rollback-comp"}); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	largePayload := strings.Repeat("Z", 3000)

	// Run 1: normal turn with tool call + result + final answer.
	rw, err := st.BeginRun(ctx, "rollback-comp", store.Run{Model: "m"}, []provider.Message{
		provider.NewTextMessage(provider.RoleUser, "u1"),
	})
	if err != nil {
		t.Fatalf("BeginRun: %v", err)
	}
	rw.Record(loop.Event{
		Type: loop.EventModelResponse,
		Step: 1,
		Response: &provider.Response{
			Message: provider.Message{
				Role: provider.RoleAssistant,
				Parts: []provider.Part{
					{Kind: provider.PartToolCall, ToolCall: &provider.ToolCall{ID: "c1", Name: "read_file"}},
				},
			},
		},
	})
	rw.Record(loop.Event{
		Type:       loop.EventToolCallResult,
		Step:       1,
		ToolResult: &provider.ToolResult{CallID: "c1", Name: "read_file", Content: map[string]any{"content": largePayload}},
	})
	rw.Record(loop.Event{
		Type:     loop.EventModelResponse,
		Step:     2,
		Response: &provider.Response{Message: provider.NewTextMessage(provider.RoleAssistant, "a1")},
	})
	if err := rw.Finish(ctx, loop.Result{Steps: 2, StopReason: loop.StopReasonCompleted}, nil); err != nil {
		t.Fatalf("Finish 1: %v", err)
	}

	msgs1, err := st.ListMessages(ctx, "rollback-comp")
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	// Save ancestor compaction through msg a1 (index 3).
	ancestor, err := st.SaveCompaction(ctx, store.Compaction{
		SessionID:        "rollback-comp",
		ThroughMessageID: msgs1[3].ID,
		Strategy:         store.CompactionStrategyToolPrune,
		MetadataJSON:     `{"max_tool_bytes":2048}`,
	})
	if err != nil {
		t.Fatalf("SaveCompaction ancestor: %v", err)
	}

	// Run 2: crashes mid-tool call (leaves unanswered RoleAssistant(ToolCall) at tail).
	rw2, err := st.BeginRun(ctx, "rollback-comp", store.Run{Model: "m"}, []provider.Message{
		provider.NewTextMessage(provider.RoleUser, "u2"),
	})
	if err != nil {
		t.Fatalf("BeginRun 2: %v", err)
	}
	rw2.Record(loop.Event{
		Type: loop.EventModelResponse,
		Step: 1,
		Response: &provider.Response{
			Message: provider.Message{
				Role: provider.RoleAssistant,
				Parts: []provider.Part{
					{Kind: provider.PartToolCall, ToolCall: &provider.ToolCall{ID: "c2", Name: "bash"}},
				},
			},
		},
	})
	if err := rw2.Finish(ctx, loop.Result{Steps: 1, StopReason: loop.StopReasonError}, errors.New("crashed")); err != nil {
		t.Fatalf("Finish 2: %v", err)
	}

	// Find the raw DB ID of the unanswered assistant tool_call row (seq=6) and anchor a compaction to it.
	var crashedMsgID int64
	if err := st.db.QueryRowContext(ctx,
		`SELECT id FROM messages WHERE session_id = ? ORDER BY seq DESC LIMIT 1`, "rollback-comp",
	).Scan(&crashedMsgID); err != nil {
		t.Fatalf("query crashed msg id: %v", err)
	}
	if _, err := st.SaveCompaction(ctx, store.Compaction{
		SessionID:          "rollback-comp",
		ParentCompactionID: ancestor.ID,
		ThroughMessageID:   crashedMsgID,
		Strategy:           store.CompactionStrategyToolPrune,
		MetadataJSON:       `{"max_tool_bytes":128}`,
	}); err != nil {
		t.Fatalf("SaveCompaction on crashed msg: %v", err)
	}

	// LoadActiveContext must roll back crashedMsgID first, ignore the compaction anchored to it,
	// and fall back to ancestor!
	activeCtx, err := st.LoadActiveContext(ctx, "rollback-comp")
	if err != nil {
		t.Fatalf("LoadActiveContext: %v", err)
	}
	if activeCtx.Compaction == nil || activeCtx.Compaction.ID != ancestor.ID {
		t.Fatalf("activeCtx.Compaction = %+v, want fallback to ancestor ID %d", activeCtx.Compaction, ancestor.ID)
	}
	if activeCtx.RawCount != 5 || activeCtx.LastRawRole != provider.RoleUser {
		t.Errorf("activeCtx RawCount=%d LastRawRole=%q, want 5, user", activeCtx.RawCount, activeCtx.LastRawRole)
	}
}

func TestCompactionValidationAndCascadeDelete(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	if _, err := st.CreateSession(ctx, store.Session{ID: "s1"}); err != nil {
		t.Fatalf("CreateSession s1: %v", err)
	}
	if _, err := st.CreateSession(ctx, store.Session{ID: "s2"}); err != nil {
		t.Fatalf("CreateSession s2: %v", err)
	}

	// Missing session sentinel errors.
	if _, err := st.ListMessages(ctx, "missing"); !errors.Is(err, store.ErrSessionNotFound) {
		t.Errorf("ListMessages(missing) err = %v, want ErrSessionNotFound", err)
	}
	if _, err := st.LoadActiveContext(ctx, "missing"); !errors.Is(err, store.ErrSessionNotFound) {
		t.Errorf("LoadActiveContext(missing) err = %v, want ErrSessionNotFound", err)
	}
	if _, err := st.ListCompactions(ctx, "missing"); !errors.Is(err, store.ErrSessionNotFound) {
		t.Errorf("ListCompactions(missing) err = %v, want ErrSessionNotFound", err)
	}
	if _, err := st.SaveCompaction(ctx, store.Compaction{SessionID: "missing", ThroughMessageID: 1, Strategy: store.CompactionStrategyToolPrune}); !errors.Is(err, store.ErrSessionNotFound) {
		t.Errorf("SaveCompaction(missing) err = %v, want ErrSessionNotFound", err)
	}

	// Insert a message in s1.
	rw, err := st.BeginRun(ctx, "s1", store.Run{}, []provider.Message{provider.NewTextMessage(provider.RoleUser, "hi")})
	if err != nil {
		t.Fatalf("BeginRun: %v", err)
	}
	if err := rw.Finish(ctx, loop.Result{}, nil); err != nil {
		t.Fatalf("Finish: %v", err)
	}
	s1Msgs, err := st.ListMessages(ctx, "s1")
	if err != nil {
		t.Fatalf("ListMessages s1: %v", err)
	}

	// Cross-session through_message_id must fail.
	if _, err := st.SaveCompaction(ctx, store.Compaction{
		SessionID:        "s2",
		ThroughMessageID: s1Msgs[0].ID,
		Strategy:         store.CompactionStrategyToolPrune,
	}); err == nil {
		t.Errorf("SaveCompaction with message from another session succeeded, want error")
	}

	// Save valid compaction in s1, then delete s1 and verify cascade.
	c1, err := st.SaveCompaction(ctx, store.Compaction{
		SessionID:        "s1",
		ThroughMessageID: s1Msgs[0].ID,
		Strategy:         store.CompactionStrategyToolPrune,
		MetadataJSON:     `{"max_tool_bytes":2048}`,
	})
	if err != nil {
		t.Fatalf("SaveCompaction s1: %v", err)
	}
	list, err := st.ListCompactions(ctx, "s1")
	if err != nil || len(list) != 1 || list[0].ID != c1.ID {
		t.Fatalf("ListCompactions = (%+v, %v), want 1 item with ID %d", list, err, c1.ID)
	}

	if err := st.DeleteSession(ctx, "s1"); err != nil {
		t.Fatalf("DeleteSession s1: %v", err)
	}
	var count int
	if err := st.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM compactions WHERE session_id = ?`, "s1").Scan(&count); err != nil {
		t.Fatalf("count compactions: %v", err)
	}
	if count != 0 {
		t.Errorf("expected 0 compactions after DeleteSession cascade, got %d", count)
	}
}

type fixedToolExecutor struct {
	defs    []provider.ToolDefinition
	results map[string]provider.ToolResult
}

func (f *fixedToolExecutor) Definitions() []provider.ToolDefinition {
	return f.defs
}

func (f *fixedToolExecutor) Execute(_ context.Context, call provider.ToolCall) provider.ToolResult {
	if res, ok := f.results[call.ID]; ok {
		return res
	}
	return provider.ToolResult{CallID: call.ID, Name: call.Name, Content: map[string]any{"ok": true}}
}
