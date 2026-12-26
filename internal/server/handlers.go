package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/WillYii/nano-harness/internal/loop"
	"github.com/WillYii/nano-harness/internal/provider"
	"github.com/WillYii/nano-harness/internal/service"
	"github.com/WillYii/nano-harness/internal/store"
)

const defaultListSessionsLimit = 20

// --- Wire DTOs ---

type healthResponse struct {
	Status  string `json:"status"`
	Version string `json:"version"`
}

type createSessionRequest struct {
	ID      string `json:"id"`
	Title   string `json:"title"`
	WorkDir string `json:"workdir"`
	Model   string `json:"model"`
}

type updateSessionRequest struct {
	Title *string `json:"title"`
	Model *string `json:"model"`
}

type sessionResponse struct {
	ID        string    `json:"id"`
	Title     string    `json:"title"`
	WorkDir   string    `json:"workdir"`
	Model     string    `json:"model"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	RunCount  int       `json:"run_count"`
}

type listSessionsResponse struct {
	Sessions []sessionResponse `json:"sessions"`
}

type sessionDetailResponse struct {
	Session      sessionResponse      `json:"session"`
	ActiveRunID  string               `json:"active_run_id"`
	MessageCount int                  `json:"message_count"`
	Compactions  []compactionResponse `json:"compactions"`
	Runs         []runStatusResponse  `json:"runs"`
}

type storedMessageResponse struct {
	ID        int64            `json:"id"`
	RunID     string           `json:"run_id,omitempty"`
	ParentID  int64            `json:"parent_id,omitempty"`
	Seq       int              `json:"seq"`
	Message   provider.Message `json:"message"`
	CreatedAt time.Time        `json:"created_at"`
}

type rawMessagesResponse struct {
	View     string                  `json:"view"`
	Messages []storedMessageResponse `json:"messages"`
}

type activeMessagesResponse struct {
	View       string              `json:"view"`
	Messages   []provider.Message  `json:"messages"`
	Compaction *compactionResponse `json:"compaction,omitempty"`
	RawCount   int                 `json:"raw_count"`
}

type startRunRequest struct {
	Prompt        string `json:"prompt"`
	Model         string `json:"model"`
	SystemPrompt  string `json:"system_prompt"`
	MaxSteps      int    `json:"max_steps"`
	NoTools       bool   `json:"no_tools"`
	NoAutoCompact bool   `json:"no_auto_compact"`
	ContextLimit  int    `json:"context_limit"`
}

type startRunResponse struct {
	SessionID string           `json:"session_id"`
	RunID     string           `json:"run_id"`
	State     service.RunState `json:"state"`
	EventsURL string           `json:"events_url"`
}

type runStatusResponse struct {
	ID           string                    `json:"id"`
	SessionID    string                    `json:"session_id"`
	State        service.RunState          `json:"state"`
	Model        string                    `json:"model,omitempty"`
	SystemPrompt string                    `json:"system_prompt,omitempty"`
	Tools        []provider.ToolDefinition `json:"tools,omitempty"`
	Temperature  *float64                  `json:"temperature,omitempty"`
	MaxTokens    int                       `json:"max_tokens,omitempty"`
	StopReason   loop.StopReason           `json:"stop_reason,omitempty"`
	Error        string                    `json:"error,omitempty"`
	Steps        int                       `json:"steps"`
	Usage        provider.Usage            `json:"usage"`
	StartedAt    time.Time                 `json:"started_at"`
	FinishedAt   *time.Time                `json:"finished_at,omitempty"`
}

type listRunsResponse struct {
	Runs []runStatusResponse `json:"runs"`
}

type compactionResponse struct {
	ID                 int64     `json:"id"`
	SessionID          string    `json:"session_id"`
	ParentCompactionID int64     `json:"parent_compaction_id,omitempty"`
	ThroughMessageID   int64     `json:"through_message_id"`
	Strategy           string    `json:"strategy"`
	SummaryText        string    `json:"summary_text,omitempty"`
	Model              string    `json:"model,omitempty"`
	MetadataJSON       string    `json:"metadata_json,omitempty"`
	TokensBefore       int       `json:"tokens_before"`
	TokensAfter        int       `json:"tokens_after"`
	CreatedAt          time.Time `json:"created_at"`
}

type listCompactionsResponse struct {
	Compactions []compactionResponse `json:"compactions"`
}

type compactRequest struct {
	Strategy     string `json:"strategy"`
	KeepTurns    *int   `json:"keep_turns"`
	MaxToolBytes int    `json:"max_tool_bytes"`
	Model        string `json:"model"`
	DryRun       bool   `json:"dry_run"`
}

type compactResponse struct {
	SessionID            string `json:"session_id"`
	CompactionID         int64  `json:"compaction_id,omitempty"`
	ParentCompactionID   int64  `json:"parent_compaction_id,omitempty"`
	Strategy             string `json:"strategy"`
	Model                string `json:"model,omitempty"`
	ThroughMessageID     int64  `json:"through_message_id,omitempty"`
	PrunedToolResults    int    `json:"pruned_tool_results,omitempty"`
	MessageCount         int    `json:"message_count,omitempty"`
	EstimatedInputTokens int    `json:"estimated_input_tokens,omitempty"`
	TokensBefore         int    `json:"tokens_before"`
	TokensAfter          int    `json:"tokens_after"`
	Compacted            bool   `json:"compacted"`
	DryRun               bool   `json:"dry_run"`
	HasActiveLLMSummary  bool   `json:"has_active_llm_summary,omitempty"`
}

type eventResponse struct {
	SessionID  string               `json:"session_id"`
	RunID      string               `json:"run_id"`
	Seq        int                  `json:"seq"`
	Timestamp  time.Time            `json:"timestamp"`
	Step       int                  `json:"step"`
	Type       loop.EventType       `json:"type"`
	Request    *provider.Request    `json:"request,omitempty"`
	Response   *provider.Response   `json:"response,omitempty"`
	ToolCall   *provider.ToolCall   `json:"tool_call,omitempty"`
	ToolResult *provider.ToolResult `json:"tool_result,omitempty"`
	Compaction *loop.CompactionInfo `json:"compaction,omitempty"`
	StopReason loop.StopReason      `json:"stop_reason,omitempty"`
	Error      string               `json:"error,omitempty"`
}

// --- Handlers ---

func (s *Server) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, healthResponse{
		Status:  "ok",
		Version: s.version,
	})
}

func (s *Server) handleCreateSession(w http.ResponseWriter, r *http.Request) {
	var req createSessionRequest
	if err := decodeJSONBody(r, &req, true); err != nil {
		s.writeServiceError(w, err)
		return
	}

	sess, err := s.service.CreateSession(r.Context(), service.CreateSessionRequest{
		ID:      req.ID,
		Title:   req.Title,
		WorkDir: req.WorkDir,
		Model:   req.Model,
	})
	if err != nil {
		s.writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, toSessionResponse(sess))
}

func (s *Server) handleListSessions(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()

	limit := defaultListSessionsLimit
	if q.Has("limit") {
		parsed, err := parseNonNegativeInt(q.Get("limit"), "limit")
		if err != nil {
			s.writeServiceError(w, err)
			return
		}
		limit = parsed
	}

	offset := 0
	if q.Has("offset") {
		parsed, err := parseNonNegativeInt(q.Get("offset"), "offset")
		if err != nil {
			s.writeServiceError(w, err)
			return
		}
		offset = parsed
	}

	sessions, err := s.service.ListSessions(r.Context(), store.ListOptions{
		Limit:   limit,
		Offset:  offset,
		WorkDir: q.Get("workdir"),
	})
	if err != nil {
		s.writeServiceError(w, err)
		return
	}

	out := make([]sessionResponse, len(sessions))
	for i, sess := range sessions {
		out[i] = toSessionResponse(sess)
	}
	writeJSON(w, http.StatusOK, listSessionsResponse{Sessions: out})
}

func (s *Server) handleGetSession(w http.ResponseWriter, r *http.Request) {
	detail, err := s.service.GetSession(r.Context(), r.PathValue("id"))
	if err != nil {
		s.writeServiceError(w, err)
		return
	}

	compactions := make([]compactionResponse, len(detail.Compactions))
	for i, c := range detail.Compactions {
		compactions[i] = toCompactionResponse(c)
	}
	runs := make([]runStatusResponse, len(detail.Runs))
	for i, run := range detail.Runs {
		runs[i] = toRunStatusResponse(run)
	}

	writeJSON(w, http.StatusOK, sessionDetailResponse{
		Session:      toSessionResponse(detail.Session),
		ActiveRunID:  detail.ActiveRunID,
		MessageCount: detail.MessageCount,
		Compactions:  compactions,
		Runs:         runs,
	})
}

func (s *Server) handleUpdateSession(w http.ResponseWriter, r *http.Request) {
	var req updateSessionRequest
	if err := decodeJSONBody(r, &req, false); err != nil {
		s.writeServiceError(w, err)
		return
	}

	sess, err := s.service.UpdateSession(r.Context(), r.PathValue("id"), store.SessionPatch{
		Title: req.Title,
		Model: req.Model,
	})
	if err != nil {
		s.writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, toSessionResponse(sess))
}

func (s *Server) handleDeleteSession(w http.ResponseWriter, r *http.Request) {
	if err := s.service.DeleteSession(r.Context(), r.PathValue("id")); err != nil {
		s.writeServiceError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleListMessages(w http.ResponseWriter, r *http.Request) {
	sessionID := r.PathValue("id")
	view := strings.TrimSpace(r.URL.Query().Get("view"))
	if view == "" {
		view = "raw"
	}

	switch view {
	case "raw":
		msgs, err := s.service.ListMessages(r.Context(), sessionID)
		if err != nil {
			s.writeServiceError(w, err)
			return
		}
		out := make([]storedMessageResponse, len(msgs))
		for i, m := range msgs {
			out[i] = toStoredMessageResponse(m)
		}
		writeJSON(w, http.StatusOK, rawMessagesResponse{
			View:     "raw",
			Messages: out,
		})
	case "active":
		activeCtx, err := s.service.LoadActiveContext(r.Context(), sessionID)
		if err != nil {
			s.writeServiceError(w, err)
			return
		}
		msgs := activeCtx.Messages
		if msgs == nil {
			msgs = []provider.Message{}
		}
		resp := activeMessagesResponse{
			View:     "active",
			Messages: msgs,
			RawCount: activeCtx.RawCount,
		}
		if activeCtx.Compaction != nil {
			c := toCompactionResponse(*activeCtx.Compaction)
			resp.Compaction = &c
		}
		writeJSON(w, http.StatusOK, resp)
	default:
		writeError(w, http.StatusBadRequest, errCodeInvalidInput, fmt.Sprintf("invalid view %q (must be raw or active)", view))
	}
}

func (s *Server) handleListRuns(w http.ResponseWriter, r *http.Request) {
	runs, err := s.service.ListRuns(r.Context(), r.PathValue("id"))
	if err != nil {
		s.writeServiceError(w, err)
		return
	}
	out := make([]runStatusResponse, len(runs))
	for i, run := range runs {
		out[i] = toRunStatusResponse(run)
	}
	writeJSON(w, http.StatusOK, listRunsResponse{Runs: out})
}

func (s *Server) handleStartRun(w http.ResponseWriter, r *http.Request) {
	var req startRunRequest
	if err := decodeJSONBody(r, &req, true); err != nil {
		s.writeServiceError(w, err)
		return
	}

	handle, err := s.service.StartRun(r.Context(), r.PathValue("id"), service.StartRunRequest{
		Prompt:        req.Prompt,
		Model:         req.Model,
		SystemPrompt:  req.SystemPrompt,
		MaxSteps:      req.MaxSteps,
		NoTools:       req.NoTools,
		NoAutoCompact: req.NoAutoCompact,
		ContextLimit:  req.ContextLimit,
	})
	if err != nil {
		s.writeServiceError(w, err)
		return
	}

	eventsURL := fmt.Sprintf(
		"/v1/sessions/%s/runs/%s/events",
		url.PathEscape(handle.SessionID),
		url.PathEscape(handle.RunID),
	)
	writeJSON(w, http.StatusAccepted, startRunResponse{
		SessionID: handle.SessionID,
		RunID:     handle.RunID,
		State:     service.RunStateRunning,
		EventsURL: eventsURL,
	})
}

func (s *Server) handleGetRun(w http.ResponseWriter, r *http.Request) {
	status, err := s.service.GetRun(r.Context(), r.PathValue("id"), r.PathValue("run_id"))
	if err != nil {
		s.writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, toRunStatusResponse(status))
}

func (s *Server) handleCancelRun(w http.ResponseWriter, r *http.Request) {
	status, err := s.service.CancelRun(r.Context(), r.PathValue("id"), r.PathValue("run_id"))
	if err != nil {
		s.writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, toRunStatusResponse(status))
}

func (s *Server) handleListCompactions(w http.ResponseWriter, r *http.Request) {
	comps, err := s.service.ListCompactions(r.Context(), r.PathValue("id"))
	if err != nil {
		s.writeServiceError(w, err)
		return
	}
	out := make([]compactionResponse, len(comps))
	for i, c := range comps {
		out[i] = toCompactionResponse(c)
	}
	writeJSON(w, http.StatusOK, listCompactionsResponse{Compactions: out})
}

func (s *Server) handleCompactSession(w http.ResponseWriter, r *http.Request) {
	var req compactRequest
	if err := decodeJSONBody(r, &req, true); err != nil {
		s.writeServiceError(w, err)
		return
	}

	res, err := s.service.CompactSession(r.Context(), r.PathValue("id"), service.CompactRequest{
		Strategy:     req.Strategy,
		KeepTurns:    req.KeepTurns,
		MaxToolBytes: req.MaxToolBytes,
		Model:        req.Model,
		DryRun:       req.DryRun,
	})
	if err != nil {
		s.writeServiceError(w, err)
		return
	}

	writeJSON(w, http.StatusOK, compactResponse{
		SessionID:            res.SessionID,
		CompactionID:         res.CompactionID,
		ParentCompactionID:   res.ParentCompactionID,
		Strategy:             res.Strategy,
		Model:                res.Model,
		ThroughMessageID:     res.ThroughMessageID,
		PrunedToolResults:    res.PrunedToolResults,
		MessageCount:         res.MessageCount,
		EstimatedInputTokens: res.EstimatedInputTokens,
		TokensBefore:         res.TokensBefore,
		TokensAfter:          res.TokensAfter,
		Compacted:            res.Compacted,
		DryRun:               res.DryRun,
		HasActiveLLMSummary:  res.HasActiveLLMSummary,
	})
}

type exportResponseWriter struct {
	w       http.ResponseWriter
	started bool
}

func (e *exportResponseWriter) Write(p []byte) (int, error) {
	if !e.started {
		e.started = true
		e.w.Header().Set("Content-Type", "application/x-ndjson")
		e.w.WriteHeader(http.StatusOK)
	}
	return e.w.Write(p)
}

func (s *Server) handleExportSession(w http.ResponseWriter, r *http.Request) {
	ew := &exportResponseWriter{w: w}
	if err := s.service.ExportJSONL(r.Context(), r.PathValue("id"), ew); err != nil {
		if !ew.started {
			s.writeServiceError(w, err)
			return
		}
		s.logger.Error("export stream interrupted", "session_id", r.PathValue("id"), "error", err)
		return
	}
	if !ew.started {
		w.Header().Set("Content-Type", "application/x-ndjson")
		w.WriteHeader(http.StatusOK)
	}
}

func (s *Server) handleImportSession(w http.ResponseWriter, r *http.Request) {
	sessionID := strings.TrimSpace(r.URL.Query().Get("id"))
	if sessionID == "" {
		writeError(w, http.StatusBadRequest, errCodeInvalidInput, `query parameter "id" is required`)
		return
	}

	sess, err := s.service.ImportJSONL(r.Context(), sessionID, r.Body)
	if err != nil {
		s.writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, toSessionResponse(sess))
}

// --- Decoding & Conversion Helpers ---

func decodeJSONBody(r *http.Request, dst any, allowEmpty bool) error {
	if r.Body == nil {
		if allowEmpty {
			return nil
		}
		return fmt.Errorf("%w: request body must not be empty", service.ErrInvalidInput)
	}

	data, err := io.ReadAll(r.Body)
	if err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			return err
		}
		return fmt.Errorf("%w: read request body: %v", service.ErrInvalidInput, err)
	}

	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		if allowEmpty {
			return nil
		}
		return fmt.Errorf("%w: request body must not be empty", service.ErrInvalidInput)
	}
	if trimmed[0] != '{' {
		return fmt.Errorf("%w: request body must be a JSON object", service.ErrInvalidInput)
	}

	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("%w: invalid JSON body: %v", service.ErrInvalidInput, err)
	}

	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return fmt.Errorf("%w: request body must contain a single JSON object", service.ErrInvalidInput)
	}
	return nil
}

func parseNonNegativeInt(raw, field string) (int, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0, fmt.Errorf("%w: %s must be a non-negative integer", service.ErrInvalidInput, field)
	}
	val, err := strconv.Atoi(trimmed)
	if err != nil || val < 0 {
		return 0, fmt.Errorf("%w: %s must be a non-negative integer, got %q", service.ErrInvalidInput, field, raw)
	}
	return val, nil
}

func toSessionResponse(sess store.Session) sessionResponse {
	return sessionResponse{
		ID:        sess.ID,
		Title:     sess.Title,
		WorkDir:   sess.WorkDir,
		Model:     sess.Model,
		CreatedAt: sess.CreatedAt,
		UpdatedAt: sess.UpdatedAt,
		RunCount:  sess.RunCount,
	}
}

func toRunStatusResponse(st service.RunStatus) runStatusResponse {
	return runStatusResponse{
		ID:           st.Run.ID,
		SessionID:    st.Run.SessionID,
		State:        st.State,
		Model:        st.Run.Model,
		SystemPrompt: st.Run.SystemPrompt,
		Tools:        st.Run.Tools,
		Temperature:  st.Run.Temperature,
		MaxTokens:    st.Run.MaxTokens,
		StopReason:   st.Run.StopReason,
		Error:        st.Run.Error,
		Steps:        st.Run.Steps,
		Usage:        st.Run.Usage,
		StartedAt:    st.Run.StartedAt,
		FinishedAt:   st.Run.FinishedAt,
	}
}

func toCompactionResponse(c store.Compaction) compactionResponse {
	return compactionResponse{
		ID:                 c.ID,
		SessionID:          c.SessionID,
		ParentCompactionID: c.ParentCompactionID,
		ThroughMessageID:   c.ThroughMessageID,
		Strategy:           c.Strategy,
		SummaryText:        c.SummaryText,
		Model:              c.Model,
		MetadataJSON:       c.MetadataJSON,
		TokensBefore:       c.TokensBefore,
		TokensAfter:        c.TokensAfter,
		CreatedAt:          c.CreatedAt,
	}
}

func toStoredMessageResponse(m store.StoredMessage) storedMessageResponse {
	return storedMessageResponse{
		ID:        m.ID,
		RunID:     m.RunID,
		ParentID:  m.ParentID,
		Seq:       m.Seq,
		Message:   m.Message,
		CreatedAt: m.CreatedAt,
	}
}

func toEventResponse(rec store.EventRecord) eventResponse {
	return eventResponse{
		SessionID:  rec.SessionID,
		RunID:      rec.RunID,
		Seq:        rec.Seq,
		Timestamp:  rec.Timestamp,
		Step:       rec.Step,
		Type:       rec.Type,
		Request:    rec.Request,
		Response:   rec.Response,
		ToolCall:   rec.ToolCall,
		ToolResult: rec.ToolResult,
		Compaction: rec.Compaction,
		StopReason: rec.StopReason,
		Error:      rec.Error,
	}
}
