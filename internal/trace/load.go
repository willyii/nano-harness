package trace

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/WillYii/nano-harness/internal/loop"
	"github.com/WillYii/nano-harness/internal/provider"
)

var (
	// ErrUnsupportedSchema indicates a trace record has an unknown schema_version.
	ErrUnsupportedSchema = errors.New("trace: unsupported schema version")
)

// LoadHistory reconstructs the latest valid conversation transcript from a
// JSONL trace file. If the file does not exist or contains no model requests,
// it returns (nil, nil).
func LoadHistory(path string) ([]provider.Message, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("trace: file path must not be empty")
	}

	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("trace: open file: %w", err)
	}
	defer func() { _ = f.Close() }()

	return LoadHistoryFromReader(f)
}

// LoadHistoryFromReader reconstructs the latest valid conversation transcript
// from an arbitrary JSONL stream.
func LoadHistoryFromReader(r io.Reader) ([]provider.Message, error) {
	if r == nil {
		return nil, errors.New("trace: reader must not be nil")
	}

	br := bufio.NewReader(r)

	var (
		lineNum         int
		hasCheckpoint   bool
		baseMessages    []provider.Message
		checkpointRunID string
		checkpointStep  int
		lastResponse    *provider.Response
		toolResults     []provider.ToolResult
	)

	for {
		line, readErr := br.ReadBytes('\n')
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return nil, fmt.Errorf("trace: read line %d: %w", lineNum+1, readErr)
		}

		if len(line) > 0 {
			lineNum++
			trimmed := bytes.TrimSpace(line)
			if len(trimmed) > 0 {
				var rec Record
				if err := json.Unmarshal(trimmed, &rec); err != nil {
					return nil, fmt.Errorf("trace: line %d: %w", lineNum, err)
				}
				if rec.SchemaVersion != SchemaVersion {
					return nil, fmt.Errorf("trace: line %d: %w: got %d, want %d", lineNum, ErrUnsupportedSchema, rec.SchemaVersion, SchemaVersion)
				}

				if rec.Type == loop.EventModelRequest && rec.Request != nil {
					hasCheckpoint = true
					baseMessages = rec.Request.Messages
					checkpointRunID = rec.RunID
					checkpointStep = rec.Step
					lastResponse = nil
					toolResults = nil
				} else if hasCheckpoint && rec.RunID == checkpointRunID && rec.Step == checkpointStep {
					switch rec.Type {
					case loop.EventModelResponse:
						if rec.Response != nil {
							lastResponse = rec.Response
						}
					case loop.EventToolCallResult:
						if rec.ToolResult != nil {
							toolResults = append(toolResults, *rec.ToolResult)
						}
					}
				}
			}
		}

		if errors.Is(readErr, io.EOF) {
			break
		}
	}

	if !hasCheckpoint {
		return nil, nil
	}

	history := cloneMessages(baseMessages)
	if lastResponse == nil {
		return history, nil
	}

	calls := lastResponse.Message.ToolCalls()
	if len(calls) == 0 {
		history = append(history, cloneMessage(lastResponse.Message))
		return history, nil
	}

	if len(toolResults) == len(calls) {
		clonedResults := make([]provider.ToolResult, len(toolResults))
		for i, tr := range toolResults {
			clonedResults[i] = cloneToolResult(tr)
		}
		history = append(history, cloneMessage(lastResponse.Message))
		history = append(history, provider.NewToolResultMessage(clonedResults...))
		return history, nil
	}

	// Incomplete trailing tool-call turn: roll back to the last clean checkpoint.
	return history, nil
}

func cloneMessages(msgs []provider.Message) []provider.Message {
	if msgs == nil {
		return nil
	}
	out := make([]provider.Message, len(msgs))
	for i, m := range msgs {
		out[i] = cloneMessage(m)
	}
	return out
}

func cloneMessage(m provider.Message) provider.Message {
	out := provider.Message{
		Role: m.Role,
	}
	if m.Parts != nil {
		out.Parts = make([]provider.Part, len(m.Parts))
		for i, p := range m.Parts {
			out.Parts[i] = clonePart(p)
		}
	}
	return out
}

func clonePart(p provider.Part) provider.Part {
	out := provider.Part{
		Kind:             p.Kind,
		Text:             p.Text,
		ThoughtSignature: slices.Clone(p.ThoughtSignature),
	}
	if p.ToolCall != nil {
		tc := cloneToolCall(*p.ToolCall)
		out.ToolCall = &tc
	}
	if p.ToolResult != nil {
		tr := cloneToolResult(*p.ToolResult)
		out.ToolResult = &tr
	}
	return out
}

func cloneToolCall(tc provider.ToolCall) provider.ToolCall {
	return provider.ToolCall{
		ID:   tc.ID,
		Name: tc.Name,
		Args: cloneMap(tc.Args),
	}
}

func cloneToolResult(tr provider.ToolResult) provider.ToolResult {
	return provider.ToolResult{
		CallID:  tr.CallID,
		Name:    tr.Name,
		Content: cloneMap(tr.Content),
		IsError: tr.IsError,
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
	case []byte:
		return slices.Clone(val)
	default:
		return v
	}
}
