// Package channel defines the contract between the gateway and messaging
// platforms. An adapter turns platform events into Inbound messages and sends
// text back; optional interfaces add typing indicators, live message edits
// (for streaming replies) and raw delta output.
package channel

import (
	"context"
	"errors"

	"github.com/chewe-ai/chewe/internal/tools"
)

// ErrClosed is returned by Start when the channel ended for good (e.g. the
// terminal's input closed) and must not be reconnected.
var ErrClosed = errors.New("channel closed")

// Inbound is a message received from a platform.
type Inbound struct {
	Channel     string // adapter name: "slack", "discord", "cli"
	ChatID      string // DM or channel id
	ThreadID    string // platform thread id, if the message is in a thread
	MessageID   string
	UserID      string
	UserName    string
	Text        string
	Attachments []Attachment
	IsDM        bool
	Mentioned   bool // the bot was explicitly mentioned (always true in DMs)
	// Interrupt asks to stop the reply in progress and answer this message
	// now, instead of after the current reply ("send now").
	Interrupt bool
}

// Target addresses an outbound message.
type Target struct {
	Channel  string
	ChatID   string
	ThreadID string
	ReplyTo  string // message id to reply to, where supported
}

// TargetOf returns where a reply to in should go.
func TargetOf(in Inbound) Target {
	return Target{Channel: in.Channel, ChatID: in.ChatID, ThreadID: in.ThreadID, ReplyTo: in.MessageID}
}

// Reaction is an emoji reaction on one of the bot's messages.
type Reaction struct {
	Channel   string
	ChatID    string
	MessageID string
	UserID    string
	Emoji     string
}

// Handler receives events from adapters.
type Handler interface {
	OnMessage(ctx context.Context, in Inbound)
	OnReaction(ctx context.Context, r Reaction)
}

// Channel is a messaging platform adapter.
type Channel interface {
	Name() string
	// Start connects and delivers events to h until ctx ends or the connection fails.
	Start(ctx context.Context, h Handler) error
	// Send posts text and returns the platform message id.
	Send(ctx context.Context, to Target, text string) (string, error)
	// MaxMessageLen is the platform's per-message character limit.
	MaxMessageLen() int
}

// Typer shows a typing indicator.
type Typer interface {
	Typing(ctx context.Context, to Target) error
}

// Editor edits a previously sent message (used to stream replies live).
type Editor interface {
	Edit(ctx context.Context, to Target, messageID, text string) error
}

// DeltaWriter receives raw streamed text (terminal-style output).
type DeltaWriter interface {
	WriteDelta(to Target, text string)
	EndStream(to Target)
}

// Activity receives fine-grained progress for rich local interfaces.
type Activity interface {
	// Thinking receives streamed reasoning text, when the model exposes it.
	Thinking(to Target, text string)
	// Reset discards partial output: the call is being retried.
	Reset(to Target)
	ToolStarted(to Target, name string)
	ToolFinished(to Target, name string, err error)
	// Stopped ends a reply that was cut short (stop or "send now"); the
	// text streamed so far stays as it is.
	Stopped(to Target)
}

// Asker is implemented by channels that can put a question to the owner
// in their own way (the terminal opens a dialog). Others get the question
// as a message and the owner's next message as the answer.
type Asker interface {
	Ask(ctx context.Context, to Target, q tools.Question) (string, error)
}
