package tools

import (
	"context"
	"encoding/json"
	"errors"
)

// Question is something the assistant asks the owner mid-turn: a question
// of its own (ask_user) or a request to approve a tool call.
type Question struct {
	Text    string
	Detail  string   // extra context shown under the question (e.g. the command)
	Options []Option // choices; the owner may also type their own answer
	// Approval marks a permission prompt (rendered as such by interfaces).
	Approval bool
}

// Option is one choice.
type Option struct {
	Label       string
	Description string
}

// ErrNoAnswer means nobody answered: the question was dismissed, timed out
// or the turn was stopped.
var ErrNoAnswer = errors.New("the owner didn't answer")

// Asker reaches the owner while a turn runs. Ask blocks until they answer
// and returns the chosen option's label or the text they typed.
type Asker interface {
	Ask(ctx context.Context, q Question) (string, error)
}

type askerKey struct{}

// WithAsker attaches the turn's asker to a context.
func WithAsker(ctx context.Context, a Asker) context.Context {
	if a == nil {
		return ctx
	}
	return context.WithValue(ctx, askerKey{}, a)
}

// AskerFrom returns the turn's asker, or nil when nobody can be asked
// (scheduled tasks, heartbeats, messages from people other than the owner).
func AskerFrom(ctx context.Context) Asker {
	a, _ := ctx.Value(askerKey{}).(Asker)
	return a
}

// Untimed tools wait on a person, so the per-call timeout doesn't apply
// (they bound their own wait).
type Untimed interface{ Untimed() }

// Effect says what running a tool can change, for permission decisions.
type Effect int

const (
	// EffectRead only looks things up.
	EffectRead Effect = iota
	// EffectSelf changes the assistant's own state: memory, profile,
	// schedules, messages to the owner.
	EffectSelf
	// EffectWrite writes files in the workspace.
	EffectWrite
	// EffectExec runs programs on the host.
	EffectExec
	// EffectExternal acts in the world: plugin tools, other services.
	EffectExternal
)

func (e Effect) String() string {
	return [...]string{"read", "self", "write", "exec", "external"}[e]
}

// Effecter is implemented by tools that know their own effect (plugin MCP
// tools use the server's readOnlyHint).
type Effecter interface{ Effect() Effect }

// Approval is a tool call waiting for permission.
type Approval struct {
	Tool   Tool
	Args   json.RawMessage
	Caller Caller
	// Asker reaches the owner; nil when the turn isn't interactive.
	Asker Asker
	// Recent is what the owner said lately (newest last): the intent an
	// automatic decision is checked against. Tool output is never included.
	Recent []string
}

// Gate decides whether a tool call may run. A non-nil error is the reason
// it may not, returned to the model as the call's result.
type Gate interface {
	Check(ctx context.Context, a Approval) error
}
