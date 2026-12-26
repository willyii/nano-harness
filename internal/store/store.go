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

const (
	CompactionStrategyToolPrune  = "tool_prune"
	CompactionStrategyLLMSummary = "llm_summary"
)

type StoredMessage struct {
	ID        int64
	RunID     string
	ParentID  int64
	Seq       int
	Message   provider.Message
	CreatedAt time.Time
}

type Compaction struct {
	ID                 int64
	SessionID          string
	ParentCompactionID int64
	ThroughMessageID   int64
	Strategy           string
	SummaryText        string
	Model              string
	MetadataJSON       string
	TokensBefore       int
	TokensAfter        int
	CreatedAt          time.Time
}

type ActiveContext struct {
	Messages     []provider.Message // model-ready context with latest compaction applied
	Compaction   *Compaction        // nil if no compaction applies to active branch
	TailMessages []StoredMessage    // verbatim raw messages after ThroughMessageID
	RawCount     int                // total raw messages on active chain
	LastRawRole  provider.Role      // role of last raw message (for resume validation)
}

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
	Compaction *loop.CompactionInfo
	StopReason loop.StopReason
	Error      string
}

type ListOptions struct {
	Limit   int
	Offset  int
	WorkDir string
}

type SessionPatch struct {
	Title *string
	Model *string
}

type Store interface {
	io.Closer
	CreateSession(ctx context.Context, s Session) (Session, error)
	GetSession(ctx context.Context, id string) (Session, error)
	ListSessions(ctx context.Context, opts ListOptions) ([]Session, error)
	UpdateSession(ctx context.Context, id string, patch SessionPatch) (Session, error)
	DeleteSession(ctx context.Context, id string) error

	// LoadHistory returns the active conversation history for a session, applying
	// crash-safe tail rollback if the last run stopped mid-tool execution.
	LoadHistory(ctx context.Context, sessionID string) ([]provider.Message, error)

	// ListMessages returns the active raw message chain with DB IDs (after crash-safe tail rollback).
	ListMessages(ctx context.Context, sessionID string) ([]StoredMessage, error)

	// LoadActiveContext loads the raw active chain, selects the deepest Compaction
	// whose through_message_id is on the chain, and projects the model-ready Messages.
	LoadActiveContext(ctx context.Context, sessionID string) (ActiveContext, error)

	// SaveCompaction validates through_message_id belongs to sessionID and persists the checkpoint.
	SaveCompaction(ctx context.Context, c Compaction) (Compaction, error)

	// ListCompactions returns all compactions for a session ordered by id ASC.
	ListCompactions(ctx context.Context, sessionID string) ([]Compaction, error)

	// BeginRun opens a RunWriter for recording a single Runner.Run execution.
	// initialMessages are any newly appended user message(s) not yet persisted in the session.
	BeginRun(ctx context.Context, sessionID string, run Run, initialMessages []provider.Message) (RunWriter, error)

	ListRuns(ctx context.Context, sessionID string) ([]Run, error)
	GetRun(ctx context.Context, sessionID, runID string) (Run, error)
	ListEvents(ctx context.Context, sessionID string, runID string) ([]EventRecord, error)
}

type RunWriter interface {
	RunID() string
	Record(ev loop.Event) // implements loop.EventHandler; mutex-safe, retains first error
	Err() error
	Finish(ctx context.Context, res loop.Result, runErr error) error
}
