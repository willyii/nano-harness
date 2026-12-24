package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/WillYii/nano-harness/internal/config"
	"github.com/WillYii/nano-harness/internal/provider"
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
	for _, flagName := range []string{"-version", "-env-file", "-prompt", "-model", "-show-thoughts"} {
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
