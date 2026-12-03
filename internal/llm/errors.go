package llm

import (
	"context"
	"errors"
	"fmt"
	"net"
	"time"
)

// ErrorKind classifies provider failures so the router can decide whether to
// retry, fall back to another model, or give up.
type ErrorKind string

const (
	ErrRateLimit      ErrorKind = "rate_limit"
	ErrOverloaded     ErrorKind = "overloaded"
	ErrServer         ErrorKind = "server"
	ErrNetwork        ErrorKind = "network"
	ErrTimeout        ErrorKind = "timeout"
	ErrAuth           ErrorKind = "auth"
	ErrInvalidRequest ErrorKind = "invalid_request"
	ErrContextLength  ErrorKind = "context_length"
	ErrNotFound       ErrorKind = "not_found"
	ErrRefusal        ErrorKind = "refusal"
	ErrUnknown        ErrorKind = "unknown"
)

// Error is a classified provider error.
type Error struct {
	Kind       ErrorKind
	Provider   string
	Model      string
	Status     int
	RetryAfter time.Duration
	Err        error
}

func (e *Error) Error() string {
	msg := "<nil>"
	if e.Err != nil {
		msg = e.Err.Error()
	}
	return fmt.Sprintf("%s/%s: %s (status %d): %s", e.Provider, e.Model, e.Kind, e.Status, msg)
}

func (e *Error) Unwrap() error { return e.Err }

// Retryable reports whether the same call may succeed if repeated.
func (e *Error) Retryable() bool {
	switch e.Kind {
	case ErrRateLimit, ErrOverloaded, ErrServer, ErrNetwork, ErrTimeout:
		return true
	}
	return false
}

// Fallbackable reports whether trying a different model/provider makes sense.
func (e *Error) Fallbackable() bool {
	switch e.Kind {
	case ErrInvalidRequest:
		return false // our request is wrong; another model will likely reject it too
	}
	return true
}

// ClassifyStatus maps an HTTP status to an ErrorKind.
func ClassifyStatus(status int) ErrorKind {
	switch {
	case status == 401 || status == 403:
		return ErrAuth
	case status == 404:
		return ErrNotFound
	case status == 408:
		return ErrTimeout
	case status == 413:
		return ErrContextLength
	case status == 429:
		return ErrRateLimit
	case status == 529 || status == 503:
		return ErrOverloaded
	case status >= 500:
		return ErrServer
	case status >= 400:
		return ErrInvalidRequest
	}
	return ErrUnknown
}

// AsError extracts a *Error, wrapping unclassified errors (network failures,
// timeouts) so callers always get a classification.
func AsError(err error, provider, model string) *Error {
	if err == nil {
		return nil
	}
	if e, ok := errors.AsType[*Error](err); ok {
		return e
	}
	kind := ErrUnknown
	var netErr net.Error
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		kind = ErrTimeout
	case errors.As(err, &netErr):
		kind = ErrNetwork
		if netErr.Timeout() {
			kind = ErrTimeout
		}
	}
	return &Error{Kind: kind, Provider: provider, Model: model, Err: err}
}
