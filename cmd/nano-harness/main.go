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
	"github.com/WillYii/nano-harness/internal/store"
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
	if len(args) > 0 && args[0] == "sessions" {
		return runSessions(args[1:], stdout, stderr, factory)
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
		fmt.Fprintf(fs.Output(), "       nano-harness sessions <list|show|compact|delete|export|import> [flags]\n\n")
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

	sigCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	ctx, cancel := context.WithTimeout(sigCtx, runTimeout)
	defer cancel()

	var (
		history            []provider.Message
		hasRawHistory      bool
		lastRawRole        provider.Role
		sessionStore       store.Store
		isNewSQLiteSession bool
	)

	switch mode {
	case sessionModeLegacyJSONL:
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

	case sessionModeSQLite:
		s, err := sqlite.Open(effectiveDBPath)
		if err != nil {
			fmt.Fprintf(stderr, "error: %v\n", err)
			return 1
		}
		sessionStore = s
		defer func() { _ = sessionStore.Close() }()

		_, err = sessionStore.GetSession(ctx, sessionID)
		if err != nil {
			if errors.Is(err, store.ErrSessionNotFound) {
				if *prompt == "" {
					fmt.Fprintf(stderr, "error: --prompt is required when starting a new session\n")
					return 2
				}
				isNewSQLiteSession = true
			} else {
				fmt.Fprintf(stderr, "error: %v\n", err)
				return 1
			}
		} else {
			activeCtx, err := sessionStore.LoadActiveContext(ctx, sessionID)
			if err != nil {
				fmt.Fprintf(stderr, "error: %v\n", err)
				return 1
			}
			history = activeCtx.Messages
			hasRawHistory = activeCtx.RawCount > 0
			lastRawRole = activeCtx.LastRawRole
		}
	}

	var initialMessages []provider.Message
	if *prompt != "" {
		userMsg := provider.NewTextMessage(provider.RoleUser, *prompt)
		history = append(history, userMsg)
		initialMessages = []provider.Message{userMsg}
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
		defer func() { _ = traceWriter.Close() }()
	}

	var runWriter store.RunWriter
	if mode == sessionModeSQLite {
		if isNewSQLiteSession {
			if _, err := sessionStore.CreateSession(ctx, store.Session{
				ID:      sessionID,
				WorkDir: cfg.WorkDir,
				Model:   effectiveModel,
			}); err != nil {
				fmt.Fprintf(stderr, "error: %v\n", err)
				return 1
			}
		}
		rw, err := sessionStore.BeginRun(ctx, sessionID, store.Run{
			Model: effectiveModel,
		}, initialMessages)
		if err != nil {
			fmt.Fprintf(stderr, "error: %v\n", err)
			return 1
		}
		runWriter = rw
	}

	onEvent := func(ev loop.Event) {
		if runWriter != nil {
			runWriter.Record(ev)
		}
		if traceWriter != nil {
			traceWriter.Record(ev)
		}
		switch ev.Type {
		case loop.EventModelResponse:
			if *showThoughts && ev.Response != nil {
				if thoughts := ev.Response.Message.Thoughts(); thoughts != "" {
					fmt.Fprint(stderr, thoughts)
					if !strings.HasSuffix(thoughts, "\n") {
						fmt.Fprintln(stderr)
					}
				}
			}
		case loop.EventToolCallStart:
			if *verbose && ev.ToolCall != nil {
				fmt.Fprintf(stderr, "[step %d] tool_call %s %s\n", ev.Step, ev.ToolCall.Name, formatToolArgs(ev.ToolCall.Args))
			}
		case loop.EventToolCallResult:
			if *verbose && ev.ToolResult != nil {
				status := "ok"
				if ev.ToolResult.IsError {
					status = "error"
				}
				fmt.Fprintf(stderr, "[step %d] tool_result %s (%s)\n", ev.Step, ev.ToolResult.Name, status)
			}
		case loop.EventContextCompacted:
			if *verbose && ev.Compaction != nil {
				fmt.Fprintf(stderr, "[step %d] context_compacted strategy=%s tokens=%d->%d\n",
					ev.Step, ev.Compaction.Strategy, ev.Compaction.TokensBefore, ev.Compaction.TokensAfter)
			}
		}
	}

	var compactor loop.Compactor
	if !*noAutoCompact && !(mode == sessionModeNone && *noTools) {
		autoOpts := compact.AutoOptions{
			Provider:     p,
			Model:        strings.TrimSpace(*modelOverride),
			ContextLimit: effectiveContextLimit,
			Threshold:    cfg.CompactThreshold,
		}
		if mode == sessionModeSQLite {
			autoOpts.Store = sessionStore
			autoOpts.SessionID = sessionID
			if notifier, ok := runWriter.(compact.ActiveCompactionNotifier); ok {
				autoOpts.RunWriter = notifier
			}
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

	var storeErr error
	if runWriter != nil {
		storeErr = runWriter.Err()
		finishCtx, finishCancel := context.WithTimeout(context.Background(), finishTimeout)
		finishErr := runWriter.Finish(finishCtx, res, runErr)
		finishCancel()
		if finishErr != nil && storeErr == nil {
			storeErr = finishErr
		}
		if storeErr != nil {
			fmt.Fprintf(stderr, "error: store: %v\n", storeErr)
		}
	}

	var traceErr error
	if traceWriter != nil {
		traceErr = traceWriter.Err()
		if closeErr := traceWriter.Close(); closeErr != nil && traceErr == nil {
			traceErr = closeErr
		}
		if traceErr != nil {
			fmt.Fprintf(stderr, "error: trace: %v\n", traceErr)
		}
	}

	if runErr != nil {
		fmt.Fprintf(stderr, "error: %v\n", runErr)
		if errors.Is(runErr, loop.ErrMaxStepsReached) {
			switch mode {
			case sessionModeLegacyJSONL:
				fmt.Fprintf(stderr, "hint: session saved to %s; resume with: nano-harness --session %s\n", sessPath, sessPath)
			case sessionModeSQLite:
				if dbOverride := strings.TrimSpace(*dbPath); dbOverride != "" {
					fmt.Fprintf(stderr, "hint: session %q saved; resume with: nano-harness --db %s --session %s\n", sessionID, dbOverride, sessionID)
				} else {
					fmt.Fprintf(stderr, "hint: session %q saved; resume with: nano-harness --session %s\n", sessionID, sessionID)
				}
			}
		}
		return 1
	}
	if storeErr != nil || traceErr != nil {
		return 1
	}

	if text := res.FinalMessage.Text(); text != "" {
		fmt.Fprint(stdout, text)
		if !strings.HasSuffix(text, "\n") {
			fmt.Fprintln(stdout)
		}
	}

	return 0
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
