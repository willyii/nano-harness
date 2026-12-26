package loop

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/WillYii/nano-harness/internal/provider"
)

var (
	// ErrNilProvider indicates New was called with a nil Provider.
	ErrNilProvider = errors.New("loop: provider must not be nil")
	// ErrEmptyHistory indicates Run was called with an empty initial message slice.
	ErrEmptyHistory = errors.New("loop: initial history must contain at least one message")
	// ErrMaxStepsReached indicates the loop exhausted MaxSteps without a final response.
	ErrMaxStepsReached = errors.New("loop: reached maximum step limit")
)

// ToolExecutor exposes callable tools to the agent loop.
// Concrete registries (such as internal/tool.Registry in RFC-0004) satisfy this
// interface implicitly without importing internal/loop.
type ToolExecutor interface {
	Definitions() []provider.ToolDefinition
	Execute(ctx context.Context, call provider.ToolCall) provider.ToolResult
}

// CompactionMeta carries loop state into a Compactor invocation.
type CompactionMeta struct {
	Step      int
	LastUsage provider.Usage // usage from the most recent model response (zero before step 1)
}

// Compactor optionally compacts the in-flight conversation messages before the
// next model request (pre-run with Step=0, and mid-loop after tool results are
// appended). Returning info == nil indicates no compaction was applied.
type Compactor interface {
	Compact(ctx context.Context, messages []provider.Message, meta CompactionMeta) (next []provider.Message, info *CompactionInfo, err error)
}

// DefaultMaxSteps is the default turn limit applied when Options.MaxSteps <= 0.
const DefaultMaxSteps = 15

// StopReason describes why a Runner.Run invocation terminated.
type StopReason string

const (
	StopReasonCompleted StopReason = "completed"
	StopReasonMaxSteps  StopReason = "max_steps"
	StopReasonMaxTokens StopReason = "max_tokens"
	StopReasonSafety    StopReason = "safety"
	StopReasonCanceled  StopReason = "canceled"
	StopReasonError     StopReason = "error"
)

// Options configures a Runner.
type Options struct {
	Model         string
	SystemPrompt  string
	MaxSteps      int  // defaults to DefaultMaxSteps (15) when <= 0
	ParallelTools bool // execute multiple tool calls in a single turn concurrently
	Temperature   *float32
	MaxTokens     int32
	OnEvent       EventHandler // optional observer callback
	Compactor     Compactor    // optional pre-run & mid-loop context compactor
}

// Result holds the outcome and full transcript of a Runner.Run execution.
type Result struct {
	FinalMessage provider.Message
	Messages     []provider.Message // full transcript (cloned initial history + all loop turns)
	Steps        int
	StopReason   StopReason
	Usage        provider.Usage // summed across all model turns
}

// Runner orchestrates multi-turn agent loops. It is immutable after New and
// safe for concurrent Run invocations across goroutines.
type Runner struct {
	provider provider.Provider
	tools    ToolExecutor
	opts     Options
}

// New constructs a Runner with the given provider, optional tool executor, and options.
func New(p provider.Provider, tools ToolExecutor, opts Options) (*Runner, error) {
	if p == nil {
		return nil, ErrNilProvider
	}
	if opts.MaxSteps <= 0 {
		opts.MaxSteps = DefaultMaxSteps
	}
	if opts.Temperature != nil {
		temp := *opts.Temperature
		opts.Temperature = &temp
	}
	return &Runner{
		provider: p,
		tools:    tools,
		opts:     opts,
	}, nil
}

// Run executes the multi-turn agent loop starting from history.
// The caller's history slice is cloned and never mutated.
func (r *Runner) Run(ctx context.Context, history []provider.Message) (Result, error) {
	if len(history) == 0 {
		return Result{}, ErrEmptyHistory
	}

	messages := cloneMessages(history)
	var totalUsage provider.Usage
	completedSteps := 0

	var eventMu sync.Mutex
	emit := func(ev Event) {
		if r.opts.OnEvent == nil {
			return
		}
		ev.Timestamp = time.Now()
		eventMu.Lock()
		defer eventMu.Unlock()
		r.opts.OnEvent(ev)
	}

	emit(Event{
		Type: EventRunStarted,
		Step: 0,
	})

	if r.opts.Compactor != nil {
		if err := ctx.Err(); err != nil {
			res := Result{
				Messages:   messages,
				Steps:      completedSteps,
				StopReason: StopReasonCanceled,
				Usage:      totalUsage,
			}
			emit(Event{
				Type:       EventRunCompleted,
				Step:       completedSteps,
				StopReason: StopReasonCanceled,
				Err:        err,
			})
			return res, err
		}
		next, info, err := r.opts.Compactor.Compact(ctx, cloneMessages(messages), CompactionMeta{Step: 0})
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
				cancelErr := ctx.Err()
				if cancelErr == nil {
					cancelErr = err
				}
				res := Result{
					Messages:   messages,
					Steps:      completedSteps,
					StopReason: StopReasonCanceled,
					Usage:      totalUsage,
				}
				emit(Event{
					Type:       EventRunCompleted,
					Step:       completedSteps,
					StopReason: StopReasonCanceled,
					Err:        cancelErr,
				})
				return res, cancelErr
			}
		} else if info != nil && len(next) > 0 {
			messages = cloneMessages(next)
			infoCopy := *info
			emit(Event{
				Type:       EventContextCompacted,
				Step:       0,
				Compaction: &infoCopy,
			})
		}
	}

	for step := 1; step <= r.opts.MaxSteps; step++ {
		if err := ctx.Err(); err != nil {
			res := Result{
				Messages:   messages,
				Steps:      completedSteps,
				StopReason: StopReasonCanceled,
				Usage:      totalUsage,
			}
			emit(Event{
				Type:       EventRunCompleted,
				Step:       completedSteps,
				StopReason: StopReasonCanceled,
				Err:        err,
			})
			return res, err
		}

		emit(Event{
			Type: EventTurnStarted,
			Step: step,
		})

		req := r.buildRequest(messages)
		reqCopy := cloneRequest(req)
		emit(Event{
			Type:    EventModelRequest,
			Step:    step,
			Request: &reqCopy,
		})

		resp, err := r.provider.Generate(ctx, req)
		if err != nil {
			reason := stopReasonForError(ctx, err)
			res := Result{
				Messages:   messages,
				Steps:      completedSteps,
				StopReason: reason,
				Usage:      totalUsage,
			}
			emit(Event{
				Type:       EventRunCompleted,
				Step:       step,
				StopReason: reason,
				Err:        err,
			})
			return res, err
		}

		completedSteps = step
		addUsage(&totalUsage, resp.Usage)
		messages = append(messages, cloneMessage(resp.Message))

		respCopy := cloneResponse(resp)
		emit(Event{
			Type:     EventModelResponse,
			Step:     step,
			Response: &respCopy,
		})

		calls := resp.Message.ToolCalls()
		if len(calls) == 0 {
			reason := mapProviderStopReason(resp.StopReason)
			res := Result{
				FinalMessage: cloneMessage(resp.Message),
				Messages:     messages,
				Steps:        completedSteps,
				StopReason:   reason,
				Usage:        totalUsage,
			}
			emit(Event{
				Type:       EventRunCompleted,
				Step:       step,
				StopReason: reason,
			})
			return res, nil
		}

		results := r.executeTools(ctx, step, calls, emit)
		messages = append(messages, provider.NewToolResultMessage(results...))

		if err := ctx.Err(); err != nil {
			res := Result{
				Messages:   messages,
				Steps:      completedSteps,
				StopReason: StopReasonCanceled,
				Usage:      totalUsage,
			}
			emit(Event{
				Type:       EventRunCompleted,
				Step:       step,
				StopReason: StopReasonCanceled,
				Err:        err,
			})
			return res, err
		}

		if r.opts.Compactor != nil && step < r.opts.MaxSteps {
			next, info, err := r.opts.Compactor.Compact(ctx, cloneMessages(messages), CompactionMeta{
				Step:      step,
				LastUsage: resp.Usage,
			})
			if err != nil {
				if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
					cancelErr := ctx.Err()
					if cancelErr == nil {
						cancelErr = err
					}
					res := Result{
						Messages:   messages,
						Steps:      completedSteps,
						StopReason: StopReasonCanceled,
						Usage:      totalUsage,
					}
					emit(Event{
						Type:       EventRunCompleted,
						Step:       step,
						StopReason: StopReasonCanceled,
						Err:        cancelErr,
					})
					return res, cancelErr
				}
			} else if info != nil && len(next) > 0 {
				messages = cloneMessages(next)
				infoCopy := *info
				emit(Event{
					Type:       EventContextCompacted,
					Step:       step,
					Compaction: &infoCopy,
				})
			}
		}
	}

	res := Result{
		Messages:   messages,
		Steps:      completedSteps,
		StopReason: StopReasonMaxSteps,
		Usage:      totalUsage,
	}
	emit(Event{
		Type:       EventRunCompleted,
		Step:       completedSteps,
		StopReason: StopReasonMaxSteps,
		Err:        ErrMaxStepsReached,
	})
	return res, ErrMaxStepsReached
}

func (r *Runner) buildRequest(messages []provider.Message) provider.Request {
	req := provider.Request{
		Model:        r.opts.Model,
		SystemPrompt: r.opts.SystemPrompt,
		Messages:     cloneMessages(messages),
		MaxTokens:    r.opts.MaxTokens,
	}
	if r.opts.Temperature != nil {
		temp := *r.opts.Temperature
		req.Temperature = &temp
	}
	if r.tools != nil {
		req.Tools = r.tools.Definitions()
	}
	return req
}

func (r *Runner) executeTools(ctx context.Context, step int, calls []provider.ToolCall, emit func(Event)) []provider.ToolResult {
	results := make([]provider.ToolResult, len(calls))
	if !r.opts.ParallelTools || len(calls) == 1 {
		for i, call := range calls {
			results[i] = r.runToolCall(ctx, step, call, emit)
		}
		return results
	}

	var wg sync.WaitGroup
	wg.Add(len(calls))
	for i, call := range calls {
		go func(idx int, tc provider.ToolCall) {
			defer wg.Done()
			results[idx] = r.runToolCall(ctx, step, tc, emit)
		}(i, call)
	}
	wg.Wait()
	return results
}

func (r *Runner) runToolCall(ctx context.Context, step int, call provider.ToolCall, emit func(Event)) provider.ToolResult {
	callCopy := cloneToolCall(call)
	emit(Event{
		Type:     EventToolCallStart,
		Step:     step,
		ToolCall: &callCopy,
	})

	var res provider.ToolResult
	if r.tools == nil {
		res = provider.ToolResult{
			CallID:  call.ID,
			Name:    call.Name,
			Content: map[string]any{"error": "no tools are configured"},
			IsError: true,
		}
	} else {
		res = r.tools.Execute(ctx, cloneToolCall(call))
	}

	resCopy := cloneToolResult(res)
	emit(Event{
		Type:       EventToolCallResult,
		Step:       step,
		ToolResult: &resCopy,
	})
	return res
}

func mapProviderStopReason(reason provider.StopReason) StopReason {
	switch reason {
	case provider.StopReasonMaxTokens:
		return StopReasonMaxTokens
	case provider.StopReasonSafety:
		return StopReasonSafety
	default:
		return StopReasonCompleted
	}
}

func stopReasonForError(ctx context.Context, err error) StopReason {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
		return StopReasonCanceled
	}
	return StopReasonError
}

func addUsage(total *provider.Usage, delta provider.Usage) {
	total.InputTokens += delta.InputTokens
	total.OutputTokens += delta.OutputTokens
	total.ThoughtTokens += delta.ThoughtTokens
	total.TotalTokens += delta.TotalTokens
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

func cloneRequest(req provider.Request) provider.Request {
	out := provider.Request{
		Model:        req.Model,
		SystemPrompt: req.SystemPrompt,
		Messages:     cloneMessages(req.Messages),
		Tools:        cloneToolDefinitions(req.Tools),
		MaxTokens:    req.MaxTokens,
	}
	if req.Temperature != nil {
		temp := *req.Temperature
		out.Temperature = &temp
	}
	return out
}

func cloneToolDefinitions(defs []provider.ToolDefinition) []provider.ToolDefinition {
	if defs == nil {
		return nil
	}
	out := make([]provider.ToolDefinition, len(defs))
	for i, d := range defs {
		out[i] = provider.ToolDefinition{
			Name:        d.Name,
			Description: d.Description,
			Parameters:  cloneMap(d.Parameters),
		}
	}
	return out
}

func cloneResponse(resp provider.Response) provider.Response {
	return provider.Response{
		Message:    cloneMessage(resp.Message),
		StopReason: resp.StopReason,
		Usage:      resp.Usage,
		Model:      resp.Model,
	}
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
