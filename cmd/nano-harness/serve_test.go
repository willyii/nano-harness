package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/WillYii/nano-harness/internal/config"
	"github.com/WillYii/nano-harness/internal/loop"
	"github.com/WillYii/nano-harness/internal/provider"
	"github.com/WillYii/nano-harness/internal/store/sqlite"
)

type serveAPIError struct {
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

type serveSSEFrame struct {
	ID    string
	Event string
	Data  string
}

func startTestServe(t *testing.T, args []string, factory providerFactory) (baseURL string, stop func() (int, string, string)) {
	t.Helper()

	ctx, cancel := context.WithCancel(context.Background())
	readyCh := make(chan string, 1)
	doneCh := make(chan int, 1)

	var stdout, stderr bytes.Buffer
	go func() {
		doneCh <- runServeWithContext(ctx, args, &stdout, &stderr, factory, func(addr string) {
			readyCh <- addr
		})
	}()

	var addr string
	select {
	case addr = <-readyCh:
	case code := <-doneCh:
		cancel()
		t.Fatalf("serve exited early with code %d before ready (stdout=%q stderr=%q)", code, stdout.String(), stderr.String())
	case <-time.After(5 * time.Second):
		cancel()
		t.Fatalf("timed out waiting for serve to become ready")
	}

	stopped := false
	var (
		exitCode int
		outStr   string
		errStr   string
	)
	stopFn := func() (int, string, string) {
		if stopped {
			return exitCode, outStr, errStr
		}
		stopped = true
		cancel()
		select {
		case exitCode = <-doneCh:
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for serve to shut down")
		}
		outStr = stdout.String()
		errStr = stderr.String()
		return exitCode, outStr, errStr
	}

	t.Cleanup(func() {
		if !stopped {
			_, _, _ = stopFn()
		}
	})

	return "http://" + addr, stopFn
}

func readNextSSEFrame(r *bufio.Reader) (serveSSEFrame, error) {
	var frame serveSSEFrame
	var dataLines []string
	var sawField bool

	for {
		line, err := r.ReadString('\n')
		if err != nil {
			if errors.Is(err, io.EOF) && sawField {
				frame.Data = strings.Join(dataLines, "\n")
				return frame, nil
			}
			return serveSSEFrame{}, err
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			if sawField {
				frame.Data = strings.Join(dataLines, "\n")
				return frame, nil
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		field, val, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		val = strings.TrimPrefix(val, " ")
		switch field {
		case "id":
			frame.ID = val
			sawField = true
		case "event":
			frame.Event = val
			sawField = true
		case "data":
			dataLines = append(dataLines, val)
			sawField = true
		}
	}
}

func TestServeHelpAndTopLevelUsage(t *testing.T) {
	t.Run("top-level help documents serve", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := run([]string{"--help"}, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("exit code = %d, want 0", code)
		}
		if !strings.Contains(stderr.String(), "nano-harness serve [flags]") {
			t.Errorf("top-level usage missing 'nano-harness serve [flags]':\n%s", stderr.String())
		}
	})

	t.Run("serve --help exits 0 and lists RFC-0018 flags", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := run([]string{"serve", "--help"}, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("exit code = %d, want 0 (stderr: %s)", code, stderr.String())
		}
		helpText := stderr.String()
		for _, want := range []string{
			"Usage: nano-harness serve [flags]",
			"-addr",
			"-db",
			"-workdir",
			"-allow-workdir",
			"-api-token",
			"-env-file",
			"-context-limit",
			"-run-timeout",
		} {
			if !strings.Contains(helpText, want) {
				t.Errorf("serve help missing %q:\n%s", want, helpText)
			}
		}
	})
}

func TestServeInvalidFlagsExit2(t *testing.T) {
	unsetEnv(t, "NANO_HARNESS_ADDR")
	unsetEnv(t, "NANO_HARNESS_API_TOKEN")
	unsetEnv(t, "NANO_HARNESS_ALLOWED_WORKDIRS")

	missingEnv := filepath.Join(t.TempDir(), "missing.env")
	unusedFactory := func(ctx context.Context, cfg config.Config) (provider.Provider, error) {
		t.Fatal("provider factory should not be called")
		return nil, nil
	}

	cases := []struct {
		name string
		args []string
	}{
		{
			name: "run-timeout zero",
			args: []string{"serve", "--env-file", missingEnv, "--run-timeout", "0"},
		},
		{
			name: "run-timeout negative",
			args: []string{"serve", "--env-file", missingEnv, "--run-timeout", "-5s"},
		},
		{
			name: "context-limit zero",
			args: []string{"serve", "--env-file", missingEnv, "--context-limit", "0"},
		},
		{
			name: "context-limit negative",
			args: []string{"serve", "--env-file", missingEnv, "--context-limit", "-100"},
		},
		{
			name: "invalid addr missing port",
			args: []string{"serve", "--env-file", missingEnv, "--addr", "127.0.0.1"},
		},
		{
			name: "invalid addr empty port",
			args: []string{"serve", "--env-file", missingEnv, "--addr", "127.0.0.1:"},
		},
		{
			name: "invalid addr empty string",
			args: []string{"serve", "--env-file", missingEnv, "--addr", ""},
		},
		{
			name: "empty allow-workdir",
			args: []string{"serve", "--env-file", missingEnv, "--allow-workdir", "   "},
		},
		{
			name: "empty workdir",
			args: []string{"serve", "--env-file", missingEnv, "--workdir", "  "},
		},
		{
			name: "unexpected positional args",
			args: []string{"serve", "--env-file", missingEnv, "extra-arg"},
		},
		{
			name: "unknown flag",
			args: []string{"serve", "--unknown-flag"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := runWithFactory(tc.args, &stdout, &stderr, unusedFactory)
			if code != 2 {
				t.Errorf("exit code = %d, want 2 (stdout=%q stderr=%q)", code, stdout.String(), stderr.String())
			}
		})
	}
}

func TestIsLoopbackHost(t *testing.T) {
	cases := []struct {
		host string
		want bool
	}{
		{"localhost", true},
		{"LOCALHOST", true},
		{"127.0.0.1", true},
		{"127.0.1.5", true},
		{"::1", true},
		{"", false},
		{"0.0.0.0", false},
		{"::", false},
		{"192.168.1.20", false},
		{"example.com", false},
	}
	for _, tc := range cases {
		if got := isLoopbackHost(tc.host); got != tc.want {
			t.Errorf("isLoopbackHost(%q) = %v, want %v", tc.host, got, tc.want)
		}
	}
}

func TestServeNonLoopbackRefusalWithoutToken(t *testing.T) {
	unsetEnv(t, "NANO_HARNESS_ADDR")
	unsetEnv(t, "NANO_HARNESS_API_TOKEN")
	unsetEnv(t, "NANO_HARNESS_ALLOWED_WORKDIRS")

	tmp := t.TempDir()
	missingEnv := filepath.Join(tmp, "missing.env")
	unusedFactory := func(ctx context.Context, cfg config.Config) (provider.Provider, error) {
		t.Fatal("provider factory should not be called")
		return nil, nil
	}

	cases := []struct {
		name      string
		addr      string
		extraArgs []string
	}{
		{name: "0.0.0.0:8080", addr: "0.0.0.0:8080"},
		{name: ":8080", addr: ":8080"},
		{name: "[::]:8080", addr: "[::]:8080"},
		{name: "whitespace token still refused", addr: "0.0.0.0:8080", extraArgs: []string{"--api-token", "   "}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dbPath := filepath.Join(t.TempDir(), "should-not-exist.db")
			args := []string{"serve", "--env-file", missingEnv, "--db", dbPath, "--addr", tc.addr}
			args = append(args, tc.extraArgs...)

			var stdout, stderr bytes.Buffer
			code := runWithFactory(args, &stdout, &stderr, unusedFactory)
			if code != 2 {
				t.Fatalf("exit code = %d, want 2 (stderr=%q)", code, stderr.String())
			}
			errText := stderr.String()
			if !strings.Contains(errText, "NANO_HARNESS_API_TOKEN") || !strings.Contains(errText, "--api-token") {
				t.Errorf("stderr = %q, want actionable error mentioning NANO_HARNESS_API_TOKEN and --api-token", errText)
			}
			if _, err := os.Stat(dbPath); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("SQLite DB %q should not be created before non-loopback check, stat err=%v", dbPath, err)
			}
		})
	}

	t.Run("env NANO_HARNESS_ADDR non-loopback without token", func(t *testing.T) {
		t.Setenv("NANO_HARNESS_ADDR", "0.0.0.0:8080")
		dbPath := filepath.Join(t.TempDir(), "env-should-not-exist.db")
		var stdout, stderr bytes.Buffer
		code := runWithFactory([]string{"serve", "--env-file", missingEnv, "--db", dbPath}, &stdout, &stderr, unusedFactory)
		if code != 2 {
			t.Fatalf("exit code = %d, want 2 (stderr=%q)", code, stderr.String())
		}
		if !strings.Contains(stderr.String(), "NANO_HARNESS_API_TOKEN") {
			t.Errorf("stderr = %q, want NANO_HARNESS_API_TOKEN", stderr.String())
		}
		if _, err := os.Stat(dbPath); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("SQLite DB %q should not be created before non-loopback check, stat err=%v", dbPath, err)
		}
	})
}

func TestServeAllowWorkDirContainment(t *testing.T) {
	unsetEnv(t, "NANO_HARNESS_ADDR")
	unsetEnv(t, "NANO_HARNESS_API_TOKEN")
	unsetEnv(t, "NANO_HARNESS_ALLOWED_WORKDIRS")

	unusedFactory := func(ctx context.Context, cfg config.Config) (provider.Provider, error) {
		t.Fatal("provider factory should not be called")
		return nil, nil
	}

	postSession := func(t *testing.T, baseURL, id, workdir string) (*http.Response, serveAPIError) {
		t.Helper()
		payload := map[string]string{"id": id}
		if workdir != "" {
			payload["workdir"] = workdir
		}
		body, err := json.Marshal(payload)
		if err != nil {
			t.Fatalf("marshal payload: %v", err)
		}
		resp, err := http.Post(baseURL+"/v1/sessions", "application/json", bytes.NewReader(body))
		if err != nil {
			t.Fatalf("POST /v1/sessions: %v", err)
		}
		var apiErr serveAPIError
		if resp.StatusCode >= 400 {
			defer func() { _ = resp.Body.Close() }()
			if err := json.NewDecoder(resp.Body).Decode(&apiErr); err != nil {
				t.Fatalf("decode error body: %v", err)
			}
		} else {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
		}
		return resp, apiErr
	}

	t.Run("defaults to effectiveWorkDir when neither flag nor env is set", func(t *testing.T) {
		tmp := t.TempDir()
		missingEnv := filepath.Join(tmp, "missing.env")
		dbPath := filepath.Join(tmp, "default-wd.db")
		defaultWD := filepath.Join(tmp, "default-wd")
		subWD := filepath.Join(defaultWD, "sub")
		outsideWD := t.TempDir()
		if err := os.MkdirAll(subWD, 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}

		baseURL, stop := startTestServe(t, []string{
			"--env-file", missingEnv,
			"--addr", "127.0.0.1:0",
			"--db", dbPath,
			"--workdir", defaultWD,
		}, unusedFactory)

		if resp, _ := postSession(t, baseURL, "s-default", ""); resp.StatusCode != http.StatusCreated {
			t.Errorf("default workdir status = %d, want 201", resp.StatusCode)
		}
		if resp, _ := postSession(t, baseURL, "s-sub", subWD); resp.StatusCode != http.StatusCreated {
			t.Errorf("sub workdir status = %d, want 201", resp.StatusCode)
		}
		resp, apiErr := postSession(t, baseURL, "s-outside", outsideWD)
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("outside workdir status = %d, want 403", resp.StatusCode)
		}
		if apiErr.Error.Code != "workdir_not_allowed" {
			t.Errorf("error code = %q, want workdir_not_allowed", apiErr.Error.Code)
		}

		code, stdout, stderr := stop()
		if code != 0 {
			t.Fatalf("exit code = %d, want 0 (stderr=%q)", code, stderr)
		}
		if !strings.Contains(stdout, "auth=disabled") {
			t.Errorf("startup line = %q, want auth=disabled", stdout)
		}
	})

	t.Run("repeatable --allow-workdir overrides NANO_HARNESS_ALLOWED_WORKDIRS", func(t *testing.T) {
		tmp := t.TempDir()
		missingEnv := filepath.Join(tmp, "missing.env")
		dbPath := filepath.Join(tmp, "allow-wd.db")
		dirA := filepath.Join(tmp, "dirA")
		dirB := filepath.Join(tmp, "dirB")
		dirEnv := filepath.Join(tmp, "dirEnv")
		dirOutside := filepath.Join(tmp, "dirOutside")
		for _, d := range []string{dirA, dirB, dirEnv, dirOutside} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatalf("mkdir %s: %v", d, err)
			}
		}

		t.Setenv("NANO_HARNESS_ALLOWED_WORKDIRS", dirEnv)

		baseURL, stop := startTestServe(t, []string{
			"--env-file", missingEnv,
			"--addr", "127.0.0.1:0",
			"--db", dbPath,
			"--workdir", dirA,
			"--allow-workdir", dirA,
			"--allow-workdir", dirB,
		}, unusedFactory)

		if resp, _ := postSession(t, baseURL, "s-a", dirA); resp.StatusCode != http.StatusCreated {
			t.Errorf("dirA status = %d, want 201", resp.StatusCode)
		}
		if resp, _ := postSession(t, baseURL, "s-b", dirB); resp.StatusCode != http.StatusCreated {
			t.Errorf("dirB status = %d, want 201", resp.StatusCode)
		}

		respEnv, errEnv := postSession(t, baseURL, "s-env", dirEnv)
		if respEnv.StatusCode != http.StatusForbidden || errEnv.Error.Code != "workdir_not_allowed" {
			t.Errorf("overridden env dir status=%d code=%q, want 403 workdir_not_allowed", respEnv.StatusCode, errEnv.Error.Code)
		}

		respOut, errOut := postSession(t, baseURL, "s-out", dirOutside)
		if respOut.StatusCode != http.StatusForbidden || errOut.Error.Code != "workdir_not_allowed" {
			t.Errorf("outside dir status=%d code=%q, want 403 workdir_not_allowed", respOut.StatusCode, errOut.Error.Code)
		}

		code, _, stderr := stop()
		if code != 0 {
			t.Fatalf("exit code = %d, want 0 (stderr=%q)", code, stderr)
		}
	})

	t.Run("uses NANO_HARNESS_ALLOWED_WORKDIRS when flag is omitted", func(t *testing.T) {
		tmp := t.TempDir()
		missingEnv := filepath.Join(tmp, "missing.env")
		dbPath := filepath.Join(tmp, "env-allow-wd.db")
		dirEnv1 := filepath.Join(tmp, "env1")
		dirEnv2 := filepath.Join(tmp, "env2")
		dirOutside := filepath.Join(tmp, "outside")
		for _, d := range []string{dirEnv1, dirEnv2, dirOutside} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatalf("mkdir %s: %v", d, err)
			}
		}

		t.Setenv("NANO_HARNESS_ALLOWED_WORKDIRS", dirEnv1+","+dirEnv2)

		baseURL, stop := startTestServe(t, []string{
			"--env-file", missingEnv,
			"--addr", "127.0.0.1:0",
			"--db", dbPath,
			"--workdir", dirEnv1,
		}, unusedFactory)

		if resp, _ := postSession(t, baseURL, "s-env1", dirEnv1); resp.StatusCode != http.StatusCreated {
			t.Errorf("dirEnv1 status = %d, want 201", resp.StatusCode)
		}
		if resp, _ := postSession(t, baseURL, "s-env2", dirEnv2); resp.StatusCode != http.StatusCreated {
			t.Errorf("dirEnv2 status = %d, want 201", resp.StatusCode)
		}
		respOut, errOut := postSession(t, baseURL, "s-out", dirOutside)
		if respOut.StatusCode != http.StatusForbidden || errOut.Error.Code != "workdir_not_allowed" {
			t.Errorf("outside dir status=%d code=%q, want 403 workdir_not_allowed", respOut.StatusCode, errOut.Error.Code)
		}

		code, _, stderr := stop()
		if code != 0 {
			t.Fatalf("exit code = %d, want 0 (stderr=%q)", code, stderr)
		}
	})
}

func TestServeBearerAuthAndHealthz(t *testing.T) {
	unsetEnv(t, "NANO_HARNESS_ADDR")
	unsetEnv(t, "NANO_HARNESS_API_TOKEN")
	unsetEnv(t, "NANO_HARNESS_ALLOWED_WORKDIRS")

	const secret = "super-secret-bearer-token-123"
	tmp := t.TempDir()
	missingEnv := filepath.Join(tmp, "missing.env")
	dbPath := filepath.Join(tmp, "auth.db")

	unusedFactory := func(ctx context.Context, cfg config.Config) (provider.Provider, error) {
		t.Fatal("provider factory should not be called")
		return nil, nil
	}

	baseURL, stop := startTestServe(t, []string{
		"--env-file", missingEnv,
		"--addr", "127.0.0.1:0",
		"--db", dbPath,
		"--workdir", tmp,
		"--api-token", secret,
	}, unusedFactory)

	// /healthz is always exempt from Bearer auth.
	resp, err := http.Get(baseURL + "/healthz")
	if err != nil {
		t.Fatalf("GET /healthz: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /healthz status = %d, want 200", resp.StatusCode)
	}
	var health struct {
		Status  string `json:"status"`
		Version string `json:"version"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&health); err != nil {
		t.Fatalf("decode /healthz: %v", err)
	}
	_ = resp.Body.Close()
	if health.Status != "ok" || health.Version != version {
		t.Errorf("/healthz = %+v, want status=ok version=%q", health, version)
	}

	// /v1/* without Authorization -> 401.
	resp, err = http.Get(baseURL + "/v1/sessions")
	if err != nil {
		t.Fatalf("GET /v1/sessions (unauth): %v", err)
	}
	var apiErr serveAPIError
	_ = json.NewDecoder(resp.Body).Decode(&apiErr)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized || apiErr.Error.Code != "unauthorized" {
		t.Errorf("unauth /v1/sessions status=%d code=%q, want 401 unauthorized", resp.StatusCode, apiErr.Error.Code)
	}

	// /v1/* with wrong token -> 401.
	reqWrong, _ := http.NewRequest(http.MethodGet, baseURL+"/v1/sessions", nil)
	reqWrong.Header.Set("Authorization", "Bearer wrong-token")
	resp, err = http.DefaultClient.Do(reqWrong)
	if err != nil {
		t.Fatalf("GET /v1/sessions (wrong token): %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("wrong token /v1/sessions status = %d, want 401", resp.StatusCode)
	}

	// /v1/* with valid Bearer token -> 200.
	reqOK, _ := http.NewRequest(http.MethodGet, baseURL+"/v1/sessions", nil)
	reqOK.Header.Set("Authorization", "Bearer "+secret)
	resp, err = http.DefaultClient.Do(reqOK)
	if err != nil {
		t.Fatalf("GET /v1/sessions (valid token): %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("valid token /v1/sessions status = %d, want 200", resp.StatusCode)
	}

	code, stdout, stderr := stop()
	if code != 0 {
		t.Fatalf("exit code = %d, want 0 (stderr=%q)", code, stderr)
	}
	if !strings.Contains(stdout, "auth=enabled") {
		t.Errorf("startup line = %q, want auth=enabled", stdout)
	}
	if strings.Contains(stdout, secret) || strings.Contains(stderr, secret) {
		t.Errorf("serve output leaked raw API token")
	}
}

func TestServeGracefulShutdownActiveRunAndSSE(t *testing.T) {
	unsetEnv(t, "NANO_HARNESS_ADDR")
	unsetEnv(t, "NANO_HARNESS_API_TOKEN")
	unsetEnv(t, "NANO_HARNESS_ALLOWED_WORKDIRS")

	tmp := t.TempDir()
	missingEnv := filepath.Join(tmp, "missing.env")
	dbPath := filepath.Join(tmp, "shutdown.db")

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

	baseURL, stop := startTestServe(t, []string{
		"--env-file", missingEnv,
		"--addr", "127.0.0.1:0",
		"--db", dbPath,
		"--workdir", tmp,
	}, factory)

	// 1. Create a session.
	resp, err := http.Post(baseURL+"/v1/sessions", "application/json", strings.NewReader(`{"id":"graceful-sess"}`))
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create session status = %d, want 201", resp.StatusCode)
	}

	// 2. Start an async run.
	resp, err = http.Post(baseURL+"/v1/sessions/graceful-sess/runs", "application/json", strings.NewReader(`{"prompt":"wait for shutdown","no_tools":true}`))
	if err != nil {
		t.Fatalf("start run: %v", err)
	}
	if resp.StatusCode != http.StatusAccepted {
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		t.Fatalf("start run status = %d, want 202 (body=%s)", resp.StatusCode, body)
	}
	var started struct {
		SessionID string `json:"session_id"`
		RunID     string `json:"run_id"`
		EventsURL string `json:"events_url"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&started); err != nil {
		_ = resp.Body.Close()
		t.Fatalf("decode start run: %v", err)
	}
	_ = resp.Body.Close()

	// 3. Connect an SSE client.
	sseClient := &http.Client{}
	sseResp, err := sseClient.Get(baseURL + started.EventsURL)
	if err != nil {
		t.Fatalf("GET events SSE: %v", err)
	}
	defer func() { _ = sseResp.Body.Close() }()
	if sseResp.StatusCode != http.StatusOK {
		t.Fatalf("SSE status = %d, want 200", sseResp.StatusCode)
	}
	if ct := sseResp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("SSE Content-Type = %q, want text/event-stream", ct)
	}

	reader := bufio.NewReader(sseResp.Body)
	firstFrame, err := readNextSSEFrame(reader)
	if err != nil {
		t.Fatalf("read first SSE frame: %v", err)
	}
	if firstFrame.Event != string(loop.EventRunStarted) {
		t.Fatalf("first SSE event = %q, want %q", firstFrame.Event, loop.EventRunStarted)
	}

	// Wait until provider Generate is actively running before triggering shutdown.
	select {
	case <-inFlight:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for provider Generate to start")
	}

	// 4. Read remaining SSE frames concurrently while triggering server ctx cancellation.
	type sseResult struct {
		frames []serveSSEFrame
		err    error
	}
	sseDone := make(chan sseResult, 1)
	go func() {
		var frames []serveSSEFrame
		for {
			frame, err := readNextSSEFrame(reader)
			if err != nil {
				if errors.Is(err, io.EOF) {
					sseDone <- sseResult{frames: frames}
					return
				}
				sseDone <- sseResult{frames: frames, err: err}
				return
			}
			frames = append(frames, frame)
		}
	}()

	// Trigger graceful shutdown.
	code, _, stderr := stop()
	if code != 0 {
		t.Fatalf("graceful shutdown exit code = %d, want 0 (stderr=%q)", code, stderr)
	}

	// Verify SSE client received run_completed (canceled) and closed cleanly.
	var res sseResult
	select {
	case res = <-sseDone:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for SSE stream to close")
	}
	if res.err != nil {
		t.Fatalf("SSE read error: %v", res.err)
	}
	var gotCompleted bool
	for _, f := range res.frames {
		if f.Event == string(loop.EventRunCompleted) {
			gotCompleted = true
			var ev struct {
				StopReason loop.StopReason `json:"stop_reason"`
			}
			if err := json.Unmarshal([]byte(f.Data), &ev); err != nil {
				t.Fatalf("unmarshal run_completed data: %v (data=%s)", err, f.Data)
			}
			if ev.StopReason != loop.StopReasonCanceled {
				t.Errorf("SSE run_completed stop_reason = %q, want %q", ev.StopReason, loop.StopReasonCanceled)
			}
		}
	}
	if !gotCompleted {
		t.Fatalf("SSE stream did not receive run_completed frame; got frames: %+v", res.frames)
	}

	// 5. Verify SQLite persisted stop_reason: "canceled".
	st, err := sqlite.Open(dbPath)
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	runs, err := st.ListRuns(context.Background(), "graceful-sess")
	if err != nil {
		t.Fatalf("ListRuns: %v", err)
	}
	if len(runs) != 1 {
		t.Fatalf("len(runs) = %d, want 1", len(runs))
	}
	if runs[0].ID != started.RunID {
		t.Errorf("run ID = %q, want %q", runs[0].ID, started.RunID)
	}
	if runs[0].FinishedAt == nil {
		t.Fatalf("expected run FinishedAt to be committed on graceful shutdown")
	}
	if runs[0].StopReason != loop.StopReasonCanceled {
		t.Errorf("persisted StopReason = %q, want %q", runs[0].StopReason, loop.StopReasonCanceled)
	}
}

func TestServeMissingAPIKeyReturns503ServiceUnavailable(t *testing.T) {
	unsetEnv(t, "GEMINI_API_KEY")
	unsetEnv(t, "NANO_HARNESS_ADDR")
	unsetEnv(t, "NANO_HARNESS_API_TOKEN")
	unsetEnv(t, "NANO_HARNESS_ALLOWED_WORKDIRS")

	tmp := t.TempDir()
	missingEnv := filepath.Join(tmp, "missing.env")
	dbPath := filepath.Join(tmp, "missing-key.db")

	factory := func(ctx context.Context, cfg config.Config) (provider.Provider, error) {
		return nil, provider.ErrMissingAPIKey
	}

	baseURL, stop := startTestServe(t, []string{
		"--env-file", missingEnv,
		"--addr", "127.0.0.1:0",
		"--db", dbPath,
		"--workdir", tmp,
	}, factory)

	resp, err := http.Post(baseURL+"/v1/sessions", "application/json", strings.NewReader(`{"id":"no-key"}`))
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create session status = %d, want 201", resp.StatusCode)
	}

	resp, err = http.Post(baseURL+"/v1/sessions/no-key/runs", "application/json", strings.NewReader(`{"prompt":"hello","no_tools":true}`))
	if err != nil {
		t.Fatalf("start run: %v", err)
	}
	var apiErr serveAPIError
	if err := json.NewDecoder(resp.Body).Decode(&apiErr); err != nil {
		_ = resp.Body.Close()
		t.Fatalf("decode error body: %v", err)
	}
	_ = resp.Body.Close()

	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("POST /runs status = %d, want 503", resp.StatusCode)
	}
	if apiErr.Error.Code != "service_unavailable" {
		t.Errorf("POST /runs error.code = %q, want service_unavailable", apiErr.Error.Code)
	}

	code, _, stderr := stop()
	if code != 0 {
		t.Fatalf("exit code = %d, want 0 (stderr=%q)", code, stderr)
	}
}
