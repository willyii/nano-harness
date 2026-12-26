package loop_test

import (
	"context"
	"errors"
	"testing"

	"github.com/WillYii/nano-harness/internal/loop"
	"github.com/WillYii/nano-harness/internal/provider"
)

type mockCompactor struct {
	fn func(ctx context.Context, messages []provider.Message, meta loop.CompactionMeta) ([]provider.Message, *loop.CompactionInfo, error)
}

func (m *mockCompactor) Compact(ctx context.Context, messages []provider.Message, meta loop.CompactionMeta) ([]provider.Message, *loop.CompactionInfo, error) {
	return m.fn(ctx, messages, meta)
}

func TestCompactorPreRunAndMidLoop(t *testing.T) {
	var compactCalls []loop.CompactionMeta
	compactor := &mockCompactor{
		fn: func(ctx context.Context, messages []provider.Message, meta loop.CompactionMeta) ([]provider.Message, *loop.CompactionInfo, error) {
			compactCalls = append(compactCalls, meta)
			if meta.Step == 0 {
				// Pre-run compaction: replace initial history with compacted prompt.
				next := []provider.Message{provider.NewTextMessage(provider.RoleUser, "compacted-pre-run")}
				return next, &loop.CompactionInfo{
					Strategy:     "tool_prune",
					TokensBefore: 1000,
					TokensAfter:  200,
					CompactionID: 11,
				}, nil
			}
			if meta.Step == 1 {
				// Mid-loop compaction after step 1 tool result.
				next := []provider.Message{
					provider.NewTextMessage(provider.RoleUser, "summary-after-step-1"),
					messages[len(messages)-2], // assistant tool call
					messages[len(messages)-1], // tool result
				}
				return next, &loop.CompactionInfo{
					Strategy:     "llm_summary",
					TokensBefore: 1500,
					TokensAfter:  300,
					CompactionID: 12,
				}, nil
			}
			return messages, nil, nil
		},
	}

	p := &mockProvider{
		fn: func(ctx context.Context, call int, req provider.Request) (provider.Response, error) {
			if call == 0 {
				return provider.Response{
					Message: provider.Message{
						Role: provider.RoleAssistant,
						Parts: []provider.Part{
							{
								Kind:     provider.PartToolCall,
								ToolCall: &provider.ToolCall{ID: "tc-1", Name: "read_file"},
							},
						},
					},
					StopReason: provider.StopReasonToolCalls,
					Usage:      provider.Usage{InputTokens: 900, OutputTokens: 50, TotalTokens: 950},
				}, nil
			}
			return provider.Response{
				Message:    provider.NewTextMessage(provider.RoleAssistant, "done"),
				StopReason: provider.StopReasonEndTurn,
				Usage:      provider.Usage{InputTokens: 300, OutputTokens: 20, TotalTokens: 320},
			}, nil
		},
	}

	tools := &mockTools{
		fn: func(ctx context.Context, call provider.ToolCall) provider.ToolResult {
			return provider.ToolResult{
				CallID:  call.ID,
				Name:    call.Name,
				Content: map[string]any{"data": "large-output"},
			}
		},
	}

	var compactedEvents []loop.Event
	r, err := loop.New(p, tools, loop.Options{
		MaxSteps:  5,
		Compactor: compactor,
		OnEvent: func(ev loop.Event) {
			if ev.Type == loop.EventContextCompacted {
				compactedEvents = append(compactedEvents, ev)
			}
		},
	})
	if err != nil {
		t.Fatalf("loop.New: %v", err)
	}

	res, err := r.Run(context.Background(), []provider.Message{
		provider.NewTextMessage(provider.RoleUser, "original-prompt"),
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.FinalMessage.Text() != "done" {
		t.Fatalf("FinalMessage = %q, want done", res.FinalMessage.Text())
	}

	if len(compactCalls) != 2 {
		t.Fatalf("compact calls = %d, want 2", len(compactCalls))
	}
	if compactCalls[0].Step != 0 || compactCalls[0].LastUsage.InputTokens != 0 {
		t.Errorf("call[0] meta = %+v, want Step=0, LastUsage=0", compactCalls[0])
	}
	if compactCalls[1].Step != 1 || compactCalls[1].LastUsage.InputTokens != 900 || compactCalls[1].LastUsage.OutputTokens != 50 {
		t.Errorf("call[1] meta = %+v, want Step=1, InputTokens=900, OutputTokens=50", compactCalls[1])
	}

	reqs := p.Requests()
	if len(reqs) != 2 {
		t.Fatalf("provider requests = %d, want 2", len(reqs))
	}
	if got := reqs[0].Messages[0].Text(); got != "compacted-pre-run" {
		t.Errorf("req[0].Messages[0] = %q, want compacted-pre-run", got)
	}
	if got := reqs[1].Messages[0].Text(); got != "summary-after-step-1" {
		t.Errorf("req[1].Messages[0] = %q, want summary-after-step-1", got)
	}

	if len(compactedEvents) != 2 {
		t.Fatalf("EventContextCompacted count = %d, want 2", len(compactedEvents))
	}
	if compactedEvents[0].Step != 0 || compactedEvents[0].Compaction == nil || compactedEvents[0].Compaction.Strategy != "tool_prune" || compactedEvents[0].Compaction.CompactionID != 11 {
		t.Errorf("compactedEvents[0] = %+v", compactedEvents[0])
	}
	if compactedEvents[1].Step != 1 || compactedEvents[1].Compaction == nil || compactedEvents[1].Compaction.Strategy != "llm_summary" || compactedEvents[1].Compaction.CompactionID != 12 {
		t.Errorf("compactedEvents[1] = %+v", compactedEvents[1])
	}
}

func TestCompactorContextCancelAbortsPromptly(t *testing.T) {
	t.Run("pre-run cancel", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		compactor := &mockCompactor{
			fn: func(ctx context.Context, messages []provider.Message, meta loop.CompactionMeta) ([]provider.Message, *loop.CompactionInfo, error) {
				cancel()
				return nil, nil, ctx.Err()
			},
		}
		p := &mockProvider{
			fn: func(ctx context.Context, call int, req provider.Request) (provider.Response, error) {
				t.Fatal("provider must not be called after pre-run compaction cancellation")
				return provider.Response{}, nil
			},
		}
		r, err := loop.New(p, nil, loop.Options{Compactor: compactor})
		if err != nil {
			t.Fatalf("loop.New: %v", err)
		}
		res, err := r.Run(ctx, []provider.Message{provider.NewTextMessage(provider.RoleUser, "hi")})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if res.StopReason != loop.StopReasonCanceled {
			t.Fatalf("StopReason = %q, want %q", res.StopReason, loop.StopReasonCanceled)
		}
	})

	t.Run("mid-loop cancel", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		compactor := &mockCompactor{
			fn: func(ctx context.Context, messages []provider.Message, meta loop.CompactionMeta) ([]provider.Message, *loop.CompactionInfo, error) {
				if meta.Step == 1 {
					cancel()
					return nil, nil, ctx.Err()
				}
				return messages, nil, nil
			},
		}
		p := &mockProvider{
			fn: func(ctx context.Context, call int, req provider.Request) (provider.Response, error) {
				if call > 0 {
					t.Fatal("provider must not be called again after mid-loop compaction cancellation")
				}
				return provider.Response{
					Message: provider.Message{
						Role: provider.RoleAssistant,
						Parts: []provider.Part{
							{Kind: provider.PartToolCall, ToolCall: &provider.ToolCall{ID: "tc-1", Name: "ping"}},
						},
					},
					StopReason: provider.StopReasonToolCalls,
				}, nil
			},
		}
		tools := &mockTools{
			fn: func(ctx context.Context, call provider.ToolCall) provider.ToolResult {
				return provider.ToolResult{CallID: call.ID, Name: call.Name, Content: map[string]any{"ok": true}}
			},
		}
		r, err := loop.New(p, tools, loop.Options{MaxSteps: 5, Compactor: compactor})
		if err != nil {
			t.Fatalf("loop.New: %v", err)
		}
		res, err := r.Run(ctx, []provider.Message{provider.NewTextMessage(provider.RoleUser, "hi")})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if res.StopReason != loop.StopReasonCanceled {
			t.Fatalf("StopReason = %q, want %q", res.StopReason, loop.StopReasonCanceled)
		}
	})
}

func TestCompactorTransientErrorContinuesWithoutCorruptingMessages(t *testing.T) {
	compactor := &mockCompactor{
		fn: func(ctx context.Context, messages []provider.Message, meta loop.CompactionMeta) ([]provider.Message, *loop.CompactionInfo, error) {
			return nil, nil, errors.New("transient summarizer error")
		},
	}
	p := &mockProvider{
		fn: func(ctx context.Context, call int, req provider.Request) (provider.Response, error) {
			return provider.Response{
				Message:    provider.NewTextMessage(provider.RoleAssistant, "still-works"),
				StopReason: provider.StopReasonEndTurn,
			}, nil
		},
	}
	var compactedCount int
	r, err := loop.New(p, nil, loop.Options{
		Compactor: compactor,
		OnEvent: func(ev loop.Event) {
			if ev.Type == loop.EventContextCompacted {
				compactedCount++
			}
		},
	})
	if err != nil {
		t.Fatalf("loop.New: %v", err)
	}

	res, err := r.Run(context.Background(), []provider.Message{provider.NewTextMessage(provider.RoleUser, "keep-me")})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.FinalMessage.Text() != "still-works" {
		t.Fatalf("FinalMessage = %q, want still-works", res.FinalMessage.Text())
	}
	if compactedCount != 0 {
		t.Errorf("compactedCount = %d, want 0", compactedCount)
	}
	reqs := p.Requests()
	if len(reqs) != 1 || reqs[0].Messages[0].Text() != "keep-me" {
		t.Errorf("messages were corrupted: %+v", reqs)
	}
}
