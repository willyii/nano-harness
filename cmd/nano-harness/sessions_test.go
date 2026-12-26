package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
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

func writeSampleMultiRunJSONL(t *testing.T, path string) {
	t.Helper()

	f, err := os.Create(path)
	if err != nil {
		t.Fatalf("create sample jsonl: %v", err)
	}
	defer func() { _ = f.Close() }()

	t0 := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	user1 := provider.NewTextMessage(provider.RoleUser, "Read README.md")
	tc := provider.ToolCall{ID: "call-1", Name: "read_file", Args: map[string]any{"path": "README.md"}}
	sig := []byte{0xde, 0xad, 0xbe, 0xef}
	asst1 := provider.Message{
		Role: provider.RoleAssistant,
		Parts: []provider.Part{
			{Kind: provider.PartThought, Text: "Checking README.", ThoughtSignature: sig},
			{Kind: provider.PartToolCall, ToolCall: &tc},
		},
	}
	tr := provider.ToolResult{
		CallID:  "call-1",
		Name:    "read_file",
		Content: map[string]any{"content": "# nano-harness\n"},
	}
	toolMsg := provider.NewToolResultMessage(tr)
	asst2 := provider.Message{
		Role: provider.RoleAssistant,
		Parts: []provider.Part{
			{Kind: provider.PartThought, Text: "Done.", ThoughtSignature: []byte("sig-2")},
			{Kind: provider.PartText, Text: "It is nano-harness."},
		},
	}

	w1, err := trace.NewWriter(f, "run-alpha")
	if err != nil {
		t.Fatalf("NewWriter run-alpha: %v", err)
	}
	w1.Record(loop.Event{
		Type:      loop.EventModelRequest,
		Step:      1,
		Timestamp: t0,
		Request:   &provider.Request{Model: "gemini-test", Messages: []provider.Message{user1}},
	})
	w1.Record(loop.Event{
		Type:      loop.EventModelResponse,
		Step:      1,
		Timestamp: t0.Add(time.Second),
		Response: &provider.Response{
			Message:    asst1,
			StopReason: provider.StopReasonToolCalls,
			Usage:      provider.Usage{InputTokens: 50, OutputTokens: 20, ThoughtTokens: 5, TotalTokens: 75},
			Model:      "gemini-test",
		},
	})
	w1.Record(loop.Event{
		Type:      loop.EventToolCallStart,
		Step:      1,
		Timestamp: t0.Add(2 * time.Second),
		ToolCall:  &tc,
	})
	w1.Record(loop.Event{
		Type:       loop.EventToolCallResult,
		Step:       1,
		Timestamp:  t0.Add(3 * time.Second),
		ToolResult: &tr,
	})
	w1.Record(loop.Event{
		Type:      loop.EventModelRequest,
		Step:      2,
		Timestamp: t0.Add(4 * time.Second),
		Request:   &provider.Request{Model: "gemini-test", Messages: []provider.Message{user1, asst1, toolMsg}},
	})
	w1.Record(loop.Event{
		Type:      loop.EventModelResponse,
		Step:      2,
		Timestamp: t0.Add(5 * time.Second),
		Response: &provider.Response{
			Message:    asst2,
			StopReason: provider.StopReasonEndTurn,
			Usage:      provider.Usage{InputTokens: 80, OutputTokens: 15, TotalTokens: 95},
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

	user2 := provider.NewTextMessage(provider.RoleUser, "Say pong")
	asst3 := provider.NewTextMessage(provider.RoleAssistant, "pong")
	w2, err := trace.NewWriter(f, "run-beta")
	if err != nil {
		t.Fatalf("NewWriter run-beta: %v", err)
	}
	w2.Record(loop.Event{
		Type:      loop.EventModelRequest,
		Step:      1,
		Timestamp: t0.Add(10 * time.Second),
		Request:   &provider.Request{Model: "gemini-test", Messages: []provider.Message{user1, asst1, toolMsg, asst2, user2}},
	})
	w2.Record(loop.Event{
		Type:      loop.EventModelResponse,
		Step:      1,
		Timestamp: t0.Add(11 * time.Second),
		Response: &provider.Response{
			Message:    asst3,
			StopReason: provider.StopReasonEndTurn,
			Usage:      provider.Usage{InputTokens: 90, OutputTokens: 5, TotalTokens: 95},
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
}

func TestSessionsNonExistentDBDoesNotCreateFile(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "nested", "sessions.db")

	assertNoDB := func(t *testing.T, op string) {
		t.Helper()
		if _, err := os.Stat(dbPath); !os.IsNotExist(err) {
			t.Fatalf("after %s: expected DB file %s not to exist, stat err = %v", op, dbPath, err)
		}
	}

	// list (text)
	var stdout, stderr bytes.Buffer
	code := run([]string{"sessions", "list", "--db", dbPath}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("sessions list exit = %d, want 0; stderr=%s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "No sessions found.") {
		t.Errorf("sessions list stdout = %q, want 'No sessions found.'", stdout.String())
	}
	assertNoDB(t, "sessions list")

	// list (--json)
	stdout.Reset()
	stderr.Reset()
	code = run([]string{"sessions", "list", "--db", dbPath, "--json"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("sessions list --json exit = %d, want 0; stderr=%s", code, stderr.String())
	}
	if strings.TrimSpace(stdout.String()) != "[]" {
		t.Errorf("sessions list --json stdout = %q, want []", stdout.String())
	}
	assertNoDB(t, "sessions list --json")

	// show
	stdout.Reset()
	stderr.Reset()
	code = run([]string{"sessions", "show", "--db", dbPath, "missing"}, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("sessions show exit = %d, want 1", code)
	}
	assertNoDB(t, "sessions show")

	// delete
	stdout.Reset()
	stderr.Reset()
	code = run([]string{"sessions", "delete", "--db", dbPath, "missing"}, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("sessions delete exit = %d, want 1", code)
	}
	assertNoDB(t, "sessions delete")

	// export
	stdout.Reset()
	stderr.Reset()
	code = run([]string{"sessions", "export", "--db", dbPath, "missing"}, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("sessions export exit = %d, want 1", code)
	}
	assertNoDB(t, "sessions export")
}

func TestSessionsUsageErrorsExit2(t *testing.T) {
	cases := []struct {
		name string
		args []string
	}{
		{name: "no subcommand", args: []string{"sessions"}},
		{name: "unknown subcommand", args: []string{"sessions", "bogus"}},
		{name: "show missing id", args: []string{"sessions", "show"}},
		{name: "delete missing id", args: []string{"sessions", "delete"}},
		{name: "export missing id", args: []string{"sessions", "export"}},
		{name: "import missing file", args: []string{"sessions", "import"}},
		{name: "list extra arg", args: []string{"sessions", "list", "extra"}},
		{name: "list negative limit", args: []string{"sessions", "list", "--limit", "-1"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := run(tc.args, &stdout, &stderr)
			if code != 2 {
				t.Errorf("run(%v) exit = %d, want 2; stdout=%q stderr=%q", tc.args, code, stdout.String(), stderr.String())
			}
			if stderr.Len() == 0 {
				t.Errorf("expected usage/error output on stderr for %v", tc.args)
			}
		})
	}
}

func TestSessionsCLILifecycleAndRoundTrip(t *testing.T) {
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "sessions.db")
	jsonlIn := filepath.Join(tmp, "imported-conv.jsonl")
	jsonlOut := filepath.Join(tmp, "exported-conv.jsonl")

	writeSampleMultiRunJSONL(t, jsonlIn)

	// 1. Import deriving session ID from filename ("imported-conv").
	var stdout, stderr bytes.Buffer
	code := run([]string{"sessions", "import", "--db", dbPath, jsonlIn}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("sessions import exit = %d, want 0; stderr=%s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "imported-conv") || !strings.Contains(stdout.String(), "2 runs") {
		t.Errorf("unexpected import stdout: %q", stdout.String())
	}

	// Duplicate import with same ID fails with exit 1.
	stdout.Reset()
	stderr.Reset()
	code = run([]string{"sessions", "import", "--db", dbPath, "--id", "imported-conv", jsonlIn}, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("duplicate import exit = %d, want 1; stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
	if !strings.Contains(stderr.String(), "already exists") {
		t.Errorf("expected ErrSessionExists message on stderr, got: %q", stderr.String())
	}

	// Seed a second session with different workdir to test list ordering/filters.
	s, err := sqlite.Open(dbPath)
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	ctx := context.Background()
	if _, err := s.CreateSession(ctx, store.Session{
		ID:        "other-sess",
		Title:     "Other Work",
		WorkDir:   "/tmp/other-project",
		Model:     "gemini-other",
		CreatedAt: time.Date(2026, 12, 26, 1, 0, 0, 0, time.UTC),
		UpdatedAt: time.Date(2026, 12, 26, 1, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	_ = s.Close()

	// 2. sessions list (text + --json + --workdir + --limit).
	stdout.Reset()
	stderr.Reset()
	code = run([]string{"sessions", "list", "--db", dbPath}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("sessions list exit = %d, want 0; stderr=%s", code, stderr.String())
	}
	listText := stdout.String()
	for _, want := range []string{"ID", "UPDATED", "RUNS", "MODEL", "WORKDIR", "TITLE", "imported-conv", "other-sess"} {
		if !strings.Contains(listText, want) {
			t.Errorf("sessions list output missing %q:\n%s", want, listText)
		}
	}

	stdout.Reset()
	stderr.Reset()
	code = run([]string{"sessions", "list", "--db", dbPath, "--workdir", "/tmp/other-project", "--json"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("sessions list --json exit = %d, want 0; stderr=%s", code, stderr.String())
	}
	var listed []sessionJSON
	if err := json.Unmarshal(stdout.Bytes(), &listed); err != nil {
		t.Fatalf("unmarshal list --json: %v\nraw: %s", err, stdout.String())
	}
	if len(listed) != 1 || listed[0].ID != "other-sess" {
		t.Fatalf("filtered list = %+v, want [other-sess]", listed)
	}

	stdout.Reset()
	stderr.Reset()
	code = run([]string{"sessions", "list", "--db", dbPath, "--limit", "1", "--json"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("sessions list --limit 1 exit = %d, want 0; stderr=%s", code, stderr.String())
	}
	listed = nil
	if err := json.Unmarshal(stdout.Bytes(), &listed); err != nil {
		t.Fatalf("unmarshal list --limit 1: %v", err)
	}
	if len(listed) != 1 || listed[0].ID != "other-sess" {
		t.Fatalf("limit 1 list = %+v, want [other-sess] (most recently updated)", listed)
	}

	// 3. sessions show (text + --json).
	stdout.Reset()
	stderr.Reset()
	code = run([]string{"sessions", "show", "--db", dbPath, "imported-conv"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("sessions show exit = %d, want 0; stderr=%s", code, stderr.String())
	}
	showText := stdout.String()
	for _, want := range []string{"imported-conv", "RUN_ID", "STEPS", "STOP_REASON", "TOKENS", "STARTED_AT", "ERROR", "run-alpha", "run-beta"} {
		if !strings.Contains(showText, want) {
			t.Errorf("sessions show output missing %q:\n%s", want, showText)
		}
	}

	stdout.Reset()
	stderr.Reset()
	code = run([]string{"sessions", "show", "--db", dbPath, "--json", "imported-conv"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("sessions show --json exit = %d, want 0; stderr=%s", code, stderr.String())
	}
	var detail sessionDetailJSON
	if err := json.Unmarshal(stdout.Bytes(), &detail); err != nil {
		t.Fatalf("unmarshal show --json: %v\nraw: %s", err, stdout.String())
	}
	if detail.Session.ID != "imported-conv" || detail.MessageCount != 6 || len(detail.Runs) != 2 {
		t.Fatalf("unexpected show --json detail: %+v", detail)
	}

	// 4. sessions export to stdout (strictly JSONL, no banners) and to --out file.
	stdout.Reset()
	stderr.Reset()
	code = run([]string{"sessions", "export", "--db", dbPath, "imported-conv"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("sessions export stdout exit = %d, want 0; stderr=%s", code, stderr.String())
	}
	exportedBytes := append([]byte(nil), stdout.Bytes()...)

	// Verify exported stdout parses cleanly via trace.LoadHistoryFromReader and matches store.LoadHistory verbatim.
	exportedHistory, err := trace.LoadHistoryFromReader(bytes.NewReader(exportedBytes))
	if err != nil {
		t.Fatalf("LoadHistoryFromReader(exported stdout): %v", err)
	}
	s, err = sqlite.Open(dbPath)
	if err != nil {
		t.Fatalf("reopen sqlite: %v", err)
	}
	storeHistory, err := s.LoadHistory(ctx, "imported-conv")
	_ = s.Close()
	if err != nil {
		t.Fatalf("store.LoadHistory: %v", err)
	}
	if !reflect.DeepEqual(exportedHistory, storeHistory) {
		t.Fatalf("exported history != store.LoadHistory:\ngot:  %#v\nwant: %#v", exportedHistory, storeHistory)
	}

	stdout.Reset()
	stderr.Reset()
	code = run([]string{"sessions", "export", "--db", dbPath, "--out", jsonlOut, "imported-conv"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("sessions export --out exit = %d, want 0; stderr=%s", code, stderr.String())
	}
	if stdout.Len() != 0 {
		t.Errorf("expected empty stdout when --out is used, got %q", stdout.String())
	}
	fileData, err := os.ReadFile(jsonlOut)
	if err != nil {
		t.Fatalf("read exported file: %v", err)
	}
	if !bytes.Equal(fileData, exportedBytes) {
		t.Errorf("--out file contents differ from stdout export")
	}

	// 5. sessions delete.
	stdout.Reset()
	stderr.Reset()
	code = run([]string{"sessions", "delete", "--db", dbPath, "imported-conv"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("sessions delete exit = %d, want 0; stderr=%s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "Deleted session imported-conv") {
		t.Errorf("unexpected delete stdout: %q", stdout.String())
	}

	// Deleting again fails with exit 1.
	stdout.Reset()
	stderr.Reset()
	code = run([]string{"sessions", "delete", "--db", dbPath, "imported-conv"}, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("second delete exit = %d, want 1", code)
	}
}

func TestSessionsImportMalformedJSONLReportsLineNumber(t *testing.T) {
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "sessions.db")
	badPath := filepath.Join(tmp, "broken.jsonl")

	content := `{"schema_version":1,"run_id":"r1","seq":1,"timestamp":"2026-12-25T10:00:00Z","step":1,"type":"run_completed"}` + "\n" +
		`{"schema_version":1,"run_id":"r1", broken` + "\n"
	if err := os.WriteFile(badPath, []byte(content), 0o644); err != nil {
		t.Fatalf("write bad jsonl: %v", err)
	}

	var stdout, stderr bytes.Buffer
	code := run([]string{"sessions", "import", "--db", dbPath, badPath}, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("import malformed jsonl exit = %d, want 1", code)
	}
	if !strings.Contains(stderr.String(), "line 2") {
		t.Errorf("stderr should mention line 2, got: %q", stderr.String())
	}
}

func TestSessionsHelpAndFlagValidation(t *testing.T) {
	helpCases := [][]string{
		{"sessions", "help"},
		{"sessions", "--help"},
		{"sessions", "-h"},
		{"sessions", "list", "--help"},
		{"sessions", "show", "--help"},
		{"sessions", "compact", "--help"},
		{"sessions", "delete", "--help"},
		{"sessions", "export", "--help"},
		{"sessions", "import", "--help"},
	}
	for _, args := range helpCases {
		var stdout, stderr bytes.Buffer
		if got := run(args, &stdout, &stderr); got != 0 {
			t.Errorf("run(%v) exit = %d, want 0; stderr=%q", args, got, stderr.String())
		}
		if !strings.Contains(stderr.String(), "Usage:") {
			t.Errorf("run(%v) stderr missing Usage:, got %q", args, stderr.String())
		}
	}

	usageErrCases := [][]string{
		{"sessions", "list", "--unknown-flag"},
		{"sessions", "show", "--unknown-flag"},
		{"sessions", "compact", "--unknown-flag"},
		{"sessions", "delete", "--unknown-flag"},
		{"sessions", "export", "--unknown-flag"},
		{"sessions", "import", "--unknown-flag"},
		{"sessions", "show", "   "},
		{"sessions", "compact", "   "},
		{"sessions", "delete", "   "},
		{"sessions", "export", "   "},
		{"sessions", "import", "   "},
		{"sessions", "import", "--id", "bad\nid", "foo.jsonl"},
		{"sessions", "import", ".jsonl"},
	}
	for _, args := range usageErrCases {
		var stdout, stderr bytes.Buffer
		if got := run(args, &stdout, &stderr); got != 2 {
			t.Errorf("run(%v) exit = %d, want 2; stderr=%q", args, got, stderr.String())
		}
	}
}

func TestSessionsEnvDBResolutionAndErrorHandling(t *testing.T) {
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "env-sessions.db")
	jsonlIn := filepath.Join(tmp, "sample.jsonl")
	writeSampleMultiRunJSONL(t, jsonlIn)

	// Use NANO_HARNESS_DB without passing --db to exercise resolveSessionsDBPath.
	t.Setenv("NANO_HARNESS_DB", dbPath)

	var stdout, stderr bytes.Buffer
	if code := run([]string{"sessions", "import", "--id", "env-demo", jsonlIn}, &stdout, &stderr); code != 0 {
		t.Fatalf("import via NANO_HARNESS_DB exit = %d, want 0; stderr=%s", code, stderr.String())
	}

	// Add a title so sessions show prints the Title: line too.
	s, err := sqlite.Open(dbPath)
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	if _, err := s.CreateSession(context.Background(), store.Session{
		ID:      "titled-sess",
		Title:   "Release Checklist",
		WorkDir: "/repo/app",
		Model:   "gemini-test",
	}); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	_ = s.Close()

	// sessions show via NANO_HARNESS_DB prints Title.
	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"sessions", "show", "titled-sess"}, &stdout, &stderr); code != 0 {
		t.Fatalf("show via NANO_HARNESS_DB exit = %d, want 0; stderr=%s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "Title:     Release Checklist") {
		t.Errorf("sessions show missing Title line:\n%s", stdout.String())
	}

	// sessions list on existing DB with non-matching --workdir -> "No sessions found."
	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"sessions", "list", "--workdir", "/does-not-match"}, &stdout, &stderr); code != 0 {
		t.Fatalf("list empty filter exit = %d, want 0; stderr=%s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "No sessions found.") {
		t.Errorf("expected 'No sessions found.', got %q", stdout.String())
	}

	// sessions show on existing DB for non-existent session -> exit 1.
	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"sessions", "show", "no-such-session"}, &stdout, &stderr); code != 1 {
		t.Fatalf("show missing session exit = %d, want 1", code)
	}

	// sessions export on existing DB for non-existent session with --out -> exit 1 AND does not create --out file.
	missingOut := filepath.Join(tmp, "should-not-exist.jsonl")
	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"sessions", "export", "--out", missingOut, "no-such-session"}, &stdout, &stderr); code != 1 {
		t.Fatalf("export missing session exit = %d, want 1", code)
	}
	if _, err := os.Stat(missingOut); !os.IsNotExist(err) {
		t.Errorf("expected --out file %s not to be created when session is missing", missingOut)
	}

	// sessions export --out into nested directory creates parent dirs.
	nestedOut := filepath.Join(tmp, "nested", "dir", "out.jsonl")
	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"sessions", "export", "--out", nestedOut, "env-demo"}, &stdout, &stderr); code != 0 {
		t.Fatalf("export nested --out exit = %d, want 0; stderr=%s", code, stderr.String())
	}
	if _, err := os.Stat(nestedOut); err != nil {
		t.Errorf("expected nested export file to exist: %v", err)
	}

	// sessions export --out pointing to an existing directory -> exit 1.
	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"sessions", "export", "--out", tmp, "env-demo"}, &stdout, &stderr); code != 1 {
		t.Fatalf("export to directory exit = %d, want 1", code)
	}

	// sessions import with missing JSONL file -> exit 1.
	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"sessions", "import", filepath.Join(tmp, "missing.jsonl")}, &stdout, &stderr); code != 1 {
		t.Fatalf("import missing file exit = %d, want 1", code)
	}

	// sqlite.Open error when --db is a directory -> exit 1 on list, show, delete, export, import.
	for _, args := range [][]string{
		{"sessions", "list", "--db", tmp},
		{"sessions", "show", "--db", tmp, "env-demo"},
		{"sessions", "compact", "--db", tmp, "env-demo"},
		{"sessions", "delete", "--db", tmp, "env-demo"},
		{"sessions", "export", "--db", tmp, "env-demo"},
		{"sessions", "import", "--db", tmp, jsonlIn},
	} {
		stdout.Reset()
		stderr.Reset()
		if code := run(args, &stdout, &stderr); code != 1 {
			t.Errorf("run(%v) with dir --db exit = %d, want 1", args, code)
		}
	}

	// dbFileExists special cases: :memory: and non-ENOENT stat error (path through regular file).
	if ok, err := dbFileExists(":memory:"); err != nil || !ok {
		t.Errorf("dbFileExists(:memory:) = (%v, %v), want (true, nil)", ok, err)
	}
	badDBPath := filepath.Join(jsonlIn, "child.db")
	if ok, err := dbFileExists(badDBPath); err == nil || ok {
		t.Errorf("dbFileExists(%q) = (%v, %v), want (false, non-nil err)", badDBPath, ok, err)
	}
	for _, args := range [][]string{
		{"sessions", "list", "--db", badDBPath},
		{"sessions", "show", "--db", badDBPath, "env-demo"},
		{"sessions", "compact", "--db", badDBPath, "env-demo"},
		{"sessions", "delete", "--db", badDBPath, "env-demo"},
		{"sessions", "export", "--db", badDBPath, "env-demo"},
	} {
		stdout.Reset()
		stderr.Reset()
		if code := run(args, &stdout, &stderr); code != 1 {
			t.Errorf("run(%v) with ENOTDIR --db exit = %d, want 1", args, code)
		}
	}

	// Invalid config via env triggers resolveSessionsDBPath error -> exit 1 when --db is omitted.
	t.Run("resolveSessionsDBPath config error exits 1", func(t *testing.T) {
		t.Setenv("NANO_HARNESS_COMPACT_THRESHOLD", "not-a-float")
		for _, args := range [][]string{
			{"sessions", "list"},
			{"sessions", "show", "env-demo"},
			{"sessions", "compact", "env-demo"},
			{"sessions", "delete", "env-demo"},
			{"sessions", "export", "env-demo"},
			{"sessions", "import", jsonlIn},
		} {
			var out, errBuf bytes.Buffer
			if code := run(args, &out, &errBuf); code != 1 {
				t.Errorf("run(%v) with bad config exit = %d, want 1; stderr=%q", args, code, errBuf.String())
			}
		}
	})
}
