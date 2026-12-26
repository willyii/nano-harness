package service

import (
	"errors"
	"fmt"

	"github.com/WillYii/nano-harness/internal/store"
)

var (
	// ErrInvalidInput indicates a caller-supplied argument failed validation.
	ErrInvalidInput = errors.New("service: invalid input")
	// ErrSessionNotFound indicates the requested session does not exist.
	ErrSessionNotFound = errors.New("service: session not found")
	// ErrSessionExists indicates a session with the requested ID already exists.
	ErrSessionExists = errors.New("service: session already exists")
	// ErrSessionBusy indicates another mutating operation or run is already active for the session.
	ErrSessionBusy = errors.New("service: session is busy")
	// ErrRunNotFound indicates the requested run does not exist for the session.
	ErrRunNotFound = errors.New("service: run not found")
	// ErrWorkDirNotAllowed indicates the resolved session working directory is outside AllowedWorkDirs.
	ErrWorkDirNotAllowed = errors.New("service: workdir is not allowed")
	// ErrServiceClosed indicates the service is shutting down or already closed.
	ErrServiceClosed = errors.New("service: service is closed")
	// ErrProviderNotConfigured indicates no model provider factory is configured.
	ErrProviderNotConfigured = errors.New("service: provider is not configured")
	// ErrSlowConsumer indicates a live event subscriber fell behind and was disconnected.
	ErrSlowConsumer = errors.New("service: slow event consumer")
)

func mapStoreErr(err error) error {
	if err == nil {
		return nil
	}
	switch {
	case errors.Is(err, ErrSessionNotFound),
		errors.Is(err, ErrSessionExists),
		errors.Is(err, ErrRunNotFound):
		return err
	case errors.Is(err, store.ErrSessionNotFound):
		return fmt.Errorf("%w: %w", ErrSessionNotFound, err)
	case errors.Is(err, store.ErrSessionExists):
		return fmt.Errorf("%w: %w", ErrSessionExists, err)
	case errors.Is(err, store.ErrRunNotFound):
		return fmt.Errorf("%w: %w", ErrRunNotFound, err)
	default:
		return err
	}
}
