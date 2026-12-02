package llm

import (
	"context"
	"errors"
)

// ErrNoModel means no usable model is configured yet.
var ErrNoModel = errors.New("no model configured")

// ModelInfo describes a model a provider offers.
type ModelInfo struct {
	ID            string // provider-local id, e.g. "claude-opus-5-5"
	Name          string // display name when the provider gives one
	OwnedBy       string
	ContextWindow int
}

// ModelLister is implemented by providers that can enumerate their models.
type ModelLister interface {
	ListModels(ctx context.Context) ([]ModelInfo, error)
}
