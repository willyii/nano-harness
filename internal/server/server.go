package server

import (
	"crypto/subtle"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"runtime/debug"
	"strings"
	"time"

	"github.com/WillYii/nano-harness/internal/service"
)

const (
	// DefaultKeepAliveInterval is the default interval between SSE keepalive comments.
	DefaultKeepAliveInterval = 15 * time.Second
	// DefaultMaxJSONBodyBytes is the default request body cap for JSON endpoints (1 MiB).
	DefaultMaxJSONBodyBytes = int64(1 << 20)
	// DefaultMaxImportBytes is the default request body cap for JSONL session imports (32 MiB).
	DefaultMaxImportBytes = int64(32 << 20)
)

// Options configures an HTTP + SSE Server wrapping an in-process service.Service.
type Options struct {
	Service           *service.Service // required
	Version           string           // exposed by GET /healthz
	APIToken          string           // optional; when non-empty, required as Bearer token on /v1/*
	KeepAliveInterval time.Duration    // default: 15 * time.Second for SSE heartbeats
	MaxJSONBodyBytes  int64            // default: 1 << 20 (1 MiB)
	MaxImportBytes    int64            // default: 32 << 20 (32 MiB)
	Logger            *slog.Logger     // optional structured server logger (defaults to stderr text logger)
}

// Server serves the RFC-0018 HTTP JSON + SSE API over an in-process service.Service.
type Server struct {
	service           *service.Service
	version           string
	apiToken          string
	keepAliveInterval time.Duration
	maxJSONBodyBytes  int64
	maxImportBytes    int64
	logger            *slog.Logger
	handler           http.Handler
}

// New validates opts and constructs a ready-to-serve Server.
func New(opts Options) (*Server, error) {
	if opts.Service == nil {
		return nil, fmt.Errorf("%w: service must not be nil", service.ErrInvalidInput)
	}
	if opts.KeepAliveInterval < 0 {
		return nil, fmt.Errorf("%w: keepalive interval must be >= 0", service.ErrInvalidInput)
	}
	if opts.KeepAliveInterval == 0 {
		opts.KeepAliveInterval = DefaultKeepAliveInterval
	}
	if opts.MaxJSONBodyBytes < 0 {
		return nil, fmt.Errorf("%w: max JSON body bytes must be >= 0", service.ErrInvalidInput)
	}
	if opts.MaxJSONBodyBytes == 0 {
		opts.MaxJSONBodyBytes = DefaultMaxJSONBodyBytes
	}
	if opts.MaxImportBytes < 0 {
		return nil, fmt.Errorf("%w: max import bytes must be >= 0", service.ErrInvalidInput)
	}
	if opts.MaxImportBytes == 0 {
		opts.MaxImportBytes = DefaultMaxImportBytes
	}
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.NewTextHandler(os.Stderr, nil))
	}

	s := &Server{
		service:           opts.Service,
		version:           opts.Version,
		apiToken:          opts.APIToken,
		keepAliveInterval: opts.KeepAliveInterval,
		maxJSONBodyBytes:  opts.MaxJSONBodyBytes,
		maxImportBytes:    opts.MaxImportBytes,
		logger:            opts.Logger,
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.handleHealthz)
	mux.HandleFunc("POST /v1/sessions", s.handleCreateSession)
	mux.HandleFunc("GET /v1/sessions", s.handleListSessions)
	mux.HandleFunc("POST /v1/sessions/import", s.handleImportSession)
	mux.HandleFunc("GET /v1/sessions/{id}", s.handleGetSession)
	mux.HandleFunc("PATCH /v1/sessions/{id}", s.handleUpdateSession)
	mux.HandleFunc("DELETE /v1/sessions/{id}", s.handleDeleteSession)
	mux.HandleFunc("GET /v1/sessions/{id}/messages", s.handleListMessages)
	mux.HandleFunc("GET /v1/sessions/{id}/runs", s.handleListRuns)
	mux.HandleFunc("POST /v1/sessions/{id}/runs", s.handleStartRun)
	mux.HandleFunc("GET /v1/sessions/{id}/runs/{run_id}", s.handleGetRun)
	mux.HandleFunc("POST /v1/sessions/{id}/runs/{run_id}/cancel", s.handleCancelRun)
	mux.HandleFunc("GET /v1/sessions/{id}/runs/{run_id}/events", s.handleRunEvents)
	mux.HandleFunc("GET /v1/sessions/{id}/compactions", s.handleListCompactions)
	mux.HandleFunc("POST /v1/sessions/{id}/compact", s.handleCompactSession)
	mux.HandleFunc("GET /v1/sessions/{id}/export", s.handleExportSession)

	s.handler = s.recoverMiddleware(s.authMiddleware(s.bodyLimitMiddleware(mux)))
	return s, nil
}

// Handler returns the root http.Handler for use with http.Server or httptest.Server.
func (s *Server) Handler() http.Handler {
	return s.handler
}

type responseTracker struct {
	http.ResponseWriter
	wroteHeader bool
}

func (rt *responseTracker) WriteHeader(code int) {
	rt.wroteHeader = true
	rt.ResponseWriter.WriteHeader(code)
}

func (rt *responseTracker) Write(b []byte) (int, error) {
	rt.wroteHeader = true
	return rt.ResponseWriter.Write(b)
}

func (rt *responseTracker) Unwrap() http.ResponseWriter {
	return rt.ResponseWriter
}

func (s *Server) recoverMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rt := &responseTracker{ResponseWriter: w}
		defer func() {
			if rec := recover(); rec != nil {
				s.logger.Error("http handler panic",
					"method", r.Method,
					"path", r.URL.Path,
					"panic", rec,
					"stack", string(debug.Stack()),
				)
				if !rt.wroteHeader {
					writeError(rt, http.StatusInternalServerError, errCodeInternal, "internal server error")
				}
			}
		}()
		next.ServeHTTP(rt, r)
	})
}

func (s *Server) authMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.apiToken != "" && r.URL.Path != "/healthz" {
			if !s.validBearerToken(r.Header.Get("Authorization")) {
				w.Header().Set("WWW-Authenticate", "Bearer")
				writeError(w, http.StatusUnauthorized, errCodeUnauthorized, "missing or invalid bearer token")
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) validBearerToken(header string) bool {
	scheme, token, ok := strings.Cut(header, " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(token), []byte(s.apiToken)) == 1
}

func (s *Server) bodyLimitMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Body != nil {
			limit := s.maxJSONBodyBytes
			if r.Method == http.MethodPost && r.URL.Path == "/v1/sessions/import" {
				limit = s.maxImportBytes
			}
			r.Body = http.MaxBytesReader(w, r.Body, limit)
		}
		next.ServeHTTP(w, r)
	})
}
