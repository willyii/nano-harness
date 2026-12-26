package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/WillYii/nano-harness/internal/config"
	"github.com/WillYii/nano-harness/internal/loop"
	"github.com/WillYii/nano-harness/internal/provider"
	"github.com/WillYii/nano-harness/internal/store"
	"github.com/WillYii/nano-harness/internal/store/sqlite"
	"github.com/WillYii/nano-harness/internal/trace"
)

func seedCompactionSession(t *testing.T, dbPath, sessionID string, turns int, payloadSize int) {
	t.Helper()

	s, err := sqlite.Open(dbPath)
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	defer func() { _ = s.Close() }()

	ctx := context.Background()
	if _, err := s.CreateSession(ctx, store.Session{
		ID:      sessionID,
		WorkDir: "/repo",
		Model:   "gemini-test",
	}); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	payload := strings.Repeat("X", payloadSize)
	for i := 1; i <= turns; i++ {
		callID := "call-" + string(rune('0'+i))
		rw, err := s.BeginRun(ctx, sessionID, store.Run{Model: "gemini-test"}, []provider.Message{
			provider.NewTextMessage(provider.RoleUser, "user turn"),
		})
		if err != nil {
			t.Fatalf("BeginRun turn %d: %v", i, err)
		}
		rw.Record(loop.Event{
			Type: loop.EventModelResponse,
			Step: 1,
			Response: &provider.Response{
				Model:      "gemini-test",
				StopReason: provider.StopReasonToolCalls,
				Message: provider.Message{
					Role: provider.RoleAssistant,
					Parts: []provider.Part{
						{Kind: provider.PartToolCall, ToolCall: &provider.ToolCall{ID: callID, Name: "read_file"}},
					},
				},
			},
		})
		rw.Record(loop.Event{
			Type: loop.EventToolCallResult,
			Step: 1,
			ToolResult: &provider.ToolResult{
				CallID:  callID,
				Name:    "read_file",
				Content: map[string]any{"content": payload},
			},
		})
		rw.Record(loop.Event{
			Type: loop.EventModelResponse,
			Step: 2,
			Response: &provider.Response{
				Model:      "gemini-test",
				StopReason: provider.StopReasonEndTurn,
				Message:    provider.NewTextMessage(provider.RoleAssistant, "assistant reply"),
			},
		})
		if err := rw.Finish(ctx, loop.Result{Steps: 2, StopReason: loop.StopReasonCompleted}, nil); err != nil {
			t.Fatalf("Finish turn %d: %v", i, err)
		}
	}
}

func TestSessionsCompactNonExistentDBAndUsageErrors(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "nested", "sessions.db")

	var stdout, stderr bytes.Buffer
	code := run([]string{"sessions", "compact", "--db", dbPath, "missing"}, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("sessions compact missing DB exit = %d, want 1", code)
	}
	if _, err := os.Stat(dbPath); !os.IsNotExist(err) {
		t.Fatalf("expected DB file not to be created, stat err = %v", err)
	}

	usageCases := [][]string{
		{"sessions", "compact"},
		{"sessions", "compact", "--keep-turns", "-1", "demo"},
		{"sessions", "compact", "--max-tool-bytes", "0", "demo"},
	}
	for _, args := range usageCases {
		stdout.Reset()
		stderr.Reset()
		if got := run(args, &stdout, &stderr); got != 2 {
			t.Errorf("run(%v) exit = %d, want 2; stderr=%q", args, got, stderr.String())
		}
	}
}

func TestSessionsCompactDryRunCompactRecompactShowAndResume(t *testing.T) {
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "sessions.db")
	sessionID := "compact-cli-demo"

	// 2 turns with 3000-byte tool outputs.
	seedCompactionSession(t, dbPath, sessionID, 2, 3000)

	// 1. Default keep-turns=4 on a 2-turn session -> no-op ("Nothing to compact."), 0 DB rows.
	var stdout, stderr bytes.Buffer
	code := run([]string{"sessions", "compact", "--db", dbPath, sessionID}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("no-op compact exit = %d, want 0; stderr=%s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "Nothing to compact.") {
		t.Errorf("no-op stdout = %q, want 'Nothing to compact.'", stdout.String())
	}

	// 2. Dry run with --keep-turns 1 -> prints plan, writes 0 DB rows.
	stdout.Reset()
	stderr.Reset()
	code = run([]string{"sessions", "compact", "--db", dbPath, "--keep-turns", "1", "--dry-run", sessionID}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("dry-run compact exit = %d, want 0; stderr=%s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "Dry run:") || !strings.Contains(stdout.String(), "pruned_tool_results=1") {
		t.Errorf("unexpected dry-run output: %q", stdout.String())
	}

	// Verify 0 compactions written after no-op + dry-run.
	s, err := sqlite.Open(dbPath)
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	comps, err := s.ListCompactions(context.Background(), sessionID)
	if err != nil {
		t.Fatalf("ListCompactions: %v", err)
	}
	if len(comps) != 0 {
		t.Fatalf("expected 0 compactions after dry-run, got %d", len(comps))
	}
	_ = s.Close()

	// 3. Real compact with --keep-turns 1 --json.
	stdout.Reset()
	stderr.Reset()
	code = run([]string{"sessions", "compact", "--db", dbPath, "--keep-turns", "1", "--json", sessionID}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("compact --json exit = %d, want 0; stderr=%s", code, stderr.String())
	}
	var res1 compactResultJSON
	if err := json.Unmarshal(stdout.Bytes(), &res1); err != nil {
		t.Fatalf("unmarshal compactResultJSON: %v\nstdout=%s", err, stdout.String())
	}
	if !res1.Compacted || res1.CompactionID <= 0 || res1.PrunedToolResults != 1 || res1.TokensAfter >= res1.TokensBefore {
		t.Fatalf("unexpected res1: %+v", res1)
	}

	// 4. Running compact again immediately with same flags -> no-op, no redundant row.
	stdout.Reset()
	stderr.Reset()
	code = run([]string{"sessions", "compact", "--db", dbPath, "--keep-turns", "1", sessionID}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("repeat compact exit = %d, want 0; stderr=%s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "Nothing to compact.") {
		t.Errorf("repeat compact stdout = %q, want 'Nothing to compact.'", stdout.String())
	}

	// 5. sessions show (text & JSON) includes compaction metadata.
	stdout.Reset()
	stderr.Reset()
	code = run([]string{"sessions", "show", "--db", dbPath, sessionID}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("sessions show exit = %d, want 0; stderr=%s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "Compactions: 1") || !strings.Contains(stdout.String(), "strategy=tool_prune") {
		t.Errorf("sessions show text missing compaction summary:\n%s", stdout.String())
	}

	stdout.Reset()
	stderr.Reset()
	code = run([]string{"sessions", "show", "--db", dbPath, "--json", sessionID}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("sessions show --json exit = %d, want 0; stderr=%s", code, stderr.String())
	}
	var detail sessionDetailJSON
	if err := json.Unmarshal(stdout.Bytes(), &detail); err != nil {
		t.Fatalf("unmarshal sessionDetailJSON: %v", err)
	}
	if len(detail.Compactions) != 1 || detail.Compactions[0].ID != res1.CompactionID {
		t.Errorf("sessions show --json compactions = %+v, want 1 item with ID %d", detail.Compactions, res1.CompactionID)
	}

	// 6. Resume compacted session via CLI runWithFactory and verify pruned context is sent to provider.
	var capturedReqs []provider.Request
	factory := func(_ context.Context, _ config.Config) (provider.Provider, error) {
		return &cliCaptureProvider{
			onReq: func(req provider.Request) { capturedReqs = append(capturedReqs, req) },
			reply: "Resumed reply after compaction.",
		}, nil
	}

	stdout.Reset()
	stderr.Reset()
	code = runWithFactory([]string{
		"--db", dbPath,
		"--session", sessionID,
		"--no-tools",
		"--prompt", "Follow up after compact",
	}, &stdout, &stderr, factory)
	if code != 0 {
		t.Fatalf("resumed CLI run exit = %d, want 0; stderr=%s", code, stderr.String())
	}
	if len(capturedReqs) != 1 {
		t.Fatalf("expected 1 provider request, got %d", len(capturedReqs))
	}
	// Message index 2 is turn 1's tool result -> must be pruned!
	if capturedReqs[0].Messages[2].Parts[0].ToolResult.Content["pruned"] != true {
		t.Errorf("expected resumed CLI provider request to receive pruned turn 1 tool result, got %+v", capturedReqs[0].Messages[2].Parts[0].ToolResult.Content)
	}
	// Message index 6 is turn 2's tool result (in tail) -> must be verbatim!
	if content, _ := capturedReqs[0].Messages[6].Parts[0].ToolResult.Content["content"].(string); len(content) != 3000 {
		t.Errorf("expected turn 2 tool result to remain verbatim (len 3000), got len %d", len(content))
	}

	// 7. Re-compact now that turn 3 was added -> should prune turn 2's large tool result and set parent_compaction_id!
	stdout.Reset()
	stderr.Reset()
	code = run([]string{"sessions", "compact", "--db", dbPath, "--keep-turns", "1", "--json", sessionID}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("re-compact exit = %d, want 0; stderr=%s", code, stderr.String())
	}
	var res2 compactResultJSON
	if err := json.Unmarshal(stdout.Bytes(), &res2); err != nil {
		t.Fatalf("unmarshal res2: %v", err)
	}
	if !res2.Compacted || res2.ParentCompactionID != res1.CompactionID || res2.ThroughMessageID <= res1.ThroughMessageID || res2.PrunedToolResults != 1 {
		t.Fatalf("unexpected re-compact res2: %+v (res1=%+v)", res2, res1)
	}

	// 8. Export JSONL and verify it succeeds and contains the pruned resumed request.
	stdout.Reset()
	stderr.Reset()
	code = run([]string{"sessions", "export", "--db", dbPath, sessionID}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("sessions export exit = %d, want 0; stderr=%s", code, stderr.String())
	}
	foundPrunedExport := false
	for _, line := range strings.Split(strings.TrimSpace(stdout.String()), "\n") {
		if line == "" {
			continue
		}
		var rec trace.Record
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("unmarshal export line: %v", err)
		}
		if rec.Type == loop.EventModelRequest && rec.Request != nil && len(rec.Request.Messages) == 9 {
			if rec.Request.Messages[2].Parts[0].ToolResult.Content["pruned"] == true {
				foundPrunedExport = true
			}
		}
	}
	if !foundPrunedExport {
		t.Errorf("expected sessions export to include pruned model_request from resumed run")
	}
}

type cliCaptureProvider struct {
	onReq func(provider.Request)
	reply string
}

func (p *cliCaptureProvider) Generate(_ context.Context, req provider.Request) (provider.Response, error) {
	if p.onReq != nil {
		p.onReq(req)
	}
	return provider.Response{
		Model:      "gemini-test",
		StopReason: provider.StopReasonEndTurn,
		Message:    provider.NewTextMessage(provider.RoleAssistant, p.reply),
	}, nil
}
