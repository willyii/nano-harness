package compact

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/WillYii/nano-harness/internal/loop"
	"github.com/WillYii/nano-harness/internal/provider"
	"github.com/WillYii/nano-harness/internal/store"
)

type fakeSummaryProvider struct {
	calls int
	reqs  []provider.Request
	fn    func(ctx context.Context, req provider.Request) (provider.Response, error)
}

func (f *fakeSummaryProvider) Generate(ctx context.Context, req provider.Request) (provider.Response, error) {
	f.calls++
	f.reqs = append(f.reqs, req)
	return f.fn(ctx, req)
}

func makeToolStep(stepNum int, payload string) (provider.Message, provider.Message) {
	callID := fmt.Sprintf("call-%d", stepNum)
	asst := provider.Message{
		Role: provider.RoleAssistant,
		Parts: []provider.Part{
			{
				Kind:             provider.PartThought,
				Text:             fmt.Sprintf("thinking step %d", stepNum),
				ThoughtSignature: []byte(fmt.Sprintf("sig-%d", stepNum)),
			},
			{
				Kind: provider.PartToolCall,
				ToolCall: &provider.ToolCall{
					ID:   callID,
					Name: "read_file",
					Args: map[string]any{"path": fmt.Sprintf("file-%d.txt", stepNum)},
				},
			},
		},
	}
	tool := provider.NewToolResultMessage(provider.ToolResult{
		CallID:  callID,
		Name:    "read_file",
		Content: map[string]any{"content": payload},
	})
	return asst, tool
}

func toStored(msgs []provider.Message) []store.StoredMessage {
	out := make([]store.StoredMessage, len(msgs))
	for i, m := range msgs {
		out[i] = store.StoredMessage{
			ID:      int64(i + 1),
			Seq:     i + 1,
			Message: m,
		}
	}
	return out
}

func TestFindIntraTurnCutBoundary(t *testing.T) {
	a1, t1 := makeToolStep(1, "out-1")
	a2, t2 := makeToolStep(2, "out-2")
	a3, t3 := makeToolStep(3, "out-3")
	a4, t4 := makeToolStep(4, "out-4")

	msgs := toStored([]provider.Message{
		provider.NewTextMessage(provider.RoleUser, "inspect repo"), // ID 1
		a1, t1, // IDs 2, 3
		a2, t2, // IDs 4, 5
		a3, t3, // IDs 6, 7
		a4, t4, // IDs 8, 9
	})

	// Standard turn boundary cannot cut a single-turn conversation with keepTurns=4.
	if _, ok := FindCutBoundary(msgs, 4); ok {
		t.Fatal("expected FindCutBoundary(keepTurns=4) to return false on single-turn conversation")
	}

	// Intra-turn keepRecentSteps=2 keeps steps 3 & 4 (IDs 6..9), cuts at ID 5 (t2).
	cutID2, ok := FindIntraTurnCutBoundary(msgs, 2)
	if !ok || cutID2 != 5 {
		t.Fatalf("FindIntraTurnCutBoundary(2) = (%d, %v), want (5, true)", cutID2, ok)
	}

	// Intra-turn keepRecentSteps=1 keeps step 4 (IDs 8..9), cuts at ID 7 (t3).
	cutID1, ok := FindIntraTurnCutBoundary(msgs, 1)
	if !ok || cutID1 != 7 {
		t.Fatalf("FindIntraTurnCutBoundary(1) = (%d, %v), want (7, true)", cutID1, ok)
	}

	// Verify tail starts with RoleAssistant (never RoleTool) and prefix does not end on ToolCall.
	if msgs[cutID2].Message.Role != provider.RoleAssistant {
		t.Errorf("tail[0].Role for keep=2 is %s, want assistant", msgs[cutID2].Message.Role)
	}
	if msgs[cutID1].Message.Role != provider.RoleAssistant {
		t.Errorf("tail[0].Role for keep=1 is %s, want assistant", msgs[cutID1].Message.Role)
	}
}

func TestSummarizeTranscriptInputCap(t *testing.T) {
	msgs := []store.StoredMessage{
		{ID: 1, Message: provider.NewTextMessage(provider.RoleUser, strings.Repeat("old-context-", 200))},
		{ID: 2, Message: provider.NewTextMessage(provider.RoleAssistant, strings.Repeat("middle-世界-", 200))},
		{ID: 3, Message: provider.NewTextMessage(provider.RoleUser, "newest-critical-detail")},
		{ID: 4, Message: provider.NewTextMessage(provider.RoleAssistant, "recent-reply")},
		{ID: 5, Message: provider.NewTextMessage(provider.RoleUser, "tail-turn")},
	}
	prev := &store.Compaction{
		ID:               10,
		ThroughMessageID: 1,
		Strategy:         store.CompactionStrategyLLMSummary,
		SummaryText:      "## User Goal & Requirements\nPreserve this previous summary.",
	}

	const maxBytes = 400
	plan, err := PlanSummarize(msgs, prev, SummarizeOptions{
		ThroughMessageID: 4,
		MaxInputBytes:    maxBytes,
	})
	if err != nil {
		t.Fatalf("PlanSummarize: %v", err)
	}
	text := plan.TranscriptMessage.Text()
	if len(text) > maxBytes {
		t.Errorf("transcript len = %d, want <= %d", len(text), maxBytes)
	}
	if !utf8.ValidString(text) {
		t.Errorf("truncated transcript is not valid UTF-8")
	}
	if !strings.Contains(text, "[Previous Summary]") || !strings.Contains(text, "Preserve this previous summary.") {
		t.Errorf("transcript lost [Previous Summary]: %q", text)
	}
	if !strings.Contains(text, "recent-reply") {
		t.Errorf("transcript lost newest delta: %q", text)
	}
	if !strings.Contains(text, "truncated") {
		t.Errorf("transcript missing truncation marker: %q", text)
	}
}

func TestAutoCompactorInMemoryCascadeAndProgressiveCut(t *testing.T) {
	t.Run("below threshold is no-op", func(t *testing.T) {
		p := &fakeSummaryProvider{
			fn: func(ctx context.Context, req provider.Request) (provider.Response, error) {
				t.Fatal("summarizer should not be called below threshold")
				return provider.Response{}, nil
			},
		}
		ac := NewAutoCompactor(AutoOptions{
			Provider:     p,
			ContextLimit: 10000,
			Threshold:    0.75,
		})
		msgs := []provider.Message{provider.NewTextMessage(provider.RoleUser, "short prompt")}
		next, info, err := ac.Compact(context.Background(), msgs, loop.CompactionMeta{Step: 0})
		if err != nil {
			t.Fatalf("Compact: %v", err)
		}
		if info != nil {
			t.Fatalf("expected nil info below threshold, got %+v", info)
		}
		if len(next) != len(msgs) {
			t.Fatalf("len(next) = %d, want %d", len(next), len(msgs))
		}
	})

	t.Run("tier 1 tool_prune suffices with zero LLM calls", func(t *testing.T) {
		p := &fakeSummaryProvider{
			fn: func(ctx context.Context, req provider.Request) (provider.Response, error) {
				t.Fatal("summarizer must not be called when Tier 1 brings tokens below threshold")
				return provider.Response{}, nil
			},
		}
		a1, t1 := makeToolStep(1, strings.Repeat("X", 6000))
		a2, t2 := makeToolStep(2, strings.Repeat("Y", 6000))
		a3, t3 := makeToolStep(3, "small-3")
		a4, t4 := makeToolStep(4, "small-4")

		msgs := []provider.Message{
			provider.NewTextMessage(provider.RoleUser, "inspect"),
			a1, t1, a2, t2, a3, t3, a4, t4,
		}

		ac := NewAutoCompactor(AutoOptions{
			Provider:     p,
			ContextLimit: 3000, // trigger = 2250 tokens; msgs ~ 4500 tokens; after pruning t1+t2 ~ 400 tokens
			Threshold:    0.75,
			MaxToolBytes: 1024,
		})
		next, info, err := ac.Compact(context.Background(), msgs, loop.CompactionMeta{Step: 4})
		if err != nil {
			t.Fatalf("Compact: %v", err)
		}
		if info == nil {
			t.Fatal("expected compaction to trigger")
		}
		if info.Strategy != store.CompactionStrategyToolPrune {
			t.Errorf("strategy = %q, want %q", info.Strategy, store.CompactionStrategyToolPrune)
		}
		if info.TokensAfter >= info.TokensBefore {
			t.Errorf("expected TokensAfter (%d) < TokensBefore (%d)", info.TokensAfter, info.TokensBefore)
		}
		if p.calls != 0 {
			t.Errorf("summarizer calls = %d, want 0", p.calls)
		}
		// Verify ThoughtSignature preserved verbatim in kept tail.
		if string(next[len(next)-2].Parts[0].ThoughtSignature) != "sig-4" {
			t.Errorf("ThoughtSignature lost in tail: %+v", next[len(next)-2].Parts[0])
		}
	})

	t.Run("escalates to tier 2 llm_summary with progressive intra-turn cut", func(t *testing.T) {
		p := &fakeSummaryProvider{
			fn: func(ctx context.Context, req provider.Request) (provider.Response, error) {
				return provider.Response{
					Message: provider.NewTextMessage(provider.RoleAssistant, "## User Goal & Requirements\nSummarized."),
					Model:   "mock-summarizer",
				}, nil
			},
		}
		// Large assistant text (not tool output) so Tier 1 cannot prune it.
		msgs := []provider.Message{
			provider.NewTextMessage(provider.RoleUser, "analyze"),
			provider.NewTextMessage(provider.RoleAssistant, strings.Repeat("analysis-1 ", 300)),
			provider.NewTextMessage(provider.RoleUser, "more"),
			provider.NewTextMessage(provider.RoleAssistant, strings.Repeat("analysis-2 ", 300)),
		}
		a3, t3 := makeToolStep(3, "ok-3")
		msgs = append(msgs, a3, t3)

		ac := NewAutoCompactor(AutoOptions{
			Provider:     p,
			ContextLimit: 1200, // trigger = 900 tokens
			Threshold:    0.75,
		})
		next, info, err := ac.Compact(context.Background(), msgs, loop.CompactionMeta{Step: 3})
		if err != nil {
			t.Fatalf("Compact: %v", err)
		}
		if info == nil || info.Strategy != store.CompactionStrategyLLMSummary {
			t.Fatalf("info = %+v, want llm_summary", info)
		}
		if p.calls != 1 {
			t.Errorf("summarizer calls = %d, want 1", p.calls)
		}
		if !strings.Contains(next[0].Text(), "Summarized.") {
			t.Errorf("next[0] = %q, want summary text", next[0].Text())
		}
	})

	t.Run("tier 2 transient error warns and falls back to tier 1", func(t *testing.T) {
		p := &fakeSummaryProvider{
			fn: func(ctx context.Context, req provider.Request) (provider.Response, error) {
				return provider.Response{}, errors.New("503 service unavailable")
			},
		}
		a1, t1 := makeToolStep(1, strings.Repeat("Z", 4000))
		a2, t2 := makeToolStep(2, strings.Repeat("W", 4000))
		a3, t3 := makeToolStep(3, strings.Repeat("Q", 4000))
		msgs := []provider.Message{
			provider.NewTextMessage(provider.RoleUser, "big"),
			a1, t1, a2, t2, a3, t3,
		}

		var warnings []string
		ac := NewAutoCompactor(AutoOptions{
			Provider:     p,
			ContextLimit: 500, // trigger = 375; even after Tier 1 on step 1+2, step 3 keeps it > 375 -> escalates to Tier 2 -> fails -> falls back to Tier 1
			Threshold:    0.75,
			MaxToolBytes: 512,
			OnWarning: func(msg string) {
				warnings = append(warnings, msg)
			},
		})
		next, info, err := ac.Compact(context.Background(), msgs, loop.CompactionMeta{Step: 3})
		if err != nil {
			t.Fatalf("expected nil error on transient Tier 2 failure, got %v", err)
		}
		if len(warnings) == 0 {
			t.Errorf("expected warning callback to be invoked")
		}
		if info == nil || info.Strategy != store.CompactionStrategyToolPrune {
			t.Fatalf("expected fallback to tool_prune, got %+v", info)
		}
		if len(next) != len(msgs) {
			t.Errorf("len(next) = %d, want %d", len(next), len(msgs))
		}
	})

	t.Run("cooldown prevents thrashing on uncompactable single giant user prompt", func(t *testing.T) {
		p := &fakeSummaryProvider{
			fn: func(ctx context.Context, req provider.Request) (provider.Response, error) {
				return provider.Response{
					Message: provider.NewTextMessage(provider.RoleAssistant, "summary"),
				}, nil
			},
		}
		msgs := []provider.Message{
			provider.NewTextMessage(provider.RoleUser, strings.Repeat("giant ", 1000)),
		}
		ac := NewAutoCompactor(AutoOptions{
			Provider:     p,
			ContextLimit: 100,
			Threshold:    0.75,
		})
		for i := 0; i < 3; i++ {
			_, info, err := ac.Compact(context.Background(), msgs, loop.CompactionMeta{Step: i})
			if err != nil {
				t.Fatalf("call %d: %v", i, err)
			}
			if info != nil {
				t.Fatalf("call %d: expected nil info for uncompactable single message, got %+v", i, info)
			}
		}
		if p.calls != 0 {
			t.Errorf("summarizer calls = %d, want 0", p.calls)
		}
	})
}
