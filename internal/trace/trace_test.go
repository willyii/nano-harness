package trace

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/WillYii/nano-harness/internal/loop"
	"github.com/WillYii/nano-harness/internal/provider"
)

func decodeJSONL(t *testing.T, data []byte) []Record {
	t.Helper()
	var records []Record
	scanner := bufio.NewScanner(bytes.NewReader(data))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var rec Record
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("unmarshal JSONL line %q: %v", line, err)
		}
		records = append(records, rec)
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("scan JSONL: %v", err)
	}
	return records
}

func TestNewWriterValidationAndAutoRunID(t *testing.T) {
	if _, err := NewWriter(nil, ""); err == nil {
		t.Fatal("expected error for nil writer")
	}
	if _, err := OpenFile("", ""); err == nil {
		t.Fatal("expected error for empty path")
	}

	var buf bytes.Buffer
	w, err := NewWriter(&buf, "")
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	w.Record(loop.Event{
		Type:      loop.EventRunStarted,
		Step:      0,
		Timestamp: time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC),
	})
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := w.Err(); err != nil {
		t.Fatalf("Err: %v", err)
	}

	records := decodeJSONL(t, buf.Bytes())
	if len(records) != 1 {
		t.Fatalf("got %d records, want 1", len(records))
	}
	if len(records[0].RunID) != 16 {
		t.Fatalf("auto-generated run_id %q has len %d, want 16", records[0].RunID, len(records[0].RunID))
	}
}

func TestWriterJSONLRoundTripAndSchemaFields(t *testing.T) {
	var buf bytes.Buffer
	w, err := NewWriter(&buf, "run-abc")
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}

	// Verify Writer.Record satisfies loop.EventHandler.
	var handler loop.EventHandler = w.Record

	ts := time.Date(2026, 12, 24, 15, 30, 0, 0, time.UTC)
	sig := []byte{0x01, 0x02, 0xfe, 0xff}
	req := &provider.Request{
		Model:        "gemini-2.5-flash",
		SystemPrompt: "Be helpful.",
		Messages:     []provider.Message{provider.NewTextMessage(provider.RoleUser, "hi")},
		Tools:        []provider.ToolDefinition{{Name: "list_dir", Description: "List files"}},
	}
	resp := &provider.Response{
		Message: provider.Message{
			Role: provider.RoleAssistant,
			Parts: []provider.Part{
				{Kind: provider.PartThought, Text: "thinking...", ThoughtSignature: sig},
				{Kind: provider.PartToolCall, ToolCall: &provider.ToolCall{ID: "c1", Name: "list_dir", Args: map[string]any{"path": "."}}},
			},
		},
		StopReason: provider.StopReasonToolCalls,
		Usage:      provider.Usage{InputTokens: 10, OutputTokens: 5, ThoughtTokens: 3, TotalTokens: 18},
		Model:      "gemini-2.5-flash",
	}
	tc := &provider.ToolCall{ID: "c1", Name: "list_dir", Args: map[string]any{"path": "."}}
	tr := &provider.ToolResult{CallID: "c1", Name: "list_dir", Content: map[string]any{"entries": []any{"a.go"}}}

	events := []loop.Event{
		{Type: loop.EventRunStarted, Step: 0, Timestamp: ts},
		{Type: loop.EventTurnStarted, Step: 1, Timestamp: ts.Add(time.Second)},
		{Type: loop.EventModelRequest, Step: 1, Timestamp: ts.Add(2 * time.Second), Request: req},
		{Type: loop.EventModelResponse, Step: 1, Timestamp: ts.Add(3 * time.Second), Response: resp},
		{Type: loop.EventToolCallStart, Step: 1, Timestamp: ts.Add(4 * time.Second), ToolCall: tc},
		{Type: loop.EventToolCallResult, Step: 1, Timestamp: ts.Add(5 * time.Second), ToolResult: tr},
		{Type: loop.EventRunCompleted, Step: 1, Timestamp: ts.Add(6 * time.Second), StopReason: loop.StopReasonError, Err: errors.New("boom")},
	}

	for _, ev := range events {
		handler(ev)
	}
	// Each Record flushes immediately, so records are readable even before Close.
	records := decodeJSONL(t, buf.Bytes())
	if len(records) != len(events) {
		t.Fatalf("got %d records before Close, want %d", len(records), len(events))
	}

	if err := w.Err(); err != nil {
		t.Fatalf("unexpected writer error: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	// Second Close is a no-op.
	if err := w.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}

	for i, rec := range records {
		if rec.SchemaVersion != SchemaVersion {
			t.Errorf("record[%d].SchemaVersion = %d, want %d", i, rec.SchemaVersion, SchemaVersion)
		}
		if rec.RunID != "run-abc" {
			t.Errorf("record[%d].RunID = %q, want %q", i, rec.RunID, "run-abc")
		}
		if rec.Seq != i+1 {
			t.Errorf("record[%d].Seq = %d, want %d", i, rec.Seq, i+1)
		}
		if rec.Type != events[i].Type {
			t.Errorf("record[%d].Type = %q, want %q", i, rec.Type, events[i].Type)
		}
		if rec.Step != events[i].Step {
			t.Errorf("record[%d].Step = %d, want %d", i, rec.Step, events[i].Step)
		}
		if !rec.Timestamp.Equal(events[i].Timestamp) {
			t.Errorf("record[%d].Timestamp = %v, want %v", i, rec.Timestamp, events[i].Timestamp)
		}
	}

	if !reflect.DeepEqual(records[2].Request, req) {
		t.Errorf("Request round-trip mismatch:\ngot:  %+v\nwant: %+v", records[2].Request, req)
	}
	if !reflect.DeepEqual(records[3].Response, resp) {
		t.Errorf("Response round-trip mismatch:\ngot:  %+v\nwant: %+v", records[3].Response, resp)
	}
	if !reflect.DeepEqual(records[4].ToolCall, tc) {
		t.Errorf("ToolCall round-trip mismatch:\ngot:  %+v\nwant: %+v", records[4].ToolCall, tc)
	}
	if !reflect.DeepEqual(records[5].ToolResult, tr) {
		t.Errorf("ToolResult round-trip mismatch:\ngot:  %+v\nwant: %+v", records[5].ToolResult, tr)
	}
	if records[6].StopReason != loop.StopReasonError || records[6].Error != "boom" {
		t.Errorf("completed record = %+v, want stop_reason=error and error=boom", records[6])
	}
}

func TestOpenFileCreatesParentDirsAndAppendsAcrossRuns(t *testing.T) {
	tracePath := filepath.Join(t.TempDir(), "nested", "traces", "conv-001.jsonl")

	w1, err := OpenFile(tracePath, "run-1")
	if err != nil {
		t.Fatalf("OpenFile run-1: %v", err)
	}
	w1.Record(loop.Event{Type: loop.EventRunStarted, Step: 0, Timestamp: time.Now()})
	w1.Record(loop.Event{Type: loop.EventRunCompleted, Step: 1, StopReason: loop.StopReasonCompleted, Timestamp: time.Now()})
	if err := w1.Err(); err != nil {
		t.Fatalf("w1.Err: %v", err)
	}
	if err := w1.Close(); err != nil {
		t.Fatalf("w1.Close: %v", err)
	}

	w2, err := OpenFile(tracePath, "run-2")
	if err != nil {
		t.Fatalf("OpenFile run-2: %v", err)
	}
	w2.Record(loop.Event{Type: loop.EventRunStarted, Step: 0, Timestamp: time.Now()})
	w2.Record(loop.Event{Type: loop.EventRunCompleted, Step: 1, StopReason: loop.StopReasonCompleted, Timestamp: time.Now()})
	if err := w2.Err(); err != nil {
		t.Fatalf("w2.Err: %v", err)
	}
	if err := w2.Close(); err != nil {
		t.Fatalf("w2.Close: %v", err)
	}

	raw, err := os.ReadFile(tracePath)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	records := decodeJSONL(t, raw)
	if len(records) != 4 {
		t.Fatalf("got %d records across two runs, want 4", len(records))
	}
	if records[0].RunID != "run-1" || records[0].Seq != 1 || records[1].RunID != "run-1" || records[1].Seq != 2 {
		t.Errorf("unexpected run-1 records: %+v, %+v", records[0], records[1])
	}
	if records[2].RunID != "run-2" || records[2].Seq != 1 || records[3].RunID != "run-2" || records[3].Seq != 2 {
		t.Errorf("unexpected run-2 records: %+v, %+v", records[2], records[3])
	}
}

type failingWriter struct {
	failAfter int
	writes    int
	err       error
}

func (f *failingWriter) Write(p []byte) (int, error) {
	f.writes++
	if f.writes > f.failAfter {
		return 0, f.err
	}
	return len(p), nil
}

func TestWriterCapturesFirstWriteErrorWithoutPanicking(t *testing.T) {
	diskFull := errors.New("no space left on device")
	fw := &failingWriter{failAfter: 1, err: diskFull}

	w, err := NewWriter(fw, "run-err")
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}

	w.Record(loop.Event{Type: loop.EventRunStarted, Step: 0, Timestamp: time.Now()})
	if w.Err() != nil {
		t.Fatalf("expected nil error after first write, got %v", w.Err())
	}

	// Second write fails; subsequent writes are ignored and do not panic.
	w.Record(loop.Event{Type: loop.EventTurnStarted, Step: 1, Timestamp: time.Now()})
	w.Record(loop.Event{Type: loop.EventRunCompleted, Step: 1, Timestamp: time.Now()})

	if !errors.Is(w.Err(), diskFull) {
		t.Fatalf("Err() = %v, want %v", w.Err(), diskFull)
	}
	if fw.writes != 2 {
		t.Fatalf("expected writes to stop after first failure (2 calls), got %d", fw.writes)
	}
}

func TestWriterConcurrentRecordSafety(t *testing.T) {
	var buf bytes.Buffer
	w, err := NewWriter(&buf, "run-concurrent")
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}

	const goroutines = 16
	const perGoroutine = 25
	var wg sync.WaitGroup
	wg.Add(goroutines)
	for g := 0; g < goroutines; g++ {
		go func(id int) {
			defer wg.Done()
			for i := 0; i < perGoroutine; i++ {
				w.Record(loop.Event{
					Type:      loop.EventTurnStarted,
					Step:      id*100 + i,
					Timestamp: time.Now(),
				})
			}
		}(g)
	}
	wg.Wait()

	if err := w.Err(); err != nil {
		t.Fatalf("Err: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	records := decodeJSONL(t, buf.Bytes())
	wantTotal := goroutines * perGoroutine
	if len(records) != wantTotal {
		t.Fatalf("got %d records, want %d", len(records), wantTotal)
	}
	for i, rec := range records {
		if rec.Seq != i+1 {
			t.Fatalf("record[%d].Seq = %d, want %d", i, rec.Seq, i+1)
		}
	}
}
