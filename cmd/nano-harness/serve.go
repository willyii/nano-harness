package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/WillYii/nano-harness/internal/config"
	"github.com/WillYii/nano-harness/internal/provider"
	"github.com/WillYii/nano-harness/internal/server"
	"github.com/WillYii/nano-harness/internal/service"
	"github.com/WillYii/nano-harness/internal/store/sqlite"
)

const (
	defaultServeRunTimeout = 10 * time.Minute
	serveShutdownTimeout   = 15 * time.Second
	serveReadHeaderTimeout = 10 * time.Second
	serveIdleTimeout       = 60 * time.Second
)

type stringSliceFlag []string

func (s *stringSliceFlag) String() string {
	return strings.Join(*s, ",")
}

func (s *stringSliceFlag) Set(val string) error {
	trimmed := strings.TrimSpace(val)
	if trimmed == "" {
		return errors.New("value must not be empty")
	}
	*s = append(*s, trimmed)
	return nil
}

func runServe(args []string, stdout, stderr io.Writer, factory providerFactory) int {
	sigCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return runServeWithContext(sigCtx, args, stdout, stderr, factory, nil)
}

func runServeWithContext(
	ctx context.Context,
	args []string,
	stdout, stderr io.Writer,
	factory providerFactory,
	onReady func(addr string),
) int {
	if ctx == nil {
		ctx = context.Background()
	}
	if factory == nil {
		factory = defaultProviderFactory
	}

	fs := flag.NewFlagSet("nano-harness serve", flag.ContinueOnError)
	fs.SetOutput(stderr)

	addrFlag := fs.String("addr", "", "Listen address host:port (overrides NANO_HARNESS_ADDR, default 127.0.0.1:8080)")
	dbFlag := fs.String("db", "", "Path to SQLite session database (overrides NANO_HARNESS_DB)")
	workDirFlag := fs.String("workdir", "", "Default working directory for new sessions (default: current directory)")
	var allowWorkDirs stringSliceFlag
	fs.Var(&allowWorkDirs, "allow-workdir", "Allowed root directory for session workdirs; repeatable (overrides NANO_HARNESS_ALLOWED_WORKDIRS)")
	apiTokenFlag := fs.String("api-token", "", "Static Bearer token for /v1/* endpoints (overrides NANO_HARNESS_API_TOKEN)")
	envFile := fs.String("env-file", ".env", "Path to optional .env file")
	contextLimit := fs.Int("context-limit", 0, "Context token budget for automatic compaction (overrides NANO_HARNESS_CONTEXT_LIMIT)")
	runTimeoutFlag := fs.Duration("run-timeout", defaultServeRunTimeout, "Default per-run execution timeout")

	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "Usage: nano-harness serve [flags]\n\n")
		fmt.Fprintf(fs.Output(), "Start the localhost HTTP JSON + SSE agent server.\n\n")
		fmt.Fprintf(fs.Output(), "Flags:\n")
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
		return 2
	}

	var (
		addrSet         bool
		workDirSet      bool
		allowWorkDirSet bool
		apiTokenSet     bool
		contextLimitSet bool
	)
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "addr":
			addrSet = true
		case "workdir":
			workDirSet = true
		case "allow-workdir":
			allowWorkDirSet = true
		case "api-token":
			apiTokenSet = true
		case "context-limit":
			contextLimitSet = true
		}
	})

	if contextLimitSet && *contextLimit <= 0 {
		fmt.Fprintf(stderr, "error: --context-limit must be greater than 0\n")
		return 2
	}
	if *runTimeoutFlag <= 0 {
		fmt.Fprintf(stderr, "error: --run-timeout must be greater than 0\n")
		return 2
	}
	if workDirSet && strings.TrimSpace(*workDirFlag) == "" {
		fmt.Fprintf(stderr, "error: --workdir must not be empty\n")
		return 2
	}

	cfg, err := config.Load(*envFile)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		if errors.Is(err, config.ErrInvalidConfig) {
			return 2
		}
		return 1
	}

	effectiveAddr := cfg.ServerAddr
	if addrSet {
		effectiveAddr = strings.TrimSpace(*addrFlag)
	}
	host, port, err := net.SplitHostPort(effectiveAddr)
	if err != nil || strings.TrimSpace(port) == "" {
		fmt.Fprintf(stderr, "error: invalid --addr %q: expected host:port\n", effectiveAddr)
		return 2
	}

	effectiveToken := strings.TrimSpace(cfg.APIToken)
	if apiTokenSet {
		effectiveToken = strings.TrimSpace(*apiTokenFlag)
	}
	if !isLoopbackHost(host) && effectiveToken == "" {
		fmt.Fprintf(stderr, "error: refusing to bind non-loopback address %q without authentication; set NANO_HARNESS_API_TOKEN or pass --api-token\n", effectiveAddr)
		return 2
	}

	effectiveDBPath := cfg.DBPath
	if d := strings.TrimSpace(*dbFlag); d != "" {
		effectiveDBPath = d
	}

	effectiveWorkDir := cfg.WorkDir
	if workDirSet {
		effectiveWorkDir = strings.TrimSpace(*workDirFlag)
	}

	var effectiveAllowedWorkDirs []string
	switch {
	case allowWorkDirSet:
		effectiveAllowedWorkDirs = append([]string(nil), allowWorkDirs...)
	case len(cfg.AllowedWorkDirs) > 0:
		effectiveAllowedWorkDirs = append([]string(nil), cfg.AllowedWorkDirs...)
	default:
		effectiveAllowedWorkDirs = []string{effectiveWorkDir}
	}

	effectiveContextLimit := cfg.ContextLimit
	if contextLimitSet {
		effectiveContextLimit = *contextLimit
	}

	sessionStore, err := sqlite.Open(effectiveDBPath)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}

	svc, err := service.New(service.Options{
		Store: sessionStore,
		ProviderFactory: func(pctx context.Context) (provider.Provider, error) {
			p, err := factory(pctx, cfg)
			if errors.Is(err, provider.ErrMissingAPIKey) {
				return nil, fmt.Errorf("%w: %w", service.ErrProviderNotConfigured, err)
			}
			return p, err
		},
		DefaultModel:      cfg.DefaultModel,
		DefaultWorkDir:    effectiveWorkDir,
		AllowedWorkDirs:   effectiveAllowedWorkDirs,
		ContextLimit:      effectiveContextLimit,
		CompactThreshold:  cfg.CompactThreshold,
		DefaultRunTimeout: *runTimeoutFlag,
		FinishTimeout:     finishTimeout,
	})
	if err != nil {
		_ = sessionStore.Close()
		fmt.Fprintf(stderr, "error: %v\n", err)
		if errors.Is(err, service.ErrInvalidInput) {
			return 2
		}
		return 1
	}

	srv, err := server.New(server.Options{
		Service:  svc,
		Version:  version,
		APIToken: effectiveToken,
		Logger:   slog.New(slog.NewTextHandler(stderr, nil)),
	})
	if err != nil {
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), finishTimeout)
		_ = svc.Shutdown(shutdownCtx)
		shutdownCancel()
		_ = sessionStore.Close()
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}

	ln, err := net.Listen("tcp", effectiveAddr)
	if err != nil {
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), finishTimeout)
		_ = svc.Shutdown(shutdownCtx)
		shutdownCancel()
		_ = sessionStore.Close()
		fmt.Fprintf(stderr, "error: listen %q: %v\n", effectiveAddr, err)
		return 1
	}

	httpServer := &http.Server{
		Handler:           srv.Handler(),
		ReadHeaderTimeout: serveReadHeaderTimeout,
		IdleTimeout:       serveIdleTimeout,
		WriteTimeout:      0,
	}

	authStatus := "disabled"
	if effectiveToken != "" {
		authStatus = "enabled"
	}
	listenAddr := ln.Addr().String()
	fmt.Fprintf(stdout, "nano-harness %s listening on http://%s (db=%s, workdir=%s, auth=%s)\n",
		version, listenAddr, effectiveDBPath, effectiveWorkDir, authStatus)

	serveErrCh := make(chan error, 1)
	go func() {
		serveErrCh <- httpServer.Serve(ln)
	}()

	if onReady != nil {
		onReady(listenAddr)
	}

	select {
	case serveErr := <-serveErrCh:
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), serveShutdownTimeout)
		_ = svc.Shutdown(shutdownCtx)
		shutdownCancel()
		_ = sessionStore.Close()
		if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			fmt.Fprintf(stderr, "error: http server: %v\n", serveErr)
			return 1
		}
		return 0

	case <-ctx.Done():
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), serveShutdownTimeout)
		defer shutdownCancel()

		// 1. Shut down service first so new runs return 503, active runs cancel and
		//    persist via RunWriter.Finish, and open SSE streams flush run_completed.
		svcErr := svc.Shutdown(shutdownCtx)

		// 2. Stop accepting connections and drain remaining HTTP requests.
		httpErr := httpServer.Shutdown(shutdownCtx)
		if httpErr != nil {
			_ = httpServer.Close()
		}

		// Wait for Serve goroutine to exit so no handler writes to stderr or store.
		serveErr := <-serveErrCh

		// 3. Close SQLite store after all runs and HTTP handlers have exited.
		closeErr := sessionStore.Close()

		exitCode := 0
		if svcErr != nil {
			fmt.Fprintf(stderr, "error: service shutdown: %v\n", svcErr)
			exitCode = 1
		}
		if httpErr != nil {
			fmt.Fprintf(stderr, "error: http server shutdown: %v\n", httpErr)
			exitCode = 1
		}
		if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			fmt.Fprintf(stderr, "error: http server: %v\n", serveErr)
			exitCode = 1
		}
		if closeErr != nil {
			fmt.Fprintf(stderr, "error: close store: %v\n", closeErr)
			exitCode = 1
		}
		return exitCode
	}
}

func isLoopbackHost(host string) bool {
	h := strings.TrimSpace(host)
	if h == "" {
		return false
	}
	if strings.EqualFold(h, "localhost") {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}
