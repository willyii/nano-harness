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

	t.Run("progressive intra-turn cut skips keepRecentSteps=2 when tail still exceeds trigger", func(t *testing.T) {
		var seenPrompt string
		p := &fakeSummaryProvider{
			fn: func(ctx context.Context, req provider.Request) (provider.Response, error) {
				seenPrompt = req.Messages[0].Text()
				return provider.Response{
					Message: provider.NewTextMessage(provider.RoleAssistant, "compact summary"),
					Model:   "mock",
				}, nil
			},
		}
		// 4 assistant steps in a single turn. Step 3 has large assistant text (~500 tokens),
		// so at keepRecentSteps=2 the tail (steps 3+4) is >= triggerTokens (375),
		// forcing progression to keepRecentSteps=1 (summarizing through step 3, keeping only step 4).
		msgs := []provider.Message{
			provider.NewTextMessage(provider.RoleUser, "long task"),
			provider.NewTextMessage(provider.RoleAssistant, "step-1-text"),
			provider.NewTextMessage(provider.RoleAssistant, "step-2-text"),
			provider.NewTextMessage(provider.RoleAssistant, strings.Repeat("step-3-huge-payload ", 120)),
			provider.NewTextMessage(provider.RoleAssistant, "step-4-tiny"),
		}
		ac := NewAutoCompactor(AutoOptions{
			Provider:     p,
			ContextLimit: 500, // trigger = 375
			Threshold:    0.75,
		})
		next, info, err := ac.Compact(context.Background(), msgs, loop.CompactionMeta{Step: 4})
		if err != nil {
			t.Fatalf("Compact: %v", err)
		}
		if info == nil || info.Strategy != store.CompactionStrategyLLMSummary {
			t.Fatalf("expected llm_summary, got %+v", info)
		}
		if p.calls != 1 {
			t.Fatalf("expected 1 LLM call (skipping keepRecentSteps=2), got %d", p.calls)
		}
		if !strings.Contains(seenPrompt, "step-3-huge-payload") {
			t.Errorf("expected keepRecentSteps=1 to include step-3 in summarized prefix")
		}
		// Tail should contain only step-4-tiny.
		if next[len(next)-1].Text() != "step-4-tiny" {
			t.Errorf("unexpected tail: %+v", next)
		}
	})

	t.Run("tier 2 transient error without tier 1 fallback warns and returns original messages", func(t *testing.T) {
		p := &fakeSummaryProvider{
			fn: func(ctx context.Context, req provider.Request) (provider.Response, error) {
				return provider.Response{}, errors.New("upstream 502")
			},
		}
		msgs := []provider.Message{
			provider.NewTextMessage(provider.RoleUser, "analyze"),
			provider.NewTextMessage(provider.RoleAssistant, strings.Repeat("prose ", 400)),
			provider.NewTextMessage(provider.RoleAssistant, "step-2"),
			provider.NewTextMessage(provider.RoleAssistant, "step-3"),
		}
		var warnings []string
		ac := NewAutoCompactor(AutoOptions{
			Provider:     p,
			ContextLimit: 500,
			Threshold:    0.75,
			OnWarning:    func(msg string) { warnings = append(warnings, msg) },
		})
		next, info, err := ac.Compact(context.Background(), msgs, loop.CompactionMeta{Step: 3})
		if err != nil {
			t.Fatalf("expected nil error on transient failure, got %v", err)
		}
		if info != nil {
			t.Fatalf("expected nil info when no Tier 1 fallback exists, got %+v", info)
		}
		if len(warnings) != 1 || !strings.Contains(warnings[0], "502") {
			t.Errorf("warnings = %v, want 1 warning containing 502", warnings)
		}
		if len(next) != len(msgs) {
			t.Errorf("expected original messages returned")
		}

		// Cooldown is tracked per candidate boundary (keepRecentSteps=2 and keepRecentSteps=1).
		// Second call tries the remaining boundary (keepRecentSteps=1); third call hits cooldown with 0 LLM calls.
		_, info2, err := ac.Compact(context.Background(), msgs, loop.CompactionMeta{Step: 3})
		if err != nil || info2 != nil {
			t.Fatalf("second call = (%+v, %v), want (nil, nil)", info2, err)
		}
		if p.calls != 2 {
			t.Fatalf("second call should try remaining boundary: calls = %d, want 2", p.calls)
		}
		_, info3, err := ac.Compact(context.Background(), msgs, loop.CompactionMeta{Step: 3})
		if err != nil || info3 != nil {
			t.Fatalf("third call = (%+v, %v), want (nil, nil)", info3, err)
		}
		if p.calls != 2 {
			t.Errorf("cooldown failed after exhausting boundaries: summarizer called %d times, want 2", p.calls)
		}
	})

	t.Run("tier 2 context cancellation propagates error without warning", func(t *testing.T) {
		p := &fakeSummaryProvider{
			fn: func(ctx context.Context, req provider.Request) (provider.Response, error) {
				return provider.Response{}, context.Canceled
			},
		}
		msgs := []provider.Message{
			provider.NewTextMessage(provider.RoleUser, "analyze"),
			provider.NewTextMessage(provider.RoleAssistant, strings.Repeat("prose ", 400)),
			provider.NewTextMessage(provider.RoleAssistant, "step-2"),
			provider.NewTextMessage(provider.RoleAssistant, "step-3"),
		}
		warned := false
		ac := NewAutoCompactor(AutoOptions{
			Provider:     p,
			ContextLimit: 500,
			Threshold:    0.75,
			OnWarning:    func(string) { warned = true },
		})
		_, _, err := ac.Compact(context.Background(), msgs, loop.CompactionMeta{Step: 3})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if warned {
			t.Errorf("should not warn on context cancellation")
		}
	})

	t.Run("phase 3 falls back to best tier 1 when provider is nil", func(t *testing.T) {
		a1, t1 := makeToolStep(1, strings.Repeat("Z", 4000))
		a2, t2 := makeToolStep(2, strings.Repeat("W", 4000))
		a3, t3 := makeToolStep(3, strings.Repeat("Q", 4000))
		msgs := []provider.Message{
			provider.NewTextMessage(provider.RoleUser, "big"),
			a1, t1, a2, t2, a3, t3,
		}
		ac := NewAutoCompactor(AutoOptions{
			Provider:     nil, // no Tier 2 provider
			ContextLimit: 500, // trigger = 375; Tier 1 won't get below 375 but reduces tokens
			Threshold:    0.75,
			MaxToolBytes: 512,
		})
		_, info, err := ac.Compact(context.Background(), msgs, loop.CompactionMeta{Step: 3})
		if err != nil {
			t.Fatalf("Compact: %v", err)
		}
		if info == nil || info.Strategy != store.CompactionStrategyToolPrune {
			t.Fatalf("expected Phase 3 fallback to tool_prune, got %+v", info)
		}
		if info.TokensAfter >= info.TokensBefore {
			t.Errorf("expected TokensAfter (%d) < TokensBefore (%d)", info.TokensAfter, info.TokensBefore)
		}
	})
}

func TestNewAutoCompactorDefaultsAndHelpers(t *testing.T) {
	ac := NewAutoCompactor(AutoOptions{
		ContextLimit:    -1,
		Threshold:       0.05, // invalid -> default
		KeepTurns:       -3,   // negative -> default
		MaxToolBytes:    0,
		MaxOutputTokens: 0,
	})
	if ac.opts.ContextLimit != DefaultContextLimit {
		t.Errorf("ContextLimit = %d, want %d", ac.opts.ContextLimit, DefaultContextLimit)
	}
	if ac.opts.Threshold != DefaultCompactThreshold {
		t.Errorf("Threshold = %v, want %v", ac.opts.Threshold, DefaultCompactThreshold)
	}
	if ac.opts.KeepTurns != DefaultKeepTurns {
		t.Errorf("KeepTurns = %d, want %d", ac.opts.KeepTurns, DefaultKeepTurns)
	}
	if ac.opts.MaxToolBytes != DefaultMaxToolBytes {
		t.Errorf("MaxToolBytes = %d, want %d", ac.opts.MaxToolBytes, DefaultMaxToolBytes)
	}
	if ac.opts.MaxOutputTokens != DefaultMaxOutputTokens {
		t.Errorf("MaxOutputTokens = %d, want %d", ac.opts.MaxOutputTokens, DefaultMaxOutputTokens)
	}
	if ac.opts.MaxInputBytes != DefaultMaxInputBytes {
		t.Errorf("MaxInputBytes = %d, want %d", ac.opts.MaxInputBytes, DefaultMaxInputBytes)
	}

	// deriveMaxInputBytes clamping: low contextLimit floors at 2048; large output caps budget at contextLimit/2.
	if got := deriveMaxInputBytes(500, 400); got != 2048 {
		t.Errorf("deriveMaxInputBytes(500, 400) = %d, want 2048", got)
	}
	if got := deriveMaxInputBytes(4000, 3500); got != 4000 { // budget=2000 -> *2 = 4000
		t.Errorf("deriveMaxInputBytes(4000, 3500) = %d, want 4000", got)
	}

	// Compact with cancelled context and empty messages.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := ac.Compact(ctx, []provider.Message{provider.NewTextMessage(provider.RoleUser, "hi")}, loop.CompactionMeta{}); !errors.Is(err, context.Canceled) {
		t.Errorf("expected context.Canceled, got %v", err)
	}
	if out, info, err := ac.Compact(context.Background(), nil, loop.CompactionMeta{}); err != nil || info != nil || len(out) != 0 {
		t.Errorf("empty messages: got (%v, %v, %v)", out, info, err)
	}

	// estimateCurrentTokens hybrid mode (Step > 0 and LastUsage.InputTokens > 0).
	toolMsg := provider.NewToolResultMessage(provider.ToolResult{
		CallID:  "c1",
		Name:    "bash",
		Content: map[string]any{"out": "hello"},
	})
	msgsWithTool := []provider.Message{
		provider.NewTextMessage(provider.RoleUser, "hi"),
		toolMsg,
	}
	est, raw := estimateCurrentTokens(msgsWithTool, loop.CompactionMeta{
		Step:      1,
		LastUsage: provider.Usage{InputTokens: 100, OutputTokens: 25},
	})
	wantHybrid := 100 + 25 + EstimateMessageTokens(toolMsg)
	if est != wantHybrid {
		t.Errorf("hybrid estimate with trailing tool = %d, want %d (raw=%d)", est, wantHybrid, raw)
	}

	// Hybrid mode when last message is not RoleTool does not double-count.
	msgsNoTool := []provider.Message{provider.NewTextMessage(provider.RoleUser, "hi")}
	est2, _ := estimateCurrentTokens(msgsNoTool, loop.CompactionMeta{
		Step:      2,
		LastUsage: provider.Usage{InputTokens: 100, OutputTokens: 25},
	})
	if est2 != 125 {
		t.Errorf("hybrid estimate without trailing tool = %d, want 125", est2)
	}

	// applyToolPruneMessages with maxToolBytes <= 0 uses default.
	bigTool := provider.NewToolResultMessage(provider.ToolResult{
		CallID:  "c2",
		Name:    "read_file",
		Content: map[string]any{"content": strings.Repeat("X", DefaultMaxToolBytes+50)},
	})
	pruned, n := applyToolPruneMessages([]provider.Message{bigTool}, 0, 0)
	if n != 1 || pruned[0].Parts[0].ToolResult.Content["pruned"] != true {
		t.Errorf("applyToolPruneMessages default maxToolBytes failed: n=%d", n)
	}
}

// --- SQLite-backed AutoCompactor tests ---

type fakeStore struct {
	store.Store
	rawMsgs     []store.StoredMessage
	compactions []store.Compaction
	nextCompID  int64

	listErr       error
	loadErr       error
	loadAfterSave error
	saveErr       error
	loadCalls     int
}

func (f *fakeStore) ListMessages(_ context.Context, _ string) ([]store.StoredMessage, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	return f.rawMsgs, nil
}

func (f *fakeStore) LoadActiveContext(_ context.Context, _ string) (store.ActiveContext, error) {
	f.loadCalls++
	if f.loadCalls > 1 && f.loadAfterSave != nil {
		return store.ActiveContext{}, f.loadAfterSave
	}
	if f.loadErr != nil {
		return store.ActiveContext{}, f.loadErr
	}
	if len(f.compactions) == 0 {
		return store.ActiveContext{
			Messages: cloneStoredMessages(f.rawMsgs),
			RawCount: len(f.rawMsgs),
		}, nil
	}
	latest := f.compactions[len(f.compactions)-1]
	cp := latest
	switch latest.Strategy {
	case store.CompactionStrategyToolPrune:
		meta, _ := DecodeToolPruneMetadata(latest.MetadataJSON)
		proj, _ := ApplyToolPrune(f.rawMsgs, latest.ThroughMessageID, meta.MaxToolBytes)
		return store.ActiveContext{Messages: proj, Compaction: &cp, RawCount: len(f.rawMsgs)}, nil
	case store.CompactionStrategyLLMSummary:
		idx := -1
		for i, m := range f.rawMsgs {
			if m.ID == latest.ThroughMessageID {
				idx = i
				break
			}
		}
		var tail []provider.Message
		if idx >= 0 && idx+1 < len(f.rawMsgs) {
			tail = cloneStoredMessages(f.rawMsgs[idx+1:])
		}
		proj := ProjectLLMSummary(latest.ThroughMessageID, latest.SummaryText, tail)
		return store.ActiveContext{Messages: proj, Compaction: &cp, RawCount: len(f.rawMsgs)}, nil
	default:
		return store.ActiveContext{Messages: cloneStoredMessages(f.rawMsgs), Compaction: &cp, RawCount: len(f.rawMsgs)}, nil
	}
}

func (f *fakeStore) SaveCompaction(_ context.Context, c store.Compaction) (store.Compaction, error) {
	if f.saveErr != nil {
		return store.Compaction{}, f.saveErr
	}
	f.nextCompID++
	c.ID = f.nextCompID
	f.compactions = append(f.compactions, c)
	return c, nil
}

type fakeRunWriter struct {
	notified []int64
	err      error
}

func (w *fakeRunWriter) SetActiveCompaction(_ context.Context, compactionID int64) error {
	if w.err != nil {
		return w.err
	}
	w.notified = append(w.notified, compactionID)
	return nil
}

func TestAutoCompactorSQLiteMode(t *testing.T) {
	t.Run("tier 1 persists compaction, notifies run writer, and avoids redundant re-prune", func(t *testing.T) {
		a1, t1 := makeToolStep(1, strings.Repeat("X", 6000))
		a2, t2 := makeToolStep(2, strings.Repeat("Y", 6000))
		a3, t3 := makeToolStep(3, "small-3")
		a4, t4 := makeToolStep(4, "small-4")
		msgs := []provider.Message{
			provider.NewTextMessage(provider.RoleUser, "inspect"),
			a1, t1, a2, t2, a3, t3, a4, t4,
		}
		fs := &fakeStore{rawMsgs: toStored(msgs)}
		rw := &fakeRunWriter{}
		p := &fakeSummaryProvider{
			fn: func(ctx context.Context, req provider.Request) (provider.Response, error) {
				t.Fatal("Tier 2 should not be called when Tier 1 suffices")
				return provider.Response{}, nil
			},
		}

		ac := NewAutoCompactor(AutoOptions{
			Store:        fs,
			SessionID:    "sess-1",
			RunWriter:    rw,
			Provider:     p,
			ContextLimit: 3000,
			Threshold:    0.75,
			MaxToolBytes: 1024,
		})
		next, info, err := ac.Compact(context.Background(), msgs, loop.CompactionMeta{Step: 4})
		if err != nil {
			t.Fatalf("Compact: %v", err)
		}
		if info == nil || info.Strategy != store.CompactionStrategyToolPrune || info.CompactionID != 1 {
			t.Fatalf("unexpected info: %+v", info)
		}
		if len(rw.notified) != 1 || rw.notified[0] != 1 {
			t.Errorf("RunWriter notified = %v, want [1]", rw.notified)
		}
		if len(fs.compactions) != 1 || fs.compactions[0].ThroughMessageID != 5 {
			t.Errorf("saved compactions = %+v, want ThroughMessageID=5", fs.compactions)
		}
		if len(next) != len(msgs) {
			t.Errorf("len(next) = %d, want %d", len(next), len(msgs))
		}

		// Calling Compact again with a fresh AutoCompactor (no in-memory cooldown) sees
		// activeCtx.Compaction already pruned those messages -> countNewlyPruned == 0 -> skips Tier 1!
		ac2 := NewAutoCompactor(AutoOptions{
			Store:        fs,
			SessionID:    "sess-1",
			ContextLimit: 100, // low limit to force trigger
			Threshold:    0.75,
			MaxToolBytes: 1024,
		})
		_, info2, err := ac2.Compact(context.Background(), next, loop.CompactionMeta{Step: 4})
		if err != nil {
			t.Fatalf("second Compact: %v", err)
		}
		if info2 != nil {
			t.Fatalf("expected no-op when countNewlyPruned == 0 and no Tier 2 provider, got %+v", info2)
		}
	})

	t.Run("shadowing guard skips tier 1 when active llm_summary exists and escalates to tier 2", func(t *testing.T) {
		a1, t1 := makeToolStep(1, strings.Repeat("X", 4000))
		a2, t2 := makeToolStep(2, strings.Repeat("Y", 4000))
		a3, t3 := makeToolStep(3, strings.Repeat("Z", 4000))
		a4, t4 := makeToolStep(4, "tiny-4")
		msgs := []provider.Message{
			provider.NewTextMessage(provider.RoleUser, "u1"),
			a1, t1, a2, t2, a3, t3, a4, t4,
		}
		fs := &fakeStore{
			rawMsgs: toStored(msgs),
			compactions: []store.Compaction{
				{
					ID:               10,
					SessionID:        "sess-shadow",
					ThroughMessageID: 3, // already summarized through step 1
					Strategy:         store.CompactionStrategyLLMSummary,
					SummaryText:      "Prior summary through step 1",
				},
			},
			nextCompID: 10,
		}
		rw := &fakeRunWriter{}
		p := &fakeSummaryProvider{
			fn: func(ctx context.Context, req provider.Request) (provider.Response, error) {
				return provider.Response{
					Message: provider.NewTextMessage(provider.RoleAssistant, "Folded summary"),
					Model:   "mock-llm",
				}, nil
			},
		}

		ac := NewAutoCompactor(AutoOptions{
			Store:        fs,
			SessionID:    "sess-shadow",
			RunWriter:    rw,
			Provider:     p,
			ContextLimit: 800, // trigger=600; step 3 is huge so keepRecentSteps=2 tail >= 600 -> advances to keepRecentSteps=1 (ID 7)
			Threshold:    0.75,
			MaxToolBytes: 512,
		})
		next, info, err := ac.Compact(context.Background(), msgs, loop.CompactionMeta{Step: 4})
		if err != nil {
			t.Fatalf("Compact: %v", err)
		}
		if info == nil || info.Strategy != store.CompactionStrategyLLMSummary || info.CompactionID != 11 {
			t.Fatalf("expected llm_summary ID 11, got %+v", info)
		}
		if p.calls != 1 {
			t.Errorf("expected 1 LLM call, got %d", p.calls)
		}
		saved := fs.compactions[len(fs.compactions)-1]
		if saved.ParentCompactionID != 10 || saved.ThroughMessageID != 7 {
			t.Errorf("saved = %+v, want ParentCompactionID=10 ThroughMessageID=7", saved)
		}
		if len(rw.notified) != 1 || rw.notified[0] != 11 {
			t.Errorf("RunWriter notified = %v, want [11]", rw.notified)
		}
		if !strings.Contains(next[0].Text(), "Folded summary") {
			t.Errorf("next[0] = %q, want Folded summary", next[0].Text())
		}
	})

	t.Run("tier 2 transient error warns and falls back to best tier 1 in SQLite mode", func(t *testing.T) {
		a1, t1 := makeToolStep(1, strings.Repeat("Z", 4000))
		a2, t2 := makeToolStep(2, strings.Repeat("W", 4000))
		a3, t3 := makeToolStep(3, strings.Repeat("Q", 4000))
		msgs := []provider.Message{
			provider.NewTextMessage(provider.RoleUser, "big"),
			a1, t1, a2, t2, a3, t3,
		}
		fs := &fakeStore{rawMsgs: toStored(msgs)}
		p := &fakeSummaryProvider{
			fn: func(ctx context.Context, req provider.Request) (provider.Response, error) {
				return provider.Response{}, errors.New("503 unavailable")
			},
		}
		var warnings []string
		ac := NewAutoCompactor(AutoOptions{
			Store:        fs,
			SessionID:    "sess-fb",
			Provider:     p,
			ContextLimit: 500,
			Threshold:    0.75,
			MaxToolBytes: 512,
			OnWarning:    func(m string) { warnings = append(warnings, m) },
		})
		_, info, err := ac.Compact(context.Background(), msgs, loop.CompactionMeta{Step: 3})
		if err != nil {
			t.Fatalf("Compact: %v", err)
		}
		if info == nil || info.Strategy != store.CompactionStrategyToolPrune {
			t.Fatalf("expected fallback to tool_prune, got %+v", info)
		}
		if len(warnings) != 1 {
			t.Errorf("expected 1 warning, got %v", warnings)
		}
	})

	t.Run("phase 3 tier 1 fallback without provider in SQLite mode", func(t *testing.T) {
		a1, t1 := makeToolStep(1, strings.Repeat("Z", 4000))
		a2, t2 := makeToolStep(2, strings.Repeat("W", 4000))
		a3, t3 := makeToolStep(3, strings.Repeat("Q", 4000))
		msgs := []provider.Message{
			provider.NewTextMessage(provider.RoleUser, "big"),
			a1, t1, a2, t2, a3, t3,
		}
		fs := &fakeStore{rawMsgs: toStored(msgs)}
		ac := NewAutoCompactor(AutoOptions{
			Store:        fs,
			SessionID:    "sess-p3",
			ContextLimit: 500,
			Threshold:    0.75,
			MaxToolBytes: 512,
		})
		_, info, err := ac.Compact(context.Background(), msgs, loop.CompactionMeta{Step: 3})
		if err != nil {
			t.Fatalf("Compact: %v", err)
		}
		if info == nil || info.Strategy != store.CompactionStrategyToolPrune {
			t.Fatalf("expected Phase 3 tool_prune, got %+v", info)
		}
	})

	t.Run("SQLite store and RunWriter error paths", func(t *testing.T) {
		a1, t1 := makeToolStep(1, strings.Repeat("X", 4000))
		a2, t2 := makeToolStep(2, "small-2")
		a3, t3 := makeToolStep(3, "small-3")
		msgs := []provider.Message{
			provider.NewTextMessage(provider.RoleUser, "u"),
			a1, t1, a2, t2, a3, t3,
		}

		// 1. ListMessages transient error warns and returns original messages.
		var warns []string
		ac := NewAutoCompactor(AutoOptions{
			Store:        &fakeStore{listErr: errors.New("db locked")},
			SessionID:    "s",
			ContextLimit: 500,
			OnWarning:    func(m string) { warns = append(warns, m) },
		})
		if _, info, err := ac.Compact(context.Background(), msgs, loop.CompactionMeta{Step: 3}); err != nil || info != nil || len(warns) != 1 {
			t.Errorf("ListMessages transient err: info=%v err=%v warns=%v", info, err, warns)
		}

		// 2. ListMessages context error propagates.
		acCtx := NewAutoCompactor(AutoOptions{
			Store:        &fakeStore{listErr: context.DeadlineExceeded},
			SessionID:    "s",
			ContextLimit: 500,
		})
		if _, _, err := acCtx.Compact(context.Background(), msgs, loop.CompactionMeta{Step: 3}); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("ListMessages ctx err = %v, want DeadlineExceeded", err)
		}

		// 3. Empty ListMessages is no-op.
		acEmpty := NewAutoCompactor(AutoOptions{
			Store:        &fakeStore{},
			SessionID:    "s",
			ContextLimit: 500,
		})
		if _, info, err := acEmpty.Compact(context.Background(), msgs, loop.CompactionMeta{Step: 3}); err != nil || info != nil {
			t.Errorf("empty ListMessages: info=%v err=%v", info, err)
		}

		// 4. LoadActiveContext transient error warns; ctx error propagates.
		warns = nil
		acLoad := NewAutoCompactor(AutoOptions{
			Store:        &fakeStore{rawMsgs: toStored(msgs), loadErr: errors.New("corrupt")},
			SessionID:    "s",
			ContextLimit: 500,
			OnWarning:    func(m string) { warns = append(warns, m) },
		})
		if _, info, err := acLoad.Compact(context.Background(), msgs, loop.CompactionMeta{Step: 3}); err != nil || info != nil || len(warns) != 1 {
			t.Errorf("LoadActiveContext transient err: info=%v err=%v warns=%v", info, err, warns)
		}

		// 5. Tier 1 SaveCompaction transient error warns & returns original; RunWriter transient error warns & continues; post-save LoadActiveContext error falls back to cand.projected.
		warns = nil
		acSaveErr := NewAutoCompactor(AutoOptions{
			Store:        &fakeStore{rawMsgs: toStored(msgs), saveErr: errors.New("disk full")},
			SessionID:    "s",
			ContextLimit: 500,
			MaxToolBytes: 512,
			OnWarning:    func(m string) { warns = append(warns, m) },
		})
		if _, info, err := acSaveErr.Compact(context.Background(), msgs, loop.CompactionMeta{Step: 3}); err != nil || info != nil || len(warns) != 1 {
			t.Errorf("Tier 1 SaveCompaction err: info=%v err=%v warns=%v", info, err, warns)
		}

		warns = nil
		acPostLoad := NewAutoCompactor(AutoOptions{
			Store:        &fakeStore{rawMsgs: toStored(msgs), loadAfterSave: errors.New("read failed")},
			SessionID:    "s",
			RunWriter:    &fakeRunWriter{err: errors.New("notify failed")},
			ContextLimit: 500,
			MaxToolBytes: 512,
			OnWarning:    func(m string) { warns = append(warns, m) },
		})
		next, info, err := acPostLoad.Compact(context.Background(), msgs, loop.CompactionMeta{Step: 3})
		if err != nil || info == nil || info.Strategy != store.CompactionStrategyToolPrune || len(next) != len(msgs) {
			t.Errorf("Tier 1 post-save fallback: len=%d info=%+v err=%v", len(next), info, err)
		}
		if len(warns) != 1 {
			t.Errorf("expected 1 RunWriter warning, got %v", warns)
		}

		// 6. Tier 2 post-save LoadActiveContext error falls back to ProjectLLMSummary, and RunWriter error warns.
		proseMsgs := []provider.Message{
			provider.NewTextMessage(provider.RoleUser, "analyze"),
			provider.NewTextMessage(provider.RoleAssistant, strings.Repeat("prose ", 400)),
			provider.NewTextMessage(provider.RoleAssistant, "step-2"),
			provider.NewTextMessage(provider.RoleAssistant, "step-3"),
		}
		warns = nil
		acT2Fallback := NewAutoCompactor(AutoOptions{
			Store:     &fakeStore{rawMsgs: toStored(proseMsgs), loadAfterSave: errors.New("reload err")},
			SessionID: "s",
			RunWriter: &fakeRunWriter{err: errors.New("rw err")},
			Provider: &fakeSummaryProvider{
				fn: func(ctx context.Context, req provider.Request) (provider.Response, error) {
					return provider.Response{Message: provider.NewTextMessage(provider.RoleAssistant, "Direct summary")}, nil
				},
			},
			ContextLimit: 500,
			OnWarning:    func(m string) { warns = append(warns, m) },
		})
		next2, info2, err := acT2Fallback.Compact(context.Background(), proseMsgs, loop.CompactionMeta{Step: 3})
		if err != nil || info2 == nil || info2.Strategy != store.CompactionStrategyLLMSummary {
			t.Fatalf("Tier 2 post-save fallback: info=%+v err=%v", info2, err)
		}
		if !strings.Contains(next2[0].Text(), "Direct summary") {
			t.Errorf("expected direct ProjectLLMSummary fallback, got %q", next2[0].Text())
		}
		if len(warns) != 1 {
			t.Errorf("expected 1 RunWriter warning, got %v", warns)
		}

		// 7. Tier 2 SaveCompaction error warns and returns original messages.
		warns = nil
		acT2SaveErr := NewAutoCompactor(AutoOptions{
			Store:     &fakeStore{rawMsgs: toStored(proseMsgs), saveErr: errors.New("save err")},
			SessionID: "s",
			Provider: &fakeSummaryProvider{
				fn: func(ctx context.Context, req provider.Request) (provider.Response, error) {
					return provider.Response{Message: provider.NewTextMessage(provider.RoleAssistant, "Summary")}, nil
				},
			},
			ContextLimit: 500,
			OnWarning:    func(m string) { warns = append(warns, m) },
		})
		if _, info3, err := acT2SaveErr.Compact(context.Background(), proseMsgs, loop.CompactionMeta{Step: 3}); err != nil || info3 != nil || len(warns) != 1 {
			t.Errorf("Tier 2 SaveCompaction err: info=%v err=%v warns=%v", info3, err, warns)
		}
	})
}
