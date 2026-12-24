package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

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
	for _, flagName := range []string{"-version", "-env-file"} {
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
