package gateway

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/chewe-ai/chewe/internal/channel"
	"github.com/chewe-ai/chewe/internal/llm"
)

// streamSink renders a turn's progress on a channel:
//   - terminal-style adapters get raw text deltas;
//   - adapters that can edit get one message that grows as text arrives
//     (throttled), then is replaced by the final reply;
//   - adapters that can show typing get a typing indicator meanwhile.
type streamSink struct {
	ctx    context.Context
	ch     channel.Channel
	to     channel.Target
	log    *slog.Logger
	edits  bool
	cancel context.CancelFunc

	mu       sync.Mutex
	buf      strings.Builder
	status   string
	msgID    string
	lastEdit time.Time
	dirty    bool
	wake     chan struct{}
	stopped  chan struct{}
}

func newStreamSink(ctx context.Context, ch channel.Channel, to channel.Target, edits bool, log *slog.Logger) *streamSink {
	ctx, cancel := context.WithCancel(ctx)
	s := &streamSink{ctx: ctx, ch: ch, to: to, log: log, cancel: cancel, wake: make(chan struct{}, 1), stopped: make(chan struct{})}
	_, canEdit := ch.(channel.Editor)
	s.edits = edits && canEdit
	go s.loop()
	return s
}

// Event implements harness.Sink.
func (s *streamSink) Event(ev llm.Event) {
	if dw, ok := s.ch.(channel.DeltaWriter); ok {
		act, _ := s.ch.(channel.Activity)
		switch ev.Type {
		case llm.EventTextDelta:
			dw.WriteDelta(s.to, ev.Text)
		case llm.EventThinkingDelta:
			if act != nil {
				act.Thinking(s.to, ev.Text)
			}
		case llm.EventReset:
			if act != nil {
				act.Reset(s.to)
			}
		}
		return
	}
	s.mu.Lock()
	switch ev.Type {
	case llm.EventTextDelta:
		s.buf.WriteString(ev.Text)
		s.status = ""
		s.dirty = true
	case llm.EventReset:
		s.buf.Reset()
		s.dirty = true
	}
	s.mu.Unlock()
	s.poke()
}

// ToolStart implements harness.Sink.
func (s *streamSink) ToolStart(name string) {
	if act, ok := s.ch.(channel.Activity); ok {
		act.ToolStarted(s.to, name)
		return
	}
	s.mu.Lock()
	// A new step begins after tools: the previous step's text was a preamble.
	s.status = "_using " + name + "…_"
	s.dirty = true
	s.mu.Unlock()
	s.poke()
}

// ToolEnd implements harness.Sink.
func (s *streamSink) ToolEnd(name string, err error) {
	if act, ok := s.ch.(channel.Activity); ok {
		act.ToolFinished(s.to, name, err)
		return
	}
	s.mu.Lock()
	s.buf.Reset() // next model step streams fresh text
	s.mu.Unlock()
}

func (s *streamSink) poke() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// loop shows typing and pushes throttled edits until the sink closes.
func (s *streamSink) loop() {
	defer close(s.stopped)
	typer, canType := s.ch.(channel.Typer)
	typing := time.NewTicker(8 * time.Second)
	defer typing.Stop()
	if canType {
		_ = typer.Typing(s.ctx, s.to)
	}
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-typing.C:
			if canType {
				_ = typer.Typing(s.ctx, s.to)
			}
		case <-s.wake:
			if s.edits {
				s.flush(false)
			}
		}
	}
}

// flush pushes the current draft. Edits are throttled to ~1/sec per message.
func (s *streamSink) flush(force bool) {
	s.mu.Lock()
	if !s.dirty {
		s.mu.Unlock()
		return
	}
	if !force && time.Since(s.lastEdit) < time.Second {
		s.mu.Unlock()
		time.AfterFunc(time.Second-time.Since(s.lastEdit), s.poke) // re-check after the throttle window
		return
	}
	draft := strings.TrimSpace(s.buf.String())
	if draft == "" {
		draft = s.status
	} else if s.status != "" {
		draft += "\n" + s.status
	}
	s.dirty = false
	s.lastEdit = time.Now()
	msgID := s.msgID
	s.mu.Unlock()

	if draft == "" {
		return
	}
	if limit := s.ch.MaxMessageLen(); len(draft) > limit-10 {
		draft = "…" + draft[len(draft)-(limit-10):]
	}
	if msgID == "" {
		id, err := s.ch.Send(s.ctx, s.to, draft+" ▍")
		if err != nil {
			s.log.Debug("stream send", "err", err)
			return
		}
		s.mu.Lock()
		s.msgID = id
		s.mu.Unlock()
		return
	}
	if err := s.ch.(channel.Editor).Edit(s.ctx, s.to, msgID, draft+" ▍"); err != nil {
		s.log.Debug("stream edit", "err", err)
	}
}

// finish replaces the draft with the final reply (chunked) and returns the
// ids of the messages that hold it.
func (s *streamSink) finish(ctx context.Context, text string) []string {
	s.cancel()
	<-s.stopped
	if dw, ok := s.ch.(channel.DeltaWriter); ok {
		dw.EndStream(s.to)
	}
	chunks := channel.Chunk(text, s.ch.MaxMessageLen())
	if len(chunks) == 0 {
		chunks = []string{"(no reply)"}
	}
	var ids []string
	s.mu.Lock()
	msgID := s.msgID
	s.mu.Unlock()
	for i, c := range chunks {
		if i == 0 && msgID != "" {
			if err := s.ch.(channel.Editor).Edit(ctx, s.to, msgID, c); err == nil {
				ids = append(ids, msgID)
				continue
			}
		}
		id, err := s.ch.Send(ctx, s.to, c)
		if err != nil {
			s.log.Error("send reply", "channel", s.to.Channel, "err", err)
			break
		}
		ids = append(ids, id)
	}
	return ids
}

func (s *streamSink) close() {
	s.cancel()
	<-s.stopped
}

// stop ends a reply that was cut short. Text already shown stays: terminal
// interfaces mark it stopped; edited messages keep their text plus a note.
func (s *streamSink) stop(ctx context.Context) {
	if act, ok := s.ch.(channel.Activity); ok {
		s.cancel()
		<-s.stopped
		if dw, ok := s.ch.(channel.DeltaWriter); ok {
			dw.EndStream(s.to)
		}
		act.Stopped(s.to)
		return
	}
	s.mu.Lock()
	partial := strings.TrimSpace(s.buf.String())
	s.mu.Unlock()
	text := "_(stopped)_"
	if partial != "" {
		text = partial + "\n\n_(stopped)_"
	}
	s.finish(ctx, text)
}
