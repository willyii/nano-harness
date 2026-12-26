package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"unicode"

	"github.com/WillYii/nano-harness/internal/compact"
	"github.com/WillYii/nano-harness/internal/loop"
	"github.com/WillYii/nano-harness/internal/provider"
	"github.com/WillYii/nano-harness/internal/store"
	"github.com/WillYii/nano-harness/internal/tool"
	"github.com/WillYii/nano-harness/internal/trace"
)

// Service coordinates sessions, asynchronous agent runs, per-session concurrency
// locking, event subscriptions, manual compaction, and JSONL interop.
type Service struct {
	store            store.Store
	opts             Options
	toolFactory      ToolFactory
	allowedWorkDirs  []string
	subscriberBuffer int

	providerMu sync.Mutex
	provider   provider.Provider

	mu               sync.Mutex
	closed           bool
	activeBySession  map[string]*activeRun
	busySessions     map[string]struct{}
	startingSessions map[string]chan struct{}
	wg               sync.WaitGroup
}

// New constructs a Service with validated options and canonicalized AllowedWorkDirs.
func New(opts Options) (*Service, error) {
	if opts.Store == nil {
		return nil, fmt.Errorf("%w: store must not be nil", ErrInvalidInput)
	}
	if opts.ContextLimit < 0 {
		return nil, fmt.Errorf("%w: context limit must be >= 0", ErrInvalidInput)
	}
	if opts.ContextLimit == 0 {
		opts.ContextLimit = compact.DefaultContextLimit
	}
	if math.IsNaN(opts.CompactThreshold) || math.IsInf(opts.CompactThreshold, 0) {
		return nil, fmt.Errorf("%w: compact threshold must be a finite number in (0.1, 0.99]", ErrInvalidInput)
	}
	if opts.CompactThreshold == 0 {
		opts.CompactThreshold = compact.DefaultCompactThreshold
	} else if opts.CompactThreshold <= 0.1 || opts.CompactThreshold > 0.99 {
		return nil, fmt.Errorf("%w: compact threshold must be in (0.1, 0.99]", ErrInvalidInput)
	}
	if opts.DefaultMaxSteps < 0 {
		return nil, fmt.Errorf("%w: default max steps must be >= 0", ErrInvalidInput)
	}
	if opts.DefaultMaxSteps == 0 {
		opts.DefaultMaxSteps = loop.DefaultMaxSteps
	}
	if opts.DefaultRunTimeout == 0 {
		opts.DefaultRunTimeout = DefaultRunTimeout
	} else if opts.DefaultRunTimeout < 0 {
		opts.DefaultRunTimeout = 0
	}
	if opts.FinishTimeout < 0 {
		return nil, fmt.Errorf("%w: finish timeout must be >= 0", ErrInvalidInput)
	}
	if opts.FinishTimeout == 0 {
		opts.FinishTimeout = DefaultFinishTimeout
	}

	toolFactory := opts.ToolFactory
	if toolFactory == nil {
		toolFactory = func(workDir string) (loop.ToolExecutor, error) {
			return tool.DefaultLocalTools(workDir)
		}
	}

	var allowed []string
	if len(opts.AllowedWorkDirs) > 0 {
		allowed = make([]string, 0, len(opts.AllowedWorkDirs))
		seen := make(map[string]struct{}, len(opts.AllowedWorkDirs))
		for _, root := range opts.AllowedWorkDirs {
			realRoot, err := canonicalizeExistingDir(root)
			if err != nil {
				return nil, fmt.Errorf("%w: invalid allowed workdir %q: %v", ErrInvalidInput, root, err)
			}
			if _, ok := seen[realRoot]; !ok {
				seen[realRoot] = struct{}{}
				allowed = append(allowed, realRoot)
			}
		}
	}

	return &Service{
		store:            opts.Store,
		opts:             opts,
		toolFactory:      toolFactory,
		allowedWorkDirs:  allowed,
		subscriberBuffer: defaultSubscriberBuffer,
		activeBySession:  make(map[string]*activeRun),
		busySessions:     make(map[string]struct{}),
		startingSessions: make(map[string]chan struct{}),
	}, nil
}

// Close shuts down the service, waiting until all active runs terminate and flush.
func (s *Service) Close() error {
	return s.Shutdown(context.Background())
}

// Shutdown marks the service closed, cancels all in-flight runs, and waits for
// their goroutines (including bounded RunWriter.Finish persistence) until all exit
// or ctx expires. Shutdown does not close the underlying store.Store.
func (s *Service) Shutdown(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}

	s.mu.Lock()
	s.closed = true
	active := make([]*activeRun, 0, len(s.activeBySession))
	for _, ar := range s.activeBySession {
		active = append(active, ar)
	}
	s.mu.Unlock()

	for _, ar := range active {
		ar.cancel()
	}

	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()

	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// --- Sessions ---

// CreateSession validates the request, enforces AllowedWorkDirs when configured,
// and persists a new session.
func (s *Service) CreateSession(ctx context.Context, req CreateSessionRequest) (store.Session, error) {
	if s.isClosed() {
		return store.Session{}, ErrServiceClosed
	}

	var id string
	if req.ID != "" {
		validated, err := validateSessionID(req.ID)
		if err != nil {
			return store.Session{}, err
		}
		id = validated
	}

	workDir := strings.TrimSpace(req.WorkDir)
	if workDir == "" {
		workDir = strings.TrimSpace(s.opts.DefaultWorkDir)
	}
	if len(s.allowedWorkDirs) > 0 {
		resolved, err := s.validateAllowedWorkDir(workDir)
		if err != nil {
			return store.Session{}, err
		}
		workDir = resolved
	}

	model := strings.TrimSpace(req.Model)
	if model == "" {
		model = strings.TrimSpace(s.opts.DefaultModel)
	}

	sess, err := s.store.CreateSession(ctx, store.Session{
		ID:      id,
		Title:   req.Title,
		WorkDir: workDir,
		Model:   model,
	})
	if err != nil {
		return store.Session{}, mapStoreErr(err)
	}
	return sess, nil
}

// GetSession returns detailed session metadata including active run state,
// message count, compactions, and classified run statuses.
func (s *Service) GetSession(ctx context.Context, id string) (SessionDetail, error) {
	validID, err := validateSessionID(id)
	if err != nil {
		return SessionDetail{}, err
	}

	sess, err := s.store.GetSession(ctx, validID)
	if err != nil {
		return SessionDetail{}, mapStoreErr(err)
	}
	msgs, err := s.store.ListMessages(ctx, validID)
	if err != nil {
		return SessionDetail{}, mapStoreErr(err)
	}
	compactions, err := s.store.ListCompactions(ctx, validID)
	if err != nil {
		return SessionDetail{}, mapStoreErr(err)
	}

	// Read activeRunID before ListRuns, then resolve each run against both
	// pre- and post-query active state (and any in-flight StartRun publication)
	// so concurrently starting or finishing runs are never misclassified.
	activeBefore := s.activeRunID(validID)
	runs, err := s.store.ListRuns(ctx, validID)
	if err != nil {
		return SessionDetail{}, mapStoreErr(err)
	}

	statuses := make([]RunStatus, 0, len(runs))
	effectiveActiveID := ""
	for _, r := range runs {
		st, err := s.resolveRunStatus(ctx, validID, r, activeBefore)
		if err != nil {
			return SessionDetail{}, err
		}
		if st.State == RunStateRunning {
			effectiveActiveID = st.Run.ID
		}
		statuses = append(statuses, st)
	}

	return SessionDetail{
		Session:      sess,
		ActiveRunID:  effectiveActiveID,
		MessageCount: len(msgs),
		Compactions:  compactions,
		Runs:         statuses,
	}, nil
}

// ListSessions lists sessions filtered and paginated according to opts.
func (s *Service) ListSessions(ctx context.Context, opts store.ListOptions) ([]store.Session, error) {
	if opts.Limit < 0 {
		return nil, fmt.Errorf("%w: limit must be >= 0", ErrInvalidInput)
	}
	if opts.Offset < 0 {
		return nil, fmt.Errorf("%w: offset must be >= 0", ErrInvalidInput)
	}
	sessions, err := s.store.ListSessions(ctx, opts)
	if err != nil {
		return nil, mapStoreErr(err)
	}
	return sessions, nil
}

// UpdateSession updates mutable session metadata fields specified in patch.
func (s *Service) UpdateSession(ctx context.Context, id string, patch store.SessionPatch) (store.Session, error) {
	if s.isClosed() {
		return store.Session{}, ErrServiceClosed
	}
	validID, err := validateSessionID(id)
	if err != nil {
		return store.Session{}, err
	}
	sess, err := s.store.UpdateSession(ctx, validID, patch)
	if err != nil {
		return store.Session{}, mapStoreErr(err)
	}
	return sess, nil
}

// DeleteSession deletes a session if no run or mutating operation is active on it.
func (s *Service) DeleteSession(ctx context.Context, id string) error {
	validID, err := validateSessionID(id)
	if err != nil {
		return err
	}
	if err := s.reserveSession(validID); err != nil {
		return err
	}
	defer s.releaseSession(validID)

	return mapStoreErr(s.store.DeleteSession(ctx, validID))
}

// --- History & Inspection ---

// ListMessages returns the active raw message chain for sessionID.
func (s *Service) ListMessages(ctx context.Context, sessionID string) ([]store.StoredMessage, error) {
	validID, err := validateSessionID(sessionID)
	if err != nil {
		return nil, err
	}
	msgs, err := s.store.ListMessages(ctx, validID)
	if err != nil {
		return nil, mapStoreErr(err)
	}
	return msgs, nil
}

// LoadActiveContext returns the projected model-ready context for sessionID.
func (s *Service) LoadActiveContext(ctx context.Context, sessionID string) (store.ActiveContext, error) {
	validID, err := validateSessionID(sessionID)
	if err != nil {
		return store.ActiveContext{}, err
	}
	activeCtx, err := s.store.LoadActiveContext(ctx, validID)
	if err != nil {
		return store.ActiveContext{}, mapStoreErr(err)
	}
	return activeCtx, nil
}

// ListRuns returns all runs for sessionID with resolved RunState values.
func (s *Service) ListRuns(ctx context.Context, sessionID string) ([]RunStatus, error) {
	validID, err := validateSessionID(sessionID)
	if err != nil {
		return nil, err
	}
	activeBefore := s.activeRunID(validID)
	runs, err := s.store.ListRuns(ctx, validID)
	if err != nil {
		return nil, mapStoreErr(err)
	}
	out := make([]RunStatus, 0, len(runs))
	for _, r := range runs {
		st, err := s.resolveRunStatus(ctx, validID, r, activeBefore)
		if err != nil {
			return nil, err
		}
		out = append(out, st)
	}
	return out, nil
}

// GetRun retrieves a single run belonging to sessionID with its resolved RunState.
func (s *Service) GetRun(ctx context.Context, sessionID, runID string) (RunStatus, error) {
	validID, err := validateSessionID(sessionID)
	if err != nil {
		return RunStatus{}, err
	}
	runID = strings.TrimSpace(runID)
	if runID == "" {
		return RunStatus{}, fmt.Errorf("%w: run ID must not be empty", ErrInvalidInput)
	}

	activeBefore := s.activeRunID(validID)
	r, err := s.store.GetRun(ctx, validID, runID)
	if err != nil {
		return RunStatus{}, mapStoreErr(err)
	}
	return s.resolveRunStatus(ctx, validID, r, activeBefore)
}

// ListEvents returns stored event records for sessionID (and optional runID) with Seq > afterSeq.
func (s *Service) ListEvents(ctx context.Context, sessionID, runID string, afterSeq int) ([]store.EventRecord, error) {
	validID, err := validateSessionID(sessionID)
	if err != nil {
		return nil, err
	}
	if afterSeq < 0 {
		return nil, fmt.Errorf("%w: afterSeq must be >= 0", ErrInvalidInput)
	}
	records, err := s.store.ListEvents(ctx, validID, strings.TrimSpace(runID))
	if err != nil {
		return nil, mapStoreErr(err)
	}
	if afterSeq == 0 {
		return records, nil
	}
	filtered := make([]store.EventRecord, 0, len(records))
	for _, rec := range records {
		if rec.Seq > afterSeq {
			filtered = append(filtered, rec)
		}
	}
	return filtered, nil
}

// ListCompactions returns all compactions persisted for sessionID.
func (s *Service) ListCompactions(ctx context.Context, sessionID string) ([]store.Compaction, error) {
	validID, err := validateSessionID(sessionID)
	if err != nil {
		return nil, err
	}
	comps, err := s.store.ListCompactions(ctx, validID)
	if err != nil {
		return nil, mapStoreErr(err)
	}
	return comps, nil
}

// --- Compaction & JSONL Interop ---

// CompactSession performs manual compaction on sessionID while preserving exact
// auto/prune/summarize/dry-run semantics and the llm_summary shadowing guard.
func (s *Service) CompactSession(ctx context.Context, sessionID string, req CompactRequest) (CompactResult, error) {
	validID, err := validateSessionID(sessionID)
	if err != nil {
		return CompactResult{}, err
	}

	strategy := strings.ToLower(strings.TrimSpace(req.Strategy))
	if strategy == "" {
		strategy = "auto"
	}
	switch strategy {
	case "auto", "prune", "summarize":
	default:
		return CompactResult{}, fmt.Errorf("%w: invalid strategy %q (must be auto, prune, or summarize)", ErrInvalidInput, req.Strategy)
	}

	keepTurns := compact.DefaultKeepTurns
	if req.KeepTurns != nil {
		if *req.KeepTurns < 0 {
			return CompactResult{}, fmt.Errorf("%w: keep_turns must be >= 0", ErrInvalidInput)
		}
		keepTurns = *req.KeepTurns
	}

	maxToolBytes := req.MaxToolBytes
	if maxToolBytes < 0 {
		return CompactResult{}, fmt.Errorf("%w: max_tool_bytes must be > 0", ErrInvalidInput)
	}
	if maxToolBytes == 0 {
		maxToolBytes = compact.DefaultMaxToolBytes
	}

	if err := s.reserveSession(validID); err != nil {
		return CompactResult{}, err
	}
	defer s.releaseSession(validID)

	rawMsgs, err := s.store.ListMessages(ctx, validID)
	if err != nil {
		return CompactResult{}, mapStoreErr(err)
	}
	activeCtx, err := s.store.LoadActiveContext(ctx, validID)
	if err != nil {
		return CompactResult{}, mapStoreErr(err)
	}

	hasActiveLLMSummary := activeCtx.Compaction != nil && activeCtx.Compaction.Strategy == store.CompactionStrategyLLMSummary

	if strategy == "prune" {
		if hasActiveLLMSummary {
			return CompactResult{}, fmt.Errorf(
				"%w: session %q already has an active %s compaction (id=%d); use --strategy summarize or --strategy auto to avoid shadowing the existing summary",
				ErrInvalidInput,
				validID,
				store.CompactionStrategyLLMSummary,
				activeCtx.Compaction.ID,
			)
		}
		return s.compactPrune(ctx, validID, rawMsgs, activeCtx, keepTurns, maxToolBytes, req.DryRun)
	}

	if strategy == "auto" && !hasActiveLLMSummary {
		plan, err := compact.PruneToolOutputs(rawMsgs, compact.PruneOptions{
			KeepTurns:    keepTurns,
			MaxToolBytes: maxToolBytes,
		})
		if err != nil {
			return CompactResult{}, err
		}
		tokensBefore := compact.EstimateMessagesTokens(activeCtx.Messages)
		newlyPruned := computeNewlyPrunedCount(activeCtx, plan)
		savings := tokensBefore - plan.TokensAfter
		if newlyPruned > 0 && tokensBefore > 0 && savings*100 >= tokensBefore*compact.AutoPruneMinSavingsPercent {
			return s.finishPruneCompact(ctx, validID, activeCtx, plan, tokensBefore, newlyPruned, req.DryRun)
		}
	}

	return s.compactSummarize(ctx, validID, rawMsgs, activeCtx, compact.SummarizeOptions{
		Model:        strings.TrimSpace(req.Model),
		KeepTurns:    keepTurns,
		MaxToolBytes: maxToolBytes,
	}, req.DryRun, hasActiveLLMSummary)
}

func (s *Service) compactPrune(
	ctx context.Context,
	sessionID string,
	rawMsgs []store.StoredMessage,
	activeCtx store.ActiveContext,
	keepTurns int,
	maxToolBytes int,
	dryRun bool,
) (CompactResult, error) {
	plan, err := compact.PruneToolOutputs(rawMsgs, compact.PruneOptions{
		KeepTurns:    keepTurns,
		MaxToolBytes: maxToolBytes,
	})
	if err != nil {
		return CompactResult{}, err
	}
	tokensBefore := compact.EstimateMessagesTokens(activeCtx.Messages)
	newlyPruned := computeNewlyPrunedCount(activeCtx, plan)
	return s.finishPruneCompact(ctx, sessionID, activeCtx, plan, tokensBefore, newlyPruned, dryRun)
}

func (s *Service) finishPruneCompact(
	ctx context.Context,
	sessionID string,
	activeCtx store.ActiveContext,
	plan compact.PruneResult,
	tokensBefore int,
	newlyPruned int,
	dryRun bool,
) (CompactResult, error) {
	if newlyPruned == 0 {
		return CompactResult{
			SessionID:    sessionID,
			Strategy:     store.CompactionStrategyToolPrune,
			TokensBefore: tokensBefore,
			TokensAfter:  tokensBefore,
			Compacted:    false,
			DryRun:       dryRun,
		}, nil
	}

	tokensAfter := plan.TokensAfter
	var parentID int64
	if activeCtx.Compaction != nil {
		parentID = activeCtx.Compaction.ID
	}

	var compactionID int64
	if !dryRun {
		saved, err := s.store.SaveCompaction(ctx, store.Compaction{
			SessionID:          sessionID,
			ParentCompactionID: parentID,
			ThroughMessageID:   plan.ThroughMessageID,
			Strategy:           store.CompactionStrategyToolPrune,
			MetadataJSON:       plan.MetadataJSON,
			TokensBefore:       tokensBefore,
			TokensAfter:        tokensAfter,
		})
		if err != nil {
			return CompactResult{}, mapStoreErr(err)
		}
		compactionID = saved.ID
	}

	return CompactResult{
		SessionID:          sessionID,
		CompactionID:       compactionID,
		ParentCompactionID: parentID,
		Strategy:           store.CompactionStrategyToolPrune,
		ThroughMessageID:   plan.ThroughMessageID,
		PrunedToolResults:  newlyPruned,
		TokensBefore:       tokensBefore,
		TokensAfter:        tokensAfter,
		Compacted:          !dryRun,
		DryRun:             dryRun,
	}, nil
}

func (s *Service) compactSummarize(
	ctx context.Context,
	sessionID string,
	rawMsgs []store.StoredMessage,
	activeCtx store.ActiveContext,
	opts compact.SummarizeOptions,
	dryRun bool,
	hasActiveLLMSummary bool,
) (CompactResult, error) {
	plan, err := compact.PlanSummarize(rawMsgs, activeCtx.Compaction, opts)
	if err != nil {
		return CompactResult{}, err
	}

	if plan.ThroughMessageID == 0 {
		return CompactResult{
			SessionID:           sessionID,
			ParentCompactionID:  plan.ParentCompactionID,
			Strategy:            store.CompactionStrategyLLMSummary,
			TokensBefore:        plan.TokensBefore,
			TokensAfter:         plan.TokensBefore,
			Compacted:           false,
			DryRun:              dryRun,
			HasActiveLLMSummary: hasActiveLLMSummary,
		}, nil
	}

	if dryRun {
		return CompactResult{
			SessionID:            sessionID,
			ParentCompactionID:   plan.ParentCompactionID,
			Strategy:             store.CompactionStrategyLLMSummary,
			Model:                opts.Model,
			ThroughMessageID:     plan.ThroughMessageID,
			MessageCount:         plan.MessageCount,
			EstimatedInputTokens: plan.EstimatedInputTokens,
			TokensBefore:         plan.TokensBefore,
			TokensAfter:          plan.TokensBefore,
			Compacted:            false,
			DryRun:               true,
			HasActiveLLMSummary:  hasActiveLLMSummary,
		}, nil
	}

	p, err := s.getProvider(ctx)
	if err != nil {
		return CompactResult{}, err
	}

	res, err := compact.Summarize(ctx, p, rawMsgs, activeCtx.Compaction, opts)
	if err != nil {
		return CompactResult{}, err
	}
	if res.Model == "" {
		res.Model = strings.TrimSpace(s.opts.DefaultModel)
	}

	saved, err := s.store.SaveCompaction(ctx, store.Compaction{
		SessionID:          sessionID,
		ParentCompactionID: res.ParentCompactionID,
		ThroughMessageID:   res.ThroughMessageID,
		Strategy:           store.CompactionStrategyLLMSummary,
		SummaryText:        res.SummaryText,
		Model:              res.Model,
		TokensBefore:       res.TokensBefore,
		TokensAfter:        res.TokensAfter,
	})
	if err != nil {
		return CompactResult{}, mapStoreErr(err)
	}

	return CompactResult{
		SessionID:           sessionID,
		CompactionID:        saved.ID,
		ParentCompactionID:  res.ParentCompactionID,
		Strategy:            store.CompactionStrategyLLMSummary,
		Model:               res.Model,
		ThroughMessageID:    res.ThroughMessageID,
		MessageCount:        plan.MessageCount,
		TokensBefore:        res.TokensBefore,
		TokensAfter:         res.TokensAfter,
		Compacted:           true,
		DryRun:              false,
		HasActiveLLMSummary: hasActiveLLMSummary,
	}, nil
}

// ExportJSONL writes all events for sessionID in lossless RFC-0005 JSONL format.
func (s *Service) ExportJSONL(ctx context.Context, sessionID string, w io.Writer) error {
	validID, err := validateSessionID(sessionID)
	if err != nil {
		return err
	}
	if w == nil {
		return fmt.Errorf("%w: writer must not be nil", ErrInvalidInput)
	}
	return mapStoreErr(store.ExportJSONL(ctx, s.store, validID, w))
}

// ImportJSONL imports an RFC-0005 JSONL stream into a new session under sessionID.
func (s *Service) ImportJSONL(ctx context.Context, sessionID string, r io.Reader) (store.Session, error) {
	validID, err := validateSessionID(sessionID)
	if err != nil {
		return store.Session{}, err
	}
	if r == nil {
		return store.Session{}, fmt.Errorf("%w: reader must not be nil", ErrInvalidInput)
	}
	if err := s.reserveSession(validID); err != nil {
		return store.Session{}, err
	}
	defer s.releaseSession(validID)

	sess, err := store.ImportJSONL(ctx, s.store, validID, r)
	if err != nil {
		if errors.Is(err, store.ErrSessionExists) {
			return store.Session{}, mapStoreErr(err)
		}
		if errors.Is(err, trace.ErrUnsupportedSchema) || strings.Contains(err.Error(), "import jsonl line") {
			return store.Session{}, fmt.Errorf("%w: %w", ErrInvalidInput, err)
		}
		return store.Session{}, mapStoreErr(err)
	}
	return sess, nil
}

// --- Internal Helpers ---

func (s *Service) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

func (s *Service) activeRunID(sessionID string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ar := s.activeBySession[sessionID]; ar != nil {
		return ar.runID
	}
	return ""
}

func (s *Service) activeOrStarting(sessionID string) (*activeRun, chan struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.activeBySession[sessionID], s.startingSessions[sessionID]
}

// resolveRunStatus classifies a persisted run row without misclassifying a
// concurrently starting or fast-finishing run as RunStateInterrupted.
func (s *Service) resolveRunStatus(ctx context.Context, sessionID string, r store.Run, activeBefore string) (RunStatus, error) {
	if r.FinishedAt != nil {
		return classifyRun(r, false), nil
	}
	if r.ID == activeBefore {
		return classifyRun(r, true), nil
	}

	ar, startDone := s.activeOrStarting(sessionID)
	if ar != nil && ar.runID == r.ID {
		return classifyRun(r, true), nil
	}
	if startDone != nil {
		if ctx == nil {
			ctx = context.Background()
		}
		select {
		case <-startDone:
		case <-ctx.Done():
			return RunStatus{}, ctx.Err()
		}
		if s.activeRunID(sessionID) == r.ID {
			return classifyRun(r, true), nil
		}
	}

	// Re-check SQLite in case a run started and finished between the initial
	// query and our in-memory check; genuinely orphaned rows still have
	// FinishedAt == nil and classify as RunStateInterrupted.
	refreshed, err := s.store.GetRun(ctx, sessionID, r.ID)
	if err != nil {
		if errors.Is(err, store.ErrRunNotFound) || errors.Is(err, store.ErrSessionNotFound) {
			return classifyRun(r, false), nil
		}
		return RunStatus{}, mapStoreErr(err)
	}
	return classifyRun(refreshed, refreshed.ID == s.activeRunID(sessionID)), nil
}

func (s *Service) reserveSession(sessionID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrServiceClosed
	}
	if _, busy := s.busySessions[sessionID]; busy {
		return fmt.Errorf("%w: %s", ErrSessionBusy, sessionID)
	}
	s.busySessions[sessionID] = struct{}{}
	return nil
}

func (s *Service) releaseSession(sessionID string) {
	s.mu.Lock()
	delete(s.busySessions, sessionID)
	s.mu.Unlock()
}

func (s *Service) getProvider(ctx context.Context) (provider.Provider, error) {
	s.providerMu.Lock()
	defer s.providerMu.Unlock()

	if s.provider != nil {
		return s.provider, nil
	}
	if s.opts.ProviderFactory == nil {
		return nil, ErrProviderNotConfigured
	}
	p, err := s.opts.ProviderFactory(ctx)
	if err != nil {
		return nil, err
	}
	if p == nil {
		return nil, ErrProviderNotConfigured
	}
	s.provider = p
	return p, nil
}

func classifyRun(r store.Run, isActive bool) RunStatus {
	var state RunState
	if r.FinishedAt != nil {
		switch r.StopReason {
		case loop.StopReasonCanceled:
			state = RunStateCanceled
		case loop.StopReasonError:
			state = RunStateError
		default:
			if r.Error != "" {
				state = RunStateError
			} else {
				state = RunStateCompleted
			}
		}
	} else if isActive {
		state = RunStateRunning
	} else {
		state = RunStateInterrupted
	}
	return RunStatus{
		Run:   r,
		State: state,
	}
}

func validateSessionID(raw string) (string, error) {
	id := strings.TrimSpace(raw)
	if id == "" {
		return "", fmt.Errorf("%w: session ID must not be empty", ErrInvalidInput)
	}
	if len(id) > MaxSessionIDLen {
		return "", fmt.Errorf("%w: session ID exceeds maximum length of %d characters", ErrInvalidInput, MaxSessionIDLen)
	}
	for _, r := range id {
		if unicode.IsControl(r) {
			return "", fmt.Errorf("%w: session ID must not contain control characters", ErrInvalidInput)
		}
	}
	return id, nil
}

func canonicalizeExistingDir(dir string) (string, error) {
	trimmed := strings.TrimSpace(dir)
	if trimmed == "" {
		return "", errors.New("directory must not be empty")
	}
	absPath, err := filepath.Abs(trimmed)
	if err != nil {
		return "", err
	}
	realPath, err := filepath.EvalSymlinks(absPath)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(realPath)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", fmt.Errorf("path is not a directory: %s", dir)
	}
	return realPath, nil
}

func (s *Service) validateAllowedWorkDir(workDir string) (string, error) {
	trimmed := strings.TrimSpace(workDir)
	if trimmed == "" {
		return "", fmt.Errorf("%w: workdir is required when allowed workdirs are configured", ErrWorkDirNotAllowed)
	}
	absPath, err := filepath.Abs(trimmed)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrWorkDirNotAllowed, err)
	}

	realPath, err := filepath.EvalSymlinks(absPath)
	if err != nil {
		// If the entry itself is a broken symlink, treat as disallowed escape.
		if linfo, lerr := os.Lstat(absPath); lerr == nil && linfo.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("%w: %s", ErrWorkDirNotAllowed, workDir)
		}
		// Resolve deepest existing ancestor to distinguish outside-root paths
		// (ErrWorkDirNotAllowed) from missing paths inside an allowed root (ErrInvalidInput).
		if !isPathUnderAllowedRoots(s.allowedWorkDirs, absPath) {
			return "", fmt.Errorf("%w: %s", ErrWorkDirNotAllowed, workDir)
		}
		return "", fmt.Errorf("%w: workdir does not exist: %s", ErrInvalidInput, workDir)
	}

	if !isWithinAny(s.allowedWorkDirs, realPath) {
		return "", fmt.Errorf("%w: %s", ErrWorkDirNotAllowed, workDir)
	}

	info, err := os.Stat(realPath)
	if err != nil {
		return "", fmt.Errorf("%w: stat workdir: %v", ErrInvalidInput, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%w: workdir is not a directory: %s", ErrInvalidInput, workDir)
	}
	return realPath, nil
}

func isPathUnderAllowedRoots(roots []string, absPath string) bool {
	cur := filepath.Clean(absPath)
	var suffix []string
	for {
		resolved, err := filepath.EvalSymlinks(cur)
		if err == nil {
			parts := make([]string, 0, len(suffix)+1)
			parts = append(parts, resolved)
			for i := len(suffix) - 1; i >= 0; i-- {
				parts = append(parts, suffix[i])
			}
			candidate := filepath.Join(parts...)
			return isWithinAny(roots, candidate)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return false
		}
		suffix = append(suffix, filepath.Base(cur))
		cur = parent
	}
}

func isWithinAny(roots []string, target string) bool {
	for _, root := range roots {
		if isWithin(root, target) {
			return true
		}
	}
	return false
}

func isWithin(root, target string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

func computeNewlyPrunedCount(activeCtx store.ActiveContext, plan compact.PruneResult) int {
	if plan.PrunedCount <= 0 || plan.ThroughMessageID <= 0 {
		return 0
	}
	if activeCtx.Compaction == nil {
		return plan.PrunedCount
	}
	return countNewlyPrunedToolResults(activeCtx.Messages, plan.Messages)
}

func countNewlyPrunedToolResults(before, after []provider.Message) int {
	if len(before) != len(after) {
		return 0
	}
	count := 0
	for i := range before {
		if len(before[i].Parts) != len(after[i].Parts) {
			continue
		}
		for j := range before[i].Parts {
			bp := before[i].Parts[j]
			ap := after[i].Parts[j]
			if bp.Kind == provider.PartToolResult && ap.Kind == provider.PartToolResult && bp.ToolResult != nil && ap.ToolResult != nil {
				if ap.ToolResult.Content["pruned"] == true && !reflect.DeepEqual(bp.ToolResult.Content, ap.ToolResult.Content) {
					count++
				}
			}
		}
	}
	return count
}
