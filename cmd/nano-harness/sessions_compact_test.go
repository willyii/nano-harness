package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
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
		{"sessions", "compact", "--strategy", "invalid", "demo"},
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

	// 4. Running --strategy prune again immediately with same flags -> no-op, no redundant row.
	stdout.Reset()
	stderr.Reset()
	code = run([]string{"sessions", "compact", "--db", dbPath, "--strategy", "prune", "--keep-turns", "1", sessionID}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("repeat prune compact exit = %d, want 0; stderr=%s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "Nothing to compact.") {
		t.Errorf("repeat prune compact stdout = %q, want 'Nothing to compact.'", stdout.String())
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
	model string
	err   error
}

func (p *cliCaptureProvider) Generate(_ context.Context, req provider.Request) (provider.Response, error) {
	if p.onReq != nil {
		p.onReq(req)
	}
	if p.err != nil {
		return provider.Response{}, p.err
	}
	model := p.model
	if model == "" {
		model = "gemini-test"
	}
	return provider.Response{
		Model:      model,
		StopReason: provider.StopReasonEndTurn,
		Message:    provider.NewTextMessage(provider.RoleAssistant, p.reply),
	}, nil
}

func seedTextSession(t *testing.T, dbPath, sessionID string, turns int) {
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

	for i := 1; i <= turns; i++ {
		rw, err := s.BeginRun(ctx, sessionID, store.Run{Model: "gemini-test"}, []provider.Message{
			provider.NewTextMessage(provider.RoleUser, "user message turn "+string(rune('0'+i))+" "+strings.Repeat("word ", 60)),
		})
		if err != nil {
			t.Fatalf("BeginRun turn %d: %v", i, err)
		}
		rw.Record(loop.Event{
			Type: loop.EventModelResponse,
			Step: 1,
			Response: &provider.Response{
				Model:      "gemini-test",
				StopReason: provider.StopReasonEndTurn,
				Message:    provider.NewTextMessage(provider.RoleAssistant, "assistant reply turn "+string(rune('0'+i))+" "+strings.Repeat("answer ", 60)),
			},
		})
		if err := rw.Finish(ctx, loop.Result{Steps: 1, StopReason: loop.StopReasonCompleted}, nil); err != nil {
			t.Fatalf("Finish turn %d: %v", i, err)
		}
	}
}

func TestSessionsCompactSummarizeDryRunModelNoOpAndShadowingGuard(t *testing.T) {
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "sessions.db")
	sessionID := "sum-cli-demo"
	seedTextSession(t, dbPath, sessionID, 3)

	llmCalls := 0
	var capturedReqs []provider.Request
	factory := func(_ context.Context, _ config.Config) (provider.Provider, error) {
		return &cliCaptureProvider{
			onReq: func(req provider.Request) {
				llmCalls++
				capturedReqs = append(capturedReqs, req)
			},
			model: "gemini-2.5-flash",
			reply: "## User Goal & Requirements\nGoal\n## Key Decisions & Findings\nFindings\n## Files & Artifacts Touched\nNone\n## Current State & Open Next Steps\nNext",
		}, nil
	}

	// 1. --strategy summarize --dry-run -> zero LLM calls, zero DB writes.
	var stdout, stderr bytes.Buffer
	code := runWithFactory([]string{
		"sessions", "compact", "--db", dbPath,
		"--strategy", "summarize", "--keep-turns", "1", "--model", "gemini-2.5-flash", "--dry-run", "--json", sessionID,
	}, &stdout, &stderr, factory)
	if code != 0 {
		t.Fatalf("summarize dry-run exit = %d, want 0; stderr=%s", code, stderr.String())
	}
	if llmCalls != 0 {
		t.Fatalf("expected 0 LLM calls during --dry-run, got %d", llmCalls)
	}
	var dryRes compactResultJSON
	if err := json.Unmarshal(stdout.Bytes(), &dryRes); err != nil {
		t.Fatalf("unmarshal dryRes: %v\nstdout=%s", err, stdout.String())
	}
	if dryRes.Compacted || !dryRes.DryRun || dryRes.Strategy != store.CompactionStrategyLLMSummary || dryRes.MessageCount != 4 || dryRes.EstimatedInputTokens <= 0 {
		t.Fatalf("unexpected dryRes: %+v", dryRes)
	}

	// 2. Real --strategy summarize --model gemini-2.5-flash --json.
	stdout.Reset()
	stderr.Reset()
	code = runWithFactory([]string{
		"sessions", "compact", "--db", dbPath,
		"--strategy", "summarize", "--keep-turns", "1", "--model", "gemini-2.5-flash", "--json", sessionID,
	}, &stdout, &stderr, factory)
	if code != 0 {
		t.Fatalf("summarize exit = %d, want 0; stderr=%s", code, stderr.String())
	}
	if llmCalls != 1 {
		t.Fatalf("expected 1 LLM call, got %d", llmCalls)
	}
	if capturedReqs[0].Model != "gemini-2.5-flash" || capturedReqs[0].Tools != nil {
		t.Errorf("unexpected summarizer req: model=%q tools=%v", capturedReqs[0].Model, capturedReqs[0].Tools)
	}
	var sumRes compactResultJSON
	if err := json.Unmarshal(stdout.Bytes(), &sumRes); err != nil {
		t.Fatalf("unmarshal sumRes: %v", err)
	}
	if !sumRes.Compacted || sumRes.CompactionID <= 0 || sumRes.Strategy != store.CompactionStrategyLLMSummary || sumRes.Model != "gemini-2.5-flash" {
		t.Fatalf("unexpected sumRes: %+v", sumRes)
	}

	// 3. Repeat --strategy summarize with no new messages -> "Nothing new to compact.", exit 0, zero new LLM calls.
	stdout.Reset()
	stderr.Reset()
	code = runWithFactory([]string{
		"sessions", "compact", "--db", dbPath,
		"--strategy", "summarize", "--keep-turns", "1", sessionID,
	}, &stdout, &stderr, factory)
	if code != 0 {
		t.Fatalf("no-op summarize exit = %d, want 0; stderr=%s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "Nothing new to compact.") {
		t.Errorf("no-op summarize stdout = %q, want 'Nothing new to compact.'", stdout.String())
	}
	if llmCalls != 1 {
		t.Fatalf("expected no additional LLM call on no-op, total calls=%d", llmCalls)
	}

	// 4. Shadowing guard: manual --strategy prune after active llm_summary -> exit 1 with actionable error.
	stdout.Reset()
	stderr.Reset()
	code = runWithFactory([]string{
		"sessions", "compact", "--db", dbPath,
		"--strategy", "prune", "--keep-turns", "1", sessionID,
	}, &stdout, &stderr, factory)
	if code != 1 {
		t.Fatalf("shadowing guard exit = %d, want 1", code)
	}
	if !strings.Contains(stderr.String(), "--strategy summarize") || !strings.Contains(stderr.String(), "--strategy auto") {
		t.Errorf("shadowing guard stderr missing actionable recommendation: %q", stderr.String())
	}

	// 5. --strategy auto after active llm_summary -> escalates directly to summarize (no-op here, zero LLM calls).
	stdout.Reset()
	stderr.Reset()
	code = runWithFactory([]string{
		"sessions", "compact", "--db", dbPath,
		"--strategy", "auto", "--keep-turns", "1", sessionID,
	}, &stdout, &stderr, factory)
	if code != 0 {
		t.Fatalf("auto after llm_summary exit = %d, want 0; stderr=%s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "Nothing new to compact.") {
		t.Errorf("auto after llm_summary stdout = %q, want 'Nothing new to compact.'", stdout.String())
	}
	if llmCalls != 1 {
		t.Fatalf("expected 0 new LLM calls on auto no-op, total=%d", llmCalls)
	}
}

func TestSessionsCompactAutoEscalationAndPruneThreshold(t *testing.T) {
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "sessions.db")

	// Session A: text-only turns (0% tool prune savings < 20%) -> --strategy auto escalates to summarize.
	seedTextSession(t, dbPath, "auto-escalate", 3)

	llmCalls := 0
	factory := func(_ context.Context, _ config.Config) (provider.Provider, error) {
		return &cliCaptureProvider{
			onReq: func(_ provider.Request) { llmCalls++ },
			model: "gemini-auto",
			reply: "Auto escalated summary.",
		}, nil
	}

	// Dry-run on auto-escalate should preview llm_summary with 0 LLM calls.
	var stdout, stderr bytes.Buffer
	code := runWithFactory([]string{
		"sessions", "compact", "--db", dbPath, "--strategy", "auto", "--keep-turns", "1", "--dry-run", "--json", "auto-escalate",
	}, &stdout, &stderr, factory)
	if code != 0 {
		t.Fatalf("auto escalate dry-run exit = %d, want 0; stderr=%s", code, stderr.String())
	}
	if llmCalls != 0 {
		t.Fatalf("expected 0 LLM calls on auto dry-run, got %d", llmCalls)
	}
	var dryRes compactResultJSON
	if err := json.Unmarshal(stdout.Bytes(), &dryRes); err != nil {
		t.Fatalf("unmarshal dryRes: %v", err)
	}
	if dryRes.Strategy != store.CompactionStrategyLLMSummary {
		t.Errorf("auto dry-run strategy = %q, want llm_summary", dryRes.Strategy)
	}

	// Real auto run escalates to llm_summary.
	stdout.Reset()
	stderr.Reset()
	code = runWithFactory([]string{
		"sessions", "compact", "--db", dbPath, "--strategy", "auto", "--keep-turns", "1", "--json", "auto-escalate",
	}, &stdout, &stderr, factory)
	if code != 0 {
		t.Fatalf("auto escalate exit = %d, want 0; stderr=%s", code, stderr.String())
	}
	if llmCalls != 1 {
		t.Fatalf("expected 1 LLM call on auto escalation, got %d", llmCalls)
	}
	var escRes compactResultJSON
	if err := json.Unmarshal(stdout.Bytes(), &escRes); err != nil {
		t.Fatalf("unmarshal escRes: %v", err)
	}
	if !escRes.Compacted || escRes.Strategy != store.CompactionStrategyLLMSummary {
		t.Fatalf("unexpected escRes: %+v", escRes)
	}

	// Session B: huge tool output (>= 20% prune savings) -> --strategy auto picks tool_prune with 0 LLM calls.
	seedCompactionSession(t, dbPath, "auto-prune", 2, 4000)
	stdout.Reset()
	stderr.Reset()
	code = runWithFactory([]string{
		"sessions", "compact", "--db", dbPath, "--strategy", "auto", "--keep-turns", "1", "--json", "auto-prune",
	}, &stdout, &stderr, factory)
	if code != 0 {
		t.Fatalf("auto prune exit = %d, want 0; stderr=%s", code, stderr.String())
	}
	if llmCalls != 1 {
		t.Fatalf("expected 0 LLM calls for auto-prune (>=20%% savings), total calls=%d", llmCalls)
	}
	var pruneRes compactResultJSON
	if err := json.Unmarshal(stdout.Bytes(), &pruneRes); err != nil {
		t.Fatalf("unmarshal pruneRes: %v", err)
	}
	if !pruneRes.Compacted || pruneRes.Strategy != store.CompactionStrategyToolPrune || pruneRes.PrunedToolResults != 1 {
		t.Fatalf("unexpected pruneRes: %+v", pruneRes)
	}
}

func TestSessionsCompactProviderErrorsWriteZeroDBRows(t *testing.T) {
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "sessions.db")
	sessionID := "err-sess"
	seedTextSession(t, dbPath, sessionID, 3)

	// 1. ErrMissingAPIKey -> exit 1 with actionable GEMINI_API_KEY hint.
	missingKeyFactory := func(_ context.Context, _ config.Config) (provider.Provider, error) {
		return nil, provider.ErrMissingAPIKey
	}
	var stdout, stderr bytes.Buffer
	code := runWithFactory([]string{
		"sessions", "compact", "--db", dbPath, "--strategy", "summarize", "--keep-turns", "1", sessionID,
	}, &stdout, &stderr, missingKeyFactory)
	if code != 1 {
		t.Fatalf("missing key exit = %d, want 1", code)
	}
	if !strings.Contains(stderr.String(), "GEMINI_API_KEY") {
		t.Errorf("missing key stderr = %q, want GEMINI_API_KEY hint", stderr.String())
	}

	// 2. Upstream provider error -> exit 1, zero DB writes.
	errFactory := func(_ context.Context, _ config.Config) (provider.Provider, error) {
		return &cliCaptureProvider{err: errors.New("quota exceeded")}, nil
	}
	stdout.Reset()
	stderr.Reset()
	code = runWithFactory([]string{
		"sessions", "compact", "--db", dbPath, "--strategy", "summarize", "--keep-turns", "1", sessionID,
	}, &stdout, &stderr, errFactory)
	if code != 1 {
		t.Fatalf("provider error exit = %d, want 1", code)
	}
	if !strings.Contains(stderr.String(), "quota exceeded") {
		t.Errorf("provider error stderr = %q, want 'quota exceeded'", stderr.String())
	}

	// 3. Empty summary response -> exit 1, zero DB writes.
	emptyFactory := func(_ context.Context, _ config.Config) (provider.Provider, error) {
		return &cliCaptureProvider{reply: "   \n  "}, nil
	}
	stdout.Reset()
	stderr.Reset()
	code = runWithFactory([]string{
		"sessions", "compact", "--db", dbPath, "--strategy", "summarize", "--keep-turns", "1", sessionID,
	}, &stdout, &stderr, emptyFactory)
	if code != 1 {
		t.Fatalf("empty summary exit = %d, want 1", code)
	}

	// Verify 0 compactions persisted in SQLite.
	s, err := sqlite.Open(dbPath)
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	defer func() { _ = s.Close() }()
	comps, err := s.ListCompactions(context.Background(), sessionID)
	if err != nil {
		t.Fatalf("ListCompactions: %v", err)
	}
	if len(comps) != 0 {
		t.Fatalf("expected 0 compactions after provider errors, got %d", len(comps))
	}
}

func TestSessionsCompactTextOutputsJSONNoOpsAndErrorPaths(t *testing.T) {
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "sessions.db")
	seedCompactionSession(t, dbPath, "prune-text", 2, 3000)
	seedTextSession(t, dbPath, "sum-text", 3)

	// 1. Missing session in existing DB -> exit 1.
	var stdout, stderr bytes.Buffer
	if code := run([]string{"sessions", "compact", "--db", dbPath, "does-not-exist"}, &stdout, &stderr); code != 1 {
		t.Fatalf("compact missing session exit = %d, want 1", code)
	}

	// 2. --strategy prune --json no-op (keep-turns=4 on 2-turn session) -> JSON compacted=false.
	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"sessions", "compact", "--db", dbPath, "--strategy", "prune", "--json", "prune-text"}, &stdout, &stderr); code != 0 {
		t.Fatalf("prune no-op --json exit = %d, want 0; stderr=%s", code, stderr.String())
	}
	var pruneNoOp compactResultJSON
	if err := json.Unmarshal(stdout.Bytes(), &pruneNoOp); err != nil {
		t.Fatalf("unmarshal pruneNoOp: %v", err)
	}
	if pruneNoOp.Compacted || pruneNoOp.Strategy != store.CompactionStrategyToolPrune {
		t.Fatalf("unexpected pruneNoOp: %+v", pruneNoOp)
	}

	// 3. --strategy prune non-JSON real compact -> prints "Compacted session ... strategy=tool_prune".
	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"sessions", "compact", "--db", dbPath, "--strategy", "prune", "--keep-turns", "1", "prune-text"}, &stdout, &stderr); code != 0 {
		t.Fatalf("prune text compact exit = %d, want 0; stderr=%s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "Compacted session prune-text") || !strings.Contains(stdout.String(), "strategy=tool_prune") {
		t.Errorf("unexpected prune text stdout: %q", stdout.String())
	}

	// 4. --strategy summarize --json no-op (keep-turns=5 on 3-turn session) -> JSON compacted=false.
	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"sessions", "compact", "--db", dbPath, "--strategy", "summarize", "--keep-turns", "5", "--json", "sum-text"}, &stdout, &stderr); code != 0 {
		t.Fatalf("summarize no-op --json exit = %d, want 0; stderr=%s", code, stderr.String())
	}
	var sumNoOp compactResultJSON
	if err := json.Unmarshal(stdout.Bytes(), &sumNoOp); err != nil {
		t.Fatalf("unmarshal sumNoOp: %v", err)
	}
	if sumNoOp.Compacted || sumNoOp.Strategy != store.CompactionStrategyLLMSummary {
		t.Fatalf("unexpected sumNoOp: %+v", sumNoOp)
	}

	// 5. --strategy summarize --dry-run text mode -> prints "Dry run: would compact session ... strategy=llm_summary".
	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"sessions", "compact", "--db", dbPath, "--strategy", "summarize", "--keep-turns", "1", "--dry-run", "sum-text"}, &stdout, &stderr); code != 0 {
		t.Fatalf("summarize dry-run text exit = %d, want 0; stderr=%s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "Dry run: would compact session sum-text") || !strings.Contains(stdout.String(), "strategy=llm_summary") {
		t.Errorf("unexpected summarize dry-run text stdout: %q", stdout.String())
	}

	// 6. --strategy summarize with config.Load failure -> exit 1.
	t.Run("summarize config error exits 1", func(t *testing.T) {
		t.Setenv("NANO_HARNESS_COMPACT_THRESHOLD", "99")
		var out, errBuf bytes.Buffer
		if code := runWithFactory([]string{
			"sessions", "compact", "--db", dbPath, "--strategy", "summarize", "--keep-turns", "1", "sum-text",
		}, &out, &errBuf, func(_ context.Context, _ config.Config) (provider.Provider, error) {
			t.Fatal("factory should not be called when config fails")
			return nil, nil
		}); code != 1 {
			t.Fatalf("exit = %d, want 1; stderr=%s", code, errBuf.String())
		}
	})

	// 7. --strategy summarize with generic factory error -> exit 1.
	stdout.Reset()
	stderr.Reset()
	if code := runWithFactory([]string{
		"sessions", "compact", "--db", dbPath, "--strategy", "summarize", "--keep-turns", "1", "sum-text",
	}, &stdout, &stderr, func(_ context.Context, _ config.Config) (provider.Provider, error) {
		return nil, errors.New("custom init failure")
	}); code != 1 {
		t.Fatalf("generic factory error exit = %d, want 1", code)
	}
	if !strings.Contains(stderr.String(), "custom init failure") {
		t.Errorf("stderr = %q, want custom init failure", stderr.String())
	}

	// 8. --strategy summarize non-JSON real compact with empty response model falls back to cfg.DefaultModel.
	stdout.Reset()
	stderr.Reset()
	if code := runWithFactory([]string{
		"sessions", "compact", "--db", dbPath, "--strategy", "summarize", "--keep-turns", "1", "sum-text",
	}, &stdout, &stderr, func(_ context.Context, _ config.Config) (provider.Provider, error) {
		return fakeProvider{
			generate: func(_ context.Context, _ provider.Request) (provider.Response, error) {
				return provider.Response{
					Message:    provider.NewTextMessage(provider.RoleAssistant, "Summary text."),
					StopReason: provider.StopReasonEndTurn,
					Model:      "", // triggers fallback to cfg.DefaultModel
				}, nil
			},
		}, nil
	}); code != 0 {
		t.Fatalf("summarize text compact exit = %d, want 0; stderr=%s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "Compacted session sum-text") || !strings.Contains(stdout.String(), "strategy=llm_summary") {
		t.Errorf("unexpected summarize text stdout: %q", stdout.String())
	}

	// 9. countNewlyPrunedToolResults mismatched lengths return safely.
	m1 := provider.NewTextMessage(provider.RoleUser, "hi")
	if got := countNewlyPrunedToolResults([]provider.Message{m1}, nil); got != 0 {
		t.Errorf("countNewlyPrunedToolResults(len mismatch) = %d, want 0", got)
	}
	m2 := provider.Message{Role: provider.RoleUser, Parts: []provider.Part{{Kind: provider.PartText, Text: "a"}, {Kind: provider.PartText, Text: "b"}}}
	if got := countNewlyPrunedToolResults([]provider.Message{m1}, []provider.Message{m2}); got != 0 {
		t.Errorf("countNewlyPrunedToolResults(parts len mismatch) = %d, want 0", got)
	}
}
