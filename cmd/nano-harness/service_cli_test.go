package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/WillYii/nano-harness/internal/config"
	"github.com/WillYii/nano-harness/internal/loop"
	"github.com/WillYii/nano-harness/internal/provider"
	"github.com/WillYii/nano-harness/internal/store"
	"github.com/WillYii/nano-harness/internal/store/sqlite"
)

func TestRunSQLiteSessionInterruptCancelsAndCommitsRun(t *testing.T) {
	workDir := t.TempDir()
	missingEnv := filepath.Join(workDir, "missing.env")
	dbPath := filepath.Join(workDir, "interrupt.db")
	tracePath := filepath.Join(workDir, "interrupt.jsonl")

	sigCtx, sigCancel := context.WithCancel(context.Background())
	defer sigCancel()

	inFlight := make(chan struct{})
	factory := func(ctx context.Context, cfg config.Config) (provider.Provider, error) {
		return fakeProvider{
			generate: func(ctx context.Context, req provider.Request) (provider.Response, error) {
				close(inFlight)
				<-ctx.Done()
				return provider.Response{}, ctx.Err()
			},
		}, nil
	}

	go func() {
		<-inFlight
		sigCancel()
	}()

	var stdout, stderr bytes.Buffer
	code := runWithContext(
		sigCtx,
		[]string{
			"--env-file", missingEnv,
			"--no-tools",
			"--db", dbPath,
			"--session", "cancel-demo",
			"--trace", tracePath,
			"--prompt", "Wait until canceled",
		},
		&stdout,
		&stderr,
		factory,
	)
	if code != 1 {
		t.Fatalf("exit code = %d, want 1 (stderr: %s)", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "context canceled") {
		t.Errorf("stderr = %q, want context canceled", stderr.String())
	}

	// Verify RunWriter.Finish committed StopReasonCanceled and FinishedAt in SQLite.
	st, err := sqlite.Open(dbPath)
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	runs, err := st.ListRuns(context.Background(), "cancel-demo")
	if err != nil {
		t.Fatalf("ListRuns: %v", err)
	}
	if len(runs) != 1 {
		t.Fatalf("len(runs) = %d, want 1", len(runs))
	}
	if runs[0].FinishedAt == nil {
		t.Fatalf("expected run FinishedAt to be committed after interrupt")
	}
	if runs[0].StopReason != loop.StopReasonCanceled {
		t.Errorf("run StopReason = %q, want %q", runs[0].StopReason, loop.StopReasonCanceled)
	}

	// Verify --trace also flushed and captured run_completed.
	recs := readTraceRecords(t, tracePath)
	if len(recs) == 0 || recs[len(recs)-1].Type != loop.EventRunCompleted {
		t.Errorf("expected trace to end with run_completed, got %+v", recs)
	}
}

func TestRunSQLiteSessionServiceErrorMapping(t *testing.T) {
	workDir := t.TempDir()
	missingEnv := filepath.Join(workDir, "missing.env")
	dbPath := filepath.Join(workDir, "errors.db")

	unusedFactory := func(ctx context.Context, cfg config.Config) (provider.Provider, error) {
		t.Fatal("provider factory should not be called")
		return nil, nil
	}

	t.Run("missing GEMINI_API_KEY hint without creating session", func(t *testing.T) {
		unsetEnv(t, "GEMINI_API_KEY")
		var stdout, stderr bytes.Buffer
		code := runWithFactory(
			[]string{"--env-file", missingEnv, "--no-tools", "--db", dbPath, "--session", "no-key-sess", "--prompt", "hello"},
			&stdout,
			&stderr,
			func(ctx context.Context, cfg config.Config) (provider.Provider, error) {
				return nil, provider.ErrMissingAPIKey
			},
		)
		if code != 1 {
			t.Fatalf("exit code = %d, want 1 (stderr: %s)", code, stderr.String())
		}
		if !strings.Contains(stderr.String(), "GEMINI_API_KEY") || !strings.Contains(stderr.String(), missingEnv) {
			t.Errorf("stderr = %q, want GEMINI_API_KEY and env-file hint", stderr.String())
		}

		st, err := sqlite.Open(dbPath)
		if err != nil {
			t.Fatalf("sqlite.Open: %v", err)
		}
		defer func() { _ = st.Close() }()
		if _, err := st.GetSession(context.Background(), "no-key-sess"); !errors.Is(err, store.ErrSessionNotFound) {
			t.Errorf("GetSession err = %v, want store.ErrSessionNotFound", err)
		}
	})

	t.Run("promptless resume after assistant reply exits 2 with CLI hint", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := runWithFactory(
			[]string{"--env-file", missingEnv, "--no-tools", "--db", dbPath, "--session", "done-sess", "--prompt", "hi"},
			&stdout,
			&stderr,
			func(ctx context.Context, cfg config.Config) (provider.Provider, error) {
				return fakeProvider{
					generate: func(ctx context.Context, req provider.Request) (provider.Response, error) {
						return provider.Response{
							Message:    provider.NewTextMessage(provider.RoleAssistant, "done"),
							StopReason: provider.StopReasonEndTurn,
						}, nil
					},
				}, nil
			},
		)
		if code != 0 {
			t.Fatalf("seed run exit = %d, want 0 (stderr: %s)", code, stderr.String())
		}

		stdout.Reset()
		stderr.Reset()
		code = runWithFactory(
			[]string{"--env-file", missingEnv, "--no-tools", "--db", dbPath, "--session", "done-sess"},
			&stdout,
			&stderr,
			unusedFactory,
		)
		if code != 2 {
			t.Fatalf("promptless resume exit = %d, want 2 (stderr: %s)", code, stderr.String())
		}
		if !strings.Contains(stderr.String(), "pass --prompt to continue") {
			t.Errorf("stderr = %q, want 'pass --prompt to continue'", stderr.String())
		}
	})

	t.Run("unopenable --trace in sqlite mode fails before provider or session creation", func(t *testing.T) {
		dirPath := t.TempDir()
		var stdout, stderr bytes.Buffer
		code := runWithFactory(
			[]string{"--env-file", missingEnv, "--no-tools", "--db", dbPath, "--session", "bad-trace-sess", "--trace", dirPath, "--prompt", "hi"},
			&stdout,
			&stderr,
			unusedFactory,
		)
		if code != 1 {
			t.Fatalf("exit code = %d, want 1 (stderr: %s)", code, stderr.String())
		}
		st, err := sqlite.Open(dbPath)
		if err != nil {
			t.Fatalf("sqlite.Open: %v", err)
		}
		defer func() { _ = st.Close() }()
		if _, err := st.GetSession(context.Background(), "bad-trace-sess"); !errors.Is(err, store.ErrSessionNotFound) {
			t.Errorf("GetSession err = %v, want store.ErrSessionNotFound", err)
		}
	})
}

func TestSessionsCompactKeepTurnsZeroThroughService(t *testing.T) {
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "keep-zero.db")
	seedCompactionSession(t, dbPath, "keep-zero", 2, 3000)

	var stdout, stderr bytes.Buffer
	code := run(
		[]string{"sessions", "compact", "--db", dbPath, "--strategy", "prune", "--keep-turns", "0", "--json", "keep-zero"},
		&stdout,
		&stderr,
	)
	if code != 0 {
		t.Fatalf("compact --keep-turns 0 exit = %d, want 0 (stderr: %s)", code, stderr.String())
	}
	var res compactResultJSON
	if err := json.Unmarshal(stdout.Bytes(), &res); err != nil {
		t.Fatalf("unmarshal compactResultJSON: %v\nstdout=%s", err, stdout.String())
	}
	if !res.Compacted || res.PrunedToolResults != 2 {
		t.Fatalf("compact --keep-turns 0 result = %+v, want Compacted=true and PrunedToolResults=2", res)
	}
}
