package store

import (
	"context"
	"errors"
	"io"
	"time"

	"github.com/WillYii/nano-harness/internal/loop"
	"github.com/WillYii/nano-harness/internal/provider"
)

var (
	ErrSessionNotFound   = errors.New("store: session not found")
	ErrSessionExists     = errors.New("store: session already exists")
	ErrRunNotFound       = errors.New("store: run not found")
	ErrUnsupportedSchema = errors.New("store: unsupported database schema version")
)

type Session struct {
	ID        string
	Title     string
	WorkDir   string
	Model     string
	CreatedAt time.Time
	UpdatedAt time.Time
	RunCount  int
}

type Run struct {
	ID           string
	SessionID    string
	Model        string
	SystemPrompt string
	Tools        []provider.ToolDefinition
	Temperature  *float64
	MaxTokens    int
	StopReason   loop.StopReason
	Error        string
	Steps        int
	Usage        provider.Usage
	StartedAt    time.Time
	FinishedAt   *time.Time
}

// EventRecord mirrors trace.Record so events can be exported losslessly to RFC-0005 JSONL.
type EventRecord struct {
	SessionID  string
	RunID      string
	Seq        int
	Timestamp  time.Time
	Step       int
	Type       loop.EventType
	Request    *provider.Request
	Response   *provider.Response
	ToolCall   *provider.ToolCall
	ToolResult *provider.ToolResult
	StopReason loop.StopReason
	Error      string
}

type ListOptions struct {
	Limit   int
	Offset  int
	WorkDir string
}

type Store interface {
	io.Closer
	CreateSession(ctx context.Context, s Session) (Session, error)
	GetSession(ctx context.Context, id string) (Session, error)
	ListSessions(ctx context.Context, opts ListOptions) ([]Session, error)
	DeleteSession(ctx context.Context, id string) error

	// LoadHistory returns the active conversation history for a session, applying
	// crash-safe tail rollback if the last run stopped mid-tool execution.
	LoadHistory(ctx context.Context, sessionID string) ([]provider.Message, error)

	// BeginRun opens a RunWriter for recording a single Runner.Run execution.
	// initialMessages are any newly appended user message(s) not yet persisted in the session.
	BeginRun(ctx context.Context, sessionID string, run Run, initialMessages []provider.Message) (RunWriter, error)

	ListRuns(ctx context.Context, sessionID string) ([]Run, error)
	ListEvents(ctx context.Context, sessionID string, runID string) ([]EventRecord, error)
}

type RunWriter interface {
	RunID() string
	Record(ev loop.Event) // implements loop.EventHandler; mutex-safe, retains first error
	Err() error
	Finish(ctx context.Context, res loop.Result, runErr error) error
}
