package tool

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/WillYii/nano-harness/internal/provider"
)

// MaxListEntries is the maximum number of directory entries returned by list_dir.
const MaxListEntries = 200

type listDirTool struct {
	workDir string
}

// NewListDirTool constructs a list_dir tool confined to workDir.
func NewListDirTool(workDir string) (Tool, error) {
	root, err := resolveWorkspaceRoot(workDir)
	if err != nil {
		return nil, err
	}
	return &listDirTool{workDir: root}, nil
}

func (t *listDirTool) Definition() provider.ToolDefinition {
	return provider.ToolDefinition{
		Name:        "list_dir",
		Description: "List immediate entries in a directory within the workspace, sorted by name.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path": map[string]any{
					"type":        "string",
					"description": "Directory path relative to the workspace root (default \".\").",
				},
			},
		},
	}
}

func (t *listDirTool) Execute(ctx context.Context, args map[string]any) (map[string]any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	pathArg, err := decodeStringArg(args, "path", ".", false)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(pathArg) == "" {
		pathArg = "."
	}

	absPath, relPath, err := resolveWorkspacePath(t.workDir, pathArg)
	if err != nil {
		return nil, err
	}

	info, err := os.Stat(absPath)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("path is not a directory: %s", relPath)
	}

	dirEntries, err := os.ReadDir(absPath)
	if err != nil {
		return nil, err
	}

	total := len(dirEntries)
	truncated := false
	if len(dirEntries) > MaxListEntries {
		dirEntries = dirEntries[:MaxListEntries]
		truncated = true
	}

	entries := make([]any, 0, len(dirEntries))
	for _, entry := range dirEntries {
		entryType := classifyDirEntry(entry)
		var size int64
		if fi, err := entry.Info(); err == nil {
			size = fi.Size()
		}
		entries = append(entries, map[string]any{
			"name": entry.Name(),
			"type": entryType,
			"size": size,
		})
	}

	return map[string]any{
		"path":      relPath,
		"entries":   entries,
		"total":     total,
		"truncated": truncated,
	}, nil
}

func classifyDirEntry(entry os.DirEntry) string {
	mode := entry.Type()
	switch {
	case mode&os.ModeSymlink != 0:
		return "symlink"
	case entry.IsDir():
		return "dir"
	case mode.IsRegular():
		return "file"
	default:
		return "other"
	}
}
