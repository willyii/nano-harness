package compact

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/WillYii/nano-harness/internal/provider"
	"github.com/WillYii/nano-harness/internal/store"
)

// DefaultMaxToolBytes is the default serialized byte threshold above which
// PartToolResult.Content payloads before the cut boundary are replaced with a
// structured stub.
const DefaultMaxToolBytes = 2048

const prunedToolNote = "Tool output pruned during compaction; raw output preserved in session history."

// ToolPruneMetadata is persisted in compactions.metadata_json for the
// tool_prune strategy so LoadActiveContext and ListEvents reproduce the exact
// pruned context deterministically.
type ToolPruneMetadata struct {
	MaxToolBytes int `json:"max_tool_bytes"`
}

// EncodeToolPruneMetadata serializes ToolPruneMetadata to JSON.
func EncodeToolPruneMetadata(maxToolBytes int) (string, error) {
	if maxToolBytes <= 0 {
		return "", fmt.Errorf("compact: max_tool_bytes must be > 0, got %d", maxToolBytes)
	}
	b, err := json.Marshal(ToolPruneMetadata{MaxToolBytes: maxToolBytes})
	if err != nil {
		return "", fmt.Errorf("compact: encode tool_prune metadata: %w", err)
	}
	return string(b), nil
}

// DecodeToolPruneMetadata parses ToolPruneMetadata from compactions.metadata_json.
// An empty or "{}" payload defaults to DefaultMaxToolBytes.
func DecodeToolPruneMetadata(metadataJSON string) (ToolPruneMetadata, error) {
	trimmed := strings.TrimSpace(metadataJSON)
	if trimmed == "" || trimmed == "{}" {
		return ToolPruneMetadata{MaxToolBytes: DefaultMaxToolBytes}, nil
	}
	var meta ToolPruneMetadata
	if err := json.Unmarshal([]byte(trimmed), &meta); err != nil {
		return ToolPruneMetadata{}, fmt.Errorf("compact: decode tool_prune metadata: %w", err)
	}
	if meta.MaxToolBytes <= 0 {
		return ToolPruneMetadata{}, fmt.Errorf("compact: invalid max_tool_bytes %d in metadata", meta.MaxToolBytes)
	}
	return meta, nil
}

// PruneOptions configures deterministic Tier 1 tool-output pruning.
type PruneOptions struct {
	KeepTurns    int // number of recent user turns to protect; negative uses DefaultKeepTurns
	MaxToolBytes int // max serialized bytes for PartToolResult.Content; <= 0 uses DefaultMaxToolBytes
}

// PruneResult describes the outcome of PruneToolOutputs.
type PruneResult struct {
	Messages         []provider.Message
	ThroughMessageID int64
	PrunedCount      int
	TokensBefore     int
	TokensAfter      int
	MaxToolBytes     int
	MetadataJSON     string
}

// PruneToolOutputs computes a deterministic Tier 1 tool-output pruning plan
// over the active raw messages. If no safe cut boundary exists or no tool
// outputs exceed MaxToolBytes, PrunedCount and ThroughMessageID are 0.
func PruneToolOutputs(messages []store.StoredMessage, opts PruneOptions) (PruneResult, error) {
	keepTurns := opts.KeepTurns
	if keepTurns < 0 {
		keepTurns = DefaultKeepTurns
	}
	maxToolBytes := opts.MaxToolBytes
	if maxToolBytes <= 0 {
		maxToolBytes = DefaultMaxToolBytes
	}

	tokensBefore := EstimateStoredMessagesTokens(messages)
	throughID, ok := FindCutBoundary(messages, keepTurns)
	if !ok {
		return PruneResult{
			Messages:     cloneStoredMessages(messages),
			TokensBefore: tokensBefore,
			TokensAfter:  tokensBefore,
			MaxToolBytes: maxToolBytes,
		}, nil
	}

	projected, prunedCount := ApplyToolPrune(messages, throughID, maxToolBytes)
	if prunedCount == 0 {
		return PruneResult{
			Messages:     projected,
			TokensBefore: tokensBefore,
			TokensAfter:  tokensBefore,
			MaxToolBytes: maxToolBytes,
		}, nil
	}

	metaJSON, err := EncodeToolPruneMetadata(maxToolBytes)
	if err != nil {
		return PruneResult{}, err
	}

	tokensAfter := EstimateMessagesTokens(projected)
	return PruneResult{
		Messages:         projected,
		ThroughMessageID: throughID,
		PrunedCount:      prunedCount,
		TokensBefore:     tokensBefore,
		TokensAfter:      tokensAfter,
		MaxToolBytes:     maxToolBytes,
		MetadataJSON:     metaJSON,
	}, nil
}

// ApplyToolPrune deterministically replaces oversized PartToolResult.Content
// payloads on all messages at or before throughMessageID, returning a deep-copied
// slice of provider.Message and the number of pruned tool results.
// Messages after throughMessageID are cloned verbatim.
func ApplyToolPrune(messages []store.StoredMessage, throughMessageID int64, maxToolBytes int) ([]provider.Message, int) {
	if maxToolBytes <= 0 {
		maxToolBytes = DefaultMaxToolBytes
	}
	throughIdx := -1
	for i, m := range messages {
		if m.ID == throughMessageID {
			throughIdx = i
			break
		}
	}

	out := make([]provider.Message, len(messages))
	prunedTotal := 0
	for i, m := range messages {
		if throughIdx >= 0 && i <= throughIdx {
			prunedMsg, count := PruneMessage(m.Message, maxToolBytes)
			out[i] = prunedMsg
			prunedTotal += count
		} else {
			out[i] = cloneMessage(m.Message)
		}
	}
	return out, prunedTotal
}

// PruneMessage returns a deep copy of msg with any PartToolResult whose
// serialized Content exceeds maxToolBytes replaced with a structured stub.
// CallID, Name, IsError, and all non-tool-result parts (including PartThought
// and ThoughtSignature) are preserved verbatim.
func PruneMessage(msg provider.Message, maxToolBytes int) (provider.Message, int) {
	if maxToolBytes <= 0 {
		maxToolBytes = DefaultMaxToolBytes
	}
	out := provider.Message{
		Role:  msg.Role,
		Parts: make([]provider.Part, len(msg.Parts)),
	}
	prunedCount := 0
	for i, part := range msg.Parts {
		cp := clonePart(part)
		if cp.Kind == provider.PartToolResult && cp.ToolResult != nil && cp.ToolResult.Content != nil {
			raw, err := json.Marshal(cp.ToolResult.Content)
			if err == nil && len(raw) > maxToolBytes {
				cp.ToolResult.Content = map[string]any{
					"pruned":         true,
					"tool":           cp.ToolResult.Name,
					"original_bytes": len(raw),
					"note":           prunedToolNote,
				}
				prunedCount++
			}
		}
		out.Parts[i] = cp
	}
	return out, prunedCount
}

func cloneStoredMessages(messages []store.StoredMessage) []provider.Message {
	out := make([]provider.Message, len(messages))
	for i, m := range messages {
		out[i] = cloneMessage(m.Message)
	}
	return out
}

func cloneMessage(msg provider.Message) provider.Message {
	out := provider.Message{
		Role:  msg.Role,
		Parts: make([]provider.Part, len(msg.Parts)),
	}
	for i, p := range msg.Parts {
		out.Parts[i] = clonePart(p)
	}
	return out
}

func clonePart(p provider.Part) provider.Part {
	cp := p
	if p.ThoughtSignature != nil {
		cp.ThoughtSignature = append([]byte(nil), p.ThoughtSignature...)
	}
	if p.ToolCall != nil {
		tc := *p.ToolCall
		if p.ToolCall.Args != nil {
			tc.Args = cloneMap(p.ToolCall.Args)
		}
		cp.ToolCall = &tc
	}
	if p.ToolResult != nil {
		tr := *p.ToolResult
		if p.ToolResult.Content != nil {
			tr.Content = cloneMap(p.ToolResult.Content)
		}
		cp.ToolResult = &tr
	}
	return cp
}

func cloneMap(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	b, err := json.Marshal(m)
	if err != nil {
		cp := make(map[string]any, len(m))
		for k, v := range m {
			cp[k] = v
		}
		return cp
	}
	var cp map[string]any
	if err := json.Unmarshal(b, &cp); err != nil {
		cp = make(map[string]any, len(m))
		for k, v := range m {
			cp[k] = v
		}
	}
	return cp
}
