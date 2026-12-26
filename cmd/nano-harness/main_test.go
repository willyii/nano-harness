package main

import (
	"bufio"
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

type fakeProvider struct {
	generate func(ctx context.Context, req provider.Request) (provider.Response, error)
}

func (f fakeProvider) Generate(ctx context.Context, req provider.Request) (provider.Response, error) {
	return f.generate(ctx, req)
}

func unsetEnv(t *testing.T, key string) {
	t.Helper()
	orig, existed := os.LookupEnv(key)
	if err := os.Unsetenv(key); err != nil {
		t.Fatalf("unset %s: %v", key, err)
	}
	t.Cleanup(func() {
		if existed {
			_ = os.Setenv(key, orig)
		} else {
			_ = os.Unsetenv(key)
		}
	})
}

func TestRunVersionWithoutAPIKey(t *testing.T) {
	unsetEnv(t, "GEMINI_API_KEY")

	var stdout, stderr bytes.Buffer
	code := run([]string{"--version"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0 (stderr: %s)", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "nano-harness "+version) {
		t.Errorf("stdout = %q, want version string", stdout.String())
	}
}

func TestRunVersionDoesNotLeakSecret(t *testing.T) {
	const secret = "do-not-print-this-key"
	t.Setenv("GEMINI_API_KEY", secret)

	var stdout, stderr bytes.Buffer
	code := run([]string{"--version"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0 (stderr: %s)", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "nano-harness "+version) {
		t.Errorf("stdout = %q, want version string", stdout.String())
	}
	if strings.Contains(stdout.String(), secret) || strings.Contains(stderr.String(), secret) {
		t.Errorf("version output leaked secret")
	}
}

func TestRunHelp(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := run([]string{"--help"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0", code)
	}
	helpText := stderr.String()
	for _, flagName := range []string{"-version", "-env-file", "-prompt", "-model", "-show-thoughts", "-max-steps", "-no-tools", "-verbose", "-trace", "-session", "-db"} {
		if !strings.Contains(helpText, flagName) {
			t.Errorf("help output missing %q:\n%s", flagName, helpText)
		}
	}
}

func TestRunWithEnvFileNeverPrintsSecret(t *testing.T) {
	unsetEnv(t, "GEMINI_API_KEY")
	unsetEnv(t, "GEMINI_MODEL")

	const secret = "env-file-secret-value"
	envPath := filepath.Join(t.TempDir(), ".env")
	content := "GEMINI_API_KEY=" + secret + "\nGEMINI_MODEL=gemini-3.8-flash\n"
	if err := os.WriteFile(envPath, []byte(content), 0o600); err != nil {
		t.Fatalf("write env file: %v", err)
	}

	var stdout, stderr bytes.Buffer
	code := run([]string{"--env-file", envPath}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0 (stderr: %s)", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "model=gemini-3.8-flash") {
		t.Errorf("stdout = %q, want model=gemini-3.8-flash", stdout.String())
	}
	if strings.Contains(stdout.String(), secret) || strings.Contains(stderr.String(), secret) {
		t.Errorf("CLI output leaked secret")
	}
}

func TestRunMalformedEnvFileReturnsError(t *testing.T) {
	envPath := filepath.Join(t.TempDir(), "bad.env")
	if err := os.WriteFile(envPath, []byte("INVALID_LINE\n"), 0o600); err != nil {
		t.Fatalf("write env file: %v", err)
	}

	var stdout, stderr bytes.Buffer
	code := run([]string{"--env-file", envPath}, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("exit code = %d, want 1", code)
	}
	if !strings.Contains(stderr.String(), envPath) {
		t.Errorf("stderr = %q, want reference to %q", stderr.String(), envPath)
	}
}

func TestRunUnknownFlagReturnsUsageError(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := run([]string{"--unknown-flag"}, &stdout, &stderr)
	if code != 2 {
		t.Fatalf("exit code = %d, want 2", code)
	}
}

func TestRunPromptSuccessAndHidesThoughtsByDefault(t *testing.T) {
	missingEnv := filepath.Join(t.TempDir(), "missing.env")
	var gotReq provider.Request
	var gotHasDeadline bool

	factory := func(ctx context.Context, cfg config.Config) (provider.Provider, error) {
		return fakeProvider{
			generate: func(ctx context.Context, req provider.Request) (provider.Response, error) {
				_, gotHasDeadline = ctx.Deadline()
				gotReq = req
				return provider.Response{
					Message: provider.Message{
						Role: provider.RoleAssistant,
						Parts: []provider.Part{
							{Kind: provider.PartThought, Text: "internal reasoning"},
							{Kind: provider.PartText, Text: "pong"},
						},
					},
					StopReason: provider.StopReasonEndTurn,
				}, nil
			},
		}, nil
	}

	var stdout, stderr bytes.Buffer
	code := runWithFactory([]string{"--env-file", missingEnv, "--prompt", "Reply with pong"}, &stdout, &stderr, factory)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0 (stderr: %s)", code, stderr.String())
	}
	if !gotHasDeadline {
		t.Errorf("expected context passed to provider.Generate to have a timeout deadline")
	}
	if gotReq.Model != "" {
		t.Errorf("req.Model = %q, want empty (fallback to provider default)", gotReq.Model)
	}
	if len(gotReq.Messages) != 1 || gotReq.Messages[0].Role != provider.RoleUser || gotReq.Messages[0].Text() != "Reply with pong" {
		t.Errorf("req.Messages = %+v, want single user prompt", gotReq.Messages)
	}
	if stdout.String() != "pong\n" {
		t.Errorf("stdout = %q, want %q", stdout.String(), "pong\n")
	}
	if stderr.String() != "" {
		t.Errorf("stderr = %q, want empty when --show-thoughts is false", stderr.String())
	}
}

func TestRunPromptModelOverrideAndShowThoughts(t *testing.T) {
	missingEnv := filepath.Join(t.TempDir(), "missing.env")
	var gotReq provider.Request

	factory := func(ctx context.Context, cfg config.Config) (provider.Provider, error) {
		return fakeProvider{
			generate: func(ctx context.Context, req provider.Request) (provider.Response, error) {
				gotReq = req
				return provider.Response{
					Message: provider.Message{
						Role: provider.RoleAssistant,
						Parts: []provider.Part{
							{Kind: provider.PartThought, Text: "step 1\nstep 2"},
							{Kind: provider.PartText, Text: "final answer\n"},
						},
					},
					StopReason: provider.StopReasonEndTurn,
				}, nil
			},
		}, nil
	}

	var stdout, stderr bytes.Buffer
	code := runWithFactory(
		[]string{"--env-file", missingEnv, "--prompt", "hi", "--model", "gemini-custom", "--show-thoughts"},
		&stdout,
		&stderr,
		factory,
	)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0 (stderr: %s)", code, stderr.String())
	}
	if gotReq.Model != "gemini-custom" {
		t.Errorf("req.Model = %q, want %q", gotReq.Model, "gemini-custom")
	}
	if stderr.String() != "step 1\nstep 2\n" {
		t.Errorf("stderr = %q, want %q", stderr.String(), "step 1\nstep 2\n")
	}
	if stdout.String() != "final answer\n" {
		t.Errorf("stdout = %q, want %q", stdout.String(), "final answer\n")
	}
}

func TestRunPromptMissingAPIKeyReturnsError(t *testing.T) {
	unsetEnv(t, "GEMINI_API_KEY")
	missingEnv := filepath.Join(t.TempDir(), "missing.env")

	var stdout, stderr bytes.Buffer
	code := run([]string{"--env-file", missingEnv, "--prompt", "hello"}, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("exit code = %d, want 1", code)
	}
	if stdout.Len() != 0 {
		t.Errorf("stdout = %q, want empty", stdout.String())
	}
	if !strings.Contains(stderr.String(), "missing API key") {
		t.Errorf("stderr = %q, want missing API key message", stderr.String())
	}
}

func TestRunPromptProviderErrorDoesNotLeakSecret(t *testing.T) {
	const secret = "super-secret-gemini-key"
	t.Setenv("GEMINI_API_KEY", secret)
	missingEnv := filepath.Join(t.TempDir(), "missing.env")

	factory := func(ctx context.Context, cfg config.Config) (provider.Provider, error) {
		return fakeProvider{
			generate: func(ctx context.Context, req provider.Request) (provider.Response, error) {
				return provider.Response{}, errors.New("simulated upstream failure")
			},
		}, nil
	}

	var stdout, stderr bytes.Buffer
	code := runWithFactory([]string{"--env-file", missingEnv, "--prompt", "hello"}, &stdout, &stderr, factory)
	if code != 1 {
		t.Fatalf("exit code = %d, want 1", code)
	}
	if !strings.Contains(stderr.String(), "simulated upstream failure") {
		t.Errorf("stderr = %q, want provider error", stderr.String())
	}
	if strings.Contains(stdout.String(), secret) || strings.Contains(stderr.String(), secret) {
		t.Errorf("output leaked GEMINI_API_KEY")
	}
}

func TestRunPromptMultiTurnLoopWithLocalToolsAndVerbose(t *testing.T) {
	workDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(workDir, "hello.txt"), []byte("hello from workspace\n"), 0o600); err != nil {
		t.Fatalf("write hello.txt: %v", err)
	}

	origWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	if err := os.Chdir(workDir); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWD) })

	missingEnv := filepath.Join(workDir, "missing.env")
	turn := 0
	var seenToolNames []string

	factory := func(ctx context.Context, cfg config.Config) (provider.Provider, error) {
		return fakeProvider{
			generate: func(ctx context.Context, req provider.Request) (provider.Response, error) {
				turn++
				if turn == 1 {
					for _, td := range req.Tools {
						seenToolNames = append(seenToolNames, td.Name)
					}
					return provider.Response{
						Message: provider.Message{
							Role: provider.RoleAssistant,
							Parts: []provider.Part{
								{Kind: provider.PartThought, Text: "First list workspace files."},
								{
									Kind: provider.PartToolCall,
									ToolCall: &provider.ToolCall{
										ID:   "call-1",
										Name: "list_dir",
										Args: map[string]any{"path": "."},
									},
								},
							},
						},
						StopReason: provider.StopReasonToolCalls,
					}, nil
				}
				if turn == 2 {
					return provider.Response{
						Message: provider.Message{
							Role: provider.RoleAssistant,
							Parts: []provider.Part{
								{Kind: provider.PartThought, Text: "Now read hello.txt."},
								{
									Kind: provider.PartToolCall,
									ToolCall: &provider.ToolCall{
										ID:   "call-2",
										Name: "read_file",
										Args: map[string]any{"path": "hello.txt"},
									},
								},
							},
						},
						StopReason: provider.StopReasonToolCalls,
					}, nil
				}

				// Verify the read_file tool result reached the model.
				lastMsg := req.Messages[len(req.Messages)-1]
				if lastMsg.Role != provider.RoleTool || len(lastMsg.Parts) != 1 || lastMsg.Parts[0].ToolResult == nil {
					t.Errorf("expected tool result message on turn 3, got %+v", lastMsg)
				} else if got, _ := lastMsg.Parts[0].ToolResult.Content["content"].(string); got != "hello from workspace" {
					t.Errorf("read_file content = %q, want %q", got, "hello from workspace")
				}

				return provider.Response{
					Message:    provider.NewTextMessage(provider.RoleAssistant, "Found hello.txt: hello from workspace"),
					StopReason: provider.StopReasonEndTurn,
				}, nil
			},
		}, nil
	}

	var stdout, stderr bytes.Buffer
	code := runWithFactory(
		[]string{"--env-file", missingEnv, "--prompt", "Read hello.txt", "--verbose", "--show-thoughts"},
		&stdout,
		&stderr,
		factory,
	)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0 (stderr: %s)", code, stderr.String())
	}
	if strings.Join(seenToolNames, ",") != "read_file,list_dir,bash" {
		t.Errorf("registered tools = %v, want [read_file list_dir bash]", seenToolNames)
	}
	if stdout.String() != "Found hello.txt: hello from workspace\n" {
		t.Errorf("stdout = %q, want strictly final answer", stdout.String())
	}

	errOut := stderr.String()
	for _, want := range []string{
		"First list workspace files.",
		"[step 1] tool_call list_dir",
		"[step 1] tool_result list_dir (ok)",
		"Now read hello.txt.",
		"[step 2] tool_call read_file",
		"[step 2] tool_result read_file (ok)",
	} {
		if !strings.Contains(errOut, want) {
			t.Errorf("stderr missing %q:\n%s", want, errOut)
		}
	}
}

func TestRunPromptNoToolsDisablesTools(t *testing.T) {
	missingEnv := filepath.Join(t.TempDir(), "missing.env")
	var gotTools []provider.ToolDefinition

	factory := func(ctx context.Context, cfg config.Config) (provider.Provider, error) {
		return fakeProvider{
			generate: func(ctx context.Context, req provider.Request) (provider.Response, error) {
				gotTools = req.Tools
				return provider.Response{
					Message:    provider.NewTextMessage(provider.RoleAssistant, "plain reply"),
					StopReason: provider.StopReasonEndTurn,
				}, nil
			},
		}, nil
	}

	var stdout, stderr bytes.Buffer
	code := runWithFactory(
		[]string{"--env-file", missingEnv, "--prompt", "hi", "--no-tools"},
		&stdout,
		&stderr,
		factory,
	)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0 (stderr: %s)", code, stderr.String())
	}
	if len(gotTools) != 0 {
		t.Errorf("expected no tools with --no-tools, got %d", len(gotTools))
	}
	if stdout.String() != "plain reply\n" {
		t.Errorf("stdout = %q, want %q", stdout.String(), "plain reply\n")
	}
}

func TestRunPromptMaxStepsLimit(t *testing.T) {
	missingEnv := filepath.Join(t.TempDir(), "missing.env")
	turns := 0

	factory := func(ctx context.Context, cfg config.Config) (provider.Provider, error) {
		return fakeProvider{
			generate: func(ctx context.Context, req provider.Request) (provider.Response, error) {
				turns++
				return provider.Response{
					Message: provider.Message{
						Role: provider.RoleAssistant,
						Parts: []provider.Part{
							{
								Kind: provider.PartToolCall,
								ToolCall: &provider.ToolCall{
									ID:   "loop-call",
									Name: "list_dir",
									Args: map[string]any{"path": "."},
								},
							},
						},
					},
					StopReason: provider.StopReasonToolCalls,
				}, nil
			},
		}, nil
	}

	var stdout, stderr bytes.Buffer
	code := runWithFactory(
		[]string{"--env-file", missingEnv, "--prompt", "keep looping", "--max-steps", "2"},
		&stdout,
		&stderr,
		factory,
	)
	if code != 1 {
		t.Fatalf("exit code = %d, want 1", code)
	}
	if turns != 2 {
		t.Errorf("turns = %d, want 2", turns)
	}
	if !strings.Contains(stderr.String(), "maximum step limit") {
		t.Errorf("stderr = %q, want maximum step limit error", stderr.String())
	}
}

func readTraceRecords(t *testing.T, path string) []trace.Record {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read trace file %q: %v", path, err)
	}
	var records []trace.Record
	scanner := bufio.NewScanner(bytes.NewReader(raw))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var rec trace.Record
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("unmarshal trace line %q: %v", line, err)
		}
		records = append(records, rec)
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("scan trace file: %v", err)
	}
	return records
}

func TestRunPromptTraceWithVerboseShowThoughtsAndAppend(t *testing.T) {
	workDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(workDir, "note.txt"), []byte("hello trace\n"), 0o600); err != nil {
		t.Fatalf("write note.txt: %v", err)
	}

	origWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	if err := os.Chdir(workDir); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWD) })

	missingEnv := filepath.Join(workDir, "missing.env")
	tracePath := filepath.Join(workDir, "traces", "conv-001.jsonl")

	// Run 1: multi-turn with tool call + thoughts + verbose + trace.
	turn := 0
	factory1 := func(ctx context.Context, cfg config.Config) (provider.Provider, error) {
		return fakeProvider{
			generate: func(ctx context.Context, req provider.Request) (provider.Response, error) {
				turn++
				if turn == 1 {
					return provider.Response{
						Message: provider.Message{
							Role: provider.RoleAssistant,
							Parts: []provider.Part{
								{Kind: provider.PartThought, Text: "Reading note.txt."},
								{
									Kind: provider.PartToolCall,
									ToolCall: &provider.ToolCall{
										ID:   "call-1",
										Name: "read_file",
										Args: map[string]any{"path": "note.txt"},
									},
								},
							},
						},
						StopReason: provider.StopReasonToolCalls,
					}, nil
				}
				return provider.Response{
					Message:    provider.NewTextMessage(provider.RoleAssistant, "note says: hello trace"),
					StopReason: provider.StopReasonEndTurn,
				}, nil
			},
		}, nil
	}

	var stdout1, stderr1 bytes.Buffer
	code := runWithFactory(
		[]string{"--env-file", missingEnv, "--prompt", "Read note.txt", "--verbose", "--show-thoughts", "--trace", tracePath},
		&stdout1,
		&stderr1,
		factory1,
	)
	if code != 0 {
		t.Fatalf("run 1 exit code = %d, want 0 (stderr: %s)", code, stderr1.String())
	}
	if stdout1.String() != "note says: hello trace\n" {
		t.Errorf("run 1 stdout = %q, want %q", stdout1.String(), "note says: hello trace\n")
	}
	if !strings.Contains(stderr1.String(), "Reading note.txt.") || !strings.Contains(stderr1.String(), "[step 1] tool_call read_file") {
		t.Errorf("run 1 stderr missing expected verbose/thought output:\n%s", stderr1.String())
	}

	run1Records := readTraceRecords(t, tracePath)
	wantRun1Types := []loop.EventType{
		loop.EventRunStarted,
		loop.EventTurnStarted,
		loop.EventModelRequest,
		loop.EventModelResponse,
		loop.EventToolCallStart,
		loop.EventToolCallResult,
		loop.EventTurnStarted,
		loop.EventModelRequest,
		loop.EventModelResponse,
		loop.EventRunCompleted,
	}
	if len(run1Records) != len(wantRun1Types) {
		t.Fatalf("run 1 trace records = %d, want %d", len(run1Records), len(wantRun1Types))
	}
	run1ID := run1Records[0].RunID
	if len(run1ID) != 16 {
		t.Fatalf("run 1 run_id = %q, want 16-char hex", run1ID)
	}
	for i, wantType := range wantRun1Types {
		if run1Records[i].Type != wantType {
			t.Errorf("run 1 record[%d].Type = %q, want %q", i, run1Records[i].Type, wantType)
		}
		if run1Records[i].RunID != run1ID {
			t.Errorf("run 1 record[%d].RunID = %q, want %q", i, run1Records[i].RunID, run1ID)
		}
		if run1Records[i].Seq != i+1 {
			t.Errorf("run 1 record[%d].Seq = %d, want %d", i, run1Records[i].Seq, i+1)
		}
		if run1Records[i].SchemaVersion != trace.SchemaVersion {
			t.Errorf("run 1 record[%d].SchemaVersion = %d, want %d", i, run1Records[i].SchemaVersion, trace.SchemaVersion)
		}
	}
	if run1Records[2].Request == nil || len(run1Records[2].Request.Messages) != 1 || run1Records[2].Request.Messages[0].Text() != "Read note.txt" {
		t.Errorf("run 1 step 1 model_request = %+v, want initial user prompt", run1Records[2].Request)
	}
	if run1Records[7].Request == nil || len(run1Records[7].Request.Messages) != 3 {
		t.Errorf("run 1 step 2 model_request = %+v, want 3 messages", run1Records[7].Request)
	}

	// Run 2: second invocation appends to the same conversation trace file with a new run_id.
	factory2 := func(ctx context.Context, cfg config.Config) (provider.Provider, error) {
		return fakeProvider{
			generate: func(ctx context.Context, req provider.Request) (provider.Response, error) {
				return provider.Response{
					Message:    provider.NewTextMessage(provider.RoleAssistant, "second reply"),
					StopReason: provider.StopReasonEndTurn,
				}, nil
			},
		}, nil
	}

	var stdout2, stderr2 bytes.Buffer
	code = runWithFactory(
		[]string{"--env-file", missingEnv, "--prompt", "Follow up", "--no-tools", "--trace", tracePath},
		&stdout2,
		&stderr2,
		factory2,
	)
	if code != 0 {
		t.Fatalf("run 2 exit code = %d, want 0 (stderr: %s)", code, stderr2.String())
	}

	allRecords := readTraceRecords(t, tracePath)
	// Run 1 had 10 records; Run 2 (single turn) has 5 records.
	if len(allRecords) != 15 {
		t.Fatalf("total appended records = %d, want 15", len(allRecords))
	}
	run2ID := allRecords[10].RunID
	if run2ID == "" || run2ID == run1ID {
		t.Fatalf("run 2 run_id = %q, want distinct from run 1 (%q)", run2ID, run1ID)
	}
	if allRecords[10].Seq != 1 || allRecords[14].Seq != 5 {
		t.Errorf("run 2 seq range = [%d..%d], want [1..5]", allRecords[10].Seq, allRecords[14].Seq)
	}
}

func TestRunSessionCreateAndResumeWithFollowUpPrompt(t *testing.T) {
	workDir := t.TempDir()
	missingEnv := filepath.Join(workDir, "missing.env")
	sessionPath := filepath.Join(workDir, "sessions", "conv.jsonl")

	// Run 1: create new session.
	var run1Messages []provider.Message
	factory1 := func(ctx context.Context, cfg config.Config) (provider.Provider, error) {
		return fakeProvider{
			generate: func(ctx context.Context, req provider.Request) (provider.Response, error) {
				run1Messages = req.Messages
				return provider.Response{
					Message: provider.Message{
						Role: provider.RoleAssistant,
						Parts: []provider.Part{
							{Kind: provider.PartThought, Text: "remembering MANGO", ThoughtSignature: []byte{0x01, 0x02}},
							{Kind: provider.PartText, Text: "Understood, code word is MANGO."},
						},
					},
					StopReason: provider.StopReasonEndTurn,
				}, nil
			},
		}, nil
	}

	var stdout1, stderr1 bytes.Buffer
	code := runWithFactory(
		[]string{"--env-file", missingEnv, "--no-tools", "--session", sessionPath, "--prompt", "Remember the code word: MANGO."},
		&stdout1,
		&stderr1,
		factory1,
	)
	if code != 0 {
		t.Fatalf("run 1 exit code = %d, want 0 (stderr: %s)", code, stderr1.String())
	}
	if stdout1.String() != "Understood, code word is MANGO.\n" {
		t.Errorf("run 1 stdout = %q, want %q", stdout1.String(), "Understood, code word is MANGO.\n")
	}
	if len(run1Messages) != 1 || run1Messages[0].Text() != "Remember the code word: MANGO." {
		t.Fatalf("run 1 messages = %+v, want 1 initial user message", run1Messages)
	}

	// Run 2: resume with follow-up prompt.
	var run2Messages []provider.Message
	factory2 := func(ctx context.Context, cfg config.Config) (provider.Provider, error) {
		return fakeProvider{
			generate: func(ctx context.Context, req provider.Request) (provider.Response, error) {
				run2Messages = req.Messages
				return provider.Response{
					Message:    provider.NewTextMessage(provider.RoleAssistant, "MANGO"),
					StopReason: provider.StopReasonEndTurn,
				}, nil
			},
		}, nil
	}

	var stdout2, stderr2 bytes.Buffer
	code = runWithFactory(
		[]string{"--env-file", missingEnv, "--no-tools", "--session", sessionPath, "--prompt", "What was the code word?"},
		&stdout2,
		&stderr2,
		factory2,
	)
	if code != 0 {
		t.Fatalf("run 2 exit code = %d, want 0 (stderr: %s)", code, stderr2.String())
	}
	if stdout2.String() != "MANGO\n" {
		t.Errorf("run 2 stdout = %q, want %q", stdout2.String(), "MANGO\n")
	}
	if len(run2Messages) != 3 {
		t.Fatalf("run 2 messages len = %d, want 3 (got %+v)", len(run2Messages), run2Messages)
	}
	if run2Messages[0].Role != provider.RoleUser || run2Messages[0].Text() != "Remember the code word: MANGO." {
		t.Errorf("run 2 msg[0] = %+v", run2Messages[0])
	}
	if run2Messages[1].Role != provider.RoleAssistant || run2Messages[1].Text() != "Understood, code word is MANGO." {
		t.Errorf("run 2 msg[1] = %+v", run2Messages[1])
	}
	if !bytes.Equal(run2Messages[1].Parts[0].ThoughtSignature, []byte{0x01, 0x02}) {
		t.Errorf("run 2 msg[1] thought signature = %x, want 0102", run2Messages[1].Parts[0].ThoughtSignature)
	}
	if run2Messages[2].Role != provider.RoleUser || run2Messages[2].Text() != "What was the code word?" {
		t.Errorf("run 2 msg[2] = %+v", run2Messages[2])
	}
}

func TestRunSessionResumeAfterMaxStepsWithoutPrompt(t *testing.T) {
	workDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(workDir, "item.txt"), []byte("payload\n"), 0o600); err != nil {
		t.Fatalf("write item.txt: %v", err)
	}

	origWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	if err := os.Chdir(workDir); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWD) })

	missingEnv := filepath.Join(workDir, "missing.env")
	sessionPath := filepath.Join(workDir, "maxsteps.jsonl")

	// Run 1: hits --max-steps 1 after executing read_file tool call.
	factory1 := func(ctx context.Context, cfg config.Config) (provider.Provider, error) {
		return fakeProvider{
			generate: func(ctx context.Context, req provider.Request) (provider.Response, error) {
				return provider.Response{
					Message: provider.Message{
						Role: provider.RoleAssistant,
						Parts: []provider.Part{
							{
								Kind: provider.PartToolCall,
								ToolCall: &provider.ToolCall{
									ID:   "call-1",
									Name: "read_file",
									Args: map[string]any{"path": "item.txt"},
								},
							},
						},
					},
					StopReason: provider.StopReasonToolCalls,
				}, nil
			},
		}, nil
	}

	var stdout1, stderr1 bytes.Buffer
	code := runWithFactory(
		[]string{"--env-file", missingEnv, "--session", sessionPath, "--max-steps", "1", "--prompt", "Read item.txt"},
		&stdout1,
		&stderr1,
		factory1,
	)
	if code != 1 {
		t.Fatalf("run 1 exit code = %d, want 1", code)
	}
	wantHint := "hint: session saved to " + sessionPath + "; resume with: nano-harness --session " + sessionPath
	if !strings.Contains(stderr1.String(), wantHint) {
		t.Errorf("run 1 stderr = %q, want hint %q", stderr1.String(), wantHint)
	}

	// Run 2: resume without --prompt; provider receives RoleTool tail and completes.
	var run2Messages []provider.Message
	factory2 := func(ctx context.Context, cfg config.Config) (provider.Provider, error) {
		return fakeProvider{
			generate: func(ctx context.Context, req provider.Request) (provider.Response, error) {
				run2Messages = req.Messages
				return provider.Response{
					Message:    provider.NewTextMessage(provider.RoleAssistant, "item.txt contains payload"),
					StopReason: provider.StopReasonEndTurn,
				}, nil
			},
		}, nil
	}

	var stdout2, stderr2 bytes.Buffer
	code = runWithFactory(
		[]string{"--env-file", missingEnv, "--session", sessionPath},
		&stdout2,
		&stderr2,
		factory2,
	)
	if code != 0 {
		t.Fatalf("run 2 exit code = %d, want 0 (stderr: %s)", code, stderr2.String())
	}
	if stdout2.String() != "item.txt contains payload\n" {
		t.Errorf("run 2 stdout = %q, want %q", stdout2.String(), "item.txt contains payload\n")
	}
	if len(run2Messages) != 3 {
		t.Fatalf("run 2 messages len = %d, want 3 (got %+v)", len(run2Messages), run2Messages)
	}
	if run2Messages[2].Role != provider.RoleTool {
		t.Fatalf("run 2 last message role = %q, want %q", run2Messages[2].Role, provider.RoleTool)
	}
	if got, _ := run2Messages[2].Parts[0].ToolResult.Content["content"].(string); got != "payload" {
		t.Errorf("run 2 tool result content = %q, want %q", got, "payload")
	}
}

func TestRunSessionErrorCases(t *testing.T) {
	workDir := t.TempDir()
	missingEnv := filepath.Join(workDir, "missing.env")
	unusedFactory := func(ctx context.Context, cfg config.Config) (provider.Provider, error) {
		t.Fatal("provider factory should not be called")
		return nil, nil
	}

	t.Run("mutually exclusive with trace", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := runWithFactory(
			[]string{"--env-file", missingEnv, "--session", "a.jsonl", "--trace", "b.jsonl", "--prompt", "hi"},
			&stdout,
			&stderr,
			unusedFactory,
		)
		if code != 2 {
			t.Fatalf("exit code = %d, want 2", code)
		}
		if !strings.Contains(stderr.String(), "mutually exclusive") {
			t.Errorf("stderr = %q, want mutual exclusion error", stderr.String())
		}
	})

	t.Run("empty prompt on new session", func(t *testing.T) {
		newSession := filepath.Join(workDir, "new.jsonl")
		var stdout, stderr bytes.Buffer
		code := runWithFactory(
			[]string{"--env-file", missingEnv, "--session", newSession},
			&stdout,
			&stderr,
			unusedFactory,
		)
		if code != 2 {
			t.Fatalf("exit code = %d, want 2", code)
		}
		if !strings.Contains(stderr.String(), "--prompt is required") {
			t.Errorf("stderr = %q, want --prompt required error", stderr.String())
		}
	})

	t.Run("empty prompt on completed assistant turn", func(t *testing.T) {
		doneSession := filepath.Join(workDir, "done.jsonl")
		w, err := trace.OpenFile(doneSession, "run-done")
		if err != nil {
			t.Fatalf("OpenFile: %v", err)
		}
		w.Record(loop.Event{
			Type:    loop.EventModelRequest,
			Step:    1,
			Request: &provider.Request{Messages: []provider.Message{provider.NewTextMessage(provider.RoleUser, "hi")}},
		})
		w.Record(loop.Event{
			Type:     loop.EventModelResponse,
			Step:     1,
			Response: &provider.Response{Message: provider.NewTextMessage(provider.RoleAssistant, "hello"), StopReason: provider.StopReasonEndTurn},
		})
		if err := w.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		var stdout, stderr bytes.Buffer
		code := runWithFactory(
			[]string{"--env-file", missingEnv, "--session", doneSession},
			&stdout,
			&stderr,
			unusedFactory,
		)
		if code != 2 {
			t.Fatalf("exit code = %d, want 2", code)
		}
		if !strings.Contains(stderr.String(), "pass --prompt to continue") {
			t.Errorf("stderr = %q, want assistant-ended error", stderr.String())
		}
	})

	t.Run("corrupted session file fails fast", func(t *testing.T) {
		corruptSession := filepath.Join(workDir, "corrupt.jsonl")
		if err := os.WriteFile(corruptSession, []byte("not-json\n"), 0o600); err != nil {
			t.Fatalf("write corrupt file: %v", err)
		}
		var stdout, stderr bytes.Buffer
		code := runWithFactory(
			[]string{"--env-file", missingEnv, "--session", corruptSession, "--prompt", "hi"},
			&stdout,
			&stderr,
			unusedFactory,
		)
		if code != 1 {
			t.Fatalf("exit code = %d, want 1", code)
		}
		if !strings.Contains(stderr.String(), "line 1") {
			t.Errorf("stderr = %q, want line number in error", stderr.String())
		}
	})
}

func TestRunSQLiteSessionCreateAndMultiTurnResume(t *testing.T) {
	workDir := t.TempDir()
	missingEnv := filepath.Join(workDir, "missing.env")
	dbPath := filepath.Join(workDir, "data", "test.db")

	// Run 1: create new SQLite session with thought + signature.
	var run1Messages []provider.Message
	factory1 := func(ctx context.Context, cfg config.Config) (provider.Provider, error) {
		return fakeProvider{
			generate: func(ctx context.Context, req provider.Request) (provider.Response, error) {
				run1Messages = req.Messages
				return provider.Response{
					Message: provider.Message{
						Role: provider.RoleAssistant,
						Parts: []provider.Part{
							{Kind: provider.PartThought, Text: "storing MANGO", ThoughtSignature: []byte{0x0a, 0x0b, 0x0c}},
							{Kind: provider.PartText, Text: "Got it, code word is MANGO."},
						},
					},
					StopReason: provider.StopReasonEndTurn,
					Usage:      provider.Usage{InputTokens: 10, OutputTokens: 5, TotalTokens: 15},
					Model:      "gemini-test",
				}, nil
			},
		}, nil
	}

	var stdout1, stderr1 bytes.Buffer
	code := runWithFactory(
		[]string{"--env-file", missingEnv, "--no-tools", "--db", dbPath, "--session", "demo", "--prompt", "Remember code word: MANGO."},
		&stdout1,
		&stderr1,
		factory1,
	)
	if code != 0 {
		t.Fatalf("run 1 exit code = %d, want 0 (stderr: %s)", code, stderr1.String())
	}
	if stdout1.String() != "Got it, code word is MANGO.\n" {
		t.Errorf("run 1 stdout = %q, want %q", stdout1.String(), "Got it, code word is MANGO.\n")
	}
	if len(run1Messages) != 1 || run1Messages[0].Text() != "Remember code word: MANGO." {
		t.Fatalf("run 1 messages = %+v, want 1 initial user message", run1Messages)
	}

	// Run 2: resume the same SQLite session with a follow-up prompt.
	var run2Messages []provider.Message
	factory2 := func(ctx context.Context, cfg config.Config) (provider.Provider, error) {
		return fakeProvider{
			generate: func(ctx context.Context, req provider.Request) (provider.Response, error) {
				run2Messages = req.Messages
				return provider.Response{
					Message:    provider.NewTextMessage(provider.RoleAssistant, "MANGO"),
					StopReason: provider.StopReasonEndTurn,
					Usage:      provider.Usage{InputTokens: 20, OutputTokens: 3, TotalTokens: 23},
					Model:      "gemini-test",
				}, nil
			},
		}, nil
	}

	var stdout2, stderr2 bytes.Buffer
	code = runWithFactory(
		[]string{"--env-file", missingEnv, "--no-tools", "--db", dbPath, "--session", "demo", "--prompt", "What was the code word?"},
		&stdout2,
		&stderr2,
		factory2,
	)
	if code != 0 {
		t.Fatalf("run 2 exit code = %d, want 0 (stderr: %s)", code, stderr2.String())
	}
	if stdout2.String() != "MANGO\n" {
		t.Errorf("run 2 stdout = %q, want %q", stdout2.String(), "MANGO\n")
	}
	if len(run2Messages) != 3 {
		t.Fatalf("run 2 messages len = %d, want 3 (got %+v)", len(run2Messages), run2Messages)
	}
	if run2Messages[0].Role != provider.RoleUser || run2Messages[0].Text() != "Remember code word: MANGO." {
		t.Errorf("run 2 msg[0] = %+v", run2Messages[0])
	}
	if run2Messages[1].Role != provider.RoleAssistant || run2Messages[1].Text() != "Got it, code word is MANGO." {
		t.Errorf("run 2 msg[1] = %+v", run2Messages[1])
	}
	if run2Messages[1].Parts[0].Kind != provider.PartThought || run2Messages[1].Parts[0].Text != "storing MANGO" {
		t.Errorf("run 2 msg[1] thought part = %+v", run2Messages[1].Parts[0])
	}
	if !bytes.Equal(run2Messages[1].Parts[0].ThoughtSignature, []byte{0x0a, 0x0b, 0x0c}) {
		t.Errorf("run 2 msg[1] thought signature = %x, want 0a0b0c", run2Messages[1].Parts[0].ThoughtSignature)
	}
	if run2Messages[2].Role != provider.RoleUser || run2Messages[2].Text() != "What was the code word?" {
		t.Errorf("run 2 msg[2] = %+v", run2Messages[2])
	}

	// Verify persisted SQLite rows in sessions, runs, messages, and events.
	st, err := sqlite.Open(dbPath)
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	ctx := context.Background()
	sess, err := st.GetSession(ctx, "demo")
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	if sess.RunCount != 2 {
		t.Errorf("sess.RunCount = %d, want 2", sess.RunCount)
	}

	runs, err := st.ListRuns(ctx, "demo")
	if err != nil {
		t.Fatalf("ListRuns: %v", err)
	}
	if len(runs) != 2 {
		t.Fatalf("len(runs) = %d, want 2", len(runs))
	}
	for i, r := range runs {
		if r.FinishedAt == nil {
			t.Errorf("run[%d].FinishedAt is nil", i)
		}
		if r.StopReason != loop.StopReasonCompleted {
			t.Errorf("run[%d].StopReason = %q, want %q", i, r.StopReason, loop.StopReasonCompleted)
		}
	}

	hist, err := st.LoadHistory(ctx, "demo")
	if err != nil {
		t.Fatalf("LoadHistory: %v", err)
	}
	if len(hist) != 4 {
		t.Fatalf("len(history) = %d, want 4", len(hist))
	}

	events, err := st.ListEvents(ctx, "demo", "")
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	// Each single-turn run emits 5 events: run_started, turn_started, model_request, model_response, run_completed.
	if len(events) != 10 {
		t.Fatalf("len(events) = %d, want 10", len(events))
	}
	// Verify run 2 model_request reconstructed all 3 messages losslessly.
	var run2Req *provider.Request
	for _, ev := range events {
		if ev.RunID == runs[1].ID && ev.Type == loop.EventModelRequest {
			run2Req = ev.Request
		}
	}
	if run2Req == nil || len(run2Req.Messages) != 3 {
		t.Fatalf("reconstructed run 2 request = %+v, want 3 messages", run2Req)
	}
}

func TestRunSQLiteSessionResumeAfterMaxStepsWithoutPrompt(t *testing.T) {
	workDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(workDir, "item.txt"), []byte("sqlite payload\n"), 0o600); err != nil {
		t.Fatalf("write item.txt: %v", err)
	}

	origWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	if err := os.Chdir(workDir); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWD) })

	missingEnv := filepath.Join(workDir, "missing.env")
	dbPath := filepath.Join(workDir, "sessions.db")

	// Run 1: hits --max-steps 1 after executing read_file tool call.
	factory1 := func(ctx context.Context, cfg config.Config) (provider.Provider, error) {
		return fakeProvider{
			generate: func(ctx context.Context, req provider.Request) (provider.Response, error) {
				return provider.Response{
					Message: provider.Message{
						Role: provider.RoleAssistant,
						Parts: []provider.Part{
							{
								Kind: provider.PartToolCall,
								ToolCall: &provider.ToolCall{
									ID:   "call-1",
									Name: "read_file",
									Args: map[string]any{"path": "item.txt"},
								},
							},
						},
					},
					StopReason: provider.StopReasonToolCalls,
				}, nil
			},
		}, nil
	}

	var stdout1, stderr1 bytes.Buffer
	code := runWithFactory(
		[]string{"--env-file", missingEnv, "--db", dbPath, "--session", "maxsteps-demo", "--max-steps", "1", "--prompt", "Read item.txt"},
		&stdout1,
		&stderr1,
		factory1,
	)
	if code != 1 {
		t.Fatalf("run 1 exit code = %d, want 1", code)
	}
	if !strings.Contains(stderr1.String(), "--session maxsteps-demo") {
		t.Errorf("run 1 stderr = %q, want resume hint for maxsteps-demo", stderr1.String())
	}

	// Run 2: resume without --prompt; provider receives RoleTool tail and completes.
	var run2Messages []provider.Message
	factory2 := func(ctx context.Context, cfg config.Config) (provider.Provider, error) {
		return fakeProvider{
			generate: func(ctx context.Context, req provider.Request) (provider.Response, error) {
				run2Messages = req.Messages
				return provider.Response{
					Message:    provider.NewTextMessage(provider.RoleAssistant, "item.txt has sqlite payload"),
					StopReason: provider.StopReasonEndTurn,
				}, nil
			},
		}, nil
	}

	var stdout2, stderr2 bytes.Buffer
	code = runWithFactory(
		[]string{"--env-file", missingEnv, "--db", dbPath, "--session", "maxsteps-demo"},
		&stdout2,
		&stderr2,
		factory2,
	)
	if code != 0 {
		t.Fatalf("run 2 exit code = %d, want 0 (stderr: %s)", code, stderr2.String())
	}
	if stdout2.String() != "item.txt has sqlite payload\n" {
		t.Errorf("run 2 stdout = %q, want %q", stdout2.String(), "item.txt has sqlite payload\n")
	}
	if len(run2Messages) != 3 {
		t.Fatalf("run 2 messages len = %d, want 3 (got %+v)", len(run2Messages), run2Messages)
	}
	if run2Messages[2].Role != provider.RoleTool {
		t.Fatalf("run 2 last message role = %q, want %q", run2Messages[2].Role, provider.RoleTool)
	}
	if got, _ := run2Messages[2].Parts[0].ToolResult.Content["content"].(string); got != "sqlite payload" {
		t.Errorf("run 2 tool result content = %q, want %q", got, "sqlite payload")
	}
}

func TestRunSQLiteSessionCombinedWithTrace(t *testing.T) {
	workDir := t.TempDir()
	missingEnv := filepath.Join(workDir, "missing.env")
	dbPath := filepath.Join(workDir, "sessions.db")
	tracePath := filepath.Join(workDir, "traces", "tee.jsonl")

	factory := func(ctx context.Context, cfg config.Config) (provider.Provider, error) {
		return fakeProvider{
			generate: func(ctx context.Context, req provider.Request) (provider.Response, error) {
				return provider.Response{
					Message:    provider.NewTextMessage(provider.RoleAssistant, "teed reply"),
					StopReason: provider.StopReasonEndTurn,
				}, nil
			},
		}, nil
	}

	var stdout, stderr bytes.Buffer
	code := runWithFactory(
		[]string{"--env-file", missingEnv, "--no-tools", "--db", dbPath, "--session", "tee-session", "--trace", tracePath, "--prompt", "hello tee"},
		&stdout,
		&stderr,
		factory,
	)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0 (stderr: %s)", code, stderr.String())
	}
	if stdout.String() != "teed reply\n" {
		t.Errorf("stdout = %q, want %q", stdout.String(), "teed reply\n")
	}

	// Verify SQLite recorded the session and events.
	st, err := sqlite.Open(dbPath)
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	events, err := st.ListEvents(context.Background(), "tee-session", "")
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	if len(events) != 5 {
		t.Fatalf("sqlite events = %d, want 5", len(events))
	}

	// Verify JSONL trace file also recorded the exact same run events.
	traceRecords := readTraceRecords(t, tracePath)
	if len(traceRecords) != 5 {
		t.Fatalf("trace records = %d, want 5", len(traceRecords))
	}
	if traceRecords[2].Type != loop.EventModelRequest || traceRecords[2].Request == nil || traceRecords[2].Request.Messages[0].Text() != "hello tee" {
		t.Errorf("trace model_request = %+v", traceRecords[2])
	}
}

func TestRunStatelessAndLegacyJSONLDoNotCreateSQLiteDB(t *testing.T) {
	workDir := t.TempDir()
	missingEnv := filepath.Join(workDir, "missing.env")

	factory := func(ctx context.Context, cfg config.Config) (provider.Provider, error) {
		return fakeProvider{
			generate: func(ctx context.Context, req provider.Request) (provider.Response, error) {
				return provider.Response{
					Message:    provider.NewTextMessage(provider.RoleAssistant, "ok"),
					StopReason: provider.StopReasonEndTurn,
				}, nil
			},
		}, nil
	}

	t.Run("stateless prompt does not create db", func(t *testing.T) {
		dbPath := filepath.Join(workDir, "stateless.db")
		var stdout, stderr bytes.Buffer
		code := runWithFactory(
			[]string{"--env-file", missingEnv, "--no-tools", "--db", dbPath, "--prompt", "hi"},
			&stdout,
			&stderr,
			factory,
		)
		if code != 0 {
			t.Fatalf("exit code = %d, want 0 (stderr: %s)", code, stderr.String())
		}
		if _, err := os.Stat(dbPath); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("expected %s not to exist for stateless run, stat err = %v", dbPath, err)
		}
	})

	t.Run("legacy jsonl session does not create db", func(t *testing.T) {
		dbPath := filepath.Join(workDir, "legacy-unused.db")
		legacyPath := filepath.Join(workDir, "legacy.jsonl")
		var stdout, stderr bytes.Buffer
		code := runWithFactory(
			[]string{"--env-file", missingEnv, "--no-tools", "--db", dbPath, "--session", legacyPath, "--prompt", "hi legacy"},
			&stdout,
			&stderr,
			factory,
		)
		if code != 0 {
			t.Fatalf("exit code = %d, want 0 (stderr: %s)", code, stderr.String())
		}
		if _, err := os.Stat(dbPath); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("expected %s not to exist for legacy JSONL session, stat err = %v", dbPath, err)
		}
		records := readTraceRecords(t, legacyPath)
		if len(records) != 5 {
			t.Errorf("legacy jsonl records = %d, want 5", len(records))
		}
	})

	t.Run("legacy jsonl session with trace returns exit 2", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := runWithFactory(
			[]string{"--env-file", missingEnv, "--session", "legacy.jsonl", "--trace", "other.jsonl", "--prompt", "hi"},
			&stdout,
			&stderr,
			func(ctx context.Context, cfg config.Config) (provider.Provider, error) {
				t.Fatal("provider factory should not be called")
				return nil, nil
			},
		)
		if code != 2 {
			t.Fatalf("exit code = %d, want 2", code)
		}
		if !strings.Contains(stderr.String(), "mutually exclusive") {
			t.Errorf("stderr = %q, want mutual exclusion error", stderr.String())
		}
	})
}

func TestRunSQLiteSessionValidationAndErrorCases(t *testing.T) {
	workDir := t.TempDir()
	missingEnv := filepath.Join(workDir, "missing.env")
	unusedFactory := func(ctx context.Context, cfg config.Config) (provider.Provider, error) {
		t.Fatal("provider factory should not be called")
		return nil, nil
	}

	invalidIDs := []struct {
		name string
		val  string
	}{
		{name: "empty", val: ""},
		{name: "whitespace only", val: "   "},
		{name: "control newline", val: "bad\nid"},
		{name: "control nul", val: "bad\x00id"},
		{name: "too long", val: strings.Repeat("a", 129)},
	}

	for _, tc := range invalidIDs {
		t.Run("invalid session id: "+tc.name, func(t *testing.T) {
			dbPath := filepath.Join(workDir, "invalid-"+tc.name+".db")
			var stdout, stderr bytes.Buffer
			code := runWithFactory(
				[]string{"--env-file", missingEnv, "--db", dbPath, "--session", tc.val, "--prompt", "hi"},
				&stdout,
				&stderr,
				unusedFactory,
			)
			if code != 2 {
				t.Fatalf("exit code = %d, want 2 (stderr: %s)", code, stderr.String())
			}
			if _, err := os.Stat(dbPath); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("expected db %s not to be created on invalid session ID", dbPath)
			}
		})
	}

	t.Run("new sqlite session without prompt fails without creating empty session", func(t *testing.T) {
		dbPath := filepath.Join(workDir, "no-empty.db")
		var stdout, stderr bytes.Buffer
		code := runWithFactory(
			[]string{"--env-file", missingEnv, "--db", dbPath, "--session", "empty-check"},
			&stdout,
			&stderr,
			unusedFactory,
		)
		if code != 2 {
			t.Fatalf("exit code = %d, want 2 (stderr: %s)", code, stderr.String())
		}
		if !strings.Contains(stderr.String(), "--prompt is required") {
			t.Errorf("stderr = %q, want --prompt required error", stderr.String())
		}
		st, err := sqlite.Open(dbPath)
		if err != nil {
			t.Fatalf("sqlite.Open: %v", err)
		}
		defer func() { _ = st.Close() }()
		if _, err := st.GetSession(context.Background(), "empty-check"); !errors.Is(err, store.ErrSessionNotFound) {
			t.Errorf("GetSession err = %v, want store.ErrSessionNotFound", err)
		}
	})
}

func TestRunCLIFlagAndErrorEdgeCases(t *testing.T) {
	workDir := t.TempDir()
	missingEnv := filepath.Join(workDir, "missing.env")
	unusedFactory := func(ctx context.Context, cfg config.Config) (provider.Provider, error) {
		t.Fatal("provider factory should not be called")
		return nil, nil
	}

	t.Run("invalid --max-steps exits 2", func(t *testing.T) {
		for _, val := range []string{"0", "-3"} {
			var stdout, stderr bytes.Buffer
			code := runWithFactory(
				[]string{"--env-file", missingEnv, "--max-steps", val, "--prompt", "hi"},
				&stdout,
				&stderr,
				unusedFactory,
			)
			if code != 2 {
				t.Errorf("--max-steps %s: exit = %d, want 2 (stderr: %s)", val, code, stderr.String())
			}
			if !strings.Contains(stderr.String(), "--max-steps must be greater than 0") {
				t.Errorf("--max-steps %s: stderr = %q", val, stderr.String())
			}
		}
	})

	t.Run("provider factory generic error exits 1", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := runWithFactory(
			[]string{"--env-file", missingEnv, "--no-tools", "--prompt", "hi"},
			&stdout,
			&stderr,
			func(ctx context.Context, cfg config.Config) (provider.Provider, error) {
				return nil, errors.New("backend init failed")
			},
		)
		if code != 1 {
			t.Fatalf("exit = %d, want 1", code)
		}
		if !strings.Contains(stderr.String(), "backend init failed") {
			t.Errorf("stderr = %q, want backend init failed", stderr.String())
		}
	})

	t.Run("unopenable --trace path exits 1", func(t *testing.T) {
		dirPath := t.TempDir()
		var stdout, stderr bytes.Buffer
		code := runWithFactory(
			[]string{"--env-file", missingEnv, "--no-tools", "--trace", dirPath, "--prompt", "hi"},
			&stdout,
			&stderr,
			func(ctx context.Context, cfg config.Config) (provider.Provider, error) {
				return fakeProvider{
					generate: func(ctx context.Context, req provider.Request) (provider.Response, error) {
						t.Fatal("provider should not be called if trace fails to open")
						return provider.Response{}, nil
					},
				}, nil
			},
		)
		if code != 1 {
			t.Fatalf("exit = %d, want 1 (stderr: %s)", code, stderr.String())
		}
	})

	t.Run("unopenable --db directory exits 1", func(t *testing.T) {
		dirPath := t.TempDir()
		var stdout, stderr bytes.Buffer
		code := runWithFactory(
			[]string{"--env-file", missingEnv, "--no-tools", "--db", dirPath, "--session", "s1", "--prompt", "hi"},
			&stdout,
			&stderr,
			unusedFactory,
		)
		if code != 1 {
			t.Fatalf("exit = %d, want 1 (stderr: %s)", code, stderr.String())
		}
	})

	t.Run("verbose logs tool error status and empty tool args", func(t *testing.T) {
		origWD, err := os.Getwd()
		if err != nil {
			t.Fatalf("Getwd: %v", err)
		}
		if err := os.Chdir(workDir); err != nil {
			t.Fatalf("Chdir: %v", err)
		}
		t.Cleanup(func() { _ = os.Chdir(origWD) })

		step := 0
		factory := func(ctx context.Context, cfg config.Config) (provider.Provider, error) {
			return fakeProvider{
				generate: func(ctx context.Context, req provider.Request) (provider.Response, error) {
					step++
					if step == 1 {
						return provider.Response{
							Message: provider.Message{
								Role: provider.RoleAssistant,
								Parts: []provider.Part{{
									Kind:     provider.PartToolCall,
									ToolCall: &provider.ToolCall{ID: "c1", Name: "read_file", Args: map[string]any{}},
								}},
							},
							StopReason: provider.StopReasonToolCalls,
						}, nil
					}
					return provider.Response{
						Message:    provider.NewTextMessage(provider.RoleAssistant, "handled tool error"),
						StopReason: provider.StopReasonEndTurn,
					}, nil
				},
			}, nil
		}

		var stdout, stderr bytes.Buffer
		code := runWithFactory(
			[]string{"--env-file", missingEnv, "--verbose", "--prompt", "read missing"},
			&stdout,
			&stderr,
			factory,
		)
		if code != 0 {
			t.Fatalf("exit = %d, want 0 (stderr: %s)", code, stderr.String())
		}
		if !strings.Contains(stderr.String(), "[step 1] tool_call read_file {}") {
			t.Errorf("expected empty args {} in verbose stderr, got:\n%s", stderr.String())
		}
		if !strings.Contains(stderr.String(), "[step 1] tool_result read_file (error)") {
			t.Errorf("expected tool_result (error) in verbose stderr, got:\n%s", stderr.String())
		}
	})

	t.Run("sqlite max-steps hint without --db flag uses NANO_HARNESS_DB", func(t *testing.T) {
		dbPath := filepath.Join(workDir, "env-max-steps.db")
		t.Setenv("NANO_HARNESS_DB", dbPath)

		origWD, err := os.Getwd()
		if err != nil {
			t.Fatalf("Getwd: %v", err)
		}
		if err := os.Chdir(workDir); err != nil {
			t.Fatalf("Chdir: %v", err)
		}
		t.Cleanup(func() { _ = os.Chdir(origWD) })

		factory := func(ctx context.Context, cfg config.Config) (provider.Provider, error) {
			return fakeProvider{
				generate: func(ctx context.Context, req provider.Request) (provider.Response, error) {
					return provider.Response{
						Message: provider.Message{
							Role: provider.RoleAssistant,
							Parts: []provider.Part{{
								Kind:     provider.PartToolCall,
								ToolCall: &provider.ToolCall{ID: "c1", Name: "list_dir", Args: map[string]any{"path": "."}},
							}},
						},
						StopReason: provider.StopReasonToolCalls,
					}, nil
				},
			}, nil
		}

		var stdout, stderr bytes.Buffer
		code := runWithFactory(
			[]string{"--env-file", missingEnv, "--session", "env-sess", "--max-steps", "1", "--prompt", "loop"},
			&stdout,
			&stderr,
			factory,
		)
		if code != 1 {
			t.Fatalf("exit = %d, want 1 (stderr: %s)", code, stderr.String())
		}
		if !strings.Contains(stderr.String(), `resume with: nano-harness --session env-sess`) {
			t.Errorf("expected resume hint without --db flag, got:\n%s", stderr.String())
		}
	})

	t.Run("formatToolArgs edge cases", func(t *testing.T) {
		if got := formatToolArgs(nil); got != "{}" {
			t.Errorf("formatToolArgs(nil) = %q, want {}", got)
		}
		if got := formatToolArgs(map[string]any{"bad": make(chan int)}); !strings.Contains(got, "bad:") {
			t.Errorf("formatToolArgs(unmarshalable) = %q, want fallback map format", got)
		}
	})
}
