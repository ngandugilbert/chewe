// Package harness runs the agent loop: it assembles each request from the
// session transcript and the AI layer's context, calls the model, executes
// tool calls (in parallel, under policy and timeouts), persists every step so
// a crash never corrupts a conversation, and keeps long conversations in
// the context window with observational memory (see observe.go).
package harness

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/chewe-ai/chewe/internal/llm"
	"github.com/chewe-ai/chewe/internal/store"
	"github.com/chewe-ai/chewe/internal/tools"
)

// ContextTag marks the per-turn context block prepended to user input. It is
// stored with the message (so history replays byte-identically, which keeps
// prompt caches and replayed reasoning valid) and filtered out of transcripts.
const ContextTag = "<turn_context>"

// ContextBuilder is implemented by the AI layer.
type ContextBuilder interface {
	// System returns the stable system prompt for this caller.
	System(ctx context.Context, caller tools.Caller) []llm.SystemBlock
	// TurnContext returns dynamic context for this turn (time, recalled
	// memories, conversation summary). May be empty.
	TurnContext(ctx context.Context, sess *store.Session, caller tools.Caller, input llm.Message) string
}

// Config tunes the loop.
type Config struct {
	Model        string        // default model ref or alias
	CompactModel string        // background model for observing, reflecting and learning; default Model
	MaxSteps     int           // model calls per turn; default 24
	MaxTokens    int           // per call output cap; default 32000
	Effort       llm.Effort    // default reasoning effort
	ToolTimeout  time.Duration // per tool call; default 2m
	// Gate decides whether each tool call may run (nil: all run).
	Gate tools.Gate
	// Memory tunes observational memory for long conversations.
	Memory MemoryConfig
}

// Sink receives progress for one turn. All methods must be non-blocking.
type Sink interface {
	Event(llm.Event)
	ToolStart(name string)
	ToolEnd(name string, err error)
}

// NopSink discards progress.
type NopSink struct{}

func (NopSink) Event(llm.Event)       {}
func (NopSink) ToolStart(string)      {}
func (NopSink) ToolEnd(string, error) {}

// Turn is one inbound message to process.
type Turn struct {
	Session *store.Session
	Caller  tools.Caller
	Input   llm.Message
	Sink    Sink
	// Ephemeral turns (heartbeats) are not persisted to the transcript.
	Ephemeral bool
	// Asker reaches the owner for questions and approvals; nil when the
	// turn isn't interactive (scheduled work, strangers).
	Asker tools.Asker
}

// Result of a turn.
type Result struct {
	Text       string
	Steps      int
	Usage      llm.Usage
	StopReason llm.StopReason
	Model      string
}

// Runner executes turns.
type Runner struct {
	cfg      Config
	modelMu  sync.RWMutex
	provider llm.Provider
	store    *store.Store
	tools    *tools.Registry
	brain    ContextBuilder
	log      *slog.Logger

	memLocks sync.Map       // session id → *memLock
	bg       sync.WaitGroup // background observation and reflection
}

// New builds a runner.
func New(cfg Config, provider llm.Provider, st *store.Store, reg *tools.Registry, brain ContextBuilder, log *slog.Logger) *Runner {
	if cfg.MaxSteps <= 0 {
		cfg.MaxSteps = 24
	}
	if cfg.MaxTokens <= 0 {
		cfg.MaxTokens = 32000
	}
	if cfg.ToolTimeout <= 0 {
		cfg.ToolTimeout = 2 * time.Minute
	}
	cfg.Memory.defaults()
	if log == nil {
		log = slog.Default()
	}
	return &Runner{cfg: cfg, provider: provider, store: st, tools: reg, brain: brain, log: log}
}

// Run processes one turn to completion.
func (r *Runner) Run(ctx context.Context, t Turn) (*Result, error) {
	if t.Sink == nil {
		t.Sink = NopSink{}
	}
	sess := t.Session
	model, _ := r.Models()
	if sess.Model != "" {
		model = sess.Model
	}

	stored, err := r.loadHistory(ctx, sess, t.Ephemeral)
	if err != nil {
		return nil, err
	}
	if !t.Ephemeral {
		stored = r.prepareMemory(ctx, sess, stored)
		defer r.afterTurn(ctx, sess.ID)
	}
	history := messagesOf(stored)

	// Prepend per-turn context to the input and persist it as sent.
	input := t.Input
	if extra := r.brain.TurnContext(ctx, sess, t.Caller, input); extra != "" {
		parts := append([]llm.Part{llm.Text(ContextTag + "\n" + extra + "\n</turn_context>")}, input.Parts...)
		input = llm.Message{Role: input.Role, Parts: parts}
	}
	msgs := append(r.observationPrefix(ctx, sess.ID), history...)
	turnStart := len(msgs) // the current turn's messages begin here
	msgs = append(msgs, input)
	if err := r.persist(ctx, sess.ID, input, t.Ephemeral); err != nil {
		return nil, err
	}

	req := &llm.Request{
		Model:     model,
		System:    r.brain.System(ctx, t.Caller),
		Tools:     r.tools.SpecsFor(t.Caller),
		MaxTokens: r.cfg.MaxTokens,
		Effort:    r.cfg.Effort,
	}

	// Keep the text of the step being streamed, so an interrupted reply can
	// be recorded: the model then knows what it had already said.
	var partial strings.Builder
	onEvent := func(ev llm.Event) {
		switch ev.Type {
		case llm.EventTextDelta:
			partial.WriteString(ev.Text)
		case llm.EventReset:
			partial.Reset()
		}
		t.Sink.Event(ev)
	}

	res := &Result{}
	overflowRetried := false
	for step := 0; step < r.cfg.MaxSteps; step++ {
		req.Messages = msgs
		partial.Reset()
		resp, err := r.provider.Stream(ctx, req, onEvent)
		if err != nil && isContextOverflow(err) && !overflowRetried && !t.Ephemeral && ctx.Err() == nil {
			overflowRetried = true
			if retry, ok := r.recoverOverflow(ctx, sess, msgs[turnStart:]); ok {
				t.Sink.Event(llm.Event{Type: llm.EventReset})
				turnStart = len(retry) - (len(msgs) - turnStart)
				msgs = retry
				req.Messages = msgs
				partial.Reset()
				resp, err = r.provider.Stream(ctx, req, onEvent)
			}
		}
		if err != nil {
			if ctx.Err() != nil && !t.Ephemeral {
				r.recordInterruption(ctx, sess.ID, partial.String())
			}
			return res, err
		}
		res.Steps++
		res.Usage.Add(resp.Usage)
		res.StopReason = resp.StopReason
		res.Model = resp.Provider + "/" + resp.Model
		if !t.Ephemeral {
			if err := r.store.RecordUsage(ctx, sess.ID, resp); err != nil {
				r.log.Warn("record usage", "err", err)
			}
		}

		assistant := resp.Message
		if len(assistant.Parts) == 0 {
			assistant.Parts = []llm.Part{llm.Text("")}
		}
		invalid := sanitizeToolArgs(&assistant)
		msgs = append(msgs, assistant)
		if err := r.persist(ctx, sess.ID, assistant, t.Ephemeral); err != nil {
			return res, err
		}
		if text := assistant.TextContent(); text != "" {
			res.Text = text
		}

		calls := assistant.ToolCalls()
		if len(calls) == 0 {
			if resp.StopReason == llm.StopRefusal && res.Text == "" {
				res.Text = "I can't help with that one."
			}
			return res, nil
		}

		results := r.runTools(ctx, calls, t, resp.StopReason == llm.StopMaxTokens, invalid, ownerWords(msgs[turnStart:], history))
		msgs = append(msgs, results)
		if err := r.persist(ctx, sess.ID, results, t.Ephemeral); err != nil {
			return res, err
		}
	}

	// Out of steps: the transcript is consistent (every call has a result),
	// so the next user message continues cleanly.
	if res.Text == "" {
		res.Text = fmt.Sprintf("I stopped after %d steps without finishing. Say \"continue\" and I'll keep going.", r.cfg.MaxSteps)
	}
	return res, nil
}

func (r *Runner) persist(ctx context.Context, sessionID string, m llm.Message, ephemeral bool) error {
	if ephemeral {
		return nil
	}
	// File-backed attachments are stored as a path, not their bytes.
	_, err := r.store.AppendMessage(ctx, sessionID, m.Dehydrated())
	return err
}

// runTools executes all calls of one assistant message concurrently and
// returns a single user message with every result, in call order.
func (r *Runner) runTools(ctx context.Context, calls []llm.Part, t Turn, truncated bool, invalid map[string]bool, recent []string) llm.Message {
	out := make([]llm.Part, len(calls))
	var wg sync.WaitGroup
	for i, c := range calls {
		wg.Go(func() {
			text, err := r.runTool(ctx, c, t, truncated || invalid[c.ToolCallID], recent)
			part := llm.Part{Kind: llm.PartToolResult, ToolCallID: c.ToolCallID, ToolName: c.ToolName, Text: text}
			if err != nil {
				part.IsError = true
				part.Text = err.Error()
			}
			out[i] = part
		})
	}
	wg.Wait()
	return llm.Message{Role: llm.RoleUser, Parts: out}
}

func (r *Runner) runTool(ctx context.Context, c llm.Part, t Turn, truncated bool, recent []string) (out string, err error) {
	if truncated {
		return "", errors.New("tool arguments were incomplete or not valid JSON, so the call was not run; retry with complete, smaller arguments")
	}
	tool, ok := r.tools.Get(c.ToolName, t.Caller)
	if !ok {
		return "", fmt.Errorf("tool %q is not available", c.ToolName)
	}
	// Permission comes first, outside the tool's timeout: it may wait for
	// the owner to answer.
	if r.cfg.Gate != nil {
		if err := r.cfg.Gate.Check(ctx, tools.Approval{Tool: tool, Args: c.Args, Caller: t.Caller, Asker: t.Asker, Recent: recent}); err != nil {
			r.log.Info("tool call not permitted", "tool", c.ToolName, "reason", err)
			return "", err
		}
	}
	t.Sink.ToolStart(c.ToolName)
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("tool %s panicked: %v", c.ToolName, p)
		}
		t.Sink.ToolEnd(c.ToolName, err)
	}()
	tctx := tools.WithAsker(ctx, t.Asker)
	if _, waits := tool.(tools.Untimed); !waits {
		var cancel context.CancelFunc
		tctx, cancel = context.WithTimeout(tctx, r.cfg.ToolTimeout)
		defer cancel()
	}
	start := time.Now()
	out, err = tool.Run(tctx, tools.Call{Args: c.Args, Caller: t.Caller})
	r.log.Debug("tool run", "tool", c.ToolName, "dur", time.Since(start), "err", err)
	return out, err
}

// ownerWords collects what the owner said in this turn and the few turns
// before it (newest last), without turn context, tool results or anything
// a tool returned: the intent automatic approvals are judged against.
func ownerWords(turn, history []llm.Message) []string {
	var out []string
	add := func(m llm.Message) {
		if m.Role != llm.RoleUser {
			return
		}
		for _, p := range m.Parts {
			if p.Kind != llm.PartText {
				continue
			}
			text := p.Text
			if strings.HasPrefix(text, ContextTag) {
				continue
			}
			if text = strings.TrimSpace(text); text != "" {
				if len(text) > 2000 {
					text = text[:2000] + "…"
				}
				out = append(out, text)
			}
		}
	}
	for _, m := range history {
		add(m)
	}
	for _, m := range turn {
		add(m)
	}
	if len(out) > 6 {
		out = out[len(out)-6:]
	}
	return out
}

// loadHistory returns the session's live transcript, repairing a dangling
// tool call left by a crash or cancellation mid-turn.
func (r *Runner) loadHistory(ctx context.Context, sess *store.Session, ephemeral bool) ([]store.StoredMessage, error) {
	stored, err := r.live(ctx, sess.ID)
	if err != nil {
		return nil, err
	}
	if n := len(stored); n > 0 && stored[n-1].Message.Role == llm.RoleAssistant {
		if calls := stored[n-1].Message.ToolCalls(); len(calls) > 0 {
			repair := llm.Message{Role: llm.RoleUser}
			for _, c := range calls {
				repair.Parts = append(repair.Parts, llm.Part{
					Kind: llm.PartToolResult, ToolCallID: c.ToolCallID, ToolName: c.ToolName,
					IsError: true, Text: "interrupted: this tool call did not complete",
				})
			}
			if ephemeral {
				stored = append(stored, store.StoredMessage{Message: repair, At: time.Now()})
			} else {
				id, err := r.store.AppendMessage(ctx, sess.ID, repair)
				if err != nil {
					return nil, err
				}
				stored = append(stored, store.StoredMessage{ID: id, Message: repair, At: time.Now()})
			}
		}
	}
	return stored, nil
}

// isContextOverflow reports whether the provider rejected a request for
// exceeding the model's context window.
func isContextOverflow(err error) bool {
	var e *llm.Error
	return errors.As(err, &e) && e.Kind == llm.ErrContextLength
}

// sanitizeToolArgs replaces tool-call arguments that are not a JSON object
// (streamed input can be cut off or malformed) with a valid placeholder, so the
// message can be stored and replayed. It returns the affected call ids.
func sanitizeToolArgs(m *llm.Message) map[string]bool {
	var bad map[string]bool
	for i, p := range m.Parts {
		if p.Kind != llm.PartToolCall {
			continue
		}
		trimmed := strings.TrimSpace(string(p.Args))
		if trimmed == "" {
			m.Parts[i].Args = json.RawMessage("{}")
			continue
		}
		if json.Valid(p.Args) && strings.HasPrefix(trimmed, "{") {
			continue
		}
		raw, _ := json.Marshal(map[string]string{"_invalid_arguments": clip(string(p.Args), 2000)})
		m.Parts[i].Args = raw
		if bad == nil {
			bad = map[string]bool{}
		}
		bad[p.ToolCallID] = true
	}
	return bad
}

// EstimateTokens is a cheap, provider-neutral size estimate (~4 chars/token).
func EstimateTokens(msgs []llm.Message) int {
	n := 0
	for _, m := range msgs {
		for _, p := range m.Parts {
			n += len(p.Text) + len(p.Args) + len(p.Signature) + len(p.Redacted)
			switch p.Kind {
			case llm.PartImage:
				n += 6000 // ~1500 tokens
			case llm.PartDocument:
				n += max(len(p.Data)/10, 8000) // ~1 token per 40 bytes of PDF
			}
		}
	}
	return n / 4
}

// StripContext removes the per-turn context block from a user message's text.
func StripContext(text string) string {
	if !strings.HasPrefix(text, ContextTag) {
		return text
	}
	if _, after, ok := strings.Cut(text, "</turn_context>"); ok {
		return strings.TrimSpace(after)
	}
	return text
}

// SetModels changes the default conversation and background models while
// running. An empty background model means "same as chat".
func (r *Runner) SetModels(chat, background string) {
	r.modelMu.Lock()
	defer r.modelMu.Unlock()
	r.cfg.Model = chat
	r.cfg.CompactModel = background
}

// Models returns the current default conversation and background models.
func (r *Runner) Models() (chat, background string) {
	r.modelMu.RLock()
	defer r.modelMu.RUnlock()
	return r.cfg.Model, r.cfg.CompactModel
}

// BackgroundModel is the model for compaction and learning.
func (r *Runner) BackgroundModel() string {
	chat, bg := r.Models()
	if bg == "" {
		return chat
	}
	return bg
}

// InterruptedMark ends a reply the user cut short.
const InterruptedMark = "[interrupted by the user]"

// recordInterruption stores the partial reply of a cancelled step, so the
// next turn sees what was said before the user stopped it or sent a new
// message. The turn's context is already cancelled; this write must not be.
func (r *Runner) recordInterruption(ctx context.Context, sessionID, partial string) {
	text := strings.TrimSpace(partial)
	if text == "" {
		text = InterruptedMark + " (before replying)"
	} else {
		text += "\n\n" + InterruptedMark
	}
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := r.persist(wctx, sessionID, llm.Message{Role: llm.RoleAssistant, Parts: []llm.Part{llm.Text(text)}}, false); err != nil {
		r.log.Warn("record interruption", "session", sessionID, "err", err)
	}
}
