package tool

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/WillYii/nano-harness/internal/provider"
)

func TestReadFileTool(t *testing.T) {
	parent := t.TempDir()
	workDir := filepath.Join(parent, "ws")
	outsideDir := filepath.Join(parent, "outside")
	if err := os.MkdirAll(filepath.Join(workDir, "subdir"), 0o755); err != nil {
		t.Fatalf("mkdir ws: %v", err)
	}
	if err := os.MkdirAll(outsideDir, 0o755); err != nil {
		t.Fatalf("mkdir outside: %v", err)
	}

	sampleLines := []string{"line1", "line2", "line3", "line4", "line5"}
	if err := os.WriteFile(filepath.Join(workDir, "sample.txt"), []byte(strings.Join(sampleLines, "\n")+"\n"), 0o600); err != nil {
		t.Fatalf("write sample: %v", err)
	}
	if err := os.WriteFile(filepath.Join(workDir, "empty.txt"), nil, 0o600); err != nil {
		t.Fatalf("write empty: %v", err)
	}
	largeContent := strings.Repeat("a", MaxReadBytes+2048)
	if err := os.WriteFile(filepath.Join(workDir, "large.txt"), []byte(largeContent), 0o600); err != nil {
		t.Fatalf("write large: %v", err)
	}
	outsideFile := filepath.Join(outsideDir, "secret.txt")
	if err := os.WriteFile(outsideFile, []byte("secret"), 0o600); err != nil {
		t.Fatalf("write outside: %v", err)
	}
	if err := os.Symlink(outsideFile, filepath.Join(workDir, "bad_link.txt")); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	reg, err := DefaultLocalTools(workDir)
	if err != nil {
		t.Fatalf("DefaultLocalTools: %v", err)
	}
	ctx := context.Background()

	t.Run("offset and limit with float64 and json.Number", func(t *testing.T) {
		res := reg.Execute(ctx, provider.ToolCall{
			ID:   "r1",
			Name: "read_file",
			Args: map[string]any{
				"path":   "sample.txt",
				"offset": float64(2),
				"limit":  json.Number("2"),
			},
		})
		if res.IsError {
			t.Fatalf("unexpected error: %+v", res.Content)
		}
		if res.Content["path"] != "sample.txt" {
			t.Errorf("path = %v, want sample.txt", res.Content["path"])
		}
		if res.Content["content"] != "line2\nline3" {
			t.Errorf("content = %q, want %q", res.Content["content"], "line2\nline3")
		}
		if res.Content["start_line"] != 2 || res.Content["end_line"] != 3 || res.Content["total_lines"] != 5 {
			t.Errorf("lines = (%v, %v, %v), want (2, 3, 5)", res.Content["start_line"], res.Content["end_line"], res.Content["total_lines"])
		}
		if res.Content["truncated"] != false {
			t.Errorf("truncated = %v, want false", res.Content["truncated"])
		}
	})

	t.Run("empty file", func(t *testing.T) {
		res := reg.Execute(ctx, provider.ToolCall{
			ID:   "r2",
			Name: "read_file",
			Args: map[string]any{"path": "empty.txt"},
		})
		if res.IsError {
			t.Fatalf("unexpected error: %+v", res.Content)
		}
		if res.Content["content"] != "" || res.Content["total_lines"] != 0 || res.Content["truncated"] != false {
			t.Errorf("unexpected empty file result: %+v", res.Content)
		}
	})

	t.Run("byte cap truncation", func(t *testing.T) {
		res := reg.Execute(ctx, provider.ToolCall{
			ID:   "r3",
			Name: "read_file",
			Args: map[string]any{"path": "large.txt"},
		})
		if res.IsError {
			t.Fatalf("unexpected error: %+v", res.Content)
		}
		content, _ := res.Content["content"].(string)
		if len(content) != MaxReadBytes {
			t.Errorf("len(content) = %d, want %d", len(content), MaxReadBytes)
		}
		if res.Content["truncated"] != true {
			t.Errorf("truncated = %v, want true", res.Content["truncated"])
		}
	})

	t.Run("rejects directory", func(t *testing.T) {
		res := reg.Execute(ctx, provider.ToolCall{
			ID:   "r4",
			Name: "read_file",
			Args: map[string]any{"path": "subdir"},
		})
		if !res.IsError {
			t.Fatalf("expected error reading directory, got %+v", res.Content)
		}
	})

	t.Run("rejects missing file", func(t *testing.T) {
		res := reg.Execute(ctx, provider.ToolCall{
			ID:   "r5",
			Name: "read_file",
			Args: map[string]any{"path": "does-not-exist.txt"},
		})
		if !res.IsError {
			t.Fatalf("expected error reading missing file, got %+v", res.Content)
		}
	})

	t.Run("rejects parent traversal escape", func(t *testing.T) {
		res := reg.Execute(ctx, provider.ToolCall{
			ID:   "r6",
			Name: "read_file",
			Args: map[string]any{"path": "../outside/secret.txt"},
		})
		if !res.IsError {
			t.Fatalf("expected escape error, got %+v", res.Content)
		}
		if msg, _ := res.Content["error"].(string); !strings.Contains(msg, "path escapes workspace") {
			t.Errorf("error = %q, want %q", msg, "path escapes workspace")
		}
	})

	t.Run("rejects symlink escape", func(t *testing.T) {
		res := reg.Execute(ctx, provider.ToolCall{
			ID:   "r7",
			Name: "read_file",
			Args: map[string]any{"path": "bad_link.txt"},
		})
		if !res.IsError {
			t.Fatalf("expected symlink escape error, got %+v", res.Content)
		}
		if msg, _ := res.Content["error"].(string); !strings.Contains(msg, "path escapes workspace") {
			t.Errorf("error = %q, want %q", msg, "path escapes workspace")
		}
	})
}

func TestListDirTool(t *testing.T) {
	parent := t.TempDir()
	workDir := filepath.Join(parent, "ws")
	outsideDir := filepath.Join(parent, "outside")
	if err := os.MkdirAll(filepath.Join(workDir, "b_dir"), 0o755); err != nil {
		t.Fatalf("mkdir b_dir: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(workDir, "many"), 0o755); err != nil {
		t.Fatalf("mkdir many: %v", err)
	}
	if err := os.MkdirAll(outsideDir, 0o755); err != nil {
		t.Fatalf("mkdir outside: %v", err)
	}
	if err := os.WriteFile(filepath.Join(workDir, "a_file.txt"), []byte("hello"), 0o600); err != nil {
		t.Fatalf("write a_file: %v", err)
	}
	if err := os.WriteFile(filepath.Join(workDir, "b_dir", "nested.txt"), []byte("nested"), 0o600); err != nil {
		t.Fatalf("write nested: %v", err)
	}
	if err := os.Symlink(outsideDir, filepath.Join(workDir, "outside_link")); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	for i := 0; i < MaxListEntries+5; i++ {
		name := fmt.Sprintf("f_%03d.txt", i)
		if err := os.WriteFile(filepath.Join(workDir, "many", name), []byte("x"), 0o600); err != nil {
			t.Fatalf("write many/%s: %v", name, err)
		}
	}

	reg, err := DefaultLocalTools(workDir)
	if err != nil {
		t.Fatalf("DefaultLocalTools: %v", err)
	}
	ctx := context.Background()

	t.Run("default path sorted and non-recursive", func(t *testing.T) {
		res := reg.Execute(ctx, provider.ToolCall{
			ID:   "l1",
			Name: "list_dir",
			Args: map[string]any{},
		})
		if res.IsError {
			t.Fatalf("unexpected error: %+v", res.Content)
		}
		if res.Content["path"] != "." {
			t.Errorf("path = %v, want .", res.Content["path"])
		}
		if res.Content["truncated"] != false {
			t.Errorf("truncated = %v, want false", res.Content["truncated"])
		}
		entries, ok := res.Content["entries"].([]any)
		if !ok {
			t.Fatalf("entries type = %T, want []any", res.Content["entries"])
		}
		gotNames := make([]string, 0, len(entries))
		gotTypes := make(map[string]string, len(entries))
		for _, raw := range entries {
			m := raw.(map[string]any)
			name := m["name"].(string)
			gotNames = append(gotNames, name)
			gotTypes[name] = m["type"].(string)
		}
		wantNames := []string{"a_file.txt", "b_dir", "many", "outside_link"}
		if strings.Join(gotNames, ",") != strings.Join(wantNames, ",") {
			t.Errorf("entries = %v, want %v", gotNames, wantNames)
		}
		if gotTypes["a_file.txt"] != "file" || gotTypes["b_dir"] != "dir" || gotTypes["outside_link"] != "symlink" {
			t.Errorf("types = %+v", gotTypes)
		}
	})

	t.Run("entry cap truncation", func(t *testing.T) {
		res := reg.Execute(ctx, provider.ToolCall{
			ID:   "l2",
			Name: "list_dir",
			Args: map[string]any{"path": "many"},
		})
		if res.IsError {
			t.Fatalf("unexpected error: %+v", res.Content)
		}
		entries := res.Content["entries"].([]any)
		if len(entries) != MaxListEntries {
			t.Errorf("len(entries) = %d, want %d", len(entries), MaxListEntries)
		}
		if res.Content["total"] != MaxListEntries+5 {
			t.Errorf("total = %v, want %d", res.Content["total"], MaxListEntries+5)
		}
		if res.Content["truncated"] != true {
			t.Errorf("truncated = %v, want true", res.Content["truncated"])
		}
	})

	t.Run("rejects file path", func(t *testing.T) {
		res := reg.Execute(ctx, provider.ToolCall{
			ID:   "l3",
			Name: "list_dir",
			Args: map[string]any{"path": "a_file.txt"},
		})
		if !res.IsError {
			t.Fatalf("expected error listing a file, got %+v", res.Content)
		}
	})

	t.Run("rejects parent and symlink escape", func(t *testing.T) {
		for _, badPath := range []string{"../outside", "outside_link"} {
			res := reg.Execute(ctx, provider.ToolCall{
				ID:   "l4",
				Name: "list_dir",
				Args: map[string]any{"path": badPath},
			})
			if !res.IsError {
				t.Fatalf("path %q expected escape error, got %+v", badPath, res.Content)
			}
			if msg, _ := res.Content["error"].(string); !strings.Contains(msg, "path escapes workspace") {
				t.Errorf("path %q error = %q, want %q", badPath, msg, "path escapes workspace")
			}
		}
	})
}

func TestBashTool(t *testing.T) {
	workDir := t.TempDir()
	reg, err := DefaultLocalTools(workDir)
	if err != nil {
		t.Fatalf("DefaultLocalTools: %v", err)
	}
	ctx := context.Background()

	t.Run("stdout stderr and working directory", func(t *testing.T) {
		res := reg.Execute(ctx, provider.ToolCall{
			ID:   "b1",
			Name: "bash",
			Args: map[string]any{
				"command": "printf 'out-line\\n'; printf 'err-line\\n' >&2; pwd",
			},
		})
		if res.IsError {
			t.Fatalf("unexpected error: %+v", res.Content)
		}
		stdout, _ := res.Content["stdout"].(string)
		stderr, _ := res.Content["stderr"].(string)
		if !strings.HasPrefix(stdout, "out-line\n") {
			t.Errorf("stdout = %q, want prefix out-line", stdout)
		}
		if stderr != "err-line\n" {
			t.Errorf("stderr = %q, want err-line", stderr)
		}
		if res.Content["exit_code"] != 0 || res.Content["timed_out"] != false || res.Content["truncated"] != false {
			t.Errorf("unexpected bash metadata: %+v", res.Content)
		}
	})

	t.Run("non-zero exit returns structured output with IsError true", func(t *testing.T) {
		res := reg.Execute(ctx, provider.ToolCall{
			ID:   "b2",
			Name: "bash",
			Args: map[string]any{
				"command": "echo partial-out; echo failure-msg >&2; exit 7",
			},
		})
		if !res.IsError {
			t.Fatalf("expected IsError=true for non-zero exit, got %+v", res)
		}
		if res.Content["exit_code"] != 7 {
			t.Errorf("exit_code = %v, want 7", res.Content["exit_code"])
		}
		if stdout, _ := res.Content["stdout"].(string); !strings.Contains(stdout, "partial-out") {
			t.Errorf("stdout = %q, want partial-out", stdout)
		}
		if stderr, _ := res.Content["stderr"].(string); !strings.Contains(stderr, "failure-msg") {
			t.Errorf("stderr = %q, want failure-msg", stderr)
		}
		if res.Content["timed_out"] != false {
			t.Errorf("timed_out = %v, want false", res.Content["timed_out"])
		}
	})

	t.Run("timeout kills entire process group", func(t *testing.T) {
		pidFile := filepath.Join(workDir, "child.pid")
		cmd := fmt.Sprintf("sleep 30 & echo $! > %q; wait", pidFile)

		res := reg.Execute(ctx, provider.ToolCall{
			ID:   "b3",
			Name: "bash",
			Args: map[string]any{
				"command":         cmd,
				"timeout_seconds": float64(1),
			},
		})
		if !res.IsError {
			t.Fatalf("expected IsError=true on timeout, got %+v", res)
		}
		if res.Content["timed_out"] != true {
			t.Errorf("timed_out = %v, want true", res.Content["timed_out"])
		}

		pidBytes, err := os.ReadFile(pidFile)
		if err != nil {
			t.Fatalf("read child pid file: %v", err)
		}
		childPID, err := strconv.Atoi(strings.TrimSpace(string(pidBytes)))
		if err != nil {
			t.Fatalf("parse child pid %q: %v", string(pidBytes), err)
		}

		// Poll briefly for OS reap after SIGKILL.
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			err := syscall.Kill(childPID, 0)
			if err == syscall.ESRCH {
				return
			}
			time.Sleep(25 * time.Millisecond)
		}
		t.Fatalf("background child process %d still alive after timeout", childPID)
	})

	t.Run("output truncation caps stdout and stderr independently", func(t *testing.T) {
		res := reg.Execute(ctx, provider.ToolCall{
			ID:   "b4",
			Name: "bash",
			Args: map[string]any{
				"command": "head -c 24576 /dev/zero | tr '\\0' 'A'; head -c 24576 /dev/zero | tr '\\0' 'B' >&2",
			},
		})
		if res.IsError {
			t.Fatalf("unexpected error: %+v", res.Content)
		}
		stdout, _ := res.Content["stdout"].(string)
		stderr, _ := res.Content["stderr"].(string)
		if len(stdout) != MaxBashOutputBytes {
			t.Errorf("len(stdout) = %d, want %d", len(stdout), MaxBashOutputBytes)
		}
		if len(stderr) != MaxBashOutputBytes {
			t.Errorf("len(stderr) = %d, want %d", len(stderr), MaxBashOutputBytes)
		}
		if res.Content["truncated"] != true {
			t.Errorf("truncated = %v, want true", res.Content["truncated"])
		}
	})

	t.Run("strips GEMINI_API_KEY from child environment", func(t *testing.T) {
		const secret = "super-secret-gemini-api-key"
		t.Setenv("GEMINI_API_KEY", secret)
		t.Setenv("OTHER_VISIBLE_VAR", "visible-ok")

		res := reg.Execute(ctx, provider.ToolCall{
			ID:   "b5",
			Name: "bash",
			Args: map[string]any{
				"command": "printf '%s|%s' \"${GEMINI_API_KEY:-UNSET}\" \"${OTHER_VISIBLE_VAR:-UNSET}\"",
			},
		})
		if res.IsError {
			t.Fatalf("unexpected error: %+v", res.Content)
		}
		stdout, _ := res.Content["stdout"].(string)
		if strings.Contains(stdout, secret) {
			t.Fatalf("bash output leaked GEMINI_API_KEY")
		}
		if stdout != "UNSET|visible-ok" {
			t.Errorf("stdout = %q, want %q", stdout, "UNSET|visible-ok")
		}
	})

	t.Run("rejects missing command", func(t *testing.T) {
		res := reg.Execute(ctx, provider.ToolCall{
			ID:   "b6",
			Name: "bash",
			Args: map[string]any{},
		})
		if !res.IsError {
			t.Fatalf("expected error for missing command, got %+v", res.Content)
		}
	})

	t.Run("timeout clamping and argument validation", func(t *testing.T) {
		// Low and high timeouts are clamped without error.
		for _, tc := range []struct {
			name string
			val  any
		}{
			{name: "below min", val: 0},
			{name: "negative", val: -5},
			{name: "above max", val: 120},
		} {
			res := reg.Execute(ctx, provider.ToolCall{
				ID:   "b-clamp",
				Name: "bash",
				Args: map[string]any{
					"command":         "printf ok",
					"timeout_seconds": tc.val,
				},
			})
			if res.IsError || res.Content["stdout"] != "ok" {
				t.Fatalf("%s: unexpected result %+v", tc.name, res)
			}
		}

		// Invalid timeout_seconds type.
		res := reg.Execute(ctx, provider.ToolCall{
			ID:   "b-bad-timeout",
			Name: "bash",
			Args: map[string]any{
				"command":         "printf ok",
				"timeout_seconds": "ten",
			},
		})
		if !res.IsError {
			t.Fatalf("expected error for non-int timeout_seconds, got %+v", res.Content)
		}

		// Canceled context before execution.
		canceledCtx, cancel := context.WithCancel(ctx)
		cancel()
		res = reg.Execute(canceledCtx, provider.ToolCall{
			ID:   "b-cancel",
			Name: "bash",
			Args: map[string]any{"command": "printf ok"},
		})
		if !res.IsError {
			t.Fatalf("expected error for canceled context, got %+v", res.Content)
		}
	})
}

func TestLocalToolEdgeCasesAndValidation(t *testing.T) {
	badDir := filepath.Join(t.TempDir(), "missing")
	if _, err := NewReadFileTool(badDir); err == nil {
		t.Fatal("NewReadFileTool(missing) expected error")
	}
	if _, err := NewListDirTool(badDir); err == nil {
		t.Fatal("NewListDirTool(missing) expected error")
	}
	if _, err := NewBashTool(badDir); err == nil {
		t.Fatal("NewBashTool(missing) expected error")
	}

	workDir := t.TempDir()
	multiline := "line1\nline2\nline3\n"
	if err := os.WriteFile(filepath.Join(workDir, "multi.txt"), []byte(multiline), 0o600); err != nil {
		t.Fatalf("write multi.txt: %v", err)
	}
	// Create a FIFO (named pipe) to exercise classifyDirEntry "other" branch.
	fifoPath := filepath.Join(workDir, "z_pipe")
	if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}

	reg, err := DefaultLocalTools(workDir)
	if err != nil {
		t.Fatalf("DefaultLocalTools: %v", err)
	}
	ctx := context.Background()
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()

	t.Run("read_file validation and offset past EOF", func(t *testing.T) {
		// Canceled context.
		if res := reg.Execute(canceledCtx, provider.ToolCall{
			ID: "rf-cancel", Name: "read_file", Args: map[string]any{"path": "multi.txt"},
		}); !res.IsError {
			t.Fatalf("expected error on canceled ctx, got %+v", res.Content)
		}

		// Invalid args.
		for _, args := range []map[string]any{
			{},
			{"path": "multi.txt", "offset": "bad"},
			{"path": "multi.txt", "offset": 0},
			{"path": "multi.txt", "limit": "bad"},
			{"path": "multi.txt", "limit": 0},
		} {
			if res := reg.Execute(ctx, provider.ToolCall{
				ID: "rf-invalid", Name: "read_file", Args: args,
			}); !res.IsError {
				t.Fatalf("args %+v: expected error, got %+v", args, res.Content)
			}
		}

		// Offset past EOF returns empty content with total_lines intact.
		res := reg.Execute(ctx, provider.ToolCall{
			ID:   "rf-eof",
			Name: "read_file",
			Args: map[string]any{"path": "multi.txt", "offset": 10},
		})
		if res.IsError {
			t.Fatalf("offset past EOF unexpected error: %+v", res.Content)
		}
		if res.Content["content"] != "" || res.Content["start_line"] != 0 || res.Content["end_line"] != 0 || res.Content["total_lines"] != 3 || res.Content["truncated"] != false {
			t.Fatalf("offset past EOF result = %+v", res.Content)
		}
	})

	t.Run("list_dir validation whitespace path and other entry type", func(t *testing.T) {
		if res := reg.Execute(canceledCtx, provider.ToolCall{
			ID: "ld-cancel", Name: "list_dir", Args: map[string]any{},
		}); !res.IsError {
			t.Fatalf("expected error on canceled ctx, got %+v", res.Content)
		}

		if res := reg.Execute(ctx, provider.ToolCall{
			ID: "ld-bad-path", Name: "list_dir", Args: map[string]any{"path": 123},
		}); !res.IsError {
			t.Fatalf("expected error for non-string path, got %+v", res.Content)
		}

		// Whitespace path defaults to ".".
		res := reg.Execute(ctx, provider.ToolCall{
			ID: "ld-ws", Name: "list_dir", Args: map[string]any{"path": "   "},
		})
		if res.IsError {
			t.Fatalf("whitespace path unexpected error: %+v", res.Content)
		}
		if res.Content["path"] != "." {
			t.Errorf("path = %v, want .", res.Content["path"])
		}
		entries := res.Content["entries"].([]any)
		var foundOther bool
		for _, raw := range entries {
			m := raw.(map[string]any)
			if m["name"] == "z_pipe" && m["type"] == "other" {
				foundOther = true
			}
		}
		if !foundOther {
			t.Errorf("expected z_pipe with type=other in entries: %+v", entries)
		}
	})

	t.Run("limitedBuffer partial write and UTF-8 truncation", func(t *testing.T) {
		lb := &limitedBuffer{limit: 5}
		// Write 2 bytes (fits), then write 6 bytes (splits '世' at byte 5), then write more (already full).
		n, err := lb.Write([]byte("ab"))
		if err != nil || n != 2 {
			t.Fatalf("Write 1 = (%d, %v), want (2, nil)", n, err)
		}
		// "世界" is 6 bytes; 3 bytes remain -> "世" fits completely in remaining 3 bytes.
		// Instead write "a世" (4 bytes): "a" (byte 3) + first 2 bytes of '世' (bytes 4-5) -> incomplete UTF-8 trimmed!
		n, err = lb.Write([]byte("a世"))
		if err != nil || n != len("a世") {
			t.Fatalf("Write 2 = (%d, %v)", n, err)
		}
		n, err = lb.Write([]byte("ignored"))
		if err != nil || n != len("ignored") {
			t.Fatalf("Write 3 = (%d, %v)", n, err)
		}
		if !lb.truncated {
			t.Fatal("expected truncated=true")
		}
		if got := lb.String(); got != "aba" {
			t.Errorf("limitedBuffer.String() = %q, want %q", got, "aba")
		}
	})
}
