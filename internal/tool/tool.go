package tool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/WillYii/nano-harness/internal/provider"
)

var (
	// ErrNilTool indicates NewRegistry was given a nil Tool.
	ErrNilTool = errors.New("tool: tool must not be nil")
	// ErrEmptyToolName indicates a tool definition has an empty or whitespace-only name.
	ErrEmptyToolName = errors.New("tool: tool name must not be empty")
	// ErrDuplicateTool indicates two tools share the same name in a Registry.
	ErrDuplicateTool = errors.New("tool: duplicate tool name")
	// ErrPathEscapesWorkspace indicates a requested path resolves outside the workspace root.
	ErrPathEscapesWorkspace = errors.New("path escapes workspace")
)

// Tool is a single executable capability exposed to the model.
type Tool interface {
	Definition() provider.ToolDefinition
	Execute(ctx context.Context, args map[string]any) (map[string]any, error)
}

// Registry holds named tools and implements loop.ToolExecutor via structural typing.
// It is immutable after construction by NewRegistry and safe for concurrent use.
type Registry struct {
	tools map[string]Tool
	defs  []provider.ToolDefinition
}

// NewRegistry constructs an immutable Registry from the provided tools.
// Tool definitions are preserved in registration order.
func NewRegistry(tools ...Tool) (*Registry, error) {
	reg := &Registry{
		tools: make(map[string]Tool, len(tools)),
		defs:  make([]provider.ToolDefinition, 0, len(tools)),
	}

	for i, t := range tools {
		if t == nil {
			return nil, fmt.Errorf("%w (index %d)", ErrNilTool, i)
		}
		def := cloneToolDefinition(t.Definition())
		if strings.TrimSpace(def.Name) == "" {
			return nil, fmt.Errorf("%w (index %d)", ErrEmptyToolName, i)
		}
		if _, exists := reg.tools[def.Name]; exists {
			return nil, fmt.Errorf("%w: %q", ErrDuplicateTool, def.Name)
		}
		reg.tools[def.Name] = t
		reg.defs = append(reg.defs, def)
	}

	return reg, nil
}

// Definitions returns a cloned slice of all registered tool definitions in deterministic order.
func (r *Registry) Definitions() []provider.ToolDefinition {
	if r == nil || len(r.defs) == 0 {
		return nil
	}
	out := make([]provider.ToolDefinition, len(r.defs))
	for i, def := range r.defs {
		out[i] = cloneToolDefinition(def)
	}
	return out
}

// Execute dispatches a ToolCall to the matching registered tool.
// Unknown tools, execution errors, and panics are converted into structured
// IsError: true ToolResult values rather than crashing the caller.
func (r *Registry) Execute(ctx context.Context, call provider.ToolCall) (result provider.ToolResult) {
	if r == nil {
		return provider.ToolResult{
			CallID:  call.ID,
			Name:    call.Name,
			Content: map[string]any{"error": fmt.Sprintf("unknown tool: %s", call.Name)},
			IsError: true,
		}
	}

	t, ok := r.tools[call.Name]
	if !ok {
		return provider.ToolResult{
			CallID:  call.ID,
			Name:    call.Name,
			Content: map[string]any{"error": fmt.Sprintf("unknown tool: %s", call.Name)},
			IsError: true,
		}
	}

	defer func() {
		if rec := recover(); rec != nil {
			result = provider.ToolResult{
				CallID:  call.ID,
				Name:    call.Name,
				Content: map[string]any{"error": fmt.Sprintf("tool panic: %v", rec)},
				IsError: true,
			}
		}
	}()

	args := cloneMap(call.Args)
	if args == nil {
		args = map[string]any{}
	}

	out, err := t.Execute(ctx, args)
	if err != nil {
		// Preserve structured output when a tool returns both a payload and an error
		// (e.g., bash returning stdout/stderr/exit_code on non-zero exit or timeout).
		if len(out) > 0 {
			return provider.ToolResult{
				CallID:  call.ID,
				Name:    call.Name,
				Content: cloneMap(out),
				IsError: true,
			}
		}
		return provider.ToolResult{
			CallID:  call.ID,
			Name:    call.Name,
			Content: map[string]any{"error": err.Error()},
			IsError: true,
		}
	}

	content := cloneMap(out)
	if content == nil {
		content = map[string]any{}
	}
	return provider.ToolResult{
		CallID:  call.ID,
		Name:    call.Name,
		Content: content,
		IsError: false,
	}
}

// DefaultLocalTools constructs a Registry with read_file, list_dir, and bash
// scoped to workDir.
func DefaultLocalTools(workDir string) (*Registry, error) {
	root, err := resolveWorkspaceRoot(workDir)
	if err != nil {
		return nil, err
	}

	readFile, err := NewReadFileTool(root)
	if err != nil {
		return nil, err
	}
	listDir, err := NewListDirTool(root)
	if err != nil {
		return nil, err
	}
	bash, err := NewBashTool(root)
	if err != nil {
		return nil, err
	}

	return NewRegistry(readFile, listDir, bash)
}

// resolveWorkspaceRoot validates workDir and returns its symlink-resolved absolute path.
func resolveWorkspaceRoot(workDir string) (string, error) {
	if strings.TrimSpace(workDir) == "" {
		return "", errors.New("tool: workDir must not be empty")
	}
	absRoot, err := filepath.Abs(workDir)
	if err != nil {
		return "", fmt.Errorf("tool: resolve workDir: %w", err)
	}
	realRoot, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		return "", fmt.Errorf("tool: resolve workDir symlinks: %w", err)
	}
	info, err := os.Stat(realRoot)
	if err != nil {
		return "", fmt.Errorf("tool: stat workDir: %w", err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("tool: workDir is not a directory: %s", workDir)
	}
	return realRoot, nil
}

// resolveWorkspacePath resolves target within workDir and rejects any path
// (including symlinks) that escapes workDir.
func resolveWorkspacePath(workDir, target string) (absPath string, relPath string, err error) {
	absRoot, err := filepath.Abs(workDir)
	if err != nil {
		return "", "", fmt.Errorf("resolve workspace root: %w", err)
	}
	realRoot, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		return "", "", fmt.Errorf("resolve workspace root: %w", err)
	}

	var candidate string
	if filepath.IsAbs(target) {
		candidate = filepath.Clean(target)
	} else {
		candidate = filepath.Join(realRoot, target)
		if !isWithin(realRoot, candidate) {
			return "", "", fmt.Errorf("%w: %s", ErrPathEscapesWorkspace, target)
		}
	}

	realTarget, err := filepath.EvalSymlinks(candidate)
	if err != nil {
		if filepath.IsAbs(target) && !isWithin(realRoot, candidate) && !isWithin(absRoot, candidate) {
			return "", "", fmt.Errorf("%w: %s", ErrPathEscapesWorkspace, target)
		}
		return "", "", err
	}

	if !isWithin(realRoot, realTarget) {
		return "", "", fmt.Errorf("%w: %s", ErrPathEscapesWorkspace, target)
	}

	rel, err := filepath.Rel(realRoot, realTarget)
	if err != nil {
		return "", "", err
	}
	return realTarget, filepath.ToSlash(rel), nil
}

func isWithin(root, target string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

// truncateBytes caps b to at most maxBytes bytes without splitting a UTF-8 rune.
// It returns the truncated byte slice and whether truncation occurred.
func truncateBytes(b []byte, maxBytes int) ([]byte, bool) {
	if maxBytes < 0 {
		maxBytes = 0
	}
	if len(b) <= maxBytes {
		return b, false
	}
	return trimIncompleteUTF8(b[:maxBytes]), true
}

func trimIncompleteUTF8(b []byte) []byte {
	if len(b) == 0 || utf8.Valid(b) {
		return b
	}
	// Back off at most 3 trailing bytes that could form a partial UTF-8 rune.
	for i := 1; i <= 3 && i <= len(b); i++ {
		if utf8.Valid(b[:len(b)-i]) {
			return b[:len(b)-i]
		}
	}
	return b
}

func decodeStringArg(args map[string]any, key, defaultVal string, required bool) (string, error) {
	raw, exists := args[key]
	if !exists || raw == nil {
		if required {
			return "", fmt.Errorf("missing required argument %q", key)
		}
		return defaultVal, nil
	}
	s, ok := raw.(string)
	if !ok {
		return "", fmt.Errorf("argument %q must be a string", key)
	}
	if required && strings.TrimSpace(s) == "" {
		return "", fmt.Errorf("argument %q must not be empty", key)
	}
	return s, nil
}

func decodeIntArg(args map[string]any, key string, defaultVal int, required bool) (int, error) {
	raw, exists := args[key]
	if !exists || raw == nil {
		if required {
			return 0, fmt.Errorf("missing required argument %q", key)
		}
		return defaultVal, nil
	}

	switch v := raw.(type) {
	case int:
		return v, nil
	case int8:
		return int(v), nil
	case int16:
		return int(v), nil
	case int32:
		return int(v), nil
	case int64:
		if v < math.MinInt || v > math.MaxInt {
			return 0, fmt.Errorf("argument %q is out of integer range", key)
		}
		return int(v), nil
	case uint:
		if uint64(v) > math.MaxInt {
			return 0, fmt.Errorf("argument %q is out of integer range", key)
		}
		return int(v), nil
	case uint8:
		return int(v), nil
	case uint16:
		return int(v), nil
	case uint32:
		return int(v), nil
	case uint64:
		if v > math.MaxInt {
			return 0, fmt.Errorf("argument %q is out of integer range", key)
		}
		return int(v), nil
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) || math.Trunc(v) != v {
			return 0, fmt.Errorf("argument %q must be an integer", key)
		}
		if v < float64(math.MinInt) || v >= float64(math.MaxInt) {
			return 0, fmt.Errorf("argument %q is out of integer range", key)
		}
		return int(v), nil
	case float32:
		f := float64(v)
		if math.IsNaN(f) || math.IsInf(f, 0) || math.Trunc(f) != f {
			return 0, fmt.Errorf("argument %q must be an integer", key)
		}
		if f < float64(math.MinInt) || f >= float64(math.MaxInt) {
			return 0, fmt.Errorf("argument %q is out of integer range", key)
		}
		return int(f), nil
	case json.Number:
		if i, err := v.Int64(); err == nil {
			if i < math.MinInt || i > math.MaxInt {
				return 0, fmt.Errorf("argument %q is out of integer range", key)
			}
			return int(i), nil
		}
		f, err := v.Float64()
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || math.Trunc(f) != f {
			return 0, fmt.Errorf("argument %q must be an integer", key)
		}
		if f < float64(math.MinInt) || f >= float64(math.MaxInt) {
			return 0, fmt.Errorf("argument %q is out of integer range", key)
		}
		return int(f), nil
	default:
		return 0, fmt.Errorf("argument %q must be an integer", key)
	}
}

func cloneToolDefinition(def provider.ToolDefinition) provider.ToolDefinition {
	return provider.ToolDefinition{
		Name:        def.Name,
		Description: def.Description,
		Parameters:  cloneMap(def.Parameters),
	}
}

func cloneMap(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = cloneAny(v)
	}
	return out
}

func cloneAny(v any) any {
	switch val := v.(type) {
	case map[string]any:
		return cloneMap(val)
	case []any:
		out := make([]any, len(val))
		for i, elem := range val {
			out[i] = cloneAny(elem)
		}
		return out
	case []string:
		return slices.Clone(val)
	case []byte:
		return slices.Clone(val)
	default:
		return v
	}
}
