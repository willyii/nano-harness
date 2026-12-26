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
	"strings"
	"syscall"
	"time"

	"github.com/WillYii/nano-harness/internal/config"
	"github.com/WillYii/nano-harness/internal/loop"
	"github.com/WillYii/nano-harness/internal/provider"
	"github.com/WillYii/nano-harness/internal/provider/gemini"
	"github.com/WillYii/nano-harness/internal/tool"
	"github.com/WillYii/nano-harness/internal/trace"
)

// Compile-time check that *tool.Registry satisfies loop.ToolExecutor without
// introducing an import dependency from internal/tool to internal/loop.
var _ loop.ToolExecutor = (*tool.Registry)(nil)

// version can be overridden at build time via -ldflags "-X main.version=...".
var version = "dev"

const runTimeout = 3 * time.Minute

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
	sessionPath := fs.String("session", "", "Load conversation history from and append trajectory events to the given JSONL file")

	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "Usage: nano-harness [flags]\n\n")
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

	sessPath := strings.TrimSpace(*sessionPath)
	trPath := strings.TrimSpace(*tracePath)
	if sessPath != "" && trPath != "" {
		fmt.Fprintf(stderr, "error: --session and --trace are mutually exclusive\n")
		return 2
	}

	cfg, err := config.Load(*envFile)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}

	if *prompt == "" && sessPath == "" {
		displayModel := cfg.DefaultModel
		if m := strings.TrimSpace(*modelOverride); m != "" {
			displayModel = m
		}
		fmt.Fprintf(stdout, "nano-harness %s (model=%s, workdir=%s)\n", version, displayModel, cfg.WorkDir)
		return 0
	}

	var history []provider.Message
	if sessPath != "" {
		loaded, err := trace.LoadHistory(sessPath)
		if err != nil {
			fmt.Fprintf(stderr, "error: %v\n", err)
			return 1
		}
		history = loaded
	}

	if *prompt != "" {
		history = append(history, provider.NewTextMessage(provider.RoleUser, *prompt))
	} else {
		if len(history) == 0 {
			fmt.Fprintf(stderr, "error: --prompt is required when starting a new session\n")
			return 2
		}
		lastRole := history[len(history)-1].Role
		if lastRole != provider.RoleTool && lastRole != provider.RoleUser {
			fmt.Fprintf(stderr, "error: session already ended with an assistant reply; pass --prompt to continue\n")
			return 2
		}
	}

	sigCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	ctx, cancel := context.WithTimeout(sigCtx, runTimeout)
	defer cancel()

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
	if sessPath != "" {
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

	onEvent := func(ev loop.Event) {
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
		}
	}

	runner, err := loop.New(p, tools, loop.Options{
		Model:    strings.TrimSpace(*modelOverride),
		MaxSteps: *maxSteps,
		OnEvent:  onEvent,
	})
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}

	res, runErr := runner.Run(ctx, history)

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
		if sessPath != "" && errors.Is(runErr, loop.ErrMaxStepsReached) {
			fmt.Fprintf(stderr, "hint: session saved to %s; resume with: nano-harness --session %s\n", sessPath, sessPath)
		}
		return 1
	}
	if traceErr != nil {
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
