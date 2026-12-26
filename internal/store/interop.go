package store

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/WillYii/nano-harness/internal/loop"
	"github.com/WillYii/nano-harness/internal/provider"
	"github.com/WillYii/nano-harness/internal/trace"
)

// ImportedSession holds the parsed, validated contents of a session to be
// persisted atomically by a Store implementing SessionImporter.
type ImportedSession struct {
	Session Session
	Runs    []Run
	Events  []EventRecord
}

// SessionImporter is an optional interface implemented by Store backends that
// support atomic single-transaction session imports.
type SessionImporter interface {
	ImportSession(ctx context.Context, data ImportedSession) (Session, error)
}

// ExportJSONL writes all events for sessionID as RFC-0005 SchemaVersion=1 JSONL lines.
// Returns ErrSessionNotFound if sessionID does not exist in s.
func ExportJSONL(ctx context.Context, s Store, sessionID string, w io.Writer) error {
	if s == nil {
		return errors.New("store: store must not be nil")
	}
	if w == nil {
		return errors.New("store: writer must not be nil")
	}
	id := strings.TrimSpace(sessionID)
	if id == "" {
		return errors.New("store: session ID must not be empty")
	}

	if _, err := s.GetSession(ctx, id); err != nil {
		return err
	}

	events, err := s.ListEvents(ctx, id, "")
	if err != nil {
		return err
	}

	bw := bufio.NewWriter(w)
	enc := json.NewEncoder(bw)
	enc.SetEscapeHTML(false)

	for _, ev := range events {
		rec := trace.Record{
			SchemaVersion: trace.SchemaVersion,
			RunID:         ev.RunID,
			Seq:           ev.Seq,
			Timestamp:     ev.Timestamp,
			Step:          ev.Step,
			Type:          ev.Type,
			Request:       ev.Request,
			Response:      ev.Response,
			ToolCall:      ev.ToolCall,
			ToolResult:    ev.ToolResult,
			Compaction:    ev.Compaction,
			StopReason:    ev.StopReason,
			Error:         ev.Error,
		}
		if err := enc.Encode(rec); err != nil {
			return fmt.Errorf("store: encode jsonl record: %w", err)
		}
	}
	if err := bw.Flush(); err != nil {
		return fmt.Errorf("store: flush jsonl output: %w", err)
	}
	return nil
}

// ImportJSONL reads an RFC-0005 JSONL stream and persists it as a new session in s.
// Returns ErrSessionExists if sessionID already exists, or trace.ErrUnsupportedSchema
// on unknown schema_version.
func ImportJSONL(ctx context.Context, s Store, sessionID string, r io.Reader) (Session, error) {
	if s == nil {
		return Session{}, errors.New("store: store must not be nil")
	}
	if r == nil {
		return Session{}, errors.New("store: reader must not be nil")
	}
	id := strings.TrimSpace(sessionID)
	if id == "" {
		return Session{}, errors.New("store: session ID must not be empty")
	}

	imp, ok := s.(SessionImporter)
	if !ok {
		return Session{}, errors.New("store: backend does not support atomic session import")
	}

	records, err := parseJSONLRecords(r)
	if err != nil {
		return Session{}, err
	}

	data := buildImportedSession(id, records)
	return imp.ImportSession(ctx, data)
}

func parseJSONLRecords(r io.Reader) ([]trace.Record, error) {
	br := bufio.NewReader(r)

	var (
		lineNum int
		records []trace.Record
	)

	for {
		line, readErr := br.ReadBytes('\n')
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return nil, fmt.Errorf("store: import jsonl line %d: %w", lineNum+1, readErr)
		}

		if len(line) > 0 {
			lineNum++
			trimmed := bytes.TrimSpace(line)
			if len(trimmed) > 0 {
				var rec trace.Record
				if err := json.Unmarshal(trimmed, &rec); err != nil {
					return nil, fmt.Errorf("store: import jsonl line %d: %w", lineNum, err)
				}
				if rec.SchemaVersion != trace.SchemaVersion {
					return nil, fmt.Errorf(
						"store: import jsonl line %d: %w: got %d, want %d",
						lineNum,
						trace.ErrUnsupportedSchema,
						rec.SchemaVersion,
						trace.SchemaVersion,
					)
				}
				records = append(records, rec)
			}
		}

		if errors.Is(readErr, io.EOF) {
			break
		}
	}

	return records, nil
}

func buildImportedSession(sessionID string, records []trace.Record) ImportedSession {
	now := time.Now().UTC()

	type runAccum struct {
		run          Run
		metaCaptured bool
		events       []EventRecord
		lastTS       time.Time
	}

	var (
		runOrder   []string
		runsByID   = make(map[string]*runAccum)
		earliestTS time.Time
		latestTS   time.Time
		lastModel  string
	)

	const fallbackRunID = "imported-run-1"

	for _, rec := range records {
		runID := strings.TrimSpace(rec.RunID)
		if runID == "" {
			runID = fallbackRunID
		}

		acc, exists := runsByID[runID]
		if !exists {
			acc = &runAccum{
				run: Run{
					ID:        runID,
					SessionID: sessionID,
				},
			}
			runsByID[runID] = acc
			runOrder = append(runOrder, runID)
		}

		ts := rec.Timestamp
		if !ts.IsZero() {
			ts = ts.UTC()
			if acc.run.StartedAt.IsZero() || ts.Before(acc.run.StartedAt) {
				acc.run.StartedAt = ts
			}
			if acc.lastTS.IsZero() || ts.After(acc.lastTS) {
				acc.lastTS = ts
			}
			if earliestTS.IsZero() || ts.Before(earliestTS) {
				earliestTS = ts
			}
			if latestTS.IsZero() || ts.After(latestTS) {
				latestTS = ts
			}
		}

		if rec.Step > acc.run.Steps {
			acc.run.Steps = rec.Step
		}

		switch rec.Type {
		case loop.EventModelRequest:
			if rec.Request != nil && !acc.metaCaptured {
				acc.metaCaptured = true
				if rec.Request.Model != "" {
					acc.run.Model = rec.Request.Model
				}
				acc.run.SystemPrompt = rec.Request.SystemPrompt
				if len(rec.Request.Tools) > 0 {
					acc.run.Tools = append([]provider.ToolDefinition(nil), rec.Request.Tools...)
				}
				if rec.Request.Temperature != nil {
					t := float64(*rec.Request.Temperature)
					acc.run.Temperature = &t
				}
				acc.run.MaxTokens = int(rec.Request.MaxTokens)
			}
		case loop.EventModelResponse:
			if rec.Response != nil {
				if acc.run.Model == "" && rec.Response.Model != "" {
					acc.run.Model = rec.Response.Model
				}
				acc.run.Usage.InputTokens += rec.Response.Usage.InputTokens
				acc.run.Usage.OutputTokens += rec.Response.Usage.OutputTokens
				acc.run.Usage.ThoughtTokens += rec.Response.Usage.ThoughtTokens
				acc.run.Usage.TotalTokens += rec.Response.Usage.TotalTokens
			}
		case loop.EventRunCompleted:
			acc.run.StopReason = rec.StopReason
			acc.run.Error = rec.Error
			if !ts.IsZero() {
				ft := ts
				acc.run.FinishedAt = &ft
			}
		}

		acc.events = append(acc.events, EventRecord{
			SessionID:  sessionID,
			RunID:      runID,
			Seq:        rec.Seq,
			Timestamp:  ts,
			Step:       rec.Step,
			Type:       rec.Type,
			Request:    rec.Request,
			Response:   rec.Response,
			ToolCall:   rec.ToolCall,
			ToolResult: rec.ToolResult,
			Compaction: rec.Compaction,
			StopReason: rec.StopReason,
			Error:      rec.Error,
		})
	}

	runs := make([]Run, 0, len(runOrder))
	events := make([]EventRecord, 0, len(records))
	for _, runID := range runOrder {
		acc := runsByID[runID]
		if acc.run.StartedAt.IsZero() {
			acc.run.StartedAt = now
		}
		if acc.run.FinishedAt == nil && !acc.lastTS.IsZero() {
			ft := acc.lastTS
			acc.run.FinishedAt = &ft
		}
		if acc.run.Model != "" {
			lastModel = acc.run.Model
		}
		runs = append(runs, acc.run)
		events = append(events, acc.events...)
	}

	createdAt := earliestTS
	if createdAt.IsZero() {
		createdAt = now
	}
	updatedAt := latestTS
	if updatedAt.IsZero() {
		updatedAt = createdAt
	}

	return ImportedSession{
		Session: Session{
			ID:        sessionID,
			Model:     lastModel,
			CreatedAt: createdAt,
			UpdatedAt: updatedAt,
			RunCount:  len(runs),
		},
		Runs:   runs,
		Events: events,
	}
}
