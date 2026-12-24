package loop

import (
	"time"

	"github.com/WillYii/nano-harness/internal/provider"
)

// EventType identifies a lifecycle event emitted during a Runner.Run execution.
type EventType string

const (
	EventRunStarted     EventType = "run_started"
	EventTurnStarted    EventType = "turn_started"
	EventModelRequest   EventType = "model_request"
	EventModelResponse  EventType = "model_response"
	EventToolCallStart  EventType = "tool_call_start"
	EventToolCallResult EventType = "tool_call_result"
	EventRunCompleted   EventType = "run_completed"
)

// Event is a structured lifecycle notification emitted by Runner.Run.
type Event struct {
	Type       EventType
	Step       int
	Timestamp  time.Time
	Request    *provider.Request    // set for EventModelRequest (cloned snapshot sent to Provider.Generate)
	Response   *provider.Response   // set for EventModelResponse
	ToolCall   *provider.ToolCall   // set for EventToolCallStart
	ToolResult *provider.ToolResult // set for EventToolCallResult
	StopReason StopReason           // set for EventRunCompleted
	Err        error                // set for EventRunCompleted on error/cancel/max_steps
}

// EventHandler receives lifecycle events during a Run.
// Handlers are invoked synchronously; when ParallelTools is enabled,
// tool events are serialized so handlers do not need internal locking.
type EventHandler func(Event)
