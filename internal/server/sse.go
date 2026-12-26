package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/WillYii/nano-harness/internal/loop"
	"github.com/WillYii/nano-harness/internal/service"
)

func (s *Server) handleRunEvents(w http.ResponseWriter, r *http.Request) {
	sessionID := r.PathValue("id")
	runID := strings.TrimSpace(r.PathValue("run_id"))
	if runID == "" {
		writeError(w, http.StatusBadRequest, errCodeInvalidInput, "run ID must not be empty")
		return
	}

	wantJSON, err := resolveEventsFormat(r)
	if err != nil {
		s.writeServiceError(w, err)
		return
	}

	afterSeq, err := resolveAfterSeq(r)
	if err != nil {
		s.writeServiceError(w, err)
		return
	}

	if wantJSON {
		records, err := s.service.ListEvents(r.Context(), sessionID, runID, afterSeq)
		if err != nil {
			s.writeServiceError(w, err)
			return
		}
		out := make([]eventResponse, len(records))
		for i, rec := range records {
			out[i] = toEventResponse(rec)
		}
		writeJSON(w, http.StatusOK, out)
		return
	}

	sub, err := s.service.SubscribeRun(r.Context(), sessionID, runID, afterSeq)
	if err != nil {
		s.writeServiceError(w, err)
		return
	}
	defer sub.Close()

	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("Connection", "keep-alive")
	h.Set("X-Accel-Buffering", "no")

	rc := http.NewResponseController(w)
	if err := rc.SetWriteDeadline(time.Time{}); err != nil && !errors.Is(err, http.ErrNotSupported) {
		s.logger.Warn("failed to clear SSE write deadline", "error", err)
	}

	w.WriteHeader(http.StatusOK)
	if err := rc.Flush(); err != nil && !errors.Is(err, http.ErrNotSupported) {
		return
	}

	ticker := time.NewTicker(s.keepAliveInterval)
	defer ticker.Stop()

	eventsCh := sub.Events()
	for {
		select {
		case <-r.Context().Done():
			return
		case rec, ok := <-eventsCh:
			if !ok {
				if errors.Is(sub.Err(), service.ErrSlowConsumer) {
					_ = writeSSESlowConsumerError(w, rc)
				}
				return
			}
			if err := writeSSEEvent(w, rc, toEventResponse(rec)); err != nil {
				return
			}
			ticker.Reset(s.keepAliveInterval)
			if rec.Type == loop.EventRunCompleted {
				return
			}
		case <-ticker.C:
			if _, err := io.WriteString(w, ": keepalive\n\n"); err != nil {
				return
			}
			if err := rc.Flush(); err != nil && !errors.Is(err, http.ErrNotSupported) {
				return
			}
		}
	}
}

func resolveEventsFormat(r *http.Request) (bool, error) {
	q := r.URL.Query()
	if q.Has("format") {
		format := strings.ToLower(strings.TrimSpace(q.Get("format")))
		switch format {
		case "", "sse":
			return false, nil
		case "json":
			return true, nil
		default:
			return false, fmt.Errorf("%w: invalid format %q (must be sse or json)", service.ErrInvalidInput, q.Get("format"))
		}
	}

	var wantsJSON, wantsSSE bool
	for _, header := range r.Header.Values("Accept") {
		for _, part := range strings.Split(header, ",") {
			mediaType, _, _ := strings.Cut(part, ";")
			switch strings.ToLower(strings.TrimSpace(mediaType)) {
			case "application/json":
				wantsJSON = true
			case "text/event-stream":
				wantsSSE = true
			}
		}
	}
	return wantsJSON && !wantsSSE, nil
}

func resolveAfterSeq(r *http.Request) (int, error) {
	q := r.URL.Query()
	if q.Has("after_seq") {
		return parseNonNegativeInt(q.Get("after_seq"), "after_seq")
	}
	if lastID := strings.TrimSpace(r.Header.Get("Last-Event-ID")); lastID != "" {
		return parseNonNegativeInt(lastID, "Last-Event-ID")
	}
	return 0, nil
}

var sseFieldSanitizer = strings.NewReplacer("\r", "", "\n", "")

func writeSSEEvent(w io.Writer, rc *http.ResponseController, ev eventResponse) error {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(ev); err != nil {
		return err
	}
	payload := bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
	eventName := sseFieldSanitizer.Replace(string(ev.Type))

	if _, err := fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", ev.Seq, eventName, payload); err != nil {
		return err
	}
	if err := rc.Flush(); err != nil && !errors.Is(err, http.ErrNotSupported) {
		return err
	}
	return nil
}

func writeSSESlowConsumerError(w io.Writer, rc *http.ResponseController) error {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(errorBody{
		Code:    errCodeSlowConsumer,
		Message: "event stream fell behind; reconnect with Last-Event-ID",
	}); err != nil {
		return err
	}
	payload := bytes.TrimSuffix(buf.Bytes(), []byte("\n"))

	if _, err := fmt.Fprintf(w, "event: error\ndata: %s\n\n", payload); err != nil {
		return err
	}
	if err := rc.Flush(); err != nil && !errors.Is(err, http.ErrNotSupported) {
		return err
	}
	return nil
}
