// Package cli is a terminal channel for local use and development. The
// person at the terminal is treated as the owner.
package cli

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/chewe-ai/chewe/internal/channel"
)

// UserID is the identity used for the terminal user.
const UserID = "local"

// Adapter implements channel.Channel and channel.DeltaWriter on stdin/stdout.
type Adapter struct {
	in  io.Reader
	out io.Writer

	mu        sync.Mutex
	streaming bool
	noticed   bool          // a notice line was printed since the last delta
	idle      chan struct{} // signalled when a reply finishes, to redraw the prompt
}

// New creates a terminal adapter.
func New() *Adapter {
	return &Adapter{in: os.Stdin, out: os.Stdout, idle: make(chan struct{}, 1)}
}

// Name implements channel.Channel.
func (a *Adapter) Name() string { return "cli" }

// MaxMessageLen implements channel.Channel.
func (a *Adapter) MaxMessageLen() int { return 1 << 20 }

// Start implements channel.Channel.
func (a *Adapter) Start(ctx context.Context, h channel.Handler) error {
	fmt.Fprintln(a.out, "Type a message (or !help). Ctrl+C to quit.")
	lines := make(chan string)
	go func() {
		sc := bufio.NewScanner(a.in)
		sc.Buffer(make([]byte, 64<<10), 1<<20)
		for sc.Scan() {
			lines <- sc.Text()
		}
		if err := sc.Err(); err != nil {
			fmt.Fprintln(a.out, "input error:", err)
		}
		close(lines)
	}()
	n := 0
	var pending []channel.Attachment
	for {
		fmt.Fprint(a.out, "\n> ")
		select {
		case <-ctx.Done():
			return nil
		case line, ok := <-lines:
			if !ok {
				fmt.Fprintln(a.out)
				return channel.ErrClosed
			}
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			// "/attach <path>" adds a file to the next message.
			if rest, ok := strings.CutPrefix(line, "/attach "); ok {
				path := strings.Trim(strings.TrimSpace(rest), `"'`)
				att, err := channel.LocalFile(path)
				if err != nil {
					fmt.Fprintf(a.out, "  · can't attach: %v", err)
					continue
				}
				pending = append(pending, att)
				fmt.Fprintf(a.out, "  · attached %s; it goes with your next message", att.Name)
				continue
			}
			n++
			// Drop stale "done" signals (a reply can signal twice) so we
			// wait for *this* message's reply before reading the next line.
			select {
			case <-a.idle:
			default:
			}
			h.OnMessage(ctx, channel.Inbound{
				Channel: "cli", ChatID: "terminal", MessageID: fmt.Sprint(n),
				UserID: UserID, UserName: "you", Text: line, IsDM: true, Mentioned: true,
				Attachments: pending,
			})
			pending = nil
			// Wait for the reply before prompting again (with a ceiling, so
			// commands that don't reply never block input).
			select {
			case <-a.idle:
			case <-time.After(10 * time.Minute):
			case <-ctx.Done():
				return nil
			}
		}
	}
}

// Send implements channel.Channel.
func (a *Adapter) Send(_ context.Context, _ channel.Target, text string) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.streaming {
		fmt.Fprintf(a.out, "\n%s\n", text)
	}
	a.streaming = false
	a.signal()
	return "", nil
}

// WriteDelta implements channel.DeltaWriter.
func (a *Adapter) WriteDelta(_ channel.Target, text string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.streaming || a.noticed {
		fmt.Fprint(a.out, "\n")
		a.streaming, a.noticed = true, false
	}
	fmt.Fprint(a.out, text)
}

// EndStream implements channel.DeltaWriter: the next Send is a duplicate of
// what was streamed, so it is suppressed.
func (a *Adapter) EndStream(channel.Target) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.streaming {
		fmt.Fprintln(a.out)
	}
}

// Thinking implements channel.Activity (reasoning is not shown in plain mode).
func (a *Adapter) Thinking(channel.Target, string) {}

// Reset implements channel.Activity.
func (a *Adapter) Reset(channel.Target) { a.notice("retrying…") }

// Stopped implements channel.Activity.
func (a *Adapter) Stopped(channel.Target) {
	a.mu.Lock()
	a.streaming = false
	a.mu.Unlock()
	a.notice("stopped")
	a.signal()
}

// ToolStarted implements channel.Activity.
func (a *Adapter) ToolStarted(_ channel.Target, name string) { a.notice("using " + name) }

// ToolFinished implements channel.Activity.
func (a *Adapter) ToolFinished(_ channel.Target, name string, err error) {
	if err != nil {
		a.notice(name + " failed: " + err.Error())
	}
}

// notice prints a status line.
func (a *Adapter) notice(text string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	fmt.Fprintf(a.out, "\n  · %s", text)
	a.noticed = true
}

// Done signals that processing of the last input finished without a reply.
func (a *Adapter) Done() { a.signal() }

func (a *Adapter) signal() {
	select {
	case a.idle <- struct{}{}:
	default:
	}
}

// SendFile implements channel.FileSender: the file is already on this
// machine, so show where.
func (a *Adapter) SendFile(_ context.Context, _ channel.Target, f channel.OutFile, caption string) error {
	if caption != "" {
		a.notice(caption)
	}
	a.notice("file: " + f.Path)
	return nil
}
