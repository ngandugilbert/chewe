// Package tools defines what a tool is, how tools are registered, and the
// policy deciding which tools a given caller may use.
package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"sync"

	"github.com/chewe-ai/chewe/internal/llm"
)

// Risk grades what a tool can affect.
type Risk int

const (
	// RiskSafe tools only read or compute (time, search, web fetch).
	RiskSafe Risk = iota
	// RiskOwner tools change the assistant's own state (memory, schedules) and
	// are reserved for the owner.
	RiskOwner
	// RiskDangerous tools touch the host (shell, file writes). Owner-only and
	// disabled unless explicitly enabled in config.
	RiskDangerous
)

// Caller describes who triggered the turn a tool runs in.
type Caller struct {
	SessionID string
	Channel   string
	ChatID    string
	ThreadID  string
	UserID    string
	IsOwner   bool
}

// Call is one invocation.
type Call struct {
	Args   json.RawMessage
	Caller Caller
}

// Tool is something the model can invoke.
type Tool interface {
	Spec() llm.ToolSpec
	Risk() Risk
	Run(ctx context.Context, call Call) (string, error)
}

// funcTool adapts a typed function into a Tool.
type funcTool[T any] struct {
	spec llm.ToolSpec
	risk Risk
	fn   func(context.Context, Caller, T) (string, error)
}

// New creates a tool whose JSON arguments decode into T. Unknown fields are
// rejected so malformed calls fail loudly and the model can correct itself.
func New[T any](name, description string, schema string, risk Risk, fn func(context.Context, Caller, T) (string, error)) Tool {
	if !json.Valid([]byte(schema)) {
		panic(fmt.Sprintf("tool %s: invalid schema JSON", name))
	}
	return &funcTool[T]{spec: llm.ToolSpec{Name: name, Description: description, Schema: json.RawMessage(schema)}, risk: risk, fn: fn}
}

func (t *funcTool[T]) Spec() llm.ToolSpec { return t.spec }
func (t *funcTool[T]) Risk() Risk         { return t.risk }

func (t *funcTool[T]) Run(ctx context.Context, call Call) (string, error) {
	var args T
	raw := call.Args
	if len(bytes.TrimSpace(raw)) == 0 {
		raw = json.RawMessage("{}")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&args); err != nil {
		return "", fmt.Errorf("invalid arguments for %s: %w", t.spec.Name, err)
	}
	return t.fn(ctx, call.Caller, args)
}

// Policy decides tool availability.
type Policy struct {
	// Disabled tool names are never offered.
	Disabled []string
	// AllowDangerous enables RiskDangerous tools for the owner.
	AllowDangerous bool
}

// Registry holds the available tools.
type Registry struct {
	mu     sync.RWMutex
	tools  map[string]Tool
	policy Policy
}

// NewRegistry creates an empty registry.
func NewRegistry(policy Policy) *Registry {
	return &Registry{tools: map[string]Tool{}, policy: policy}
}

// Register adds tools, replacing any with the same name.
func (r *Registry) Register(ts ...Tool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, t := range ts {
		r.tools[t.Spec().Name] = t
	}
}

// Unregister removes tools by name (those a plugin added, when it is
// turned off). Unknown names are ignored.
func (r *Registry) Unregister(names ...string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, n := range names {
		delete(r.tools, n)
	}
}

// Has reports whether a tool with this name is registered.
func (r *Registry) Has(name string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	_, ok := r.tools[name]
	return ok
}

// Allowed reports whether caller may use t.
func (r *Registry) Allowed(t Tool, caller Caller) bool {
	if slices.Contains(r.policy.Disabled, t.Spec().Name) {
		return false
	}
	switch t.Risk() {
	case RiskOwner:
		return caller.IsOwner
	case RiskDangerous:
		return caller.IsOwner && r.policy.AllowDangerous
	}
	return true
}

// SpecsFor returns the specs of tools caller may use, sorted by name so the
// tool list (and therefore the prompt-cache prefix) is deterministic.
func (r *Registry) SpecsFor(caller Caller) []llm.ToolSpec {
	r.mu.RLock()
	defer r.mu.RUnlock()
	var out []llm.ToolSpec
	for _, t := range r.tools {
		if r.Allowed(t, caller) {
			out = append(out, t.Spec())
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// Get returns a tool by name if caller may use it.
func (r *Registry) Get(name string, caller Caller) (Tool, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	t, ok := r.tools[name]
	if !ok || !r.Allowed(t, caller) {
		return nil, false
	}
	return t, true
}
