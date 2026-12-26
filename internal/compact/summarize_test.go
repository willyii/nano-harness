package compact

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/WillYii/nano-harness/internal/provider"
	"github.com/WillYii/nano-harness/internal/store"
)

type mockSummarizeProvider struct {
	reqs []provider.Request
	resp provider.Response
	err  error
}

func (m *mockSummarizeProvider) Generate(_ context.Context, req provider.Request) (provider.Response, error) {
	m.reqs = append(m.reqs, req)
	if m.err != nil {
		return provider.Response{}, m.err
	}
	return m.resp, nil
}

func TestProjectLLMSummaryRoleAlternationAndSignatures(t *testing.T) {
	sig := []byte{0xde, 0xad, 0xbe, 0xef}

	t.Run("tail starts with RoleUser inserts SummaryAck", func(t *testing.T) {
		tail := []provider.Message{
			provider.NewTextMessage(provider.RoleUser, "recent question"),
			{
				Role: provider.RoleAssistant,
				Parts: []provider.Part{
					{Kind: provider.PartThought, Text: "thinking", ThoughtSignature: sig},
					{Kind: provider.PartText, Text: "recent answer"},
				},
			},
		}
		got := ProjectLLMSummary(42, "Summary body", tail)
		if len(got) != 4 {
			t.Fatalf("len(got) = %d, want 4", len(got))
		}
		if got[0].Role != provider.RoleUser || !strings.Contains(got[0].Text(), "#42") || !strings.Contains(got[0].Text(), "Summary body") {
			t.Errorf("unexpected summary msg: %+v", got[0])
		}
		if got[1].Role != provider.RoleAssistant || got[1].Text() != SummaryAckMessage().Text() {
			t.Errorf("expected SummaryAck at index 1, got %+v", got[1])
		}
		if got[2].Role != provider.RoleUser || got[2].Text() != "recent question" {
			t.Errorf("unexpected tail[0]: %+v", got[2])
		}
		if !bytes.Equal(got[3].Parts[0].ThoughtSignature, sig) {
			t.Errorf("ThoughtSignature not preserved in tail")
		}
		// Mutating projected tail must not mutate input.
		got[3].Parts[0].ThoughtSignature[0] = 0x00
		if sig[0] != 0xde {
			t.Errorf("ProjectLLMSummary did not deep-copy ThoughtSignature")
		}
	})

	t.Run("tail starts with RoleAssistant omits SummaryAck", func(t *testing.T) {
		tail := []provider.Message{
			{
				Role: provider.RoleAssistant,
				Parts: []provider.Part{
					{Kind: provider.PartThought, Text: "thought", ThoughtSignature: sig},
					{Kind: provider.PartText, Text: "assistant continuation"},
				},
			},
			provider.NewTextMessage(provider.RoleUser, "next user"),
		}
		got := ProjectLLMSummary(10, "Summary body", tail)
		if len(got) != 3 {
			t.Fatalf("len(got) = %d, want 3", len(got))
		}
		if got[0].Role != provider.RoleUser {
			t.Errorf("got[0].Role = %q, want user", got[0].Role)
		}
		if got[1].Role != provider.RoleAssistant || got[1].Text() != "assistant continuation" {
			t.Errorf("expected direct RoleAssistant tail at index 1, got %+v", got[1])
		}
		if !bytes.Equal(got[1].Parts[0].ThoughtSignature, sig) {
			t.Errorf("ThoughtSignature not preserved")
		}
	})

	t.Run("empty tail appends SummaryAck for next user prompt safety", func(t *testing.T) {
		got := ProjectLLMSummary(7, "All summarized", nil)
		if len(got) != 2 {
			t.Fatalf("len(got) = %d, want 2", len(got))
		}
		if got[0].Role != provider.RoleUser || got[1].Role != provider.RoleAssistant {
			t.Errorf("unexpected roles: %q, %q", got[0].Role, got[1].Role)
		}
	})
}

func TestSummarizeInitialPrePruningAndPromptFormat(t *testing.T) {
	largeOutput := strings.Repeat("Z", 4096)
	msgs := []store.StoredMessage{
		{ID: 1, Message: provider.NewTextMessage(provider.RoleUser, "Inspect config.go")},
		{
			ID: 2,
			Message: provider.Message{
				Role: provider.RoleAssistant,
				Parts: []provider.Part{
					{Kind: provider.PartThought, Text: "secret internal thought"},
					{Kind: provider.PartToolCall, ToolCall: &provider.ToolCall{ID: "c1", Name: "read_file", Args: map[string]any{"path": "config.go"}}},
				},
			},
		},
		{
			ID: 3,
			Message: provider.NewToolResultMessage(provider.ToolResult{
				CallID:  "c1",
				Name:    "read_file",
				Content: map[string]any{"content": largeOutput},
			}),
		},
		{ID: 4, Message: provider.NewTextMessage(provider.RoleAssistant, "Config loads .env")},
		{ID: 5, Message: provider.NewTextMessage(provider.RoleUser, "Now update README")},
		{ID: 6, Message: provider.NewTextMessage(provider.RoleAssistant, "Updated README")},
	}

	mock := &mockSummarizeProvider{
		resp: provider.Response{
			Model:      "gemini-2.5-flash",
			StopReason: provider.StopReasonEndTurn,
			Message: provider.NewTextMessage(provider.RoleAssistant, strings.Join([]string{
				"## User Goal & Requirements",
				"Inspect config.go.",
				"## Key Decisions & Findings",
				"Config loads .env.",
				"## Files & Artifacts Touched",
				"- config.go",
				"## Current State & Open Next Steps",
				"Ready for README update.",
			}, "\n")),
		},
	}

	res, err := Summarize(context.Background(), mock, msgs, nil, SummarizeOptions{
		Model:           "gemini-2.5-flash",
		KeepTurns:       1,
		MaxToolBytes:    256,
		MaxOutputTokens: 1024,
	})
	if err != nil {
		t.Fatalf("Summarize: %v", err)
	}
	if len(mock.reqs) != 1 {
		t.Fatalf("expected 1 LLM call, got %d", len(mock.reqs))
	}

	req := mock.reqs[0]
	if req.Model != "gemini-2.5-flash" {
		t.Errorf("req.Model = %q, want gemini-2.5-flash", req.Model)
	}
	if req.Tools != nil {
		t.Errorf("req.Tools = %v, want nil", req.Tools)
	}
	if req.MaxTokens != 1024 {
		t.Errorf("req.MaxTokens = %d, want 1024", req.MaxTokens)
	}
	if len(req.Messages) != 1 || req.Messages[0].Role != provider.RoleUser {
		t.Fatalf("expected single RoleUser transcript message, got %+v", req.Messages)
	}

	for _, section := range []string{
		"User Goal & Requirements",
		"Key Decisions & Findings",
		"Files & Artifacts Touched",
		"Current State & Open Next Steps",
	} {
		if !strings.Contains(req.SystemPrompt, section) {
			t.Errorf("SystemPrompt missing required section %q", section)
		}
	}

	transcript := req.Messages[0].Text()
	for _, want := range []string{"[User]", "Inspect config.go", "[ToolCall] read_file", "[ToolResult] read_file", `"pruned":true`, "[Assistant]", "Config loads .env"} {
		if !strings.Contains(transcript, want) {
			t.Errorf("transcript missing %q:\n%s", want, transcript)
		}
	}
	if strings.Contains(transcript, largeOutput) {
		t.Errorf("oversized tool output was not pre-pruned before sending to summarizer")
	}
	if strings.Contains(transcript, "Now update README") {
		t.Errorf("protected tail message leaked into summarizer transcript")
	}
	// Verify input msgs slice was not mutated.
	if msgs[2].Message.Parts[0].ToolResult.Content["content"] != largeOutput {
		t.Errorf("Summarize mutated caller's StoredMessage slice")
	}

	if res.ThroughMessageID != 4 {
		t.Errorf("ThroughMessageID = %d, want 4", res.ThroughMessageID)
	}
	if res.ParentCompactionID != 0 {
		t.Errorf("ParentCompactionID = %d, want 0", res.ParentCompactionID)
	}
	if res.Model != "gemini-2.5-flash" {
		t.Errorf("Model = %q, want gemini-2.5-flash", res.Model)
	}
	if res.TokensBefore <= res.TokensAfter {
		t.Errorf("expected TokensAfter (%d) < TokensBefore (%d)", res.TokensAfter, res.TokensBefore)
	}
}

func TestSummarizeStackedODeltaAndToolPruneParent(t *testing.T) {
	msgs := []store.StoredMessage{
		{ID: 1, Message: provider.NewTextMessage(provider.RoleUser, "UNIQUE_TURN_1_TOKEN")},
		{ID: 2, Message: provider.NewTextMessage(provider.RoleAssistant, "Turn 1 reply")},
		{ID: 3, Message: provider.NewTextMessage(provider.RoleUser, "UNIQUE_TURN_2_TOKEN")},
		{ID: 4, Message: provider.NewTextMessage(provider.RoleAssistant, "Turn 2 reply")},
		{ID: 5, Message: provider.NewTextMessage(provider.RoleUser, "UNIQUE_TURN_3_TOKEN")},
		{ID: 6, Message: provider.NewTextMessage(provider.RoleAssistant, "Turn 3 reply")},
	}

	prevLLMSummary := &store.Compaction{
		ID:               11,
		ThroughMessageID: 2,
		Strategy:         store.CompactionStrategyLLMSummary,
		SummaryText:      "PRIOR_SUMMARY_CONTENT_C1",
	}

	mock := &mockSummarizeProvider{
		resp: provider.Response{
			Model:      "gemini-test",
			StopReason: provider.StopReasonEndTurn,
			Message:    provider.NewTextMessage(provider.RoleAssistant, "FOLDED_SUMMARY_C2"),
		},
	}

	res, err := Summarize(context.Background(), mock, msgs, prevLLMSummary, SummarizeOptions{KeepTurns: 1})
	if err != nil {
		t.Fatalf("Summarize stacked: %v", err)
	}
	if res.ThroughMessageID != 4 || res.ParentCompactionID != 11 {
		t.Fatalf("unexpected stacked result: %+v", res)
	}
	transcript := mock.reqs[0].Messages[0].Text()
	if !strings.Contains(transcript, "[Previous Summary]") || !strings.Contains(transcript, "PRIOR_SUMMARY_CONTENT_C1") {
		t.Errorf("stacked transcript missing previous summary:\n%s", transcript)
	}
	if !strings.Contains(transcript, "UNIQUE_TURN_2_TOKEN") {
		t.Errorf("stacked transcript missing delta turn 2:\n%s", transcript)
	}
	if strings.Contains(transcript, "UNIQUE_TURN_1_TOKEN") {
		t.Errorf("stacked transcript re-read turn 1 (violates O(delta)):\n%s", transcript)
	}
	if strings.Contains(transcript, "UNIQUE_TURN_3_TOKEN") {
		t.Errorf("stacked transcript included protected tail turn 3:\n%s", transcript)
	}

	// Stacking on top of a prior tool_prune summarizes from message 1 and sets ParentCompactionID.
	prevPrune := &store.Compaction{
		ID:               7,
		ThroughMessageID: 2,
		Strategy:         store.CompactionStrategyToolPrune,
		MetadataJSON:     `{"max_tool_bytes":2048}`,
	}
	mock2 := &mockSummarizeProvider{
		resp: provider.Response{
			Model:      "gemini-test",
			StopReason: provider.StopReasonEndTurn,
			Message:    provider.NewTextMessage(provider.RoleAssistant, "SUMMARY_OVER_PRUNE"),
		},
	}
	res2, err := Summarize(context.Background(), mock2, msgs, prevPrune, SummarizeOptions{KeepTurns: 1})
	if err != nil {
		t.Fatalf("Summarize over tool_prune: %v", err)
	}
	if res2.ParentCompactionID != 7 || res2.ThroughMessageID != 4 {
		t.Fatalf("unexpected res2: %+v", res2)
	}
	if !strings.Contains(mock2.reqs[0].Messages[0].Text(), "UNIQUE_TURN_1_TOKEN") {
		t.Errorf("summarizing over tool_prune should include turn 1")
	}
}

func TestSummarizeNoOpAndErrorCases(t *testing.T) {
	msgs := []store.StoredMessage{
		{ID: 1, Message: provider.NewTextMessage(provider.RoleUser, "u1")},
		{ID: 2, Message: provider.NewTextMessage(provider.RoleAssistant, "a1")},
		{ID: 3, Message: provider.NewTextMessage(provider.RoleUser, "u2")},
		{ID: 4, Message: provider.NewTextMessage(provider.RoleAssistant, "a2")},
	}

	// 1. No-op when prev llm_summary already covers up to cut boundary -> zero LLM calls.
	mock := &mockSummarizeProvider{
		resp: provider.Response{Message: provider.NewTextMessage(provider.RoleAssistant, "should not be called")},
	}
	prev := &store.Compaction{
		ID:               5,
		ThroughMessageID: 2,
		Strategy:         store.CompactionStrategyLLMSummary,
		SummaryText:      "existing summary",
	}
	res, err := Summarize(context.Background(), mock, msgs, prev, SummarizeOptions{KeepTurns: 1})
	if err != nil {
		t.Fatalf("Summarize no-op: %v", err)
	}
	if res.ThroughMessageID != 0 {
		t.Errorf("ThroughMessageID = %d, want 0 (no-op)", res.ThroughMessageID)
	}
	if len(mock.reqs) != 0 {
		t.Errorf("expected 0 LLM calls on no-op, got %d", len(mock.reqs))
	}

	// 2. Nil provider returns error.
	if _, err := Summarize(context.Background(), nil, msgs, nil, SummarizeOptions{KeepTurns: 1}); err == nil {
		t.Errorf("expected error for nil provider")
	}

	// 3. Provider error propagates.
	errMock := &mockSummarizeProvider{err: errors.New("upstream 503")}
	if _, err := Summarize(context.Background(), errMock, msgs, nil, SummarizeOptions{KeepTurns: 1}); err == nil || !strings.Contains(err.Error(), "upstream 503") {
		t.Errorf("expected upstream error, got %v", err)
	}

	// 4. Empty/whitespace summary response is rejected.
	emptyMock := &mockSummarizeProvider{
		resp: provider.Response{Message: provider.NewTextMessage(provider.RoleAssistant, "   \n\t  ")},
	}
	if _, err := Summarize(context.Background(), emptyMock, msgs, nil, SummarizeOptions{KeepTurns: 1}); err == nil {
		t.Errorf("expected error for empty summary response")
	}
}

func TestTruncateUTF8Helpers(t *testing.T) {
	// Edge cases: <= 0, empty, shorter than max.
	if got := truncatePrefixUTF8("hello", 0); got != "" {
		t.Errorf("truncatePrefixUTF8(_, 0) = %q, want empty", got)
	}
	if got := truncatePrefixUTF8("", 10); got != "" {
		t.Errorf("truncatePrefixUTF8('', 10) = %q, want empty", got)
	}
	if got := truncatePrefixUTF8("hello", 10); got != "hello" {
		t.Errorf("truncatePrefixUTF8('hello', 10) = %q, want 'hello'", got)
	}

	if got := truncateSuffixUTF8("hello", 0); got != "" {
		t.Errorf("truncateSuffixUTF8(_, 0) = %q, want empty", got)
	}
	if got := truncateSuffixUTF8("", 10); got != "" {
		t.Errorf("truncateSuffixUTF8('', 10) = %q, want empty", got)
	}
	if got := truncateSuffixUTF8("hello", 10); got != "hello" {
		t.Errorf("truncateSuffixUTF8('hello', 10) = %q, want 'hello'", got)
	}

	// Multi-byte UTF-8: each CJK char is 3 bytes, emoji is 4 bytes.
	s := "A世界🚀Z" // bytes: 1 + 3 + 3 + 4 + 1 = 12
	// Prefix cap of 5 lands inside '界' (bytes 4..6), must back up to "A世" (4 bytes).
	if got := truncatePrefixUTF8(s, 5); got != "A世" {
		t.Errorf("truncatePrefixUTF8(%q, 5) = %q, want %q", s, got, "A世")
	}
	// Prefix cap of 9 lands inside '🚀' (bytes 7..10), must back up to "A世界" (7 bytes).
	if got := truncatePrefixUTF8(s, 9); got != "A世界" {
		t.Errorf("truncatePrefixUTF8(%q, 9) = %q, want %q", s, got, "A世界")
	}
	// Suffix cap of 3 lands inside '🚀' (bytes 7..10), must advance to "Z" (1 byte).
	if got := truncateSuffixUTF8(s, 3); got != "Z" {
		t.Errorf("truncateSuffixUTF8(%q, 3) = %q, want %q", s, got, "Z")
	}
	// Suffix cap of 6 lands inside '界' (bytes 4..6), must advance to "🚀Z" (5 bytes).
	if got := truncateSuffixUTF8(s, 6); got != "🚀Z" {
		t.Errorf("truncateSuffixUTF8(%q, 6) = %q, want %q", s, got, "🚀Z")
	}
}

func TestSummarizeTranscriptCapOversizedHeaderAndSingleBlock(t *testing.T) {
	// Previous summary > maxInputBytes/2 triggers truncatePrefixUTF8.
	// Single newest block > remaining budget triggers truncateSuffixUTF8.
	// Also includes a RoleTool with IsError: true.
	prevSummary := strings.Repeat("旧摘要内容-", 60)
	msgs := []provider.Message{
		provider.NewToolResultMessage(provider.ToolResult{
			CallID:  "c1",
			Name:    "bash",
			IsError: true,
			Content: map[string]any{"stderr": strings.Repeat("错误日志🚀", 80)},
		}),
	}

	const maxBytes = 240
	out := formatTranscriptMessage(prevSummary, msgs, maxBytes)
	text := out.Text()
	if !strings.Contains(text, "[Previous Summary]") {
		t.Errorf("missing [Previous Summary] header: %q", text)
	}
	if !strings.Contains(text, "truncated") {
		t.Errorf("missing truncation marker: %q", text)
	}
	if len(text) > maxBytes+2 { // +2 allows for "\n\n" suffix after header truncation
		t.Errorf("transcript length %d exceeded cap %d", len(text), maxBytes)
	}

	// Verify (error) marker appears when not truncated.
	untruncated := formatTranscriptMessage("", msgs, 10000).Text()
	if !strings.Contains(untruncated, "[ToolResult] bash (error):") {
		t.Errorf("expected error tool result marker, got %q", untruncated)
	}
}

func TestPlanSummarizeAndSummarizeEdgeCases(t *testing.T) {
	msgs := []store.StoredMessage{
		{ID: 10, Message: provider.NewTextMessage(provider.RoleUser, "u1")},
		{ID: 20, Message: provider.NewTextMessage(provider.RoleAssistant, "a1")},
		{ID: 30, Message: provider.NewTextMessage(provider.RoleUser, "u2")},
		{ID: 40, Message: provider.NewTextMessage(provider.RoleAssistant, "a2")},
	}

	t.Run("invalid prev tool_prune metadata returns error", func(t *testing.T) {
		prev := &store.Compaction{
			ID:               1,
			ThroughMessageID: 20,
			Strategy:         store.CompactionStrategyToolPrune,
			MetadataJSON:     `not-valid-json`,
		}
		if _, err := PlanSummarize(msgs, prev, SummarizeOptions{KeepTurns: 1}); err == nil {
			t.Fatal("expected error for invalid tool_prune metadata")
		}
		mock := &mockSummarizeProvider{}
		if _, err := Summarize(context.Background(), mock, msgs, prev, SummarizeOptions{KeepTurns: 1}); err == nil {
			t.Fatal("expected Summarize to propagate PlanSummarize error")
		}
	})

	t.Run("explicit ThroughMessageID not found yields no-op plan", func(t *testing.T) {
		plan, err := PlanSummarize(msgs, nil, SummarizeOptions{ThroughMessageID: 999, KeepTurns: -1})
		if err != nil {
			t.Fatalf("PlanSummarize: %v", err)
		}
		if plan.ThroughMessageID != 0 {
			t.Errorf("ThroughMessageID = %d, want 0", plan.ThroughMessageID)
		}
	})

	t.Run("prev llm_summary with missing ThroughMessageID falls back to ID > scan", func(t *testing.T) {
		prev := &store.Compaction{
			ID:               2,
			ThroughMessageID: 15, // between ID 10 and ID 20, not an exact match in msgs
			Strategy:         store.CompactionStrategyLLMSummary,
			SummaryText:      "prior summary",
		}
		plan, err := PlanSummarize(msgs, prev, SummarizeOptions{ThroughMessageID: 30})
		if err != nil {
			t.Fatalf("PlanSummarize: %v", err)
		}
		if plan.ThroughMessageID != 30 || plan.MessageCount != 2 {
			t.Fatalf("got ThroughMessageID=%d MessageCount=%d, want (30, 2)", plan.ThroughMessageID, plan.MessageCount)
		}
		if !strings.Contains(plan.TranscriptMessage.Text(), "a1") || strings.Contains(plan.TranscriptMessage.Text(), "u1") {
			t.Errorf("unexpected delta transcript: %q", plan.TranscriptMessage.Text())
		}
	})

	t.Run("unknown prev strategy estimates raw tokens and resp empty model falls back to opts.Model", func(t *testing.T) {
		prev := &store.Compaction{
			ID:               3,
			ThroughMessageID: 20,
			Strategy:         "custom_unknown",
		}
		mock := &mockSummarizeProvider{
			resp: provider.Response{
				Model:   "", // empty -> should fall back to opts.Model
				Message: provider.NewTextMessage(provider.RoleAssistant, "summary"),
			},
		}
		res, err := Summarize(context.Background(), mock, msgs, prev, SummarizeOptions{
			Model:     "fallback-model",
			KeepTurns: 1,
		})
		if err != nil {
			t.Fatalf("Summarize: %v", err)
		}
		if res.Model != "fallback-model" {
			t.Errorf("res.Model = %q, want fallback-model", res.Model)
		}
	})
}
