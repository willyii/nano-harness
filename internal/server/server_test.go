package server_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/WillYii/nano-harness/internal/loop"
	"github.com/WillYii/nano-harness/internal/provider"
	"github.com/WillYii/nano-harness/internal/server"
	"github.com/WillYii/nano-harness/internal/service"
	"github.com/WillYii/nano-harness/internal/store/sqlite"
)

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

type apiErrorResp struct {
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

type sseFrame struct {
	ID    string
	Event string
	Data  string
}

type testEnv struct {
	t       *testing.T
	store   *sqlite.Store
	svc     *service.Service
	srv     *server.Server
	ts      *httptest.Server
	workDir string
}

func newTestEnv(t *testing.T, svcOpts service.Options, srvOpts server.Options) *testEnv {
	t.Helper()

	workDir := t.TempDir()
	dbPath := filepath.Join(t.TempDir(), "sessions.db")
	st, err := sqlite.Open(dbPath)
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}

	svcOpts.Store = st
	if svcOpts.DefaultWorkDir == "" {
		svcOpts.DefaultWorkDir = workDir
	}
	if svcOpts.DefaultModel == "" {
		svcOpts.DefaultModel = "test-model"
	}
	if svcOpts.ToolFactory == nil {
		svcOpts.ToolFactory = func(string) (loop.ToolExecutor, error) {
			return funcToolExecutor{
				defs: []provider.ToolDefinition{
					{Name: "echo", Description: "echo text"},
				},
				fn: func(_ context.Context, call provider.ToolCall) provider.ToolResult {
					return provider.ToolResult{
						CallID:  call.ID,
						Name:    call.Name,
						Content: map[string]any{"output": call.Args["text"]},
					}
				},
			}, nil
		}
	}

	svc, err := service.New(svcOpts)
	if err != nil {
		_ = st.Close()
		t.Fatalf("service.New: %v", err)
	}

	srvOpts.Service = svc
	if srvOpts.Version == "" {
		srvOpts.Version = "0.1.0-test"
	}
	if srvOpts.Logger == nil {
		srvOpts.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}

	srv, err := server.New(srvOpts)
	if err != nil {
		_ = svc.Close()
		_ = st.Close()
		t.Fatalf("server.New: %v", err)
	}

	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = svc.Shutdown(ctx)
		ts.Close()
		_ = st.Close()
	})

	return &testEnv{
		t:       t,
		store:   st,
		svc:     svc,
		srv:     srv,
		ts:      ts,
		workDir: workDir,
	}
}

func doRequest(t *testing.T, method, url string, body io.Reader, headers map[string]string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(method, url, body)
	if err != nil {
		t.Fatalf("http.NewRequest(%s %s): %v", method, url, err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("http.DefaultClient.Do(%s %s): %v", method, url, err)
	}
	return resp
}

func doJSON(t *testing.T, method, url string, payload any, headers map[string]string) (*http.Response, []byte) {
	t.Helper()
	var body io.Reader
	if payload != nil {
		switch v := payload.(type) {
		case string:
			body = strings.NewReader(v)
		case []byte:
			body = bytes.NewReader(v)
		default:
			raw, err := json.Marshal(v)
			if err != nil {
				t.Fatalf("json.Marshal: %v", err)
			}
			body = bytes.NewReader(raw)
		}
	}
	if headers == nil {
		headers = map[string]string{}
	}
	if _, ok := headers["Content-Type"]; !ok && payload != nil {
		headers["Content-Type"] = "application/json"
	}
	resp := doRequest(t, method, url, body, headers)
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("io.ReadAll: %v", err)
	}
	return resp, data
}

func assertAPIError(t *testing.T, resp *http.Response, body []byte, wantStatus int, wantCode string) {
	t.Helper()
	if resp.StatusCode != wantStatus {
		t.Fatalf("status = %d, want %d; body = %s", resp.StatusCode, wantStatus, string(body))
	}
	var errResp apiErrorResp
	if err := json.Unmarshal(body, &errResp); err != nil {
		t.Fatalf("unmarshal error body %q: %v", string(body), err)
	}
	if errResp.Error.Code != wantCode {
		t.Fatalf("error.code = %q, want %q; body = %s", errResp.Error.Code, wantCode, string(body))
	}
	if errResp.Error.Message == "" {
		t.Fatalf("error.message is empty; body = %s", string(body))
	}
}

func readSSEFrames(r io.Reader) ([]sseFrame, []string, error) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)

	var (
		frames   []sseFrame
		comments []string
		cur      sseFrame
		hasField bool
	)
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			if hasField {
				frames = append(frames, cur)
				cur = sseFrame{}
				hasField = false
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			comments = append(comments, strings.TrimSpace(strings.TrimPrefix(line, ":")))
			continue
		}
		key, val, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		val = strings.TrimPrefix(val, " ")
		hasField = true
		switch key {
		case "id":
			cur.ID = val
		case "event":
			cur.Event = val
		case "data":
			if cur.Data != "" {
				cur.Data += "\n"
			}
			cur.Data += val
		}
	}
	if hasField {
		frames = append(frames, cur)
	}
	return frames, comments, scanner.Err()
}

func TestNewValidation(t *testing.T) {
	if _, err := server.New(server.Options{}); !errors.Is(err, service.ErrInvalidInput) {
		t.Fatalf("New(nil service) err = %v, want ErrInvalidInput", err)
	}

	env := newTestEnv(t, service.Options{}, server.Options{})
	if _, err := server.New(server.Options{Service: env.svc, KeepAliveInterval: -time.Second}); !errors.Is(err, service.ErrInvalidInput) {
		t.Fatalf("New(negative keepalive) err = %v, want ErrInvalidInput", err)
	}
	if _, err := server.New(server.Options{Service: env.svc, MaxJSONBodyBytes: -1}); !errors.Is(err, service.ErrInvalidInput) {
		t.Fatalf("New(negative MaxJSONBodyBytes) err = %v, want ErrInvalidInput", err)
	}
	if _, err := server.New(server.Options{Service: env.svc, MaxImportBytes: -1}); !errors.Is(err, service.ErrInvalidInput) {
		t.Fatalf("New(negative MaxImportBytes) err = %v, want ErrInvalidInput", err)
	}
}

func TestHealthzAndBearerAuth(t *testing.T) {
	const token = "secret-bearer-token"
	env := newTestEnv(t, service.Options{}, server.Options{
		Version:  "1.2.3",
		APIToken: token,
	})

	// /healthz is always exempt from Bearer auth.
	resp, body := doJSON(t, http.MethodGet, env.ts.URL+"/healthz", nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /healthz status = %d, want 200; body=%s", resp.StatusCode, body)
	}
	var health struct {
		Status  string `json:"status"`
		Version string `json:"version"`
	}
	if err := json.Unmarshal(body, &health); err != nil {
		t.Fatalf("unmarshal health: %v", err)
	}
	if health.Status != "ok" || health.Version != "1.2.3" {
		t.Fatalf("health = %+v, want status=ok version=1.2.3", health)
	}

	// Missing, wrong, or malformed auth headers are rejected with 401.
	badHeaders := []map[string]string{
		nil,
		{"Authorization": "Bearer wrong-token"},
		{"Authorization": "Basic " + token},
		{"Authorization": token},
		{"Authorization": "Bearer " + token + " extra"},
	}
	for i, hdrs := range badHeaders {
		resp, body := doJSON(t, http.MethodGet, env.ts.URL+"/v1/sessions", nil, hdrs)
		assertAPIError(t, resp, body, http.StatusUnauthorized, "unauthorized")
		if got := resp.Header.Get("WWW-Authenticate"); got != "Bearer" {
			t.Errorf("case %d: WWW-Authenticate = %q, want Bearer", i, got)
		}
	}

	// Valid Bearer token succeeds.
	resp, body = doJSON(t, http.MethodGet, env.ts.URL+"/v1/sessions", nil, map[string]string{
		"Authorization": "Bearer " + token,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/sessions with valid token status = %d, want 200; body=%s", resp.StatusCode, body)
	}

	// Case-insensitive Bearer scheme is accepted.
	resp, body = doJSON(t, http.MethodGet, env.ts.URL+"/v1/sessions", nil, map[string]string{
		"Authorization": "bearer " + token,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/sessions with lowercase bearer status = %d, want 200; body=%s", resp.StatusCode, body)
	}
}

func TestSessionLifecycleAndMessages(t *testing.T) {
	env := newTestEnv(t, service.Options{
		ProviderFactory: func(context.Context) (provider.Provider, error) {
			return funcProvider{fn: func(_ context.Context, _ provider.Request) (provider.Response, error) {
				return provider.Response{
					Message:    provider.NewTextMessage(provider.RoleAssistant, "hello back"),
					StopReason: provider.StopReasonEndTurn,
					Usage:      provider.Usage{InputTokens: 10, OutputTokens: 5, TotalTokens: 15},
				}, nil
			}}, nil
		},
	}, server.Options{})

	// Create session with explicit ID.
	resp, body := doJSON(t, http.MethodPost, env.ts.URL+"/v1/sessions", map[string]any{
		"id":    "demo",
		"title": "Initial Title",
		"model": "gemini-custom",
	}, nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /v1/sessions status = %d, want 201; body=%s", resp.StatusCode, body)
	}
	var created struct {
		ID      string `json:"id"`
		Title   string `json:"title"`
		WorkDir string `json:"workdir"`
		Model   string `json:"model"`
	}
	if err := json.Unmarshal(body, &created); err != nil {
		t.Fatalf("unmarshal session: %v", err)
	}
	if created.ID != "demo" || created.Title != "Initial Title" || created.Model != "gemini-custom" || created.WorkDir != env.workDir {
		t.Fatalf("unexpected created session: %+v", created)
	}

	// Duplicate ID returns 409 session_exists.
	resp, body = doJSON(t, http.MethodPost, env.ts.URL+"/v1/sessions", map[string]any{"id": "demo"}, nil)
	assertAPIError(t, resp, body, http.StatusConflict, "session_exists")

	// Empty body allowed on POST /v1/sessions (auto-generates ID).
	resp, body = doJSON(t, http.MethodPost, env.ts.URL+"/v1/sessions", nil, nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /v1/sessions (empty body) status = %d, want 201; body=%s", resp.StatusCode, body)
	}

	// Strict JSON decoding rejects unknown fields, null, arrays, and trailing tokens.
	for _, bad := range []string{
		`{"unknown_field": true}`,
		`null`,
		`[]`,
		`{"id":"x"} {"extra":1}`,
		`{not-json}`,
	} {
		resp, body = doJSON(t, http.MethodPost, env.ts.URL+"/v1/sessions", bad, nil)
		assertAPIError(t, resp, body, http.StatusBadRequest, "invalid_input")
	}

	// List sessions with pagination and invalid query params.
	resp, body = doJSON(t, http.MethodGet, env.ts.URL+"/v1/sessions?limit=1&offset=0", nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/sessions status = %d, want 200; body=%s", resp.StatusCode, body)
	}
	var listResp struct {
		Sessions []map[string]any `json:"sessions"`
	}
	if err := json.Unmarshal(body, &listResp); err != nil {
		t.Fatalf("unmarshal list: %v", err)
	}
	if len(listResp.Sessions) != 1 {
		t.Fatalf("len(sessions) = %d, want 1", len(listResp.Sessions))
	}

	resp, body = doJSON(t, http.MethodGet, env.ts.URL+"/v1/sessions?limit=-1", nil, nil)
	assertAPIError(t, resp, body, http.StatusBadRequest, "invalid_input")
	resp, body = doJSON(t, http.MethodGet, env.ts.URL+"/v1/sessions?offset=abc", nil, nil)
	assertAPIError(t, resp, body, http.StatusBadRequest, "invalid_input")

	// PATCH session metadata.
	resp, body = doJSON(t, http.MethodPatch, env.ts.URL+"/v1/sessions/demo", map[string]any{
		"title": "Updated Title",
		"model": "gemini-updated",
	}, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PATCH /v1/sessions/demo status = %d, want 200; body=%s", resp.StatusCode, body)
	}
	var updated struct {
		Title string `json:"title"`
		Model string `json:"model"`
	}
	if err := json.Unmarshal(body, &updated); err != nil {
		t.Fatalf("unmarshal updated: %v", err)
	}
	if updated.Title != "Updated Title" || updated.Model != "gemini-updated" {
		t.Fatalf("updated = %+v", updated)
	}

	// PATCH with empty body fails with 400.
	resp, body = doJSON(t, http.MethodPatch, env.ts.URL+"/v1/sessions/demo", nil, nil)
	assertAPIError(t, resp, body, http.StatusBadRequest, "invalid_input")

	// Run one turn so messages exist for view=raw and view=active.
	resp, body = doJSON(t, http.MethodPost, env.ts.URL+"/v1/sessions/demo/runs", map[string]any{
		"prompt": "hi there",
	}, nil)
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("POST /runs status = %d, want 202; body=%s", resp.StatusCode, body)
	}
	var startResp struct {
		RunID     string `json:"run_id"`
		EventsURL string `json:"events_url"`
	}
	if err := json.Unmarshal(body, &startResp); err != nil {
		t.Fatalf("unmarshal startResp: %v", err)
	}

	// Drain SSE stream to wait for completion.
	sseResp := doRequest(t, http.MethodGet, env.ts.URL+startResp.EventsURL, nil, nil)
	_, _, err := readSSEFrames(sseResp.Body)
	_ = sseResp.Body.Close()
	if err != nil {
		t.Fatalf("readSSEFrames: %v", err)
	}

	// GET session detail.
	resp, body = doJSON(t, http.MethodGet, env.ts.URL+"/v1/sessions/demo", nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/sessions/demo status = %d, want 200; body=%s", resp.StatusCode, body)
	}
	var detail struct {
		Session      map[string]any   `json:"session"`
		ActiveRunID  string           `json:"active_run_id"`
		MessageCount int              `json:"message_count"`
		Compactions  []map[string]any `json:"compactions"`
		Runs         []map[string]any `json:"runs"`
	}
	if err := json.Unmarshal(body, &detail); err != nil {
		t.Fatalf("unmarshal detail: %v", err)
	}
	if detail.ActiveRunID != "" || detail.MessageCount != 2 || len(detail.Runs) != 1 || detail.Compactions == nil {
		t.Fatalf("unexpected detail: %+v", detail)
	}

	// GET messages?view=raw (default) and ?view=active and invalid view.
	resp, body = doJSON(t, http.MethodGet, env.ts.URL+"/v1/sessions/demo/messages", nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /messages status = %d, want 200; body=%s", resp.StatusCode, body)
	}
	var rawMsgs struct {
		View     string           `json:"view"`
		Messages []map[string]any `json:"messages"`
	}
	if err := json.Unmarshal(body, &rawMsgs); err != nil {
		t.Fatalf("unmarshal raw messages: %v", err)
	}
	if rawMsgs.View != "raw" || len(rawMsgs.Messages) != 2 {
		t.Fatalf("rawMsgs = %+v", rawMsgs)
	}

	resp, body = doJSON(t, http.MethodGet, env.ts.URL+"/v1/sessions/demo/messages?view=active", nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /messages?view=active status = %d, want 200; body=%s", resp.StatusCode, body)
	}
	var activeMsgs struct {
		View     string             `json:"view"`
		Messages []provider.Message `json:"messages"`
		RawCount int                `json:"raw_count"`
	}
	if err := json.Unmarshal(body, &activeMsgs); err != nil {
		t.Fatalf("unmarshal active messages: %v", err)
	}
	if activeMsgs.View != "active" || len(activeMsgs.Messages) != 2 || activeMsgs.RawCount != 2 {
		t.Fatalf("activeMsgs = %+v", activeMsgs)
	}

	resp, body = doJSON(t, http.MethodGet, env.ts.URL+"/v1/sessions/demo/messages?view=bogus", nil, nil)
	assertAPIError(t, resp, body, http.StatusBadRequest, "invalid_input")

	// DELETE session -> 204, then GET -> 404.
	resp, body = doJSON(t, http.MethodDelete, env.ts.URL+"/v1/sessions/demo", nil, nil)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("DELETE /v1/sessions/demo status = %d, want 204; body=%s", resp.StatusCode, body)
	}
	resp, body = doJSON(t, http.MethodGet, env.ts.URL+"/v1/sessions/demo", nil, nil)
	assertAPIError(t, resp, body, http.StatusNotFound, "session_not_found")
}

func TestWorkDirGuard(t *testing.T) {
	allowedRoot := t.TempDir()
	outsideDir := t.TempDir()
	insideDir := filepath.Join(allowedRoot, "project")
	if err := os.MkdirAll(insideDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}

	env := newTestEnv(t, service.Options{
		DefaultWorkDir:  allowedRoot,
		AllowedWorkDirs: []string{allowedRoot},
	}, server.Options{})

	resp, body := doJSON(t, http.MethodPost, env.ts.URL+"/v1/sessions", map[string]any{
		"id":      "bad-dir",
		"workdir": outsideDir,
	}, nil)
	assertAPIError(t, resp, body, http.StatusForbidden, "workdir_not_allowed")

	resp, body = doJSON(t, http.MethodPost, env.ts.URL+"/v1/sessions", map[string]any{
		"id":      "good-dir",
		"workdir": insideDir,
	}, nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /v1/sessions with allowed workdir status = %d, want 201; body=%s", resp.StatusCode, body)
	}
}

func TestRunStartSSEAndJSONEvents(t *testing.T) {
	var step atomic.Int32
	env := newTestEnv(t, service.Options{
		ProviderFactory: func(context.Context) (provider.Provider, error) {
			return funcProvider{fn: func(_ context.Context, _ provider.Request) (provider.Response, error) {
				if step.Add(1) == 1 {
					return provider.Response{
						Message: provider.Message{
							Role: provider.RoleAssistant,
							Parts: []provider.Part{
								{
									Kind: provider.PartToolCall,
									ToolCall: &provider.ToolCall{
										ID:   "call-1",
										Name: "echo",
										Args: map[string]any{"text": "ping"},
									},
								},
							},
						},
						StopReason: provider.StopReasonToolCalls,
						Usage:      provider.Usage{InputTokens: 12, OutputTokens: 6, TotalTokens: 18},
					}, nil
				}
				return provider.Response{
					Message:    provider.NewTextMessage(provider.RoleAssistant, "done: ping"),
					StopReason: provider.StopReasonEndTurn,
					Usage:      provider.Usage{InputTokens: 20, OutputTokens: 8, TotalTokens: 28},
				}, nil
			}}, nil
		},
	}, server.Options{})

	resp, body := doJSON(t, http.MethodPost, env.ts.URL+"/v1/sessions", map[string]any{"id": "sse-demo"}, nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create session: %d %s", resp.StatusCode, body)
	}

	resp, body = doJSON(t, http.MethodPost, env.ts.URL+"/v1/sessions/sse-demo/runs", map[string]any{
		"prompt": "run echo",
	}, nil)
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("POST /runs status = %d, want 202; body=%s", resp.StatusCode, body)
	}
	var started struct {
		SessionID string `json:"session_id"`
		RunID     string `json:"run_id"`
		State     string `json:"state"`
		EventsURL string `json:"events_url"`
	}
	if err := json.Unmarshal(body, &started); err != nil {
		t.Fatalf("unmarshal start run: %v", err)
	}
	wantURL := fmt.Sprintf("/v1/sessions/sse-demo/runs/%s/events", started.RunID)
	if started.SessionID != "sse-demo" || started.State != "running" || started.EventsURL != wantURL {
		t.Fatalf("unexpected start run response: %+v", started)
	}

	// Stream via SSE (also verify Accept: application/json, text/event-stream selects SSE).
	sseResp := doRequest(t, http.MethodGet, env.ts.URL+started.EventsURL, nil, map[string]string{
		"Accept": "application/json, text/event-stream",
	})
	defer sseResp.Body.Close()

	if sseResp.StatusCode != http.StatusOK {
		t.Fatalf("GET events SSE status = %d, want 200", sseResp.StatusCode)
	}
	if got := sseResp.Header.Get("Content-Type"); !strings.HasPrefix(got, "text/event-stream") {
		t.Fatalf("Content-Type = %q, want text/event-stream", got)
	}
	if got := sseResp.Header.Get("Cache-Control"); got != "no-cache" {
		t.Fatalf("Cache-Control = %q, want no-cache", got)
	}
	if got := sseResp.Header.Get("X-Accel-Buffering"); got != "no" {
		t.Fatalf("X-Accel-Buffering = %q, want no", got)
	}

	frames, _, err := readSSEFrames(sseResp.Body)
	if err != nil {
		t.Fatalf("readSSEFrames: %v", err)
	}
	if len(frames) < 5 {
		t.Fatalf("expected >= 5 SSE frames, got %d", len(frames))
	}
	if frames[0].Event != string(loop.EventRunStarted) {
		t.Fatalf("first event = %q, want run_started", frames[0].Event)
	}
	if frames[len(frames)-1].Event != string(loop.EventRunCompleted) {
		t.Fatalf("last event = %q, want run_completed", frames[len(frames)-1].Event)
	}

	sawToolStart := false
	sawToolResult := false
	for i, f := range frames {
		wantSeq := i + 1
		if f.ID != strconv.Itoa(wantSeq) {
			t.Fatalf("frame %d id = %q, want %d", i, f.ID, wantSeq)
		}
		var ev struct {
			SessionID string `json:"session_id"`
			RunID     string `json:"run_id"`
			Seq       int    `json:"seq"`
			Type      string `json:"type"`
		}
		if err := json.Unmarshal([]byte(f.Data), &ev); err != nil {
			t.Fatalf("unmarshal frame %d data: %v", i, err)
		}
		if ev.SessionID != "sse-demo" || ev.RunID != started.RunID || ev.Seq != wantSeq || ev.Type != f.Event {
			t.Fatalf("frame %d mismatch: ev=%+v frame=%+v", i, ev, f)
		}
		if ev.Type == string(loop.EventToolCallStart) {
			sawToolStart = true
		}
		if ev.Type == string(loop.EventToolCallResult) {
			sawToolResult = true
		}
	}
	if !sawToolStart || !sawToolResult {
		t.Fatalf("expected tool_call_start and tool_call_result events")
	}

	// Verify GET /runs and GET /runs/{run_id}.
	resp, body = doJSON(t, http.MethodGet, env.ts.URL+"/v1/sessions/sse-demo/runs", nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /runs status = %d; body=%s", resp.StatusCode, body)
	}
	resp, body = doJSON(t, http.MethodGet, env.ts.URL+"/v1/sessions/sse-demo/runs/"+started.RunID, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /runs/{run_id} status = %d; body=%s", resp.StatusCode, body)
	}
	var runInfo struct {
		ID         string         `json:"id"`
		State      string         `json:"state"`
		StopReason string         `json:"stop_reason"`
		Steps      int            `json:"steps"`
		Usage      provider.Usage `json:"usage"`
	}
	if err := json.Unmarshal(body, &runInfo); err != nil {
		t.Fatalf("unmarshal runInfo: %v", err)
	}
	if runInfo.State != "completed" || runInfo.StopReason != "completed" || runInfo.Steps != 2 || runInfo.Usage.TotalTokens != 46 {
		t.Fatalf("unexpected runInfo: %+v", runInfo)
	}

	// Verify JSON array format via ?format=json and via Accept: application/json.
	resp, body = doJSON(t, http.MethodGet, env.ts.URL+started.EventsURL+"?format=json", nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET events?format=json status = %d; body=%s", resp.StatusCode, body)
	}
	var jsonEvents []map[string]any
	if err := json.Unmarshal(body, &jsonEvents); err != nil {
		t.Fatalf("unmarshal json events: %v", err)
	}
	if len(jsonEvents) != len(frames) {
		t.Fatalf("len(jsonEvents) = %d, want %d", len(jsonEvents), len(frames))
	}

	resp, body = doJSON(t, http.MethodGet, env.ts.URL+started.EventsURL, nil, map[string]string{
		"Accept": "application/json",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET events Accept: application/json status = %d; body=%s", resp.StatusCode, body)
	}
	var acceptEvents []map[string]any
	if err := json.Unmarshal(body, &acceptEvents); err != nil {
		t.Fatalf("unmarshal accept events: %v", err)
	}
	if len(acceptEvents) != len(frames) {
		t.Fatalf("len(acceptEvents) = %d, want %d", len(acceptEvents), len(frames))
	}

	// Verify after_seq takes precedence over Last-Event-ID.
	resp, body = doJSON(t, http.MethodGet, env.ts.URL+started.EventsURL+"?format=json&after_seq=3", nil, map[string]string{
		"Last-Event-ID": "1",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET events after_seq=3 status = %d; body=%s", resp.StatusCode, body)
	}
	var filtered []struct {
		Seq int `json:"seq"`
	}
	if err := json.Unmarshal(body, &filtered); err != nil {
		t.Fatalf("unmarshal filtered: %v", err)
	}
	if len(filtered) != len(frames)-3 || filtered[0].Seq != 4 {
		t.Fatalf("filtered = %+v, want seq 4..%d", filtered, len(frames))
	}

	// Invalid cursor / format / missing run returns 400 / 404.
	resp, body = doJSON(t, http.MethodGet, env.ts.URL+started.EventsURL+"?after_seq=-1", nil, nil)
	assertAPIError(t, resp, body, http.StatusBadRequest, "invalid_input")
	resp, body = doJSON(t, http.MethodGet, env.ts.URL+started.EventsURL, nil, map[string]string{"Last-Event-ID": "nope"})
	assertAPIError(t, resp, body, http.StatusBadRequest, "invalid_input")
	resp, body = doJSON(t, http.MethodGet, env.ts.URL+started.EventsURL+"?format=xml", nil, nil)
	assertAPIError(t, resp, body, http.StatusBadRequest, "invalid_input")
	resp, body = doJSON(t, http.MethodGet, env.ts.URL+"/v1/sessions/sse-demo/runs/no-such-run/events", nil, nil)
	assertAPIError(t, resp, body, http.StatusNotFound, "run_not_found")
}

func TestSSEDisconnectIsolationAndReconnect(t *testing.T) {
	modelStarted := make(chan struct{})
	releaseModel := make(chan struct{})
	var step atomic.Int32

	env := newTestEnv(t, service.Options{
		ProviderFactory: func(context.Context) (provider.Provider, error) {
			return funcProvider{fn: func(ctx context.Context, _ provider.Request) (provider.Response, error) {
				if step.Add(1) == 1 {
					close(modelStarted)
					select {
					case <-releaseModel:
					case <-ctx.Done():
						return provider.Response{}, ctx.Err()
					}
					return provider.Response{
						Message: provider.Message{
							Role: provider.RoleAssistant,
							Parts: []provider.Part{
								{
									Kind: provider.PartToolCall,
									ToolCall: &provider.ToolCall{
										ID:   "c1",
										Name: "echo",
										Args: map[string]any{"text": "still-alive"},
									},
								},
							},
						},
						StopReason: provider.StopReasonToolCalls,
					}, nil
				}
				return provider.Response{
					Message:    provider.NewTextMessage(provider.RoleAssistant, "completed after disconnect"),
					StopReason: provider.StopReasonEndTurn,
				}, nil
			}}, nil
		},
	}, server.Options{})

	_, _ = doJSON(t, http.MethodPost, env.ts.URL+"/v1/sessions", map[string]any{"id": "iso"}, nil)
	resp, body := doJSON(t, http.MethodPost, env.ts.URL+"/v1/sessions/iso/runs", map[string]any{"prompt": "go"}, nil)
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("start run: %d %s", resp.StatusCode, body)
	}
	var started struct {
		RunID     string `json:"run_id"`
		EventsURL string `json:"events_url"`
	}
	_ = json.Unmarshal(body, &started)

	<-modelStarted

	// Client #1 connects, reads initial frames, then disconnects mid-run.
	reqCtx, cancelReq := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, env.ts.URL+started.EventsURL, nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	sseResp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("Do SSE #1: %v", err)
	}

	reader := bufio.NewReader(sseResp.Body)
	var seenFirst []int
	for len(seenFirst) < 2 {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatalf("read initial SSE lines: %v", err)
		}
		if strings.HasPrefix(line, "id: ") {
			seq, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(line, "id: ")))
			if err != nil {
				t.Fatalf("parse seq: %v", err)
			}
			seenFirst = append(seenFirst, seq)
		}
	}
	lastSeq := seenFirst[len(seenFirst)-1]

	// Disconnect client #1 mid-run.
	cancelReq()
	_ = sseResp.Body.Close()

	// Release model so the run finishes on its own (proving disconnect did not cancel it).
	close(releaseModel)

	// Reconnect client #2 with Last-Event-ID and read through run_completed.
	sseResp2 := doRequest(t, http.MethodGet, env.ts.URL+started.EventsURL, nil, map[string]string{
		"Last-Event-ID": strconv.Itoa(lastSeq),
	})
	defer sseResp2.Body.Close()
	frames2, _, err := readSSEFrames(sseResp2.Body)
	if err != nil {
		t.Fatalf("readSSEFrames #2: %v", err)
	}
	if len(frames2) == 0 {
		t.Fatalf("expected replayed/tailed frames after reconnect")
	}
	if frames2[len(frames2)-1].Event != string(loop.EventRunCompleted) {
		t.Fatalf("last frame after reconnect = %q, want run_completed", frames2[len(frames2)-1].Event)
	}

	// Verify strict contiguous sequence with zero duplicates or gaps across disconnect/reconnect.
	expectedSeq := lastSeq + 1
	for _, f := range frames2 {
		gotSeq, err := strconv.Atoi(f.ID)
		if err != nil {
			t.Fatalf("invalid frame id %q: %v", f.ID, err)
		}
		if gotSeq != expectedSeq {
			t.Fatalf("reconnect frame seq = %d, want %d (frames=%+v)", gotSeq, expectedSeq, frames2)
		}
		expectedSeq++
	}

	// Confirm run completed cleanly (NOT canceled).
	resp, body = doJSON(t, http.MethodGet, env.ts.URL+"/v1/sessions/iso/runs/"+started.RunID, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET run status = %d; body=%s", resp.StatusCode, body)
	}
	var runInfo struct {
		State      string `json:"state"`
		StopReason string `json:"stop_reason"`
	}
	_ = json.Unmarshal(body, &runInfo)
	if runInfo.State != "completed" || runInfo.StopReason != "completed" {
		t.Fatalf("run after SSE disconnect = %+v, want completed", runInfo)
	}
}

func TestConcurrencyConflictSessionBusy(t *testing.T) {
	startedCh := make(chan struct{})
	releaseCh := make(chan struct{})

	env := newTestEnv(t, service.Options{
		ProviderFactory: func(context.Context) (provider.Provider, error) {
			return funcProvider{fn: func(ctx context.Context, _ provider.Request) (provider.Response, error) {
				close(startedCh)
				select {
				case <-releaseCh:
					return provider.Response{
						Message:    provider.NewTextMessage(provider.RoleAssistant, "finished"),
						StopReason: provider.StopReasonEndTurn,
					}, nil
				case <-ctx.Done():
					return provider.Response{}, ctx.Err()
				}
			}}, nil
		},
	}, server.Options{})

	_, _ = doJSON(t, http.MethodPost, env.ts.URL+"/v1/sessions", map[string]any{"id": "busy"}, nil)
	resp, body := doJSON(t, http.MethodPost, env.ts.URL+"/v1/sessions/busy/runs", map[string]any{"prompt": "block"}, nil)
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("start run: %d %s", resp.StatusCode, body)
	}
	var started struct {
		RunID string `json:"run_id"`
	}
	_ = json.Unmarshal(body, &started)

	<-startedCh

	// GET session detail reports active_run_id and running state.
	resp, body = doJSON(t, http.MethodGet, env.ts.URL+"/v1/sessions/busy", nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /sessions/busy: %d %s", resp.StatusCode, body)
	}
	var detail struct {
		ActiveRunID string `json:"active_run_id"`
		Runs        []struct {
			ID    string `json:"id"`
			State string `json:"state"`
		} `json:"runs"`
	}
	_ = json.Unmarshal(body, &detail)
	if detail.ActiveRunID != started.RunID || len(detail.Runs) != 1 || detail.Runs[0].State != "running" {
		t.Fatalf("unexpected busy detail: %+v", detail)
	}

	// Overlapping POST /runs -> 409 session_busy.
	resp, body = doJSON(t, http.MethodPost, env.ts.URL+"/v1/sessions/busy/runs", map[string]any{"prompt": "second"}, nil)
	assertAPIError(t, resp, body, http.StatusConflict, "session_busy")

	// Overlapping DELETE /sessions/{id} -> 409 session_busy.
	resp, body = doJSON(t, http.MethodDelete, env.ts.URL+"/v1/sessions/busy", nil, nil)
	assertAPIError(t, resp, body, http.StatusConflict, "session_busy")

	// Overlapping POST /compact -> 409 session_busy.
	resp, body = doJSON(t, http.MethodPost, env.ts.URL+"/v1/sessions/busy/compact", map[string]any{"strategy": "prune"}, nil)
	assertAPIError(t, resp, body, http.StatusConflict, "session_busy")

	close(releaseCh)
}

func TestCancelRunAndIdempotency(t *testing.T) {
	startedCh := make(chan struct{})
	env := newTestEnv(t, service.Options{
		ProviderFactory: func(context.Context) (provider.Provider, error) {
			return funcProvider{fn: func(ctx context.Context, _ provider.Request) (provider.Response, error) {
				close(startedCh)
				<-ctx.Done()
				return provider.Response{}, ctx.Err()
			}}, nil
		},
	}, server.Options{})

	_, _ = doJSON(t, http.MethodPost, env.ts.URL+"/v1/sessions", map[string]any{"id": "cancel-me"}, nil)
	resp, body := doJSON(t, http.MethodPost, env.ts.URL+"/v1/sessions/cancel-me/runs", map[string]any{"prompt": "wait forever"}, nil)
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("start run: %d %s", resp.StatusCode, body)
	}
	var started struct {
		RunID     string `json:"run_id"`
		EventsURL string `json:"events_url"`
	}
	_ = json.Unmarshal(body, &started)

	<-startedCh

	// Open SSE listener concurrently to observe run_completed with stop_reason: canceled.
	sseDone := make(chan []sseFrame, 1)
	go func() {
		r := doRequest(t, http.MethodGet, env.ts.URL+started.EventsURL, nil, nil)
		defer r.Body.Close()
		frames, _, _ := readSSEFrames(r.Body)
		sseDone <- frames
	}()

	// Cancel active run.
	resp, body = doJSON(t, http.MethodPost, env.ts.URL+"/v1/sessions/cancel-me/runs/"+started.RunID+"/cancel", nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST cancel status = %d; body=%s", resp.StatusCode, body)
	}
	var canceled struct {
		State      string `json:"state"`
		StopReason string `json:"stop_reason"`
	}
	_ = json.Unmarshal(body, &canceled)
	if canceled.State != "canceled" || canceled.StopReason != "canceled" {
		t.Fatalf("canceled = %+v, want state=canceled stop_reason=canceled", canceled)
	}

	// Second cancel on terminal run is idempotent.
	resp, body = doJSON(t, http.MethodPost, env.ts.URL+"/v1/sessions/cancel-me/runs/"+started.RunID+"/cancel", nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("idempotent POST cancel status = %d; body=%s", resp.StatusCode, body)
	}
	var canceledAgain struct {
		State      string `json:"state"`
		StopReason string `json:"stop_reason"`
	}
	_ = json.Unmarshal(body, &canceledAgain)
	if canceledAgain.State != "canceled" || canceledAgain.StopReason != "canceled" {
		t.Fatalf("canceledAgain = %+v", canceledAgain)
	}

	frames := <-sseDone
	if len(frames) == 0 || frames[len(frames)-1].Event != string(loop.EventRunCompleted) {
		t.Fatalf("expected run_completed frame on cancel, got %+v", frames)
	}
}

func TestCompactionExportAndImportRoundTrip(t *testing.T) {
	largeOutput := strings.Repeat("x", 4000)
	var callNum atomic.Int32

	env := newTestEnv(t, service.Options{
		ProviderFactory: func(context.Context) (provider.Provider, error) {
			return funcProvider{fn: func(_ context.Context, _ provider.Request) (provider.Response, error) {
				n := callNum.Add(1)
				if n == 1 {
					return provider.Response{
						Message: provider.Message{
							Role: provider.RoleAssistant,
							Parts: []provider.Part{{
								Kind: provider.PartToolCall,
								ToolCall: &provider.ToolCall{
									ID:   "big-call",
									Name: "echo",
									Args: map[string]any{"text": largeOutput},
								},
							}},
						},
						StopReason: provider.StopReasonToolCalls,
					}, nil
				}
				return provider.Response{
					Message:    provider.NewTextMessage(provider.RoleAssistant, fmt.Sprintf("reply-%d", n)),
					StopReason: provider.StopReasonEndTurn,
				}, nil
			}}, nil
		},
	}, server.Options{})

	_, _ = doJSON(t, http.MethodPost, env.ts.URL+"/v1/sessions", map[string]any{"id": "src"}, nil)

	// Run 3 turns so the first turn's large tool result is eligible for pruning with keep_turns=1.
	for i := 1; i <= 3; i++ {
		resp, body := doJSON(t, http.MethodPost, env.ts.URL+"/v1/sessions/src/runs", map[string]any{
			"prompt":          fmt.Sprintf("turn-%d", i),
			"no_auto_compact": true,
		}, nil)
		if resp.StatusCode != http.StatusAccepted {
			t.Fatalf("turn %d start run: %d %s", i, resp.StatusCode, body)
		}
		var started struct {
			EventsURL string `json:"events_url"`
		}
		_ = json.Unmarshal(body, &started)
		sseResp := doRequest(t, http.MethodGet, env.ts.URL+started.EventsURL, nil, nil)
		_, _, _ = readSSEFrames(sseResp.Body)
		_ = sseResp.Body.Close()
	}

	// Dry-run prune compaction.
	keepTurns := 1
	resp, body := doJSON(t, http.MethodPost, env.ts.URL+"/v1/sessions/src/compact", map[string]any{
		"strategy":       "prune",
		"keep_turns":     keepTurns,
		"max_tool_bytes": 128,
		"dry_run":        true,
	}, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("dry-run compact: %d %s", resp.StatusCode, body)
	}
	var dryRes struct {
		Compacted         bool `json:"compacted"`
		DryRun            bool `json:"dry_run"`
		PrunedToolResults int  `json:"pruned_tool_results"`
	}
	_ = json.Unmarshal(body, &dryRes)
	if dryRes.Compacted || !dryRes.DryRun || dryRes.PrunedToolResults == 0 {
		t.Fatalf("unexpected dry-run compact result: %+v", dryRes)
	}

	// Real prune compaction.
	resp, body = doJSON(t, http.MethodPost, env.ts.URL+"/v1/sessions/src/compact", map[string]any{
		"strategy":       "prune",
		"keep_turns":     keepTurns,
		"max_tool_bytes": 128,
	}, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("real compact: %d %s", resp.StatusCode, body)
	}
	var compRes struct {
		Compacted         bool   `json:"compacted"`
		Strategy          string `json:"strategy"`
		CompactionID      int64  `json:"compaction_id"`
		PrunedToolResults int    `json:"pruned_tool_results"`
		TokensBefore      int    `json:"tokens_before"`
		TokensAfter       int    `json:"tokens_after"`
	}
	_ = json.Unmarshal(body, &compRes)
	if !compRes.Compacted || compRes.CompactionID == 0 || compRes.PrunedToolResults == 0 || compRes.TokensAfter >= compRes.TokensBefore {
		t.Fatalf("unexpected compact result: %+v", compRes)
	}

	// GET /compactions lists the persisted compaction.
	resp, body = doJSON(t, http.MethodGet, env.ts.URL+"/v1/sessions/src/compactions", nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /compactions: %d %s", resp.StatusCode, body)
	}
	var compList struct {
		Compactions []struct {
			ID int64 `json:"id"`
		} `json:"compactions"`
	}
	_ = json.Unmarshal(body, &compList)
	if len(compList.Compactions) != 1 || compList.Compactions[0].ID != compRes.CompactionID {
		t.Fatalf("compList = %+v", compList)
	}

	// GET /messages?view=active reflects the active compaction.
	resp, body = doJSON(t, http.MethodGet, env.ts.URL+"/v1/sessions/src/messages?view=active", nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /messages?view=active: %d %s", resp.StatusCode, body)
	}
	var activeResp struct {
		Compaction *struct {
			ID int64 `json:"id"`
		} `json:"compaction"`
	}
	_ = json.Unmarshal(body, &activeResp)
	if activeResp.Compaction == nil || activeResp.Compaction.ID != compRes.CompactionID {
		t.Fatalf("expected active compaction in view=active, got %s", body)
	}

	// Export JSONL.
	exportResp := doRequest(t, http.MethodGet, env.ts.URL+"/v1/sessions/src/export", nil, nil)
	exportBytes, err := io.ReadAll(exportResp.Body)
	_ = exportResp.Body.Close()
	if err != nil {
		t.Fatalf("read export: %v", err)
	}
	if exportResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /export status = %d; body=%s", exportResp.StatusCode, exportBytes)
	}
	if got := exportResp.Header.Get("Content-Type"); !strings.HasPrefix(got, "application/x-ndjson") {
		t.Fatalf("export Content-Type = %q, want application/x-ndjson", got)
	}
	if len(bytes.TrimSpace(exportBytes)) == 0 {
		t.Fatalf("export body is empty")
	}

	// Export missing session returns JSON 404.
	resp, body = doJSON(t, http.MethodGet, env.ts.URL+"/v1/sessions/does-not-exist/export", nil, nil)
	assertAPIError(t, resp, body, http.StatusNotFound, "session_not_found")

	// Import missing ?id returns 400.
	resp, body = doJSON(t, http.MethodPost, env.ts.URL+"/v1/sessions/import", exportBytes, map[string]string{
		"Content-Type": "application/x-ndjson",
	})
	assertAPIError(t, resp, body, http.StatusBadRequest, "invalid_input")

	// Import malformed JSONL returns 400.
	resp, body = doJSON(t, http.MethodPost, env.ts.URL+"/v1/sessions/import?id=bad-import", "not-valid-jsonl\n", map[string]string{
		"Content-Type": "application/x-ndjson",
	})
	assertAPIError(t, resp, body, http.StatusBadRequest, "invalid_input")

	// Import exported JSONL under a new session ID -> 201.
	resp, body = doJSON(t, http.MethodPost, env.ts.URL+"/v1/sessions/import?id=dst", exportBytes, map[string]string{
		"Content-Type": "application/x-ndjson",
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /import status = %d, want 201; body=%s", resp.StatusCode, body)
	}
	var imported struct {
		ID       string `json:"id"`
		RunCount int    `json:"run_count"`
	}
	_ = json.Unmarshal(body, &imported)
	if imported.ID != "dst" || imported.RunCount != 3 {
		t.Fatalf("imported = %+v, want id=dst run_count=3", imported)
	}

	// Duplicate import returns 409 session_exists.
	resp, body = doJSON(t, http.MethodPost, env.ts.URL+"/v1/sessions/import?id=dst", exportBytes, map[string]string{
		"Content-Type": "application/x-ndjson",
	})
	assertAPIError(t, resp, body, http.StatusConflict, "session_exists")

	// Re-export imported session and verify line counts match.
	reExportResp := doRequest(t, http.MethodGet, env.ts.URL+"/v1/sessions/dst/export", nil, nil)
	reExportBytes, _ := io.ReadAll(reExportResp.Body)
	_ = reExportResp.Body.Close()
	srcLines := strings.Split(strings.TrimSpace(string(exportBytes)), "\n")
	dstLines := strings.Split(strings.TrimSpace(string(reExportBytes)), "\n")
	if len(srcLines) != len(dstLines) {
		t.Fatalf("round-trip export lines = %d, want %d", len(dstLines), len(srcLines))
	}
}

func TestSSEKeepAlive(t *testing.T) {
	releaseCh := make(chan struct{})
	env := newTestEnv(t, service.Options{
		ProviderFactory: func(context.Context) (provider.Provider, error) {
			return funcProvider{fn: func(ctx context.Context, _ provider.Request) (provider.Response, error) {
				select {
				case <-releaseCh:
					return provider.Response{
						Message:    provider.NewTextMessage(provider.RoleAssistant, "done"),
						StopReason: provider.StopReasonEndTurn,
					}, nil
				case <-ctx.Done():
					return provider.Response{}, ctx.Err()
				}
			}}, nil
		},
	}, server.Options{
		KeepAliveInterval: 25 * time.Millisecond,
	})

	_, _ = doJSON(t, http.MethodPost, env.ts.URL+"/v1/sessions", map[string]any{"id": "ka"}, nil)
	resp, body := doJSON(t, http.MethodPost, env.ts.URL+"/v1/sessions/ka/runs", map[string]any{"prompt": "slow"}, nil)
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("start run: %d %s", resp.StatusCode, body)
	}
	var started struct {
		EventsURL string `json:"events_url"`
	}
	_ = json.Unmarshal(body, &started)

	sseResp := doRequest(t, http.MethodGet, env.ts.URL+started.EventsURL, nil, nil)
	defer sseResp.Body.Close()

	// Wait until we observe a `: keepalive` comment line, then release the run.
	reader := bufio.NewReader(sseResp.Body)
	sawKeepAlive := false
	deadline := time.After(2 * time.Second)
	lineCh := make(chan string, 16)
	errCh := make(chan error, 1)
	go func() {
		for {
			line, err := reader.ReadString('\n')
			if err != nil {
				errCh <- err
				return
			}
			lineCh <- line
		}
	}()

	for !sawKeepAlive {
		select {
		case line := <-lineCh:
			if strings.TrimSpace(line) == ": keepalive" {
				sawKeepAlive = true
			}
		case err := <-errCh:
			t.Fatalf("SSE ended before keepalive: %v", err)
		case <-deadline:
			t.Fatalf("timed out waiting for SSE keepalive comment")
		}
	}

	close(releaseCh)
	// Drain until EOF.
	for {
		select {
		case <-lineCh:
		case err := <-errCh:
			if !errors.Is(err, io.EOF) {
				t.Fatalf("unexpected SSE read error: %v", err)
			}
			return
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for SSE completion after release")
		}
	}
}

type blockingSSEResponseWriter struct {
	header      http.Header
	status      int
	mu          sync.Mutex
	buf         bytes.Buffer
	firstWrite  sync.Once
	hitBlock    chan struct{}
	unblock     chan struct{}
	blockWrites bool
}

func (w *blockingSSEResponseWriter) Header() http.Header {
	if w.header == nil {
		w.header = make(http.Header)
	}
	return w.header
}

func (w *blockingSSEResponseWriter) WriteHeader(code int) {
	w.status = code
}

func (w *blockingSSEResponseWriter) Write(p []byte) (int, error) {
	if w.blockWrites && bytes.Contains(p, []byte("event:")) {
		w.firstWrite.Do(func() {
			close(w.hitBlock)
			<-w.unblock
		})
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

func (w *blockingSSEResponseWriter) Flush() {}

func TestSSESlowConsumer(t *testing.T) {
	const totalSteps = 80 // 80 * 5 events = 400+ events > 256 subscriber buffer
	runDone := make(chan struct{})
	burstStart := make(chan struct{})
	var step atomic.Int32

	env := newTestEnv(t, service.Options{
		DefaultMaxSteps: totalSteps + 5,
		ProviderFactory: func(context.Context) (provider.Provider, error) {
			return funcProvider{fn: func(ctx context.Context, _ provider.Request) (provider.Response, error) {
				n := step.Add(1)
				if n == 1 {
					select {
					case <-burstStart:
					case <-ctx.Done():
						return provider.Response{}, ctx.Err()
					}
				}
				if n <= totalSteps {
					return provider.Response{
						Message: provider.Message{
							Role: provider.RoleAssistant,
							Parts: []provider.Part{{
								Kind: provider.PartToolCall,
								ToolCall: &provider.ToolCall{
									ID:   fmt.Sprintf("call-%d", n),
									Name: "echo",
									Args: map[string]any{"text": "burst"},
								},
							}},
						},
						StopReason: provider.StopReasonToolCalls,
					}, nil
				}
				return provider.Response{
					Message:    provider.NewTextMessage(provider.RoleAssistant, "burst done"),
					StopReason: provider.StopReasonEndTurn,
				}, nil
			}}, nil
		},
	}, server.Options{})

	_, _ = doJSON(t, http.MethodPost, env.ts.URL+"/v1/sessions", map[string]any{"id": "slow"}, nil)
	resp, body := doJSON(t, http.MethodPost, env.ts.URL+"/v1/sessions/slow/runs", map[string]any{
		"prompt":          "burst",
		"max_steps":       totalSteps + 5,
		"no_auto_compact": true,
	}, nil)
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("start run: %d %s", resp.StatusCode, body)
	}
	var started struct {
		RunID     string `json:"run_id"`
		EventsURL string `json:"events_url"`
	}
	_ = json.Unmarshal(body, &started)

	bw := &blockingSSEResponseWriter{
		hitBlock:    make(chan struct{}),
		unblock:     make(chan struct{}),
		blockWrites: true,
	}

	req := httptest.NewRequest(http.MethodGet, started.EventsURL, nil)
	go func() {
		defer close(runDone)
		env.srv.Handler().ServeHTTP(bw, req)
	}()

	// Wait until the SSE handler blocks on writing the very first event.
	select {
	case <-bw.hitBlock:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for SSE handler to block on first event")
	}

	// Release the burst and wait for the run to complete (overflowing the 256-event subscriber buffer).
	close(burstStart)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		st, err := env.svc.GetRun(context.Background(), "slow", started.RunID)
		if err == nil && st.State == service.RunStateCompleted {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Unblock the SSE writer and inspect emitted frames.
	close(bw.unblock)
	select {
	case <-runDone:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for SSE handler to return after slow consumer")
	}

	frames, _, err := readSSEFrames(bytes.NewReader(bw.buf.Bytes()))
	if err != nil {
		t.Fatalf("readSSEFrames: %v", err)
	}
	if len(frames) == 0 {
		t.Fatalf("expected SSE frames including slow_consumer error")
	}
	last := frames[len(frames)-1]
	if last.Event != "error" {
		t.Fatalf("last SSE event = %q, want error; data=%s", last.Event, last.Data)
	}
	var errPayload struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal([]byte(last.Data), &errPayload); err != nil {
		t.Fatalf("unmarshal slow_consumer data: %v", err)
	}
	if errPayload.Code != "slow_consumer" {
		t.Fatalf("error event code = %q, want slow_consumer", errPayload.Code)
	}
}

func TestPayloadSizeLimits(t *testing.T) {
	env := newTestEnv(t, service.Options{}, server.Options{
		MaxJSONBodyBytes: 64,
		MaxImportBytes:   128,
	})

	bigJSON := fmt.Sprintf(`{"id":"s1","title":%q}`, strings.Repeat("a", 200))
	resp, body := doJSON(t, http.MethodPost, env.ts.URL+"/v1/sessions", bigJSON, nil)
	assertAPIError(t, resp, body, http.StatusRequestEntityTooLarge, "payload_too_large")

	bigImport := strings.Repeat(`{"schema_version":1,"run_id":"r1","seq":1,"type":"run_started"}`+"\n", 5)
	resp, body = doJSON(t, http.MethodPost, env.ts.URL+"/v1/sessions/import?id=big", bigImport, map[string]string{
		"Content-Type": "application/x-ndjson",
	})
	assertAPIError(t, resp, body, http.StatusRequestEntityTooLarge, "payload_too_large")
}

func TestProviderNotConfiguredAndGracefulShutdown(t *testing.T) {
	// 1. Missing ProviderFactory returns 503 service_unavailable on POST /runs.
	envNoProv := newTestEnv(t, service.Options{}, server.Options{})
	_, _ = doJSON(t, http.MethodPost, envNoProv.ts.URL+"/v1/sessions", map[string]any{"id": "noprov"}, nil)
	resp, body := doJSON(t, http.MethodPost, envNoProv.ts.URL+"/v1/sessions/noprov/runs", map[string]any{"prompt": "hi"}, nil)
	assertAPIError(t, resp, body, http.StatusServiceUnavailable, "service_unavailable")

	// 2. Graceful shutdown drains an active run + open SSE client cleanly without hanging.
	startedCh := make(chan struct{})
	env := newTestEnv(t, service.Options{
		ProviderFactory: func(context.Context) (provider.Provider, error) {
			return funcProvider{fn: func(ctx context.Context, _ provider.Request) (provider.Response, error) {
				close(startedCh)
				<-ctx.Done()
				return provider.Response{}, ctx.Err()
			}}, nil
		},
	}, server.Options{})

	_, _ = doJSON(t, http.MethodPost, env.ts.URL+"/v1/sessions", map[string]any{"id": "drain"}, nil)
	resp, body = doJSON(t, http.MethodPost, env.ts.URL+"/v1/sessions/drain/runs", map[string]any{"prompt": "block"}, nil)
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("start run: %d %s", resp.StatusCode, body)
	}
	var started struct {
		RunID     string `json:"run_id"`
		EventsURL string `json:"events_url"`
	}
	_ = json.Unmarshal(body, &started)

	<-startedCh

	// Open an SSE client and verify headers arrived before initiating shutdown.
	sseResp := doRequest(t, http.MethodGet, env.ts.URL+started.EventsURL, nil, nil)
	sseDone := make(chan []sseFrame, 1)
	sseErr := make(chan error, 1)
	go func() {
		defer sseResp.Body.Close()
		frames, _, err := readSSEFrames(sseResp.Body)
		if err != nil {
			sseErr <- err
			return
		}
		sseDone <- frames
	}()

	// Ordered shutdown per RFC-0018: svc.Shutdown first, then HTTP server closes cleanly.
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := env.svc.Shutdown(shutdownCtx); err != nil {
		t.Fatalf("svc.Shutdown: %v", err)
	}

	select {
	case err := <-sseErr:
		t.Fatalf("SSE client read error during shutdown: %v", err)
	case frames := <-sseDone:
		if len(frames) == 0 || frames[len(frames)-1].Event != string(loop.EventRunCompleted) {
			t.Fatalf("expected terminal run_completed frame on graceful shutdown, got %+v", frames)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("SSE client hung during graceful shutdown")
	}

	// After service shutdown, new mutating calls return 503 service_unavailable.
	resp, body = doJSON(t, http.MethodPost, env.ts.URL+"/v1/sessions", map[string]any{"id": "after-close"}, nil)
	assertAPIError(t, resp, body, http.StatusServiceUnavailable, "service_unavailable")
}

func TestPanicRecoveryMiddleware(t *testing.T) {
	// Verify panic recovery by wrapping a panicking handler through the same pattern via a panicking ToolFactory?
	// Better: trigger a panic inside a service call? Service itself recovers run panics, so test via a store wrapper
	// or a panicking ProviderFactory during synchronous StartRun preflight.
	env := newTestEnv(t, service.Options{
		ProviderFactory: func(context.Context) (provider.Provider, error) {
			panic("boom in provider factory")
		},
	}, server.Options{})

	_, _ = doJSON(t, http.MethodPost, env.ts.URL+"/v1/sessions", map[string]any{"id": "panic-sess"}, nil)
	resp, body := doJSON(t, http.MethodPost, env.ts.URL+"/v1/sessions/panic-sess/runs", map[string]any{"prompt": "boom"}, nil)
	assertAPIError(t, resp, body, http.StatusInternalServerError, "internal_error")

	// Server remains healthy for subsequent requests.
	resp, body = doJSON(t, http.MethodGet, env.ts.URL+"/healthz", nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /healthz after panic status = %d, want 200; body=%s", resp.StatusCode, body)
	}
}

func TestAuditRegressions(t *testing.T) {
	t.Run("missing API key maps to 503 service_unavailable", func(t *testing.T) {
		env := newTestEnv(t, service.Options{
			ProviderFactory: func(context.Context) (provider.Provider, error) {
				return nil, fmt.Errorf("init gemini: %w", provider.ErrMissingAPIKey)
			},
		}, server.Options{})

		_, _ = doJSON(t, http.MethodPost, env.ts.URL+"/v1/sessions", map[string]any{"id": "nokey"}, nil)
		resp, body := doJSON(t, http.MethodPost, env.ts.URL+"/v1/sessions/nokey/runs", map[string]any{"prompt": "hi"}, nil)
		assertAPIError(t, resp, body, http.StatusServiceUnavailable, "service_unavailable")
	})

	t.Run("whitespace-only run_id rejected on events?format=json", func(t *testing.T) {
		env := newTestEnv(t, service.Options{
			ProviderFactory: func(context.Context) (provider.Provider, error) {
				return funcProvider{fn: func(_ context.Context, _ provider.Request) (provider.Response, error) {
					return provider.Response{
						Message:    provider.NewTextMessage(provider.RoleAssistant, "ok"),
						StopReason: provider.StopReasonEndTurn,
					}, nil
				}}, nil
			},
		}, server.Options{})

		_, _ = doJSON(t, http.MethodPost, env.ts.URL+"/v1/sessions", map[string]any{"id": "ws-run"}, nil)
		resp, body := doJSON(t, http.MethodPost, env.ts.URL+"/v1/sessions/ws-run/runs", map[string]any{"prompt": "hi"}, nil)
		if resp.StatusCode != http.StatusAccepted {
			t.Fatalf("start run: %d %s", resp.StatusCode, body)
		}
		var started struct {
			EventsURL string `json:"events_url"`
		}
		_ = json.Unmarshal(body, &started)
		sseResp := doRequest(t, http.MethodGet, env.ts.URL+started.EventsURL, nil, nil)
		_, _, _ = readSSEFrames(sseResp.Body)
		_ = sseResp.Body.Close()

		resp, body = doJSON(t, http.MethodGet, env.ts.URL+"/v1/sessions/ws-run/runs/%20/events?format=json", nil, nil)
		assertAPIError(t, resp, body, http.StatusBadRequest, "invalid_input")
	})

	t.Run("SSE strips CR/LF from imported event type to prevent frame injection", func(t *testing.T) {
		env := newTestEnv(t, service.Options{}, server.Options{})

		maliciousJSONL := `{"schema_version":1,"run_id":"r-inj","seq":1,"timestamp":"2026-12-26T00:00:00Z","step":0,"type":"custom\r\ndata: injected\nevent: forged"}` + "\n"
		resp, body := doJSON(t, http.MethodPost, env.ts.URL+"/v1/sessions/import?id=inj", maliciousJSONL, map[string]string{
			"Content-Type": "application/x-ndjson",
		})
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("import status = %d; body=%s", resp.StatusCode, body)
		}

		sseResp := doRequest(t, http.MethodGet, env.ts.URL+"/v1/sessions/inj/runs/r-inj/events", nil, nil)
		defer sseResp.Body.Close()
		rawSSE, err := io.ReadAll(sseResp.Body)
		if err != nil {
			t.Fatalf("read SSE: %v", err)
		}
		if strings.Contains(string(rawSSE), "\ndata: injected\n") || strings.Contains(string(rawSSE), "\nevent: forged\n") {
			t.Fatalf("SSE frame injection occurred:\n%s", string(rawSSE))
		}
		frames, _, err := readSSEFrames(bytes.NewReader(rawSSE))
		if err != nil {
			t.Fatalf("readSSEFrames: %v", err)
		}
		if len(frames) != 1 {
			t.Fatalf("len(frames) = %d, want 1; raw:\n%s", len(frames), string(rawSSE))
		}
		if strings.ContainsAny(frames[0].Event, "\r\n") {
			t.Fatalf("frame event still contains CR/LF: %q", frames[0].Event)
		}
	})

	t.Run("auth middleware rejects dirty non-healthz paths directly with 401", func(t *testing.T) {
		env := newTestEnv(t, service.Options{}, server.Options{
			APIToken: "secret-token",
		})

		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "http://example.local//v1/sessions", nil)
		env.srv.Handler().ServeHTTP(rec, req)
		assertAPIError(t, rec.Result(), rec.Body.Bytes(), http.StatusUnauthorized, "unauthorized")
	})
}
