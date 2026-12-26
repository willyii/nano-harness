package store_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/WillYii/nano-harness/internal/loop"
	"github.com/WillYii/nano-harness/internal/provider"
	"github.com/WillYii/nano-harness/internal/store"
	"github.com/WillYii/nano-harness/internal/store/sqlite"
	"github.com/WillYii/nano-harness/internal/trace"
)

func openTestSQLiteStore(t *testing.T) *sqlite.Store {
	t.Helper()
	s, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatalf("sqlite.Open(:memory:) failed: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func buildMultiRunJSONL(t *testing.T) []byte {
	t.Helper()

	var buf bytes.Buffer
	temp := float32(0.25)
	tools := []provider.ToolDefinition{
		{
			Name:        "read_file",
			Description: "Read a file from disk",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"path": map[string]any{"type": "string"},
				},
			},
		},
	}

	t0 := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)

	userMsg1 := provider.NewTextMessage(provider.RoleUser, "Inspect go.mod")
	thoughtSig1 := []byte{0x01, 0x02, 0xfe, 0xff, 0x42}
	toolCall1 := provider.ToolCall{
		ID:   "call-1",
		Name: "read_file",
		Args: map[string]any{"path": "go.mod"},
	}
	assistantToolMsg := provider.Message{
		Role: provider.RoleAssistant,
		Parts: []provider.Part{
			{Kind: provider.PartThought, Text: "Let me read go.mod first.", ThoughtSignature: thoughtSig1},
			{Kind: provider.PartToolCall, ToolCall: &toolCall1},
		},
	}
	toolRes1 := provider.ToolResult{
		CallID:  "call-1",
		Name:    "read_file",
		Content: map[string]any{"content": "module github.com/WillYii/nano-harness\n"},
	}
	toolResMsg := provider.NewToolResultMessage(toolRes1)

	thoughtSig2 := []byte("sig-final-step-2")
	assistantFinal1 := provider.Message{
		Role: provider.RoleAssistant,
		Parts: []provider.Part{
			{Kind: provider.PartThought, Text: "I have the module name.", ThoughtSignature: thoughtSig2},
			{Kind: provider.PartText, Text: "The module is github.com/WillYii/nano-harness."},
		},
	}

	// Run 1: two steps with tool call + thought signatures.
	w1, err := trace.NewWriter(&buf, "run-001")
	if err != nil {
		t.Fatalf("trace.NewWriter run-001: %v", err)
	}
	w1.Record(loop.Event{
		Type:      loop.EventModelRequest,
		Step:      1,
		Timestamp: t0,
		Request: &provider.Request{
			Model:        "gemini-test",
			SystemPrompt: "You are a helpful coding assistant.",
			Tools:        tools,
			Temperature:  &temp,
			MaxTokens:    2048,
			Messages:     []provider.Message{userMsg1},
		},
	})
	w1.Record(loop.Event{
		Type:      loop.EventModelResponse,
		Step:      1,
		Timestamp: t0.Add(1 * time.Second),
		Response: &provider.Response{
			Message:    assistantToolMsg,
			StopReason: provider.StopReasonToolCalls,
			Usage:      provider.Usage{InputTokens: 100, OutputTokens: 25, ThoughtTokens: 10, TotalTokens: 135},
			Model:      "gemini-test",
		},
	})
	w1.Record(loop.Event{
		Type:      loop.EventToolCallStart,
		Step:      1,
		Timestamp: t0.Add(2 * time.Second),
		ToolCall:  &toolCall1,
	})
	w1.Record(loop.Event{
		Type:       loop.EventToolCallResult,
		Step:       1,
		Timestamp:  t0.Add(3 * time.Second),
		ToolResult: &toolRes1,
	})
	w1.Record(loop.Event{
		Type:      loop.EventModelRequest,
		Step:      2,
		Timestamp: t0.Add(4 * time.Second),
		Request: &provider.Request{
			Model:        "gemini-test",
			SystemPrompt: "You are a helpful coding assistant.",
			Tools:        tools,
			Temperature:  &temp,
			MaxTokens:    2048,
			Messages:     []provider.Message{userMsg1, assistantToolMsg, toolResMsg},
		},
	})
	w1.Record(loop.Event{
		Type:      loop.EventModelResponse,
		Step:      2,
		Timestamp: t0.Add(5 * time.Second),
		Response: &provider.Response{
			Message:    assistantFinal1,
			StopReason: provider.StopReasonEndTurn,
			Usage:      provider.Usage{InputTokens: 150, OutputTokens: 30, ThoughtTokens: 5, TotalTokens: 185},
			Model:      "gemini-test",
		},
	})
	w1.Record(loop.Event{
		Type:       loop.EventRunCompleted,
		Step:       2,
		Timestamp:  t0.Add(6 * time.Second),
		StopReason: loop.StopReasonCompleted,
	})
	if err := w1.Close(); err != nil {
		t.Fatalf("close w1: %v", err)
	}

	// Run 2: follow-up turn building on Run 1's history.
	userMsg2 := provider.NewTextMessage(provider.RoleUser, "Thanks! Summarize in 3 words.")
	assistantFinal2 := provider.NewTextMessage(provider.RoleAssistant, "Minimal Go harness.")
	w2, err := trace.NewWriter(&buf, "run-002")
	if err != nil {
		t.Fatalf("trace.NewWriter run-002: %v", err)
	}
	w2.Record(loop.Event{
		Type:      loop.EventModelRequest,
		Step:      1,
		Timestamp: t0.Add(10 * time.Second),
		Request: &provider.Request{
			Model:        "gemini-test",
			SystemPrompt: "You are a helpful coding assistant.",
			Tools:        tools,
			Temperature:  &temp,
			MaxTokens:    2048,
			Messages:     []provider.Message{userMsg1, assistantToolMsg, toolResMsg, assistantFinal1, userMsg2},
		},
	})
	w2.Record(loop.Event{
		Type:      loop.EventModelResponse,
		Step:      1,
		Timestamp: t0.Add(11 * time.Second),
		Response: &provider.Response{
			Message:    assistantFinal2,
			StopReason: provider.StopReasonEndTurn,
			Usage:      provider.Usage{InputTokens: 200, OutputTokens: 10, TotalTokens: 210},
			Model:      "gemini-test",
		},
	})
	w2.Record(loop.Event{
		Type:       loop.EventRunCompleted,
		Step:       1,
		Timestamp:  t0.Add(12 * time.Second),
		StopReason: loop.StopReasonCompleted,
	})
	if err := w2.Close(); err != nil {
		t.Fatalf("close w2: %v", err)
	}

	return buf.Bytes()
}

func TestImportExportJSONLRoundTrip(t *testing.T) {
	ctx := context.Background()
	s := openTestSQLiteStore(t)

	originalJSONL := buildMultiRunJSONL(t)

	origHistory, err := trace.LoadHistoryFromReader(bytes.NewReader(originalJSONL))
	if err != nil {
		t.Fatalf("LoadHistoryFromReader(original) failed: %v", err)
	}

	sess, err := store.ImportJSONL(ctx, s, "roundtrip-demo", bytes.NewReader(originalJSONL))
	if err != nil {
		t.Fatalf("ImportJSONL failed: %v", err)
	}
	if sess.ID != "roundtrip-demo" {
		t.Errorf("sess.ID = %q, want %q", sess.ID, "roundtrip-demo")
	}
	if sess.RunCount != 2 {
		t.Errorf("sess.RunCount = %d, want 2", sess.RunCount)
	}
	if sess.Model != "gemini-test" {
		t.Errorf("sess.Model = %q, want %q", sess.Model, "gemini-test")
	}

	runs, err := s.ListRuns(ctx, "roundtrip-demo")
	if err != nil {
		t.Fatalf("ListRuns failed: %v", err)
	}
	if len(runs) != 2 {
		t.Fatalf("len(runs) = %d, want 2", len(runs))
	}
	if runs[0].ID != "run-001" || runs[0].Steps != 2 || runs[0].Usage.TotalTokens != 320 || runs[0].Usage.ThoughtTokens != 15 {
		t.Errorf("unexpected run[0]: %+v", runs[0])
	}
	if runs[1].ID != "run-002" || runs[1].Steps != 1 || runs[1].Usage.TotalTokens != 210 {
		t.Errorf("unexpected run[1]: %+v", runs[1])
	}

	storeHistory, err := s.LoadHistory(ctx, "roundtrip-demo")
	if err != nil {
		t.Fatalf("LoadHistory failed: %v", err)
	}
	if !reflect.DeepEqual(storeHistory, origHistory) {
		t.Fatalf("store.LoadHistory mismatch:\ngot:  %#v\nwant: %#v", storeHistory, origHistory)
	}

	var exported bytes.Buffer
	if err := store.ExportJSONL(ctx, s, "roundtrip-demo", &exported); err != nil {
		t.Fatalf("ExportJSONL failed: %v", err)
	}

	exportedHistory, err := trace.LoadHistoryFromReader(bytes.NewReader(exported.Bytes()))
	if err != nil {
		t.Fatalf("LoadHistoryFromReader(exported) failed: %v", err)
	}
	if !reflect.DeepEqual(exportedHistory, storeHistory) {
		t.Fatalf("exported JSONL history != store.LoadHistory:\ngot:  %#v\nwant: %#v", exportedHistory, storeHistory)
	}

	// Verify ThoughtSignature bytes survived both SQLite and JSONL export verbatim.
	if gotSig := exportedHistory[1].Parts[0].ThoughtSignature; !bytes.Equal(gotSig, []byte{0x01, 0x02, 0xfe, 0xff, 0x42}) {
		t.Errorf("ThoughtSignature[1] = %x, want 0102feff42", gotSig)
	}
	if gotSig := exportedHistory[3].Parts[0].ThoughtSignature; !bytes.Equal(gotSig, []byte("sig-final-step-2")) {
		t.Errorf("ThoughtSignature[3] = %q, want %q", string(gotSig), "sig-final-step-2")
	}

	// Verify every exported line is valid SchemaVersion=1 trace.Record.
	lines := strings.Split(strings.TrimSpace(exported.String()), "\n")
	if len(lines) != 10 {
		t.Fatalf("exported line count = %d, want 10", len(lines))
	}
	for i, line := range lines {
		var rec trace.Record
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("line %d invalid JSON: %v", i+1, err)
		}
		if rec.SchemaVersion != trace.SchemaVersion {
			t.Errorf("line %d schema_version = %d, want %d", i+1, rec.SchemaVersion, trace.SchemaVersion)
		}
	}

	// Importing the same JSONL into the same DB under a second session ID must succeed
	// (remapping colliding run_ids cleanly).
	sess2, err := store.ImportJSONL(ctx, s, "roundtrip-copy", bytes.NewReader(exported.Bytes()))
	if err != nil {
		t.Fatalf("second ImportJSONL under new ID failed: %v", err)
	}
	if sess2.RunCount != 2 {
		t.Errorf("sess2.RunCount = %d, want 2", sess2.RunCount)
	}
	copyHistory, err := s.LoadHistory(ctx, "roundtrip-copy")
	if err != nil {
		t.Fatalf("LoadHistory(roundtrip-copy) failed: %v", err)
	}
	if !reflect.DeepEqual(copyHistory, storeHistory) {
		t.Fatalf("copyHistory != storeHistory")
	}
}

func TestImportJSONLLargeLineExceedsScannerLimit(t *testing.T) {
	ctx := context.Background()
	s := openTestSQLiteStore(t)

	largeText := strings.Repeat("x", 128*1024) // > 64 KiB bufio.Scanner default limit
	var buf bytes.Buffer
	w, err := trace.NewWriter(&buf, "run-large")
	if err != nil {
		t.Fatalf("trace.NewWriter: %v", err)
	}
	w.Record(loop.Event{
		Type:      loop.EventModelRequest,
		Step:      1,
		Timestamp: time.Now().UTC(),
		Request: &provider.Request{
			Model:    "gemini-test",
			Messages: []provider.Message{provider.NewTextMessage(provider.RoleUser, largeText)},
		},
	})
	w.Record(loop.Event{
		Type:      loop.EventModelResponse,
		Step:      1,
		Timestamp: time.Now().UTC(),
		Response: &provider.Response{
			Message:    provider.NewTextMessage(provider.RoleAssistant, "ok"),
			StopReason: provider.StopReasonEndTurn,
		},
	})
	if err := w.Close(); err != nil {
		t.Fatalf("close writer: %v", err)
	}

	if _, err := store.ImportJSONL(ctx, s, "large-line", bytes.NewReader(buf.Bytes())); err != nil {
		t.Fatalf("ImportJSONL on >64KiB line failed: %v", err)
	}
	history, err := s.LoadHistory(ctx, "large-line")
	if err != nil {
		t.Fatalf("LoadHistory failed: %v", err)
	}
	if len(history) != 2 || history[0].Text() != largeText {
		t.Fatalf("large message content did not survive import (len=%d)", len(history[0].Text()))
	}
}

func TestImportJSONLErrorCases(t *testing.T) {
	ctx := context.Background()

	t.Run("malformed JSON fails fast with line number and commits nothing", func(t *testing.T) {
		s := openTestSQLiteStore(t)
		validLine := `{"schema_version":1,"run_id":"r1","seq":1,"timestamp":"2026-12-25T10:00:00Z","step":1,"type":"run_completed","stop_reason":"completed"}`
		input := validLine + "\n{not valid json\n"

		_, err := store.ImportJSONL(ctx, s, "bad-json", strings.NewReader(input))
		if err == nil {
			t.Fatal("expected error for malformed JSON, got nil")
		}
		if !strings.Contains(err.Error(), "line 2") {
			t.Errorf("error %q should mention line 2", err.Error())
		}
		if _, getErr := s.GetSession(ctx, "bad-json"); !errors.Is(getErr, store.ErrSessionNotFound) {
			t.Errorf("session should not exist after failed import; GetSession err = %v", getErr)
		}
	})

	t.Run("unsupported schema_version returns trace.ErrUnsupportedSchema with line number", func(t *testing.T) {
		s := openTestSQLiteStore(t)
		input := `{"schema_version":99,"run_id":"r1","seq":1,"timestamp":"2026-12-25T10:00:00Z","step":1,"type":"run_completed"}` + "\n"

		_, err := store.ImportJSONL(ctx, s, "bad-schema", strings.NewReader(input))
		if !errors.Is(err, trace.ErrUnsupportedSchema) {
			t.Fatalf("expected trace.ErrUnsupportedSchema, got %v", err)
		}
		if !strings.Contains(err.Error(), "line 1") {
			t.Errorf("error %q should mention line 1", err.Error())
		}
		if _, getErr := s.GetSession(ctx, "bad-schema"); !errors.Is(getErr, store.ErrSessionNotFound) {
			t.Errorf("session should not exist after failed import; GetSession err = %v", getErr)
		}
	})

	t.Run("existing session ID returns store.ErrSessionExists without overwriting", func(t *testing.T) {
		s := openTestSQLiteStore(t)
		if _, err := s.CreateSession(ctx, store.Session{ID: "existing", Title: "original"}); err != nil {
			t.Fatalf("CreateSession: %v", err)
		}

		input := `{"schema_version":1,"run_id":"r1","seq":1,"timestamp":"2026-12-25T10:00:00Z","step":1,"type":"run_completed"}` + "\n"
		_, err := store.ImportJSONL(ctx, s, "existing", strings.NewReader(input))
		if !errors.Is(err, store.ErrSessionExists) {
			t.Fatalf("expected store.ErrSessionExists, got %v", err)
		}
		got, err := s.GetSession(ctx, "existing")
		if err != nil {
			t.Fatalf("GetSession: %v", err)
		}
		if got.Title != "original" || got.RunCount != 0 {
			t.Errorf("existing session was modified: %+v", got)
		}
	})

	t.Run("ExportJSONL on missing session returns store.ErrSessionNotFound", func(t *testing.T) {
		s := openTestSQLiteStore(t)
		var out bytes.Buffer
		err := store.ExportJSONL(ctx, s, "does-not-exist", &out)
		if !errors.Is(err, store.ErrSessionNotFound) {
			t.Fatalf("expected store.ErrSessionNotFound, got %v", err)
		}
		if out.Len() != 0 {
			t.Errorf("expected empty output, got %q", out.String())
		}
	})
}

func TestImportJSONLIncompleteToolCallRollbackMatchesTraceLoader(t *testing.T) {
	ctx := context.Background()
	s := openTestSQLiteStore(t)

	var buf bytes.Buffer
	w, err := trace.NewWriter(&buf, "run-crash")
	if err != nil {
		t.Fatalf("trace.NewWriter: %v", err)
	}
	userMsg := provider.NewTextMessage(provider.RoleUser, "Run bash")
	tc := provider.ToolCall{ID: "c1", Name: "bash", Args: map[string]any{"command": "echo hi"}}
	assistantCall := provider.Message{
		Role:  provider.RoleAssistant,
		Parts: []provider.Part{{Kind: provider.PartToolCall, ToolCall: &tc}},
	}
	w.Record(loop.Event{
		Type:      loop.EventModelRequest,
		Step:      1,
		Timestamp: time.Now().UTC(),
		Request:   &provider.Request{Model: "gemini-test", Messages: []provider.Message{userMsg}},
	})
	w.Record(loop.Event{
		Type:      loop.EventModelResponse,
		Step:      1,
		Timestamp: time.Now().UTC(),
		Response:  &provider.Response{Message: assistantCall, StopReason: provider.StopReasonToolCalls},
	})
	// Crash before tool_call_result is recorded.
	if err := w.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	if _, err := store.ImportJSONL(ctx, s, "crashed", bytes.NewReader(buf.Bytes())); err != nil {
		t.Fatalf("ImportJSONL: %v", err)
	}
	storeHist, err := s.LoadHistory(ctx, "crashed")
	if err != nil {
		t.Fatalf("LoadHistory: %v", err)
	}
	traceHist, err := trace.LoadHistoryFromReader(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatalf("LoadHistoryFromReader: %v", err)
	}
	if !reflect.DeepEqual(storeHist, traceHist) {
		t.Fatalf("crashed history mismatch:\nstore: %#v\ntrace: %#v", storeHist, traceHist)
	}
}
