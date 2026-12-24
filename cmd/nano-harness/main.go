package main

import (
	"context"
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
	"github.com/WillYii/nano-harness/internal/provider"
	"github.com/WillYii/nano-harness/internal/provider/gemini"
)

// version can be overridden at build time via -ldflags "-X main.version=...".
var version = "dev"

const promptTimeout = 60 * time.Second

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
	prompt := fs.String("prompt", "", "Send a single-turn prompt to the configured model and print the reply")
	modelOverride := fs.String("model", "", "Optional model override for this invocation")
	showThoughts := fs.Bool("show-thoughts", false, "Print model reasoning thoughts to stderr when present")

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

	cfg, err := config.Load(*envFile)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}

	if *prompt == "" {
		displayModel := cfg.DefaultModel
		if m := strings.TrimSpace(*modelOverride); m != "" {
			displayModel = m
		}
		fmt.Fprintf(stdout, "nano-harness %s (model=%s, workdir=%s)\n", version, displayModel, cfg.WorkDir)
		return 0
	}

	sigCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	ctx, cancel := context.WithTimeout(sigCtx, promptTimeout)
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

	resp, err := p.Generate(ctx, provider.Request{
		Model:    strings.TrimSpace(*modelOverride),
		Messages: []provider.Message{provider.NewTextMessage(provider.RoleUser, *prompt)},
	})
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}

	if *showThoughts {
		if thoughts := resp.Message.Thoughts(); thoughts != "" {
			fmt.Fprint(stderr, thoughts)
			if !strings.HasSuffix(thoughts, "\n") {
				fmt.Fprintln(stderr)
			}
		}
	}

	if text := resp.Message.Text(); text != "" {
		fmt.Fprint(stdout, text)
		if !strings.HasSuffix(text, "\n") {
			fmt.Fprintln(stdout)
		}
	}

	return 0
}
