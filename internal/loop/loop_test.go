package loop_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/WillYii/nano-harness/internal/loop"
	"github.com/WillYii/nano-harness/internal/provider"
)

type mockProvider struct {
	mu       sync.Mutex
	requests []provider.Request
	fn       func(ctx context.Context, call int, req provider.Request) (provider.Response, error)
}

func (m *mockProvider) Generate(ctx context.Context, req provider.Request) (provider.Response, error) {
	m.mu.Lock()
	call := len(m.requests)
	m.requests = append(m.requests, req)
	m.mu.Unlock()
	return m.fn(ctx, call, req)
}

func (m *mockProvider) Requests() []provider.Request {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]provider.Request, len(m.requests))
	copy(out, m.requests)
	return out
}

type mockTools struct {
	defs []provider.ToolDefinition
	fn   func(ctx context.Context, call provider.ToolCall) provider.ToolResult
}

func (m *mockTools) Definitions() []provider.ToolDefinition {
	return m.defs
}

func (m *mockTools) Execute(ctx context.Context, call provider.ToolCall) provider.ToolResult {
	return m.fn(ctx, call)
}

func TestValidationAndDefaults(t *testing.T) {
	t.Run("nil provider", func(t *testing.T) {
		r, err := loop.New(nil, nil, loop.Options{})
		if !errors.Is(err, loop.ErrNilProvider) {
			t.Fatalf("expected ErrNilProvider, got %v", err)
		}
		if r != nil {
			t.Fatalf("expected nil runner, got %v", r)
		}
	})

	t.Run("empty history", func(t *testing.T) {
		p := &mockProvider{
			fn: func(ctx context.Context, call int, req provider.Request) (provider.Response, error) {
				t.Fatal("provider should not be called on empty history")
				return provider.Response{}, nil
			},
		}
		r, err := loop.New(p, nil, loop.Options{})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		_, err = r.Run(context.Background(), nil)
		if !errors.Is(err, loop.ErrEmptyHistory) {
			t.Fatalf("expected ErrEmptyHistory for nil history, got %v", err)
		}
		_, err = r.Run(context.Background(), []provider.Message{})
		if !errors.Is(err, loop.ErrEmptyHistory) {
			t.Fatalf("expected ErrEmptyHistory for empty slice, got %v", err)
		}
	})

	t.Run("default max steps when non-positive", func(t *testing.T) {
		var calls atomic.Int32
		p := &mockProvider{
			fn: func(ctx context.Context, call int, req provider.Request) (provider.Response, error) {
				calls.Add(1)
				return provider.Response{
					Message: provider.Message{
						Role: provider.RoleAssistant,
						Parts: []provider.Part{
							{
								Kind: provider.PartToolCall,
								ToolCall: &provider.ToolCall{
									ID:   fmt.Sprintf("call-%d", call),
									Name: "ping",
								},
							},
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
		r, err := loop.New(p, tools, loop.Options{MaxSteps: 0})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		res, err := r.Run(context.Background(), []provider.Message{provider.NewTextMessage(provider.RoleUser, "go")})
		if !errors.Is(err, loop.ErrMaxStepsReached) {
			t.Fatalf("expected ErrMaxStepsReached, got %v", err)
		}
		if res.Steps != loop.DefaultMaxSteps {
			t.Fatalf("expected %d steps, got %d", loop.DefaultMaxSteps, res.Steps)
		}
		if int(calls.Load()) != loop.DefaultMaxSteps {
			t.Fatalf("expected %d provider calls, got %d", loop.DefaultMaxSteps, calls.Load())
		}
	})

	t.Run("temperature pointer copied on New", func(t *testing.T) {
		temp := float32(0.25)
		p := &mockProvider{
			fn: func(ctx context.Context, call int, req provider.Request) (provider.Response, error) {
				if req.Temperature == nil || *req.Temperature != 0.25 {
					t.Fatalf("expected temperature 0.25, got %v", req.Temperature)
				}
				*req.Temperature = 0.99 // provider mutating request pointer must not affect runner
				return provider.Response{
					Message:    provider.NewTextMessage(provider.RoleAssistant, "ok"),
					StopReason: provider.StopReasonEndTurn,
				}, nil
			},
		}
		r, err := loop.New(p, nil, loop.Options{Temperature: &temp})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		temp = 0.9 // caller mutating original pointer after New must not affect runner

		for i := 0; i < 2; i++ {
			if _, err := r.Run(context.Background(), []provider.Message{provider.NewTextMessage(provider.RoleUser, "hi")}); err != nil {
				t.Fatalf("run %d failed: %v", i, err)
			}
		}
	})
}

func TestSingleTurnCompletionStopReasons(t *testing.T) {
	tests := []struct {
		name           string
		providerReason provider.StopReason
		wantReason     loop.StopReason
	}{
		{name: "end_turn", providerReason: provider.StopReasonEndTurn, wantReason: loop.StopReasonCompleted},
		{name: "max_tokens", providerReason: provider.StopReasonMaxTokens, wantReason: loop.StopReasonMaxTokens},
		{name: "safety", providerReason: provider.StopReasonSafety, wantReason: loop.StopReasonSafety},
		{name: "unknown_maps_to_completed", providerReason: provider.StopReasonUnknown, wantReason: loop.StopReasonCompleted},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			temp := float32(0.5)
			var events []loop.Event
			p := &mockProvider{
				fn: func(ctx context.Context, call int, req provider.Request) (provider.Response, error) {
					if req.Model != "test-model" {
						t.Errorf("expected model test-model, got %q", req.Model)
					}
					if req.SystemPrompt != "be helpful" {
						t.Errorf("expected system prompt, got %q", req.SystemPrompt)
					}
					if req.MaxTokens != 512 {
						t.Errorf("expected max tokens 512, got %d", req.MaxTokens)
					}
					if req.Temperature == nil || *req.Temperature != 0.5 {
						t.Errorf("expected temperature 0.5, got %v", req.Temperature)
					}
					return provider.Response{
						Message:    provider.NewTextMessage(provider.RoleAssistant, "done"),
						StopReason: tc.providerReason,
						Usage:      provider.Usage{InputTokens: 10, OutputTokens: 5, TotalTokens: 15},
						Model:      "test-model",
					}, nil
				},
			}
			r, err := loop.New(p, nil, loop.Options{
				Model:        "test-model",
				SystemPrompt: "be helpful",
				Temperature:  &temp,
				MaxTokens:    512,
				OnEvent: func(ev loop.Event) {
					events = append(events, ev)
				},
			})
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			res, err := r.Run(context.Background(), []provider.Message{provider.NewTextMessage(provider.RoleUser, "hello")})
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if res.StopReason != tc.wantReason {
				t.Fatalf("expected stop reason %q, got %q", tc.wantReason, res.StopReason)
			}
			if res.Steps != 1 {
				t.Fatalf("expected 1 step, got %d", res.Steps)
			}
			if res.FinalMessage.Text() != "done" {
				t.Fatalf("expected final message 'done', got %q", res.FinalMessage.Text())
			}
			if len(res.Messages) != 2 {
				t.Fatalf("expected 2 messages in transcript, got %d", len(res.Messages))
			}
			if res.Usage != (provider.Usage{InputTokens: 10, OutputTokens: 5, TotalTokens: 15}) {
				t.Fatalf("unexpected usage: %+v", res.Usage)
			}

			wantEvents := []loop.EventType{
				loop.EventRunStarted,
				loop.EventTurnStarted,
				loop.EventModelRequest,
				loop.EventModelResponse,
				loop.EventRunCompleted,
			}
			assertEventSequence(t, events, wantEvents)
			if events[2].Request == nil {
				t.Fatalf("expected non-nil Request on EventModelRequest")
			}
			if events[2].Request.Model != "test-model" || events[2].Request.SystemPrompt != "be helpful" || events[2].Request.MaxTokens != 512 {
				t.Fatalf("unexpected EventModelRequest payload: %+v", events[2].Request)
			}
			if events[len(events)-1].StopReason != tc.wantReason {
				t.Fatalf("expected completed event stop reason %q, got %q", tc.wantReason, events[len(events)-1].StopReason)
			}
		})
	}
}

func TestMultiTurnThoughtSignatureAndUsageSum(t *testing.T) {
	sig := []byte{0xde, 0xad, 0xbe, 0xef}
	var events []loop.Event

	p := &mockProvider{
		fn: func(ctx context.Context, call int, req provider.Request) (provider.Response, error) {
			switch call {
			case 0:
				if len(req.Tools) != 1 || req.Tools[0].Name != "lookup" {
					t.Fatalf("expected tool definitions in request, got %+v", req.Tools)
				}
				return provider.Response{
					Message: provider.Message{
						Role: provider.RoleAssistant,
						Parts: []provider.Part{
							{Kind: provider.PartThought, Text: "let me look that up", ThoughtSignature: sig},
							{
								Kind: provider.PartToolCall,
								ToolCall: &provider.ToolCall{
									ID:   "tc-1",
									Name: "lookup",
									Args: map[string]any{"key": "answer"},
								},
								ThoughtSignature: sig,
							},
						},
					},
					StopReason: provider.StopReasonToolCalls,
					Usage:      provider.Usage{InputTokens: 100, OutputTokens: 20, ThoughtTokens: 30, TotalTokens: 150},
				}, nil
			case 1:
				// Verify turn 2 receives user + assistant (with thought + signature) + tool result.
				if len(req.Messages) != 3 {
					t.Fatalf("expected 3 messages on turn 2, got %d", len(req.Messages))
				}
				assistantMsg := req.Messages[1]
				if assistantMsg.Thoughts() != "let me look that up" {
					t.Fatalf("thought text not preserved: %q", assistantMsg.Thoughts())
				}
				if !bytes.Equal(assistantMsg.Parts[0].ThoughtSignature, sig) {
					t.Fatalf("thought signature not preserved on PartThought: %x", assistantMsg.Parts[0].ThoughtSignature)
				}
				if !bytes.Equal(assistantMsg.Parts[1].ThoughtSignature, sig) {
					t.Fatalf("thought signature not preserved on PartToolCall: %x", assistantMsg.Parts[1].ThoughtSignature)
				}
				toolMsg := req.Messages[2]
				if toolMsg.Role != provider.RoleTool || len(toolMsg.Parts) != 1 || toolMsg.Parts[0].ToolResult == nil {
					t.Fatalf("unexpected tool result message: %+v", toolMsg)
				}
				if toolMsg.Parts[0].ToolResult.Content["value"] != 42 {
					t.Fatalf("unexpected tool result payload: %+v", toolMsg.Parts[0].ToolResult)
				}
				return provider.Response{
					Message:    provider.NewTextMessage(provider.RoleAssistant, "The answer is 42."),
					StopReason: provider.StopReasonEndTurn,
					Usage:      provider.Usage{InputTokens: 160, OutputTokens: 10, ThoughtTokens: 5, TotalTokens: 175},
				}, nil
			default:
				t.Fatalf("unexpected provider call %d", call)
				return provider.Response{}, nil
			}
		},
	}

	tools := &mockTools{
		defs: []provider.ToolDefinition{{Name: "lookup", Description: "looks up a key"}},
		fn: func(ctx context.Context, call provider.ToolCall) provider.ToolResult {
			return provider.ToolResult{
				CallID:  call.ID,
				Name:    call.Name,
				Content: map[string]any{"value": 42},
			}
		},
	}

	r, err := loop.New(p, tools, loop.Options{
		OnEvent: func(ev loop.Event) {
			events = append(events, ev)
		},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	res, err := r.Run(context.Background(), []provider.Message{provider.NewTextMessage(provider.RoleUser, "what is the answer?")})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.StopReason != loop.StopReasonCompleted {
		t.Fatalf("expected completed, got %q", res.StopReason)
	}
	if res.Steps != 2 {
		t.Fatalf("expected 2 steps, got %d", res.Steps)
	}
	if res.FinalMessage.Text() != "The answer is 42." {
		t.Fatalf("unexpected final message: %q", res.FinalMessage.Text())
	}
	wantUsage := provider.Usage{InputTokens: 260, OutputTokens: 30, ThoughtTokens: 35, TotalTokens: 325}
	if res.Usage != wantUsage {
		t.Fatalf("expected summed usage %+v, got %+v", wantUsage, res.Usage)
	}
	if len(res.Messages) != 4 {
		t.Fatalf("expected 4 messages in transcript, got %d", len(res.Messages))
	}

	wantEvents := []loop.EventType{
		loop.EventRunStarted,
		loop.EventTurnStarted,
		loop.EventModelRequest,
		loop.EventModelResponse,
		loop.EventToolCallStart,
		loop.EventToolCallResult,
		loop.EventTurnStarted,
		loop.EventModelRequest,
		loop.EventModelResponse,
		loop.EventRunCompleted,
	}
	assertEventSequence(t, events, wantEvents)
	if events[2].Request == nil || len(events[2].Request.Messages) != 1 || len(events[2].Request.Tools) != 1 {
		t.Fatalf("unexpected step 1 model_request payload: %+v", events[2].Request)
	}
	if events[7].Request == nil || len(events[7].Request.Messages) != 3 {
		t.Fatalf("unexpected step 2 model_request payload: %+v", events[7].Request)
	}
	if events[4].ToolCall == nil || events[4].ToolCall.ID != "tc-1" {
		t.Fatalf("unexpected tool_call_start payload: %+v", events[4])
	}
	if events[5].ToolResult == nil || events[5].ToolResult.CallID != "tc-1" {
		t.Fatalf("unexpected tool_call_result payload: %+v", events[5])
	}
}

func TestMultipleToolCallsSequentialAndParallel(t *testing.T) {
	makeProvider := func() *mockProvider {
		return &mockProvider{
			fn: func(ctx context.Context, call int, req provider.Request) (provider.Response, error) {
				if call == 0 {
					return provider.Response{
						Message: provider.Message{
							Role: provider.RoleAssistant,
							Parts: []provider.Part{
								{Kind: provider.PartToolCall, ToolCall: &provider.ToolCall{ID: "c1", Name: "work", Args: map[string]any{"idx": 1}}},
								{Kind: provider.PartToolCall, ToolCall: &provider.ToolCall{ID: "c2", Name: "work", Args: map[string]any{"idx": 2}}},
								{Kind: provider.PartToolCall, ToolCall: &provider.ToolCall{ID: "c3", Name: "work", Args: map[string]any{"idx": 3}}},
							},
						},
						StopReason: provider.StopReasonToolCalls,
					}, nil
				}
				return provider.Response{
					Message:    provider.NewTextMessage(provider.RoleAssistant, "all done"),
					StopReason: provider.StopReasonEndTurn,
				}, nil
			},
		}
	}

	t.Run("sequential preserves order", func(t *testing.T) {
		var order []string
		var events []loop.Event
		tools := &mockTools{
			fn: func(ctx context.Context, call provider.ToolCall) provider.ToolResult {
				order = append(order, call.ID)
				return provider.ToolResult{CallID: call.ID, Name: call.Name, Content: map[string]any{"id": call.ID}}
			},
		}
		r, err := loop.New(makeProvider(), tools, loop.Options{
			ParallelTools: false,
			OnEvent:       func(ev loop.Event) { events = append(events, ev) },
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		res, err := r.Run(context.Background(), []provider.Message{provider.NewTextMessage(provider.RoleUser, "run 3")})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(order) != 3 || order[0] != "c1" || order[1] != "c2" || order[2] != "c3" {
			t.Fatalf("expected sequential execution [c1 c2 c3], got %v", order)
		}
		toolMsg := res.Messages[2]
		if len(toolMsg.Parts) != 3 ||
			toolMsg.Parts[0].ToolResult.CallID != "c1" ||
			toolMsg.Parts[1].ToolResult.CallID != "c2" ||
			toolMsg.Parts[2].ToolResult.CallID != "c3" {
			t.Fatalf("unexpected tool result ordering: %+v", toolMsg.Parts)
		}
		wantEvents := []loop.EventType{
			loop.EventRunStarted,
			loop.EventTurnStarted,
			loop.EventModelRequest,
			loop.EventModelResponse,
			loop.EventToolCallStart,
			loop.EventToolCallResult,
			loop.EventToolCallStart,
			loop.EventToolCallResult,
			loop.EventToolCallStart,
			loop.EventToolCallResult,
			loop.EventTurnStarted,
			loop.EventModelRequest,
			loop.EventModelResponse,
			loop.EventRunCompleted,
		}
		assertEventSequence(t, events, wantEvents)
	})

	t.Run("parallel runs concurrently and preserves deterministic result order", func(t *testing.T) {
		// Barrier proves all 3 tool calls execute concurrently; sequential execution would time out.
		var arrived atomic.Int32
		allArrived := make(chan struct{})
		// Deliberately unlocked slice inside OnEvent to verify loop serializes OnEvent under -race.
		var events []loop.Event

		tools := &mockTools{
			fn: func(ctx context.Context, call provider.ToolCall) provider.ToolResult {
				if arrived.Add(1) == 3 {
					close(allArrived)
				}
				select {
				case <-allArrived:
				case <-time.After(2 * time.Second):
					t.Errorf("tool %s timed out waiting for concurrent peers", call.ID)
				}
				// Finish in reverse order (c3 first, c1 last) to verify result ordering is independent of completion order.
				switch call.ID {
				case "c1":
					time.Sleep(20 * time.Millisecond)
				case "c2":
					time.Sleep(10 * time.Millisecond)
				}
				return provider.ToolResult{CallID: call.ID, Name: call.Name, Content: map[string]any{"id": call.ID}}
			},
		}

		r, err := loop.New(makeProvider(), tools, loop.Options{
			ParallelTools: true,
			OnEvent:       func(ev loop.Event) { events = append(events, ev) },
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		res, err := r.Run(context.Background(), []provider.Message{provider.NewTextMessage(provider.RoleUser, "run 3 parallel")})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		toolMsg := res.Messages[2]
		if len(toolMsg.Parts) != 3 ||
			toolMsg.Parts[0].ToolResult.CallID != "c1" ||
			toolMsg.Parts[1].ToolResult.CallID != "c2" ||
			toolMsg.Parts[2].ToolResult.CallID != "c3" {
			t.Fatalf("expected deterministic result order [c1 c2 c3], got %+v", toolMsg.Parts)
		}

		var starts, results int
		for _, ev := range events {
			if ev.Type == loop.EventToolCallStart {
				starts++
			}
			if ev.Type == loop.EventToolCallResult {
				results++
			}
		}
		if starts != 3 || results != 3 {
			t.Fatalf("expected 3 tool start and 3 tool result events, got %d starts and %d results", starts, results)
		}
	})
}

func TestToolErrorFedBackForRecovery(t *testing.T) {
	p := &mockProvider{
		fn: func(ctx context.Context, call int, req provider.Request) (provider.Response, error) {
			if call == 0 {
				return provider.Response{
					Message: provider.Message{
						Role: provider.RoleAssistant,
						Parts: []provider.Part{
							{Kind: provider.PartToolCall, ToolCall: &provider.ToolCall{ID: "tc-err", Name: "read_secret"}},
						},
					},
					StopReason: provider.StopReasonToolCalls,
				}, nil
			}
			toolRes := req.Messages[2].Parts[0].ToolResult
			if !toolRes.IsError || toolRes.Content["error"] != "permission denied" {
				t.Fatalf("expected IsError tool result fed back, got %+v", toolRes)
			}
			return provider.Response{
				Message:    provider.NewTextMessage(provider.RoleAssistant, "I could not access that file."),
				StopReason: provider.StopReasonEndTurn,
			}, nil
		},
	}
	tools := &mockTools{
		fn: func(ctx context.Context, call provider.ToolCall) provider.ToolResult {
			return provider.ToolResult{
				CallID:  call.ID,
				Name:    call.Name,
				Content: map[string]any{"error": "permission denied"},
				IsError: true,
			}
		},
	}

	r, err := loop.New(p, tools, loop.Options{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	res, err := r.Run(context.Background(), []provider.Message{provider.NewTextMessage(provider.RoleUser, "read secret")})
	if err != nil {
		t.Fatalf("expected graceful recovery, got error: %v", err)
	}
	if res.StopReason != loop.StopReasonCompleted {
		t.Fatalf("expected completed, got %q", res.StopReason)
	}
	if res.FinalMessage.Text() != "I could not access that file." {
		t.Fatalf("unexpected final text: %q", res.FinalMessage.Text())
	}
}

func TestMaxStepsExhaustion(t *testing.T) {
	var events []loop.Event
	p := &mockProvider{
		fn: func(ctx context.Context, call int, req provider.Request) (provider.Response, error) {
			return provider.Response{
				Message: provider.Message{
					Role: provider.RoleAssistant,
					Parts: []provider.Part{
						{Kind: provider.PartToolCall, ToolCall: &provider.ToolCall{ID: fmt.Sprintf("c-%d", call), Name: "loop"}},
					},
				},
				StopReason: provider.StopReasonToolCalls,
				Usage:      provider.Usage{InputTokens: 10, OutputTokens: 5, TotalTokens: 15},
			}, nil
		},
	}
	tools := &mockTools{
		fn: func(ctx context.Context, call provider.ToolCall) provider.ToolResult {
			return provider.ToolResult{CallID: call.ID, Name: call.Name, Content: map[string]any{"again": true}}
		},
	}

	r, err := loop.New(p, tools, loop.Options{
		MaxSteps: 2,
		OnEvent:  func(ev loop.Event) { events = append(events, ev) },
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	res, err := r.Run(context.Background(), []provider.Message{provider.NewTextMessage(provider.RoleUser, "loop forever")})
	if !errors.Is(err, loop.ErrMaxStepsReached) {
		t.Fatalf("expected ErrMaxStepsReached, got %v", err)
	}
	if res.StopReason != loop.StopReasonMaxSteps {
		t.Fatalf("expected StopReasonMaxSteps, got %q", res.StopReason)
	}
	if res.Steps != 2 {
		t.Fatalf("expected 2 steps, got %d", res.Steps)
	}
	// 1 user + 2*(assistant + tool) = 5 messages
	if len(res.Messages) != 5 {
		t.Fatalf("expected 5 messages in partial transcript, got %d", len(res.Messages))
	}
	if res.Usage != (provider.Usage{InputTokens: 20, OutputTokens: 10, TotalTokens: 30}) {
		t.Fatalf("unexpected partial usage: %+v", res.Usage)
	}
	last := events[len(events)-1]
	if last.Type != loop.EventRunCompleted || last.StopReason != loop.StopReasonMaxSteps || !errors.Is(last.Err, loop.ErrMaxStepsReached) {
		t.Fatalf("unexpected final event: %+v", last)
	}
}

func TestContextCancellationAndProviderErrors(t *testing.T) {
	t.Run("canceled before model call", func(t *testing.T) {
		var events []loop.Event
		p := &mockProvider{
			fn: func(ctx context.Context, call int, req provider.Request) (provider.Response, error) {
				t.Fatal("provider should not be called when ctx is already canceled")
				return provider.Response{}, nil
			},
		}
		r, err := loop.New(p, nil, loop.Options{
			OnEvent: func(ev loop.Event) { events = append(events, ev) },
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		res, err := r.Run(ctx, []provider.Message{provider.NewTextMessage(provider.RoleUser, "hi")})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
		if res.StopReason != loop.StopReasonCanceled {
			t.Fatalf("expected StopReasonCanceled, got %q", res.StopReason)
		}
		if res.Steps != 0 {
			t.Fatalf("expected 0 steps, got %d", res.Steps)
		}
		assertEventSequence(t, events, []loop.EventType{loop.EventRunStarted, loop.EventRunCompleted})
	})

	t.Run("deadline exceeded during provider call", func(t *testing.T) {
		var events []loop.Event
		p := &mockProvider{
			fn: func(ctx context.Context, call int, req provider.Request) (provider.Response, error) {
				return provider.Response{}, fmt.Errorf("upstream timeout: %w", context.DeadlineExceeded)
			},
		}
		r, err := loop.New(p, nil, loop.Options{
			OnEvent: func(ev loop.Event) { events = append(events, ev) },
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		res, err := r.Run(context.Background(), []provider.Message{provider.NewTextMessage(provider.RoleUser, "hi")})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected context.DeadlineExceeded, got %v", err)
		}
		if res.StopReason != loop.StopReasonCanceled {
			t.Fatalf("expected StopReasonCanceled, got %q", res.StopReason)
		}
		last := events[len(events)-1]
		if last.Type != loop.EventRunCompleted || last.StopReason != loop.StopReasonCanceled || !errors.Is(last.Err, context.DeadlineExceeded) {
			t.Fatalf("unexpected completed event: %+v", last)
		}
	})

	t.Run("non-context provider error maps to StopReasonError", func(t *testing.T) {
		boom := errors.New("provider 500")
		var events []loop.Event
		p := &mockProvider{
			fn: func(ctx context.Context, call int, req provider.Request) (provider.Response, error) {
				return provider.Response{}, boom
			},
		}
		r, err := loop.New(p, nil, loop.Options{
			OnEvent: func(ev loop.Event) { events = append(events, ev) },
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		res, err := r.Run(context.Background(), []provider.Message{provider.NewTextMessage(provider.RoleUser, "hi")})
		if !errors.Is(err, boom) {
			t.Fatalf("expected boom error, got %v", err)
		}
		if res.StopReason != loop.StopReasonError {
			t.Fatalf("expected StopReasonError, got %q", res.StopReason)
		}
		last := events[len(events)-1]
		if last.Type != loop.EventRunCompleted || last.StopReason != loop.StopReasonError || !errors.Is(last.Err, boom) {
			t.Fatalf("unexpected completed event: %+v", last)
		}
	})

	t.Run("canceled during tool execution stops before next provider turn", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		var events []loop.Event
		p := &mockProvider{
			fn: func(ctx context.Context, call int, req provider.Request) (provider.Response, error) {
				if call > 0 {
					t.Fatal("provider should not be called again after ctx canceled during tool execution")
				}
				return provider.Response{
					Message: provider.Message{
						Role: provider.RoleAssistant,
						Parts: []provider.Part{
							{Kind: provider.PartToolCall, ToolCall: &provider.ToolCall{ID: "tc-1", Name: "slow"}},
						},
					},
					StopReason: provider.StopReasonToolCalls,
				}, nil
			},
		}
		tools := &mockTools{
			fn: func(ctx context.Context, call provider.ToolCall) provider.ToolResult {
				cancel()
				return provider.ToolResult{CallID: call.ID, Name: call.Name, Content: map[string]any{"aborted": true}, IsError: true}
			},
		}

		r, err := loop.New(p, tools, loop.Options{
			MaxSteps: 1, // Even on the final step, ctx cancellation should report StopReasonCanceled rather than StopReasonMaxSteps.
			OnEvent:  func(ev loop.Event) { events = append(events, ev) },
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		res, err := r.Run(ctx, []provider.Message{provider.NewTextMessage(provider.RoleUser, "run slow")})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
		if res.StopReason != loop.StopReasonCanceled {
			t.Fatalf("expected StopReasonCanceled, got %q", res.StopReason)
		}
		if res.Steps != 1 {
			t.Fatalf("expected 1 completed step, got %d", res.Steps)
		}
		if len(res.Messages) != 3 {
			t.Fatalf("expected partial transcript of 3 messages, got %d", len(res.Messages))
		}
		assertEventSequence(t, events, []loop.EventType{
			loop.EventRunStarted,
			loop.EventTurnStarted,
			loop.EventModelRequest,
			loop.EventModelResponse,
			loop.EventToolCallStart,
			loop.EventToolCallResult,
			loop.EventRunCompleted,
		})
	})
}

func TestNilToolsHandling(t *testing.T) {
	t.Run("normal completion with nil tools", func(t *testing.T) {
		p := &mockProvider{
			fn: func(ctx context.Context, call int, req provider.Request) (provider.Response, error) {
				if req.Tools != nil {
					t.Fatalf("expected nil req.Tools when tools is nil, got %+v", req.Tools)
				}
				return provider.Response{
					Message:    provider.NewTextMessage(provider.RoleAssistant, "no tools needed"),
					StopReason: provider.StopReasonEndTurn,
				}, nil
			},
		}
		r, err := loop.New(p, nil, loop.Options{})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		res, err := r.Run(context.Background(), []provider.Message{provider.NewTextMessage(provider.RoleUser, "hi")})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res.FinalMessage.Text() != "no tools needed" {
			t.Fatalf("unexpected final message: %q", res.FinalMessage.Text())
		}
	})

	t.Run("model emits tool call when tools is nil", func(t *testing.T) {
		var events []loop.Event
		p := &mockProvider{
			fn: func(ctx context.Context, call int, req provider.Request) (provider.Response, error) {
				if call == 0 {
					return provider.Response{
						Message: provider.Message{
							Role: provider.RoleAssistant,
							Parts: []provider.Part{
								{Kind: provider.PartToolCall, ToolCall: &provider.ToolCall{ID: "tc-nil", Name: "bash"}},
							},
						},
						StopReason: provider.StopReasonToolCalls,
					}, nil
				}
				tr := req.Messages[2].Parts[0].ToolResult
				if tr == nil || !tr.IsError || tr.CallID != "tc-nil" || tr.Name != "bash" || tr.Content["error"] != "no tools are configured" {
					t.Fatalf("unexpected synthesized tool result: %+v", tr)
				}
				return provider.Response{
					Message:    provider.NewTextMessage(provider.RoleAssistant, "I have no tools available."),
					StopReason: provider.StopReasonEndTurn,
				}, nil
			},
		}
		r, err := loop.New(p, nil, loop.Options{
			OnEvent: func(ev loop.Event) { events = append(events, ev) },
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		res, err := r.Run(context.Background(), []provider.Message{provider.NewTextMessage(provider.RoleUser, "run bash")})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res.StopReason != loop.StopReasonCompleted || res.FinalMessage.Text() != "I have no tools available." {
			t.Fatalf("unexpected result: %+v", res)
		}
		assertEventSequence(t, events, []loop.EventType{
			loop.EventRunStarted,
			loop.EventTurnStarted,
			loop.EventModelRequest,
			loop.EventModelResponse,
			loop.EventToolCallStart,
			loop.EventToolCallResult,
			loop.EventTurnStarted,
			loop.EventModelRequest,
			loop.EventModelResponse,
			loop.EventRunCompleted,
		})
	})
}

func TestImmutabilityAndEventPayloadCopySafety(t *testing.T) {
	// Allocate history with spare capacity to detect accidental in-place appends.
	backing := make([]provider.Message, 1, 8)
	backing[0] = provider.NewTextMessage(provider.RoleUser, "original")
	history := backing[:1]
	temp := float32(0.4)

	p := &mockProvider{
		fn: func(ctx context.Context, call int, req provider.Request) (provider.Response, error) {
			// Verify observer mutations to Event.Request did not affect Provider.Generate input.
			if req.Model != "immutable-model" {
				t.Fatalf("req.Model was mutated: %q", req.Model)
			}
			if req.Temperature == nil || *req.Temperature != 0.4 {
				t.Fatalf("req.Temperature was mutated: %v", req.Temperature)
			}
			if req.Messages[0].Text() != "original" {
				t.Fatalf("req.Messages[0] was mutated: %q", req.Messages[0].Text())
			}
			if len(req.Tools) != 1 || req.Tools[0].Name != "echo" || req.Tools[0].Parameters["type"] != "object" {
				t.Fatalf("req.Tools was mutated: %+v", req.Tools)
			}

			if call == 0 {
				return provider.Response{
					Message: provider.Message{
						Role: provider.RoleAssistant,
						Parts: []provider.Part{
							{
								Kind: provider.PartToolCall,
								ToolCall: &provider.ToolCall{
									ID:   "tc-mut",
									Name: "echo",
									Args: map[string]any{"msg": "clean"},
								},
							},
						},
					},
					StopReason: provider.StopReasonToolCalls,
				}, nil
			}
			// Verify observer mutations did not leak into turn 2 request.
			if req.Messages[1].Parts[0].ToolCall.Args["msg"] != "clean" {
				t.Fatalf("assistant tool call args were mutated: %+v", req.Messages[1].Parts[0].ToolCall.Args)
			}
			if req.Messages[2].Parts[0].ToolResult.Content["out"] != "clean" {
				t.Fatalf("tool result content was mutated: %+v", req.Messages[2].Parts[0].ToolResult.Content)
			}
			return provider.Response{
				Message:    provider.NewTextMessage(provider.RoleAssistant, "final"),
				StopReason: provider.StopReasonEndTurn,
			}, nil
		},
	}

	tools := &mockTools{
		defs: []provider.ToolDefinition{
			{
				Name:       "echo",
				Parameters: map[string]any{"type": "object"},
			},
		},
		fn: func(ctx context.Context, call provider.ToolCall) provider.ToolResult {
			// Tool mutating its input args must not mutate transcript.
			call.Args["msg"] = "corrupted-by-tool"
			return provider.ToolResult{
				CallID:  call.ID,
				Name:    call.Name,
				Content: map[string]any{"out": "clean"},
			}
		},
	}

	r, err := loop.New(p, tools, loop.Options{
		Model:       "immutable-model",
		Temperature: &temp,
		OnEvent: func(ev loop.Event) {
			if ev.Request != nil {
				ev.Request.Model = "corrupted-model"
				if ev.Request.Temperature != nil {
					*ev.Request.Temperature = 9.9
				}
				if len(ev.Request.Messages) > 0 && len(ev.Request.Messages[0].Parts) > 0 {
					ev.Request.Messages[0].Parts[0].Text = "corrupted-request-msg"
				}
				if len(ev.Request.Tools) > 0 {
					ev.Request.Tools[0].Name = "corrupted-tool"
					ev.Request.Tools[0].Parameters["type"] = "corrupted"
				}
			}
			if ev.Response != nil && len(ev.Response.Message.Parts) > 0 {
				ev.Response.Message.Parts[0].Text = "corrupted-response"
				if ev.Response.Message.Parts[0].ToolCall != nil {
					ev.Response.Message.Parts[0].ToolCall.Args["msg"] = "corrupted-event"
				}
			}
			if ev.ToolCall != nil {
				ev.ToolCall.Args["msg"] = "corrupted-tool-call"
			}
			if ev.ToolResult != nil {
				ev.ToolResult.Content["out"] = "corrupted-tool-result"
			}
		},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	res, err := r.Run(context.Background(), history)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Mutating caller's history after Run must not affect Result.Messages.
	history[0].Parts[0].Text = "mutated-by-caller"
	if res.Messages[0].Text() != "original" {
		t.Fatalf("expected cloned initial history 'original', got %q", res.Messages[0].Text())
	}
	// Verify caller's backing array beyond len(history) was untouched.
	expanded := backing[:2]
	if expanded[1].Role != "" {
		t.Fatalf("caller backing array was mutated by Run: %+v", expanded[1])
	}
	if res.FinalMessage.Text() != "final" {
		t.Fatalf("expected final message 'final', got %q", res.FinalMessage.Text())
	}
}

func TestConcurrentRunnerRunCalls(t *testing.T) {
	p := &mockProvider{
		fn: func(ctx context.Context, call int, req provider.Request) (provider.Response, error) {
			userText := req.Messages[0].Text()
			if len(req.Messages) == 1 {
				return provider.Response{
					Message: provider.Message{
						Role: provider.RoleAssistant,
						Parts: []provider.Part{
							{Kind: provider.PartToolCall, ToolCall: &provider.ToolCall{ID: "a", Name: "echo", Args: map[string]any{"v": userText}}},
							{Kind: provider.PartToolCall, ToolCall: &provider.ToolCall{ID: "b", Name: "echo", Args: map[string]any{"v": userText}}},
						},
					},
					StopReason: provider.StopReasonToolCalls,
					Usage:      provider.Usage{InputTokens: 5, OutputTokens: 5, TotalTokens: 10},
				}, nil
			}
			got := req.Messages[2].Parts[0].ToolResult.Content["v"]
			return provider.Response{
				Message:    provider.NewTextMessage(provider.RoleAssistant, fmt.Sprintf("reply:%v", got)),
				StopReason: provider.StopReasonEndTurn,
				Usage:      provider.Usage{InputTokens: 5, OutputTokens: 5, TotalTokens: 10},
			}, nil
		},
	}

	tools := &mockTools{
		fn: func(ctx context.Context, call provider.ToolCall) provider.ToolResult {
			return provider.ToolResult{
				CallID:  call.ID,
				Name:    call.Name,
				Content: map[string]any{"v": call.Args["v"]},
			}
		},
	}

	var eventCount atomic.Int64
	r, err := loop.New(p, tools, loop.Options{
		ParallelTools: true,
		OnEvent: func(ev loop.Event) {
			eventCount.Add(1)
		},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	const workers = 16
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func(id int) {
			defer wg.Done()
			prompt := fmt.Sprintf("conv-%d", id)
			res, err := r.Run(context.Background(), []provider.Message{provider.NewTextMessage(provider.RoleUser, prompt)})
			if err != nil {
				t.Errorf("worker %d failed: %v", id, err)
				return
			}
			want := "reply:" + prompt
			if res.FinalMessage.Text() != want {
				t.Errorf("worker %d: expected %q, got %q", id, want, res.FinalMessage.Text())
			}
			if res.Steps != 2 {
				t.Errorf("worker %d: expected 2 steps, got %d", id, res.Steps)
			}
			if res.Usage.TotalTokens != 20 {
				t.Errorf("worker %d: expected 20 total tokens, got %d", id, res.Usage.TotalTokens)
			}
		}(i)
	}
	wg.Wait()

	// Each worker emits 12 events: run_started, turn1, req1, model1, 2*(start+result), turn2, req2, model2, run_completed.
	if got := eventCount.Load(); got != workers*12 {
		t.Fatalf("expected %d total events, got %d", workers*12, got)
	}
}

func assertEventSequence(t *testing.T, got []loop.Event, want []loop.EventType) {
	t.Helper()
	if len(got) != len(want) {
		types := make([]loop.EventType, len(got))
		for i, ev := range got {
			types[i] = ev.Type
		}
		t.Fatalf("event count mismatch: got %d (%v), want %d (%v)", len(got), types, len(want), want)
	}
	for i, w := range want {
		if got[i].Type != w {
			t.Fatalf("event[%d]: got %q, want %q", i, got[i].Type, w)
		}
		if got[i].Timestamp.IsZero() {
			t.Fatalf("event[%d] (%s) has zero timestamp", i, got[i].Type)
		}
	}
}
