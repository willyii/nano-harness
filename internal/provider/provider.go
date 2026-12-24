package provider

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

var (
	// ErrMissingAPIKey indicates a provider client was constructed without an API key.
	ErrMissingAPIKey = errors.New("provider: missing API key")
	// ErrEmptyMessages indicates a generation request contained no messages.
	ErrEmptyMessages = errors.New("provider: request must contain at least one message")
	// ErrInvalidRequest indicates a generation request failed validation.
	ErrInvalidRequest = errors.New("provider: invalid request")
)

// Provider executes a single non-streaming model turn.
type Provider interface {
	Generate(ctx context.Context, req Request) (Response, error)
}

// Role identifies the speaker of a conversation message.
type Role string

const (
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
	RoleTool      Role = "tool"
)

// PartKind identifies the payload type carried by a Part.
type PartKind string

const (
	PartText       PartKind = "text"
	PartThought    PartKind = "thought"
	PartToolCall   PartKind = "tool_call"
	PartToolResult PartKind = "tool_result"
)

// Part is an ordered content element within a Message.
type Part struct {
	Kind             PartKind    `json:"kind"`
	Text             string      `json:"text,omitempty"`              // populated for PartText and PartThought
	ToolCall         *ToolCall   `json:"tool_call,omitempty"`         // populated for PartToolCall
	ToolResult       *ToolResult `json:"tool_result,omitempty"`       // populated for PartToolResult
	ThoughtSignature []byte      `json:"thought_signature,omitempty"` // opaque vendor reasoning signature; echoed back verbatim on multi-turn calls
}

// ToolCall represents a model request to invoke a named tool.
type ToolCall struct {
	ID   string         `json:"id,omitempty"`
	Name string         `json:"name"`
	Args map[string]any `json:"args,omitempty"`
}

// ToolResult represents the structured output returned from a tool invocation.
type ToolResult struct {
	CallID  string         `json:"call_id,omitempty"`
	Name    string         `json:"name"`
	Content map[string]any `json:"content,omitempty"` // structured tool output payload
	IsError bool           `json:"is_error,omitempty"`
}

// Message is a single turn entry containing ordered content parts.
type Message struct {
	Role  Role   `json:"role"`
	Parts []Part `json:"parts"`
}

// ToolDefinition describes a callable tool using standard JSON Schema.
type ToolDefinition struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	Parameters  map[string]any `json:"parameters,omitempty"` // JSON Schema object (e.g., {"type": "object", "properties": ...})
}

// Request specifies inputs for a single model generation turn.
type Request struct {
	Model        string           `json:"model,omitempty"` // optional override; falls back to provider default model
	SystemPrompt string           `json:"system_prompt,omitempty"`
	Messages     []Message        `json:"messages"`
	Tools        []ToolDefinition `json:"tools,omitempty"`
	Temperature  *float32         `json:"temperature,omitempty"`
	MaxTokens    int32            `json:"max_tokens,omitempty"`
}

// StopReason describes why model generation stopped.
type StopReason string

const (
	StopReasonEndTurn   StopReason = "end_turn"
	StopReasonToolCalls StopReason = "tool_calls"
	StopReasonMaxTokens StopReason = "max_tokens"
	StopReasonSafety    StopReason = "safety"
	StopReasonUnknown   StopReason = "unknown"
)

// Usage records token counts reported by the model provider.
type Usage struct {
	InputTokens   int32 `json:"input_tokens,omitempty"`
	OutputTokens  int32 `json:"output_tokens,omitempty"`
	ThoughtTokens int32 `json:"thought_tokens,omitempty"`
	TotalTokens   int32 `json:"total_tokens,omitempty"`
}

// Response is the vendor-neutral output of a single model generation turn.
type Response struct {
	Message    Message    `json:"message"`
	StopReason StopReason `json:"stop_reason"`
	Usage      Usage      `json:"usage"`
	Model      string     `json:"model,omitempty"`
}

// NewTextMessage creates a Message containing a single PartText part.
func NewTextMessage(role Role, text string) Message {
	return Message{
		Role: role,
		Parts: []Part{
			{
				Kind: PartText,
				Text: text,
			},
		},
	}
}

// NewToolResultMessage creates a RoleTool Message containing one PartToolResult per result.
func NewToolResultMessage(results ...ToolResult) Message {
	parts := make([]Part, 0, len(results))
	for _, r := range results {
		res := r
		parts = append(parts, Part{
			Kind:       PartToolResult,
			ToolResult: &res,
		})
	}
	return Message{
		Role:  RoleTool,
		Parts: parts,
	}
}

// Text joins all PartText parts in order.
func (m Message) Text() string {
	var b strings.Builder
	for _, p := range m.Parts {
		if p.Kind == PartText {
			b.WriteString(p.Text)
		}
	}
	return b.String()
}

// Thoughts joins all PartThought parts in order.
func (m Message) Thoughts() string {
	var b strings.Builder
	for _, p := range m.Parts {
		if p.Kind == PartThought {
			b.WriteString(p.Text)
		}
	}
	return b.String()
}

// ToolCalls returns all PartToolCall payloads in order.
func (m Message) ToolCalls() []ToolCall {
	var calls []ToolCall
	for _, p := range m.Parts {
		if p.Kind == PartToolCall && p.ToolCall != nil {
			calls = append(calls, *p.ToolCall)
		}
	}
	return calls
}

// Validate checks that a Request is well-formed before sending it to a provider.
func (r Request) Validate() error {
	if len(r.Messages) == 0 {
		return ErrEmptyMessages
	}
	if r.MaxTokens < 0 {
		return fmt.Errorf("%w: max tokens must be non-negative", ErrInvalidRequest)
	}
	if r.Temperature != nil && *r.Temperature < 0 {
		return fmt.Errorf("%w: temperature must be non-negative", ErrInvalidRequest)
	}

	for i, msg := range r.Messages {
		switch msg.Role {
		case RoleUser, RoleAssistant, RoleTool:
		default:
			return fmt.Errorf("%w: message %d has invalid role %q", ErrInvalidRequest, i, msg.Role)
		}

		if len(msg.Parts) == 0 {
			return fmt.Errorf("%w: message %d must contain at least one part", ErrInvalidRequest, i)
		}

		for j, part := range msg.Parts {
			switch part.Kind {
			case PartText, PartThought:
				if part.ToolCall != nil || part.ToolResult != nil {
					return fmt.Errorf("%w: message %d part %d (%s) must not include tool payloads", ErrInvalidRequest, i, j, part.Kind)
				}
			case PartToolCall:
				if part.ToolCall == nil {
					return fmt.Errorf("%w: message %d part %d (%s) missing tool call", ErrInvalidRequest, i, j, part.Kind)
				}
				if strings.TrimSpace(part.ToolCall.Name) == "" {
					return fmt.Errorf("%w: message %d part %d (%s) missing tool name", ErrInvalidRequest, i, j, part.Kind)
				}
				if part.ToolResult != nil {
					return fmt.Errorf("%w: message %d part %d (%s) must not include tool result", ErrInvalidRequest, i, j, part.Kind)
				}
			case PartToolResult:
				if part.ToolResult == nil {
					return fmt.Errorf("%w: message %d part %d (%s) missing tool result", ErrInvalidRequest, i, j, part.Kind)
				}
				if strings.TrimSpace(part.ToolResult.Name) == "" {
					return fmt.Errorf("%w: message %d part %d (%s) missing tool name", ErrInvalidRequest, i, j, part.Kind)
				}
				if part.ToolCall != nil {
					return fmt.Errorf("%w: message %d part %d (%s) must not include tool call", ErrInvalidRequest, i, j, part.Kind)
				}
			default:
				return fmt.Errorf("%w: message %d part %d has invalid kind %q", ErrInvalidRequest, i, j, part.Kind)
			}
		}
	}

	for i, tool := range r.Tools {
		if strings.TrimSpace(tool.Name) == "" {
			return fmt.Errorf("%w: tool %d must have a name", ErrInvalidRequest, i)
		}
	}

	return nil
}
