package tool

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"

	"github.com/WillYii/nano-harness/internal/provider"
)

const (
	// MaxBashOutputBytes is the independent byte cap for stdout and stderr (16 KiB each).
	MaxBashOutputBytes = 16 * 1024

	defaultBashTimeoutSeconds = 15
	minBashTimeoutSeconds     = 1
	maxBashTimeoutSeconds     = 60
	bashWaitDelay             = 500 * time.Millisecond
)

type bashTool struct {
	workDir string
}

// NewBashTool constructs a bash execution tool scoped to workDir.
func NewBashTool(workDir string) (Tool, error) {
	root, err := resolveWorkspaceRoot(workDir)
	if err != nil {
		return nil, err
	}
	return &bashTool{workDir: root}, nil
}

func (t *bashTool) Definition() provider.ToolDefinition {
	return provider.ToolDefinition{
		Name:        "bash",
		Description: "Execute a shell command via bash -c in the workspace directory with a bounded timeout.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"command": map[string]any{
					"type":        "string",
					"description": "Shell command to run with bash -c.",
				},
				"timeout_seconds": map[string]any{
					"type":        "integer",
					"description": "Per-command timeout in seconds (default 15, clamped to 1..60).",
				},
			},
			"required": []any{"command"},
		},
	}
}

func (t *bashTool) Execute(ctx context.Context, args map[string]any) (map[string]any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	command, err := decodeStringArg(args, "command", "", true)
	if err != nil {
		return nil, err
	}
	timeoutSec, err := decodeIntArg(args, "timeout_seconds", defaultBashTimeoutSeconds, false)
	if err != nil {
		return nil, err
	}
	if timeoutSec < minBashTimeoutSeconds {
		timeoutSec = minBashTimeoutSeconds
	}
	if timeoutSec > maxBashTimeoutSeconds {
		timeoutSec = maxBashTimeoutSeconds
	}

	runCtx, cancel := context.WithTimeout(ctx, time.Duration(timeoutSec)*time.Second)
	defer cancel()

	cmd := exec.CommandContext(runCtx, "bash", "-c", command)
	cmd.Dir = t.workDir
	cmd.Env = stripSecretEnv(os.Environ(), "GEMINI_API_KEY")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return nil
		}
		return err
	}
	cmd.WaitDelay = bashWaitDelay

	stdoutBuf := &limitedBuffer{limit: MaxBashOutputBytes}
	stderrBuf := &limitedBuffer{limit: MaxBashOutputBytes}
	cmd.Stdout = stdoutBuf
	cmd.Stderr = stderrBuf

	runErr := cmd.Run()

	timedOut := errors.Is(runCtx.Err(), context.DeadlineExceeded)
	exitCode := 0
	if runErr != nil {
		var exitErr *exec.ExitError
		if errors.As(runErr, &exitErr) {
			exitCode = exitErr.ExitCode()
		} else {
			exitCode = -1
		}
	}

	out := map[string]any{
		"stdout":    stdoutBuf.String(),
		"stderr":    stderrBuf.String(),
		"exit_code": exitCode,
		"timed_out": timedOut,
		"truncated": stdoutBuf.truncated || stderrBuf.truncated,
	}

	if timedOut {
		return out, fmt.Errorf("command timed out after %ds", timeoutSec)
	}
	if runErr != nil {
		return out, runErr
	}
	return out, nil
}

func stripSecretEnv(env []string, keys ...string) []string {
	out := make([]string, 0, len(env))
	for _, entry := range env {
		name, _, _ := strings.Cut(entry, "=")
		skip := false
		for _, k := range keys {
			if name == k {
				skip = true
				break
			}
		}
		if !skip {
			out = append(out, entry)
		}
	}
	return out
}

type limitedBuffer struct {
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	n := len(p)
	if b.buf.Len() >= b.limit {
		b.truncated = true
		return n, nil
	}
	rem := b.limit - b.buf.Len()
	if len(p) > rem {
		_, _ = b.buf.Write(p[:rem])
		b.truncated = true
		return n, nil
	}
	_, _ = b.buf.Write(p)
	return n, nil
}

func (b *limitedBuffer) String() string {
	data := b.buf.Bytes()
	if b.truncated {
		data = trimIncompleteUTF8(data)
	}
	return string(data)
}
