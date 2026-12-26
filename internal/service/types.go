package service

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/WillYii/nano-harness/internal/loop"
	"github.com/WillYii/nano-harness/internal/provider"
	"github.com/WillYii/nano-harness/internal/store"
)

const (
	// DefaultRunTimeout is the default maximum execution time for a single run.
	DefaultRunTimeout = 3 * time.Minute
	// DefaultFinishTimeout is the default timeout for persisting RunWriter.Finish
	// after a run finishes, is canceled, or shuts down.
	DefaultFinishTimeout = 5 * time.Second
	// MaxSessionIDLen is the maximum allowed length of a session ID.
	MaxSessionIDLen = 128

	defaultSubscriberBuffer = 256
)

// ProviderFactory lazily constructs a provider.Provider on first run or LLM compaction.
type ProviderFactory func(ctx context.Context) (provider.Provider, error)

// ToolFactory constructs a loop.ToolExecutor scoped to workDir.
type ToolFactory func(workDir string) (loop.ToolExecutor, error)

// Options configures an in-process Service instance.
type Options struct {
	Store             store.Store     // required
	ProviderFactory   ProviderFactory // lazy; only invoked for runs and LLM summarization
	ToolFactory       ToolFactory     // defaults to tool.DefaultLocalTools
	DefaultModel      string          // default model when session/request omits model
	DefaultWorkDir    string          // default workdir when CreateSession omits workdir
	AllowedWorkDirs   []string        // when non-empty, session workdirs must resolve inside one of these roots
	ContextLimit      int             // default: compact.DefaultContextLimit
	CompactThreshold  float64         // default: compact.DefaultCompactThreshold
	DefaultMaxSteps   int             // default: loop.DefaultMaxSteps
	DefaultRunTimeout time.Duration   // default: DefaultRunTimeout (negative disables timeout)
	FinishTimeout     time.Duration   // default: DefaultFinishTimeout for RunWriter.Finish on cancel/shutdown
}

// RunState classifies the lifecycle state of a run.
type RunState string

const (
	RunStateRunning     RunState = "running"
	RunStateCompleted   RunState = "completed"
	RunStateCanceled    RunState = "canceled"
	RunStateError       RunState = "error"
	RunStateInterrupted RunState = "interrupted" // persisted row with finished_at == nil and not active in memory
)

// RunStatus pairs a persisted store.Run with its resolved lifecycle RunState.
type RunStatus struct {
	Run   store.Run
	State RunState
}

// SessionDetail aggregates a session's metadata, active run status, history count,
// compactions, and runs.
type SessionDetail struct {
	Session      store.Session
	ActiveRunID  string // empty if idle
	MessageCount int
	Compactions  []store.Compaction
	Runs         []RunStatus
}

// CreateSessionRequest specifies parameters for creating a new session.
type CreateSessionRequest struct {
	ID      string // optional; auto-generated if empty
	Title   string
	WorkDir string // defaults to Options.DefaultWorkDir
	Model   string // defaults to Options.DefaultModel
}

// StartRunRequest specifies parameters for starting an asynchronous agent run.
type StartRunRequest struct {
	Prompt          string
	Model           string        // optional override for this run
	SystemPrompt    string        // optional system prompt
	MaxSteps        int           // defaults to Options.DefaultMaxSteps
	NoTools         bool          // disable local tools for this run
	NoAutoCompact   bool          // disable automatic pre-run and mid-loop compaction
	ContextLimit    int           // optional override for this run
	Timeout         time.Duration // optional override; <= 0 uses Options.DefaultRunTimeout
	CreateIfMissing bool          // when true (used by CLI --session), auto-creates session on first run
	// Optional in-process hooks (used by CLI for --trace, --verbose, --show-thoughts):
	OnEvent   loop.EventHandler
	OnWarning func(msg string)
}

// RunHandle represents an in-flight (or recently finished) run started by StartRun.
type RunHandle struct {
	SessionID string
	RunID     string
	active    *activeRun
}

// Wait blocks until the run goroutine and RunWriter.Finish complete, or ctx is canceled.
// Canceling Wait's ctx stops waiting without canceling the underlying run.
func (h *RunHandle) Wait(ctx context.Context) (RunOutcome, error) {
	if h == nil || h.active == nil {
		return RunOutcome{}, fmt.Errorf("%w: nil run handle", ErrInvalidInput)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case <-h.active.done:
		return h.active.getOutcome(), nil
	case <-ctx.Done():
		return RunOutcome{}, ctx.Err()
	}
}

// RunOutcome summarizes the finalized outcome of a completed run.
type RunOutcome struct {
	Run      store.Run
	Result   loop.Result
	RunErr   error // error returned by loop.Runner.Run (e.g., ErrMaxStepsReached, context.Canceled)
	StoreErr error // any persistence error from RunWriter.Err() / RunWriter.Finish()
}

// CompactRequest configures manual session compaction via CompactSession.
type CompactRequest struct {
	Strategy     string // "auto" (default when empty), "prune", or "summarize"
	KeepTurns    *int   // nil uses compact.DefaultKeepTurns; 0 compacts all turns
	MaxToolBytes int    // 0 uses compact.DefaultMaxToolBytes
	Model        string // optional model override for LLM summarization
	DryRun       bool   // compute compaction plan without calling LLM or writing to store
}

// CompactResult describes the outcome (or dry-run plan) of CompactSession.
type CompactResult struct {
	SessionID            string
	CompactionID         int64
	ParentCompactionID   int64
	Strategy             string
	Model                string
	ThroughMessageID     int64
	PrunedToolResults    int
	MessageCount         int
	EstimatedInputTokens int
	TokensBefore         int
	TokensAfter          int
	Compacted            bool
	DryRun               bool
	HasActiveLLMSummary  bool
}

// EventSubscription delivers an ordered stream of store.EventRecord values for a run.
type EventSubscription struct {
	events chan store.EventRecord
	stopCh chan struct{}
	doneCh chan struct{}

	stopOnce sync.Once

	mu  sync.Mutex
	err error
}

// Events returns the read-only channel of ordered run events.
// The channel closes when the run completes, the subscription is closed/canceled,
// or the consumer falls behind (in which case Err returns ErrSlowConsumer).
func (s *EventSubscription) Events() <-chan store.EventRecord {
	if s == nil {
		return nil
	}
	return s.events
}

// Err returns any error that terminated the subscription (such as ErrSlowConsumer
// or context cancellation). It returns nil on clean completion or explicit Close.
func (s *EventSubscription) Err() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}

// Close stops the subscription and releases its background resources.
// Close is safe to call multiple times.
func (s *EventSubscription) Close() {
	if s == nil {
		return
	}
	s.stopOnce.Do(func() {
		close(s.stopCh)
	})
	<-s.doneCh
}

func (s *EventSubscription) setErr(err error) {
	if err == nil {
		return
	}
	s.mu.Lock()
	if s.err == nil {
		s.err = err
	}
	s.mu.Unlock()
}
