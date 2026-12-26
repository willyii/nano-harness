package sqlite

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/WillYii/nano-harness/internal/compact"
	"github.com/WillYii/nano-harness/internal/loop"
	"github.com/WillYii/nano-harness/internal/provider"
	"github.com/WillYii/nano-harness/internal/store"
)

var (
	_ store.Store                      = (*Store)(nil)
	_ store.SessionImporter            = (*Store)(nil)
	_ store.RunWriter                  = (*runWriter)(nil)
	_ compact.ActiveCompactionNotifier = (*runWriter)(nil)
)

// Store implements store.Store backed by a local SQLite database.
type Store struct {
	db *sql.DB
}

// Close closes the underlying SQLite database handle.
func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

// CreateSession inserts a new session row. Returns store.ErrSessionExists if a
// session with the same ID already exists.
func (s *Store) CreateSession(ctx context.Context, sess store.Session) (store.Session, error) {
	if strings.TrimSpace(sess.ID) == "" {
		id, err := generateID()
		if err != nil {
			return store.Session{}, fmt.Errorf("sqlite: generate session id: %w", err)
		}
		sess.ID = id
	}
	if sess.CreatedAt.IsZero() {
		sess.CreatedAt = time.Now().UTC()
	} else {
		sess.CreatedAt = sess.CreatedAt.UTC()
	}
	if sess.UpdatedAt.IsZero() {
		sess.UpdatedAt = sess.CreatedAt
	} else {
		sess.UpdatedAt = sess.UpdatedAt.UTC()
	}
	sess.RunCount = 0

	_, err := s.db.ExecContext(ctx,
		`INSERT INTO sessions (id, title, workdir, model, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?)`,
		sess.ID,
		sess.Title,
		sess.WorkDir,
		sess.Model,
		formatTime(sess.CreatedAt),
		formatTime(sess.UpdatedAt),
	)
	if err != nil {
		if isUniqueConstraintError(err) {
			return store.Session{}, fmt.Errorf("%w: %s", store.ErrSessionExists, sess.ID)
		}
		return store.Session{}, fmt.Errorf("sqlite: create session: %w", err)
	}
	return sess, nil
}

// GetSession retrieves a session by ID, including its RunCount.
func (s *Store) GetSession(ctx context.Context, id string) (store.Session, error) {
	var (
		sess      store.Session
		createdAt string
		updatedAt string
	)
	err := s.db.QueryRowContext(ctx,
		`SELECT s.id, s.title, s.workdir, s.model, s.created_at, s.updated_at,
		        (SELECT COUNT(*) FROM runs r WHERE r.session_id = s.id)
		 FROM sessions s
		 WHERE s.id = ?`,
		id,
	).Scan(&sess.ID, &sess.Title, &sess.WorkDir, &sess.Model, &createdAt, &updatedAt, &sess.RunCount)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return store.Session{}, fmt.Errorf("%w: %s", store.ErrSessionNotFound, id)
		}
		return store.Session{}, fmt.Errorf("sqlite: get session: %w", err)
	}

	sess.CreatedAt, err = parseTime(createdAt)
	if err != nil {
		return store.Session{}, fmt.Errorf("sqlite: parse session created_at: %w", err)
	}
	sess.UpdatedAt, err = parseTime(updatedAt)
	if err != nil {
		return store.Session{}, fmt.Errorf("sqlite: parse session updated_at: %w", err)
	}
	return sess, nil
}

// ListSessions returns sessions ordered by updated_at DESC, filtered and paginated by opts.
func (s *Store) ListSessions(ctx context.Context, opts store.ListOptions) ([]store.Session, error) {
	var (
		query strings.Builder
		args  []any
	)
	query.WriteString(
		`SELECT s.id, s.title, s.workdir, s.model, s.created_at, s.updated_at,
		        (SELECT COUNT(*) FROM runs r WHERE r.session_id = s.id)
		 FROM sessions s`,
	)
	if opts.WorkDir != "" {
		query.WriteString(" WHERE s.workdir = ?")
		args = append(args, opts.WorkDir)
	}
	query.WriteString(" ORDER BY s.updated_at DESC, s.id ASC")
	if opts.Limit > 0 {
		query.WriteString(" LIMIT ?")
		args = append(args, opts.Limit)
		if opts.Offset > 0 {
			query.WriteString(" OFFSET ?")
			args = append(args, opts.Offset)
		}
	} else if opts.Offset > 0 {
		query.WriteString(" LIMIT -1 OFFSET ?")
		args = append(args, opts.Offset)
	}

	rows, err := s.db.QueryContext(ctx, query.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("sqlite: list sessions: %w", err)
	}
	defer func() { _ = rows.Close() }()

	sessions := make([]store.Session, 0)
	for rows.Next() {
		var (
			sess      store.Session
			createdAt string
			updatedAt string
		)
		if err := rows.Scan(&sess.ID, &sess.Title, &sess.WorkDir, &sess.Model, &createdAt, &updatedAt, &sess.RunCount); err != nil {
			return nil, fmt.Errorf("sqlite: scan session: %w", err)
		}
		sess.CreatedAt, err = parseTime(createdAt)
		if err != nil {
			return nil, fmt.Errorf("sqlite: parse session created_at: %w", err)
		}
		sess.UpdatedAt, err = parseTime(updatedAt)
		if err != nil {
			return nil, fmt.Errorf("sqlite: parse session updated_at: %w", err)
		}
		sessions = append(sessions, sess)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sqlite: iterate sessions: %w", err)
	}
	return sessions, nil
}

// UpdateSession updates non-nil fields in patch, refreshes updated_at, and
// returns the updated Session (including RunCount). Returns
// store.ErrSessionNotFound if id does not exist.
func (s *Store) UpdateSession(ctx context.Context, id string, patch store.SessionPatch) (store.Session, error) {
	setClauses := []string{"updated_at = ?"}
	args := []any{formatTime(time.Now().UTC())}

	if patch.Title != nil {
		setClauses = append(setClauses, "title = ?")
		args = append(args, *patch.Title)
	}
	if patch.Model != nil {
		setClauses = append(setClauses, "model = ?")
		args = append(args, *patch.Model)
	}
	args = append(args, id)

	res, err := s.db.ExecContext(ctx,
		fmt.Sprintf("UPDATE sessions SET %s WHERE id = ?", strings.Join(setClauses, ", ")),
		args...,
	)
	if err != nil {
		return store.Session{}, fmt.Errorf("sqlite: update session: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return store.Session{}, fmt.Errorf("sqlite: update session rows affected: %w", err)
	}
	if affected == 0 {
		return store.Session{}, fmt.Errorf("%w: %s", store.ErrSessionNotFound, id)
	}
	return s.GetSession(ctx, id)
}

// DeleteSession deletes a session and cascades to its runs, messages, and events.
func (s *Store) DeleteSession(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("sqlite: delete session: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("sqlite: delete session rows affected: %w", err)
	}
	if affected == 0 {
		return fmt.Errorf("%w: %s", store.ErrSessionNotFound, id)
	}
	return nil
}

// LoadHistory returns the active conversation history for a session, walking
// the parent_id chain from the active tail and applying crash-safe rollback if
// the latest message is an unanswered assistant tool call.
func (s *Store) LoadHistory(ctx context.Context, sessionID string) ([]provider.Message, error) {
	if err := s.ensureSessionExists(ctx, sessionID); err != nil {
		return nil, err
	}

	active, _, err := loadActiveMessages(ctx, s.db, sessionID)
	if err != nil {
		return nil, err
	}

	msgs := make([]provider.Message, 0, len(active))
	for _, tm := range active {
		msg, err := decodeMessage(tm.role, tm.partsJSON)
		if err != nil {
			return nil, fmt.Errorf("sqlite: decode message %d: %w", tm.id, err)
		}
		msgs = append(msgs, msg)
	}
	return msgs, nil
}

// ListMessages returns the active raw message chain with DB IDs (after
// RFC-0011 crash-safe tail rollback).
func (s *Store) ListMessages(ctx context.Context, sessionID string) ([]store.StoredMessage, error) {
	if err := s.ensureSessionExists(ctx, sessionID); err != nil {
		return nil, err
	}
	return loadActiveStoredMessages(ctx, s.db, sessionID)
}

// LoadActiveContext loads the active raw chain (after RFC-0011 crash-safe tail
// rollback), selects the deepest compaction whose through_message_id is on the
// surviving chain, and projects the model-ready Messages.
func (s *Store) LoadActiveContext(ctx context.Context, sessionID string) (store.ActiveContext, error) {
	rawMsgs, err := s.ListMessages(ctx, sessionID)
	if err != nil {
		return store.ActiveContext{}, err
	}

	var lastRole provider.Role
	if len(rawMsgs) > 0 {
		lastRole = rawMsgs[len(rawMsgs)-1].Message.Role
	}

	compactions, err := listCompactions(ctx, s.db, sessionID)
	if err != nil {
		return store.ActiveContext{}, err
	}

	indexByID := make(map[int64]int, len(rawMsgs))
	for i, m := range rawMsgs {
		indexByID[m.ID] = i
	}

	chosen, throughIdx, found := selectDeepestCompaction(compactions, indexByID)
	if !found {
		msgs := make([]provider.Message, len(rawMsgs))
		for i, m := range rawMsgs {
			msgs[i] = m.Message
		}
		return store.ActiveContext{
			Messages:     msgs,
			Compaction:   nil,
			TailMessages: rawMsgs,
			RawCount:     len(rawMsgs),
			LastRawRole:  lastRole,
		}, nil
	}

	projected, err := projectCompactedMessages(rawMsgs, chosen)
	if err != nil {
		return store.ActiveContext{}, err
	}

	chosenCopy := chosen
	tail := make([]store.StoredMessage, len(rawMsgs)-(throughIdx+1))
	copy(tail, rawMsgs[throughIdx+1:])

	return store.ActiveContext{
		Messages:     projected,
		Compaction:   &chosenCopy,
		TailMessages: tail,
		RawCount:     len(rawMsgs),
		LastRawRole:  lastRole,
	}, nil
}

// SaveCompaction validates that through_message_id belongs to session_id and
// persists a non-destructive compaction checkpoint.
func (s *Store) SaveCompaction(ctx context.Context, c store.Compaction) (store.Compaction, error) {
	if err := s.ensureSessionExists(ctx, c.SessionID); err != nil {
		return store.Compaction{}, err
	}
	if c.ThroughMessageID <= 0 {
		return store.Compaction{}, errors.New("sqlite: through_message_id must be > 0")
	}
	if strings.TrimSpace(c.Strategy) == "" {
		return store.Compaction{}, errors.New("sqlite: compaction strategy must not be empty")
	}

	var msgExists int
	err := s.db.QueryRowContext(ctx,
		`SELECT 1 FROM messages WHERE id = ? AND session_id = ?`,
		c.ThroughMessageID, c.SessionID,
	).Scan(&msgExists)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return store.Compaction{}, fmt.Errorf("sqlite: through_message_id %d does not belong to session %q", c.ThroughMessageID, c.SessionID)
		}
		return store.Compaction{}, fmt.Errorf("sqlite: validate through_message_id: %w", err)
	}

	var parentVal sql.NullInt64
	if c.ParentCompactionID > 0 {
		var parentExists int
		err := s.db.QueryRowContext(ctx,
			`SELECT 1 FROM compactions WHERE id = ? AND session_id = ?`,
			c.ParentCompactionID, c.SessionID,
		).Scan(&parentExists)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return store.Compaction{}, fmt.Errorf("sqlite: parent_compaction_id %d does not belong to session %q", c.ParentCompactionID, c.SessionID)
			}
			return store.Compaction{}, fmt.Errorf("sqlite: validate parent_compaction_id: %w", err)
		}
		parentVal = sql.NullInt64{Int64: c.ParentCompactionID, Valid: true}
	}

	if strings.TrimSpace(c.MetadataJSON) == "" {
		c.MetadataJSON = "{}"
	}
	if c.CreatedAt.IsZero() {
		c.CreatedAt = time.Now().UTC()
	} else {
		c.CreatedAt = c.CreatedAt.UTC()
	}

	res, err := s.db.ExecContext(ctx,
		`INSERT INTO compactions (
		    session_id, parent_compaction_id, through_message_id, strategy,
		    summary_text, model, metadata_json, tokens_before, tokens_after, created_at
		 ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		c.SessionID,
		parentVal,
		c.ThroughMessageID,
		c.Strategy,
		c.SummaryText,
		c.Model,
		c.MetadataJSON,
		c.TokensBefore,
		c.TokensAfter,
		formatTime(c.CreatedAt),
	)
	if err != nil {
		return store.Compaction{}, fmt.Errorf("sqlite: insert compaction: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return store.Compaction{}, fmt.Errorf("sqlite: compaction last insert id: %w", err)
	}
	c.ID = id
	return c, nil
}

// ListCompactions returns all compactions for a session ordered by id ASC.
func (s *Store) ListCompactions(ctx context.Context, sessionID string) ([]store.Compaction, error) {
	if err := s.ensureSessionExists(ctx, sessionID); err != nil {
		return nil, err
	}
	return listCompactions(ctx, s.db, sessionID)
}

// BeginRun opens a RunWriter for recording a single Runner.Run execution.
func (s *Store) BeginRun(ctx context.Context, sessionID string, run store.Run, initialMessages []provider.Message) (store.RunWriter, error) {
	if err := s.ensureSessionExists(ctx, sessionID); err != nil {
		return nil, err
	}

	if strings.TrimSpace(run.ID) == "" {
		id, err := generateID()
		if err != nil {
			return nil, fmt.Errorf("sqlite: generate run id: %w", err)
		}
		run.ID = id
	}
	run.SessionID = sessionID
	if run.StartedAt.IsZero() {
		run.StartedAt = time.Now().UTC()
	} else {
		run.StartedAt = run.StartedAt.UTC()
	}

	toolsJSON, err := encodeTools(run.Tools)
	if err != nil {
		return nil, fmt.Errorf("sqlite: encode run tools: %w", err)
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("sqlite: begin run tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var tempVal any
	if run.Temperature != nil {
		tempVal = *run.Temperature
	}
	var finishedVal any
	if run.FinishedAt != nil {
		finishedVal = formatTime(run.FinishedAt.UTC())
	}

	_, err = tx.ExecContext(ctx,
		`INSERT INTO runs (
		    id, session_id, model, system_prompt, tools_json, temperature, max_tokens,
		    stop_reason, error, steps, input_tokens, output_tokens, thought_tokens, total_tokens,
		    started_at, finished_at
		 ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		run.ID,
		run.SessionID,
		run.Model,
		run.SystemPrompt,
		toolsJSON,
		tempVal,
		run.MaxTokens,
		string(run.StopReason),
		run.Error,
		run.Steps,
		run.Usage.InputTokens,
		run.Usage.OutputTokens,
		run.Usage.ThoughtTokens,
		run.Usage.TotalTokens,
		formatTime(run.StartedAt),
		finishedVal,
	)
	if err != nil {
		return nil, fmt.Errorf("sqlite: insert run: %w", err)
	}

	// Load active message chain (walking parent_id from the active tail) and max seq.
	tracked, lastSeq, err := loadActiveMessages(ctx, tx, sessionID)
	if err != nil {
		return nil, err
	}

	var parentID sql.NullInt64
	if len(tracked) > 0 {
		parentID = sql.NullInt64{Int64: tracked[len(tracked)-1].id, Valid: true}
	}

	var (
		activeCompactionID int64
		syntheticPrefix    []syntheticMessage
	)
	if len(tracked) > 0 {
		compactions, err := listCompactions(ctx, tx, sessionID)
		if err != nil {
			return nil, err
		}
		indexByID := make(map[int64]int, len(tracked))
		for i, tm := range tracked {
			indexByID[tm.id] = i
		}
		if chosen, throughIdx, found := selectDeepestCompaction(compactions, indexByID); found {
			activeCompactionID = chosen.ID
			switch chosen.Strategy {
			case store.CompactionStrategyToolPrune:
				meta, err := compact.DecodeToolPruneMetadata(chosen.MetadataJSON)
				if err != nil {
					return nil, fmt.Errorf("sqlite: decode compaction %d metadata: %w", chosen.ID, err)
				}
				for i := 0; i <= throughIdx; i++ {
					msg, err := decodeMessage(tracked[i].role, tracked[i].partsJSON)
					if err != nil {
						return nil, fmt.Errorf("sqlite: decode message %d for compaction projection: %w", tracked[i].id, err)
					}
					prunedMsg, _ := compact.PruneMessage(msg, meta.MaxToolBytes)
					prunedJSON, err := encodeParts(prunedMsg.Parts)
					if err != nil {
						return nil, fmt.Errorf("sqlite: encode pruned message %d: %w", tracked[i].id, err)
					}
					tracked[i].partsJSON = prunedJSON
				}
			case store.CompactionStrategyLLMSummary:
				summaryMsg := compact.FormatSummaryMessage(chosen.ThroughMessageID, chosen.SummaryText)
				summaryJSON, err := encodeParts(summaryMsg.Parts)
				if err != nil {
					return nil, fmt.Errorf("sqlite: encode summary message for compaction %d: %w", chosen.ID, err)
				}
				ackMsg := compact.SummaryAckMessage()
				ackJSON, err := encodeParts(ackMsg.Parts)
				if err != nil {
					return nil, fmt.Errorf("sqlite: encode summary ack message for compaction %d: %w", chosen.ID, err)
				}
				syntheticPrefix = []syntheticMessage{
					{role: summaryMsg.Role, partsJSON: summaryJSON},
					{role: ackMsg.Role, partsJSON: ackJSON},
				}
				tracked = append([]trackedMessage(nil), tracked[throughIdx+1:]...)
			}
		}
	}

	nowStr := formatTime(run.StartedAt)
	for _, msg := range initialMessages {
		partsJSON, err := encodeParts(msg.Parts)
		if err != nil {
			return nil, fmt.Errorf("sqlite: encode initial message: %w", err)
		}
		lastSeq++
		res, err := tx.ExecContext(ctx,
			`INSERT INTO messages (session_id, run_id, parent_id, seq, role, parts_json, created_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?)`,
			sessionID,
			run.ID,
			parentID,
			lastSeq,
			string(msg.Role),
			partsJSON,
			nowStr,
		)
		if err != nil {
			return nil, fmt.Errorf("sqlite: insert initial message: %w", err)
		}
		msgID, err := res.LastInsertId()
		if err != nil {
			return nil, fmt.Errorf("sqlite: initial message last insert id: %w", err)
		}
		parentID = sql.NullInt64{Int64: msgID, Valid: true}
		tracked = append(tracked, trackedMessage{
			id:        msgID,
			role:      msg.Role,
			partsJSON: partsJSON,
		})
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("sqlite: commit begin run: %w", err)
	}

	return &runWriter{
		store:           s,
		sessionID:       sessionID,
		run:             run,
		compactionID:    activeCompactionID,
		syntheticPrefix: syntheticPrefix,
		lastMsgSeq:      lastSeq,
		lastMsgID:       parentID,
		tracked:         tracked,
	}, nil
}

// ListRuns returns all runs for a session ordered by started_at ASC.
func (s *Store) ListRuns(ctx context.Context, sessionID string) ([]store.Run, error) {
	if err := s.ensureSessionExists(ctx, sessionID); err != nil {
		return nil, err
	}

	rows, err := s.db.QueryContext(ctx,
		`SELECT id, session_id, model, system_prompt, tools_json, temperature, max_tokens,
		        stop_reason, error, steps, input_tokens, output_tokens, thought_tokens, total_tokens,
		        started_at, finished_at
		 FROM runs
		 WHERE session_id = ?
		 ORDER BY started_at ASC, id ASC`,
		sessionID,
	)
	if err != nil {
		return nil, fmt.Errorf("sqlite: list runs: %w", err)
	}
	defer func() { _ = rows.Close() }()

	runs := make([]store.Run, 0)
	for rows.Next() {
		r, err := scanRun(rows)
		if err != nil {
			return nil, err
		}
		runs = append(runs, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sqlite: iterate runs: %w", err)
	}
	return runs, nil
}

// GetRun retrieves a single run belonging to sessionID.
// Returns store.ErrSessionNotFound if sessionID does not exist, or
// store.ErrRunNotFound if runID does not belong to sessionID.
func (s *Store) GetRun(ctx context.Context, sessionID, runID string) (store.Run, error) {
	if err := s.ensureSessionExists(ctx, sessionID); err != nil {
		return store.Run{}, err
	}
	return s.getRun(ctx, sessionID, runID)
}

// ListEvents returns event records for a session (or a specific run if runID != ""),
// losslessly reconstructing provider.Request and provider.Response from normalized tables.
func (s *Store) ListEvents(ctx context.Context, sessionID string, runID string) ([]store.EventRecord, error) {
	if err := s.ensureSessionExists(ctx, sessionID); err != nil {
		return nil, err
	}

	runsByID := make(map[string]store.Run)
	if runID != "" {
		r, err := s.getRun(ctx, sessionID, runID)
		if err != nil {
			return nil, err
		}
		runsByID[r.ID] = r
	} else {
		runs, err := s.ListRuns(ctx, sessionID)
		if err != nil {
			return nil, err
		}
		for _, r := range runs {
			runsByID[r.ID] = r
		}
	}

	type rawMessage struct {
		role      provider.Role
		partsJSON string
	}
	msgsByID := make(map[int64]rawMessage)
	msgRows, err := s.db.QueryContext(ctx,
		`SELECT id, role, parts_json FROM messages WHERE session_id = ?`,
		sessionID,
	)
	if err != nil {
		return nil, fmt.Errorf("sqlite: load messages for events: %w", err)
	}
	for msgRows.Next() {
		var (
			id        int64
			role      string
			partsJSON string
		)
		if err := msgRows.Scan(&id, &role, &partsJSON); err != nil {
			_ = msgRows.Close()
			return nil, fmt.Errorf("sqlite: scan message for events: %w", err)
		}
		msgsByID[id] = rawMessage{role: provider.Role(role), partsJSON: partsJSON}
	}
	if err := msgRows.Err(); err != nil {
		_ = msgRows.Close()
		return nil, fmt.Errorf("sqlite: iterate messages for events: %w", err)
	}
	_ = msgRows.Close()

	compactions, err := listCompactions(ctx, s.db, sessionID)
	if err != nil {
		return nil, err
	}
	compactionsByID := make(map[int64]store.Compaction, len(compactions))
	for _, c := range compactions {
		compactionsByID[c.ID] = c
	}

	var (
		evRows *sql.Rows
	)
	if runID != "" {
		evRows, err = s.db.QueryContext(ctx,
			`SELECT session_id, run_id, seq, step, type, timestamp, payload_json
			 FROM events
			 WHERE session_id = ? AND run_id = ?
			 ORDER BY seq ASC`,
			sessionID, runID,
		)
	} else {
		evRows, err = s.db.QueryContext(ctx,
			`SELECT session_id, run_id, seq, step, type, timestamp, payload_json
			 FROM events
			 WHERE session_id = ?
			 ORDER BY id ASC`,
			sessionID,
		)
	}
	if err != nil {
		return nil, fmt.Errorf("sqlite: query events: %w", err)
	}
	defer func() { _ = evRows.Close() }()

	records := make([]store.EventRecord, 0)
	for evRows.Next() {
		var (
			rec         store.EventRecord
			evType      string
			tsStr       string
			payloadJSON string
		)
		if err := evRows.Scan(&rec.SessionID, &rec.RunID, &rec.Seq, &rec.Step, &evType, &tsStr, &payloadJSON); err != nil {
			return nil, fmt.Errorf("sqlite: scan event: %w", err)
		}
		rec.Type = loop.EventType(evType)
		rec.Timestamp, err = parseTime(tsStr)
		if err != nil {
			return nil, fmt.Errorf("sqlite: parse event timestamp: %w", err)
		}

		switch rec.Type {
		case loop.EventModelRequest:
			var p modelRequestPayload
			if err := json.Unmarshal([]byte(payloadJSON), &p); err != nil {
				return nil, fmt.Errorf("sqlite: decode model_request payload: %w", err)
			}
			run := runsByID[rec.RunID]
			req := &provider.Request{
				Model:        p.Model,
				SystemPrompt: run.SystemPrompt,
				MaxTokens:    int32(run.MaxTokens),
			}
			if run.Temperature != nil {
				t := float32(*run.Temperature)
				req.Temperature = &t
			}
			if len(run.Tools) > 0 {
				toolsJSON, err := encodeTools(run.Tools)
				if err != nil {
					return nil, fmt.Errorf("sqlite: clone tools: %w", err)
				}
				tools, err := decodeTools(toolsJSON)
				if err != nil {
					return nil, fmt.Errorf("sqlite: clone tools: %w", err)
				}
				req.Tools = tools
			}
			if comp, ok := compactionsByID[p.CompactionID]; p.CompactionID > 0 && ok && comp.Strategy == store.CompactionStrategyLLMSummary {
				tail := make([]provider.Message, 0, len(p.MessageIDs))
				for _, mid := range p.MessageIDs {
					raw, ok := msgsByID[mid]
					if !ok {
						return nil, fmt.Errorf("sqlite: missing message id %d for event seq %d", mid, rec.Seq)
					}
					msg, err := decodeMessage(raw.role, raw.partsJSON)
					if err != nil {
						return nil, fmt.Errorf("sqlite: decode message %d: %w", mid, err)
					}
					tail = append(tail, msg)
				}
				req.Messages = compact.ProjectLLMSummary(comp.ThroughMessageID, comp.SummaryText, tail)
			} else if len(p.MessageIDs) > 0 {
				var (
					applyPrune   bool
					maxToolBytes int
					throughIdx   = -1
				)
				if p.CompactionID > 0 {
					if comp, ok := compactionsByID[p.CompactionID]; ok && comp.Strategy == store.CompactionStrategyToolPrune {
						meta, err := compact.DecodeToolPruneMetadata(comp.MetadataJSON)
						if err != nil {
							return nil, fmt.Errorf("sqlite: decode compaction %d metadata: %w", comp.ID, err)
						}
						for idx, mid := range p.MessageIDs {
							if mid == comp.ThroughMessageID {
								throughIdx = idx
								break
							}
						}
						if throughIdx >= 0 {
							applyPrune = true
							maxToolBytes = meta.MaxToolBytes
						}
					}
				}

				req.Messages = make([]provider.Message, 0, len(p.MessageIDs))
				for i, mid := range p.MessageIDs {
					raw, ok := msgsByID[mid]
					if !ok {
						return nil, fmt.Errorf("sqlite: missing message id %d for event seq %d", mid, rec.Seq)
					}
					msg, err := decodeMessage(raw.role, raw.partsJSON)
					if err != nil {
						return nil, fmt.Errorf("sqlite: decode message %d: %w", mid, err)
					}
					if applyPrune && i <= throughIdx {
						msg, _ = compact.PruneMessage(msg, maxToolBytes)
					}
					req.Messages = append(req.Messages, msg)
				}
			}
			rec.Request = req

		case loop.EventModelResponse:
			var p modelResponsePayload
			if err := json.Unmarshal([]byte(payloadJSON), &p); err != nil {
				return nil, fmt.Errorf("sqlite: decode model_response payload: %w", err)
			}
			raw, ok := msgsByID[p.MessageID]
			if !ok {
				return nil, fmt.Errorf("sqlite: missing response message id %d for event seq %d", p.MessageID, rec.Seq)
			}
			msg, err := decodeMessage(raw.role, raw.partsJSON)
			if err != nil {
				return nil, fmt.Errorf("sqlite: decode response message %d: %w", p.MessageID, err)
			}
			rec.Response = &provider.Response{
				Message:    msg,
				StopReason: p.StopReason,
				Usage:      p.Usage,
				Model:      p.Model,
			}

		case loop.EventToolCallStart:
			var p toolCallStartPayload
			if err := json.Unmarshal([]byte(payloadJSON), &p); err != nil {
				return nil, fmt.Errorf("sqlite: decode tool_call_start payload: %w", err)
			}
			rec.ToolCall = p.ToolCall

		case loop.EventToolCallResult:
			var p toolCallResultPayload
			if err := json.Unmarshal([]byte(payloadJSON), &p); err != nil {
				return nil, fmt.Errorf("sqlite: decode tool_call_result payload: %w", err)
			}
			rec.ToolResult = p.ToolResult

		case loop.EventContextCompacted:
			var p contextCompactedPayload
			if err := json.Unmarshal([]byte(payloadJSON), &p); err != nil {
				return nil, fmt.Errorf("sqlite: decode context_compacted payload: %w", err)
			}
			rec.Compaction = p.Compaction

		case loop.EventRunCompleted:
			var p runCompletedPayload
			if err := json.Unmarshal([]byte(payloadJSON), &p); err != nil {
				return nil, fmt.Errorf("sqlite: decode run_completed payload: %w", err)
			}
			rec.StopReason = p.StopReason
			rec.Error = p.Error
		}

		records = append(records, rec)
	}
	if err := evRows.Err(); err != nil {
		return nil, fmt.Errorf("sqlite: iterate events: %w", err)
	}
	return records, nil
}

// ImportSession persists a parsed session, its runs, deduplicated messages, and
// events atomically within a single SQLite transaction.
func (s *Store) ImportSession(ctx context.Context, data store.ImportedSession) (store.Session, error) {
	sess := data.Session
	if strings.TrimSpace(sess.ID) == "" {
		return store.Session{}, errors.New("sqlite: import session ID must not be empty")
	}
	if sess.CreatedAt.IsZero() {
		sess.CreatedAt = time.Now().UTC()
	} else {
		sess.CreatedAt = sess.CreatedAt.UTC()
	}
	if sess.UpdatedAt.IsZero() {
		sess.UpdatedAt = sess.CreatedAt
	} else {
		sess.UpdatedAt = sess.UpdatedAt.UTC()
	}
	sess.RunCount = len(data.Runs)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return store.Session{}, fmt.Errorf("sqlite: begin import tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	_, err = tx.ExecContext(ctx,
		`INSERT INTO sessions (id, title, workdir, model, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?)`,
		sess.ID,
		sess.Title,
		sess.WorkDir,
		sess.Model,
		formatTime(sess.CreatedAt),
		formatTime(sess.UpdatedAt),
	)
	if err != nil {
		if isUniqueConstraintError(err) {
			return store.Session{}, fmt.Errorf("%w: %s", store.ErrSessionExists, sess.ID)
		}
		return store.Session{}, fmt.Errorf("sqlite: insert imported session: %w", err)
	}

	runIDMap := make(map[string]string, len(data.Runs))
	for _, r := range data.Runs {
		origID := r.ID
		runID := strings.TrimSpace(origID)
		if runID == "" {
			generated, genErr := generateID()
			if genErr != nil {
				return store.Session{}, fmt.Errorf("sqlite: generate imported run id: %w", genErr)
			}
			runID = generated
		} else {
			var exists int
			err := tx.QueryRowContext(ctx, `SELECT 1 FROM runs WHERE id = ?`, runID).Scan(&exists)
			if err == nil {
				generated, genErr := generateID()
				if genErr != nil {
					return store.Session{}, fmt.Errorf("sqlite: generate remapped run id: %w", genErr)
				}
				runID = generated
			} else if !errors.Is(err, sql.ErrNoRows) {
				return store.Session{}, fmt.Errorf("sqlite: check run id %q: %w", runID, err)
			}
		}
		runIDMap[origID] = runID

		startedAt := r.StartedAt
		if startedAt.IsZero() {
			startedAt = sess.CreatedAt
		} else {
			startedAt = startedAt.UTC()
		}

		toolsJSON, err := encodeTools(r.Tools)
		if err != nil {
			return store.Session{}, fmt.Errorf("sqlite: encode imported run tools: %w", err)
		}
		var tempVal any
		if r.Temperature != nil {
			tempVal = *r.Temperature
		}
		var finishedVal any
		if r.FinishedAt != nil {
			finishedVal = formatTime(r.FinishedAt.UTC())
		}

		_, err = tx.ExecContext(ctx,
			`INSERT INTO runs (
			    id, session_id, model, system_prompt, tools_json, temperature, max_tokens,
			    stop_reason, error, steps, input_tokens, output_tokens, thought_tokens, total_tokens,
			    started_at, finished_at
			 ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			runID,
			sess.ID,
			r.Model,
			r.SystemPrompt,
			toolsJSON,
			tempVal,
			r.MaxTokens,
			string(r.StopReason),
			r.Error,
			r.Steps,
			r.Usage.InputTokens,
			r.Usage.OutputTokens,
			r.Usage.ThoughtTokens,
			r.Usage.TotalTokens,
			formatTime(startedAt),
			finishedVal,
		)
		if err != nil {
			return store.Session{}, fmt.Errorf("sqlite: insert imported run %q: %w", runID, err)
		}
	}

	var (
		tracked      []trackedMessage
		lastMsgSeq   int
		lastMsgID    sql.NullInt64
		pendingTools *pendingToolBatch
		usedEventSeq = make(map[string]map[int]bool, len(data.Runs))
		nextEventSeq = make(map[string]int, len(data.Runs))
	)

	insertMessage := func(runID string, parentID sql.NullInt64, role provider.Role, partsJSON string, ts time.Time) (int64, error) {
		lastMsgSeq++
		res, err := tx.ExecContext(ctx,
			`INSERT INTO messages (session_id, run_id, parent_id, seq, role, parts_json, created_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?)`,
			sess.ID,
			runID,
			parentID,
			lastMsgSeq,
			string(role),
			partsJSON,
			formatTime(ts),
		)
		if err != nil {
			return 0, fmt.Errorf("sqlite: insert imported message: %w", err)
		}
		id, err := res.LastInsertId()
		if err != nil {
			return 0, fmt.Errorf("sqlite: imported message last insert id: %w", err)
		}
		return id, nil
	}

	for _, ev := range data.Events {
		runID, ok := runIDMap[ev.RunID]
		if !ok {
			runID = ev.RunID
		}
		ts := ev.Timestamp
		if ts.IsZero() {
			ts = sess.CreatedAt
		} else {
			ts = ts.UTC()
		}

		payloadJSON := "{}"
		switch ev.Type {
		case loop.EventModelRequest:
			pendingTools = nil
			var reqPayload modelRequestPayload
			if ev.Request != nil {
				reqPayload.Model = ev.Request.Model
				msgIDs := make([]int64, len(ev.Request.Messages))
				for i, msg := range ev.Request.Messages {
					partsJSON, err := encodeParts(msg.Parts)
					if err != nil {
						return store.Session{}, fmt.Errorf("sqlite: encode imported request message %d: %w", i, err)
					}
					if i < len(tracked) && tracked[i].role == msg.Role && tracked[i].partsJSON == partsJSON {
						msgIDs[i] = tracked[i].id
						continue
					}
					var parentID sql.NullInt64
					if i > 0 {
						parentID = sql.NullInt64{Int64: msgIDs[i-1], Valid: true}
					}
					id, err := insertMessage(runID, parentID, msg.Role, partsJSON, ts)
					if err != nil {
						return store.Session{}, err
					}
					msgIDs[i] = id
					tracked = append(tracked[:i], trackedMessage{
						id:        id,
						role:      msg.Role,
						partsJSON: partsJSON,
					})
					lastMsgID = sql.NullInt64{Int64: id, Valid: true}
				}
				if len(msgIDs) > 0 {
					tracked = tracked[:len(msgIDs)]
					lastMsgID = sql.NullInt64{Int64: msgIDs[len(msgIDs)-1], Valid: true}
				}
				reqPayload.MessageIDs = msgIDs
			}
			b, err := json.Marshal(reqPayload)
			if err != nil {
				return store.Session{}, fmt.Errorf("sqlite: marshal imported model_request payload: %w", err)
			}
			payloadJSON = string(b)

		case loop.EventModelResponse:
			var respPayload modelResponsePayload
			if ev.Response != nil {
				partsJSON, err := encodeParts(ev.Response.Message.Parts)
				if err != nil {
					return store.Session{}, fmt.Errorf("sqlite: encode imported response message: %w", err)
				}
				msgID, err := insertMessage(runID, lastMsgID, ev.Response.Message.Role, partsJSON, ts)
				if err != nil {
					return store.Session{}, err
				}
				lastMsgID = sql.NullInt64{Int64: msgID, Valid: true}
				tracked = append(tracked, trackedMessage{
					id:        msgID,
					role:      ev.Response.Message.Role,
					partsJSON: partsJSON,
				})
				respPayload = modelResponsePayload{
					MessageID:  msgID,
					StopReason: ev.Response.StopReason,
					Usage:      ev.Response.Usage,
					Model:      ev.Response.Model,
				}
				if calls := ev.Response.Message.ToolCalls(); len(calls) > 0 {
					pendingTools = &pendingToolBatch{
						expected: calls,
						results:  make([]*provider.ToolResult, len(calls)),
					}
				} else {
					pendingTools = nil
				}
			}
			b, err := json.Marshal(respPayload)
			if err != nil {
				return store.Session{}, fmt.Errorf("sqlite: marshal imported model_response payload: %w", err)
			}
			payloadJSON = string(b)

		case loop.EventToolCallStart:
			b, err := json.Marshal(toolCallStartPayload{ToolCall: ev.ToolCall})
			if err != nil {
				return store.Session{}, fmt.Errorf("sqlite: marshal imported tool_call_start payload: %w", err)
			}
			payloadJSON = string(b)

		case loop.EventToolCallResult:
			b, err := json.Marshal(toolCallResultPayload{ToolResult: ev.ToolResult})
			if err != nil {
				return store.Session{}, fmt.Errorf("sqlite: marshal imported tool_call_result payload: %w", err)
			}
			payloadJSON = string(b)

		case loop.EventContextCompacted:
			b, err := json.Marshal(contextCompactedPayload{Compaction: ev.Compaction})
			if err != nil {
				return store.Session{}, fmt.Errorf("sqlite: marshal imported context_compacted payload: %w", err)
			}
			payloadJSON = string(b)

		case loop.EventRunCompleted:
			b, err := json.Marshal(runCompletedPayload{
				StopReason: ev.StopReason,
				Error:      ev.Error,
			})
			if err != nil {
				return store.Session{}, fmt.Errorf("sqlite: marshal imported run_completed payload: %w", err)
			}
			payloadJSON = string(b)
		}

		used := usedEventSeq[runID]
		if used == nil {
			used = make(map[int]bool)
			usedEventSeq[runID] = used
		}
		seq := ev.Seq
		if seq <= 0 || used[seq] {
			seq = nextEventSeq[runID] + 1
			for used[seq] {
				seq++
			}
		}
		used[seq] = true
		if seq > nextEventSeq[runID] {
			nextEventSeq[runID] = seq
		}

		_, err := tx.ExecContext(ctx,
			`INSERT INTO events (session_id, run_id, seq, step, type, timestamp, payload_json)
			 VALUES (?, ?, ?, ?, ?, ?, ?)`,
			sess.ID,
			runID,
			seq,
			ev.Step,
			string(ev.Type),
			formatTime(ts),
			payloadJSON,
		)
		if err != nil {
			return store.Session{}, fmt.Errorf("sqlite: insert imported event %s: %w", ev.Type, err)
		}

		if ev.Type == loop.EventToolCallResult && ev.ToolResult != nil && pendingTools != nil {
			slot := matchPendingToolSlot(pendingTools, *ev.ToolResult)
			if slot != -1 {
				resCopy := *ev.ToolResult
				pendingTools.results[slot] = &resCopy
				pendingTools.received++
				if pendingTools.received == len(pendingTools.expected) {
					ordered := make([]provider.ToolResult, len(pendingTools.results))
					for i, r := range pendingTools.results {
						ordered[i] = *r
					}
					toolMsg := provider.NewToolResultMessage(ordered...)
					partsJSON, err := encodeParts(toolMsg.Parts)
					if err != nil {
						return store.Session{}, fmt.Errorf("sqlite: encode imported tool result message: %w", err)
					}
					msgID, err := insertMessage(runID, lastMsgID, toolMsg.Role, partsJSON, ts)
					if err != nil {
						return store.Session{}, err
					}
					lastMsgID = sql.NullInt64{Int64: msgID, Valid: true}
					tracked = append(tracked, trackedMessage{
						id:        msgID,
						role:      toolMsg.Role,
						partsJSON: partsJSON,
					})
					pendingTools = nil
				}
			}
		}
	}

	if err := tx.Commit(); err != nil {
		return store.Session{}, fmt.Errorf("sqlite: commit import tx: %w", err)
	}
	return sess, nil
}

func (s *Store) ensureSessionExists(ctx context.Context, sessionID string) error {
	var exists int
	err := s.db.QueryRowContext(ctx, `SELECT 1 FROM sessions WHERE id = ?`, sessionID).Scan(&exists)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: %s", store.ErrSessionNotFound, sessionID)
		}
		return fmt.Errorf("sqlite: check session exists: %w", err)
	}
	return nil
}

func (s *Store) getRun(ctx context.Context, sessionID, runID string) (store.Run, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT id, session_id, model, system_prompt, tools_json, temperature, max_tokens,
		        stop_reason, error, steps, input_tokens, output_tokens, thought_tokens, total_tokens,
		        started_at, finished_at
		 FROM runs
		 WHERE session_id = ? AND id = ?`,
		sessionID, runID,
	)
	r, err := scanRun(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return store.Run{}, fmt.Errorf("%w: %s", store.ErrRunNotFound, runID)
		}
		return store.Run{}, err
	}
	return r, nil
}

// --- RunWriter ---

type trackedMessage struct {
	id        int64
	role      provider.Role
	partsJSON string
}

type syntheticMessage struct {
	role      provider.Role
	partsJSON string
}

type pendingToolBatch struct {
	expected []provider.ToolCall
	results  []*provider.ToolResult
	received int
}

type runWriter struct {
	mu              sync.Mutex
	store           *Store
	sessionID       string
	run             store.Run
	compactionID    int64
	syntheticPrefix []syntheticMessage
	runMetaCaptured bool
	lastMsgSeq      int
	lastMsgID       sql.NullInt64
	tracked         []trackedMessage
	pendingTools    *pendingToolBatch
	eventSeq        int
	err             error
	finished        bool
}

func (w *runWriter) RunID() string {
	return w.run.ID
}

func (w *runWriter) Err() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.err
}

// SetActiveCompaction switches the active compaction checkpoint mid-run and
// re-projects the in-memory tracked messages and synthetic prefix without
// inserting pruned or synthetic rows into the raw messages table.
func (w *runWriter) SetActiveCompaction(ctx context.Context, compactionID int64) error {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.err != nil {
		return w.err
	}
	if w.finished {
		return errors.New("sqlite: run writer already finished")
	}
	return w.setActiveCompactionLocked(ctx, compactionID)
}

func (w *runWriter) setActiveCompactionLocked(ctx context.Context, compactionID int64) error {
	if compactionID <= 0 {
		return errors.New("sqlite: compaction_id must be > 0")
	}
	if compactionID == w.compactionID {
		return nil
	}

	compactions, err := listCompactions(ctx, w.store.db, w.sessionID)
	if err != nil {
		return err
	}
	var (
		chosen store.Compaction
		found  bool
	)
	for _, c := range compactions {
		if c.ID == compactionID {
			chosen = c
			found = true
			break
		}
	}
	if !found {
		return fmt.Errorf("sqlite: compaction %d not found for session %q", compactionID, w.sessionID)
	}

	tracked, _, err := loadActiveMessages(ctx, w.store.db, w.sessionID)
	if err != nil {
		return err
	}
	throughIdx := -1
	for i, tm := range tracked {
		if tm.id == chosen.ThroughMessageID {
			throughIdx = i
			break
		}
	}
	if throughIdx < 0 {
		return fmt.Errorf("sqlite: compaction %d through_message_id %d not on active chain", chosen.ID, chosen.ThroughMessageID)
	}

	switch chosen.Strategy {
	case store.CompactionStrategyToolPrune:
		meta, err := compact.DecodeToolPruneMetadata(chosen.MetadataJSON)
		if err != nil {
			return fmt.Errorf("sqlite: decode compaction %d metadata: %w", chosen.ID, err)
		}
		for i := 0; i <= throughIdx; i++ {
			msg, err := decodeMessage(tracked[i].role, tracked[i].partsJSON)
			if err != nil {
				return fmt.Errorf("sqlite: decode message %d for compaction projection: %w", tracked[i].id, err)
			}
			prunedMsg, _ := compact.PruneMessage(msg, meta.MaxToolBytes)
			prunedJSON, err := encodeParts(prunedMsg.Parts)
			if err != nil {
				return fmt.Errorf("sqlite: encode pruned message %d: %w", tracked[i].id, err)
			}
			tracked[i].partsJSON = prunedJSON
		}
		w.compactionID = chosen.ID
		w.syntheticPrefix = nil
		w.tracked = tracked
	case store.CompactionStrategyLLMSummary:
		summaryMsg := compact.FormatSummaryMessage(chosen.ThroughMessageID, chosen.SummaryText)
		summaryJSON, err := encodeParts(summaryMsg.Parts)
		if err != nil {
			return fmt.Errorf("sqlite: encode summary message for compaction %d: %w", chosen.ID, err)
		}
		ackMsg := compact.SummaryAckMessage()
		ackJSON, err := encodeParts(ackMsg.Parts)
		if err != nil {
			return fmt.Errorf("sqlite: encode summary ack message for compaction %d: %w", chosen.ID, err)
		}
		w.compactionID = chosen.ID
		w.syntheticPrefix = []syntheticMessage{
			{role: summaryMsg.Role, partsJSON: summaryJSON},
			{role: ackMsg.Role, partsJSON: ackJSON},
		}
		w.tracked = append([]trackedMessage(nil), tracked[throughIdx+1:]...)
	default:
		return fmt.Errorf("sqlite: unsupported compaction strategy %q", chosen.Strategy)
	}
	return nil
}

func (w *runWriter) Record(ev loop.Event) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.err != nil {
		return
	}
	if w.finished {
		w.err = errors.New("sqlite: run writer already finished")
		return
	}

	ts := ev.Timestamp
	if ts.IsZero() {
		ts = time.Now().UTC()
	} else {
		ts = ts.UTC()
	}

	if err := w.recordLocked(ev, ts); err != nil {
		w.err = err
	}
}

func (w *runWriter) recordLocked(ev loop.Event, ts time.Time) error {
	ctx := context.Background()
	payloadJSON := "{}"

	switch ev.Type {
	case loop.EventModelRequest:
		var reqPayload modelRequestPayload
		if ev.Request != nil {
			reqPayload.Model = ev.Request.Model
			if err := w.captureRunMetaLocked(ctx, ev.Request); err != nil {
				return err
			}
			msgIDs, err := w.resolveRequestMessageIDsLocked(ctx, ev.Request.Messages, ts)
			if err != nil {
				return err
			}
			reqPayload.MessageIDs = msgIDs
			reqPayload.CompactionID = w.compactionID
		}
		b, err := json.Marshal(reqPayload)
		if err != nil {
			return fmt.Errorf("sqlite: marshal model_request payload: %w", err)
		}
		payloadJSON = string(b)

	case loop.EventModelResponse:
		var respPayload modelResponsePayload
		if ev.Response != nil {
			msgID, err := w.appendMessageLocked(ctx, ev.Response.Message, ts)
			if err != nil {
				return err
			}
			respPayload = modelResponsePayload{
				MessageID:  msgID,
				StopReason: ev.Response.StopReason,
				Usage:      ev.Response.Usage,
				Model:      ev.Response.Model,
			}
			if w.run.Model == "" && ev.Response.Model != "" {
				w.run.Model = ev.Response.Model
				if _, err := w.store.db.ExecContext(ctx, `UPDATE runs SET model = ? WHERE id = ?`, w.run.Model, w.run.ID); err != nil {
					return fmt.Errorf("sqlite: update run model: %w", err)
				}
			}
			if calls := ev.Response.Message.ToolCalls(); len(calls) > 0 {
				w.pendingTools = &pendingToolBatch{
					expected: calls,
					results:  make([]*provider.ToolResult, len(calls)),
				}
			} else {
				w.pendingTools = nil
			}
		}
		b, err := json.Marshal(respPayload)
		if err != nil {
			return fmt.Errorf("sqlite: marshal model_response payload: %w", err)
		}
		payloadJSON = string(b)

	case loop.EventToolCallStart:
		b, err := json.Marshal(toolCallStartPayload{ToolCall: ev.ToolCall})
		if err != nil {
			return fmt.Errorf("sqlite: marshal tool_call_start payload: %w", err)
		}
		payloadJSON = string(b)

	case loop.EventToolCallResult:
		b, err := json.Marshal(toolCallResultPayload{ToolResult: ev.ToolResult})
		if err != nil {
			return fmt.Errorf("sqlite: marshal tool_call_result payload: %w", err)
		}
		payloadJSON = string(b)

	case loop.EventContextCompacted:
		if ev.Compaction != nil && ev.Compaction.CompactionID > 0 && ev.Compaction.CompactionID != w.compactionID {
			if err := w.setActiveCompactionLocked(ctx, ev.Compaction.CompactionID); err != nil {
				return err
			}
		}
		b, err := json.Marshal(contextCompactedPayload{Compaction: ev.Compaction})
		if err != nil {
			return fmt.Errorf("sqlite: marshal context_compacted payload: %w", err)
		}
		payloadJSON = string(b)

	case loop.EventRunCompleted:
		var errStr string
		if ev.Err != nil {
			errStr = ev.Err.Error()
		}
		b, err := json.Marshal(runCompletedPayload{
			StopReason: ev.StopReason,
			Error:      errStr,
		})
		if err != nil {
			return fmt.Errorf("sqlite: marshal run_completed payload: %w", err)
		}
		payloadJSON = string(b)
	}

	w.eventSeq++
	_, err := w.store.db.ExecContext(ctx,
		`INSERT INTO events (session_id, run_id, seq, step, type, timestamp, payload_json)
		 VALUES (?, ?, ?, ?, ?, ?, ?)`,
		w.sessionID,
		w.run.ID,
		w.eventSeq,
		ev.Step,
		string(ev.Type),
		formatTime(ts),
		payloadJSON,
	)
	if err != nil {
		return fmt.Errorf("sqlite: insert event %s: %w", ev.Type, err)
	}

	if ev.Type == loop.EventToolCallResult && ev.ToolResult != nil && w.pendingTools != nil {
		if err := w.recordToolResultLocked(ctx, *ev.ToolResult, ts); err != nil {
			return err
		}
	}

	return nil
}

func (w *runWriter) captureRunMetaLocked(ctx context.Context, req *provider.Request) error {
	if w.runMetaCaptured {
		return nil
	}
	w.runMetaCaptured = true

	changed := false
	if w.run.Model == "" && req.Model != "" {
		w.run.Model = req.Model
		changed = true
	}
	if w.run.SystemPrompt == "" && req.SystemPrompt != "" {
		w.run.SystemPrompt = req.SystemPrompt
		changed = true
	}
	if len(w.run.Tools) == 0 && len(req.Tools) > 0 {
		w.run.Tools = req.Tools
		changed = true
	}
	if w.run.Temperature == nil && req.Temperature != nil {
		t := float64(*req.Temperature)
		w.run.Temperature = &t
		changed = true
	}
	if w.run.MaxTokens == 0 && req.MaxTokens != 0 {
		w.run.MaxTokens = int(req.MaxTokens)
		changed = true
	}
	if !changed {
		return nil
	}

	toolsJSON, err := encodeTools(w.run.Tools)
	if err != nil {
		return fmt.Errorf("sqlite: encode run tools: %w", err)
	}
	var tempVal any
	if w.run.Temperature != nil {
		tempVal = *w.run.Temperature
	}

	_, err = w.store.db.ExecContext(ctx,
		`UPDATE runs
		 SET model = ?, system_prompt = ?, tools_json = ?, temperature = ?, max_tokens = ?
		 WHERE id = ?`,
		w.run.Model,
		w.run.SystemPrompt,
		toolsJSON,
		tempVal,
		w.run.MaxTokens,
		w.run.ID,
	)
	if err != nil {
		return fmt.Errorf("sqlite: update run metadata: %w", err)
	}
	return nil
}

func (w *runWriter) resolveRequestMessageIDsLocked(ctx context.Context, msgs []provider.Message, ts time.Time) ([]int64, error) {
	offset := 0
	if len(w.syntheticPrefix) > 0 && len(msgs) > 0 {
		p0, err := encodeParts(msgs[0].Parts)
		if err != nil {
			return nil, fmt.Errorf("sqlite: encode request message 0: %w", err)
		}
		if msgs[0].Role == w.syntheticPrefix[0].role && p0 == w.syntheticPrefix[0].partsJSON {
			offset = 1
			if len(w.syntheticPrefix) > 1 && len(msgs) > 1 {
				p1, err := encodeParts(msgs[1].Parts)
				if err != nil {
					return nil, fmt.Errorf("sqlite: encode request message 1: %w", err)
				}
				if msgs[1].Role == w.syntheticPrefix[1].role && p1 == w.syntheticPrefix[1].partsJSON {
					offset = 2
				}
			}
		}
	}

	tailMsgs := msgs[offset:]
	ids := make([]int64, len(tailMsgs))
	for i, msg := range tailMsgs {
		partsJSON, err := encodeParts(msg.Parts)
		if err != nil {
			return nil, fmt.Errorf("sqlite: encode request message %d: %w", i+offset, err)
		}
		if i < len(w.tracked) && w.tracked[i].role == msg.Role && w.tracked[i].partsJSON == partsJSON {
			ids[i] = w.tracked[i].id
			continue
		}
		// Fallback: persist any message not already tracked.
		id, err := w.appendMessageEncodedLocked(ctx, msg.Role, partsJSON, ts)
		if err != nil {
			return nil, err
		}
		ids[i] = id
	}
	return ids, nil
}

func (w *runWriter) recordToolResultLocked(ctx context.Context, res provider.ToolResult, ts time.Time) error {
	batch := w.pendingTools
	slot := matchPendingToolSlot(batch, res)
	if slot == -1 {
		return nil
	}

	resCopy := res
	batch.results[slot] = &resCopy
	batch.received++

	if batch.received == len(batch.expected) {
		ordered := make([]provider.ToolResult, len(batch.results))
		for i, r := range batch.results {
			ordered[i] = *r
		}
		toolMsg := provider.NewToolResultMessage(ordered...)
		if _, err := w.appendMessageLocked(ctx, toolMsg, ts); err != nil {
			return err
		}
		w.pendingTools = nil
	}
	return nil
}

func matchPendingToolSlot(batch *pendingToolBatch, res provider.ToolResult) int {
	if res.CallID != "" {
		for i, call := range batch.expected {
			if batch.results[i] == nil && call.ID == res.CallID {
				return i
			}
		}
	}
	for i, call := range batch.expected {
		if batch.results[i] == nil && call.Name == res.Name {
			return i
		}
	}
	for i := range batch.results {
		if batch.results[i] == nil {
			return i
		}
	}
	return -1
}

func (w *runWriter) appendMessageLocked(ctx context.Context, msg provider.Message, ts time.Time) (int64, error) {
	partsJSON, err := encodeParts(msg.Parts)
	if err != nil {
		return 0, fmt.Errorf("sqlite: encode message parts: %w", err)
	}
	return w.appendMessageEncodedLocked(ctx, msg.Role, partsJSON, ts)
}

func (w *runWriter) appendMessageEncodedLocked(ctx context.Context, role provider.Role, partsJSON string, ts time.Time) (int64, error) {
	w.lastMsgSeq++
	res, err := w.store.db.ExecContext(ctx,
		`INSERT INTO messages (session_id, run_id, parent_id, seq, role, parts_json, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?)`,
		w.sessionID,
		w.run.ID,
		w.lastMsgID,
		w.lastMsgSeq,
		string(role),
		partsJSON,
		formatTime(ts),
	)
	if err != nil {
		return 0, fmt.Errorf("sqlite: insert message: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("sqlite: message last insert id: %w", err)
	}
	w.lastMsgID = sql.NullInt64{Int64: id, Valid: true}
	w.tracked = append(w.tracked, trackedMessage{
		id:        id,
		role:      role,
		partsJSON: partsJSON,
	})
	return id, nil
}

func (w *runWriter) Finish(ctx context.Context, res loop.Result, runErr error) error {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.finished {
		return w.err
	}
	w.finished = true

	finishedAt := formatTime(time.Now().UTC())
	var errStr string
	if runErr != nil {
		errStr = runErr.Error()
	}

	tx, err := w.store.db.BeginTx(ctx, nil)
	if err != nil {
		if w.err != nil {
			return w.err
		}
		return fmt.Errorf("sqlite: begin finish tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	_, err = tx.ExecContext(ctx,
		`UPDATE runs
		 SET stop_reason = ?, error = ?, steps = ?,
		     input_tokens = ?, output_tokens = ?, thought_tokens = ?, total_tokens = ?,
		     finished_at = ?
		 WHERE id = ?`,
		string(res.StopReason),
		errStr,
		res.Steps,
		res.Usage.InputTokens,
		res.Usage.OutputTokens,
		res.Usage.ThoughtTokens,
		res.Usage.TotalTokens,
		finishedAt,
		w.run.ID,
	)
	if err != nil {
		if w.err != nil {
			return w.err
		}
		return fmt.Errorf("sqlite: update run on finish: %w", err)
	}

	_, err = tx.ExecContext(ctx,
		`UPDATE sessions SET updated_at = ? WHERE id = ?`,
		finishedAt,
		w.sessionID,
	)
	if err != nil {
		if w.err != nil {
			return w.err
		}
		return fmt.Errorf("sqlite: update session updated_at: %w", err)
	}

	if err := tx.Commit(); err != nil {
		if w.err != nil {
			return w.err
		}
		return fmt.Errorf("sqlite: commit finish tx: %w", err)
	}

	return w.err
}

// --- JSON payload types & helpers ---

type modelRequestPayload struct {
	Model        string  `json:"model,omitempty"`
	MessageIDs   []int64 `json:"message_ids"`
	CompactionID int64   `json:"compaction_id,omitempty"`
}

type modelResponsePayload struct {
	MessageID  int64               `json:"message_id"`
	StopReason provider.StopReason `json:"stop_reason"`
	Usage      provider.Usage      `json:"usage"`
	Model      string              `json:"model,omitempty"`
}

type toolCallStartPayload struct {
	ToolCall *provider.ToolCall `json:"tool_call,omitempty"`
}

type toolCallResultPayload struct {
	ToolResult *provider.ToolResult `json:"tool_result,omitempty"`
}

type contextCompactedPayload struct {
	Compaction *loop.CompactionInfo `json:"compaction,omitempty"`
}

type runCompletedPayload struct {
	StopReason loop.StopReason `json:"stop_reason,omitempty"`
	Error      string          `json:"error,omitempty"`
}

type rowQuerier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func loadActiveMessages(ctx context.Context, q rowQuerier, sessionID string) ([]trackedMessage, int, error) {
	rows, err := q.QueryContext(ctx,
		`SELECT id, parent_id, seq, role, parts_json FROM messages WHERE session_id = ? ORDER BY seq ASC`,
		sessionID,
	)
	if err != nil {
		return nil, 0, fmt.Errorf("sqlite: load messages: %w", err)
	}
	defer func() { _ = rows.Close() }()

	type msgRow struct {
		id        int64
		parentID  sql.NullInt64
		seq       int
		role      provider.Role
		partsJSON string
	}

	byID := make(map[int64]msgRow)
	var (
		tail    msgRow
		hasTail bool
		maxSeq  int
	)
	for rows.Next() {
		var (
			r    msgRow
			role string
		)
		if err := rows.Scan(&r.id, &r.parentID, &r.seq, &role, &r.partsJSON); err != nil {
			return nil, 0, fmt.Errorf("sqlite: scan message: %w", err)
		}
		r.role = provider.Role(role)
		if r.seq > maxSeq {
			maxSeq = r.seq
		}
		byID[r.id] = r
		tail = r
		hasTail = true
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("sqlite: iterate messages: %w", err)
	}
	if !hasTail {
		return nil, 0, nil
	}

	curID := tail.id
	if tail.role == provider.RoleAssistant {
		msg, err := decodeMessage(tail.role, tail.partsJSON)
		if err != nil {
			return nil, 0, fmt.Errorf("sqlite: decode tail message %d: %w", tail.id, err)
		}
		if len(msg.ToolCalls()) > 0 {
			if !tail.parentID.Valid {
				return nil, maxSeq, nil
			}
			curID = tail.parentID.Int64
		}
	}

	chain := make([]trackedMessage, 0, len(byID))
	visited := make(map[int64]bool, len(byID))
	for {
		if visited[curID] {
			return nil, 0, fmt.Errorf("sqlite: message parent cycle detected at id %d", curID)
		}
		visited[curID] = true
		row, ok := byID[curID]
		if !ok {
			break
		}
		chain = append(chain, trackedMessage{
			id:        row.id,
			role:      row.role,
			partsJSON: row.partsJSON,
		})
		if !row.parentID.Valid {
			break
		}
		curID = row.parentID.Int64
	}
	slices.Reverse(chain)
	return chain, maxSeq, nil
}

func loadActiveStoredMessages(ctx context.Context, q rowQuerier, sessionID string) ([]store.StoredMessage, error) {
	rows, err := q.QueryContext(ctx,
		`SELECT id, run_id, parent_id, seq, role, parts_json, created_at
		 FROM messages
		 WHERE session_id = ?
		 ORDER BY seq ASC`,
		sessionID,
	)
	if err != nil {
		return nil, fmt.Errorf("sqlite: load stored messages: %w", err)
	}
	defer func() { _ = rows.Close() }()

	type msgRow struct {
		id        int64
		runID     sql.NullString
		parentID  sql.NullInt64
		seq       int
		role      provider.Role
		partsJSON string
		createdAt string
	}

	byID := make(map[int64]msgRow)
	var (
		tail    msgRow
		hasTail bool
	)
	for rows.Next() {
		var (
			r    msgRow
			role string
		)
		if err := rows.Scan(&r.id, &r.runID, &r.parentID, &r.seq, &role, &r.partsJSON, &r.createdAt); err != nil {
			return nil, fmt.Errorf("sqlite: scan stored message: %w", err)
		}
		r.role = provider.Role(role)
		byID[r.id] = r
		tail = r
		hasTail = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sqlite: iterate stored messages: %w", err)
	}
	if !hasTail {
		return []store.StoredMessage{}, nil
	}

	curID := tail.id
	if tail.role == provider.RoleAssistant {
		msg, err := decodeMessage(tail.role, tail.partsJSON)
		if err != nil {
			return nil, fmt.Errorf("sqlite: decode tail message %d: %w", tail.id, err)
		}
		if len(msg.ToolCalls()) > 0 {
			if !tail.parentID.Valid {
				return []store.StoredMessage{}, nil
			}
			curID = tail.parentID.Int64
		}
	}

	chain := make([]store.StoredMessage, 0, len(byID))
	visited := make(map[int64]bool, len(byID))
	for {
		if visited[curID] {
			return nil, fmt.Errorf("sqlite: message parent cycle detected at id %d", curID)
		}
		visited[curID] = true
		row, ok := byID[curID]
		if !ok {
			break
		}
		msg, err := decodeMessage(row.role, row.partsJSON)
		if err != nil {
			return nil, fmt.Errorf("sqlite: decode message %d: %w", row.id, err)
		}
		createdAt, err := parseTime(row.createdAt)
		if err != nil {
			return nil, fmt.Errorf("sqlite: parse message %d created_at: %w", row.id, err)
		}
		var parentID int64
		if row.parentID.Valid {
			parentID = row.parentID.Int64
		}
		chain = append(chain, store.StoredMessage{
			ID:        row.id,
			RunID:     row.runID.String,
			ParentID:  parentID,
			Seq:       row.seq,
			Message:   msg,
			CreatedAt: createdAt,
		})
		if !row.parentID.Valid {
			break
		}
		curID = row.parentID.Int64
	}
	slices.Reverse(chain)
	return chain, nil
}

func listCompactions(ctx context.Context, q rowQuerier, sessionID string) ([]store.Compaction, error) {
	rows, err := q.QueryContext(ctx,
		`SELECT id, session_id, parent_compaction_id, through_message_id, strategy,
		        summary_text, model, metadata_json, tokens_before, tokens_after, created_at
		 FROM compactions
		 WHERE session_id = ?
		 ORDER BY id ASC`,
		sessionID,
	)
	if err != nil {
		return nil, fmt.Errorf("sqlite: list compactions: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]store.Compaction, 0)
	for rows.Next() {
		var (
			c         store.Compaction
			parentID  sql.NullInt64
			createdAt string
		)
		if err := rows.Scan(
			&c.ID,
			&c.SessionID,
			&parentID,
			&c.ThroughMessageID,
			&c.Strategy,
			&c.SummaryText,
			&c.Model,
			&c.MetadataJSON,
			&c.TokensBefore,
			&c.TokensAfter,
			&createdAt,
		); err != nil {
			return nil, fmt.Errorf("sqlite: scan compaction: %w", err)
		}
		if parentID.Valid {
			c.ParentCompactionID = parentID.Int64
		}
		c.CreatedAt, err = parseTime(createdAt)
		if err != nil {
			return nil, fmt.Errorf("sqlite: parse compaction %d created_at: %w", c.ID, err)
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sqlite: iterate compactions: %w", err)
	}
	return out, nil
}

// selectDeepestCompaction picks the compaction whose ThroughMessageID is furthest
// along the active message chain (highest index in indexByID), breaking ties by
// highest compaction ID.
func selectDeepestCompaction(compactions []store.Compaction, indexByID map[int64]int) (store.Compaction, int, bool) {
	var (
		best    store.Compaction
		bestIdx = -1
		found   bool
	)
	for _, c := range compactions {
		idx, ok := indexByID[c.ThroughMessageID]
		if !ok {
			continue
		}
		if !found || idx > bestIdx || (idx == bestIdx && c.ID > best.ID) {
			best = c
			bestIdx = idx
			found = true
		}
	}
	return best, bestIdx, found
}

func projectCompactedMessages(rawMsgs []store.StoredMessage, comp store.Compaction) ([]provider.Message, error) {
	switch comp.Strategy {
	case store.CompactionStrategyToolPrune:
		meta, err := compact.DecodeToolPruneMetadata(comp.MetadataJSON)
		if err != nil {
			return nil, fmt.Errorf("sqlite: decode compaction %d metadata: %w", comp.ID, err)
		}
		projected, _ := compact.ApplyToolPrune(rawMsgs, comp.ThroughMessageID, meta.MaxToolBytes)
		return projected, nil
	case store.CompactionStrategyLLMSummary:
		throughIdx := -1
		for i, m := range rawMsgs {
			if m.ID == comp.ThroughMessageID {
				throughIdx = i
				break
			}
		}
		if throughIdx < 0 {
			return nil, fmt.Errorf("sqlite: compaction %d through_message_id %d not found on active chain", comp.ID, comp.ThroughMessageID)
		}
		tail := make([]provider.Message, len(rawMsgs)-(throughIdx+1))
		for i, m := range rawMsgs[throughIdx+1:] {
			tail[i] = m.Message
		}
		return compact.ProjectLLMSummary(comp.ThroughMessageID, comp.SummaryText, tail), nil
	default:
		return nil, fmt.Errorf("sqlite: unsupported compaction strategy %q", comp.Strategy)
	}
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanRun(sc rowScanner) (store.Run, error) {
	var (
		r          store.Run
		toolsJSON  string
		temp       sql.NullFloat64
		stopReason string
		startedAt  string
		finishedAt sql.NullString
	)
	err := sc.Scan(
		&r.ID,
		&r.SessionID,
		&r.Model,
		&r.SystemPrompt,
		&toolsJSON,
		&temp,
		&r.MaxTokens,
		&stopReason,
		&r.Error,
		&r.Steps,
		&r.Usage.InputTokens,
		&r.Usage.OutputTokens,
		&r.Usage.ThoughtTokens,
		&r.Usage.TotalTokens,
		&startedAt,
		&finishedAt,
	)
	if err != nil {
		return store.Run{}, err
	}
	r.StopReason = loop.StopReason(stopReason)
	if temp.Valid {
		t := temp.Float64
		r.Temperature = &t
	}
	r.Tools, err = decodeTools(toolsJSON)
	if err != nil {
		return store.Run{}, fmt.Errorf("sqlite: decode run tools: %w", err)
	}
	r.StartedAt, err = parseTime(startedAt)
	if err != nil {
		return store.Run{}, fmt.Errorf("sqlite: parse run started_at: %w", err)
	}
	if finishedAt.Valid && finishedAt.String != "" {
		ft, err := parseTime(finishedAt.String)
		if err != nil {
			return store.Run{}, fmt.Errorf("sqlite: parse run finished_at: %w", err)
		}
		r.FinishedAt = &ft
	}
	return r, nil
}

func encodeParts(parts []provider.Part) (string, error) {
	if parts == nil {
		parts = []provider.Part{}
	}
	b, err := json.Marshal(parts)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func decodeMessage(role provider.Role, partsJSON string) (provider.Message, error) {
	var parts []provider.Part
	if err := json.Unmarshal([]byte(partsJSON), &parts); err != nil {
		return provider.Message{}, err
	}
	return provider.Message{
		Role:  role,
		Parts: parts,
	}, nil
}

func encodeTools(tools []provider.ToolDefinition) (string, error) {
	if len(tools) == 0 {
		return "[]", nil
	}
	b, err := json.Marshal(tools)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func decodeTools(toolsJSON string) ([]provider.ToolDefinition, error) {
	if strings.TrimSpace(toolsJSON) == "" || strings.TrimSpace(toolsJSON) == "[]" {
		return nil, nil
	}
	var tools []provider.ToolDefinition
	if err := json.Unmarshal([]byte(toolsJSON), &tools); err != nil {
		return nil, err
	}
	if len(tools) == 0 {
		return nil, nil
	}
	return tools, nil
}

func formatTime(t time.Time) string {
	return t.UTC().Format(time.RFC3339Nano)
}

func parseTime(s string) (time.Time, error) {
	return time.Parse(time.RFC3339Nano, s)
}

func generateID() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}
