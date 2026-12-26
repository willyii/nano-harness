package service_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/WillYii/nano-harness/internal/loop"
	"github.com/WillYii/nano-harness/internal/provider"
	"github.com/WillYii/nano-harness/internal/service"
	"github.com/WillYii/nano-harness/internal/store"
	"github.com/WillYii/nano-harness/internal/store/sqlite"
	"github.com/WillYii/nano-harness/internal/trace"
)

func openTestSQLite(t *testing.T) *sqlite.Store {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "sessions.db")
	st, err := sqlite.Open(dbPath)
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("store.Close: %v", err)
		}
	})
	return st
}

type funcProvider struct {
	fn func(ctx context.Context, req provider.Request) (provider.Response, error)
}

func (p funcProvider) Generate(ctx context.Context, req provider.Request) (provider.Response, error) {
	return p.fn(ctx, req)
}

type funcToolExecutor struct {
	defs []provider.ToolDefinition
	fn   func(ctx context.Context, call provider.ToolCall) provider.ToolResult
}

func (e funcToolExecutor) Definitions() []provider.ToolDefinition {
	return e.defs
}

func (e funcToolExecutor) Execute(ctx context.Context, call provider.ToolCall) provider.ToolResult {
	return e.fn(ctx, call)
}

func intPtr(v int) *int       { return &v }
func strPtr(v string) *string { return &v }

func TestNewValidation(t *testing.T) {
	st := openTestSQLite(t)

	if _, err := service.New(service.Options{}); !errors.Is(err, service.ErrInvalidInput) {
		t.Fatalf("New(nil store) err = %v, want ErrInvalidInput", err)
	}
	if _, err := service.New(service.Options{Store: st, ContextLimit: -1}); !errors.Is(err, service.ErrInvalidInput) {
		t.Fatalf("New(negative context limit) err = %v, want ErrInvalidInput", err)
	}
	if _, err := service.New(service.Options{Store: st, CompactThreshold: 0.05}); !errors.Is(err, service.ErrInvalidInput) {
		t.Fatalf("New(low threshold) err = %v, want ErrInvalidInput", err)
	}
	if _, err := service.New(service.Options{Store: st, CompactThreshold: 1.0}); !errors.Is(err, service.ErrInvalidInput) {
		t.Fatalf("New(high threshold) err = %v, want ErrInvalidInput", err)
	}
	if _, err := service.New(service.Options{Store: st, CompactThreshold: math.NaN()}); !errors.Is(err, service.ErrInvalidInput) {
		t.Fatalf("New(NaN threshold) err = %v, want ErrInvalidInput", err)
	}
	if _, err := service.New(service.Options{Store: st, CompactThreshold: math.Inf(1)}); !errors.Is(err, service.ErrInvalidInput) {
		t.Fatalf("New(+Inf threshold) err = %v, want ErrInvalidInput", err)
	}
	if _, err := service.New(service.Options{Store: st, CompactThreshold: math.Inf(-1)}); !errors.Is(err, service.ErrInvalidInput) {
		t.Fatalf("New(-Inf threshold) err = %v, want ErrInvalidInput", err)
	}
	if _, err := service.New(service.Options{Store: st, DefaultMaxSteps: -1}); !errors.Is(err, service.ErrInvalidInput) {
		t.Fatalf("New(negative max steps) err = %v, want ErrInvalidInput", err)
	}
	if _, err := service.New(service.Options{Store: st, FinishTimeout: -time.Second}); !errors.Is(err, service.ErrInvalidInput) {
		t.Fatalf("New(negative finish timeout) err = %v, want ErrInvalidInput", err)
	}
	if _, err := service.New(service.Options{Store: st, AllowedWorkDirs: []string{filepath.Join(t.TempDir(), "does-not-exist")}}); !errors.Is(err, service.ErrInvalidInput) {
		t.Fatalf("New(missing allowed workdir) err = %v, want ErrInvalidInput", err)
	}

	tmpFile := filepath.Join(t.TempDir(), "file.txt")
	if err := os.WriteFile(tmpFile, []byte("hi"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if _, err := service.New(service.Options{Store: st, AllowedWorkDirs: []string{tmpFile}}); !errors.Is(err, service.ErrInvalidInput) {
		t.Fatalf("New(file as allowed workdir) err = %v, want ErrInvalidInput", err)
	}
}

func TestSessionCRUDAndReadOnlyWithoutProvider(t *testing.T) {
	ctx := context.Background()
	st := openTestSQLite(t)

	var factoryCalls atomic.Int32
	svc, err := service.New(service.Options{
		Store:          st,
		DefaultModel:   "gemini-default",
		DefaultWorkDir: "/default/dir",
		ProviderFactory: func(context.Context) (provider.Provider, error) {
			factoryCalls.Add(1)
			return nil, errors.New("provider should never be called for read-only/CRUD ops")
		},
	})
	if err != nil {
		t.Fatalf("service.New: %v", err)
	}
	defer func() { _ = svc.Close() }()

	// Auto-generated ID + defaults.
	autoSess, err := svc.CreateSession(ctx, service.CreateSessionRequest{Title: "Auto"})
	if err != nil {
		t.Fatalf("CreateSession(auto): %v", err)
	}
	if autoSess.ID == "" || autoSess.Model != "gemini-default" || autoSess.WorkDir != "/default/dir" || autoSess.Title != "Auto" {
		t.Fatalf("unexpected autoSess: %+v", autoSess)
	}

	// Explicit ID.
	s1, err := svc.CreateSession(ctx, service.CreateSessionRequest{
		ID:      "sess-1",
		Title:   "First",
		WorkDir: "/work/a",
		Model:   "gemini-custom",
	})
	if err != nil {
		t.Fatalf("CreateSession(sess-1): %v", err)
	}
	if s1.ID != "sess-1" || s1.Model != "gemini-custom" || s1.WorkDir != "/work/a" {
		t.Fatalf("unexpected s1: %+v", s1)
	}

	// Duplicate ID -> ErrSessionExists.
	if _, err := svc.CreateSession(ctx, service.CreateSessionRequest{ID: "sess-1"}); !errors.Is(err, service.ErrSessionExists) {
		t.Fatalf("duplicate CreateSession err = %v, want ErrSessionExists", err)
	}

	// Invalid IDs.
	for _, badID := range []string{"   ", "bad\nid", strings.Repeat("a", 129)} {
		if _, err := svc.CreateSession(ctx, service.CreateSessionRequest{ID: badID}); !errors.Is(err, service.ErrInvalidInput) {
			t.Errorf("CreateSession(%q) err = %v, want ErrInvalidInput", badID, err)
		}
	}

	// GetSession.
	detail, err := svc.GetSession(ctx, "sess-1")
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	if detail.Session.ID != "sess-1" || detail.ActiveRunID != "" || detail.MessageCount != 0 || len(detail.Runs) != 0 || len(detail.Compactions) != 0 {
		t.Fatalf("unexpected detail: %+v", detail)
	}
	if _, err := svc.GetSession(ctx, "missing"); !errors.Is(err, service.ErrSessionNotFound) {
		t.Fatalf("GetSession(missing) err = %v, want ErrSessionNotFound", err)
	}

	// ListSessions with filter & validation.
	list, err := svc.ListSessions(ctx, store.ListOptions{WorkDir: "/work/a"})
	if err != nil {
		t.Fatalf("ListSessions: %v", err)
	}
	if len(list) != 1 || list[0].ID != "sess-1" {
		t.Fatalf("unexpected filtered ListSessions: %+v", list)
	}
	if _, err := svc.ListSessions(ctx, store.ListOptions{Limit: -1}); !errors.Is(err, service.ErrInvalidInput) {
		t.Errorf("ListSessions(negative limit) err = %v, want ErrInvalidInput", err)
	}
	if _, err := svc.ListSessions(ctx, store.ListOptions{Offset: -1}); !errors.Is(err, service.ErrInvalidInput) {
		t.Errorf("ListSessions(negative offset) err = %v, want ErrInvalidInput", err)
	}

	// UpdateSession (partial and clear).
	updated, err := svc.UpdateSession(ctx, "sess-1", store.SessionPatch{Title: strPtr("Renamed")})
	if err != nil {
		t.Fatalf("UpdateSession: %v", err)
	}
	if updated.Title != "Renamed" || updated.Model != "gemini-custom" {
		t.Fatalf("unexpected updated session: %+v", updated)
	}
	cleared, err := svc.UpdateSession(ctx, "sess-1", store.SessionPatch{Title: strPtr("")})
	if err != nil {
		t.Fatalf("UpdateSession(clear): %v", err)
	}
	if cleared.Title != "" {
		t.Errorf("expected empty title after clear, got %q", cleared.Title)
	}
	if _, err := svc.UpdateSession(ctx, "missing", store.SessionPatch{Title: strPtr("x")}); !errors.Is(err, service.ErrSessionNotFound) {
		t.Errorf("UpdateSession(missing) err = %v, want ErrSessionNotFound", err)
	}

	// Read-only inspection calls.
	if msgs, err := svc.ListMessages(ctx, "sess-1"); err != nil || len(msgs) != 0 {
		t.Errorf("ListMessages = (%v, %v), want empty nil err", msgs, err)
	}
	if actx, err := svc.LoadActiveContext(ctx, "sess-1"); err != nil || actx.RawCount != 0 {
		t.Errorf("LoadActiveContext = (%+v, %v)", actx, err)
	}
	if runs, err := svc.ListRuns(ctx, "sess-1"); err != nil || len(runs) != 0 {
		t.Errorf("ListRuns = (%v, %v)", runs, err)
	}
	if _, err := svc.GetRun(ctx, "sess-1", "no-such-run"); !errors.Is(err, service.ErrRunNotFound) {
		t.Errorf("GetRun(missing) err = %v, want ErrRunNotFound", err)
	}
	if evs, err := svc.ListEvents(ctx, "sess-1", "", 0); err != nil || len(evs) != 0 {
		t.Errorf("ListEvents = (%v, %v)", evs, err)
	}
	if comps, err := svc.ListCompactions(ctx, "sess-1"); err != nil || len(comps) != 0 {
		t.Errorf("ListCompactions = (%v, %v)", comps, err)
	}
	var exported bytes.Buffer
	if err := svc.ExportJSONL(ctx, "sess-1", &exported); err != nil {
		t.Errorf("ExportJSONL: %v", err)
	}

	// DeleteSession.
	if err := svc.DeleteSession(ctx, "sess-1"); err != nil {
		t.Fatalf("DeleteSession: %v", err)
	}
	if err := svc.DeleteSession(ctx, "sess-1"); !errors.Is(err, service.ErrSessionNotFound) {
		t.Fatalf("second DeleteSession err = %v, want ErrSessionNotFound", err)
	}

	if got := factoryCalls.Load(); got != 0 {
		t.Fatalf("ProviderFactory called %d times during CRUD/read-only ops, want 0", got)
	}
}

func TestLazyProviderCachingAndRetry(t *testing.T) {
	ctx := context.Background()
	st := openTestSQLite(t)

	// Nil ProviderFactory -> ErrProviderNotConfigured on StartRun.
	nilSvc, err := service.New(service.Options{Store: st})
	if err != nil {
		t.Fatalf("New(nil factory): %v", err)
	}
	if _, err := nilSvc.CreateSession(ctx, service.CreateSessionRequest{ID: "nil-prov"}); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if _, err := nilSvc.StartRun(ctx, "nil-prov", service.StartRunRequest{Prompt: "hi", NoTools: true}); !errors.Is(err, service.ErrProviderNotConfigured) {
		t.Fatalf("StartRun(nil factory) err = %v, want ErrProviderNotConfigured", err)
	}
	_ = nilSvc.Close()

	// Transient error is NOT cached; subsequent success IS cached.
	var calls atomic.Int32
	transientErr := errors.New("temporary init failure")
	svc, err := service.New(service.Options{
		Store: st,
		ProviderFactory: func(context.Context) (provider.Provider, error) {
			n := calls.Add(1)
			if n == 1 {
				return nil, transientErr
			}
			return funcProvider{
				fn: func(_ context.Context, _ provider.Request) (provider.Response, error) {
					return provider.Response{
						Message:    provider.NewTextMessage(provider.RoleAssistant, "ok"),
						StopReason: provider.StopReasonEndTurn,
					}, nil
				},
			}, nil
		},
	})
	if err != nil {
		t.Fatalf("service.New: %v", err)
	}
	defer func() { _ = svc.Close() }()

	if _, err := svc.CreateSession(ctx, service.CreateSessionRequest{ID: "retry-sess"}); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if calls.Load() != 0 {
		t.Fatalf("factory called eagerly on CreateSession")
	}

	// First attempt fails transiently and releases session reservation.
	if _, err := svc.StartRun(ctx, "retry-sess", service.StartRunRequest{Prompt: "try 1", NoTools: true}); !errors.Is(err, transientErr) {
		t.Fatalf("first StartRun err = %v, want %v", err, transientErr)
	}

	// Second attempt retries factory, succeeds, and caches provider.
	h1, err := svc.StartRun(ctx, "retry-sess", service.StartRunRequest{Prompt: "try 2", NoTools: true})
	if err != nil {
		t.Fatalf("second StartRun: %v", err)
	}
	if _, err := h1.Wait(ctx); err != nil {
		t.Fatalf("h1.Wait: %v", err)
	}

	// Third attempt reuses cached provider (factory count stays 2).
	h2, err := svc.StartRun(ctx, "retry-sess", service.StartRunRequest{Prompt: "try 3", NoTools: true})
	if err != nil {
		t.Fatalf("third StartRun: %v", err)
	}
	if _, err := h2.Wait(ctx); err != nil {
		t.Fatalf("h2.Wait: %v", err)
	}

	if got := calls.Load(); got != 2 {
		t.Fatalf("ProviderFactory calls = %d, want 2 (1 failure + 1 cached success)", got)
	}
}

func TestAllowedWorkDirsContainment(t *testing.T) {
	ctx := context.Background()
	st := openTestSQLite(t)

	base := t.TempDir()
	allowedRoot := filepath.Join(base, "allowed")
	allowedSub := filepath.Join(allowedRoot, "sub", "project")
	outsideDir := filepath.Join(base, "outside")
	for _, dir := range []string{allowedSub, outsideDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("MkdirAll(%s): %v", dir, err)
		}
	}

	// Symlink inside allowed root pointing to another dir inside allowed root (permitted).
	safeLink := filepath.Join(allowedRoot, "safe-link")
	if err := os.Symlink(allowedSub, safeLink); err != nil {
		t.Fatalf("Symlink(safe): %v", err)
	}

	// Symlink inside allowed root pointing outside allowed root (must be rejected).
	escapeLink := filepath.Join(allowedRoot, "escape-link")
	if err := os.Symlink(outsideDir, escapeLink); err != nil {
		t.Fatalf("Symlink(escape): %v", err)
	}

	// Broken symlink inside allowed root pointing outside (must be rejected).
	brokenLink := filepath.Join(allowedRoot, "broken-link")
	if err := os.Symlink(filepath.Join(outsideDir, "nonexistent"), brokenLink); err != nil {
		t.Fatalf("Symlink(broken): %v", err)
	}

	// Regular file inside allowed root (not a directory -> ErrInvalidInput).
	fileInAllowed := filepath.Join(allowedRoot, "notes.txt")
	if err := os.WriteFile(fileInAllowed, []byte("hello"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	svc, err := service.New(service.Options{
		Store:           st,
		AllowedWorkDirs: []string{allowedRoot},
		ProviderFactory: func(context.Context) (provider.Provider, error) {
			return funcProvider{
				fn: func(_ context.Context, _ provider.Request) (provider.Response, error) {
					return provider.Response{
						Message:    provider.NewTextMessage(provider.RoleAssistant, "done"),
						StopReason: provider.StopReasonEndTurn,
					}, nil
				},
			}, nil
		},
	})
	if err != nil {
		t.Fatalf("service.New: %v", err)
	}
	defer func() { _ = svc.Close() }()

	// Allowed cases: root, subdir, safe symlink.
	for i, dir := range []string{allowedRoot, allowedSub, safeLink} {
		sess, err := svc.CreateSession(ctx, service.CreateSessionRequest{
			ID:      fmt.Sprintf("ok-%d", i),
			WorkDir: dir,
		})
		if err != nil {
			t.Fatalf("CreateSession(%s) failed: %v", dir, err)
		}
		if sess.WorkDir == "" {
			t.Errorf("expected canonical WorkDir to be populated")
		}
	}

	// Disallowed cases: empty (when DefaultWorkDir empty), outside, parent traversal (existing & non-existing), escape symlink, broken symlink.
	disallowed := []string{
		"",
		outsideDir,
		filepath.Join(allowedRoot, "..", "outside"),
		filepath.Join(allowedRoot, "..", "nonexistent-escape"),
		escapeLink,
		brokenLink,
	}
	for _, dir := range disallowed {
		if _, err := svc.CreateSession(ctx, service.CreateSessionRequest{WorkDir: dir}); !errors.Is(err, service.ErrWorkDirNotAllowed) {
			t.Errorf("CreateSession(%q) err = %v, want ErrWorkDirNotAllowed", dir, err)
		}
	}

	// File or missing non-symlink path inside allowed root -> ErrInvalidInput.
	if _, err := svc.CreateSession(ctx, service.CreateSessionRequest{WorkDir: fileInAllowed}); !errors.Is(err, service.ErrInvalidInput) {
		t.Errorf("CreateSession(file) err = %v, want ErrInvalidInput", err)
	}
	if _, err := svc.CreateSession(ctx, service.CreateSessionRequest{WorkDir: filepath.Join(allowedRoot, "missing-dir")}); !errors.Is(err, service.ErrInvalidInput) {
		t.Errorf("CreateSession(missing subdir) err = %v, want ErrInvalidInput", err)
	}

	// Pre-existing session in SQLite with disallowed WorkDir: StartRun with tools fails, StartRun with NoTools succeeds.
	if _, err := st.CreateSession(ctx, store.Session{ID: "preexisting-outside", WorkDir: outsideDir}); err != nil {
		t.Fatalf("st.CreateSession: %v", err)
	}
	if _, err := svc.StartRun(ctx, "preexisting-outside", service.StartRunRequest{Prompt: "hi", NoTools: false}); !errors.Is(err, service.ErrWorkDirNotAllowed) {
		t.Fatalf("StartRun(outside, tools enabled) err = %v, want ErrWorkDirNotAllowed", err)
	}
	h, err := svc.StartRun(ctx, "preexisting-outside", service.StartRunRequest{Prompt: "hi", NoTools: true})
	if err != nil {
		t.Fatalf("StartRun(outside, NoTools=true): %v", err)
	}
	if _, err := h.Wait(ctx); err != nil {
		t.Fatalf("h.Wait: %v", err)
	}
}

func TestConcurrencyPerSessionLockingAndParallelSessions(t *testing.T) {
	ctx := context.Background()
	st := openTestSQLite(t)

	sess1Started := make(chan struct{})
	releaseSess1 := make(chan struct{})
	sess2Started := make(chan struct{})
	releaseSess2 := make(chan struct{})

	svc, err := service.New(service.Options{
		Store: st,
		ProviderFactory: func(context.Context) (provider.Provider, error) {
			return funcProvider{
				fn: func(ctx context.Context, req provider.Request) (provider.Response, error) {
					text := req.Messages[len(req.Messages)-1].Text()
					switch text {
					case "slow-1":
						close(sess1Started)
						select {
						case <-releaseSess1:
						case <-ctx.Done():
							return provider.Response{}, ctx.Err()
						}
					case "slow-2":
						close(sess2Started)
						select {
						case <-releaseSess2:
						case <-ctx.Done():
							return provider.Response{}, ctx.Err()
						}
					}
					return provider.Response{
						Message:    provider.NewTextMessage(provider.RoleAssistant, "reply:"+text),
						StopReason: provider.StopReasonEndTurn,
					}, nil
				},
			}, nil
		},
	})
	if err != nil {
		t.Fatalf("service.New: %v", err)
	}
	defer func() { _ = svc.Close() }()

	for _, id := range []string{"s1", "s2"} {
		if _, err := svc.CreateSession(ctx, service.CreateSessionRequest{ID: id}); err != nil {
			t.Fatalf("CreateSession(%s): %v", id, err)
		}
	}

	h1, err := svc.StartRun(ctx, "s1", service.StartRunRequest{Prompt: "slow-1", NoTools: true})
	if err != nil {
		t.Fatalf("StartRun(s1): %v", err)
	}
	<-sess1Started

	// Verify active state via GetSession and GetRun.
	detail, err := svc.GetSession(ctx, "s1")
	if err != nil {
		t.Fatalf("GetSession(s1): %v", err)
	}
	if detail.ActiveRunID != h1.RunID {
		t.Errorf("ActiveRunID = %q, want %q", detail.ActiveRunID, h1.RunID)
	}
	if len(detail.Runs) != 1 || detail.Runs[0].State != service.RunStateRunning {
		t.Errorf("unexpected active Runs: %+v", detail.Runs)
	}

	// Overlapping StartRun, CompactSession, DeleteSession on s1 -> ErrSessionBusy.
	if _, err := svc.StartRun(ctx, "s1", service.StartRunRequest{Prompt: "overlap", NoTools: true}); !errors.Is(err, service.ErrSessionBusy) {
		t.Errorf("overlapping StartRun err = %v, want ErrSessionBusy", err)
	}
	if _, err := svc.CompactSession(ctx, "s1", service.CompactRequest{Strategy: "prune"}); !errors.Is(err, service.ErrSessionBusy) {
		t.Errorf("overlapping CompactSession err = %v, want ErrSessionBusy", err)
	}
	if err := svc.DeleteSession(ctx, "s1"); !errors.Is(err, service.ErrSessionBusy) {
		t.Errorf("overlapping DeleteSession err = %v, want ErrSessionBusy", err)
	}

	// Different session s2 runs concurrently while s1 is blocked!
	h2, err := svc.StartRun(ctx, "s2", service.StartRunRequest{Prompt: "slow-2", NoTools: true})
	if err != nil {
		t.Fatalf("StartRun(s2) while s1 active: %v", err)
	}
	<-sess2Started

	// Canceling handle.Wait(ctx) stops waiting without canceling the underlying run.
	shortCtx, shortCancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer shortCancel()
	if _, err := h1.Wait(shortCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("h1.Wait(shortCtx) err = %v, want DeadlineExceeded", err)
	}

	// Release both runs and verify clean completion.
	close(releaseSess1)
	close(releaseSess2)

	out1, err := h1.Wait(ctx)
	if err != nil || out1.RunErr != nil || out1.StoreErr != nil {
		t.Fatalf("h1.Wait = (%+v, %v)", out1, err)
	}
	if out1.Result.FinalMessage.Text() != "reply:slow-1" || out1.Run.StopReason != loop.StopReasonCompleted || out1.Run.FinishedAt == nil {
		t.Fatalf("unexpected out1: %+v", out1)
	}
	out2, err := h2.Wait(ctx)
	if err != nil || out2.RunErr != nil || out2.StoreErr != nil {
		t.Fatalf("h2.Wait = (%+v, %v)", out2, err)
	}

	// Session is now idle and can be deleted cleanly.
	detailAfter, err := svc.GetSession(ctx, "s1")
	if err != nil {
		t.Fatalf("GetSession(s1 after): %v", err)
	}
	if detailAfter.ActiveRunID != "" || detailAfter.Runs[0].State != service.RunStateCompleted {
		t.Errorf("unexpected detailAfter: %+v", detailAfter)
	}
	if err := svc.DeleteSession(ctx, "s1"); err != nil {
		t.Fatalf("DeleteSession(s1 after finish): %v", err)
	}
}

func TestStartRunCreateIfMissingAndPromptlessResume(t *testing.T) {
	ctx := context.Background()
	st := openTestSQLite(t)

	var step atomic.Int32
	svc, err := service.New(service.Options{
		Store:        st,
		DefaultModel: "gemini-test",
		ToolFactory: func(string) (loop.ToolExecutor, error) {
			return funcToolExecutor{
				defs: []provider.ToolDefinition{{Name: "ping"}},
				fn: func(_ context.Context, call provider.ToolCall) provider.ToolResult {
					return provider.ToolResult{CallID: call.ID, Name: call.Name, Content: map[string]any{"pong": true}}
				},
			}, nil
		},
		ProviderFactory: func(context.Context) (provider.Provider, error) {
			return funcProvider{
				fn: func(_ context.Context, _ provider.Request) (provider.Response, error) {
					if step.Add(1) == 1 {
						return provider.Response{
							StopReason: provider.StopReasonToolCalls,
							Message: provider.Message{
								Role: provider.RoleAssistant,
								Parts: []provider.Part{
									{Kind: provider.PartToolCall, ToolCall: &provider.ToolCall{ID: "c1", Name: "ping"}},
								},
							},
						}, nil
					}
					return provider.Response{
						StopReason: provider.StopReasonEndTurn,
						Message:    provider.NewTextMessage(provider.RoleAssistant, "resumed-done"),
					}, nil
				},
			}, nil
		},
	})
	if err != nil {
		t.Fatalf("service.New: %v", err)
	}
	defer func() { _ = svc.Close() }()

	// Missing session without CreateIfMissing -> ErrSessionNotFound.
	if _, err := svc.StartRun(ctx, "auto-sess", service.StartRunRequest{Prompt: "go", NoTools: true}); !errors.Is(err, service.ErrSessionNotFound) {
		t.Fatalf("StartRun(missing, !CreateIfMissing) err = %v, want ErrSessionNotFound", err)
	}
	// Missing session with CreateIfMissing and empty prompt -> ErrInvalidInput.
	if _, err := svc.StartRun(ctx, "auto-sess", service.StartRunRequest{CreateIfMissing: true}); !errors.Is(err, service.ErrInvalidInput) {
		t.Fatalf("StartRun(missing, CreateIfMissing, empty prompt) err = %v, want ErrInvalidInput", err)
	}

	// Run 1 hits MaxSteps=1 right after tool execution (ending on RoleTool).
	h1, err := svc.StartRun(ctx, "auto-sess", service.StartRunRequest{
		Prompt:          "call ping",
		MaxSteps:        1,
		CreateIfMissing: true,
	})
	if err != nil {
		t.Fatalf("StartRun(auto-sess): %v", err)
	}
	out1, err := h1.Wait(ctx)
	if err != nil {
		t.Fatalf("h1.Wait: %v", err)
	}
	if !errors.Is(out1.RunErr, loop.ErrMaxStepsReached) || out1.Run.StopReason != loop.StopReasonMaxSteps {
		t.Fatalf("expected ErrMaxStepsReached, got %+v", out1)
	}
	st1, err := svc.GetRun(ctx, "auto-sess", h1.RunID)
	if err != nil {
		t.Fatalf("GetRun(h1): %v", err)
	}
	if st1.State != service.RunStateError {
		t.Errorf("max_steps run state = %q, want error", st1.State)
	}

	// Run 2 resumes without prompt (valid because LastRawRole == RoleTool).
	h2, err := svc.StartRun(ctx, "auto-sess", service.StartRunRequest{MaxSteps: 3})
	if err != nil {
		t.Fatalf("promptless resume StartRun: %v", err)
	}
	out2, err := h2.Wait(ctx)
	if err != nil || out2.RunErr != nil {
		t.Fatalf("h2.Wait: %+v, err=%v", out2, err)
	}
	if out2.Result.FinalMessage.Text() != "resumed-done" {
		t.Errorf("resumed text = %q, want resumed-done", out2.Result.FinalMessage.Text())
	}

	// Run 3 without prompt after assistant reply -> ErrInvalidInput.
	if _, err := svc.StartRun(ctx, "auto-sess", service.StartRunRequest{}); !errors.Is(err, service.ErrInvalidInput) {
		t.Fatalf("promptless StartRun after assistant reply err = %v, want ErrInvalidInput", err)
	}
}

func TestCancelRunAndIdempotency(t *testing.T) {
	ctx := context.Background()
	st := openTestSQLite(t)

	inProvider := make(chan struct{})
	svc, err := service.New(service.Options{
		Store: st,
		ProviderFactory: func(context.Context) (provider.Provider, error) {
			return funcProvider{
				fn: func(ctx context.Context, _ provider.Request) (provider.Response, error) {
					close(inProvider)
					<-ctx.Done()
					return provider.Response{}, ctx.Err()
				},
			}, nil
		},
	})
	if err != nil {
		t.Fatalf("service.New: %v", err)
	}
	defer func() { _ = svc.Close() }()

	if _, err := svc.CreateSession(ctx, service.CreateSessionRequest{ID: "cancel-sess"}); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	h, err := svc.StartRun(ctx, "cancel-sess", service.StartRunRequest{Prompt: "hang", NoTools: true})
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}

	sub, err := svc.SubscribeRun(ctx, "cancel-sess", h.RunID, 0)
	if err != nil {
		t.Fatalf("SubscribeRun: %v", err)
	}
	defer sub.Close()

	<-inProvider

	status, err := svc.CancelRun(ctx, "cancel-sess", h.RunID)
	if err != nil {
		t.Fatalf("CancelRun: %v", err)
	}
	if status.State != service.RunStateCanceled || status.Run.StopReason != loop.StopReasonCanceled || status.Run.FinishedAt == nil {
		t.Fatalf("unexpected CancelRun status: %+v", status)
	}

	// Verify persisted row in SQLite.
	persisted, err := st.GetRun(ctx, "cancel-sess", h.RunID)
	if err != nil {
		t.Fatalf("st.GetRun: %v", err)
	}
	if persisted.StopReason != loop.StopReasonCanceled || persisted.FinishedAt == nil {
		t.Fatalf("persisted run not finalized as canceled: %+v", persisted)
	}

	// Wait() unblocks with canceled error.
	outcome, err := h.Wait(ctx)
	if err != nil {
		t.Fatalf("h.Wait: %v", err)
	}
	if !errors.Is(outcome.RunErr, context.Canceled) {
		t.Errorf("outcome.RunErr = %v, want context.Canceled", outcome.RunErr)
	}

	// Subscription drains and terminates with EventRunCompleted(canceled).
	var gotEvents []store.EventRecord
	for ev := range sub.Events() {
		gotEvents = append(gotEvents, ev)
	}
	if sub.Err() != nil {
		t.Errorf("sub.Err() = %v, want nil", sub.Err())
	}
	if len(gotEvents) == 0 || gotEvents[len(gotEvents)-1].Type != loop.EventRunCompleted || gotEvents[len(gotEvents)-1].StopReason != loop.StopReasonCanceled {
		t.Fatalf("unexpected subscription events on cancel: %+v", gotEvents)
	}

	// Second CancelRun is idempotent.
	status2, err := svc.CancelRun(ctx, "cancel-sess", h.RunID)
	if err != nil {
		t.Fatalf("second CancelRun: %v", err)
	}
	if status2.State != service.RunStateCanceled {
		t.Errorf("second CancelRun state = %q, want canceled", status2.State)
	}

	// Missing session / run errors.
	if _, err := svc.CancelRun(ctx, "missing", h.RunID); !errors.Is(err, service.ErrSessionNotFound) {
		t.Errorf("CancelRun(missing sess) err = %v, want ErrSessionNotFound", err)
	}
	if _, err := svc.CancelRun(ctx, "cancel-sess", "missing-run"); !errors.Is(err, service.ErrRunNotFound) {
		t.Errorf("CancelRun(missing run) err = %v, want ErrRunNotFound", err)
	}
}

func TestSubscribeRunZeroGapsAndTerminalOrdering(t *testing.T) {
	ctx := context.Background()
	st := openTestSQLite(t)

	toolEntered := make(chan struct{})
	releaseTool := make(chan struct{})

	var callCount atomic.Int32
	svc, err := service.New(service.Options{
		Store: st,
		ToolFactory: func(string) (loop.ToolExecutor, error) {
			return funcToolExecutor{
				defs: []provider.ToolDefinition{{Name: "step_tool"}},
				fn: func(_ context.Context, call provider.ToolCall) provider.ToolResult {
					if call.ID == "c1" {
						close(toolEntered)
						<-releaseTool
					}
					return provider.ToolResult{CallID: call.ID, Name: call.Name, Content: map[string]any{"ok": true}}
				},
			}, nil
		},
		ProviderFactory: func(context.Context) (provider.Provider, error) {
			return funcProvider{
				fn: func(_ context.Context, _ provider.Request) (provider.Response, error) {
					n := callCount.Add(1)
					if n <= 2 {
						return provider.Response{
							StopReason: provider.StopReasonToolCalls,
							Usage:      provider.Usage{InputTokens: 10, OutputTokens: 5, TotalTokens: 15},
							Message: provider.Message{
								Role: provider.RoleAssistant,
								Parts: []provider.Part{
									{Kind: provider.PartToolCall, ToolCall: &provider.ToolCall{ID: fmt.Sprintf("c%d", n), Name: "step_tool"}},
								},
							},
						}, nil
					}
					return provider.Response{
						StopReason: provider.StopReasonEndTurn,
						Usage:      provider.Usage{InputTokens: 20, OutputTokens: 10, TotalTokens: 30},
						Message:    provider.NewTextMessage(provider.RoleAssistant, "all done"),
					}, nil
				},
			}, nil
		},
	})
	if err != nil {
		t.Fatalf("service.New: %v", err)
	}
	defer func() { _ = svc.Close() }()

	if _, err := svc.CreateSession(ctx, service.CreateSessionRequest{ID: "stream-sess"}); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	h, err := svc.StartRun(ctx, "stream-sess", service.StartRunRequest{Prompt: "run two tools"})
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}

	// Subscriber A attached immediately (afterSeq=0).
	subA, err := svc.SubscribeRun(ctx, "stream-sess", h.RunID, 0)
	if err != nil {
		t.Fatalf("SubscribeRun(A): %v", err)
	}
	defer subA.Close()

	// Wait until mid-run (tool 1 executing).
	<-toolEntered

	// Subscriber B attaches mid-run with afterSeq=0; Subscriber C attaches mid-run with afterSeq=3.
	subB, err := svc.SubscribeRun(ctx, "stream-sess", h.RunID, 0)
	if err != nil {
		t.Fatalf("SubscribeRun(B): %v", err)
	}
	defer subB.Close()

	subC, err := svc.SubscribeRun(ctx, "stream-sess", h.RunID, 3)
	if err != nil {
		t.Fatalf("SubscribeRun(C): %v", err)
	}
	defer subC.Close()

	// Collect events concurrently, and verify terminal ordering invariant on Subscriber A!
	var (
		wg             sync.WaitGroup
		evsA, evsB     []store.EventRecord
		evsC           []store.EventRecord
		terminalStatus service.RunStatus
		terminalDetail service.SessionDetail
		terminalErr    error
	)
	wg.Add(3)
	go func() {
		defer wg.Done()
		for ev := range subA.Events() {
			evsA = append(evsA, ev)
			if ev.Type == loop.EventRunCompleted {
				// Terminal ordering invariant: DB row MUST already be finalized and session idle!
				terminalStatus, terminalErr = svc.GetRun(ctx, "stream-sess", h.RunID)
				if terminalErr == nil {
					terminalDetail, terminalErr = svc.GetSession(ctx, "stream-sess")
				}
			}
		}
	}()
	go func() {
		defer wg.Done()
		for ev := range subB.Events() {
			evsB = append(evsB, ev)
		}
	}()
	go func() {
		defer wg.Done()
		for ev := range subC.Events() {
			evsC = append(evsC, ev)
		}
	}()

	close(releaseTool)
	wg.Wait()

	if _, err := h.Wait(ctx); err != nil {
		t.Fatalf("h.Wait: %v", err)
	}

	// Verify terminal ordering invariant.
	if terminalErr != nil {
		t.Fatalf("terminal check err: %v", terminalErr)
	}
	if terminalStatus.State != service.RunStateCompleted || terminalStatus.Run.FinishedAt == nil || terminalStatus.Run.Steps != 3 || terminalStatus.Run.Usage.TotalTokens != 60 {
		t.Fatalf("terminal ordering violated on GetRun: %+v", terminalStatus)
	}
	if terminalDetail.ActiveRunID != "" {
		t.Errorf("terminal ordering violated: ActiveRunID = %q, want empty", terminalDetail.ActiveRunID)
	}

	// Compare against persisted SQLite events.
	persisted, err := svc.ListEvents(ctx, "stream-sess", h.RunID, 0)
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	if len(persisted) < 10 {
		t.Fatalf("expected >= 10 persisted events, got %d", len(persisted))
	}

	assertMonotonic := func(name string, got []store.EventRecord, wantStartSeq, wantCount int) {
		t.Helper()
		if len(got) != wantCount {
			t.Fatalf("%s: len = %d, want %d", name, len(got), wantCount)
		}
		for i, ev := range got {
			wantSeq := wantStartSeq + i
			if ev.Seq != wantSeq {
				t.Fatalf("%s[%d].Seq = %d, want %d", name, i, ev.Seq, wantSeq)
			}
			if ev.Type != persisted[wantSeq-1].Type {
				t.Errorf("%s[%d].Type = %s, want %s", name, i, ev.Type, persisted[wantSeq-1].Type)
			}
		}
	}

	assertMonotonic("subA", evsA, 1, len(persisted))
	assertMonotonic("subB", evsB, 1, len(persisted))
	assertMonotonic("subC", evsC, 4, len(persisted)-3)

	// Replay finished run from SQLite via SubscribeRun (afterSeq=0 and afterSeq=5).
	replayAll, err := svc.SubscribeRun(ctx, "stream-sess", h.RunID, 0)
	if err != nil {
		t.Fatalf("SubscribeRun(replayAll): %v", err)
	}
	defer replayAll.Close()
	var gotReplayAll []store.EventRecord
	for ev := range replayAll.Events() {
		gotReplayAll = append(gotReplayAll, ev)
	}
	if replayAll.Err() != nil {
		t.Errorf("replayAll.Err() = %v", replayAll.Err())
	}
	assertMonotonic("replayAll", gotReplayAll, 1, len(persisted))

	replayTail, err := svc.SubscribeRun(ctx, "stream-sess", h.RunID, 5)
	if err != nil {
		t.Fatalf("SubscribeRun(replayTail): %v", err)
	}
	defer replayTail.Close()
	var gotReplayTail []store.EventRecord
	for ev := range replayTail.Events() {
		gotReplayTail = append(gotReplayTail, ev)
	}
	assertMonotonic("replayTail", gotReplayTail, 6, len(persisted)-5)

	// ListEvents with afterSeq filter.
	filtered, err := svc.ListEvents(ctx, "stream-sess", h.RunID, 5)
	if err != nil {
		t.Fatalf("ListEvents(afterSeq=5): %v", err)
	}
	assertMonotonic("ListEvents(afterSeq=5)", filtered, 6, len(persisted)-5)
}

func TestSlowConsumerDropWithoutBlockingAndReconnect(t *testing.T) {
	ctx := context.Background()
	st := openTestSQLite(t)

	// Emit >260 events in a single run (60 tool turns * 5 events/turn + 4 = 304 events),
	// exceeding the 256-event subscriber buffer.
	const toolTurns = 60
	gate := make(chan struct{})
	var stepCount atomic.Int32

	svc, err := service.New(service.Options{
		Store:           st,
		DefaultMaxSteps: toolTurns + 5,
		ToolFactory: func(string) (loop.ToolExecutor, error) {
			return funcToolExecutor{
				defs: []provider.ToolDefinition{{Name: "noop"}},
				fn: func(_ context.Context, call provider.ToolCall) provider.ToolResult {
					return provider.ToolResult{CallID: call.ID, Name: call.Name, Content: map[string]any{"ok": true}}
				},
			}, nil
		},
		ProviderFactory: func(context.Context) (provider.Provider, error) {
			return funcProvider{
				fn: func(_ context.Context, _ provider.Request) (provider.Response, error) {
					n := stepCount.Add(1)
					if n == 1 {
						<-gate
					}
					if n <= toolTurns {
						return provider.Response{
							StopReason: provider.StopReasonToolCalls,
							Message: provider.Message{
								Role: provider.RoleAssistant,
								Parts: []provider.Part{
									{Kind: provider.PartToolCall, ToolCall: &provider.ToolCall{ID: fmt.Sprintf("c%d", n), Name: "noop"}},
								},
							},
						}, nil
					}
					return provider.Response{
						StopReason: provider.StopReasonEndTurn,
						Message:    provider.NewTextMessage(provider.RoleAssistant, "finished burst"),
					}, nil
				},
			}, nil
		},
	})
	if err != nil {
		t.Fatalf("service.New: %v", err)
	}
	defer func() { _ = svc.Close() }()

	if _, err := svc.CreateSession(ctx, service.CreateSessionRequest{ID: "burst-sess"}); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	h, err := svc.StartRun(ctx, "burst-sess", service.StartRunRequest{
		Prompt:        "burst",
		NoAutoCompact: true,
	})
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}

	fastSub, err := svc.SubscribeRun(ctx, "burst-sess", h.RunID, 0)
	if err != nil {
		t.Fatalf("SubscribeRun(fast): %v", err)
	}
	defer fastSub.Close()

	// Slow subscriber attaches and does NOT read until after the run finishes.
	slowSub, err := svc.SubscribeRun(ctx, "burst-sess", h.RunID, 0)
	if err != nil {
		t.Fatalf("SubscribeRun(slow): %v", err)
	}
	defer slowSub.Close()

	var fastEvents []store.EventRecord
	fastDone := make(chan struct{})
	go func() {
		defer close(fastDone)
		for ev := range fastSub.Events() {
			fastEvents = append(fastEvents, ev)
		}
	}()

	close(gate)

	// Run MUST finish promptly even though slowSub is completely stalled!
	waitCtx, waitCancel := context.WithTimeout(ctx, 10*time.Second)
	defer waitCancel()
	outcome, err := h.Wait(waitCtx)
	if err != nil || outcome.RunErr != nil {
		t.Fatalf("h.Wait: %+v, err=%v", outcome, err)
	}
	<-fastDone

	if fastSub.Err() != nil {
		t.Fatalf("fastSub.Err() = %v, want nil", fastSub.Err())
	}
	if len(fastEvents) <= 260 {
		t.Fatalf("expected > 260 events in burst, got %d", len(fastEvents))
	}

	// Drain slowSub: it must report ErrSlowConsumer and deliver a contiguous prefix.
	var slowEvents []store.EventRecord
	for ev := range slowSub.Events() {
		slowEvents = append(slowEvents, ev)
	}
	if !errors.Is(slowSub.Err(), service.ErrSlowConsumer) {
		t.Fatalf("slowSub.Err() = %v, want ErrSlowConsumer", slowSub.Err())
	}

	lastSeen := 0
	if len(slowEvents) > 0 {
		lastSeen = slowEvents[len(slowEvents)-1].Seq
	}

	// Reconnect using lastSeen Seq and verify we catch up with zero gaps/duplicates.
	reconn, err := svc.SubscribeRun(ctx, "burst-sess", h.RunID, lastSeen)
	if err != nil {
		t.Fatalf("SubscribeRun(reconnect): %v", err)
	}
	defer reconn.Close()

	combined := append([]store.EventRecord(nil), slowEvents...)
	for ev := range reconn.Events() {
		combined = append(combined, ev)
	}
	if reconn.Err() != nil {
		t.Fatalf("reconn.Err() = %v, want nil", reconn.Err())
	}
	if len(combined) != len(fastEvents) {
		t.Fatalf("combined len = %d, want %d", len(combined), len(fastEvents))
	}
	for i, ev := range combined {
		if ev.Seq != i+1 {
			t.Fatalf("combined[%d].Seq = %d, want %d", i, ev.Seq, i+1)
		}
	}
}

func TestPanicRecoveryInsideRun(t *testing.T) {
	ctx := context.Background()
	st := openTestSQLite(t)

	var attempts atomic.Int32
	svc, err := service.New(service.Options{
		Store: st,
		ProviderFactory: func(context.Context) (provider.Provider, error) {
			return funcProvider{
				fn: func(_ context.Context, _ provider.Request) (provider.Response, error) {
					if attempts.Add(1) == 1 {
						panic("unexpected provider explosion")
					}
					return provider.Response{
						StopReason: provider.StopReasonEndTurn,
						Message:    provider.NewTextMessage(provider.RoleAssistant, "recovered"),
					}, nil
				},
			}, nil
		},
	})
	if err != nil {
		t.Fatalf("service.New: %v", err)
	}
	defer func() { _ = svc.Close() }()

	if _, err := svc.CreateSession(ctx, service.CreateSessionRequest{ID: "panic-sess"}); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	h1, err := svc.StartRun(ctx, "panic-sess", service.StartRunRequest{Prompt: "trigger panic", NoTools: true})
	if err != nil {
		t.Fatalf("StartRun(1): %v", err)
	}

	sub, err := svc.SubscribeRun(ctx, "panic-sess", h1.RunID, 0)
	if err != nil {
		t.Fatalf("SubscribeRun: %v", err)
	}
	defer sub.Close()

	var events []store.EventRecord
	for ev := range sub.Events() {
		events = append(events, ev)
	}

	out1, err := h1.Wait(ctx)
	if err != nil {
		t.Fatalf("h1.Wait: %v", err)
	}
	if out1.RunErr == nil || !strings.Contains(out1.RunErr.Error(), "unexpected provider explosion") {
		t.Fatalf("expected panic RunErr, got %v", out1.RunErr)
	}
	if out1.Run.StopReason != loop.StopReasonError || out1.Run.FinishedAt == nil {
		t.Fatalf("unexpected finalized run after panic: %+v", out1.Run)
	}
	if len(events) == 0 || events[len(events)-1].Type != loop.EventRunCompleted || events[len(events)-1].StopReason != loop.StopReasonError {
		t.Fatalf("expected synthetic EventRunCompleted(error), got %+v", events)
	}

	st1, err := svc.GetRun(ctx, "panic-sess", h1.RunID)
	if err != nil {
		t.Fatalf("GetRun: %v", err)
	}
	if st1.State != service.RunStateError {
		t.Errorf("state after panic = %q, want error", st1.State)
	}

	// Session must NOT be wedged busy: a subsequent run succeeds cleanly.
	h2, err := svc.StartRun(ctx, "panic-sess", service.StartRunRequest{Prompt: "after panic", NoTools: true})
	if err != nil {
		t.Fatalf("StartRun(2 after panic): %v", err)
	}
	out2, err := h2.Wait(ctx)
	if err != nil || out2.RunErr != nil || out2.Result.FinalMessage.Text() != "recovered" {
		t.Fatalf("h2.Wait after panic: %+v, err=%v", out2, err)
	}
}

func TestOrphanedRunClassifiedAsInterrupted(t *testing.T) {
	ctx := context.Background()
	st := openTestSQLite(t)

	if _, err := st.CreateSession(ctx, store.Session{ID: "orphan-sess"}); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	// BeginRun without calling Finish simulates a process crash.
	rw, err := st.BeginRun(ctx, "orphan-sess", store.Run{ID: "orphan-run", Model: "m"}, []provider.Message{
		provider.NewTextMessage(provider.RoleUser, "interrupted prompt"),
	})
	if err != nil {
		t.Fatalf("BeginRun: %v", err)
	}
	_ = rw

	svc, err := service.New(service.Options{Store: st})
	if err != nil {
		t.Fatalf("service.New: %v", err)
	}
	defer func() { _ = svc.Close() }()

	gotRun, err := svc.GetRun(ctx, "orphan-sess", "orphan-run")
	if err != nil {
		t.Fatalf("GetRun: %v", err)
	}
	if gotRun.State != service.RunStateInterrupted {
		t.Errorf("GetRun state = %q, want interrupted", gotRun.State)
	}

	runs, err := svc.ListRuns(ctx, "orphan-sess")
	if err != nil {
		t.Fatalf("ListRuns: %v", err)
	}
	if len(runs) != 1 || runs[0].State != service.RunStateInterrupted {
		t.Errorf("ListRuns = %+v, want single interrupted run", runs)
	}

	detail, err := svc.GetSession(ctx, "orphan-sess")
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	if detail.ActiveRunID != "" {
		t.Errorf("ActiveRunID = %q, want empty", detail.ActiveRunID)
	}
	if len(detail.Runs) != 1 || detail.Runs[0].State != service.RunStateInterrupted {
		t.Errorf("detail.Runs = %+v, want interrupted", detail.Runs)
	}
}

func seedToolTurns(t *testing.T, st store.Store, sessionID string, turns int, payloadSize int) {
	t.Helper()
	ctx := context.Background()
	if _, err := st.CreateSession(ctx, store.Session{ID: sessionID, Model: "gemini-test"}); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	payload := strings.Repeat("Z", payloadSize)
	for i := 1; i <= turns; i++ {
		callID := fmt.Sprintf("call-%d", i)
		rw, err := st.BeginRun(ctx, sessionID, store.Run{Model: "gemini-test"}, []provider.Message{
			provider.NewTextMessage(provider.RoleUser, fmt.Sprintf("turn %d %s", i, strings.Repeat("word ", 40))),
		})
		if err != nil {
			t.Fatalf("BeginRun: %v", err)
		}
		if payloadSize > 0 {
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
				Type:       loop.EventToolCallResult,
				Step:       1,
				ToolResult: &provider.ToolResult{CallID: callID, Name: "read_file", Content: map[string]any{"content": payload}},
			})
		}
		rw.Record(loop.Event{
			Type: loop.EventModelResponse,
			Step: 2,
			Response: &provider.Response{
				Model:      "gemini-test",
				StopReason: provider.StopReasonEndTurn,
				Message:    provider.NewTextMessage(provider.RoleAssistant, fmt.Sprintf("reply %d %s", i, strings.Repeat("ans ", 40))),
			},
		})
		if err := rw.Finish(ctx, loop.Result{Steps: 2, StopReason: loop.StopReasonCompleted}, nil); err != nil {
			t.Fatalf("Finish: %v", err)
		}
	}
}

func TestCompactSessionAutoPruneSummarizeDryRunAndShadowingGuard(t *testing.T) {
	ctx := context.Background()
	st := openTestSQLite(t)

	seedToolTurns(t, st, "tool-sess", 2, 4000)
	seedToolTurns(t, st, "text-sess", 3, 0)

	var llmCalls atomic.Int32
	svc, err := service.New(service.Options{
		Store:        st,
		DefaultModel: "gemini-default",
		ProviderFactory: func(context.Context) (provider.Provider, error) {
			return funcProvider{
				fn: func(_ context.Context, req provider.Request) (provider.Response, error) {
					llmCalls.Add(1)
					return provider.Response{
						Model:      req.Model,
						StopReason: provider.StopReasonEndTurn,
						Message:    provider.NewTextMessage(provider.RoleAssistant, "## User Goal & Requirements\nSummary"),
					}, nil
				},
			}, nil
		},
	})
	if err != nil {
		t.Fatalf("service.New: %v", err)
	}
	defer func() { _ = svc.Close() }()

	// Validation errors.
	if _, err := svc.CompactSession(ctx, "tool-sess", service.CompactRequest{Strategy: "bogus"}); !errors.Is(err, service.ErrInvalidInput) {
		t.Errorf("invalid strategy err = %v, want ErrInvalidInput", err)
	}
	if _, err := svc.CompactSession(ctx, "tool-sess", service.CompactRequest{KeepTurns: intPtr(-1)}); !errors.Is(err, service.ErrInvalidInput) {
		t.Errorf("negative keep_turns err = %v, want ErrInvalidInput", err)
	}
	if _, err := svc.CompactSession(ctx, "tool-sess", service.CompactRequest{MaxToolBytes: -5}); !errors.Is(err, service.ErrInvalidInput) {
		t.Errorf("negative max_tool_bytes err = %v, want ErrInvalidInput", err)
	}

	// Auto dry-run on tool-sess: picks tool_prune, zero LLM calls, zero DB writes.
	dryPrune, err := svc.CompactSession(ctx, "tool-sess", service.CompactRequest{
		Strategy:  "auto",
		KeepTurns: intPtr(1),
		DryRun:    true,
	})
	if err != nil {
		t.Fatalf("dry prune: %v", err)
	}
	if dryPrune.Compacted || !dryPrune.DryRun || dryPrune.Strategy != store.CompactionStrategyToolPrune || dryPrune.PrunedToolResults != 1 {
		t.Fatalf("unexpected dryPrune: %+v", dryPrune)
	}
	if llmCalls.Load() != 0 {
		t.Fatalf("expected 0 LLM calls on dry prune, got %d", llmCalls.Load())
	}

	// Real auto compact on tool-sess: picks tool_prune (>=20% savings), zero LLM calls.
	realPrune, err := svc.CompactSession(ctx, "tool-sess", service.CompactRequest{
		Strategy:  "auto",
		KeepTurns: intPtr(1),
	})
	if err != nil {
		t.Fatalf("real prune: %v", err)
	}
	if !realPrune.Compacted || realPrune.CompactionID <= 0 || realPrune.Strategy != store.CompactionStrategyToolPrune || realPrune.PrunedToolResults != 1 {
		t.Fatalf("unexpected realPrune: %+v", realPrune)
	}
	if llmCalls.Load() != 0 {
		t.Fatalf("expected 0 LLM calls for auto tool_prune, got %d", llmCalls.Load())
	}

	// Repeat prune -> no-op.
	repeatPrune, err := svc.CompactSession(ctx, "tool-sess", service.CompactRequest{
		Strategy:  "prune",
		KeepTurns: intPtr(1),
	})
	if err != nil {
		t.Fatalf("repeat prune: %v", err)
	}
	if repeatPrune.Compacted || repeatPrune.PrunedToolResults != 0 {
		t.Fatalf("expected no-op repeat prune, got %+v", repeatPrune)
	}

	// Auto dry-run on text-sess: escalates to llm_summary plan, ZERO LLM calls.
	drySum, err := svc.CompactSession(ctx, "text-sess", service.CompactRequest{
		Strategy:  "auto",
		KeepTurns: intPtr(1),
		DryRun:    true,
	})
	if err != nil {
		t.Fatalf("dry summarize: %v", err)
	}
	if drySum.Compacted || !drySum.DryRun || drySum.Strategy != store.CompactionStrategyLLMSummary || drySum.MessageCount != 4 {
		t.Fatalf("unexpected drySum: %+v", drySum)
	}
	if llmCalls.Load() != 0 {
		t.Fatalf("expected 0 LLM calls on dry summarize, got %d", llmCalls.Load())
	}

	// Real auto compact on text-sess: escalates to llm_summary, 1 LLM call, falls back to DefaultModel.
	realSum, err := svc.CompactSession(ctx, "text-sess", service.CompactRequest{
		Strategy:  "auto",
		KeepTurns: intPtr(1),
	})
	if err != nil {
		t.Fatalf("real summarize: %v", err)
	}
	if !realSum.Compacted || realSum.CompactionID <= 0 || realSum.Strategy != store.CompactionStrategyLLMSummary || realSum.Model != "gemini-default" {
		t.Fatalf("unexpected realSum: %+v", realSum)
	}
	if llmCalls.Load() != 1 {
		t.Fatalf("expected 1 LLM call, got %d", llmCalls.Load())
	}

	// Repeat summarize -> no-op, HasActiveLLMSummary=true, zero additional LLM calls.
	repeatSum, err := svc.CompactSession(ctx, "text-sess", service.CompactRequest{
		Strategy:  "summarize",
		KeepTurns: intPtr(1),
	})
	if err != nil {
		t.Fatalf("repeat summarize: %v", err)
	}
	if repeatSum.Compacted || !repeatSum.HasActiveLLMSummary || llmCalls.Load() != 1 {
		t.Fatalf("unexpected repeatSum: %+v (llmCalls=%d)", repeatSum, llmCalls.Load())
	}

	// Shadowing guard: manual prune after active llm_summary -> ErrInvalidInput with actionable guidance.
	_, err = svc.CompactSession(ctx, "text-sess", service.CompactRequest{
		Strategy:  "prune",
		KeepTurns: intPtr(1),
	})
	if !errors.Is(err, service.ErrInvalidInput) || !strings.Contains(err.Error(), "--strategy summarize") {
		t.Fatalf("shadowing guard err = %v, want ErrInvalidInput mentioning --strategy summarize", err)
	}

	// KeepTurns=0 compacts all turns on a fresh session.
	seedToolTurns(t, st, "zero-keep", 1, 4000)
	zeroRes, err := svc.CompactSession(ctx, "zero-keep", service.CompactRequest{
		Strategy:  "prune",
		KeepTurns: intPtr(0),
	})
	if err != nil {
		t.Fatalf("keep_turns=0 prune: %v", err)
	}
	if !zeroRes.Compacted || zeroRes.PrunedToolResults != 1 {
		t.Fatalf("expected keep_turns=0 to prune turn 1, got %+v", zeroRes)
	}
}

func TestJSONLExportImportRoundTripAndErrors(t *testing.T) {
	ctx := context.Background()
	st := openTestSQLite(t)

	svc, err := service.New(service.Options{
		Store: st,
		ProviderFactory: func(context.Context) (provider.Provider, error) {
			return funcProvider{
				fn: func(_ context.Context, _ provider.Request) (provider.Response, error) {
					return provider.Response{
						Model:      "gemini-test",
						StopReason: provider.StopReasonEndTurn,
						Message:    provider.NewTextMessage(provider.RoleAssistant, "exported reply"),
					}, nil
				},
			}, nil
		},
	})
	if err != nil {
		t.Fatalf("service.New: %v", err)
	}
	defer func() { _ = svc.Close() }()

	if _, err := svc.CreateSession(ctx, service.CreateSessionRequest{ID: "src-sess"}); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	h, err := svc.StartRun(ctx, "src-sess", service.StartRunRequest{Prompt: "hello jsonl", NoTools: true})
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}
	if _, err := h.Wait(ctx); err != nil {
		t.Fatalf("Wait: %v", err)
	}

	var buf bytes.Buffer
	if err := svc.ExportJSONL(ctx, "src-sess", &buf); err != nil {
		t.Fatalf("ExportJSONL: %v", err)
	}
	if buf.Len() == 0 {
		t.Fatalf("expected non-empty JSONL export")
	}

	imported, err := svc.ImportJSONL(ctx, "dst-sess", bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatalf("ImportJSONL: %v", err)
	}
	if imported.ID != "dst-sess" || imported.RunCount != 1 {
		t.Fatalf("unexpected imported session: %+v", imported)
	}

	msgs, err := svc.ListMessages(ctx, "dst-sess")
	if err != nil {
		t.Fatalf("ListMessages(dst-sess): %v", err)
	}
	if len(msgs) != 2 || msgs[0].Message.Text() != "hello jsonl" || msgs[1].Message.Text() != "exported reply" {
		t.Fatalf("unexpected imported messages: %+v", msgs)
	}

	// Duplicate import -> ErrSessionExists.
	if _, err := svc.ImportJSONL(ctx, "dst-sess", bytes.NewReader(buf.Bytes())); !errors.Is(err, service.ErrSessionExists) {
		t.Errorf("duplicate ImportJSONL err = %v, want ErrSessionExists", err)
	}
	// Malformed JSONL -> ErrInvalidInput.
	if _, err := svc.ImportJSONL(ctx, "bad-json", strings.NewReader("{bad\n")); !errors.Is(err, service.ErrInvalidInput) {
		t.Errorf("malformed ImportJSONL err = %v, want ErrInvalidInput", err)
	}
	// Unsupported schema -> wraps both ErrInvalidInput and trace.ErrUnsupportedSchema.
	badSchema := `{"schema_version":99,"run_id":"r1","seq":1,"type":"run_completed"}` + "\n"
	if _, err := svc.ImportJSONL(ctx, "bad-schema", strings.NewReader(badSchema)); !errors.Is(err, service.ErrInvalidInput) || !errors.Is(err, trace.ErrUnsupportedSchema) {
		t.Errorf("unsupported schema err = %v, want ErrInvalidInput + trace.ErrUnsupportedSchema", err)
	}
}

func TestShutdownCancelsInFlightRunsAndRejectsNewWork(t *testing.T) {
	ctx := context.Background()
	st := openTestSQLite(t)

	var startedCount atomic.Int32
	allStarted := make(chan struct{})

	svc, err := service.New(service.Options{
		Store: st,
		ProviderFactory: func(context.Context) (provider.Provider, error) {
			return funcProvider{
				fn: func(ctx context.Context, _ provider.Request) (provider.Response, error) {
					if startedCount.Add(1) == 2 {
						close(allStarted)
					}
					<-ctx.Done()
					return provider.Response{}, ctx.Err()
				},
			}, nil
		},
	})
	if err != nil {
		t.Fatalf("service.New: %v", err)
	}

	for _, id := range []string{"shut-1", "shut-2"} {
		if _, err := svc.CreateSession(ctx, service.CreateSessionRequest{ID: id}); err != nil {
			t.Fatalf("CreateSession(%s): %v", id, err)
		}
	}

	h1, err := svc.StartRun(ctx, "shut-1", service.StartRunRequest{Prompt: "run 1", NoTools: true})
	if err != nil {
		t.Fatalf("StartRun(shut-1): %v", err)
	}
	h2, err := svc.StartRun(ctx, "shut-2", service.StartRunRequest{Prompt: "run 2", NoTools: true})
	if err != nil {
		t.Fatalf("StartRun(shut-2): %v", err)
	}

	<-allStarted

	shutdownCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := svc.Shutdown(shutdownCtx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}

	// Both runs must already be persisted as canceled in SQLite when Shutdown returns.
	for _, h := range []*service.RunHandle{h1, h2} {
		r, err := st.GetRun(ctx, h.SessionID, h.RunID)
		if err != nil {
			t.Fatalf("st.GetRun(%s, %s): %v", h.SessionID, h.RunID, err)
		}
		if r.StopReason != loop.StopReasonCanceled || r.FinishedAt == nil {
			t.Errorf("run (%s, %s) not finalized on Shutdown: %+v", h.SessionID, h.RunID, r)
		}
	}

	// Subsequent mutating/run calls must fail with ErrServiceClosed.
	if _, err := svc.StartRun(ctx, "shut-1", service.StartRunRequest{Prompt: "after", NoTools: true}); !errors.Is(err, service.ErrServiceClosed) {
		t.Errorf("StartRun after Shutdown err = %v, want ErrServiceClosed", err)
	}
	if _, err := svc.CreateSession(ctx, service.CreateSessionRequest{ID: "after"}); !errors.Is(err, service.ErrServiceClosed) {
		t.Errorf("CreateSession after Shutdown err = %v, want ErrServiceClosed", err)
	}
	if _, err := svc.UpdateSession(ctx, "shut-1", store.SessionPatch{Title: strPtr("x")}); !errors.Is(err, service.ErrServiceClosed) {
		t.Errorf("UpdateSession after Shutdown err = %v, want ErrServiceClosed", err)
	}
	if err := svc.DeleteSession(ctx, "shut-1"); !errors.Is(err, service.ErrServiceClosed) {
		t.Errorf("DeleteSession after Shutdown err = %v, want ErrServiceClosed", err)
	}
	if _, err := svc.CompactSession(ctx, "shut-1", service.CompactRequest{}); !errors.Is(err, service.ErrServiceClosed) {
		t.Errorf("CompactSession after Shutdown err = %v, want ErrServiceClosed", err)
	}
	if _, err := svc.ImportJSONL(ctx, "imp-after", strings.NewReader("")); !errors.Is(err, service.ErrServiceClosed) {
		t.Errorf("ImportJSONL after Shutdown err = %v, want ErrServiceClosed", err)
	}

	// Second Shutdown is idempotent.
	if err := svc.Shutdown(ctx); err != nil {
		t.Errorf("second Shutdown: %v", err)
	}
}

func TestRunTimeoutOnEventHookAndSubscribeCancellation(t *testing.T) {
	ctx := context.Background()
	st := openTestSQLite(t)

	var (
		gotModel        string
		gotSystemPrompt string
	)
	svc, err := service.New(service.Options{
		Store:        st,
		DefaultModel: "default-model",
		ProviderFactory: func(context.Context) (provider.Provider, error) {
			return funcProvider{
				fn: func(ctx context.Context, req provider.Request) (provider.Response, error) {
					gotModel = req.Model
					gotSystemPrompt = req.SystemPrompt
					if req.Messages[len(req.Messages)-1].Text() == "sleep" {
						<-ctx.Done()
						return provider.Response{}, ctx.Err()
					}
					return provider.Response{
						Model:      req.Model,
						StopReason: provider.StopReasonEndTurn,
						Message:    provider.NewTextMessage(provider.RoleAssistant, "quick"),
					}, nil
				},
			}, nil
		},
	})
	if err != nil {
		t.Fatalf("service.New: %v", err)
	}
	defer func() { _ = svc.Close() }()

	if _, err := svc.CreateSession(ctx, service.CreateSessionRequest{ID: "hook-sess"}); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	// Verify OnEvent hook, Model override, and SystemPrompt forwarding.
	var hookTypes []loop.EventType
	var hookMu sync.Mutex
	h1, err := svc.StartRun(ctx, "hook-sess", service.StartRunRequest{
		Prompt:       "hi",
		Model:        "override-model",
		SystemPrompt: "be terse",
		NoTools:      true,
		OnEvent: func(ev loop.Event) {
			hookMu.Lock()
			hookTypes = append(hookTypes, ev.Type)
			hookMu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("StartRun(hook): %v", err)
	}
	out1, err := h1.Wait(ctx)
	if err != nil || out1.RunErr != nil {
		t.Fatalf("h1.Wait: %+v, err=%v", out1, err)
	}
	if gotModel != "override-model" || gotSystemPrompt != "be terse" {
		t.Errorf("provider saw model=%q system=%q, want override-model / be terse", gotModel, gotSystemPrompt)
	}
	if len(hookTypes) == 0 || hookTypes[len(hookTypes)-1] != loop.EventRunCompleted {
		t.Errorf("unexpected OnEvent hook events: %v", hookTypes)
	}

	// Verify SubscribeRun error cases.
	if _, err := svc.SubscribeRun(ctx, "missing-sess", h1.RunID, 0); !errors.Is(err, service.ErrSessionNotFound) {
		t.Errorf("SubscribeRun(missing sess) err = %v, want ErrSessionNotFound", err)
	}
	if _, err := svc.SubscribeRun(ctx, "hook-sess", "missing-run", 0); !errors.Is(err, service.ErrRunNotFound) {
		t.Errorf("SubscribeRun(missing run) err = %v, want ErrRunNotFound", err)
	}
	if _, err := svc.SubscribeRun(ctx, "hook-sess", h1.RunID, -1); !errors.Is(err, service.ErrInvalidInput) {
		t.Errorf("SubscribeRun(negative afterSeq) err = %v, want ErrInvalidInput", err)
	}

	// Verify per-run Timeout and SubscribeRun context cancellation.
	h2, err := svc.StartRun(ctx, "hook-sess", service.StartRunRequest{
		Prompt:  "sleep",
		NoTools: true,
		Timeout: 120 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("StartRun(sleep): %v", err)
	}

	subCtx, subCancel := context.WithCancel(ctx)
	sub, err := svc.SubscribeRun(subCtx, "hook-sess", h2.RunID, 0)
	if err != nil {
		t.Fatalf("SubscribeRun(active): %v", err)
	}
	subCancel()
	for range sub.Events() {
	}
	if !errors.Is(sub.Err(), context.Canceled) {
		t.Errorf("canceled sub.Err() = %v, want context.Canceled", sub.Err())
	}
	sub.Close()

	// Underlying run is NOT canceled by subscriber cancel; it times out cleanly via Timeout.
	out2, err := h2.Wait(ctx)
	if err != nil {
		t.Fatalf("h2.Wait: %v", err)
	}
	if !errors.Is(out2.RunErr, context.DeadlineExceeded) || out2.Run.StopReason != loop.StopReasonCanceled {
		t.Fatalf("expected timeout DeadlineExceeded + StopReasonCanceled, got %+v", out2)
	}
}

func TestConcurrentStartRunNeverMisclassifiedAsInterrupted(t *testing.T) {
	ctx := context.Background()
	st := openTestSQLite(t)

	svc, err := service.New(service.Options{
		Store: st,
		ProviderFactory: func(context.Context) (provider.Provider, error) {
			return funcProvider{
				fn: func(_ context.Context, _ provider.Request) (provider.Response, error) {
					time.Sleep(2 * time.Millisecond)
					return provider.Response{
						StopReason: provider.StopReasonEndTurn,
						Message:    provider.NewTextMessage(provider.RoleAssistant, "ok"),
					}, nil
				},
			}, nil
		},
	})
	if err != nil {
		t.Fatalf("service.New: %v", err)
	}
	defer func() { _ = svc.Close() }()

	if _, err := svc.CreateSession(ctx, service.CreateSessionRequest{ID: "race-sess"}); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	stopReaders := make(chan struct{})
	errCh := make(chan error, 8)
	var readerWG sync.WaitGroup

	// Hammer GetSession, ListRuns, and GetRun concurrently while runs repeatedly start and finish.
	for i := 0; i < 4; i++ {
		readerWG.Add(1)
		go func() {
			defer readerWG.Done()
			for {
				select {
				case <-stopReaders:
					return
				default:
				}
				detail, err := svc.GetSession(ctx, "race-sess")
				if err != nil {
					errCh <- fmt.Errorf("GetSession: %w", err)
					return
				}
				for _, r := range detail.Runs {
					if r.State == service.RunStateInterrupted {
						errCh <- fmt.Errorf("GetSession misclassified run %s as interrupted (activeRunID=%q, finishedAt=%v)", r.Run.ID, detail.ActiveRunID, r.Run.FinishedAt)
						return
					}
					if r.State == service.RunStateRunning && detail.ActiveRunID != r.Run.ID {
						errCh <- fmt.Errorf("GetSession inconsistent ActiveRunID=%q for running run %s", detail.ActiveRunID, r.Run.ID)
						return
					}
				}
				runs, err := svc.ListRuns(ctx, "race-sess")
				if err != nil {
					errCh <- fmt.Errorf("ListRuns: %w", err)
					return
				}
				for _, r := range runs {
					if r.State == service.RunStateInterrupted {
						errCh <- fmt.Errorf("ListRuns misclassified run %s as interrupted", r.Run.ID)
						return
					}
					single, err := svc.GetRun(ctx, "race-sess", r.Run.ID)
					if err != nil {
						errCh <- fmt.Errorf("GetRun(%s): %w", r.Run.ID, err)
						return
					}
					if single.State == service.RunStateInterrupted {
						errCh <- fmt.Errorf("GetRun(%s) misclassified as interrupted", r.Run.ID)
						return
					}
				}
			}
		}()
	}

	const iterations = 25
	for i := 0; i < iterations; i++ {
		h, err := svc.StartRun(ctx, "race-sess", service.StartRunRequest{
			Prompt:        fmt.Sprintf("iter %d", i),
			NoTools:       true,
			NoAutoCompact: true,
		})
		if err != nil {
			close(stopReaders)
			readerWG.Wait()
			t.Fatalf("StartRun iter %d: %v", i, err)
		}
		if _, err := h.Wait(ctx); err != nil {
			close(stopReaders)
			readerWG.Wait()
			t.Fatalf("Wait iter %d: %v", i, err)
		}
	}

	close(stopReaders)
	readerWG.Wait()
	close(errCh)

	for err := range errCh {
		t.Fatal(err)
	}
}

type blockingBeginRunStore struct {
	store.Store
	afterBegin chan string
	release    chan struct{}
}

func (b *blockingBeginRunStore) BeginRun(ctx context.Context, sessionID string, run store.Run, initialMessages []provider.Message) (store.RunWriter, error) {
	rw, err := b.Store.BeginRun(ctx, sessionID, run, initialMessages)
	if err != nil {
		return nil, err
	}
	b.afterBegin <- rw.RunID()
	<-b.release
	return rw, nil
}

func TestStartRunBarrierProtectsGetRunAndCancelRunBetweenBeginRunAndPublish(t *testing.T) {
	ctx := context.Background()
	rawStore := openTestSQLite(t)

	wrapped := &blockingBeginRunStore{
		Store:      rawStore,
		afterBegin: make(chan string, 1),
		release:    make(chan struct{}),
	}

	inProvider := make(chan struct{})
	svc, err := service.New(service.Options{
		Store: wrapped,
		ProviderFactory: func(context.Context) (provider.Provider, error) {
			return funcProvider{
				fn: func(ctx context.Context, _ provider.Request) (provider.Response, error) {
					select {
					case <-inProvider:
					default:
						close(inProvider)
					}
					<-ctx.Done()
					return provider.Response{}, ctx.Err()
				},
			}, nil
		},
	})
	if err != nil {
		t.Fatalf("service.New: %v", err)
	}
	defer func() { _ = svc.Close() }()

	if _, err := svc.CreateSession(ctx, service.CreateSessionRequest{ID: "barrier-sess"}); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	handleCh := make(chan *service.RunHandle, 1)
	startErrCh := make(chan error, 1)
	go func() {
		h, err := svc.StartRun(ctx, "barrier-sess", service.StartRunRequest{Prompt: "wait", NoTools: true})
		if err != nil {
			startErrCh <- err
			return
		}
		handleCh <- h
	}()

	// Pause StartRun right after BeginRun has committed the unfinished row to SQLite
	// but BEFORE activeBySession has been populated.
	runID := <-wrapped.afterBegin

	getResCh := make(chan service.RunStatus, 1)
	getErrCh := make(chan error, 1)
	go func() {
		st, err := svc.GetRun(ctx, "barrier-sess", runID)
		if err != nil {
			getErrCh <- err
			return
		}
		getResCh <- st
	}()

	cancelResCh := make(chan service.RunStatus, 1)
	cancelErrCh := make(chan error, 1)
	go func() {
		st, err := svc.CancelRun(ctx, "barrier-sess", runID)
		if err != nil {
			cancelErrCh <- err
			return
		}
		cancelResCh <- st
	}()

	// Give GetRun and CancelRun a moment to hit the startDone barrier, then release StartRun.
	time.Sleep(15 * time.Millisecond)
	close(wrapped.release)

	select {
	case err := <-startErrCh:
		t.Fatalf("StartRun: %v", err)
	case h := <-handleCh:
		if _, err := h.Wait(ctx); err != nil {
			t.Fatalf("Wait: %v", err)
		}
	}

	select {
	case err := <-getErrCh:
		t.Fatalf("GetRun: %v", err)
	case st := <-getResCh:
		if st.State == service.RunStateInterrupted {
			t.Fatalf("GetRun during BeginRun->publish window misclassified run as interrupted: %+v", st)
		}
	}

	select {
	case err := <-cancelErrCh:
		t.Fatalf("CancelRun: %v", err)
	case st := <-cancelResCh:
		if st.State != service.RunStateCanceled || st.Run.StopReason != loop.StopReasonCanceled {
			t.Fatalf("CancelRun during BeginRun->publish window = %+v, want canceled", st)
		}
	}
}

func TestPanicInsideOnEventRunCompletedKeepsStoreConsistent(t *testing.T) {
	ctx := context.Background()
	st := openTestSQLite(t)

	svc, err := service.New(service.Options{
		Store: st,
		ProviderFactory: func(context.Context) (provider.Provider, error) {
			return funcProvider{
				fn: func(_ context.Context, _ provider.Request) (provider.Response, error) {
					return provider.Response{
						StopReason: provider.StopReasonEndTurn,
						Message:    provider.NewTextMessage(provider.RoleAssistant, "hello"),
					}, nil
				},
			}, nil
		},
	})
	if err != nil {
		t.Fatalf("service.New: %v", err)
	}
	defer func() { _ = svc.Close() }()

	if _, err := svc.CreateSession(ctx, service.CreateSessionRequest{ID: "hook-panic"}); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	h, err := svc.StartRun(ctx, "hook-panic", service.StartRunRequest{
		Prompt:  "go",
		NoTools: true,
		OnEvent: func(ev loop.Event) {
			if ev.Type == loop.EventRunCompleted {
				panic("hook boom on completion")
			}
		},
	})
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}

	out, err := h.Wait(ctx)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if out.RunErr == nil || !strings.Contains(out.RunErr.Error(), "hook boom on completion") {
		t.Fatalf("expected hook panic RunErr, got %v", out.RunErr)
	}
	if out.Run.StopReason != loop.StopReasonError || out.Run.FinishedAt == nil {
		t.Fatalf("runs table row mismatch: %+v", out.Run)
	}

	events, err := svc.ListEvents(ctx, "hook-panic", h.RunID, 0)
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	completedCount := 0
	for _, ev := range events {
		if ev.Type == loop.EventRunCompleted {
			completedCount++
			if ev.StopReason != loop.StopReasonError || !strings.Contains(ev.Error, "hook boom on completion") {
				t.Errorf("persisted EventRunCompleted mismatch: %+v", ev)
			}
		}
	}
	if completedCount != 1 {
		t.Errorf("persisted EventRunCompleted count = %d, want 1", completedCount)
	}
}
