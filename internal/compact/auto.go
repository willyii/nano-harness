package compact

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"

	"github.com/WillYii/nano-harness/internal/loop"
	"github.com/WillYii/nano-harness/internal/provider"
	"github.com/WillYii/nano-harness/internal/store"
)

const (
	// DefaultContextLimit is the default context token budget for automatic compaction.
	DefaultContextLimit = 128000
	// DefaultCompactThreshold is the default fraction of ContextLimit at which
	// automatic compaction triggers.
	DefaultCompactThreshold = 0.75
)

// ActiveCompactionNotifier is optionally implemented by a store.RunWriter so
// AutoCompactor can switch its active compaction mid-run without inserting
// pruned or synthetic rows into the raw messages table.
type ActiveCompactionNotifier interface {
	SetActiveCompaction(ctx context.Context, compactionID int64) error
}

// AutoOptions configures an AutoCompactor.
type AutoOptions struct {
	// SQLite-backed mode (optional). When Store != nil and SessionID != "",
	// checkpoints are persisted to SQLite and projected via LoadActiveContext.
	// Otherwise AutoCompactor operates in memory.
	Store     store.Store
	SessionID string
	RunWriter ActiveCompactionNotifier

	// Provider used for Tier 2 LLM summarization (optional; if nil, only Tier 1 runs).
	Provider provider.Provider
	Model    string

	// Budget & policy settings.
	ContextLimit    int     // default: DefaultContextLimit (128000)
	Threshold       float64 // default: DefaultCompactThreshold (0.75)
	KeepTurns       int     // default: DefaultKeepTurns (4)
	MaxToolBytes    int     // default: DefaultMaxToolBytes (2048)
	MaxOutputTokens int     // default: DefaultMaxOutputTokens (2048)
	MaxInputBytes   int     // optional override for summarizer transcript cap

	// OnWarning receives best-effort warning messages when Tier 2 summarization
	// fails transiently and the run continues with fallback context.
	OnWarning func(msg string)
}

// AutoCompactor implements loop.Compactor with Tier 1 (tool_prune) -> Tier 2
// (llm_summary) cascading, progressive intra-turn cut boundaries, and
// anti-thrashing cooldown guards.
type AutoCompactor struct {
	opts AutoOptions

	mu                sync.Mutex
	attemptedTier1DB  map[int64]bool
	attemptedTier2DB  map[int64]bool
	attemptedTier1Mem map[string]bool
	attemptedTier2Mem map[string]bool
}

var _ loop.Compactor = (*AutoCompactor)(nil)

// NewAutoCompactor constructs an AutoCompactor with sensible defaults.
func NewAutoCompactor(opts AutoOptions) *AutoCompactor {
	if opts.ContextLimit <= 0 {
		opts.ContextLimit = DefaultContextLimit
	}
	if opts.Threshold <= 0.1 || opts.Threshold > 0.99 {
		opts.Threshold = DefaultCompactThreshold
	}
	if opts.KeepTurns < 0 {
		opts.KeepTurns = DefaultKeepTurns
	}
	if opts.KeepTurns == 0 {
		opts.KeepTurns = DefaultKeepTurns
	}
	if opts.MaxToolBytes <= 0 {
		opts.MaxToolBytes = DefaultMaxToolBytes
	}
	if opts.MaxOutputTokens <= 0 {
		opts.MaxOutputTokens = DefaultMaxOutputTokens
	}
	if opts.MaxInputBytes <= 0 {
		opts.MaxInputBytes = deriveMaxInputBytes(opts.ContextLimit, opts.MaxOutputTokens)
	}
	return &AutoCompactor{
		opts:              opts,
		attemptedTier1DB:  make(map[int64]bool),
		attemptedTier2DB:  make(map[int64]bool),
		attemptedTier1Mem: make(map[string]bool),
		attemptedTier2Mem: make(map[string]bool),
	}
}

func deriveMaxInputBytes(contextLimit, maxOutputTokens int) int {
	budgetTokens := contextLimit - maxOutputTokens
	if budgetTokens < contextLimit/2 {
		budgetTokens = contextLimit / 2
	}
	// EstimateMessageTokens uses ceil(bytes/3); using 2 bytes/token leaves
	// comfortable headroom for the summarizer system prompt and output.
	bytesCap := budgetTokens * 2
	if bytesCap < 2048 {
		bytesCap = 2048
	}
	if bytesCap > DefaultMaxInputBytes {
		bytesCap = DefaultMaxInputBytes
	}
	return bytesCap
}

// Compact evaluates whether messages exceed the configured token threshold and,
// if so, cascades Tier 1 (tool_prune) -> Tier 2 (llm_summary).
func (a *AutoCompactor) Compact(ctx context.Context, messages []provider.Message, meta loop.CompactionMeta) ([]provider.Message, *loop.CompactionInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if len(messages) == 0 {
		return messages, nil, nil
	}

	triggerTokens := int(float64(a.opts.ContextLimit) * a.opts.Threshold)
	if triggerTokens < 1 {
		triggerTokens = 1
	}

	estimatedTokens, rawBefore := estimateCurrentTokens(messages, meta)
	if estimatedTokens < triggerTokens {
		return messages, nil, nil
	}
	overhead := estimatedTokens - rawBefore
	if overhead < 0 {
		overhead = 0
	}

	a.mu.Lock()
	defer a.mu.Unlock()

	if a.opts.Store != nil && strings.TrimSpace(a.opts.SessionID) != "" {
		return a.compactSQLiteLocked(ctx, messages, meta, triggerTokens, estimatedTokens, overhead)
	}
	return a.compactInMemoryLocked(ctx, messages, meta, triggerTokens, estimatedTokens, overhead)
}

func estimateCurrentTokens(messages []provider.Message, meta loop.CompactionMeta) (estimated int, rawHeuristic int) {
	rawHeuristic = EstimateMessagesTokens(messages)
	if meta.Step > 0 && meta.LastUsage.InputTokens > 0 {
		// LastUsage covers messages before the last assistant response;
		// LastUsage.OutputTokens covers that response; the final message is
		// the newly appended tool result message.
		var newlyAppended int
		if len(messages) > 0 && messages[len(messages)-1].Role == provider.RoleTool {
			newlyAppended = EstimateMessageTokens(messages[len(messages)-1])
		}
		hybrid := int(meta.LastUsage.InputTokens) + int(meta.LastUsage.OutputTokens) + newlyAppended
		return hybrid, rawHeuristic
	}
	return rawHeuristic, rawHeuristic
}

func (a *AutoCompactor) warn(format string, args ...any) {
	if a.opts.OnWarning != nil {
		a.opts.OnWarning(fmt.Sprintf(format, args...))
	}
}

func isContextError(ctx context.Context, err error) bool {
	return ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

// --- SQLite-backed mode ---

type dbTier1Candidate struct {
	throughID       int64
	projected       []provider.Message
	metadataJSON    string
	newlyPruned     int
	projectedTokens int
}

func (a *AutoCompactor) compactSQLiteLocked(
	ctx context.Context,
	messages []provider.Message,
	meta loop.CompactionMeta,
	triggerTokens int,
	tokensBefore int,
	overhead int,
) ([]provider.Message, *loop.CompactionInfo, error) {
	rawMsgs, err := a.opts.Store.ListMessages(ctx, a.opts.SessionID)
	if err != nil {
		if isContextError(ctx, err) {
			return nil, nil, err
		}
		a.warn("auto-compaction failed to list messages: %v", err)
		return messages, nil, nil
	}
	if len(rawMsgs) == 0 {
		return messages, nil, nil
	}

	activeCtx, err := a.opts.Store.LoadActiveContext(ctx, a.opts.SessionID)
	if err != nil {
		if isContextError(ctx, err) {
			return nil, nil, err
		}
		a.warn("auto-compaction failed to load active context: %v", err)
		return messages, nil, nil
	}

	candidates := a.candidateCutIDs(rawMsgs, meta.Step > 0)
	if len(candidates) == 0 {
		return messages, nil, nil
	}

	hasActiveLLMSummary := activeCtx.Compaction != nil && activeCtx.Compaction.Strategy == store.CompactionStrategyLLMSummary
	var parentID int64
	if activeCtx.Compaction != nil {
		parentID = activeCtx.Compaction.ID
	}

	// Phase 1: Try Tier 1 (tool_prune) across progressive boundaries unless
	// an active llm_summary already exists (shadowing guard).
	var bestTier1 *dbTier1Candidate
	if !hasActiveLLMSummary {
		for _, cutID := range candidates {
			if a.attemptedTier1DB[cutID] {
				continue
			}
			projected, prunedCount := ApplyToolPrune(rawMsgs, cutID, a.opts.MaxToolBytes)
			if prunedCount == 0 {
				a.attemptedTier1DB[cutID] = true
				continue
			}
			newlyPruned := prunedCount
			if activeCtx.Compaction != nil {
				newlyPruned = countNewlyPruned(activeCtx.Messages, projected)
			}
			if newlyPruned == 0 {
				a.attemptedTier1DB[cutID] = true
				continue
			}
			metaJSON, err := EncodeToolPruneMetadata(a.opts.MaxToolBytes)
			if err != nil {
				a.warn("auto-compaction failed to encode tool_prune metadata: %v", err)
				break
			}
			projTokens := EstimateMessagesTokens(projected) + overhead
			cand := &dbTier1Candidate{
				throughID:       cutID,
				projected:       projected,
				metadataJSON:    metaJSON,
				newlyPruned:     newlyPruned,
				projectedTokens: projTokens,
			}
			if projTokens < triggerTokens {
				a.attemptedTier1DB[cutID] = true
				return a.persistDBTier1(ctx, messages, parentID, tokensBefore, cand)
			}
			if bestTier1 == nil || projTokens < bestTier1.projectedTokens {
				bestTier1 = cand
			}
		}
	}

	// Phase 2: Escalate to Tier 2 (llm_summary) if provider is configured.
	if a.opts.Provider != nil {
		indexByID := make(map[int64]int, len(rawMsgs))
		for i, m := range rawMsgs {
			indexByID[m.ID] = i
		}

		var tier2Cands []int64
		for _, cutID := range candidates {
			if a.attemptedTier2DB[cutID] {
				continue
			}
			if hasActiveLLMSummary && cutID <= activeCtx.Compaction.ThroughMessageID {
				continue
			}
			tier2Cands = append(tier2Cands, cutID)
		}

		for i, cutID := range tier2Cands {
			cutIdx, ok := indexByID[cutID]
			if !ok {
				continue
			}
			// If a deeper progressive boundary exists and even the tail alone
			// at this boundary is already >= triggerTokens, advance without
			// wasting an LLM summarization call.
			if i+1 < len(tier2Cands) {
				tailTokens := EstimateStoredMessagesTokens(rawMsgs[cutIdx+1:]) + overhead
				if tailTokens >= triggerTokens {
					continue
				}
			}

			a.attemptedTier2DB[cutID] = true
			res, err := Summarize(ctx, a.opts.Provider, rawMsgs, activeCtx.Compaction, SummarizeOptions{
				Model:            a.opts.Model,
				ThroughMessageID: cutID,
				MaxToolBytes:     a.opts.MaxToolBytes,
				MaxOutputTokens:  a.opts.MaxOutputTokens,
				MaxInputBytes:    a.opts.MaxInputBytes,
			})
			if err != nil {
				if isContextError(ctx, err) {
					return nil, nil, err
				}
				a.warn("auto-compaction llm_summary failed (continuing with fallback): %v", err)
				if bestTier1 != nil && bestTier1.projectedTokens < tokensBefore {
					a.attemptedTier1DB[bestTier1.throughID] = true
					return a.persistDBTier1(ctx, messages, parentID, tokensBefore, bestTier1)
				}
				return messages, nil, nil
			}
			if res.ThroughMessageID == 0 {
				continue
			}

			tokensAfter := res.TokensAfter + overhead
			saved, err := a.opts.Store.SaveCompaction(ctx, store.Compaction{
				SessionID:          a.opts.SessionID,
				ParentCompactionID: res.ParentCompactionID,
				ThroughMessageID:   res.ThroughMessageID,
				Strategy:           store.CompactionStrategyLLMSummary,
				SummaryText:        res.SummaryText,
				Model:              res.Model,
				TokensBefore:       tokensBefore,
				TokensAfter:        tokensAfter,
			})
			if err != nil {
				if isContextError(ctx, err) {
					return nil, nil, err
				}
				a.warn("auto-compaction failed to persist llm_summary: %v", err)
				return messages, nil, nil
			}

			if a.opts.RunWriter != nil {
				if err := a.opts.RunWriter.SetActiveCompaction(ctx, saved.ID); err != nil {
					if isContextError(ctx, err) {
						return nil, nil, err
					}
					a.warn("auto-compaction failed to notify run writer: %v", err)
				}
			}

			updatedCtx, err := a.opts.Store.LoadActiveContext(ctx, a.opts.SessionID)
			if err != nil {
				if isContextError(ctx, err) {
					return nil, nil, err
				}
				// Fall back to direct projection if re-read fails.
				tail := cloneStoredMessages(rawMsgs[cutIdx+1:])
				projected := ProjectLLMSummary(res.ThroughMessageID, res.SummaryText, tail)
				return projected, &loop.CompactionInfo{
					Strategy:     store.CompactionStrategyLLMSummary,
					TokensBefore: tokensBefore,
					TokensAfter:  tokensAfter,
					CompactionID: saved.ID,
				}, nil
			}

			return updatedCtx.Messages, &loop.CompactionInfo{
				Strategy:     store.CompactionStrategyLLMSummary,
				TokensBefore: tokensBefore,
				TokensAfter:  tokensAfter,
				CompactionID: saved.ID,
			}, nil
		}
	}

	// Phase 3: Fallback to best Tier 1 if it reduced tokens.
	if bestTier1 != nil && bestTier1.projectedTokens < tokensBefore {
		a.attemptedTier1DB[bestTier1.throughID] = true
		return a.persistDBTier1(ctx, messages, parentID, tokensBefore, bestTier1)
	}

	return messages, nil, nil
}

func (a *AutoCompactor) persistDBTier1(
	ctx context.Context,
	fallbackMessages []provider.Message,
	parentID int64,
	tokensBefore int,
	cand *dbTier1Candidate,
) ([]provider.Message, *loop.CompactionInfo, error) {
	saved, err := a.opts.Store.SaveCompaction(ctx, store.Compaction{
		SessionID:          a.opts.SessionID,
		ParentCompactionID: parentID,
		ThroughMessageID:   cand.throughID,
		Strategy:           store.CompactionStrategyToolPrune,
		MetadataJSON:       cand.metadataJSON,
		TokensBefore:       tokensBefore,
		TokensAfter:        cand.projectedTokens,
	})
	if err != nil {
		if isContextError(ctx, err) {
			return nil, nil, err
		}
		a.warn("auto-compaction failed to persist tool_prune: %v", err)
		return fallbackMessages, nil, nil
	}

	if a.opts.RunWriter != nil {
		if err := a.opts.RunWriter.SetActiveCompaction(ctx, saved.ID); err != nil {
			if isContextError(ctx, err) {
				return nil, nil, err
			}
			a.warn("auto-compaction failed to notify run writer: %v", err)
		}
	}

	updatedCtx, err := a.opts.Store.LoadActiveContext(ctx, a.opts.SessionID)
	if err != nil {
		if isContextError(ctx, err) {
			return nil, nil, err
		}
		return cand.projected, &loop.CompactionInfo{
			Strategy:     store.CompactionStrategyToolPrune,
			TokensBefore: tokensBefore,
			TokensAfter:  cand.projectedTokens,
			CompactionID: saved.ID,
		}, nil
	}

	return updatedCtx.Messages, &loop.CompactionInfo{
		Strategy:     store.CompactionStrategyToolPrune,
		TokensBefore: tokensBefore,
		TokensAfter:  cand.projectedTokens,
		CompactionID: saved.ID,
	}, nil
}

func (a *AutoCompactor) candidateCutIDs(messages []store.StoredMessage, midLoop bool) []int64 {
	var ids []int64
	seen := make(map[int64]bool)
	add := func(id int64, ok bool) {
		if ok && id > 0 && !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}

	turnID, turnOK := FindCutBoundary(messages, a.opts.KeepTurns)
	add(turnID, turnOK)

	if midLoop || !turnOK {
		id2, ok2 := FindIntraTurnCutBoundary(messages, 2)
		add(id2, ok2)
		id1, ok1 := FindIntraTurnCutBoundary(messages, 1)
		add(id1, ok1)
	}
	return ids
}

// --- In-memory fallback mode ---

type memTier1Candidate struct {
	cutIdx          int
	fingerprint     string
	projected       []provider.Message
	prunedCount     int
	projectedTokens int
}

func (a *AutoCompactor) compactInMemoryLocked(
	ctx context.Context,
	messages []provider.Message,
	meta loop.CompactionMeta,
	triggerTokens int,
	tokensBefore int,
	overhead int,
) ([]provider.Message, *loop.CompactionInfo, error) {
	candidates := a.candidateCutIndices(messages, meta.Step > 0)
	if len(candidates) == 0 {
		return messages, nil, nil
	}

	// Phase 1: Tier 1 (tool_prune)
	var bestTier1 *memTier1Candidate
	for _, cutIdx := range candidates {
		fp := prefixFingerprint(messages[:cutIdx+1])
		if a.attemptedTier1Mem[fp] {
			continue
		}
		projected, prunedCount := applyToolPruneMessages(messages, cutIdx, a.opts.MaxToolBytes)
		if prunedCount == 0 {
			a.attemptedTier1Mem[fp] = true
			continue
		}
		projTokens := EstimateMessagesTokens(projected) + overhead
		cand := &memTier1Candidate{
			cutIdx:          cutIdx,
			fingerprint:     fp,
			projected:       projected,
			prunedCount:     prunedCount,
			projectedTokens: projTokens,
		}
		if projTokens < triggerTokens {
			a.attemptedTier1Mem[fp] = true
			return projected, &loop.CompactionInfo{
				Strategy:     store.CompactionStrategyToolPrune,
				TokensBefore: tokensBefore,
				TokensAfter:  projTokens,
			}, nil
		}
		if bestTier1 == nil || projTokens < bestTier1.projectedTokens {
			bestTier1 = cand
		}
	}

	// Phase 2: Tier 2 (llm_summary)
	if a.opts.Provider != nil {
		synthetic := make([]store.StoredMessage, len(messages))
		for i, m := range messages {
			synthetic[i] = store.StoredMessage{
				ID:      int64(i + 1),
				Seq:     i + 1,
				Message: m,
			}
		}

		var tier2Cands []int
		for _, cutIdx := range candidates {
			fp := prefixFingerprint(messages[:cutIdx+1])
			if a.attemptedTier2Mem[fp] {
				continue
			}
			tier2Cands = append(tier2Cands, cutIdx)
		}

		for i, cutIdx := range tier2Cands {
			if i+1 < len(tier2Cands) {
				tailTokens := EstimateMessagesTokens(messages[cutIdx+1:]) + overhead
				if tailTokens >= triggerTokens {
					continue
				}
			}

			fp := prefixFingerprint(messages[:cutIdx+1])
			a.attemptedTier2Mem[fp] = true

			res, err := Summarize(ctx, a.opts.Provider, synthetic, nil, SummarizeOptions{
				Model:            a.opts.Model,
				ThroughMessageID: int64(cutIdx + 1),
				MaxToolBytes:     a.opts.MaxToolBytes,
				MaxOutputTokens:  a.opts.MaxOutputTokens,
				MaxInputBytes:    a.opts.MaxInputBytes,
			})
			if err != nil {
				if isContextError(ctx, err) {
					return nil, nil, err
				}
				a.warn("auto-compaction llm_summary failed (continuing with fallback): %v", err)
				if bestTier1 != nil && bestTier1.projectedTokens < tokensBefore {
					a.attemptedTier1Mem[bestTier1.fingerprint] = true
					return bestTier1.projected, &loop.CompactionInfo{
						Strategy:     store.CompactionStrategyToolPrune,
						TokensBefore: tokensBefore,
						TokensAfter:  bestTier1.projectedTokens,
					}, nil
				}
				return messages, nil, nil
			}
			if res.ThroughMessageID == 0 {
				continue
			}

			projected := ProjectLLMSummary(res.ThroughMessageID, res.SummaryText, messages[cutIdx+1:])
			tokensAfter := EstimateMessagesTokens(projected) + overhead
			return projected, &loop.CompactionInfo{
				Strategy:     store.CompactionStrategyLLMSummary,
				TokensBefore: tokensBefore,
				TokensAfter:  tokensAfter,
			}, nil
		}
	}

	// Phase 3: Fallback to best Tier 1 if it reduced tokens.
	if bestTier1 != nil && bestTier1.projectedTokens < tokensBefore {
		a.attemptedTier1Mem[bestTier1.fingerprint] = true
		return bestTier1.projected, &loop.CompactionInfo{
			Strategy:     store.CompactionStrategyToolPrune,
			TokensBefore: tokensBefore,
			TokensAfter:  bestTier1.projectedTokens,
		}, nil
	}

	return messages, nil, nil
}

func (a *AutoCompactor) candidateCutIndices(messages []provider.Message, midLoop bool) []int {
	var idxs []int
	seen := make(map[int]bool)
	add := func(idx int, ok bool) {
		if ok && idx >= 0 && !seen[idx] {
			seen[idx] = true
			idxs = append(idxs, idx)
		}
	}

	turnIdx, turnOK := FindCutIndex(messages, a.opts.KeepTurns)
	add(turnIdx, turnOK)

	if midLoop || !turnOK {
		idx2, ok2 := FindIntraTurnCutIndex(messages, 2)
		add(idx2, ok2)
		idx1, ok1 := FindIntraTurnCutIndex(messages, 1)
		add(idx1, ok1)
	}
	return idxs
}

func applyToolPruneMessages(messages []provider.Message, cutIdx int, maxToolBytes int) ([]provider.Message, int) {
	if maxToolBytes <= 0 {
		maxToolBytes = DefaultMaxToolBytes
	}
	out := make([]provider.Message, len(messages))
	prunedTotal := 0
	for i, m := range messages {
		if i <= cutIdx {
			prunedMsg, count := PruneMessage(m, maxToolBytes)
			out[i] = prunedMsg
			prunedTotal += count
		} else {
			out[i] = cloneMessage(m)
		}
	}
	return out, prunedTotal
}

func countNewlyPruned(before, after []provider.Message) int {
	n := len(before)
	if len(after) < n {
		n = len(after)
	}
	newlyPruned := 0
	for i := 0; i < n; i++ {
		if before[i].Role != provider.RoleTool || after[i].Role != provider.RoleTool {
			continue
		}
		pLen := len(before[i].Parts)
		if len(after[i].Parts) < pLen {
			pLen = len(after[i].Parts)
		}
		for j := 0; j < pLen; j++ {
			bp := before[i].Parts[j]
			ap := after[i].Parts[j]
			if bp.Kind == provider.PartToolResult && ap.Kind == provider.PartToolResult && bp.ToolResult != nil && ap.ToolResult != nil {
				if !reflect.DeepEqual(bp.ToolResult.Content, ap.ToolResult.Content) {
					newlyPruned++
				}
			}
		}
	}
	return newlyPruned
}

func prefixFingerprint(msgs []provider.Message) string {
	h := sha256.New()
	b, _ := json.Marshal(msgs)
	h.Write(b)
	return hex.EncodeToString(h.Sum(nil))
}
