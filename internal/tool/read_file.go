package tool

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/WillYii/nano-harness/internal/provider"
)

const (
	// MaxReadBytes is the hard output size cap for read_file (32 KiB).
	MaxReadBytes = 32 * 1024

	defaultReadOffset = 1
	defaultReadLimit  = 200
)

type readFileTool struct {
	workDir string
}

// NewReadFileTool constructs a read_file tool confined to workDir.
func NewReadFileTool(workDir string) (Tool, error) {
	root, err := resolveWorkspaceRoot(workDir)
	if err != nil {
		return nil, err
	}
	return &readFileTool{workDir: root}, nil
}

func (t *readFileTool) Definition() provider.ToolDefinition {
	return provider.ToolDefinition{
		Name:        "read_file",
		Description: "Read a file within the workspace with optional 1-based line offset and line limit.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path": map[string]any{
					"type":        "string",
					"description": "Path relative to the workspace root (or an absolute path inside the workspace).",
				},
				"offset": map[string]any{
					"type":        "integer",
					"description": "1-based starting line number (default 1).",
				},
				"limit": map[string]any{
					"type":        "integer",
					"description": "Maximum number of lines to return (default 200).",
				},
			},
			"required": []any{"path"},
		},
	}
}

func (t *readFileTool) Execute(ctx context.Context, args map[string]any) (map[string]any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	pathArg, err := decodeStringArg(args, "path", "", true)
	if err != nil {
		return nil, err
	}
	offset, err := decodeIntArg(args, "offset", defaultReadOffset, false)
	if err != nil {
		return nil, err
	}
	if offset < 1 {
		return nil, fmt.Errorf("argument %q must be >= 1", "offset")
	}
	limit, err := decodeIntArg(args, "limit", defaultReadLimit, false)
	if err != nil {
		return nil, err
	}
	if limit < 1 {
		return nil, fmt.Errorf("argument %q must be >= 1", "limit")
	}

	absPath, relPath, err := resolveWorkspacePath(t.workDir, pathArg)
	if err != nil {
		return nil, err
	}

	info, err := os.Stat(absPath)
	if err != nil {
		return nil, err
	}
	if info.IsDir() {
		return nil, fmt.Errorf("cannot read directory: %s", relPath)
	}

	data, err := os.ReadFile(absPath)
	if err != nil {
		return nil, err
	}

	if len(data) == 0 {
		return map[string]any{
			"path":        relPath,
			"content":     "",
			"start_line":  0,
			"end_line":    0,
			"total_lines": 0,
			"truncated":   false,
		}, nil
	}

	text := strings.TrimSuffix(string(data), "\n")
	lines := strings.Split(text, "\n")
	totalLines := len(lines)

	if offset > totalLines {
		return map[string]any{
			"path":        relPath,
			"content":     "",
			"start_line":  0,
			"end_line":    0,
			"total_lines": totalLines,
			"truncated":   false,
		}, nil
	}

	startIdx := offset - 1
	endIdx := startIdx + limit
	if endIdx > totalLines {
		endIdx = totalLines
	}

	selected := strings.Join(lines[startIdx:endIdx], "\n")
	truncatedBytes, truncated := truncateBytes([]byte(selected), MaxReadBytes)
	content := string(truncatedBytes)

	endLine := endIdx
	if truncated {
		if len(content) == 0 {
			endLine = offset
		} else {
			endLine = offset + strings.Count(content, "\n")
		}
	}

	return map[string]any{
		"path":        relPath,
		"content":     content,
		"start_line":  offset,
		"end_line":    endLine,
		"total_lines": totalLines,
		"truncated":   truncated,
	}, nil
}
