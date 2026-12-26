package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/WillYii/nano-harness/internal/config"
	"github.com/WillYii/nano-harness/internal/loop"
	"github.com/WillYii/nano-harness/internal/provider"
	"github.com/WillYii/nano-harness/internal/store"
	"github.com/WillYii/nano-harness/internal/store/sqlite"
)

func TestCLIAutoCompactValidation(t *testing.T) {
	t.Run("invalid --context-limit exits 2", func(t *testing.T) {
		for _, val := range []string{"0", "-5"} {
			var stdout, stderr bytes.Buffer
			code := runWithFactory([]string{"--context-limit", val, "--prompt", "hi"}, &stdout, &stderr, func(ctx context.Context, cfg config.Config) (provider.Provider, error) {
				t.Fatal("provider should not be called on invalid --context-limit")
				return nil, nil
			})
			if code != 2 {
				t.Errorf("--context-limit %s: exit code = %d, want 2 (stderr: %s)", val, code, stderr.String())
			}
		}
	})

	t.Run("invalid NANO_HARNESS_COMPACT_THRESHOLD exits 2", func(t *testing.T) {
		t.Setenv("NANO_HARNESS_COMPACT_THRESHOLD", "1.5")
		var stdout, stderr bytes.Buffer
		code := runWithFactory([]string{"--prompt", "hi"}, &stdout, &stderr, func(ctx context.Context, cfg config.Config) (provider.Provider, error) {
			t.Fatal("provider should not be called on invalid threshold")
			return nil, nil
		})
		if code != 2 {
			t.Errorf("exit code = %d, want 2 (stderr: %s)", code, stderr.String())
		}
	})
}

func TestCLIMidLoopAutoCompactionCascadeResumeAndExportImport(t *testing.T) {
	// Prepare workspace with large files so read_file produces oversized tool outputs.
	workDir := t.TempDir()
	big1 := strings.Repeat("FILE_ONE_CONTENT_", 300) // ~5100 bytes
	big2 := strings.Repeat("FILE_TWO_CONTENT_", 300)
	big3 := strings.Repeat("FILE_THREE_CONTENT_", 300)
	for name, body := range map[string]string{
		"f1.txt": big1,
		"f2.txt": big2,
		"f3.txt": big3,
	} {
		if err := os.WriteFile(filepath.Join(workDir, name), []byte(body), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}

	origWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("Getwd: %v", err)
	}
	if err := os.Chdir(workDir); err != nil {
		t.Fatalf("Chdir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWD) })

	dbPath := filepath.Join(t.TempDir(), "auto-compact.db")
	const sessID = "marathon-run"

	var (
		mu              sync.Mutex
		loopStep        int
		summarizeCalls  int
		loopReqs        []provider.Request
		summarizerModel = "mock-model"
	)

	factory := func(ctx context.Context, cfg config.Config) (provider.Provider, error) {
		return fakeProvider{
			generate: func(ctx context.Context, req provider.Request) (provider.Response, error) {
				mu.Lock()
				defer mu.Unlock()

				// Distinguish summarizer calls by system prompt.
				if strings.Contains(req.SystemPrompt, "conversation compactor") {
					summarizeCalls++
					return provider.Response{
						Message:    provider.NewTextMessage(provider.RoleAssistant, "## User Goal & Requirements\nRead f1, f2, f3.\n## Key Decisions & Findings\nFiles read.\n## Files & Artifacts Touched\nf1.txt, f2.txt, f3.txt\n## Current State & Open Next Steps\nReady to answer."),
						StopReason: provider.StopReasonEndTurn,
						Model:      summarizerModel,
					}, nil
				}

				loopStep++
				loopReqs = append(loopReqs, req)

				switch loopStep {
				case 1:
					return provider.Response{
						Message: provider.Message{
							Role: provider.RoleAssistant,
							Parts: []provider.Part{{
								Kind:     provider.PartToolCall,
								ToolCall: &provider.ToolCall{ID: "c1", Name: "read_file", Args: map[string]any{"path": "f1.txt"}},
							}},
						},
						StopReason: provider.StopReasonToolCalls,
						Model:      summarizerModel,
					}, nil
				case 2:
					return provider.Response{
						Message: provider.Message{
							Role: provider.RoleAssistant,
							Parts: []provider.Part{{
								Kind:     provider.PartToolCall,
								ToolCall: &provider.ToolCall{ID: "c2", Name: "read_file", Args: map[string]any{"path": "f2.txt"}},
							}},
						},
						StopReason: provider.StopReasonToolCalls,
						Model:      summarizerModel,
					}, nil
				case 3:
					// Emit large assistant prose alongside tool call so after Tier 1 pruning
					// of f1+f2, the prose still keeps context over budget -> triggers Tier 2!
					return provider.Response{
						Message: provider.Message{
							Role: provider.RoleAssistant,
							Parts: []provider.Part{
								{Kind: provider.PartText, Text: strings.Repeat("DETAILED_NOTES_STEP_3 ", 250)},
								{
									Kind:     provider.PartToolCall,
									ToolCall: &provider.ToolCall{ID: "c3", Name: "read_file", Args: map[string]any{"path": "f3.txt"}},
								},
							},
						},
						StopReason: provider.StopReasonToolCalls,
						Model:      summarizerModel,
					}, nil
				case 4:
					return provider.Response{
						Message:    provider.NewTextMessage(provider.RoleAssistant, "Completed all 3 reads."),
						StopReason: provider.StopReasonEndTurn,
						Model:      summarizerModel,
					}, nil
				default:
					// Second CLI invocation (resume)
					return provider.Response{
						Message:    provider.NewTextMessage(provider.RoleAssistant, "Resumed with active compaction."),
						StopReason: provider.StopReasonEndTurn,
						Model:      summarizerModel,
					}, nil
				}
			},
		}, nil
	}

	// Run 1: single-turn multi-step tool run with tight --context-limit to trigger
	// Tier 1 (tool_prune) first, then escalate to Tier 2 (llm_summary).
	var stdout, stderr bytes.Buffer
	code := runWithFactory([]string{
		"--db", dbPath,
		"--session", sessID,
		"--context-limit", "3200",
		"--verbose",
		"--prompt", "Read f1.txt, f2.txt, and f3.txt and summarize.",
	}, &stdout, &stderr, factory)
	if code != 0 {
		t.Fatalf("run 1 exit code = %d, want 0 (stderr: %s)", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "Completed all 3 reads.") {
		t.Errorf("run 1 stdout = %q", stdout.String())
	}

	// Verify --verbose logged context_compacted lines for both tool_prune and llm_summary.
	stderrStr := stderr.String()
	if !strings.Contains(stderrStr, "context_compacted strategy=tool_prune") {
		t.Errorf("expected tool_prune verbose log in stderr:\n%s", stderrStr)
	}
	if !strings.Contains(stderrStr, "context_compacted strategy=llm_summary") {
		t.Errorf("expected llm_summary verbose log in stderr:\n%s", stderrStr)
	}
	if summarizeCalls == 0 {
		t.Errorf("expected at least 1 Tier 2 summarizer call, got 0")
	}

	// Inspect SQLite directly.
	s, err := sqlite.Open(dbPath)
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	defer func() { _ = s.Close() }()

	ctx := context.Background()
	compactions, err := s.ListCompactions(ctx, sessID)
	if err != nil {
		t.Fatalf("ListCompactions: %v", err)
	}
	if len(compactions) < 2 {
		t.Fatalf("compactions len = %d, want >= 2 (tool_prune then llm_summary)", len(compactions))
	}
	if compactions[0].Strategy != store.CompactionStrategyToolPrune {
		t.Errorf("compactions[0].Strategy = %q, want tool_prune", compactions[0].Strategy)
	}
	if compactions[len(compactions)-1].Strategy != store.CompactionStrategyLLMSummary {
		t.Errorf("last compaction strategy = %q, want llm_summary", compactions[len(compactions)-1].Strategy)
	}

	// Verify raw LoadHistory retains all raw messages and tool outputs verbatim!
	rawHistory, err := s.LoadHistory(ctx, sessID)
	if err != nil {
		t.Fatalf("LoadHistory: %v", err)
	}
	foundBig1 := false
	for _, m := range rawHistory {
		for _, p := range m.Parts {
			if p.Kind == provider.PartToolResult && p.ToolResult != nil {
				if content, ok := p.ToolResult.Content["content"].(string); ok && content == big1 {
					foundBig1 = true
				}
			}
		}
	}
	if !foundBig1 {
		t.Errorf("raw LoadHistory did not preserve f1.txt tool output verbatim")
	}

	// Verify EventContextCompacted is stored in events.
	events, err := s.ListEvents(ctx, sessID, "")
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	var compactedEventCount int
	for _, ev := range events {
		if ev.Type == loop.EventContextCompacted {
			compactedEventCount++
		}
	}
	if compactedEventCount < 2 {
		t.Errorf("EventContextCompacted count = %d, want >= 2", compactedEventCount)
	}

	// Run 2: resume session and verify the persisted llm_summary compaction is automatically active.
	stdout.Reset()
	stderr.Reset()
	code = runWithFactory([]string{
		"--db", dbPath,
		"--session", sessID,
		"--context-limit", "128000",
		"--prompt", "Follow-up question",
	}, &stdout, &stderr, factory)
	if code != 0 {
		t.Fatalf("run 2 exit code = %d, want 0 (stderr: %s)", code, stderr.String())
	}
	mu.Lock()
	resumeReq := loopReqs[len(loopReqs)-1]
	mu.Unlock()
	if len(resumeReq.Messages) == 0 || !strings.Contains(resumeReq.Messages[0].Text(), "[Conversation summary through message #") {
		t.Errorf("resumed session did not start with persisted llm_summary: %+v", resumeReq.Messages)
	}

	// Verify sessions export -> sessions import round-trip preserves context_compacted.
	exportPath := filepath.Join(t.TempDir(), "export.jsonl")
	stdout.Reset()
	stderr.Reset()
	code = runWithFactory([]string{"sessions", "export", "--db", dbPath, "--out", exportPath, sessID}, &stdout, &stderr, factory)
	if code != 0 {
		t.Fatalf("sessions export exit code = %d (stderr: %s)", code, stderr.String())
	}
	stdout.Reset()
	stderr.Reset()
	code = runWithFactory([]string{"sessions", "import", "--db", dbPath, "--id", "imported-marathon", exportPath}, &stdout, &stderr, factory)
	if code != 0 {
		t.Fatalf("sessions import exit code = %d (stderr: %s)", code, stderr.String())
	}
	importedEvents, err := s.ListEvents(ctx, "imported-marathon", "")
	if err != nil {
		t.Fatalf("ListEvents(imported): %v", err)
	}
	var importedCompacted int
	for _, ev := range importedEvents {
		if ev.Type == loop.EventContextCompacted && ev.Compaction != nil {
			importedCompacted++
		}
	}
	if importedCompacted != compactedEventCount {
		t.Errorf("imported EventContextCompacted count = %d, want %d", importedCompacted, compactedEventCount)
	}
}

func TestCLINoAutoCompactFlagAndPreRunTrigger(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "prerun.db")
	const sessID = "prerun-session"

	// Seed a multi-turn session with large history so pre-run compaction triggers on resume.
	s, err := sqlite.Open(dbPath)
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	ctx := context.Background()
	if _, err := s.CreateSession(ctx, store.Session{ID: sessID, Model: "mock-model"}); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	for i := 0; i < 5; i++ {
		userMsg := provider.NewTextMessage(provider.RoleUser, strings.Repeat("HISTORY_USER_TEXT ", 120))
		rw, err := s.BeginRun(ctx, sessID, store.Run{Model: "mock-model"}, []provider.Message{userMsg})
		if err != nil {
			t.Fatalf("BeginRun %d: %v", i, err)
		}
		reply := provider.NewTextMessage(provider.RoleAssistant, strings.Repeat("HISTORY_ASST_TEXT ", 120))
		rw.Record(loop.Event{Type: loop.EventModelResponse, Step: 1, Response: &provider.Response{Message: reply, StopReason: provider.StopReasonEndTurn, Model: "mock-model"}})
		if err := rw.Finish(ctx, loop.Result{FinalMessage: reply, Steps: 1, StopReason: loop.StopReasonCompleted}, nil); err != nil {
			t.Fatalf("Finish %d: %v", i, err)
		}
	}
	_ = s.Close()

	var summarizeCalls int
	var lastReqMsgs []provider.Message
	factory := func(ctx context.Context, cfg config.Config) (provider.Provider, error) {
		return fakeProvider{
			generate: func(ctx context.Context, req provider.Request) (provider.Response, error) {
				if strings.Contains(req.SystemPrompt, "conversation compactor") {
					summarizeCalls++
					return provider.Response{
						Message:    provider.NewTextMessage(provider.RoleAssistant, "## User Goal & Requirements\nPre-run summary."),
						StopReason: provider.StopReasonEndTurn,
						Model:      "mock-model",
					}, nil
				}
				lastReqMsgs = req.Messages
				return provider.Response{
					Message:    provider.NewTextMessage(provider.RoleAssistant, "ok"),
					StopReason: provider.StopReasonEndTurn,
					Model:      "mock-model",
				}, nil
			},
		}, nil
	}

	// 1. With --no-auto-compact: NO compaction runs despite tiny --context-limit.
	var stdout, stderr bytes.Buffer
	code := runWithFactory([]string{
		"--db", dbPath,
		"--session", sessID,
		"--context-limit", "500",
		"--no-auto-compact",
		"--prompt", "hello without compact",
	}, &stdout, &stderr, factory)
	if code != 0 {
		t.Fatalf("--no-auto-compact exit code = %d (stderr: %s)", code, stderr.String())
	}
	if summarizeCalls != 0 {
		t.Errorf("--no-auto-compact called summarizer %d times, want 0", summarizeCalls)
	}
	if len(lastReqMsgs) != 11 {
		t.Errorf("with --no-auto-compact, req messages = %d, want 11 (uncompacted)", len(lastReqMsgs))
	}

	// 2. Without --no-auto-compact: pre-run auto-compaction triggers before step 1!
	stdout.Reset()
	stderr.Reset()
	code = runWithFactory([]string{
		"--db", dbPath,
		"--session", sessID,
		"--context-limit", "500",
		"--verbose",
		"--prompt", "hello with pre-run compact",
	}, &stdout, &stderr, factory)
	if code != 0 {
		t.Fatalf("pre-run compact exit code = %d (stderr: %s)", code, stderr.String())
	}
	if summarizeCalls == 0 {
		t.Errorf("expected pre-run auto-compaction to invoke summarizer")
	}
	if !strings.Contains(stderr.String(), "[step 0] context_compacted strategy=llm_summary") {
		t.Errorf("expected [step 0] context_compacted in stderr:\n%s", stderr.String())
	}
	if len(lastReqMsgs) == 0 || !strings.Contains(lastReqMsgs[0].Text(), "Pre-run summary.") {
		t.Errorf("expected pre-run compacted summary at index 0, got: %+v", lastReqMsgs[0])
	}
}

func TestCLIAutoCompactVerboseWarningOnSummarizerFailure(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "warn.db")
	const sessID = "warn-session"

	s, err := sqlite.Open(dbPath)
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	ctx := context.Background()
	if _, err := s.CreateSession(ctx, store.Session{ID: sessID, Model: "mock-model"}); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	for i := 0; i < 5; i++ {
		userMsg := provider.NewTextMessage(provider.RoleUser, strings.Repeat("HISTORY_USER_TEXT ", 120))
		rw, err := s.BeginRun(ctx, sessID, store.Run{Model: "mock-model"}, []provider.Message{userMsg})
		if err != nil {
			t.Fatalf("BeginRun %d: %v", i, err)
		}
		reply := provider.NewTextMessage(provider.RoleAssistant, strings.Repeat("HISTORY_ASST_TEXT ", 120))
		rw.Record(loop.Event{Type: loop.EventModelResponse, Step: 1, Response: &provider.Response{Message: reply, StopReason: provider.StopReasonEndTurn, Model: "mock-model"}})
		if err := rw.Finish(ctx, loop.Result{FinalMessage: reply, Steps: 1, StopReason: loop.StopReasonCompleted}, nil); err != nil {
			t.Fatalf("Finish %d: %v", i, err)
		}
	}
	_ = s.Close()

	factory := func(ctx context.Context, cfg config.Config) (provider.Provider, error) {
		return fakeProvider{
			generate: func(ctx context.Context, req provider.Request) (provider.Response, error) {
				if strings.Contains(req.SystemPrompt, "conversation compactor") {
					return provider.Response{}, errors.New("temporary summarizer failure")
				}
				return provider.Response{
					Message:    provider.NewTextMessage(provider.RoleAssistant, "still succeeded"),
					StopReason: provider.StopReasonEndTurn,
					Model:      "mock-model",
				}, nil
			},
		}, nil
	}

	var stdout, stderr bytes.Buffer
	code := runWithFactory([]string{
		"--db", dbPath,
		"--session", sessID,
		"--context-limit", "500",
		"--verbose",
		"--prompt", "continue despite summarizer failure",
	}, &stdout, &stderr, factory)
	if code != 0 {
		t.Fatalf("exit = %d, want 0 (stderr: %s)", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "still succeeded") {
		t.Errorf("stdout = %q, want 'still succeeded'", stdout.String())
	}
	if !strings.Contains(stderr.String(), "warning:") {
		t.Errorf("expected verbose auto-compact warning on stderr, got:\n%s", stderr.String())
	}
}
