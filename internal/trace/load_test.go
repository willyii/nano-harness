package trace

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/WillYii/nano-harness/internal/loop"
	"github.com/WillYii/nano-harness/internal/provider"
)

func writeEvents(t *testing.T, buf *bytes.Buffer, runID string, events ...loop.Event) {
	t.Helper()
	w, err := NewWriter(buf, runID)
	if err != nil {
		t.Fatalf("NewWriter(%q): %v", runID, err)
	}
	for _, ev := range events {
		w.Record(ev)
	}
	if err := w.Err(); err != nil {
		t.Fatalf("Writer.Err: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Writer.Close: %v", err)
	}
}

func TestLoadHistoryValidationAndMissingOrEmptyFiles(t *testing.T) {
	if _, err := LoadHistory(""); err == nil {
		t.Fatal("expected error for empty path")
	}
	if _, err := LoadHistoryFromReader(nil); err == nil {
		t.Fatal("expected error for nil reader")
	}

	// Missing file -> (nil, nil).
	missing := filepath.Join(t.TempDir(), "does-not-exist.jsonl")
	msgs, err := LoadHistory(missing)
	if err != nil {
		t.Fatalf("LoadHistory(missing) error = %v, want nil", err)
	}
	if msgs != nil {
		t.Fatalf("LoadHistory(missing) = %+v, want nil", msgs)
	}

	// Empty file -> (nil, nil).
	emptyPath := filepath.Join(t.TempDir(), "empty.jsonl")
	if err := os.WriteFile(emptyPath, []byte("\n  \n\t\n"), 0o600); err != nil {
		t.Fatalf("write empty file: %v", err)
	}
	msgs, err = LoadHistory(emptyPath)
	if err != nil {
		t.Fatalf("LoadHistory(empty) error = %v, want nil", err)
	}
	if msgs != nil {
		t.Fatalf("LoadHistory(empty) = %+v, want nil", msgs)
	}

	// File with no model_request -> (nil, nil).
	var buf bytes.Buffer
	writeEvents(t, &buf, "run-1",
		loop.Event{Type: loop.EventRunStarted, Step: 0, Timestamp: time.Now()},
		loop.Event{Type: loop.EventRunCompleted, Step: 0, StopReason: loop.StopReasonCanceled, Timestamp: time.Now()},
	)
	msgs, err = LoadHistoryFromReader(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatalf("LoadHistoryFromReader(no model_request) error = %v, want nil", err)
	}
	if msgs != nil {
		t.Fatalf("LoadHistoryFromReader(no model_request) = %+v, want nil", msgs)
	}
}

func TestLoadHistorySingleRunCompletedTurnAndThoughts(t *testing.T) {
	var buf bytes.Buffer
	sig := []byte{0x0a, 0x0b, 0xfe, 0xff}
	userMsg := provider.NewTextMessage(provider.RoleUser, "Remember MANGO.")
	assistantMsg := provider.Message{
		Role: provider.RoleAssistant,
		Parts: []provider.Part{
			{Kind: provider.PartThought, Text: "Storing the code word.", ThoughtSignature: sig},
			{Kind: provider.PartText, Text: "Got it: MANGO."},
		},
	}

	writeEvents(t, &buf, "run-1",
		loop.Event{Type: loop.EventRunStarted, Step: 0},
		loop.Event{Type: loop.EventTurnStarted, Step: 1},
		loop.Event{
			Type:    loop.EventModelRequest,
			Step:    1,
			Request: &provider.Request{Messages: []provider.Message{userMsg}},
		},
		loop.Event{
			Type:     loop.EventModelResponse,
			Step:     1,
			Response: &provider.Response{Message: assistantMsg, StopReason: provider.StopReasonEndTurn},
		},
		loop.Event{Type: loop.EventRunCompleted, Step: 1, StopReason: loop.StopReasonCompleted},
	)

	got, err := LoadHistoryFromReader(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatalf("LoadHistoryFromReader: %v", err)
	}
	want := []provider.Message{userMsg, assistantMsg}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("history mismatch:\ngot:  %+v\nwant: %+v", got, want)
	}

	// Verify ThoughtSignature bytes are preserved verbatim.
	if !bytes.Equal(got[1].Parts[0].ThoughtSignature, sig) {
		t.Fatalf("ThoughtSignature = %x, want %x", got[1].Parts[0].ThoughtSignature, sig)
	}
}

func TestLoadHistoryMultiRunAccumulation(t *testing.T) {
	sessionPath := filepath.Join(t.TempDir(), "session.jsonl")

	m1 := provider.NewTextMessage(provider.RoleUser, "Remember MANGO.")
	m2 := provider.NewTextMessage(provider.RoleAssistant, "Okay.")
	m3 := provider.NewTextMessage(provider.RoleUser, "What was the code word?")
	m4 := provider.NewTextMessage(provider.RoleAssistant, "MANGO.")

	var buf bytes.Buffer
	writeEvents(t, &buf, "run-1",
		loop.Event{Type: loop.EventModelRequest, Step: 1, Request: &provider.Request{Messages: []provider.Message{m1}}},
		loop.Event{Type: loop.EventModelResponse, Step: 1, Response: &provider.Response{Message: m2, StopReason: provider.StopReasonEndTurn}},
		loop.Event{Type: loop.EventRunCompleted, Step: 1, StopReason: loop.StopReasonCompleted},
	)
	writeEvents(t, &buf, "run-2",
		loop.Event{Type: loop.EventModelRequest, Step: 1, Request: &provider.Request{Messages: []provider.Message{m1, m2, m3}}},
		loop.Event{Type: loop.EventModelResponse, Step: 1, Response: &provider.Response{Message: m4, StopReason: provider.StopReasonEndTurn}},
		loop.Event{Type: loop.EventRunCompleted, Step: 1, StopReason: loop.StopReasonCompleted},
	)

	if err := os.WriteFile(sessionPath, buf.Bytes(), 0o600); err != nil {
		t.Fatalf("write session file: %v", err)
	}

	got, err := LoadHistory(sessionPath)
	if err != nil {
		t.Fatalf("LoadHistory: %v", err)
	}
	want := []provider.Message{m1, m2, m3, m4}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("multi-run history mismatch:\ngot:  %+v\nwant: %+v", got, want)
	}
}

func TestLoadHistoryMaxStepsEndingInRoleTool(t *testing.T) {
	var buf bytes.Buffer
	userMsg := provider.NewTextMessage(provider.RoleUser, "Inspect files")
	call1 := provider.ToolCall{ID: "c1", Name: "list_dir", Args: map[string]any{"path": "."}}
	call2 := provider.ToolCall{ID: "c2", Name: "read_file", Args: map[string]any{"path": "go.mod"}}
	assistantCallMsg := provider.Message{
		Role: provider.RoleAssistant,
		Parts: []provider.Part{
			{Kind: provider.PartThought, Text: "Check dir and go.mod", ThoughtSignature: []byte{0x42}},
			{Kind: provider.PartToolCall, ToolCall: &call1},
			{Kind: provider.PartToolCall, ToolCall: &call2},
		},
	}
	res1 := provider.ToolResult{CallID: "c1", Name: "list_dir", Content: map[string]any{"entries": []any{"go.mod"}}}
	res2 := provider.ToolResult{CallID: "c2", Name: "read_file", Content: map[string]any{"content": "module example"}}

	writeEvents(t, &buf, "run-1",
		loop.Event{Type: loop.EventModelRequest, Step: 1, Request: &provider.Request{Messages: []provider.Message{userMsg}}},
		loop.Event{Type: loop.EventModelResponse, Step: 1, Response: &provider.Response{Message: assistantCallMsg, StopReason: provider.StopReasonToolCalls}},
		loop.Event{Type: loop.EventToolCallStart, Step: 1, ToolCall: &call1},
		loop.Event{Type: loop.EventToolCallResult, Step: 1, ToolResult: &res1},
		loop.Event{Type: loop.EventToolCallStart, Step: 1, ToolCall: &call2},
		loop.Event{Type: loop.EventToolCallResult, Step: 1, ToolResult: &res2},
		loop.Event{Type: loop.EventRunCompleted, Step: 1, StopReason: loop.StopReasonMaxSteps, Err: loop.ErrMaxStepsReached},
	)

	got, err := LoadHistoryFromReader(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatalf("LoadHistoryFromReader: %v", err)
	}
	want := []provider.Message{
		userMsg,
		assistantCallMsg,
		provider.NewToolResultMessage(res1, res2),
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("max_steps history mismatch:\ngot:  %+v\nwant: %+v", got, want)
	}
	if got[len(got)-1].Role != provider.RoleTool {
		t.Fatalf("last role = %q, want %q", got[len(got)-1].Role, provider.RoleTool)
	}
}

func TestLoadHistoryCrashMidToolRollback(t *testing.T) {
	var buf bytes.Buffer
	userMsg := provider.NewTextMessage(provider.RoleUser, "Run two tools")
	call1 := provider.ToolCall{ID: "c1", Name: "list_dir", Args: map[string]any{"path": "."}}
	call2 := provider.ToolCall{ID: "c2", Name: "bash", Args: map[string]any{"command": "sleep 60"}}
	assistantCallMsg := provider.Message{
		Role: provider.RoleAssistant,
		Parts: []provider.Part{
			{Kind: provider.PartToolCall, ToolCall: &call1},
			{Kind: provider.PartToolCall, ToolCall: &call2},
		},
	}
	res1 := provider.ToolResult{CallID: "c1", Name: "list_dir", Content: map[string]any{"entries": []any{"a.go"}}}

	// Crash occurred after res1 but before res2 was recorded.
	writeEvents(t, &buf, "run-crash",
		loop.Event{Type: loop.EventModelRequest, Step: 1, Request: &provider.Request{Messages: []provider.Message{userMsg}}},
		loop.Event{Type: loop.EventModelResponse, Step: 1, Response: &provider.Response{Message: assistantCallMsg, StopReason: provider.StopReasonToolCalls}},
		loop.Event{Type: loop.EventToolCallStart, Step: 1, ToolCall: &call1},
		loop.Event{Type: loop.EventToolCallResult, Step: 1, ToolResult: &res1},
		loop.Event{Type: loop.EventToolCallStart, Step: 1, ToolCall: &call2},
	)

	got, err := LoadHistoryFromReader(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatalf("LoadHistoryFromReader: %v", err)
	}
	want := []provider.Message{userMsg}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("rollback history mismatch:\ngot:  %+v\nwant: %+v", got, want)
	}
}

func TestLoadHistoryFailedModelRequestRecovery(t *testing.T) {
	var buf bytes.Buffer
	m1 := provider.NewTextMessage(provider.RoleUser, "First")
	m2 := provider.NewTextMessage(provider.RoleAssistant, "Reply 1")
	m3 := provider.NewTextMessage(provider.RoleUser, "Second")

	writeEvents(t, &buf, "run-1",
		loop.Event{Type: loop.EventModelRequest, Step: 1, Request: &provider.Request{Messages: []provider.Message{m1}}},
		loop.Event{Type: loop.EventModelResponse, Step: 1, Response: &provider.Response{Message: m2, StopReason: provider.StopReasonEndTurn}},
		loop.Event{Type: loop.EventRunCompleted, Step: 1, StopReason: loop.StopReasonCompleted},
	)
	writeEvents(t, &buf, "run-2",
		loop.Event{Type: loop.EventModelRequest, Step: 1, Request: &provider.Request{Messages: []provider.Message{m1, m2, m3}}},
		loop.Event{Type: loop.EventRunCompleted, Step: 1, StopReason: loop.StopReasonError, Err: errors.New("upstream 503")},
	)

	got, err := LoadHistoryFromReader(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatalf("LoadHistoryFromReader: %v", err)
	}
	want := []provider.Message{m1, m2, m3}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("failed model_request history mismatch:\ngot:  %+v\nwant: %+v", got, want)
	}
}

func TestLoadHistoryLargeLineOver128KiB(t *testing.T) {
	var buf bytes.Buffer
	largeText := strings.Repeat("x", 200*1024) // 200 KiB > 64 KiB bufio.Scanner default limit
	userMsg := provider.NewTextMessage(provider.RoleUser, largeText)
	assistantMsg := provider.NewTextMessage(provider.RoleAssistant, "processed large payload")

	writeEvents(t, &buf, "run-large",
		loop.Event{Type: loop.EventModelRequest, Step: 1, Request: &provider.Request{Messages: []provider.Message{userMsg}}},
		loop.Event{Type: loop.EventModelResponse, Step: 1, Response: &provider.Response{Message: assistantMsg, StopReason: provider.StopReasonEndTurn}},
	)

	got, err := LoadHistoryFromReader(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatalf("LoadHistoryFromReader(large line): %v", err)
	}
	if len(got) != 2 || got[0].Text() != largeText || got[1].Text() != "processed large payload" {
		t.Fatalf("large line round-trip failed: len=%d, got[0] len=%d", len(got), len(got[0].Text()))
	}
}

func TestLoadHistoryInvalidJSONLineError(t *testing.T) {
	var buf bytes.Buffer
	writeEvents(t, &buf, "run-1",
		loop.Event{Type: loop.EventRunStarted, Step: 0},
	)
	buf.WriteString("\n")
	buf.WriteString("{not valid json\n")

	_, err := LoadHistoryFromReader(bytes.NewReader(buf.Bytes()))
	if err == nil {
		t.Fatal("expected error for invalid JSON line")
	}
	if !strings.Contains(err.Error(), "line 3") {
		t.Errorf("error = %q, want line number 3", err.Error())
	}
}

func TestLoadHistoryUnsupportedSchemaVersion(t *testing.T) {
	input := `{"schema_version":1,"run_id":"r1","seq":1,"timestamp":"2026-12-25T00:00:00Z","step":0,"type":"run_started"}
{"schema_version":99,"run_id":"r1","seq":2,"timestamp":"2026-12-25T00:00:01Z","step":1,"type":"turn_started"}`

	_, err := LoadHistoryFromReader(strings.NewReader(input))
	if err == nil {
		t.Fatal("expected error for unsupported schema_version")
	}
	if !errors.Is(err, ErrUnsupportedSchema) {
		t.Errorf("error = %v, want errors.Is(err, ErrUnsupportedSchema)", err)
	}
	if !strings.Contains(err.Error(), "line 2") {
		t.Errorf("error = %q, want line number 2", err.Error())
	}
}
