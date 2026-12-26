package sqlite

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/WillYii/nano-harness/internal/loop"
	"github.com/WillYii/nano-harness/internal/provider"
	"github.com/WillYii/nano-harness/internal/store"
	"github.com/WillYii/nano-harness/internal/trace"
)

func openTestStore(t *testing.T) *Store {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "nested", "sessions.db")
	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open(%q) failed: %v", dbPath, err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("Close() failed: %v", err)
		}
	})
	return st
}

func TestOpenMemoryAndValidation(t *testing.T) {
	if _, err := Open(""); err == nil {
		t.Fatal("Open(\"\") succeeded, want error")
	}

	st, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open(:memory:) failed: %v", err)
	}
	defer func() { _ = st.Close() }()

	var fk int
	if err := st.db.QueryRow("PRAGMA foreign_keys").Scan(&fk); err != nil {
		t.Fatalf("PRAGMA foreign_keys: %v", err)
	}
	if fk != 1 {
		t.Errorf("PRAGMA foreign_keys = %d, want 1", fk)
	}
}

func TestSessionCRUDAndSentinelErrors(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	t1 := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	t2 := t1.Add(time.Minute)
	t3 := t1.Add(2 * time.Minute)

	s1, err := st.CreateSession(ctx, store.Session{
		ID:        "sess-1",
		Title:     "First",
		WorkDir:   "/work/a",
		Model:     "gemini-test",
		CreatedAt: t1,
		UpdatedAt: t1,
	})
	if err != nil {
		t.Fatalf("CreateSession s1: %v", err)
	}
	if s1.ID != "sess-1" || s1.RunCount != 0 {
		t.Fatalf("unexpected s1: %+v", s1)
	}

	// Duplicate ID returns ErrSessionExists.
	if _, err := st.CreateSession(ctx, store.Session{ID: "sess-1"}); !errors.Is(err, store.ErrSessionExists) {
		t.Fatalf("duplicate CreateSession err = %v, want ErrSessionExists", err)
	}

	if _, err := st.CreateSession(ctx, store.Session{
		ID:        "sess-2",
		Title:     "Second",
		WorkDir:   "/work/b",
		CreatedAt: t2,
		UpdatedAt: t2,
	}); err != nil {
		t.Fatalf("CreateSession s2: %v", err)
	}
	if _, err := st.CreateSession(ctx, store.Session{
		ID:        "sess-3",
		Title:     "Third",
		WorkDir:   "/work/a",
		CreatedAt: t3,
		UpdatedAt: t3,
	}); err != nil {
		t.Fatalf("CreateSession s3: %v", err)
	}

	// GetSession
	got, err := st.GetSession(ctx, "sess-1")
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	if got.Title != "First" || got.WorkDir != "/work/a" || got.Model != "gemini-test" || !got.CreatedAt.Equal(t1) {
		t.Errorf("GetSession mismatch: %+v", got)
	}

	// Missing session sentinel errors across all methods.
	if _, err := st.GetSession(ctx, "missing"); !errors.Is(err, store.ErrSessionNotFound) {
		t.Errorf("GetSession(missing) err = %v, want ErrSessionNotFound", err)
	}
	if err := st.DeleteSession(ctx, "missing"); !errors.Is(err, store.ErrSessionNotFound) {
		t.Errorf("DeleteSession(missing) err = %v, want ErrSessionNotFound", err)
	}
	if _, err := st.LoadHistory(ctx, "missing"); !errors.Is(err, store.ErrSessionNotFound) {
		t.Errorf("LoadHistory(missing) err = %v, want ErrSessionNotFound", err)
	}
	if _, err := st.BeginRun(ctx, "missing", store.Run{}, nil); !errors.Is(err, store.ErrSessionNotFound) {
		t.Errorf("BeginRun(missing) err = %v, want ErrSessionNotFound", err)
	}
	if _, err := st.ListRuns(ctx, "missing"); !errors.Is(err, store.ErrSessionNotFound) {
		t.Errorf("ListRuns(missing) err = %v, want ErrSessionNotFound", err)
	}
	if _, err := st.ListEvents(ctx, "missing", ""); !errors.Is(err, store.ErrSessionNotFound) {
		t.Errorf("ListEvents(missing) err = %v, want ErrSessionNotFound", err)
	}
	if _, err := st.ListEvents(ctx, "sess-1", "no-such-run"); !errors.Is(err, store.ErrRunNotFound) {
		t.Errorf("ListEvents(sess-1, no-such-run) err = %v, want ErrRunNotFound", err)
	}

	// ListSessions ordering (updated_at DESC), WorkDir filter, Limit/Offset.
	all, err := st.ListSessions(ctx, store.ListOptions{})
	if err != nil {
		t.Fatalf("ListSessions all: %v", err)
	}
	if len(all) != 3 || all[0].ID != "sess-3" || all[1].ID != "sess-2" || all[2].ID != "sess-1" {
		t.Fatalf("unexpected ListSessions order: %+v", all)
	}

	filtered, err := st.ListSessions(ctx, store.ListOptions{WorkDir: "/work/a"})
	if err != nil {
		t.Fatalf("ListSessions filtered: %v", err)
	}
	if len(filtered) != 2 || filtered[0].ID != "sess-3" || filtered[1].ID != "sess-1" {
		t.Fatalf("unexpected filtered sessions: %+v", filtered)
	}

	paged, err := st.ListSessions(ctx, store.ListOptions{Limit: 1, Offset: 1})
	if err != nil {
		t.Fatalf("ListSessions paged: %v", err)
	}
	if len(paged) != 1 || paged[0].ID != "sess-2" {
		t.Fatalf("unexpected paged sessions: %+v", paged)
	}

	// DeleteSession cascades to runs, messages, events.
	rw, err := st.BeginRun(ctx, "sess-2", store.Run{Model: "m"}, []provider.Message{
		provider.NewTextMessage(provider.RoleUser, "hello"),
	})
	if err != nil {
		t.Fatalf("BeginRun: %v", err)
	}
	rw.Record(loop.Event{Type: loop.EventRunStarted, Step: 0})
	if err := rw.Finish(ctx, loop.Result{Steps: 1, StopReason: loop.StopReasonCompleted}, nil); err != nil {
		t.Fatalf("Finish: %v", err)
	}

	got2, err := st.GetSession(ctx, "sess-2")
	if err != nil {
		t.Fatalf("GetSession sess-2: %v", err)
	}
	if got2.RunCount != 1 {
		t.Errorf("sess-2 RunCount = %d, want 1", got2.RunCount)
	}

	if err := st.DeleteSession(ctx, "sess-2"); err != nil {
		t.Fatalf("DeleteSession: %v", err)
	}
	for _, table := range []string{"runs", "messages", "events"} {
		var count int
		if err := st.db.QueryRow("SELECT COUNT(*) FROM "+table+" WHERE session_id = ?", "sess-2").Scan(&count); err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
		if count != 0 {
			t.Errorf("expected 0 rows in %s after cascade delete, got %d", table, count)
		}
	}
}

type fakeProvider struct {
	mu        sync.Mutex
	responses []provider.Response
	idx       int
}

func (f *fakeProvider) Generate(_ context.Context, _ provider.Request) (provider.Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.idx >= len(f.responses) {
		return provider.Response{}, errors.New("fakeProvider: out of responses")
	}
	resp := f.responses[f.idx]
	f.idx++
	return resp, nil
}

type fakeTools struct {
	defs   []provider.ToolDefinition
	delays map[string]time.Duration
}

func (f *fakeTools) Definitions() []provider.ToolDefinition {
	return f.defs
}

func (f *fakeTools) Execute(_ context.Context, call provider.ToolCall) provider.ToolResult {
	if d, ok := f.delays[call.ID]; ok {
		time.Sleep(d)
	}
	return provider.ToolResult{
		CallID:  call.ID,
		Name:    call.Name,
		Content: map[string]any{"echo": call.Args["x"]},
	}
}

func TestMultiRunHistoryThoughtFidelityAndLosslessEvents(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	if _, err := st.CreateSession(ctx, store.Session{ID: "conv-1", WorkDir: "/repo", Model: "gemini-test"}); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	sig1 := []byte{0x01, 0x02, 0xfe, 0xff, 0x00, 0x42}
	sig2 := []byte("opaque-thought-sig-2")
	temp := float32(0.25)

	tools := &fakeTools{
		defs: []provider.ToolDefinition{
			{
				Name:        "lookup",
				Description: "Lookup value",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"x": map[string]any{"type": "string"},
					},
				},
			},
		},
		// Make call-1 slower than call-2 under ParallelTools to verify order preservation.
		delays: map[string]time.Duration{
			"call-1": 25 * time.Millisecond,
			"call-2": 0,
		},
	}

	fp := &fakeProvider{
		responses: []provider.Response{
			{
				Model:      "gemini-test",
				StopReason: provider.StopReasonToolCalls,
				Usage:      provider.Usage{InputTokens: 10, OutputTokens: 5, ThoughtTokens: 3, TotalTokens: 18},
				Message: provider.Message{
					Role: provider.RoleAssistant,
					Parts: []provider.Part{
						{Kind: provider.PartThought, Text: "thinking step 1", ThoughtSignature: sig1},
						{Kind: provider.PartToolCall, ToolCall: &provider.ToolCall{ID: "call-1", Name: "lookup", Args: map[string]any{"x": "first"}}},
						{Kind: provider.PartToolCall, ToolCall: &provider.ToolCall{ID: "call-2", Name: "lookup", Args: map[string]any{"x": "second"}}},
					},
				},
			},
			{
				Model:      "gemini-test",
				StopReason: provider.StopReasonEndTurn,
				Usage:      provider.Usage{InputTokens: 20, OutputTokens: 12, ThoughtTokens: 4, TotalTokens: 36},
				Message: provider.Message{
					Role: provider.RoleAssistant,
					Parts: []provider.Part{
						{Kind: provider.PartThought, Text: "thinking step 2", ThoughtSignature: sig2},
						{Kind: provider.PartText, Text: "Final answer: first and second."},
					},
				},
			},
		},
	}

	userMsg1 := provider.NewTextMessage(provider.RoleUser, "Look up both values.")
	rw1, err := st.BeginRun(ctx, "conv-1", store.Run{}, []provider.Message{userMsg1})
	if err != nil {
		t.Fatalf("BeginRun 1: %v", err)
	}

	var liveEvents []loop.Event
	runner, err := loop.New(fp, tools, loop.Options{
		Model:         "gemini-test",
		SystemPrompt:  "You are a concise assistant.",
		MaxSteps:      5,
		ParallelTools: true,
		Temperature:   &temp,
		MaxTokens:     256,
		OnEvent: func(ev loop.Event) {
			liveEvents = append(liveEvents, ev)
			rw1.Record(ev)
		},
	})
	if err != nil {
		t.Fatalf("loop.New: %v", err)
	}

	res1, runErr := runner.Run(ctx, []provider.Message{userMsg1})
	if runErr != nil {
		t.Fatalf("Runner.Run 1 failed: %v", runErr)
	}
	if err := rw1.Finish(ctx, res1, runErr); err != nil {
		t.Fatalf("Finish 1: %v", err)
	}

	// Verify LoadHistory matches res1.Messages, including ThoughtSignature and ordered ToolResults.
	hist1, err := st.LoadHistory(ctx, "conv-1")
	if err != nil {
		t.Fatalf("LoadHistory 1: %v", err)
	}
	if len(hist1) != 4 {
		t.Fatalf("len(hist1) = %d, want 4", len(hist1))
	}
	if !bytes.Equal(hist1[1].Parts[0].ThoughtSignature, sig1) {
		t.Errorf("hist1[1] ThoughtSignature = %x, want %x", hist1[1].Parts[0].ThoughtSignature, sig1)
	}
	if hist1[2].Role != provider.RoleTool || len(hist1[2].Parts) != 2 {
		t.Fatalf("hist1[2] = %+v, want RoleTool with 2 parts", hist1[2])
	}
	if hist1[2].Parts[0].ToolResult.CallID != "call-1" || hist1[2].Parts[1].ToolResult.CallID != "call-2" {
		t.Errorf("tool results not preserved in call order: %+v", hist1[2].Parts)
	}
	if !bytes.Equal(hist1[3].Parts[0].ThoughtSignature, sig2) {
		t.Errorf("hist1[3] ThoughtSignature = %x, want %x", hist1[3].Parts[0].ThoughtSignature, sig2)
	}

	// Verify deep-clone isolation on LoadHistory.
	hist1[1].Parts[0].ThoughtSignature[0] ^= 0xff
	hist1Again, err := st.LoadHistory(ctx, "conv-1")
	if err != nil {
		t.Fatalf("LoadHistory again: %v", err)
	}
	if !bytes.Equal(hist1Again[1].Parts[0].ThoughtSignature, sig1) {
		t.Errorf("LoadHistory was mutated by caller")
	}

	// Verify ListEvents losslessly reconstructs every live event, including Requests and Responses.
	evRecords, err := st.ListEvents(ctx, "conv-1", rw1.RunID())
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	if len(evRecords) != len(liveEvents) {
		t.Fatalf("len(evRecords) = %d, want %d", len(evRecords), len(liveEvents))
	}
	for i, live := range liveEvents {
		got := evRecords[i]
		if got.Type != live.Type || got.Step != live.Step || got.Seq != i+1 {
			t.Errorf("event[%d] header mismatch: got (%s, step=%d, seq=%d), want (%s, step=%d, seq=%d)",
				i, got.Type, got.Step, got.Seq, live.Type, live.Step, i+1)
		}
		if live.Request != nil {
			if got.Request == nil {
				t.Fatalf("event[%d] missing reconstructed Request", i)
			}
			if !reflect.DeepEqual(*got.Request, *live.Request) {
				t.Errorf("event[%d] reconstructed Request mismatch:\ngot:  %+v\nwant: %+v", i, *got.Request, *live.Request)
			}
		}
		if live.Response != nil {
			if got.Response == nil {
				t.Fatalf("event[%d] missing reconstructed Response", i)
			}
			if !reflect.DeepEqual(*got.Response, *live.Response) {
				t.Errorf("event[%d] reconstructed Response mismatch:\ngot:  %+v\nwant: %+v", i, *got.Response, *live.Response)
			}
		}
		if live.ToolCall != nil && !reflect.DeepEqual(got.ToolCall, live.ToolCall) {
			t.Errorf("event[%d] ToolCall mismatch: got %+v, want %+v", i, got.ToolCall, live.ToolCall)
		}
		if live.ToolResult != nil && !reflect.DeepEqual(got.ToolResult, live.ToolResult) {
			t.Errorf("event[%d] ToolResult mismatch: got %+v, want %+v", i, got.ToolResult, live.ToolResult)
		}
	}

	// Verify model_request payload_json stores message_ids without message bodies.
	rows, err := st.db.Query(`SELECT payload_json FROM events WHERE run_id = ? AND type = ?`, rw1.RunID(), string(loop.EventModelRequest))
	if err != nil {
		t.Fatalf("query raw model_request payloads: %v", err)
	}
	defer func() { _ = rows.Close() }()
	reqCount := 0
	for rows.Next() {
		var payload string
		if err := rows.Scan(&payload); err != nil {
			t.Fatalf("scan payload: %v", err)
		}
		reqCount++
		if !strings.Contains(payload, `"message_ids"`) {
			t.Errorf("model_request payload missing message_ids: %s", payload)
		}
		if strings.Contains(payload, "Look up both values.") || strings.Contains(payload, "thinking step 1") {
			t.Errorf("model_request payload duplicated message body: %s", payload)
		}
	}
	if reqCount != 2 {
		t.Errorf("model_request event count = %d, want 2", reqCount)
	}

	// Run 2: multi-run continuation.
	fp2 := &fakeProvider{
		responses: []provider.Response{
			{
				Model:      "gemini-test",
				StopReason: provider.StopReasonEndTurn,
				Usage:      provider.Usage{InputTokens: 30, OutputTokens: 8, TotalTokens: 38},
				Message:    provider.NewTextMessage(provider.RoleAssistant, "Second turn reply."),
			},
		},
	}
	userMsg2 := provider.NewTextMessage(provider.RoleUser, "Follow-up question")
	rw2, err := st.BeginRun(ctx, "conv-1", store.Run{}, []provider.Message{userMsg2})
	if err != nil {
		t.Fatalf("BeginRun 2: %v", err)
	}
	runner2, err := loop.New(fp2, nil, loop.Options{
		Model:   "gemini-test",
		OnEvent: rw2.Record,
	})
	if err != nil {
		t.Fatalf("loop.New 2: %v", err)
	}
	res2, runErr2 := runner2.Run(ctx, append(hist1Again, userMsg2))
	if runErr2 != nil {
		t.Fatalf("Runner.Run 2 failed: %v", runErr2)
	}
	if err := rw2.Finish(ctx, res2, runErr2); err != nil {
		t.Fatalf("Finish 2: %v", err)
	}

	hist2, err := st.LoadHistory(ctx, "conv-1")
	if err != nil {
		t.Fatalf("LoadHistory 2: %v", err)
	}
	if len(hist2) != 6 {
		t.Fatalf("len(hist2) = %d, want 6", len(hist2))
	}
	if hist2[4].Text() != "Follow-up question" || hist2[5].Text() != "Second turn reply." {
		t.Errorf("unexpected run 2 tail: %+v", hist2[4:])
	}

	runs, err := st.ListRuns(ctx, "conv-1")
	if err != nil {
		t.Fatalf("ListRuns: %v", err)
	}
	if len(runs) != 2 {
		t.Fatalf("len(runs) = %d, want 2", len(runs))
	}
	if runs[0].Steps != 2 || runs[0].Usage.TotalTokens != 54 || runs[0].FinishedAt == nil {
		t.Errorf("unexpected run 1 summary: %+v", runs[0])
	}
	if runs[1].Steps != 1 || runs[1].Usage.TotalTokens != 38 || runs[1].FinishedAt == nil {
		t.Errorf("unexpected run 2 summary: %+v", runs[1])
	}
}

func TestMaxStepsRoleToolTailPreserved(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	if _, err := st.CreateSession(ctx, store.Session{ID: "max-steps"}); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	fp := &fakeProvider{
		responses: []provider.Response{
			{
				Model:      "m",
				StopReason: provider.StopReasonToolCalls,
				Message: provider.Message{
					Role: provider.RoleAssistant,
					Parts: []provider.Part{
						{Kind: provider.PartToolCall, ToolCall: &provider.ToolCall{ID: "c1", Name: "ping", Args: map[string]any{"x": "1"}}},
					},
				},
			},
		},
	}
	tools := &fakeTools{
		defs: []provider.ToolDefinition{{Name: "ping"}},
	}

	u := provider.NewTextMessage(provider.RoleUser, "run ping")
	rw, err := st.BeginRun(ctx, "max-steps", store.Run{}, []provider.Message{u})
	if err != nil {
		t.Fatalf("BeginRun: %v", err)
	}
	runner, err := loop.New(fp, tools, loop.Options{
		MaxSteps: 1,
		OnEvent:  rw.Record,
	})
	if err != nil {
		t.Fatalf("loop.New: %v", err)
	}
	res, runErr := runner.Run(ctx, []provider.Message{u})
	if !errors.Is(runErr, loop.ErrMaxStepsReached) {
		t.Fatalf("Run err = %v, want ErrMaxStepsReached", runErr)
	}
	if err := rw.Finish(ctx, res, runErr); err != nil {
		t.Fatalf("Finish: %v", err)
	}

	hist, err := st.LoadHistory(ctx, "max-steps")
	if err != nil {
		t.Fatalf("LoadHistory: %v", err)
	}
	if len(hist) != 3 {
		t.Fatalf("len(hist) = %d, want 3 (user, assistant tool_call, tool result)", len(hist))
	}
	if hist[2].Role != provider.RoleTool {
		t.Errorf("hist[2].Role = %q, want RoleTool", hist[2].Role)
	}
}

func TestMidToolCrashRollback(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	if _, err := st.CreateSession(ctx, store.Session{ID: "crash-sess"}); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	u := provider.NewTextMessage(provider.RoleUser, "do two tools")
	rw, err := st.BeginRun(ctx, "crash-sess", store.Run{Model: "m"}, []provider.Message{u})
	if err != nil {
		t.Fatalf("BeginRun: %v", err)
	}

	req := provider.Request{Model: "m", Messages: []provider.Message{u}}
	rw.Record(loop.Event{Type: loop.EventRunStarted, Step: 0})
	rw.Record(loop.Event{Type: loop.EventModelRequest, Step: 1, Request: &req})
	rw.Record(loop.Event{
		Type: loop.EventModelResponse,
		Step: 1,
		Response: &provider.Response{
			Model:      "m",
			StopReason: provider.StopReasonToolCalls,
			Message: provider.Message{
				Role: provider.RoleAssistant,
				Parts: []provider.Part{
					{Kind: provider.PartToolCall, ToolCall: &provider.ToolCall{ID: "c1", Name: "t1"}},
					{Kind: provider.PartToolCall, ToolCall: &provider.ToolCall{ID: "c2", Name: "t2"}},
				},
			},
		},
	})
	// Only 1 of 2 tool calls completes before simulated crash (no Finish).
	rw.Record(loop.Event{Type: loop.EventToolCallStart, Step: 1, ToolCall: &provider.ToolCall{ID: "c1", Name: "t1"}})
	rw.Record(loop.Event{Type: loop.EventToolCallResult, Step: 1, ToolResult: &provider.ToolResult{CallID: "c1", Name: "t1", Content: map[string]any{"ok": true}}})
	rw.Record(loop.Event{Type: loop.EventToolCallStart, Step: 1, ToolCall: &provider.ToolCall{ID: "c2", Name: "t2"}})

	if rw.Err() != nil {
		t.Fatalf("unexpected rw.Err(): %v", rw.Err())
	}

	// LoadHistory rolls back the dangling RoleAssistant tool-call message.
	hist, err := st.LoadHistory(ctx, "crash-sess")
	if err != nil {
		t.Fatalf("LoadHistory: %v", err)
	}
	if len(hist) != 1 || hist[0].Role != provider.RoleUser || hist[0].Text() != "do two tools" {
		t.Fatalf("expected rollback to only user message, got: %+v", hist)
	}

	// Events table still retains the partial tool events for debugging.
	evs, err := st.ListEvents(ctx, "crash-sess", rw.RunID())
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	if len(evs) != 6 {
		t.Fatalf("len(evs) = %d, want 6", len(evs))
	}

	// Subsequent run after crash succeeds without seq conflicts.
	u2 := provider.NewTextMessage(provider.RoleUser, "retry")
	rw2, err := st.BeginRun(ctx, "crash-sess", store.Run{Model: "m"}, []provider.Message{u2})
	if err != nil {
		t.Fatalf("BeginRun after crash: %v", err)
	}
	req2 := provider.Request{Model: "m", Messages: append(hist, u2)}
	rw2.Record(loop.Event{Type: loop.EventModelRequest, Step: 1, Request: &req2})
	rw2.Record(loop.Event{
		Type: loop.EventModelResponse,
		Step: 1,
		Response: &provider.Response{
			Model:      "m",
			StopReason: provider.StopReasonEndTurn,
			Message:    provider.NewTextMessage(provider.RoleAssistant, "recovered"),
		},
	})
	if err := rw2.Finish(ctx, loop.Result{Steps: 1, StopReason: loop.StopReasonCompleted}, nil); err != nil {
		t.Fatalf("Finish after crash: %v", err)
	}

	// LoadHistory after Run 2 must follow the active parent_id chain and NOT resurrect
	// the orphaned Run 1 assistant tool-call message.
	histAfterRun2, err := st.LoadHistory(ctx, "crash-sess")
	if err != nil {
		t.Fatalf("LoadHistory after Run 2: %v", err)
	}
	if len(histAfterRun2) != 3 {
		t.Fatalf("len(histAfterRun2) = %d, want 3 (run1 user, run2 user, run2 assistant); got %+v", len(histAfterRun2), histAfterRun2)
	}
	if histAfterRun2[0].Text() != "do two tools" || histAfterRun2[1].Text() != "retry" || histAfterRun2[2].Text() != "recovered" {
		t.Errorf("unexpected active history after Run 2: %+v", histAfterRun2)
	}

	// Run 3 must also inherit the clean active chain and record clean message_ids.
	u3 := provider.NewTextMessage(provider.RoleUser, "third turn")
	rw3, err := st.BeginRun(ctx, "crash-sess", store.Run{Model: "m"}, []provider.Message{u3})
	if err != nil {
		t.Fatalf("BeginRun 3: %v", err)
	}
	req3 := provider.Request{Model: "m", Messages: append(histAfterRun2, u3)}
	rw3.Record(loop.Event{Type: loop.EventModelRequest, Step: 1, Request: &req3})
	rw3.Record(loop.Event{
		Type: loop.EventModelResponse,
		Step: 1,
		Response: &provider.Response{
			Model:      "m",
			StopReason: provider.StopReasonEndTurn,
			Message:    provider.NewTextMessage(provider.RoleAssistant, "all good"),
		},
	})
	if err := rw3.Finish(ctx, loop.Result{Steps: 1, StopReason: loop.StopReasonCompleted}, nil); err != nil {
		t.Fatalf("Finish 3: %v", err)
	}

	evs3, err := st.ListEvents(ctx, "crash-sess", rw3.RunID())
	if err != nil {
		t.Fatalf("ListEvents Run 3: %v", err)
	}
	if len(evs3) != 2 || evs3[0].Request == nil {
		t.Fatalf("unexpected Run 3 events: %+v", evs3)
	}
	if len(evs3[0].Request.Messages) != 4 {
		t.Fatalf("Run 3 request messages = %d, want 4; got %+v", len(evs3[0].Request.Messages), evs3[0].Request.Messages)
	}
	for i, m := range evs3[0].Request.Messages {
		if len(m.ToolCalls()) > 0 {
			t.Errorf("Run 3 request message[%d] resurrected orphaned tool call: %+v", i, m)
		}
	}

	// Run 1's ListEvents must still losslessly reconstruct its EventModelResponse (orphaned row kept).
	evs1Again, err := st.ListEvents(ctx, "crash-sess", rw.RunID())
	if err != nil {
		t.Fatalf("ListEvents Run 1 again: %v", err)
	}
	if len(evs1Again) != 6 || evs1Again[2].Response == nil || len(evs1Again[2].Response.Message.ToolCalls()) != 2 {
		t.Errorf("Run 1 ListEvents lost orphaned tool-call response: %+v", evs1Again)
	}
}

func TestUnsupportedSchemaVersion(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "future.db")
	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if _, err := st.db.Exec("PRAGMA user_version = 99"); err != nil {
		t.Fatalf("set future user_version: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	_, err = Open(dbPath)
	if !errors.Is(err, store.ErrUnsupportedSchema) {
		t.Fatalf("Open future schema err = %v, want ErrUnsupportedSchema", err)
	}

	// Sanity check raw DB wasn't corrupted.
	raw, err := sql.Open("sqlite3", dbPath)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer func() { _ = raw.Close() }()
	var ver int
	if err := raw.QueryRow("PRAGMA user_version").Scan(&ver); err != nil {
		t.Fatalf("scan user_version: %v", err)
	}
	if ver != 99 {
		t.Errorf("user_version = %d, want 99", ver)
	}
}

func TestRunWriterErrorRetentionNoPanic(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	if _, err := st.CreateSession(ctx, store.Session{ID: "err-sess"}); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	rw, err := st.BeginRun(ctx, "err-sess", store.Run{}, nil)
	if err != nil {
		t.Fatalf("BeginRun: %v", err)
	}

	// Finish first, then Record must not panic and must retain error.
	if err := rw.Finish(ctx, loop.Result{StopReason: loop.StopReasonCompleted}, nil); err != nil {
		t.Fatalf("Finish: %v", err)
	}
	rw.Record(loop.Event{Type: loop.EventRunStarted})
	if rw.Err() == nil {
		t.Fatal("expected rw.Err() after Record on finished RunWriter")
	}
}

func TestConcurrentRaceSafety(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	const workers = 6
	var wg sync.WaitGroup
	errCh := make(chan error, workers)

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			sid := fmt.Sprintf("concurrent-%d", idx)
			if _, err := st.CreateSession(ctx, store.Session{ID: sid, WorkDir: "/w"}); err != nil {
				errCh <- fmt.Errorf("CreateSession %s: %w", sid, err)
				return
			}
			u := provider.NewTextMessage(provider.RoleUser, fmt.Sprintf("hello %d", idx))
			rw, err := st.BeginRun(ctx, sid, store.Run{Model: "m"}, []provider.Message{u})
			if err != nil {
				errCh <- fmt.Errorf("BeginRun %s: %w", sid, err)
				return
			}
			req := provider.Request{Model: "m", Messages: []provider.Message{u}}
			rw.Record(loop.Event{Type: loop.EventRunStarted, Step: 0})
			rw.Record(loop.Event{Type: loop.EventModelRequest, Step: 1, Request: &req})
			rw.Record(loop.Event{
				Type: loop.EventModelResponse,
				Step: 1,
				Response: &provider.Response{
					Model:      "m",
					StopReason: provider.StopReasonEndTurn,
					Message:    provider.NewTextMessage(provider.RoleAssistant, fmt.Sprintf("reply %d", idx)),
				},
			})
			if err := rw.Finish(ctx, loop.Result{Steps: 1, StopReason: loop.StopReasonCompleted}, nil); err != nil {
				errCh <- fmt.Errorf("Finish %s: %w", sid, err)
				return
			}
			if _, err := st.LoadHistory(ctx, sid); err != nil {
				errCh <- fmt.Errorf("LoadHistory %s: %w", sid, err)
				return
			}
			if _, err := st.ListEvents(ctx, sid, rw.RunID()); err != nil {
				errCh <- fmt.Errorf("ListEvents %s: %w", sid, err)
				return
			}
			if _, err := st.ListSessions(ctx, store.ListOptions{}); err != nil {
				errCh <- fmt.Errorf("ListSessions %s: %w", sid, err)
				return
			}
		}(i)
	}

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}
}

func TestImportSessionDeduplicatesMessagesAndLinksParentID(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	var buf bytes.Buffer
	t0 := time.Date(2026, 12, 25, 14, 0, 0, 0, time.UTC)

	u1 := provider.NewTextMessage(provider.RoleUser, "turn 1")
	a1 := provider.NewTextMessage(provider.RoleAssistant, "reply 1")
	u2 := provider.NewTextMessage(provider.RoleUser, "turn 2")
	a2 := provider.NewTextMessage(provider.RoleAssistant, "reply 2")

	w1, err := trace.NewWriter(&buf, "r1")
	if err != nil {
		t.Fatalf("NewWriter r1: %v", err)
	}
	w1.Record(loop.Event{
		Type:      loop.EventModelRequest,
		Step:      1,
		Timestamp: t0,
		Request:   &provider.Request{Model: "m", Messages: []provider.Message{u1}},
	})
	w1.Record(loop.Event{
		Type:      loop.EventModelResponse,
		Step:      1,
		Timestamp: t0.Add(time.Second),
		Response:  &provider.Response{Model: "m", StopReason: provider.StopReasonEndTurn, Message: a1},
	})
	w1.Record(loop.Event{
		Type:       loop.EventRunCompleted,
		Step:       1,
		Timestamp:  t0.Add(2 * time.Second),
		StopReason: loop.StopReasonCompleted,
	})
	if err := w1.Close(); err != nil {
		t.Fatalf("close w1: %v", err)
	}

	w2, err := trace.NewWriter(&buf, "r2")
	if err != nil {
		t.Fatalf("NewWriter r2: %v", err)
	}
	w2.Record(loop.Event{
		Type:      loop.EventModelRequest,
		Step:      1,
		Timestamp: t0.Add(5 * time.Second),
		Request:   &provider.Request{Model: "m", Messages: []provider.Message{u1, a1, u2}},
	})
	w2.Record(loop.Event{
		Type:      loop.EventModelResponse,
		Step:      1,
		Timestamp: t0.Add(6 * time.Second),
		Response:  &provider.Response{Model: "m", StopReason: provider.StopReasonEndTurn, Message: a2},
	})
	w2.Record(loop.Event{
		Type:       loop.EventRunCompleted,
		Step:       1,
		Timestamp:  t0.Add(7 * time.Second),
		StopReason: loop.StopReasonCompleted,
	})
	if err := w2.Close(); err != nil {
		t.Fatalf("close w2: %v", err)
	}

	if _, err := store.ImportJSONL(ctx, st, "dedup-sess", bytes.NewReader(buf.Bytes())); err != nil {
		t.Fatalf("ImportJSONL: %v", err)
	}

	rows, err := st.db.QueryContext(ctx,
		`SELECT id, parent_id, seq, role FROM messages WHERE session_id = ? ORDER BY seq ASC`,
		"dedup-sess",
	)
	if err != nil {
		t.Fatalf("query messages: %v", err)
	}
	defer func() { _ = rows.Close() }()

	type rowInfo struct {
		id       int64
		parentID sql.NullInt64
		seq      int
		role     string
	}
	var got []rowInfo
	for rows.Next() {
		var r rowInfo
		if err := rows.Scan(&r.id, &r.parentID, &r.seq, &r.role); err != nil {
			t.Fatalf("scan message: %v", err)
		}
		got = append(got, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows.Err: %v", err)
	}

	// Must have exactly 4 deduplicated canonical messages (u1, a1, u2, a2).
	if len(got) != 4 {
		t.Fatalf("len(messages) = %d, want 4; got %+v", len(got), got)
	}
	if got[0].parentID.Valid {
		t.Errorf("first message parent_id = %v, want NULL", got[0].parentID)
	}
	for i := 1; i < len(got); i++ {
		if !got[i].parentID.Valid || got[i].parentID.Int64 != got[i-1].id {
			t.Errorf("message[%d] parent_id = %v, want %d", i, got[i].parentID, got[i-1].id)
		}
	}
}

func TestUpdateSession(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	t0 := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	if _, err := st.CreateSession(ctx, store.Session{
		ID:        "upd-1",
		Title:     "Initial Title",
		WorkDir:   "/work/repo",
		Model:     "gemini-initial",
		CreatedAt: t0,
		UpdatedAt: t0,
	}); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	// Add a run so we verify RunCount is preserved across updates.
	rw, err := st.BeginRun(ctx, "upd-1", store.Run{ID: "run-1", Model: "gemini-initial"}, []provider.Message{
		provider.NewTextMessage(provider.RoleUser, "hello"),
	})
	if err != nil {
		t.Fatalf("BeginRun: %v", err)
	}
	if err := rw.Finish(ctx, loop.Result{Steps: 1, StopReason: loop.StopReasonCompleted}, nil); err != nil {
		t.Fatalf("Finish: %v", err)
	}

	// Reset updated_at to an older timestamp so we deterministically verify refresh.
	oldUpdated := t0.Add(time.Minute)
	if _, err := st.db.ExecContext(ctx, `UPDATE sessions SET updated_at = ? WHERE id = ?`, formatTime(oldUpdated), "upd-1"); err != nil {
		t.Fatalf("reset updated_at: %v", err)
	}

	// Partial update: Title only.
	newTitle := "Renamed Title"
	updated, err := st.UpdateSession(ctx, "upd-1", store.SessionPatch{Title: &newTitle})
	if err != nil {
		t.Fatalf("UpdateSession(title): %v", err)
	}
	if updated.Title != "Renamed Title" {
		t.Errorf("Title = %q, want %q", updated.Title, "Renamed Title")
	}
	if updated.Model != "gemini-initial" {
		t.Errorf("Model = %q, want %q (unchanged)", updated.Model, "gemini-initial")
	}
	if updated.WorkDir != "/work/repo" {
		t.Errorf("WorkDir = %q, want %q", updated.WorkDir, "/work/repo")
	}
	if updated.RunCount != 1 {
		t.Errorf("RunCount = %d, want 1", updated.RunCount)
	}
	if !updated.CreatedAt.Equal(t0) {
		t.Errorf("CreatedAt = %v, want %v", updated.CreatedAt, t0)
	}
	if !updated.UpdatedAt.After(oldUpdated) {
		t.Errorf("UpdatedAt = %v, want after %v", updated.UpdatedAt, oldUpdated)
	}

	// Partial update: Model only.
	newModel := "gemini-2.5-pro"
	updated, err = st.UpdateSession(ctx, "upd-1", store.SessionPatch{Model: &newModel})
	if err != nil {
		t.Fatalf("UpdateSession(model): %v", err)
	}
	if updated.Title != "Renamed Title" || updated.Model != "gemini-2.5-pro" || updated.RunCount != 1 {
		t.Errorf("unexpected session after model patch: %+v", updated)
	}

	// Explicit empty string clears Title and Model.
	empty := ""
	cleared, err := st.UpdateSession(ctx, "upd-1", store.SessionPatch{Title: &empty, Model: &empty})
	if err != nil {
		t.Fatalf("UpdateSession(clear): %v", err)
	}
	if cleared.Title != "" || cleared.Model != "" {
		t.Errorf("expected empty Title and Model after clear, got Title=%q Model=%q", cleared.Title, cleared.Model)
	}
	if cleared.RunCount != 1 {
		t.Errorf("RunCount = %d, want 1", cleared.RunCount)
	}

	// Non-existent session returns ErrSessionNotFound.
	if _, err := st.UpdateSession(ctx, "missing", store.SessionPatch{Title: &newTitle}); !errors.Is(err, store.ErrSessionNotFound) {
		t.Errorf("UpdateSession(missing) err = %v, want ErrSessionNotFound", err)
	}
}

func TestGetRun(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	if _, err := st.CreateSession(ctx, store.Session{ID: "sess-a", Model: "gemini-test"}); err != nil {
		t.Fatalf("CreateSession sess-a: %v", err)
	}
	if _, err := st.CreateSession(ctx, store.Session{ID: "sess-b", Model: "gemini-test"}); err != nil {
		t.Fatalf("CreateSession sess-b: %v", err)
	}

	rw, err := st.BeginRun(ctx, "sess-a", store.Run{
		ID:           "run-a1",
		Model:        "gemini-test",
		SystemPrompt: "be concise",
	}, []provider.Message{
		provider.NewTextMessage(provider.RoleUser, "hi"),
	})
	if err != nil {
		t.Fatalf("BeginRun: %v", err)
	}
	if err := rw.Finish(ctx, loop.Result{
		Steps:      2,
		StopReason: loop.StopReasonCompleted,
		Usage:      provider.Usage{InputTokens: 10, OutputTokens: 5, TotalTokens: 15},
	}, nil); err != nil {
		t.Fatalf("Finish: %v", err)
	}

	// Found.
	got, err := st.GetRun(ctx, "sess-a", "run-a1")
	if err != nil {
		t.Fatalf("GetRun(sess-a, run-a1): %v", err)
	}
	if got.ID != "run-a1" || got.SessionID != "sess-a" || got.Model != "gemini-test" || got.SystemPrompt != "be concise" {
		t.Errorf("unexpected run metadata: %+v", got)
	}
	if got.Steps != 2 || got.StopReason != loop.StopReasonCompleted || got.Usage.TotalTokens != 15 || got.FinishedAt == nil {
		t.Errorf("unexpected run outcome fields: %+v", got)
	}

	// Missing session -> ErrSessionNotFound.
	if _, err := st.GetRun(ctx, "missing-sess", "run-a1"); !errors.Is(err, store.ErrSessionNotFound) {
		t.Errorf("GetRun(missing-sess) err = %v, want ErrSessionNotFound", err)
	}

	// Missing run on existing session -> ErrRunNotFound.
	if _, err := st.GetRun(ctx, "sess-a", "missing-run"); !errors.Is(err, store.ErrRunNotFound) {
		t.Errorf("GetRun(missing-run) err = %v, want ErrRunNotFound", err)
	}

	// Run belonging to another session -> ErrRunNotFound.
	if _, err := st.GetRun(ctx, "sess-b", "run-a1"); !errors.Is(err, store.ErrRunNotFound) {
		t.Errorf("GetRun(wrong-session) err = %v, want ErrRunNotFound", err)
	}
}
