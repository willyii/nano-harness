package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/WillYii/nano-harness/internal/compact"
	"github.com/WillYii/nano-harness/internal/loop"
	"github.com/WillYii/nano-harness/internal/provider"
	"github.com/WillYii/nano-harness/internal/store"
)

type liveSubscriber struct {
	ch chan store.EventRecord

	mu  sync.Mutex
	err error
}

func (ls *liveSubscriber) setErr(err error) {
	ls.mu.Lock()
	if ls.err == nil {
		ls.err = err
	}
	ls.mu.Unlock()
}

func (ls *liveSubscriber) getErr() error {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	return ls.err
}

type activeRun struct {
	sessionID  string
	runID      string
	initialRun store.Run
	cancel     context.CancelFunc
	done       chan struct{}

	mu       sync.Mutex
	nextSeq  int
	buffer   []store.EventRecord
	subs     map[*liveSubscriber]struct{}
	finished bool
	outcome  RunOutcome
}

func newActiveRun(sessionID, runID string, initialRun store.Run, cancel context.CancelFunc) *activeRun {
	return &activeRun{
		sessionID:  sessionID,
		runID:      runID,
		initialRun: initialRun,
		cancel:     cancel,
		done:       make(chan struct{}),
		subs:       make(map[*liveSubscriber]struct{}),
	}
}

func (ar *activeRun) allocSeq() int {
	ar.mu.Lock()
	ar.nextSeq++
	seq := ar.nextSeq
	ar.mu.Unlock()
	return seq
}

func (ar *activeRun) publish(rec store.EventRecord) {
	ar.mu.Lock()
	defer ar.mu.Unlock()

	ar.buffer = append(ar.buffer, rec)
	for ls := range ar.subs {
		select {
		case ls.ch <- rec:
		default:
			ls.setErr(ErrSlowConsumer)
			close(ls.ch)
			delete(ar.subs, ls)
		}
	}
}

func (ar *activeRun) finish(outcome RunOutcome, finalEvent *store.EventRecord) {
	ar.mu.Lock()
	defer ar.mu.Unlock()

	ar.outcome = outcome
	if finalEvent != nil {
		ar.buffer = append(ar.buffer, *finalEvent)
		for ls := range ar.subs {
			select {
			case ls.ch <- *finalEvent:
			default:
				ls.setErr(ErrSlowConsumer)
				close(ls.ch)
				delete(ar.subs, ls)
			}
		}
	}

	ar.finished = true
	for ls := range ar.subs {
		close(ls.ch)
		delete(ar.subs, ls)
	}
	close(ar.done)
}

func (ar *activeRun) getOutcome() RunOutcome {
	ar.mu.Lock()
	defer ar.mu.Unlock()
	return ar.outcome
}

func (ar *activeRun) snapshotAndSubscribe(afterSeq int, bufSize int) ([]store.EventRecord, *liveSubscriber) {
	ar.mu.Lock()
	defer ar.mu.Unlock()

	snapshot := make([]store.EventRecord, 0, len(ar.buffer))
	for _, rec := range ar.buffer {
		if rec.Seq > afterSeq {
			snapshot = append(snapshot, rec)
		}
	}

	if ar.finished {
		return snapshot, nil
	}

	ls := &liveSubscriber{
		ch: make(chan store.EventRecord, bufSize),
	}
	ar.subs[ls] = struct{}{}
	return snapshot, ls
}

func (ar *activeRun) unsubscribe(ls *liveSubscriber) {
	ar.mu.Lock()
	delete(ar.subs, ls)
	ar.mu.Unlock()
}

// StartRun performs synchronous preflight validation, opens the SQLite run record
// via store.BeginRun, and dispatches the agent loop in a detached background goroutine.
func (s *Service) StartRun(ctx context.Context, sessionID string, req StartRunRequest) (*RunHandle, error) {
	validID, err := validateSessionID(sessionID)
	if err != nil {
		return nil, err
	}
	if req.MaxSteps < 0 {
		return nil, fmt.Errorf("%w: max_steps must be >= 0", ErrInvalidInput)
	}
	if req.ContextLimit < 0 {
		return nil, fmt.Errorf("%w: context_limit must be >= 0", ErrInvalidInput)
	}

	maxSteps := req.MaxSteps
	if maxSteps == 0 {
		maxSteps = s.opts.DefaultMaxSteps
	}
	contextLimit := req.ContextLimit
	if contextLimit == 0 {
		contextLimit = s.opts.ContextLimit
	}
	timeout := req.Timeout
	if timeout <= 0 {
		timeout = s.opts.DefaultRunTimeout
	}

	if err := s.reserveSession(validID); err != nil {
		return nil, err
	}

	started := false
	defer func() {
		if !started {
			s.releaseSession(validID)
		}
	}()

	var (
		sess          store.Session
		isNewSession  bool
		history       []provider.Message
		hasRawHistory bool
		lastRawRole   provider.Role
	)

	sess, err = s.store.GetSession(ctx, validID)
	if err != nil {
		if errors.Is(err, store.ErrSessionNotFound) {
			if !req.CreateIfMissing {
				return nil, mapStoreErr(err)
			}
			if req.Prompt == "" {
				return nil, fmt.Errorf("%w: prompt is required when starting a new session", ErrInvalidInput)
			}
			isNewSession = true
		} else {
			return nil, mapStoreErr(err)
		}
	} else {
		activeCtx, err := s.store.LoadActiveContext(ctx, validID)
		if err != nil {
			return nil, mapStoreErr(err)
		}
		history = activeCtx.Messages
		hasRawHistory = activeCtx.RawCount > 0
		lastRawRole = activeCtx.LastRawRole
	}

	var initialMessages []provider.Message
	if req.Prompt != "" {
		userMsg := provider.NewTextMessage(provider.RoleUser, req.Prompt)
		history = append(history, userMsg)
		initialMessages = []provider.Message{userMsg}
	} else {
		if !hasRawHistory {
			return nil, fmt.Errorf("%w: prompt is required when starting a new session", ErrInvalidInput)
		}
		if lastRawRole != provider.RoleTool && lastRawRole != provider.RoleUser {
			return nil, fmt.Errorf("%w: session already ended with an assistant reply; pass a prompt to continue", ErrInvalidInput)
		}
	}

	workDir := strings.TrimSpace(sess.WorkDir)
	if isNewSession || workDir == "" {
		workDir = strings.TrimSpace(s.opts.DefaultWorkDir)
	}
	if len(s.allowedWorkDirs) > 0 && (isNewSession || !req.NoTools) {
		resolved, err := s.validateAllowedWorkDir(workDir)
		if err != nil {
			return nil, err
		}
		workDir = resolved
	}

	effectiveModel := strings.TrimSpace(req.Model)
	if effectiveModel == "" && !isNewSession {
		effectiveModel = strings.TrimSpace(sess.Model)
	}
	if effectiveModel == "" {
		effectiveModel = strings.TrimSpace(s.opts.DefaultModel)
	}

	p, err := s.getProvider(ctx)
	if err != nil {
		return nil, err
	}

	var tools loop.ToolExecutor
	if !req.NoTools {
		tools, err = s.toolFactory(workDir)
		if err != nil {
			return nil, err
		}
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.isClosed() {
		return nil, ErrServiceClosed
	}

	if isNewSession {
		created, err := s.store.CreateSession(ctx, store.Session{
			ID:      validID,
			WorkDir: workDir,
			Model:   effectiveModel,
		})
		if err != nil {
			return nil, mapStoreErr(err)
		}
		sess = created
	}

	initialRun := store.Run{
		SessionID:    validID,
		Model:        effectiveModel,
		SystemPrompt: req.SystemPrompt,
		StartedAt:    time.Now().UTC(),
	}
	if tools != nil {
		initialRun.Tools = tools.Definitions()
	}

	// Publish a per-session startDone barrier before BeginRun inserts the
	// unfinished runs row so concurrent GetSession/ListRuns/GetRun/CancelRun/
	// SubscribeRun callers wait for activeBySession publication rather than
	// observing a transiently unpublished row.
	startDone := make(chan struct{})
	startClosed := false
	finishStartBarrier := func() {
		if startClosed {
			return
		}
		startClosed = true
		delete(s.startingSessions, validID)
		close(startDone)
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, ErrServiceClosed
	}
	s.startingSessions[validID] = startDone
	s.mu.Unlock()

	defer func() {
		if !startClosed {
			s.mu.Lock()
			finishStartBarrier()
			s.mu.Unlock()
		}
	}()

	runWriter, err := s.store.BeginRun(ctx, validID, initialRun, initialMessages)
	if err != nil {
		return nil, mapStoreErr(err)
	}
	runID := runWriter.RunID()
	initialRun.ID = runID

	var (
		runCtx    context.Context
		runCancel context.CancelFunc
	)
	if timeout > 0 {
		runCtx, runCancel = context.WithTimeout(context.Background(), timeout)
	} else {
		runCtx, runCancel = context.WithCancel(context.Background())
	}

	ar := newActiveRun(validID, runID, initialRun, runCancel)

	// Atomically verify the service has not closed, publish ar in activeBySession,
	// close the startDone barrier, and increment s.wg so Shutdown can never race
	// with WaitGroup.Wait.
	s.mu.Lock()
	if s.closed {
		finishStartBarrier()
		s.mu.Unlock()
		runCancel()
		finishCtx, finishCancel := context.WithTimeout(context.Background(), s.opts.FinishTimeout)
		_ = runWriter.Finish(finishCtx, loop.Result{StopReason: loop.StopReasonCanceled}, ErrServiceClosed)
		finishCancel()
		return nil, ErrServiceClosed
	}
	s.activeBySession[validID] = ar
	s.wg.Add(1)
	started = true
	finishStartBarrier()
	s.mu.Unlock()

	go s.executeRun(ar, runCtx, p, tools, runWriter, history, effectiveModel, req.SystemPrompt, maxSteps, contextLimit, req)

	return &RunHandle{
		SessionID: validID,
		RunID:     runID,
		active:    ar,
	}, nil
}

func (s *Service) executeRun(
	ar *activeRun,
	runCtx context.Context,
	p provider.Provider,
	tools loop.ToolExecutor,
	runWriter store.RunWriter,
	history []provider.Message,
	model string,
	systemPrompt string,
	maxSteps int,
	contextLimit int,
	req StartRunRequest,
) {
	defer s.wg.Done()
	defer ar.cancel()

	var (
		pendingCompleted *store.EventRecord
		lastStep         int
	)

	onEvent := func(ev loop.Event) {
		if ev.Timestamp.IsZero() {
			ev.Timestamp = time.Now().UTC()
		} else {
			ev.Timestamp = ev.Timestamp.UTC()
		}
		lastStep = ev.Step

		if ev.Type == loop.EventRunCompleted {
			// Invoke caller hook before persisting EventRunCompleted so a panic
			// inside req.OnEvent does not leave a mismatched StopReasonCompleted
			// row in SQLite events alongside a StopReasonError row in runs.
			if req.OnEvent != nil {
				req.OnEvent(ev)
			}
			runWriter.Record(ev)
			rec := eventToRecord(ar.sessionID, ar.runID, ar.allocSeq(), ev)
			// Hold broadcasting EventRunCompleted until runWriter.Finish commits
			// the finalized run row to SQLite (terminal ordering invariant).
			recCopy := rec
			pendingCompleted = &recCopy
			return
		}

		runWriter.Record(ev)
		rec := eventToRecord(ar.sessionID, ar.runID, ar.allocSeq(), ev)
		ar.publish(rec)

		if req.OnEvent != nil {
			req.OnEvent(ev)
		}
	}

	var compactor loop.Compactor
	if !req.NoAutoCompact {
		autoOpts := compact.AutoOptions{
			Store:        s.store,
			SessionID:    ar.sessionID,
			Provider:     p,
			Model:        model,
			ContextLimit: contextLimit,
			Threshold:    s.opts.CompactThreshold,
			OnWarning:    req.OnWarning,
		}
		if notifier, ok := runWriter.(compact.ActiveCompactionNotifier); ok {
			autoOpts.RunWriter = notifier
		}
		compactor = compact.NewAutoCompactor(autoOpts)
	}

	res, runErr, panicked := runLoopSafely(p, tools, loop.Options{
		Model:        model,
		SystemPrompt: systemPrompt,
		MaxSteps:     maxSteps,
		OnEvent:      onEvent,
		Compactor:    compactor,
	}, runCtx, history)

	if pendingCompleted == nil {
		syntheticEv := loop.Event{
			Type:       loop.EventRunCompleted,
			Step:       lastStep,
			Timestamp:  time.Now().UTC(),
			StopReason: res.StopReason,
			Err:        runErr,
		}
		runWriter.Record(syntheticEv)
		rec := eventToRecord(ar.sessionID, ar.runID, ar.allocSeq(), syntheticEv)
		pendingCompleted = &rec
	} else if panicked {
		pendingCompleted.StopReason = loop.StopReasonError
		if runErr != nil {
			pendingCompleted.Error = runErr.Error()
		}
	}

	storeErr := runWriter.Err()
	finishCtx, finishCancel := context.WithTimeout(context.Background(), s.opts.FinishTimeout)
	finishErr := runWriter.Finish(finishCtx, res, runErr)
	finishCancel()
	if finishErr != nil && storeErr == nil {
		storeErr = finishErr
	}

	readCtx, readCancel := context.WithTimeout(context.Background(), s.opts.FinishTimeout)
	finalRun, getErr := s.store.GetRun(readCtx, ar.sessionID, ar.runID)
	readCancel()
	if getErr != nil {
		now := time.Now().UTC()
		finalRun = ar.initialRun
		finalRun.Steps = res.Steps
		finalRun.StopReason = res.StopReason
		finalRun.Usage = res.Usage
		finalRun.FinishedAt = &now
		if runErr != nil {
			finalRun.Error = runErr.Error()
		}
	}

	// Release active/busy session locks BEFORE broadcasting EventRunCompleted and
	// closing ar.done so any caller reacting to run_completed or Wait() observes
	// the finalized DB state and an idle session immediately.
	s.mu.Lock()
	if s.activeBySession[ar.sessionID] == ar {
		delete(s.activeBySession, ar.sessionID)
	}
	delete(s.busySessions, ar.sessionID)
	s.mu.Unlock()

	outcome := RunOutcome{
		Run:      finalRun,
		Result:   res,
		RunErr:   runErr,
		StoreErr: storeErr,
	}
	ar.finish(outcome, pendingCompleted)
}

func runLoopSafely(
	p provider.Provider,
	tools loop.ToolExecutor,
	opts loop.Options,
	ctx context.Context,
	history []provider.Message,
) (res loop.Result, runErr error, panicked bool) {
	defer func() {
		if rec := recover(); rec != nil {
			panicked = true
			runErr = fmt.Errorf("service: panic during run: %v", rec)
			res = loop.Result{
				StopReason: loop.StopReasonError,
			}
		}
	}()

	runner, err := loop.New(p, tools, opts)
	if err != nil {
		return loop.Result{StopReason: loop.StopReasonError}, err, false
	}
	res, runErr = runner.Run(ctx, history)
	return res, runErr, false
}

// CancelRun cancels an active run and waits for finalization (or ctx expiration).
// Calling CancelRun on an already-terminal run is idempotent and returns its status.
func (s *Service) CancelRun(ctx context.Context, sessionID, runID string) (RunStatus, error) {
	validID, err := validateSessionID(sessionID)
	if err != nil {
		return RunStatus{}, err
	}
	runID = strings.TrimSpace(runID)
	if runID == "" {
		return RunStatus{}, fmt.Errorf("%w: run ID must not be empty", ErrInvalidInput)
	}
	if ctx == nil {
		ctx = context.Background()
	}

	ar, startDone := s.activeOrStarting(validID)
	if ar != nil && ar.runID != runID {
		ar = nil
	}
	if ar == nil && startDone != nil {
		select {
		case <-startDone:
		case <-ctx.Done():
			return RunStatus{}, ctx.Err()
		}
		ar, _ = s.activeOrStarting(validID)
		if ar != nil && ar.runID != runID {
			ar = nil
		}
	}

	if ar != nil {
		ar.cancel()
		select {
		case <-ar.done:
			outcome := ar.getOutcome()
			return classifyRun(outcome.Run, false), nil
		case <-ctx.Done():
			return RunStatus{}, ctx.Err()
		}
	}

	r, err := s.store.GetRun(ctx, validID, runID)
	if err != nil {
		return RunStatus{}, mapStoreErr(err)
	}
	return classifyRun(r, false), nil
}

// SubscribeRun returns an ordered EventSubscription delivering all events with
// Seq > afterSeq for (sessionID, runID). For active runs it atomically snapshots
// buffered events and tails live events with zero gaps or duplicates; for finished
// runs it replays events from SQLite and closes cleanly.
func (s *Service) SubscribeRun(ctx context.Context, sessionID, runID string, afterSeq int) (*EventSubscription, error) {
	validID, err := validateSessionID(sessionID)
	if err != nil {
		return nil, err
	}
	runID = strings.TrimSpace(runID)
	if runID == "" {
		return nil, fmt.Errorf("%w: run ID must not be empty", ErrInvalidInput)
	}
	if afterSeq < 0 {
		return nil, fmt.Errorf("%w: afterSeq must be >= 0", ErrInvalidInput)
	}
	if ctx == nil {
		ctx = context.Background()
	}

	s.mu.Lock()
	ar := s.activeBySession[validID]
	startDone := s.startingSessions[validID]
	if ar != nil && ar.runID != runID {
		ar = nil
	}
	bufSize := s.subscriberBuffer
	s.mu.Unlock()

	if ar == nil && startDone != nil {
		select {
		case <-startDone:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		ar, _ = s.activeOrStarting(validID)
		if ar != nil && ar.runID != runID {
			ar = nil
		}
	}

	if ar != nil {
		snapshot, ls := ar.snapshotAndSubscribe(afterSeq, bufSize)
		sub := &EventSubscription{
			events: make(chan store.EventRecord),
			stopCh: make(chan struct{}),
			doneCh: make(chan struct{}),
		}

		go func() {
			defer close(sub.doneCh)
			defer close(sub.events)
			if ls != nil {
				defer ar.unsubscribe(ls)
			}

			lastSentSeq := afterSeq
			for _, rec := range snapshot {
				select {
				case sub.events <- rec:
					lastSentSeq = rec.Seq
				case <-sub.stopCh:
					if ls != nil {
						sub.setErr(ls.getErr())
					}
					return
				case <-ctx.Done():
					sub.setErr(ctx.Err())
					return
				}
			}

			if ls == nil {
				return
			}

			for {
				select {
				case rec, ok := <-ls.ch:
					if !ok {
						if err := ls.getErr(); err != nil {
							sub.setErr(err)
						}
						return
					}
					if rec.Seq <= lastSentSeq {
						continue
					}
					select {
					case sub.events <- rec:
						lastSentSeq = rec.Seq
					case <-sub.stopCh:
						sub.setErr(ls.getErr())
						return
					case <-ctx.Done():
						sub.setErr(ctx.Err())
						return
					}
				case <-sub.stopCh:
					sub.setErr(ls.getErr())
					return
				case <-ctx.Done():
					sub.setErr(ctx.Err())
					return
				}
			}
		}()

		return sub, nil
	}

	// Not active in memory: verify run exists and replay persisted events from SQLite.
	if _, err := s.store.GetRun(ctx, validID, runID); err != nil {
		return nil, mapStoreErr(err)
	}
	records, err := s.store.ListEvents(ctx, validID, runID)
	if err != nil {
		return nil, mapStoreErr(err)
	}

	filtered := make([]store.EventRecord, 0, len(records))
	for _, rec := range records {
		if rec.Seq > afterSeq {
			filtered = append(filtered, rec)
		}
	}

	sub := &EventSubscription{
		events: make(chan store.EventRecord),
		stopCh: make(chan struct{}),
		doneCh: make(chan struct{}),
	}

	go func() {
		defer close(sub.doneCh)
		defer close(sub.events)

		for _, rec := range filtered {
			select {
			case sub.events <- rec:
			case <-sub.stopCh:
				return
			case <-ctx.Done():
				sub.setErr(ctx.Err())
				return
			}
		}
	}()

	return sub, nil
}

func eventToRecord(sessionID, runID string, seq int, ev loop.Event) store.EventRecord {
	var errStr string
	if ev.Err != nil {
		errStr = ev.Err.Error()
	}
	ts := ev.Timestamp
	if ts.IsZero() {
		ts = time.Now().UTC()
	} else {
		ts = ts.UTC()
	}
	return store.EventRecord{
		SessionID:  sessionID,
		RunID:      runID,
		Seq:        seq,
		Timestamp:  ts,
		Step:       ev.Step,
		Type:       ev.Type,
		Request:    ev.Request,
		Response:   ev.Response,
		ToolCall:   ev.ToolCall,
		ToolResult: ev.ToolResult,
		Compaction: ev.Compaction,
		StopReason: ev.StopReason,
		Error:      errStr,
	}
}
