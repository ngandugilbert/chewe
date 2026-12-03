// Package tui is the full-screen terminal interface for `chewe chat`: a
// banner, a scrolling transcript with rendered markdown, live reasoning and
// tool activity, and a multi-line input box. It is a channel like Slack or
// Discord, registered as "cli" so it shares the terminal owner's session.
package tui

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"

	tea "charm.land/bubbletea/v2"

	"github.com/chewe-ai/chewe/internal/channel"
	"github.com/chewe-ai/chewe/internal/channel/cli"
)

// Info is shown in the banner and footer.
type Info struct {
	Name      string
	Version   string
	Model     string
	Memory    string
	Workspace string
	// Theme is the saved theme setting: a theme id, or "auto"/"" to follow
	// the terminal background.
	Theme string
	// CheckUpdate looks for a newer release (force skips the daily cache).
	// nil turns update notices and /update off.
	CheckUpdate func(ctx context.Context, force bool) (UpdateStatus, error)
}

// UpdateStatus is the result of an update check.
type UpdateStatus struct {
	Current   string // the running version
	Latest    string // the newest release on this version's track ("" if none)
	Available bool   // Latest is newer than Current
	Notice    string // what to tell the owner when Available: the version and the command to run
}

// Adapter implements channel.Channel, DeltaWriter and Activity.
type Adapter struct {
	info    Info
	ctl     Control
	program atomic.Pointer[tea.Program]
	closed  atomic.Bool
}

// New creates the interface.
func New(info Info) *Adapter {
	if info.Name == "" {
		info.Name = "Chewe"
	}
	return &Adapter{info: info}
}

// SetControl enables the setup commands (/login, /model, /connect…).
// Call it before Start.
func (a *Adapter) SetControl(c Control) { a.ctl = c }

// Name implements channel.Channel. The TUI is the terminal channel.
func (a *Adapter) Name() string { return "cli" }

// MaxMessageLen implements channel.Channel.
func (a *Adapter) MaxMessageLen() int { return 1 << 20 }

// Start runs the interface until the user quits or ctx ends.
func (a *Adapter) Start(ctx context.Context, h channel.Handler) error {
	var n atomic.Int64
	submit := func(text string, files []string, interrupt bool) {
		in := channel.Inbound{Interrupt: interrupt,
			Channel: "cli", ChatID: "terminal", MessageID: fmt.Sprint(n.Add(1)),
			UserID: cli.UserID, UserName: "you", Text: text, IsDM: true, Mentioned: true,
		}
		for _, f := range files {
			if att, err := channel.LocalFile(f); err == nil {
				in.Attachments = append(in.Attachments, att)
			} else {
				in.Text += "\n[attachment " + f + " could not be read: " + err.Error() + "]"
			}
		}
		h.OnMessage(ctx, in)
	}
	p := tea.NewProgram(newModel(ctx, a.info, a.ctl, submit), tea.WithContext(ctx))
	a.program.Store(p)
	_, err := p.Run()
	a.closed.Store(true)
	if ctx.Err() != nil {
		return nil
	}
	if err != nil && !errors.Is(err, tea.ErrProgramKilled) {
		return err
	}
	// The user quit: cancel any reply still being written, then close.
	submit("!stop", nil, false)
	return channel.ErrClosed
}

func (a *Adapter) send(msg tea.Msg) {
	if a.closed.Load() {
		return
	}
	if p := a.program.Load(); p != nil {
		p.Send(msg)
	}
}

// Send implements channel.Channel.
func (a *Adapter) Send(_ context.Context, _ channel.Target, text string) (string, error) {
	a.send(replyMsg(text))
	return "", nil
}

// WriteDelta implements channel.DeltaWriter.
func (a *Adapter) WriteDelta(_ channel.Target, text string) { a.send(deltaMsg(text)) }

// EndStream implements channel.DeltaWriter.
func (a *Adapter) EndStream(channel.Target) {}

// Thinking implements channel.Activity.
func (a *Adapter) Thinking(_ channel.Target, text string) { a.send(thinkingMsg(text)) }

// Reset implements channel.Activity.
func (a *Adapter) Reset(channel.Target) { a.send(resetMsg{}) }

// SendFile implements channel.FileSender: the file is already on this
// machine, so the interface shows it with its path.
func (a *Adapter) SendFile(_ context.Context, _ channel.Target, f channel.OutFile, caption string) error {
	a.send(fileMsg{file: f, caption: caption})
	return nil
}

// Stopped implements channel.Activity.
func (a *Adapter) Stopped(channel.Target) { a.send(stoppedMsg{}) }

// ToolStarted implements channel.Activity.
func (a *Adapter) ToolStarted(_ channel.Target, name string) { a.send(toolStartMsg(name)) }

// ToolFinished implements channel.Activity.
func (a *Adapter) ToolFinished(_ channel.Target, name string, err error) {
	a.send(toolEndMsg{name: name, err: err})
}

// Done is called by the gateway when a submitted message has been handled.
func (a *Adapter) Done() { a.send(doneMsg{}) }
