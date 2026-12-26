package trace

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/WillYii/nano-harness/internal/loop"
	"github.com/WillYii/nano-harness/internal/provider"
)

// SchemaVersion is the JSONL trace record schema version.
const SchemaVersion = 1

// Record is the JSONL wire representation of a single loop.Event.
type Record struct {
	SchemaVersion int                  `json:"schema_version"`
	RunID         string               `json:"run_id"`
	Seq           int                  `json:"seq"`
	Timestamp     time.Time            `json:"timestamp"`
	Step          int                  `json:"step"`
	Type          loop.EventType       `json:"type"`
	Request       *provider.Request    `json:"request,omitempty"`
	Response      *provider.Response   `json:"response,omitempty"`
	ToolCall      *provider.ToolCall   `json:"tool_call,omitempty"`
	ToolResult    *provider.ToolResult `json:"tool_result,omitempty"`
	Compaction    *loop.CompactionInfo `json:"compaction,omitempty"`
	StopReason    loop.StopReason      `json:"stop_reason,omitempty"`
	Error         string               `json:"error,omitempty"`
}

// Writer encodes loop.Event values as newline-delimited JSON (JSONL).
// It is safe for concurrent use by multiple goroutines.
type Writer struct {
	mu     sync.Mutex
	bw     *bufio.Writer
	enc    *json.Encoder
	closer io.Closer
	runID  string
	seq    int
	err    error
	closed bool
}

// NewWriter creates a JSONL trace Writer that writes to w.
// If runID is empty, a random 16-character hex run ID is generated.
func NewWriter(w io.Writer, runID string) (*Writer, error) {
	if w == nil {
		return nil, errors.New("trace: writer must not be nil")
	}
	id := strings.TrimSpace(runID)
	if id == "" {
		var err error
		id, err = generateRunID()
		if err != nil {
			return nil, fmt.Errorf("trace: generate run id: %w", err)
		}
	}

	bw := bufio.NewWriter(w)
	enc := json.NewEncoder(bw)
	enc.SetEscapeHTML(false)

	return &Writer{
		bw:    bw,
		enc:   enc,
		runID: id,
	}, nil
}

// OpenFile opens (or creates) a JSONL trace file in append mode so multiple
// runs from the same conversation can accumulate in one file. Parent
// directories are created automatically.
func OpenFile(path string, runID string) (*Writer, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("trace: file path must not be empty")
	}
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, fmt.Errorf("trace: create directory: %w", err)
		}
	}

	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, fmt.Errorf("trace: open file: %w", err)
	}

	tw, err := NewWriter(f, runID)
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	tw.closer = f
	return tw, nil
}

// Record encodes ev as a single JSONL line and flushes immediately.
// It satisfies loop.EventHandler and never panics on write failure; the first
// error is retained and returned by Err.
func (w *Writer) Record(ev loop.Event) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.err != nil {
		return
	}
	if w.closed {
		w.err = errors.New("trace: writer is closed")
		return
	}

	w.seq++
	ts := ev.Timestamp
	if ts.IsZero() {
		ts = time.Now()
	}

	rec := Record{
		SchemaVersion: SchemaVersion,
		RunID:         w.runID,
		Seq:           w.seq,
		Timestamp:     ts,
		Step:          ev.Step,
		Type:          ev.Type,
		Request:       ev.Request,
		Response:      ev.Response,
		ToolCall:      ev.ToolCall,
		ToolResult:    ev.ToolResult,
		Compaction:    ev.Compaction,
		StopReason:    ev.StopReason,
	}
	if ev.Err != nil {
		rec.Error = ev.Err.Error()
	}

	if err := w.enc.Encode(rec); err != nil {
		w.err = err
		return
	}
	if err := w.bw.Flush(); err != nil {
		w.err = err
		return
	}
}

// Err returns the first encoding or write error encountered by Record, if any.
func (w *Writer) Err() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.err
}

// Close flushes buffered data and closes any underlying file opened by OpenFile.
// Subsequent calls to Close are no-ops.
func (w *Writer) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.closed {
		return nil
	}
	w.closed = true

	var firstErr error
	if err := w.bw.Flush(); err != nil {
		firstErr = err
	}
	if w.closer != nil {
		if err := w.closer.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func generateRunID() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}
