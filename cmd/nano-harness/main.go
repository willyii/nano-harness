package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unicode"

	"github.com/WillYii/nano-harness/internal/compact"
	"github.com/WillYii/nano-harness/internal/config"
	"github.com/WillYii/nano-harness/internal/loop"
	"github.com/WillYii/nano-harness/internal/provider"
	"github.com/WillYii/nano-harness/internal/provider/gemini"
	"github.com/WillYii/nano-harness/internal/service"
	"github.com/WillYii/nano-harness/internal/store/sqlite"
	"github.com/WillYii/nano-harness/internal/tool"
	"github.com/WillYii/nano-harness/internal/trace"
)

// Compile-time check that *tool.Registry satisfies loop.ToolExecutor without
// introducing an import dependency from internal/tool to internal/loop.
var _ loop.ToolExecutor = (*tool.Registry)(nil)

// version can be overridden at build time via -ldflags "-X main.version=...".
var version = "dev"

const (
	runTimeout      = 3 * time.Minute
	finishTimeout   = 5 * time.Second
	maxSessionIDLen = 128
)

type sessionMode int

const (
	sessionModeNone sessionMode = iota
	sessionModeLegacyJSONL
	sessionModeSQLite
)

type providerFactory func(ctx context.Context, cfg config.Config) (provider.Provider, error)

func defaultProviderFactory(ctx context.Context, cfg config.Config) (provider.Provider, error) {
	return gemini.New(ctx, gemini.Options{
		APIKey:       cfg.GeminiAPIKey,
		DefaultModel: cfg.DefaultModel,
	})
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	return runWithFactory(args, stdout, stderr, defaultProviderFactory)
}

func runWithFactory(args []string, stdout, stderr io.Writer, factory providerFactory) int {
	return runWithContext(nil, args, stdout, stderr, factory)
}

func runWithContext(sigCtx context.Context, args []string, stdout, stderr io.Writer, factory providerFactory) int {
	if len(args) > 0 && args[0] == "sessions" {
		return runSessions(args[1:], stdout, stderr, factory)
	}
	if len(args) > 0 && args[0] == "serve" {
		if sigCtx != nil {
			return runServeWithContext(sigCtx, args[1:], stdout, stderr, factory, nil)
		}
		return runServe(args[1:], stdout, stderr, factory)
	}

	fs := flag.NewFlagSet("nano-harness", flag.ContinueOnError)
	fs.SetOutput(stderr)

	showVersion := fs.Bool("version", false, "Print version information and exit")
	envFile := fs.String("env-file", ".env", "Path to optional .env file")
	prompt := fs.String("prompt", "", "Run the agent loop with the given prompt and print the final reply")
	modelOverride := fs.String("model", "", "Optional model override for this invocation")
	showThoughts := fs.Bool("show-thoughts", false, "Print model reasoning thoughts to stderr when present")
	maxSteps := fs.Int("max-steps", loop.DefaultMaxSteps, "Maximum agent loop steps")
	noTools := fs.Bool("no-tools", false, "Disable local tools for single-turn pure chat")
	verbose := fs.Bool("verbose", false, "Print step and tool lifecycle events to stderr")
	tracePath := fs.String("trace", "", "Append structured JSONL trajectory events to the given file path")
	sessionArg := fs.String("session", "", "Session ID (SQLite) or .jsonl file path for multi-turn persistence")
	dbPath := fs.String("db", "", "Path to SQLite session database (overrides NANO_HARNESS_DB)")
	contextLimit := fs.Int("context-limit", 0, "Context token budget for automatic compaction (overrides NANO_HARNESS_CONTEXT_LIMIT)")
	noAutoCompact := fs.Bool("no-auto-compact", false, "Disable automatic pre-run and mid-loop context compaction")

	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "Usage: nano-harness [flags]\n")
		fmt.Fprintf(fs.Output(), "       nano-harness sessions <list|show|compact|delete|export|import> [flags]\n")
		fmt.Fprintf(fs.Output(), "       nano-harness serve [flags]\n\n")
		fmt.Fprintf(fs.Output(), "A minimal, hackable AI agent harness.\n\n")
		fmt.Fprintf(fs.Output(), "Flags:\n")
		fs.PrintDefaults()
	}

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	if *showVersion {
		fmt.Fprintf(stdout, "nano-harness %s\n", version)
		return 0
	}

	if *maxSteps <= 0 {
		fmt.Fprintf(stderr, "error: --max-steps must be greater than 0\n")
		return 2
	}

	sessionSet := false
	contextLimitSet := false
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "session":
			sessionSet = true
		case "context-limit":
			contextLimitSet = true
		}
	})

	if contextLimitSet && *contextLimit <= 0 {
		fmt.Fprintf(stderr, "error: --context-limit must be greater than 0\n")
		return 2
	}

	trPath := strings.TrimSpace(*tracePath)
	mode := sessionModeNone
	var sessPath string
	var sessionID string

	if sessionSet {
		trimmed := strings.TrimSpace(*sessionArg)
		if isLegacyJSONLSession(trimmed) {
			mode = sessionModeLegacyJSONL
			sessPath = trimmed
			if trPath != "" {
				fmt.Fprintf(stderr, "error: --session (JSONL file) and --trace are mutually exclusive\n")
				return 2
			}
		} else {
			id, err := validateSessionID(*sessionArg)
			if err != nil {
				fmt.Fprintf(stderr, "error: invalid --session: %v\n", err)
				return 2
			}
			mode = sessionModeSQLite
			sessionID = id
		}
	}

	cfg, err := config.Load(*envFile)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		if errors.Is(err, config.ErrInvalidConfig) {
			return 2
		}
		return 1
	}

	effectiveModel := cfg.DefaultModel
	if m := strings.TrimSpace(*modelOverride); m != "" {
		effectiveModel = m
	}
	effectiveDBPath := cfg.DBPath
	if d := strings.TrimSpace(*dbPath); d != "" {
		effectiveDBPath = d
	}
	effectiveContextLimit := cfg.ContextLimit
	if contextLimitSet {
		effectiveContextLimit = *contextLimit
	}

	if *prompt == "" && mode == sessionModeNone {
		fmt.Fprintf(stdout, "nano-harness %s (model=%s, workdir=%s)\n", version, effectiveModel, cfg.WorkDir)
		return 0
	}

	if sigCtx == nil {
		var stop context.CancelFunc
		sigCtx, stop = signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
	}

	if mode == sessionModeSQLite {
		return runSQLiteSession(sigCtx, sqliteRunParams{
			cfg:           cfg,
			envFile:       *envFile,
			dbPath:        effectiveDBPath,
			dbFlag:        strings.TrimSpace(*dbPath),
			sessionID:     sessionID,
			prompt:        *prompt,
			modelOverride: strings.TrimSpace(*modelOverride),
			maxSteps:      *maxSteps,
			noTools:       *noTools,
			noAutoCompact: *noAutoCompact,
			contextLimit:  effectiveContextLimit,
			showThoughts:  *showThoughts,
			verbose:       *verbose,
			tracePath:     trPath,
			factory:       factory,
			stdout:        stdout,
			stderr:        stderr,
		})
	}

	ctx, cancel := context.WithTimeout(sigCtx, runTimeout)
	defer cancel()

	var (
		history       []provider.Message
		hasRawHistory bool
		lastRawRole   provider.Role
	)

	if mode == sessionModeLegacyJSONL {
		loaded, err := trace.LoadHistory(sessPath)
		if err != nil {
			fmt.Fprintf(stderr, "error: %v\n", err)
			return 1
		}
		history = loaded
		hasRawHistory = len(history) > 0
		if hasRawHistory {
			lastRawRole = history[len(history)-1].Role
		}
	}

	if *prompt != "" {
		userMsg := provider.NewTextMessage(provider.RoleUser, *prompt)
		history = append(history, userMsg)
	} else {
		if !hasRawHistory {
			fmt.Fprintf(stderr, "error: --prompt is required when starting a new session\n")
			return 2
		}
		if lastRawRole != provider.RoleTool && lastRawRole != provider.RoleUser {
			fmt.Fprintf(stderr, "error: session already ended with an assistant reply; pass --prompt to continue\n")
			return 2
		}
	}

	p, err := factory(ctx, cfg)
	if err != nil {
		if errors.Is(err, provider.ErrMissingAPIKey) {
			fmt.Fprintf(stderr, "error: %v (set GEMINI_API_KEY in environment or %s)\n", err, *envFile)
			return 1
		}
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}

	var tools loop.ToolExecutor
	if !*noTools {
		reg, err := tool.DefaultLocalTools(cfg.WorkDir)
		if err != nil {
			fmt.Fprintf(stderr, "error: %v\n", err)
			return 1
		}
		tools = reg
	}

	var traceWriter *trace.Writer
	outputTracePath := trPath
	if mode == sessionModeLegacyJSONL {
		outputTracePath = sessPath
	}
	if outputTracePath != "" {
		tw, err := trace.OpenFile(outputTracePath, "")
		if err != nil {
			fmt.Fprintf(stderr, "error: %v\n", err)
			return 1
		}
		traceWriter = tw
		defer func() {
			if traceWriter != nil {
				_ = traceWriter.Close()
			}
		}()
	}

	onEvent := makeCLIEventHandler(traceWriter, stderr, *showThoughts, *verbose)

	var compactor loop.Compactor
	if !*noAutoCompact && !(mode == sessionModeNone && *noTools) {
		autoOpts := compact.AutoOptions{
			Provider:     p,
			Model:        strings.TrimSpace(*modelOverride),
			ContextLimit: effectiveContextLimit,
			Threshold:    cfg.CompactThreshold,
		}
		if *verbose {
			autoOpts.OnWarning = func(msg string) {
				fmt.Fprintf(stderr, "warning: %s\n", msg)
			}
		}
		compactor = compact.NewAutoCompactor(autoOpts)
	}

	runner, err := loop.New(p, tools, loop.Options{
		Model:     strings.TrimSpace(*modelOverride),
		MaxSteps:  *maxSteps,
		OnEvent:   onEvent,
		Compactor: compactor,
	})
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}

	res, runErr := runner.Run(ctx, history)

	var traceErr error
	if traceWriter != nil {
		traceErr = traceWriter.Err()
		closeErr := traceWriter.Close()
		traceWriter = nil
		if closeErr != nil && traceErr == nil {
			traceErr = closeErr
		}
		if traceErr != nil {
			fmt.Fprintf(stderr, "error: trace: %v\n", traceErr)
		}
	}

	if runErr != nil {
		fmt.Fprintf(stderr, "error: %v\n", runErr)
		if errors.Is(runErr, loop.ErrMaxStepsReached) && mode == sessionModeLegacyJSONL {
			fmt.Fprintf(stderr, "hint: session saved to %s; resume with: nano-harness --session %s\n", sessPath, sessPath)
		}
		return 1
	}
	if traceErr != nil {
		return 1
	}

	printFinalReply(stdout, res.FinalMessage.Text())
	return 0
}

type sqliteRunParams struct {
	cfg           config.Config
	envFile       string
	dbPath        string
	dbFlag        string
	sessionID     string
	prompt        string
	modelOverride string
	maxSteps      int
	noTools       bool
	noAutoCompact bool
	contextLimit  int
	showThoughts  bool
	verbose       bool
	tracePath     string
	factory       providerFactory
	stdout        io.Writer
	stderr        io.Writer
}

func runSQLiteSession(sigCtx context.Context, p sqliteRunParams) int {
	sessionStore, err := sqlite.Open(p.dbPath)
	if err != nil {
		fmt.Fprintf(p.stderr, "error: %v\n", err)
		return 1
	}
	defer func() { _ = sessionStore.Close() }()

	var traceWriter *trace.Writer
	if p.tracePath != "" {
		tw, err := trace.OpenFile(p.tracePath, "")
		if err != nil {
			fmt.Fprintf(p.stderr, "error: %v\n", err)
			return 1
		}
		traceWriter = tw
		defer func() {
			if traceWriter != nil {
				_ = traceWriter.Close()
			}
		}()
	}

	svc, err := service.New(service.Options{
		Store: sessionStore,
		ProviderFactory: func(pctx context.Context) (provider.Provider, error) {
			return p.factory(pctx, p.cfg)
		},
		DefaultModel:      p.cfg.DefaultModel,
		DefaultWorkDir:    p.cfg.WorkDir,
		AllowedWorkDirs:   nil,
		ContextLimit:      p.contextLimit,
		CompactThreshold:  p.cfg.CompactThreshold,
		DefaultMaxSteps:   p.maxSteps,
		DefaultRunTimeout: runTimeout,
		FinishTimeout:     finishTimeout,
	})
	if err != nil {
		fmt.Fprintf(p.stderr, "error: %v\n", err)
		return 1
	}
	defer func() {
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), finishTimeout)
		_ = svc.Shutdown(shutdownCtx)
		shutdownCancel()
	}()

	var onWarning func(string)
	if p.verbose {
		onWarning = func(msg string) {
			fmt.Fprintf(p.stderr, "warning: %s\n", msg)
		}
	}

	startCtx, startCancel := context.WithTimeout(sigCtx, runTimeout)
	handle, err := svc.StartRun(startCtx, p.sessionID, service.StartRunRequest{
		Prompt:          p.prompt,
		Model:           p.modelOverride,
		MaxSteps:        p.maxSteps,
		NoTools:         p.noTools,
		NoAutoCompact:   p.noAutoCompact,
		ContextLimit:    p.contextLimit,
		Timeout:         runTimeout,
		CreateIfMissing: true,
		OnEvent:         makeCLIEventHandler(traceWriter, p.stderr, p.showThoughts, p.verbose),
		OnWarning:       onWarning,
	})
	startCancel()
	if err != nil {
		return writeStartRunError(p.stderr, err, p.envFile)
	}

	outcome, waitErr := handle.Wait(sigCtx)
	if waitErr != nil {
		cancelCtx, cancelDone := context.WithTimeout(context.Background(), finishTimeout)
		_, cancelErr := svc.CancelRun(cancelCtx, handle.SessionID, handle.RunID)
		cancelDone()
		if cancelErr != nil {
			fmt.Fprintf(p.stderr, "error: %v\n", cancelErr)
			return 1
		}
		outcome, waitErr = handle.Wait(context.Background())
		if waitErr != nil {
			fmt.Fprintf(p.stderr, "error: %v\n", waitErr)
			return 1
		}
	}

	if outcome.StoreErr != nil {
		fmt.Fprintf(p.stderr, "error: store: %v\n", outcome.StoreErr)
	}

	var traceErr error
	if traceWriter != nil {
		traceErr = traceWriter.Err()
		closeErr := traceWriter.Close()
		traceWriter = nil
		if closeErr != nil && traceErr == nil {
			traceErr = closeErr
		}
		if traceErr != nil {
			fmt.Fprintf(p.stderr, "error: trace: %v\n", traceErr)
		}
	}

	if outcome.RunErr != nil {
		fmt.Fprintf(p.stderr, "error: %v\n", outcome.RunErr)
		if errors.Is(outcome.RunErr, loop.ErrMaxStepsReached) {
			if p.dbFlag != "" {
				fmt.Fprintf(p.stderr, "hint: session %q saved; resume with: nano-harness --db %s --session %s\n", p.sessionID, p.dbFlag, p.sessionID)
			} else {
				fmt.Fprintf(p.stderr, "hint: session %q saved; resume with: nano-harness --session %s\n", p.sessionID, p.sessionID)
			}
		}
		return 1
	}
	if outcome.StoreErr != nil || traceErr != nil {
		return 1
	}

	printFinalReply(p.stdout, outcome.Result.FinalMessage.Text())
	return 0
}

func writeStartRunError(stderr io.Writer, err error, envFile string) int {
	if errors.Is(err, provider.ErrMissingAPIKey) {
		fmt.Fprintf(stderr, "error: %v (set GEMINI_API_KEY in environment or %s)\n", err, envFile)
		return 1
	}
	if errors.Is(err, service.ErrInvalidInput) {
		msg := err.Error()
		switch {
		case strings.Contains(msg, "prompt is required when starting a new session"):
			fmt.Fprintf(stderr, "error: --prompt is required when starting a new session\n")
		case strings.Contains(msg, "session already ended with an assistant reply"):
			fmt.Fprintf(stderr, "error: session already ended with an assistant reply; pass --prompt to continue\n")
		default:
			fmt.Fprintf(stderr, "error: %v\n", err)
		}
		return 2
	}
	fmt.Fprintf(stderr, "error: %v\n", err)
	return 1
}

func makeCLIEventHandler(traceWriter *trace.Writer, stderr io.Writer, showThoughts, verbose bool) loop.EventHandler {
	return func(ev loop.Event) {
		if traceWriter != nil {
			traceWriter.Record(ev)
		}
		switch ev.Type {
		case loop.EventModelResponse:
			if showThoughts && ev.Response != nil {
				if thoughts := ev.Response.Message.Thoughts(); thoughts != "" {
					fmt.Fprint(stderr, thoughts)
					if !strings.HasSuffix(thoughts, "\n") {
						fmt.Fprintln(stderr)
					}
				}
			}
		case loop.EventToolCallStart:
			if verbose && ev.ToolCall != nil {
				fmt.Fprintf(stderr, "[step %d] tool_call %s %s\n", ev.Step, ev.ToolCall.Name, formatToolArgs(ev.ToolCall.Args))
			}
		case loop.EventToolCallResult:
			if verbose && ev.ToolResult != nil {
				status := "ok"
				if ev.ToolResult.IsError {
					status = "error"
				}
				fmt.Fprintf(stderr, "[step %d] tool_result %s (%s)\n", ev.Step, ev.ToolResult.Name, status)
			}
		case loop.EventContextCompacted:
			if verbose && ev.Compaction != nil {
				fmt.Fprintf(stderr, "[step %d] context_compacted strategy=%s tokens=%d->%d\n",
					ev.Step, ev.Compaction.Strategy, ev.Compaction.TokensBefore, ev.Compaction.TokensAfter)
			}
		}
	}
}

func printFinalReply(stdout io.Writer, text string) {
	if text != "" {
		fmt.Fprint(stdout, text)
		if !strings.HasSuffix(text, "\n") {
			fmt.Fprintln(stdout)
		}
	}
}

func isLegacyJSONLSession(val string) bool {
	return strings.HasSuffix(val, ".jsonl") ||
		strings.ContainsRune(val, '/') ||
		strings.ContainsRune(val, filepath.Separator)
}

func validateSessionID(raw string) (string, error) {
	id := strings.TrimSpace(raw)
	if id == "" {
		return "", errors.New("session ID must not be empty")
	}
	if len(id) > maxSessionIDLen {
		return "", fmt.Errorf("session ID exceeds maximum length of %d characters", maxSessionIDLen)
	}
	for _, r := range id {
		if unicode.IsControl(r) {
			return "", errors.New("session ID must not contain control characters")
		}
	}
	return id, nil
}

func formatToolArgs(args map[string]any) string {
	if len(args) == 0 {
		return "{}"
	}
	b, err := json.Marshal(args)
	if err != nil {
		return fmt.Sprintf("%v", args)
	}
	return string(b)
}
