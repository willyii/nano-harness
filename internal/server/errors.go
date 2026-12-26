package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/WillYii/nano-harness/internal/provider"
	"github.com/WillYii/nano-harness/internal/service"
)

const (
	errCodeInvalidInput       = "invalid_input"
	errCodeUnauthorized       = "unauthorized"
	errCodeWorkDirNotAllowed  = "workdir_not_allowed"
	errCodeSessionNotFound    = "session_not_found"
	errCodeRunNotFound        = "run_not_found"
	errCodeSessionExists      = "session_exists"
	errCodeSessionBusy        = "session_busy"
	errCodePayloadTooLarge    = "payload_too_large"
	errCodeServiceUnavailable = "service_unavailable"
	errCodeInternal           = "internal_error"
	errCodeSlowConsumer       = "slow_consumer"
)

type errorEnvelope struct {
	Error errorBody `json:"error"`
}

type errorBody struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(payload); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":{"code":"internal_error","message":"failed to encode response"}}` + "\n"))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(buf.Bytes())
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, errorEnvelope{
		Error: errorBody{
			Code:    code,
			Message: message,
		},
	})
}

func (s *Server) writeServiceError(w http.ResponseWriter, err error) {
	if err == nil {
		return
	}

	var maxBytesErr *http.MaxBytesError
	if errors.As(err, &maxBytesErr) {
		writeError(w, http.StatusRequestEntityTooLarge, errCodePayloadTooLarge, "request body exceeds maximum allowed size")
		return
	}

	switch {
	case errors.Is(err, service.ErrInvalidInput):
		writeError(w, http.StatusBadRequest, errCodeInvalidInput, err.Error())
	case errors.Is(err, service.ErrWorkDirNotAllowed):
		writeError(w, http.StatusForbidden, errCodeWorkDirNotAllowed, err.Error())
	case errors.Is(err, service.ErrSessionNotFound):
		writeError(w, http.StatusNotFound, errCodeSessionNotFound, err.Error())
	case errors.Is(err, service.ErrRunNotFound):
		writeError(w, http.StatusNotFound, errCodeRunNotFound, err.Error())
	case errors.Is(err, service.ErrSessionExists):
		writeError(w, http.StatusConflict, errCodeSessionExists, err.Error())
	case errors.Is(err, service.ErrSessionBusy):
		writeError(w, http.StatusConflict, errCodeSessionBusy, err.Error())
	case errors.Is(err, service.ErrServiceClosed),
		errors.Is(err, service.ErrProviderNotConfigured),
		errors.Is(err, provider.ErrMissingAPIKey):
		writeError(w, http.StatusServiceUnavailable, errCodeServiceUnavailable, err.Error())
	default:
		s.logger.Error("unhandled server error", "error", err)
		writeError(w, http.StatusInternalServerError, errCodeInternal, "internal server error")
	}
}
