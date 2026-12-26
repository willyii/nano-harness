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
	"github.com/WillYii/nano-harness/internal/service"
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

func openSessionService(dbPath string, opts service.Options) (*service.Service, func(), error) {
	s, err := sqlite.Open(dbPath)
	if err != nil {
		return nil, nil, err
	}
	opts.Store = s
	svc, err := service.New(opts)
	if err != nil {
		_ = s.Close()
		return nil, nil, err
	}
	cleanup := func() {
		_ = svc.Close()
		_ = s.Close()
	}
	return svc, cleanup, nil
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

	svc, cleanup, err := openSessionService(effectiveDBPath, service.Options{})
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), sessionOpTimeout)
	defer cancel()

	sessions, err := svc.ListSessions(ctx, store.ListOptions{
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

	svc, cleanup, err := openSessionService(effectiveDBPath, service.Options{})
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), sessionOpTimeout)
	defer cancel()

	detail, err := svc.GetSession(ctx, sessionID)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}

	sess := detail.Session
	runs := detail.Runs
	compactions := detail.Compactions

	if *asJSON {
		runItems := make([]runJSON, 0, len(runs))
		for _, rs := range runs {
			runItems = append(runItems, toRunJSON(rs.Run))
		}
		compItems := make([]compactionJSON, 0, len(compactions))
		for _, c := range compactions {
			compItems = append(compItems, toCompactionJSON(c))
		}
		out := sessionDetailJSON{
			Session:      toSessionJSON(sess),
			MessageCount: detail.MessageCount,
			Compactions:  compItems,
			Runs:         runItems,
		}
		if err := writeJSON(stdout, out); err != nil {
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
	fmt.Fprintf(stdout, "Messages:  %d\n", detail.MessageCount)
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
		for _, rs := range runs {
			r := rs.Run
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

	// Load config eagerly so DefaultModel is available to CompactSession when
	// summarizing, while deferring any config error until ProviderFactory is
	// actually invoked (so prune and --dry-run remain unaffected).
	cfg, cfgErr := config.Load(*envFile)
	defaultModel := ""
	if cfgErr == nil {
		defaultModel = cfg.DefaultModel
	}

	svc, cleanup, err := openSessionService(effectiveDBPath, service.Options{
		DefaultModel: defaultModel,
		ProviderFactory: func(pctx context.Context) (provider.Provider, error) {
			if cfgErr != nil {
				return nil, cfgErr
			}
			return factory(pctx, cfg)
		},
	})
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), runTimeout)
	defer cancel()

	res, err := svc.CompactSession(ctx, sessionID, service.CompactRequest{
		Strategy:     strategy,
		KeepTurns:    keepTurns,
		MaxToolBytes: *maxToolBytes,
		Model:        strings.TrimSpace(*modelOverride),
		DryRun:       *dryRun,
	})
	if err != nil {
		if errors.Is(err, provider.ErrMissingAPIKey) {
			fmt.Fprintf(stderr, "error: %v (set GEMINI_API_KEY in environment or %s)\n", err, *envFile)
			return 1
		}
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}

	if *asJSON {
		if err := writeJSON(stdout, compactResultJSON{
			SessionID:            res.SessionID,
			CompactionID:         res.CompactionID,
			ParentCompactionID:   res.ParentCompactionID,
			Strategy:             res.Strategy,
			Model:                res.Model,
			ThroughMessageID:     res.ThroughMessageID,
			PrunedToolResults:    res.PrunedToolResults,
			MessageCount:         res.MessageCount,
			EstimatedInputTokens: res.EstimatedInputTokens,
			TokensBefore:         res.TokensBefore,
			TokensAfter:          res.TokensAfter,
			Compacted:            res.Compacted,
			DryRun:               res.DryRun,
		}); err != nil {
			fmt.Fprintf(stderr, "error: %v\n", err)
			return 1
		}
		return 0
	}

	if !res.Compacted && res.ThroughMessageID == 0 {
		if res.Strategy == store.CompactionStrategyLLMSummary && res.HasActiveLLMSummary {
			fmt.Fprintln(stdout, "Nothing new to compact.")
		} else {
			fmt.Fprintln(stdout, "Nothing to compact.")
		}
		return 0
	}

	if res.Strategy == store.CompactionStrategyToolPrune {
		if res.DryRun {
			fmt.Fprintf(stdout, "Dry run: would compact session %s (strategy=%s, through_message_id=%d, pruned_tool_results=%d, tokens=%d -> %d)\n",
				res.SessionID,
				res.Strategy,
				res.ThroughMessageID,
				res.PrunedToolResults,
				res.TokensBefore,
				res.TokensAfter,
			)
		} else {
			fmt.Fprintf(stdout, "Compacted session %s (id=%d, strategy=%s, through_message_id=%d, pruned_tool_results=%d, tokens=%d -> %d)\n",
				res.SessionID,
				res.CompactionID,
				res.Strategy,
				res.ThroughMessageID,
				res.PrunedToolResults,
				res.TokensBefore,
				res.TokensAfter,
			)
		}
		return 0
	}

	if res.DryRun {
		fmt.Fprintf(stdout, "Dry run: would compact session %s (strategy=%s, through_message_id=%d, messages=%d, estimated_input_tokens=%d, tokens_before=%d)\n",
			res.SessionID,
			res.Strategy,
			res.ThroughMessageID,
			res.MessageCount,
			res.EstimatedInputTokens,
			res.TokensBefore,
		)
		return 0
	}

	fmt.Fprintf(stdout, "Compacted session %s (id=%d, strategy=%s, model=%s, through_message_id=%d, messages=%d, tokens=%d -> %d)\n",
		res.SessionID,
		res.CompactionID,
		res.Strategy,
		res.Model,
		res.ThroughMessageID,
		res.MessageCount,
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

	svc, cleanup, err := openSessionService(effectiveDBPath, service.Options{})
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), sessionOpTimeout)
	defer cancel()

	if err := svc.DeleteSession(ctx, sessionID); err != nil {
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

	svc, cleanup, err := openSessionService(effectiveDBPath, service.Options{})
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), sessionOpTimeout)
	defer cancel()

	// Verify session exists before opening/creating --out file.
	if _, err := svc.GetSession(ctx, sessionID); err != nil {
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

	exportErr := svc.ExportJSONL(ctx, sessionID, target)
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

	svc, cleanup, err := openSessionService(effectiveDBPath, service.Options{})
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), sessionOpTimeout)
	defer cancel()

	sess, err := svc.ImportJSONL(ctx, sessionID, f)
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
