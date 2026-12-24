package tool

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/WillYii/nano-harness/internal/provider"
)

type stubTool struct {
	def provider.ToolDefinition
	fn  func(ctx context.Context, args map[string]any) (map[string]any, error)
}

func (s stubTool) Definition() provider.ToolDefinition {
	return s.def
}

func (s stubTool) Execute(ctx context.Context, args map[string]any) (map[string]any, error) {
	return s.fn(ctx, args)
}

func TestNewRegistryValidation(t *testing.T) {
	validA := stubTool{
		def: provider.ToolDefinition{Name: "alpha", Description: "first"},
		fn:  func(context.Context, map[string]any) (map[string]any, error) { return nil, nil },
	}
	validB := stubTool{
		def: provider.ToolDefinition{Name: "beta", Description: "second"},
		fn:  func(context.Context, map[string]any) (map[string]any, error) { return nil, nil },
	}

	if _, err := NewRegistry(validA, nil); !errors.Is(err, ErrNilTool) {
		t.Fatalf("NewRegistry(nil) err = %v, want %v", err, ErrNilTool)
	}

	emptyName := stubTool{def: provider.ToolDefinition{Name: ""}}
	if _, err := NewRegistry(emptyName); !errors.Is(err, ErrEmptyToolName) {
		t.Fatalf("NewRegistry(empty) err = %v, want %v", err, ErrEmptyToolName)
	}

	spaceName := stubTool{def: provider.ToolDefinition{Name: "   \t\n"}}
	if _, err := NewRegistry(spaceName); !errors.Is(err, ErrEmptyToolName) {
		t.Fatalf("NewRegistry(whitespace) err = %v, want %v", err, ErrEmptyToolName)
	}

	dupA := stubTool{def: provider.ToolDefinition{Name: "alpha"}}
	if _, err := NewRegistry(validA, validB, dupA); !errors.Is(err, ErrDuplicateTool) {
		t.Fatalf("NewRegistry(duplicate) err = %v, want %v", err, ErrDuplicateTool)
	}
}

func TestRegistryDefinitionsDeterministicAndCloned(t *testing.T) {
	t1 := stubTool{
		def: provider.ToolDefinition{
			Name:        "z_tool",
			Description: "first registered",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"x": map[string]any{"type": "string"},
				},
			},
		},
		fn: func(context.Context, map[string]any) (map[string]any, error) { return nil, nil },
	}
	t2 := stubTool{
		def: provider.ToolDefinition{
			Name:        "a_tool",
			Description: "second registered",
		},
		fn: func(context.Context, map[string]any) (map[string]any, error) { return nil, nil },
	}

	reg, err := NewRegistry(t1, t2)
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}

	defs := reg.Definitions()
	if len(defs) != 2 {
		t.Fatalf("len(defs) = %d, want 2", len(defs))
	}
	if defs[0].Name != "z_tool" || defs[1].Name != "a_tool" {
		t.Fatalf("definition order = [%s, %s], want [z_tool, a_tool]", defs[0].Name, defs[1].Name)
	}

	// Mutating returned definitions must not affect subsequent calls.
	defs[0].Name = "mutated"
	defs[0].Parameters["type"] = "mutated"
	props := defs[0].Parameters["properties"].(map[string]any)
	props["x"] = "mutated"

	defsAgain := reg.Definitions()
	if defsAgain[0].Name != "z_tool" {
		t.Errorf("registry definition name mutated to %q", defsAgain[0].Name)
	}
	if defsAgain[0].Parameters["type"] != "object" {
		t.Errorf("registry parameters mutated: %+v", defsAgain[0].Parameters)
	}
}

func TestRegistryExecuteUnknownErrorStructuredAndPanic(t *testing.T) {
	errTool := stubTool{
		def: provider.ToolDefinition{Name: "fail"},
		fn: func(context.Context, map[string]any) (map[string]any, error) {
			return nil, errors.New("boom")
		},
	}
	structuredErrTool := stubTool{
		def: provider.ToolDefinition{Name: "structured_fail"},
		fn: func(context.Context, map[string]any) (map[string]any, error) {
			return map[string]any{"exit_code": 2, "stderr": "bad"}, errors.New("exit 2")
		},
	}
	panicTool := stubTool{
		def: provider.ToolDefinition{Name: "panicker"},
		fn: func(context.Context, map[string]any) (map[string]any, error) {
			panic("unexpected crash")
		},
	}
	okTool := stubTool{
		def: provider.ToolDefinition{Name: "ok"},
		fn: func(context.Context, map[string]any) (map[string]any, error) {
			return map[string]any{"value": 42}, nil
		},
	}

	reg, err := NewRegistry(errTool, structuredErrTool, panicTool, okTool)
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}

	ctx := context.Background()

	// Unknown tool.
	res := reg.Execute(ctx, provider.ToolCall{ID: "c1", Name: "missing"})
	if !res.IsError || res.CallID != "c1" || res.Name != "missing" {
		t.Fatalf("unknown tool result = %+v, want IsError=true", res)
	}
	if got, _ := res.Content["error"].(string); !strings.Contains(got, "unknown tool: missing") {
		t.Errorf("unknown tool error = %q, want mention of unknown tool", got)
	}

	// Plain error.
	res = reg.Execute(ctx, provider.ToolCall{ID: "c2", Name: "fail"})
	if !res.IsError || res.Content["error"] != "boom" {
		t.Fatalf("fail result = %+v, want IsError=true error=boom", res)
	}

	// Structured error preserves payload.
	res = reg.Execute(ctx, provider.ToolCall{ID: "c3", Name: "structured_fail"})
	if !res.IsError || res.Content["exit_code"] != 2 || res.Content["stderr"] != "bad" {
		t.Fatalf("structured_fail result = %+v, want structured payload with IsError=true", res)
	}

	// Panic recovery.
	res = reg.Execute(ctx, provider.ToolCall{ID: "c4", Name: "panicker"})
	if !res.IsError {
		t.Fatalf("panicker result = %+v, want IsError=true", res)
	}
	if got, _ := res.Content["error"].(string); !strings.Contains(got, "unexpected crash") {
		t.Errorf("panicker error = %q, want panic message", got)
	}

	// Success.
	res = reg.Execute(ctx, provider.ToolCall{ID: "c5", Name: "ok"})
	if res.IsError || res.Content["value"] != 42 {
		t.Fatalf("ok result = %+v, want IsError=false value=42", res)
	}
}

func TestDecodeIntArg(t *testing.T) {
	tests := []struct {
		name     string
		args     map[string]any
		required bool
		want     int
		wantErr  bool
	}{
		{name: "default when missing", args: map[string]any{}, required: false, want: 10},
		{name: "error when required missing", args: map[string]any{}, required: true, wantErr: true},
		{name: "int", args: map[string]any{"n": 7}, want: 7},
		{name: "int64", args: map[string]any{"n": int64(42)}, want: 42},
		{name: "float64 whole", args: map[string]any{"n": float64(15)}, want: 15},
		{name: "float64 fractional rejected", args: map[string]any{"n": float64(15.5)}, wantErr: true},
		{name: "json.Number int", args: map[string]any{"n": json.Number("25")}, want: 25},
		{name: "json.Number fractional rejected", args: map[string]any{"n": json.Number("25.2")}, wantErr: true},
		{name: "string rejected", args: map[string]any{"n": "25"}, wantErr: true},
		{name: "bool rejected", args: map[string]any{"n": true}, wantErr: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := decodeIntArg(tc.args, "n", 10, tc.required)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("decodeIntArg() = %d, nil; want error", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("decodeIntArg() unexpected error: %v", err)
			}
			if got != tc.want {
				t.Errorf("decodeIntArg() = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestResolveWorkspacePathConfinement(t *testing.T) {
	parent := t.TempDir()
	workDir := filepath.Join(parent, "ws")
	outsideDir := filepath.Join(parent, "outside")
	if err := os.MkdirAll(filepath.Join(workDir, "sub"), 0o755); err != nil {
		t.Fatalf("mkdir ws: %v", err)
	}
	if err := os.MkdirAll(outsideDir, 0o755); err != nil {
		t.Fatalf("mkdir outside: %v", err)
	}

	insideFile := filepath.Join(workDir, "sub", "ok.txt")
	outsideFile := filepath.Join(outsideDir, "secret.txt")
	if err := os.WriteFile(insideFile, []byte("ok"), 0o600); err != nil {
		t.Fatalf("write inside: %v", err)
	}
	if err := os.WriteFile(outsideFile, []byte("secret"), 0o600); err != nil {
		t.Fatalf("write outside: %v", err)
	}

	// Symlink inside workspace pointing outside.
	escapeLink := filepath.Join(workDir, "escape_link")
	if err := os.Symlink(outsideFile, escapeLink); err != nil {
		t.Fatalf("symlink escape: %v", err)
	}

	// Symlink inside workspace pointing inside workspace.
	validLink := filepath.Join(workDir, "valid_link")
	if err := os.Symlink(insideFile, validLink); err != nil {
		t.Fatalf("symlink valid: %v", err)
	}

	// Valid relative path.
	_, rel, err := resolveWorkspacePath(workDir, "sub/ok.txt")
	if err != nil || rel != "sub/ok.txt" {
		t.Fatalf("resolve inside rel = (%q, %v), want (%q, nil)", rel, err, "sub/ok.txt")
	}

	// Valid absolute path inside workspace.
	_, rel, err = resolveWorkspacePath(workDir, insideFile)
	if err != nil || rel != "sub/ok.txt" {
		t.Fatalf("resolve inside abs = (%q, %v), want (%q, nil)", rel, err, "sub/ok.txt")
	}

	// Valid in-workspace symlink.
	_, rel, err = resolveWorkspacePath(workDir, "valid_link")
	if err != nil || rel != "sub/ok.txt" {
		t.Fatalf("resolve valid symlink = (%q, %v), want (%q, nil)", rel, err, "sub/ok.txt")
	}

	// Parent traversal escape.
	if _, _, err := resolveWorkspacePath(workDir, "../outside/secret.txt"); !errors.Is(err, ErrPathEscapesWorkspace) {
		t.Fatalf("resolve ../ escape err = %v, want %v", err, ErrPathEscapesWorkspace)
	}

	// Non-existent ../ traversal must still report escape.
	if _, _, err := resolveWorkspacePath(workDir, "../does-not-exist"); !errors.Is(err, ErrPathEscapesWorkspace) {
		t.Fatalf("resolve ../ nonexistent err = %v, want %v", err, ErrPathEscapesWorkspace)
	}

	// Absolute escape.
	if _, _, err := resolveWorkspacePath(workDir, outsideFile); !errors.Is(err, ErrPathEscapesWorkspace) {
		t.Fatalf("resolve abs escape err = %v, want %v", err, ErrPathEscapesWorkspace)
	}

	// Symlink escape.
	if _, _, err := resolveWorkspacePath(workDir, "escape_link"); !errors.Is(err, ErrPathEscapesWorkspace) {
		t.Fatalf("resolve symlink escape err = %v, want %v", err, ErrPathEscapesWorkspace)
	}
}

func TestTruncateBytesUTF8Safe(t *testing.T) {
	// Each '世' is 3 bytes in UTF-8.
	s := "世界世界"
	out, truncated := truncateBytes([]byte(s), 5)
	if !truncated {
		t.Fatalf("expected truncated=true")
	}
	if len(out) > 5 {
		t.Fatalf("len(out) = %d, want <= 5", len(out))
	}
	if !utf8.Valid(out) {
		t.Fatalf("truncated bytes are not valid UTF-8: %x", out)
	}
	if string(out) != "世" {
		t.Errorf("string(out) = %q, want %q", string(out), "世")
	}
}

func TestDefaultLocalTools(t *testing.T) {
	reg, err := DefaultLocalTools(t.TempDir())
	if err != nil {
		t.Fatalf("DefaultLocalTools: %v", err)
	}
	defs := reg.Definitions()
	if len(defs) != 3 {
		t.Fatalf("len(defs) = %d, want 3", len(defs))
	}
	gotNames := []string{defs[0].Name, defs[1].Name, defs[2].Name}
	wantNames := []string{"read_file", "list_dir", "bash"}
	for i := range wantNames {
		if gotNames[i] != wantNames[i] {
			t.Errorf("defs[%d].Name = %q, want %q", i, gotNames[i], wantNames[i])
		}
	}

	if _, err := DefaultLocalTools(filepath.Join(t.TempDir(), "nonexistent")); err == nil {
		t.Fatalf("DefaultLocalTools(nonexistent) expected error")
	}
}
