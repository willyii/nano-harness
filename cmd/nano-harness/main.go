package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/WillYii/nano-harness/internal/config"
)

// version can be overridden at build time via -ldflags "-X main.version=...".
var version = "dev"

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("nano-harness", flag.ContinueOnError)
	fs.SetOutput(stderr)

	showVersion := fs.Bool("version", false, "Print version information and exit")
	envFile := fs.String("env-file", ".env", "Path to optional .env file")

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

	fmt.Fprintf(stdout, "nano-harness %s (model=%s, workdir=%s)\n", version, cfg.DefaultModel, cfg.WorkDir)
	return 0
}
