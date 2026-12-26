package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/WillYii/nano-harness/internal/compact"
	"github.com/WillYii/nano-harness/internal/config"
	"github.com/WillYii/nano-harness/internal/loop"
	"github.com/WillYii/nano-harness/internal/provider"
	"github.com/WillYii/nano-harness/internal/store"
	"github.com/WillYii/nano-harness/internal/store/sqlite"
)

const (
	defaultListLimit = 20
	sessionOpTimeout = 30 * time.Second
)

type sessionJSON struct {
	ID        string    `json:"id"`
	Title     string    `json:"title,omitempty"`
	WorkDir   string    `json:"workdir,omitempty"`
	Model     string    `json:"model,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	RunCount  int       `json:"run_count"`
}

type runJSON struct {
	ID         string          `json:"id"`
	Model      string          `json:"model,omitempty"`
	Steps      int             `json:"steps"`
	StopReason loop.StopReason `json:"stop_reason,omitempty"`
	Error      string          `json:"error,omitempty"`
	Usage      provider.Usage  `json:"usage"`
	StartedAt  time.Time       `json:"started_at"`
	FinishedAt *time.Time      `json:"finished_at,omitempty"`
}

type compactionJSON struct {
	ID                 int64     `json:"id"`
	ParentCompactionID int64     `json:"parent_compaction_id,omitempty"`
	ThroughMessageID   int64     `json:"through_message_id"`
	Strategy           string    `json:"strategy"`
	Model              string    `json:"model,omitempty"`
	MetadataJSON       string    `json:"metadata_json,omitempty"`
	TokensBefore       int       `json:"tokens_before"`
	TokensAfter        int       `json:"tokens_after"`
	CreatedAt          time.Time `json:"created_at"`
}

type compactResultJSON struct {
	SessionID            string `json:"session_id"`
	CompactionID         int64  `json:"compaction_id,omitempty"`
	ParentCompactionID   int64  `json:"parent_compaction_id,omitempty"`
	Strategy             string `json:"strategy"`
	Model                string `json:"model,omitempty"`
	ThroughMessageID     int64  `json:"through_message_id,omitempty"`
	PrunedToolResults    int    `json:"pruned_tool_results"`
	MessageCount         int    `json:"message_count,omitempty"`
	EstimatedInputTokens int    `json:"estimated_input_tokens,omitempty"`
	TokensBefore         int    `json:"tokens_before"`
	TokensAfter          int    `json:"tokens_after"`
	Compacted            bool   `json:"compacted"`
	DryRun               bool   `json:"dry_run,omitempty"`
}

type sessionDetailJSON struct {
	Session      sessionJSON      `json:"session"`
	MessageCount int              `json:"message_count"`
	Compactions  []compactionJSON `json:"compactions"`
	Runs         []runJSON        `json:"runs"`
}

func runSessions(args []string, stdout, stderr io.Writer, factory providerFactory) int {
	if len(args) == 0 {
		printSessionsUsage(stderr)
		return 2
	}

	switch args[0] {
	case "-h", "--help", "help":
		printSessionsUsage(stderr)
		return 0
	case "list":
		return runSessionsList(args[1:], stdout, stderr)
	case "show":
		return runSessionsShow(args[1:], stdout, stderr)
	case "compact":
		return runSessionsCompact(args[1:], stdout, stderr, factory)
	case "delete":
		return runSessionsDelete(args[1:], stdout, stderr)
	case "export":
		return runSessionsExport(args[1:], stdout, stderr)
	case "import":
		return runSessionsImport(args[1:], stdout, stderr)
	default:
		fmt.Fprintf(stderr, "error: unknown sessions subcommand %q\n\n", args[0])
		printSessionsUsage(stderr)
		return 2
	}
}

func printSessionsUsage(w io.Writer) {
	fmt.Fprintln(w, "Usage: nano-harness sessions <subcommand> [flags]")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Subcommands:")
	fmt.Fprintln(w, "  list    [--db <path>] [--limit N] [--workdir <dir>] [--json]")
	fmt.Fprintln(w, "  show    [--db <path>] [--json] <session-id>")
	fmt.Fprintln(w, "  compact [--db <path>] [--strategy auto|prune|summarize] [--keep-turns N] [--max-tool-bytes N] [--model <model>] [--dry-run] [--json] <session-id>")
	fmt.Fprintln(w, "  delete  [--db <path>] <session-id>")
	fmt.Fprintln(w, "  export  [--db <path>] [--out <path>] <session-id>")
	fmt.Fprintln(w, "  import  [--db <path>] [--id <session-id>] <path.jsonl>")
}

func resolveSessionsDBPath(dbFlag string) (string, error) {
	if d := strings.TrimSpace(dbFlag); d != "" {
		return d, nil
	}
	cfg, err := config.Load(".env")
	if err != nil {
		return "", err
	}
	return cfg.DBPath, nil
}

func dbFileExists(path string) (bool, error) {
	if path == ":memory:" || strings.HasPrefix(path, "file::memory:") {
		return true, nil
	}
	_, err := os.Stat(path)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return false, err
}

func runSessionsList(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("nano-harness sessions list", flag.ContinueOnError)
	fs.SetOutput(stderr)

	dbPath := fs.String("db", "", "Path to SQLite session database (overrides NANO_HARNESS_DB)")
	limit := fs.Int("limit", defaultListLimit, "Maximum number of sessions to display")
	workDir := fs.String("workdir", "", "Filter sessions by working directory")
	asJSON := fs.Bool("json", false, "Output sessions as JSON")

	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "Usage: nano-harness sessions list [--db <path>] [--limit N] [--workdir <dir>] [--json]\n\nFlags:\n")
		fs.PrintDefaults()
	}

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "error: unexpected arguments: %s\n", strings.Join(fs.Args(), " "))
		fs.Usage()
		return 2
	}
	if *limit < 0 {
		fmt.Fprintf(stderr, "error: --limit must be >= 0\n")
		return 2
	}

	effectiveDBPath, err := resolveSessionsDBPath(*dbPath)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}

	exists, err := dbFileExists(effectiveDBPath)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}
	if !exists {
		if *asJSON {
			fmt.Fprintln(stdout, "[]")
		} else {
			fmt.Fprintln(stdout, "No sessions found.")
		}
		return 0
	}

	s, err := sqlite.Open(effectiveDBPath)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}
	defer func() { _ = s.Close() }()

	ctx, cancel := context.WithTimeout(context.Background(), sessionOpTimeout)
	defer cancel()

	sessions, err := s.ListSessions(ctx, store.ListOptions{
		Limit:   *limit,
		WorkDir: strings.TrimSpace(*workDir),
	})
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}

	if *asJSON {
		out := make([]sessionJSON, 0, len(sessions))
		for _, sess := range sessions {
			out = append(out, toSessionJSON(sess))
		}
		if err := writeJSON(stdout, out); err != nil {
			fmt.Fprintf(stderr, "error: %v\n", err)
			return 1
		}
		return 0
	}

	if len(sessions) == 0 {
		fmt.Fprintln(stdout, "No sessions found.")
		return 0
	}

	tw := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tUPDATED\tRUNS\tMODEL\tWORKDIR\tTITLE")
	for _, sess := range sessions {
		fmt.Fprintf(tw, "%s\t%s\t%d\t%s\t%s\t%s\n",
			sess.ID,
			sess.UpdatedAt.UTC().Format(time.RFC3339),
			sess.RunCount,
			sess.Model,
			sess.WorkDir,
			sess.Title,
		)
	}
	if err := tw.Flush(); err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}
	return 0
}

func runSessionsShow(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("nano-harness sessions show", flag.ContinueOnError)
	fs.SetOutput(stderr)

	dbPath := fs.String("db", "", "Path to SQLite session database (overrides NANO_HARNESS_DB)")
	asJSON := fs.Bool("json", false, "Output session details as JSON")

	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "Usage: nano-harness sessions show [--db <path>] [--json] <session-id>\n\nFlags:\n")
		fs.PrintDefaults()
	}

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() != 1 {
		fmt.Fprintf(stderr, "error: <session-id> is required\n")
		fs.Usage()
		return 2
	}
	sessionID := strings.TrimSpace(fs.Arg(0))
	if sessionID == "" {
		fmt.Fprintf(stderr, "error: <session-id> must not be empty\n")
		fs.Usage()
		return 2
	}

	effectiveDBPath, err := resolveSessionsDBPath(*dbPath)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}

	exists, err := dbFileExists(effectiveDBPath)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}
	if !exists {
		fmt.Fprintf(stderr, "error: %v: %s\n", store.ErrSessionNotFound, sessionID)
		return 1
	}

	s, err := sqlite.Open(effectiveDBPath)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}
	defer func() { _ = s.Close() }()

	ctx, cancel := context.WithTimeout(context.Background(), sessionOpTimeout)
	defer cancel()

	sess, err := s.GetSession(ctx, sessionID)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}
	history, err := s.LoadHistory(ctx, sessionID)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}
	runs, err := s.ListRuns(ctx, sessionID)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}
	compactions, err := s.ListCompactions(ctx, sessionID)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}

	if *asJSON {
		runItems := make([]runJSON, 0, len(runs))
		for _, r := range runs {
			runItems = append(runItems, toRunJSON(r))
		}
		compItems := make([]compactionJSON, 0, len(compactions))
		for _, c := range compactions {
			compItems = append(compItems, toCompactionJSON(c))
		}
		detail := sessionDetailJSON{
			Session:      toSessionJSON(sess),
			MessageCount: len(history),
			Compactions:  compItems,
			Runs:         runItems,
		}
		if err := writeJSON(stdout, detail); err != nil {
			fmt.Fprintf(stderr, "error: %v\n", err)
			return 1
		}
		return 0
	}

	fmt.Fprintf(stdout, "ID:        %s\n", sess.ID)
	if sess.Title != "" {
		fmt.Fprintf(stdout, "Title:     %s\n", sess.Title)
	}
	if sess.Model != "" {
		fmt.Fprintf(stdout, "Model:     %s\n", sess.Model)
	}
	if sess.WorkDir != "" {
		fmt.Fprintf(stdout, "WorkDir:   %s\n", sess.WorkDir)
	}
	fmt.Fprintf(stdout, "Created:   %s\n", sess.CreatedAt.UTC().Format(time.RFC3339))
	fmt.Fprintf(stdout, "Updated:   %s\n", sess.UpdatedAt.UTC().Format(time.RFC3339))
	fmt.Fprintf(stdout, "Messages:  %d\n", len(history))
	fmt.Fprintf(stdout, "Runs:      %d\n", len(runs))
	if len(compactions) == 0 {
		fmt.Fprintf(stdout, "Compactions: 0\n")
	} else {
		latest := compactions[len(compactions)-1]
		saved := latest.TokensBefore - latest.TokensAfter
		fmt.Fprintf(stdout, "Compactions: %d (latest: strategy=%s, through_message_id=%d, tokens=%d -> %d, saved=%d)\n",
			len(compactions),
			latest.Strategy,
			latest.ThroughMessageID,
			latest.TokensBefore,
			latest.TokensAfter,
			saved,
		)
	}

	if len(runs) > 0 {
		fmt.Fprintln(stdout)
		tw := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "RUN_ID\tSTEPS\tSTOP_REASON\tTOKENS\tSTARTED_AT\tERROR")
		for _, r := range runs {
			fmt.Fprintf(tw, "%s\t%d\t%s\t%d\t%s\t%s\n",
				r.ID,
				r.Steps,
				r.StopReason,
				r.Usage.TotalTokens,
				r.StartedAt.UTC().Format(time.RFC3339),
				r.Error,
			)
		}
		if err := tw.Flush(); err != nil {
			fmt.Fprintf(stderr, "error: %v\n", err)
			return 1
		}
	}

	return 0
}

func runSessionsCompact(args []string, stdout, stderr io.Writer, factory providerFactory) int {
	fs := flag.NewFlagSet("nano-harness sessions compact", flag.ContinueOnError)
	fs.SetOutput(stderr)

	dbPath := fs.String("db", "", "Path to SQLite session database (overrides NANO_HARNESS_DB)")
	envFile := fs.String("env-file", ".env", "Path to optional .env file")
	strategyFlag := fs.String("strategy", "auto", "Compaction strategy: auto, prune, or summarize")
	keepTurns := fs.Int("keep-turns", compact.DefaultKeepTurns, "Number of recent user turns to keep verbatim")
	maxToolBytes := fs.Int("max-tool-bytes", compact.DefaultMaxToolBytes, "Maximum serialized tool output bytes before pruning")
	modelOverride := fs.String("model", "", "Optional model override for LLM summarization")
	dryRun := fs.Bool("dry-run", false, "Compute and print compaction plan without calling LLM or writing to SQLite")
	asJSON := fs.Bool("json", false, "Output compaction result as JSON")

	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "Usage: nano-harness sessions compact [--db <path>] [--strategy auto|prune|summarize] [--keep-turns N] [--max-tool-bytes N] [--model <model>] [--dry-run] [--json] <session-id>\n\nFlags:\n")
		fs.PrintDefaults()
	}

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() != 1 {
		fmt.Fprintf(stderr, "error: <session-id> is required\n")
		fs.Usage()
		return 2
	}
	sessionID := strings.TrimSpace(fs.Arg(0))
	if sessionID == "" {
		fmt.Fprintf(stderr, "error: <session-id> must not be empty\n")
		fs.Usage()
		return 2
	}
	strategy := strings.ToLower(strings.TrimSpace(*strategyFlag))
	switch strategy {
	case "auto", "prune", "summarize":
	default:
		fmt.Fprintf(stderr, "error: invalid --strategy %q (must be auto, prune, or summarize)\n", *strategyFlag)
		return 2
	}
	if *keepTurns < 0 {
		fmt.Fprintf(stderr, "error: --keep-turns must be >= 0\n")
		return 2
	}
	if *maxToolBytes <= 0 {
		fmt.Fprintf(stderr, "error: --max-tool-bytes must be > 0\n")
		return 2
	}

	effectiveDBPath, err := resolveSessionsDBPath(*dbPath)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}

	exists, err := dbFileExists(effectiveDBPath)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}
	if !exists {
		fmt.Fprintf(stderr, "error: %v: %s\n", store.ErrSessionNotFound, sessionID)
		return 1
	}

	s, err := sqlite.Open(effectiveDBPath)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}
	defer func() { _ = s.Close() }()

	ctx, cancel := context.WithTimeout(context.Background(), runTimeout)
	defer cancel()

	rawMsgs, err := s.ListMessages(ctx, sessionID)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}
	activeCtx, err := s.LoadActiveContext(ctx, sessionID)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}

	hasActiveLLMSummary := activeCtx.Compaction != nil && activeCtx.Compaction.Strategy == store.CompactionStrategyLLMSummary

	if strategy == "prune" {
		if hasActiveLLMSummary {
			fmt.Fprintf(stderr, "error: session %q already has an active %s compaction (id=%d); use --strategy summarize or --strategy auto to avoid shadowing the existing summary\n",
				sessionID, store.CompactionStrategyLLMSummary, activeCtx.Compaction.ID)
			return 1
		}
		return runPruneCompact(ctx, s, sessionID, rawMsgs, activeCtx, *keepTurns, *maxToolBytes, *dryRun, *asJSON, stdout, stderr)
	}

	if strategy == "auto" && !hasActiveLLMSummary {
		plan, err := compact.PruneToolOutputs(rawMsgs, compact.PruneOptions{
			KeepTurns:    *keepTurns,
			MaxToolBytes: *maxToolBytes,
		})
		if err != nil {
			fmt.Fprintf(stderr, "error: %v\n", err)
			return 1
		}
		tokensBefore := compact.EstimateMessagesTokens(activeCtx.Messages)
		newlyPruned := computeNewlyPrunedCount(activeCtx, plan)
		savings := tokensBefore - plan.TokensAfter
		if newlyPruned > 0 && tokensBefore > 0 && savings*100 >= tokensBefore*compact.AutoPruneMinSavingsPercent {
			return finishPruneCompact(ctx, s, sessionID, activeCtx, plan, tokensBefore, newlyPruned, *dryRun, *asJSON, stdout, stderr)
		}
	}

	return runSummarizeCompact(ctx, s, sessionID, rawMsgs, activeCtx, compact.SummarizeOptions{
		Model:        strings.TrimSpace(*modelOverride),
		KeepTurns:    *keepTurns,
		MaxToolBytes: *maxToolBytes,
	}, *envFile, *dryRun, *asJSON, factory, stdout, stderr)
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

func runPruneCompact(
	ctx context.Context,
	s store.Store,
	sessionID string,
	rawMsgs []store.StoredMessage,
	activeCtx store.ActiveContext,
	keepTurns int,
	maxToolBytes int,
	dryRun bool,
	asJSON bool,
	stdout, stderr io.Writer,
) int {
	plan, err := compact.PruneToolOutputs(rawMsgs, compact.PruneOptions{
		KeepTurns:    keepTurns,
		MaxToolBytes: maxToolBytes,
	})
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}

	tokensBefore := compact.EstimateMessagesTokens(activeCtx.Messages)
	newlyPruned := computeNewlyPrunedCount(activeCtx, plan)
	return finishPruneCompact(ctx, s, sessionID, activeCtx, plan, tokensBefore, newlyPruned, dryRun, asJSON, stdout, stderr)
}

func finishPruneCompact(
	ctx context.Context,
	s store.Store,
	sessionID string,
	activeCtx store.ActiveContext,
	plan compact.PruneResult,
	tokensBefore int,
	newlyPruned int,
	dryRun bool,
	asJSON bool,
	stdout, stderr io.Writer,
) int {
	if newlyPruned == 0 {
		if asJSON {
			if err := writeJSON(stdout, compactResultJSON{
				SessionID:    sessionID,
				Strategy:     store.CompactionStrategyToolPrune,
				TokensBefore: tokensBefore,
				TokensAfter:  tokensBefore,
				Compacted:    false,
				DryRun:       dryRun,
			}); err != nil {
				fmt.Fprintf(stderr, "error: %v\n", err)
				return 1
			}
			return 0
		}
		fmt.Fprintln(stdout, "Nothing to compact.")
		return 0
	}

	tokensAfter := plan.TokensAfter
	var parentID int64
	if activeCtx.Compaction != nil {
		parentID = activeCtx.Compaction.ID
	}

	var compactionID int64
	if !dryRun {
		saved, err := s.SaveCompaction(ctx, store.Compaction{
			SessionID:          sessionID,
			ParentCompactionID: parentID,
			ThroughMessageID:   plan.ThroughMessageID,
			Strategy:           store.CompactionStrategyToolPrune,
			MetadataJSON:       plan.MetadataJSON,
			TokensBefore:       tokensBefore,
			TokensAfter:        tokensAfter,
		})
		if err != nil {
			fmt.Fprintf(stderr, "error: %v\n", err)
			return 1
		}
		compactionID = saved.ID
	}

	if asJSON {
		if err := writeJSON(stdout, compactResultJSON{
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
		}); err != nil {
			fmt.Fprintf(stderr, "error: %v\n", err)
			return 1
		}
		return 0
	}

	if dryRun {
		fmt.Fprintf(stdout, "Dry run: would compact session %s (strategy=%s, through_message_id=%d, pruned_tool_results=%d, tokens=%d -> %d)\n",
			sessionID,
			store.CompactionStrategyToolPrune,
			plan.ThroughMessageID,
			newlyPruned,
			tokensBefore,
			tokensAfter,
		)
	} else {
		fmt.Fprintf(stdout, "Compacted session %s (id=%d, strategy=%s, through_message_id=%d, pruned_tool_results=%d, tokens=%d -> %d)\n",
			sessionID,
			compactionID,
			store.CompactionStrategyToolPrune,
			plan.ThroughMessageID,
			newlyPruned,
			tokensBefore,
			tokensAfter,
		)
	}
	return 0
}

func runSummarizeCompact(
	ctx context.Context,
	s store.Store,
	sessionID string,
	rawMsgs []store.StoredMessage,
	activeCtx store.ActiveContext,
	opts compact.SummarizeOptions,
	envFile string,
	dryRun bool,
	asJSON bool,
	factory providerFactory,
	stdout, stderr io.Writer,
) int {
	plan, err := compact.PlanSummarize(rawMsgs, activeCtx.Compaction, opts)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}

	hasActiveLLMSummary := activeCtx.Compaction != nil && activeCtx.Compaction.Strategy == store.CompactionStrategyLLMSummary

	if plan.ThroughMessageID == 0 {
		if asJSON {
			if err := writeJSON(stdout, compactResultJSON{
				SessionID:          sessionID,
				ParentCompactionID: plan.ParentCompactionID,
				Strategy:           store.CompactionStrategyLLMSummary,
				TokensBefore:       plan.TokensBefore,
				TokensAfter:        plan.TokensBefore,
				Compacted:          false,
				DryRun:             dryRun,
			}); err != nil {
				fmt.Fprintf(stderr, "error: %v\n", err)
				return 1
			}
			return 0
		}
		if hasActiveLLMSummary {
			fmt.Fprintln(stdout, "Nothing new to compact.")
		} else {
			fmt.Fprintln(stdout, "Nothing to compact.")
		}
		return 0
	}

	if dryRun {
		if asJSON {
			if err := writeJSON(stdout, compactResultJSON{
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
			}); err != nil {
				fmt.Fprintf(stderr, "error: %v\n", err)
				return 1
			}
			return 0
		}
		fmt.Fprintf(stdout, "Dry run: would compact session %s (strategy=%s, through_message_id=%d, messages=%d, estimated_input_tokens=%d, tokens_before=%d)\n",
			sessionID,
			store.CompactionStrategyLLMSummary,
			plan.ThroughMessageID,
			plan.MessageCount,
			plan.EstimatedInputTokens,
			plan.TokensBefore,
		)
		return 0
	}

	cfg, err := config.Load(envFile)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}
	p, err := factory(ctx, cfg)
	if err != nil {
		if errors.Is(err, provider.ErrMissingAPIKey) {
			fmt.Fprintf(stderr, "error: %v (set GEMINI_API_KEY in environment or %s)\n", err, envFile)
			return 1
		}
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}

	res, err := compact.Summarize(ctx, p, rawMsgs, activeCtx.Compaction, opts)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}
	if res.Model == "" {
		res.Model = cfg.DefaultModel
	}

	saved, err := s.SaveCompaction(ctx, store.Compaction{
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
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}

	if asJSON {
		if err := writeJSON(stdout, compactResultJSON{
			SessionID:          sessionID,
			CompactionID:       saved.ID,
			ParentCompactionID: res.ParentCompactionID,
			Strategy:           store.CompactionStrategyLLMSummary,
			Model:              res.Model,
			ThroughMessageID:   res.ThroughMessageID,
			MessageCount:       plan.MessageCount,
			TokensBefore:       res.TokensBefore,
			TokensAfter:        res.TokensAfter,
			Compacted:          true,
		}); err != nil {
			fmt.Fprintf(stderr, "error: %v\n", err)
			return 1
		}
		return 0
	}

	fmt.Fprintf(stdout, "Compacted session %s (id=%d, strategy=%s, model=%s, through_message_id=%d, messages=%d, tokens=%d -> %d)\n",
		sessionID,
		saved.ID,
		store.CompactionStrategyLLMSummary,
		res.Model,
		res.ThroughMessageID,
		plan.MessageCount,
		res.TokensBefore,
		res.TokensAfter,
	)
	return 0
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

func toCompactionJSON(c store.Compaction) compactionJSON {
	return compactionJSON{
		ID:                 c.ID,
		ParentCompactionID: c.ParentCompactionID,
		ThroughMessageID:   c.ThroughMessageID,
		Strategy:           c.Strategy,
		Model:              c.Model,
		MetadataJSON:       c.MetadataJSON,
		TokensBefore:       c.TokensBefore,
		TokensAfter:        c.TokensAfter,
		CreatedAt:          c.CreatedAt.UTC(),
	}
}

func runSessionsDelete(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("nano-harness sessions delete", flag.ContinueOnError)
	fs.SetOutput(stderr)

	dbPath := fs.String("db", "", "Path to SQLite session database (overrides NANO_HARNESS_DB)")

	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "Usage: nano-harness sessions delete [--db <path>] <session-id>\n\nFlags:\n")
		fs.PrintDefaults()
	}

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() != 1 {
		fmt.Fprintf(stderr, "error: <session-id> is required\n")
		fs.Usage()
		return 2
	}
	sessionID := strings.TrimSpace(fs.Arg(0))
	if sessionID == "" {
		fmt.Fprintf(stderr, "error: <session-id> must not be empty\n")
		fs.Usage()
		return 2
	}

	effectiveDBPath, err := resolveSessionsDBPath(*dbPath)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}

	exists, err := dbFileExists(effectiveDBPath)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}
	if !exists {
		fmt.Fprintf(stderr, "error: %v: %s\n", store.ErrSessionNotFound, sessionID)
		return 1
	}

	s, err := sqlite.Open(effectiveDBPath)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}
	defer func() { _ = s.Close() }()

	ctx, cancel := context.WithTimeout(context.Background(), sessionOpTimeout)
	defer cancel()

	if err := s.DeleteSession(ctx, sessionID); err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}

	fmt.Fprintf(stdout, "Deleted session %s\n", sessionID)
	return 0
}

func runSessionsExport(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("nano-harness sessions export", flag.ContinueOnError)
	fs.SetOutput(stderr)

	dbPath := fs.String("db", "", "Path to SQLite session database (overrides NANO_HARNESS_DB)")
	outPath := fs.String("out", "", "Write JSONL output to file path instead of stdout")

	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "Usage: nano-harness sessions export [--db <path>] [--out <path>] <session-id>\n\nFlags:\n")
		fs.PrintDefaults()
	}

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() != 1 {
		fmt.Fprintf(stderr, "error: <session-id> is required\n")
		fs.Usage()
		return 2
	}
	sessionID := strings.TrimSpace(fs.Arg(0))
	if sessionID == "" {
		fmt.Fprintf(stderr, "error: <session-id> must not be empty\n")
		fs.Usage()
		return 2
	}

	effectiveDBPath, err := resolveSessionsDBPath(*dbPath)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}

	exists, err := dbFileExists(effectiveDBPath)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}
	if !exists {
		fmt.Fprintf(stderr, "error: %v: %s\n", store.ErrSessionNotFound, sessionID)
		return 1
	}

	s, err := sqlite.Open(effectiveDBPath)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}
	defer func() { _ = s.Close() }()

	ctx, cancel := context.WithTimeout(context.Background(), sessionOpTimeout)
	defer cancel()

	// Verify session exists before opening/creating --out file.
	if _, err := s.GetSession(ctx, sessionID); err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}

	target := stdout
	var outFile *os.File
	if p := strings.TrimSpace(*outPath); p != "" {
		if dir := filepath.Dir(p); dir != "" && dir != "." {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				fmt.Fprintf(stderr, "error: %v\n", err)
				return 1
			}
		}
		f, err := os.Create(p)
		if err != nil {
			fmt.Fprintf(stderr, "error: %v\n", err)
			return 1
		}
		outFile = f
		target = f
	}

	exportErr := store.ExportJSONL(ctx, s, sessionID, target)
	if outFile != nil {
		closeErr := outFile.Close()
		if exportErr == nil && closeErr != nil {
			exportErr = closeErr
		}
	}
	if exportErr != nil {
		fmt.Fprintf(stderr, "error: %v\n", exportErr)
		return 1
	}

	return 0
}

func runSessionsImport(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("nano-harness sessions import", flag.ContinueOnError)
	fs.SetOutput(stderr)

	dbPath := fs.String("db", "", "Path to SQLite session database (overrides NANO_HARNESS_DB)")
	idFlag := fs.String("id", "", "Session ID for the imported session (defaults to filename without .jsonl)")

	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "Usage: nano-harness sessions import [--db <path>] [--id <session-id>] <path.jsonl>\n\nFlags:\n")
		fs.PrintDefaults()
	}

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() != 1 {
		fmt.Fprintf(stderr, "error: <path.jsonl> is required\n")
		fs.Usage()
		return 2
	}
	jsonlPath := strings.TrimSpace(fs.Arg(0))
	if jsonlPath == "" {
		fmt.Fprintf(stderr, "error: <path.jsonl> must not be empty\n")
		fs.Usage()
		return 2
	}

	rawID := strings.TrimSpace(*idFlag)
	if rawID == "" {
		base := filepath.Base(jsonlPath)
		rawID = strings.TrimSuffix(base, ".jsonl")
	}
	sessionID, err := validateSessionID(rawID)
	if err != nil {
		fmt.Fprintf(stderr, "error: invalid session ID: %v\n", err)
		return 2
	}

	f, err := os.Open(jsonlPath)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}
	defer func() { _ = f.Close() }()

	effectiveDBPath, err := resolveSessionsDBPath(*dbPath)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}

	s, err := sqlite.Open(effectiveDBPath)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}
	defer func() { _ = s.Close() }()

	ctx, cancel := context.WithTimeout(context.Background(), sessionOpTimeout)
	defer cancel()

	sess, err := store.ImportJSONL(ctx, s, sessionID, f)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}

	fmt.Fprintf(stdout, "Imported session %s (%d runs)\n", sess.ID, sess.RunCount)
	return 0
}

func toSessionJSON(s store.Session) sessionJSON {
	return sessionJSON{
		ID:        s.ID,
		Title:     s.Title,
		WorkDir:   s.WorkDir,
		Model:     s.Model,
		CreatedAt: s.CreatedAt.UTC(),
		UpdatedAt: s.UpdatedAt.UTC(),
		RunCount:  s.RunCount,
	}
}

func toRunJSON(r store.Run) runJSON {
	var finishedAt *time.Time
	if r.FinishedAt != nil {
		t := r.FinishedAt.UTC()
		finishedAt = &t
	}
	return runJSON{
		ID:         r.ID,
		Model:      r.Model,
		Steps:      r.Steps,
		StopReason: r.StopReason,
		Error:      r.Error,
		Usage:      r.Usage,
		StartedAt:  r.StartedAt.UTC(),
		FinishedAt: finishedAt,
	}
}

func writeJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}
