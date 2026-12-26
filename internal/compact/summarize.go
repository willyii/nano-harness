package compact

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/WillYii/nano-harness/internal/provider"
	"github.com/WillYii/nano-harness/internal/store"
)

// DefaultMaxOutputTokens is the default output token cap for LLM summarization.
const DefaultMaxOutputTokens = 2048

// DefaultMaxInputBytes is the default safety cap on the formatted summarizer
// transcript in bytes (~60k tokens) so the summarizer call itself cannot
// overflow the model's context window.
const DefaultMaxInputBytes = 180000

const transcriptTruncatedMarker = "[... earlier transcript truncated to fit summarizer input limit ...]\n\n"

// AutoPruneMinSavingsPercent is the minimum estimated token reduction percentage
// required for --strategy auto to accept Tier 1 tool_prune without escalating to
// Tier 2 llm_summary.
const AutoPruneMinSavingsPercent = 20

const summaryAckText = "Understood. I have the context from the summary above and am ready to continue."

const summarizeSystemPrompt = `You are a conversation compactor. Produce a concise, factual handoff summary of the conversation transcript so another assistant can continue seamlessly.

Rules:
- Do not answer the user or continue the conversation.
- Preserve exact file paths, identifiers, decisions, constraints, and error messages.
- If a [Previous Summary] is provided, fold it with the new turns into a single updated summary without losing still-relevant details.
- Use exactly these four markdown sections:

## User Goal & Requirements
## Key Decisions & Findings
## Files & Artifacts Touched
## Current State & Open Next Steps`

// SummarizeOptions configures Tier 2 LLM-driven structured summarization.
type SummarizeOptions struct {
	Model            string // optional summarizer model override
	KeepTurns        int    // recent turns kept verbatim (default: DefaultKeepTurns)
	ThroughMessageID int64  // optional explicit cut boundary ID (overrides KeepTurns when > 0)
	MaxToolBytes     int    // prune huge tool outputs before sending to summarizer (default: DefaultMaxToolBytes)
	MaxOutputTokens  int    // cap summary size (default: DefaultMaxOutputTokens)
	MaxInputBytes    int    // cap formatted summarizer transcript bytes (default: DefaultMaxInputBytes)
}

// SummarizeResult describes the outcome of Summarize.
type SummarizeResult struct {
	ThroughMessageID   int64
	ParentCompactionID int64
	SummaryText        string
	Model              string
	TokensBefore       int
	TokensAfter        int
}

// SummarizePlan describes the offline pre-computed inputs for Summarize (and CLI --dry-run).
// ThroughMessageID == 0 indicates there is nothing new to summarize.
type SummarizePlan struct {
	ThroughMessageID     int64
	ParentCompactionID   int64
	MessageCount         int
	TokensBefore         int
	EstimatedInputTokens int
	TranscriptMessage    provider.Message
	TailMessages         []provider.Message
}

// FormatSummaryMessage constructs the synthetic RoleUser message wrapping a
// persisted llm_summary checkpoint.
func FormatSummaryMessage(throughMessageID int64, summaryText string) provider.Message {
	return provider.NewTextMessage(
		provider.RoleUser,
		fmt.Sprintf("[Conversation summary through message #%d]\n\n%s", throughMessageID, strings.TrimSpace(summaryText)),
	)
}

// SummaryAckMessage returns the minimal synthetic RoleAssistant acknowledgment
// inserted between a summary and a tail starting with RoleUser/RoleTool (or an
// empty tail) to preserve Gemini user/model role alternation.
func SummaryAckMessage() provider.Message {
	return provider.NewTextMessage(provider.RoleAssistant, summaryAckText)
}

// ProjectLLMSummary builds the model-ready message slice for an llm_summary
// compaction checkpoint:
//   - [Summary(RoleUser), Tail...] when Tail starts with RoleAssistant
//   - [Summary(RoleUser), SummaryAck(RoleAssistant), Tail...] when Tail is empty
//     or starts with RoleUser/RoleTool
//
// All tail messages are deep-copied verbatim with PartThought and
// ThoughtSignature preserved.
func ProjectLLMSummary(throughMessageID int64, summaryText string, tail []provider.Message) []provider.Message {
	needsAck := len(tail) == 0 || tail[0].Role != provider.RoleAssistant
	capLen := 1 + len(tail)
	if needsAck {
		capLen++
	}
	out := make([]provider.Message, 0, capLen)
	out = append(out, FormatSummaryMessage(throughMessageID, summaryText))
	if needsAck {
		out = append(out, SummaryAckMessage())
	}
	for _, m := range tail {
		out = append(out, cloneMessage(m))
	}
	return out
}

// PlanSummarize computes the cut boundary, O(delta) message slice, pre-pruned
// single-message transcript, and token estimates without invoking any LLM.
func PlanSummarize(messages []store.StoredMessage, prev *store.Compaction, opts SummarizeOptions) (SummarizePlan, error) {
	keepTurns := opts.KeepTurns
	if keepTurns < 0 {
		keepTurns = DefaultKeepTurns
	}
	maxToolBytes := opts.MaxToolBytes
	if maxToolBytes <= 0 {
		maxToolBytes = DefaultMaxToolBytes
	}
	maxInputBytes := opts.MaxInputBytes
	if maxInputBytes <= 0 {
		maxInputBytes = DefaultMaxInputBytes
	}

	tokensBefore, err := estimateActiveContextTokens(messages, prev)
	if err != nil {
		return SummarizePlan{}, err
	}

	var parentID int64
	if prev != nil {
		parentID = prev.ID
	}

	var (
		cutID int64
		ok    bool
	)
	if opts.ThroughMessageID > 0 {
		cutID = opts.ThroughMessageID
		ok = true
	} else {
		cutID, ok = FindCutBoundary(messages, keepTurns)
	}
	if !ok {
		return SummarizePlan{
			ParentCompactionID: parentID,
			TokensBefore:       tokensBefore,
		}, nil
	}

	cutIdx := -1
	for i, m := range messages {
		if m.ID == cutID {
			cutIdx = i
			break
		}
	}
	if cutIdx < 0 {
		return SummarizePlan{
			ParentCompactionID: parentID,
			TokensBefore:       tokensBefore,
		}, nil
	}

	var (
		toSummarize []store.StoredMessage
		prevSummary string
	)

	if prev != nil && prev.Strategy == store.CompactionStrategyLLMSummary {
		prevIdx := -1
		for i, m := range messages {
			if m.ID == prev.ThroughMessageID {
				prevIdx = i
				break
			}
		}
		if cutID <= prev.ThroughMessageID || (prevIdx >= 0 && cutIdx <= prevIdx) {
			return SummarizePlan{
				ParentCompactionID: prev.ID,
				TokensBefore:       tokensBefore,
			}, nil
		}
		if prevIdx >= 0 {
			toSummarize = messages[prevIdx+1 : cutIdx+1]
		} else {
			for _, m := range messages[:cutIdx+1] {
				if m.ID > prev.ThroughMessageID {
					toSummarize = append(toSummarize, m)
				}
			}
		}
		if len(toSummarize) == 0 {
			return SummarizePlan{
				ParentCompactionID: prev.ID,
				TokensBefore:       tokensBefore,
			}, nil
		}
		prevSummary = strings.TrimSpace(prev.SummaryText)
	} else {
		toSummarize = messages[:cutIdx+1]
	}

	prePruned := make([]provider.Message, len(toSummarize))
	for i, m := range toSummarize {
		pruned, _ := PruneMessage(m.Message, maxToolBytes)
		prePruned[i] = pruned
	}

	transcriptMsg := formatTranscriptMessage(prevSummary, prePruned, maxInputBytes)
	tail := cloneStoredMessages(messages[cutIdx+1:])

	return SummarizePlan{
		ThroughMessageID:     cutID,
		ParentCompactionID:   parentID,
		MessageCount:         len(toSummarize),
		TokensBefore:         tokensBefore,
		EstimatedInputTokens: EstimateMessageTokens(transcriptMsg),
		TranscriptMessage:    transcriptMsg,
		TailMessages:         tail,
	}, nil
}

// Summarize condenses messages up to a safe cut boundary into a structured handoff summary.
// If prev is non-nil and is an llm_summary, Summarize folds prev.SummaryText + messages after
// prev.ThroughMessageID up to the new cut boundary (O(delta)).
// When there is nothing new to summarize, ThroughMessageID is 0 and no LLM call is made.
func Summarize(
	ctx context.Context,
	p provider.Provider,
	messages []store.StoredMessage,
	prev *store.Compaction,
	opts SummarizeOptions,
) (SummarizeResult, error) {
	if p == nil {
		return SummarizeResult{}, errors.New("compact: provider must not be nil")
	}

	plan, err := PlanSummarize(messages, prev, opts)
	if err != nil {
		return SummarizeResult{}, err
	}
	if plan.ThroughMessageID == 0 {
		return SummarizeResult{
			ParentCompactionID: plan.ParentCompactionID,
			TokensBefore:       plan.TokensBefore,
			TokensAfter:        plan.TokensBefore,
		}, nil
	}

	maxOutputTokens := opts.MaxOutputTokens
	if maxOutputTokens <= 0 {
		maxOutputTokens = DefaultMaxOutputTokens
	}

	modelOverride := strings.TrimSpace(opts.Model)
	req := provider.Request{
		Model:        modelOverride,
		SystemPrompt: summarizeSystemPrompt,
		Messages:     []provider.Message{plan.TranscriptMessage},
		Tools:        nil,
		MaxTokens:    int32(maxOutputTokens),
	}

	resp, err := p.Generate(ctx, req)
	if err != nil {
		return SummarizeResult{}, fmt.Errorf("compact: generate summary: %w", err)
	}

	summaryText := strings.TrimSpace(resp.Message.Text())
	if summaryText == "" {
		return SummarizeResult{}, errors.New("compact: summarizer returned empty summary")
	}

	model := strings.TrimSpace(resp.Model)
	if model == "" {
		model = modelOverride
	}

	projected := ProjectLLMSummary(plan.ThroughMessageID, summaryText, plan.TailMessages)
	tokensAfter := EstimateMessagesTokens(projected)

	return SummarizeResult{
		ThroughMessageID:   plan.ThroughMessageID,
		ParentCompactionID: plan.ParentCompactionID,
		SummaryText:        summaryText,
		Model:              model,
		TokensBefore:       plan.TokensBefore,
		TokensAfter:        tokensAfter,
	}, nil
}

func estimateActiveContextTokens(messages []store.StoredMessage, prev *store.Compaction) (int, error) {
	if prev == nil {
		return EstimateStoredMessagesTokens(messages), nil
	}
	switch prev.Strategy {
	case store.CompactionStrategyToolPrune:
		meta, err := DecodeToolPruneMetadata(prev.MetadataJSON)
		if err != nil {
			return 0, err
		}
		projected, _ := ApplyToolPrune(messages, prev.ThroughMessageID, meta.MaxToolBytes)
		return EstimateMessagesTokens(projected), nil
	case store.CompactionStrategyLLMSummary:
		throughIdx := -1
		for i, m := range messages {
			if m.ID == prev.ThroughMessageID {
				throughIdx = i
				break
			}
		}
		if throughIdx < 0 {
			return EstimateStoredMessagesTokens(messages), nil
		}
		tail := cloneStoredMessages(messages[throughIdx+1:])
		projected := ProjectLLMSummary(prev.ThroughMessageID, prev.SummaryText, tail)
		return EstimateMessagesTokens(projected), nil
	default:
		return EstimateStoredMessagesTokens(messages), nil
	}
}

func formatTranscriptMessage(prevSummary string, msgs []provider.Message, maxInputBytes int) provider.Message {
	var header string
	if prevSummary != "" {
		header = "[Previous Summary]\n" + prevSummary + "\n\n"
	}

	blocks := make([]string, 0, len(msgs))
	for _, msg := range msgs {
		var b strings.Builder
		switch msg.Role {
		case provider.RoleUser:
			if text := strings.TrimSpace(msg.Text()); text != "" {
				b.WriteString("[User]\n")
				b.WriteString(text)
				b.WriteString("\n\n")
			}
		case provider.RoleAssistant:
			if text := strings.TrimSpace(msg.Text()); text != "" {
				b.WriteString("[Assistant]\n")
				b.WriteString(text)
				b.WriteString("\n\n")
			}
			for _, part := range msg.Parts {
				if part.Kind == provider.PartToolCall && part.ToolCall != nil {
					argsJSON := "{}"
					if len(part.ToolCall.Args) > 0 {
						if raw, err := json.Marshal(part.ToolCall.Args); err == nil {
							argsJSON = string(raw)
						}
					}
					b.WriteString("[ToolCall] ")
					b.WriteString(part.ToolCall.Name)
					b.WriteString("(")
					b.WriteString(argsJSON)
					b.WriteString(")\n\n")
				}
			}
		case provider.RoleTool:
			for _, part := range msg.Parts {
				if part.Kind == provider.PartToolResult && part.ToolResult != nil {
					contentJSON := "{}"
					if len(part.ToolResult.Content) > 0 {
						if raw, err := json.Marshal(part.ToolResult.Content); err == nil {
							contentJSON = string(raw)
						}
					}
					b.WriteString("[ToolResult] ")
					b.WriteString(part.ToolResult.Name)
					if part.ToolResult.IsError {
						b.WriteString(" (error)")
					}
					b.WriteString(": ")
					b.WriteString(contentJSON)
					b.WriteString("\n\n")
				}
			}
		}
		if b.Len() > 0 {
			blocks = append(blocks, b.String())
		}
	}

	totalLen := len(header)
	for _, blk := range blocks {
		totalLen += len(blk)
	}

	if maxInputBytes <= 0 || totalLen <= maxInputBytes {
		var b strings.Builder
		b.Grow(totalLen)
		b.WriteString(header)
		for _, blk := range blocks {
			b.WriteString(blk)
		}
		return provider.NewTextMessage(provider.RoleUser, strings.TrimSpace(b.String()))
	}

	// Cap transcript to maxInputBytes while preserving [Previous Summary] and newest delta.
	if header != "" && len(header) > maxInputBytes/2 {
		budget := maxInputBytes / 2
		header = truncatePrefixUTF8(header, budget)
		if !strings.HasSuffix(header, "\n\n") {
			header += "\n\n"
		}
	}

	remaining := maxInputBytes - len(header) - len(transcriptTruncatedMarker)
	if remaining < 0 {
		remaining = 0
	}

	var kept []string
	for i := len(blocks) - 1; i >= 0 && remaining > 0; i-- {
		blk := blocks[i]
		if len(blk) <= remaining {
			kept = append(kept, blk)
			remaining -= len(blk)
			continue
		}
		if len(kept) == 0 {
			// Even the newest block exceeds remaining budget; keep its UTF-8-safe tail.
			tail := truncateSuffixUTF8(blk, remaining)
			if tail != "" {
				kept = append(kept, tail)
			}
		}
		break
	}

	var b strings.Builder
	b.Grow(maxInputBytes)
	b.WriteString(header)
	b.WriteString(transcriptTruncatedMarker)
	for i := len(kept) - 1; i >= 0; i-- {
		b.WriteString(kept[i])
	}
	return provider.NewTextMessage(provider.RoleUser, strings.TrimSpace(b.String()))
}

func truncatePrefixUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) == 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	end := maxBytes
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	return s[:end]
}

func truncateSuffixUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) == 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	start := len(s) - maxBytes
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return s[start:]
}
