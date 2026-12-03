// Package gateway connects channels to the harness. It decides who may talk
// to the agent (owners, approved users, pairing codes), maps conversations to
// sessions, serialises each session through a lane, streams replies back,
// turns reactions into feedback, and runs scheduled and proactive work.
package gateway

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/chewe-ai/chewe/internal/attach"
	"github.com/chewe-ai/chewe/internal/brain"
	"github.com/chewe-ai/chewe/internal/channel"
	"github.com/chewe-ai/chewe/internal/harness"
	"github.com/chewe-ai/chewe/internal/llm"
	"github.com/chewe-ai/chewe/internal/store"
	"github.com/chewe-ai/chewe/internal/tools"
)

// Access policies for people who are not owners.
const (
	PolicyOwner   = "owner"   // only owners; everyone else is ignored
	PolicyPairing = "pairing" // strangers get a code the owner can approve
	PolicyOpen    = "open"    // anyone may talk (owner-only tools stay owner-only)
)

// ChannelPolicy configures one channel.
type ChannelPolicy struct {
	Owners []string // platform user ids of the owner
	// DMPolicy applies to direct messages from non-owners. Default pairing.
	DMPolicy string
	// GroupPolicy: "mention" (default) answers only when mentioned; "off" ignores groups.
	GroupPolicy string
}

// Config for the gateway.
type Config struct {
	Channels    map[string]ChannelPolicy
	Concurrency int
	// StreamEdits makes adapters that support editing show the reply as it is written.
	StreamEdits bool
	Heartbeat   HeartbeatConfig
}

// HeartbeatConfig enables periodic proactive check-ins.
type HeartbeatConfig struct {
	Every    time.Duration // 0 disables
	Channel  string
	ChatID   string
	ThreadID string
	// ActiveHours limits heartbeats to a local time window, e.g. 8-22. Zero values mean always.
	StartHour, EndHour int
}

// Gateway is the hub.
type Gateway struct {
	cfg      Config
	channels map[string]channel.Channel
	runner   *harness.Runner
	router   *llm.Router
	store    *store.Store
	brain    *brain.Brain
	log      *slog.Logger
	lanes    *harness.Lanes[channel.Inbound]
	started  time.Time

	// Location is the owner's timezone for schedules and heartbeat hours.
	Location *time.Location
	// Processes, when set, backs !processes and !kill (the shell tool's
	// background processes).
	Processes ProcessControl
	// Extensions, when set, backs !skills, !plugins and the commands they add.
	Extensions Extensions
	// OnChannelClosed is called when a channel ends for good (channel.ErrClosed).
	OnChannelClosed func(name string)

	// Permissions, when set, backs !permissions.
	Permissions Commander
	// Auth, when set, backs !auth (finishing sign-ins with a pasted link).
	Auth Commander

	health healthBook

	sentMu sync.Mutex
	sent   map[string]sentInfo // "channel:messageID" -> what we sent (for reactions)

	askMu    sync.Mutex
	asks     map[string]*pendingAsk // session key -> question awaiting a reply
	askLocks map[string]*sync.Mutex

	chMu   sync.Mutex
	runCtx context.Context               // set once Run starts
	stopCh map[string]context.CancelFunc // per running channel
	chWG   sync.WaitGroup
}

// Extensions backs /skills and /plugins, and the slash commands skills and
// plugins add (the plugins manager implements it).
type Extensions interface {
	SkillsCommand(ctx context.Context, args string) string
	PluginsCommand(ctx context.Context, args string) string
	// Expand turns "/name args" into the message for the assistant when
	// name is a skill or plugin command.
	Expand(name, args string) (string, bool)
}

// Commander runs an owner command such as !permissions and returns the reply.
type Commander interface {
	Command(ctx context.Context, args string) string
}

// ProcessControl lists and stops background processes.
type ProcessControl interface {
	Summary() string
	StopArg(arg string) (string, error)
}

// channel returns a registered channel by name, or nil.
func (g *Gateway) channel(name string) channel.Channel {
	g.chMu.Lock()
	defer g.chMu.Unlock()
	return g.channels[name]
}

// HasChannel reports whether a channel is registered.
func (g *Gateway) HasChannel(name string) bool { return g.channel(name) != nil }

// AddChannel registers a channel, replacing one with the same name, and
// starts it at once if the gateway is running.
func (g *Gateway) AddChannel(c channel.Channel) {
	g.chMu.Lock()
	defer g.chMu.Unlock()
	if stop := g.stopCh[c.Name()]; stop != nil {
		stop()
	}
	g.channels[c.Name()] = c
	if g.runCtx != nil {
		g.startLocked(c)
	}
}

// RemoveChannel stops and unregisters a channel.
func (g *Gateway) RemoveChannel(name string) {
	g.chMu.Lock()
	defer g.chMu.Unlock()
	if stop := g.stopCh[name]; stop != nil {
		stop()
		delete(g.stopCh, name)
	}
	delete(g.channels, name)
	g.health.remove(name)
}

func (g *Gateway) startLocked(c channel.Channel) {
	if g.stopCh == nil {
		g.stopCh = map[string]context.CancelFunc{}
	}
	ctx, cancel := context.WithCancel(g.runCtx)
	g.stopCh[c.Name()] = cancel
	g.chWG.Go(func() { g.superviseChannel(ctx, c) })
}

type sentInfo struct {
	sessionID string
	text      string
	at        time.Time
}

// New creates a gateway.
func New(cfg Config, runner *harness.Runner, router *llm.Router, st *store.Store, br *brain.Brain, log *slog.Logger, chans ...channel.Channel) *Gateway {
	if log == nil {
		log = slog.Default()
	}
	g := &Gateway{
		cfg: cfg, runner: runner, router: router, store: st, brain: br, log: log,
		channels: map[string]channel.Channel{}, sent: map[string]sentInfo{}, asks: map[string]*pendingAsk{}, started: time.Now(),
	}
	for _, c := range chans {
		g.channels[c.Name()] = c
	}
	return g
}

// Run starts every channel and background loop, blocking until ctx ends.
func (g *Gateway) Run(ctx context.Context) error {
	if len(g.channels) == 0 {
		return errors.New("no channels enabled")
	}
	g.lanes = harness.NewLanes(ctx, g.cfg.Concurrency, g.handleTurn)

	wg := &g.chWG
	g.chMu.Lock()
	g.runCtx = ctx
	for _, c := range g.channels {
		g.startLocked(c)
	}
	g.chMu.Unlock()
	wg.Go(func() { g.runScheduler(ctx) })

	<-ctx.Done()
	wg.Wait()
	g.lanes.Wait()
	return nil
}

// superviseChannel keeps an adapter connected, reconnecting with backoff.
func (g *Gateway) superviseChannel(ctx context.Context, c channel.Channel) {
	backoff := time.Second
	for ctx.Err() == nil {
		start := time.Now()
		err := g.startChannel(ctx, c)
		if ctx.Err() != nil {
			return
		}
		if errors.Is(err, channel.ErrClosed) {
			g.health.set(c.Name(), StateClosed, nil)
			g.log.Info("channel closed", "channel", c.Name())
			if g.OnChannelClosed != nil {
				g.OnChannelClosed(c.Name())
			}
			return
		}
		if time.Since(start) > time.Minute {
			backoff = time.Second
		}
		g.health.set(c.Name(), StateReconnecting, err)
		g.log.Error("channel stopped; reconnecting", "channel", c.Name(), "err", err, "in", backoff)
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, 2*time.Minute)
	}
}

// OnMessage implements channel.Handler.
func (g *Gateway) OnMessage(ctx context.Context, in channel.Inbound) {
	if strings.TrimSpace(in.Text) == "" && len(in.Attachments) == 0 {
		return
	}
	status, err := g.accessFor(ctx, in)
	if err != nil {
		g.log.Error("access check", "err", err)
		return
	}
	switch status {
	case store.StatusOwner, store.StatusAllowed:
	case store.StatusPending:
		if in.IsDM {
			code, err := g.store.RequestPairing(ctx, in.Channel, in.UserID, in.UserName)
			if err == nil {
				g.reply(ctx, channel.TargetOf(in), fmt.Sprintf(
					"Hi! I'm %s, a private assistant. To talk with me, ask my owner to approve this pairing code: %s",
					g.brain.Name(), code))
				g.log.Info("pairing requested", "channel", in.Channel, "user", in.UserID, "code", code)
			}
		}
		g.done(in)
		return
	default:
		g.done(in)
		return
	}

	if !in.IsDM && !in.Mentioned {
		g.done(in)
		return
	}
	if !in.IsDM && g.policy(in.Channel).GroupPolicy == "off" {
		g.done(in)
		return
	}

	if cmd, args, ok := parseCommand(in.Text); ok {
		if g.handleCommand(ctx, in, status == store.StatusOwner, cmd, args) {
			g.done(in)
			return
		}
	} else if status == store.StatusOwner {
		// A reply to a question the assistant is waiting on answers it,
		// instead of starting a new turn.
		if g.answerPending(in) {
			g.done(in)
			return
		}
		in.Text = g.expandExtension(in.Text)
	}
	if in.Interrupt {
		g.lanes.Interrupt(sessionKey(in), in)
		return
	}
	g.lanes.Enqueue(sessionKey(in), in)
}

// accessFor returns owner/allowed/pending/blocked for the sender.
func (g *Gateway) accessFor(ctx context.Context, in channel.Inbound) (string, error) {
	pol := g.policy(in.Channel)
	if slices.Contains(pol.Owners, in.UserID) {
		return store.StatusOwner, nil
	}
	id, err := g.store.GetIdentity(ctx, in.Channel, in.UserID)
	if err != nil {
		return "", err
	}
	if id != nil && id.Status != store.StatusPending {
		return id.Status, nil
	}
	switch pol.DMPolicy {
	case PolicyOpen:
		return store.StatusAllowed, nil
	case PolicyOwner:
		return store.StatusBlocked, nil
	default:
		return store.StatusPending, nil
	}
}

func (g *Gateway) policy(ch string) ChannelPolicy {
	g.chMu.Lock()
	defer g.chMu.Unlock()
	return g.cfg.Channels[ch]
}

// SetPolicy changes who may use a channel while running.
func (g *Gateway) SetPolicy(ch string, p ChannelPolicy) {
	g.chMu.Lock()
	defer g.chMu.Unlock()
	if g.cfg.Channels == nil {
		g.cfg.Channels = map[string]ChannelPolicy{}
	}
	g.cfg.Channels[ch] = p
}

func (g *Gateway) isOwner(ch, userID string) bool {
	return slices.Contains(g.policy(ch).Owners, userID)
}

// WaitIdle blocks until every conversation lane has finished its work.
func (g *Gateway) WaitIdle() { g.lanes.Wait() }

// IsOwnerSession reports whether a session belongs to an owner (used by the learner).
func (g *Gateway) IsOwnerSession(_ context.Context, sess *store.Session) bool {
	return g.isOwner(sess.Channel, sess.UserID)
}

func sessionKey(in channel.Inbound) string {
	key := in.Channel + ":" + in.ChatID
	if in.ThreadID != "" {
		key += ":" + in.ThreadID
	}
	return key
}

// handleTurn runs one turn for everything queued on a session lane.
func (g *Gateway) handleTurn(ctx context.Context, key string, items []channel.Inbound) {
	last := items[len(items)-1]
	defer func() {
		for _, it := range items {
			g.done(it) // one signal per message, so interfaces can count what's pending
		}
	}()

	// The chat's active conversation (key is the chat; it may hold several).
	sess, err := g.session(ctx, SlotOf(last))
	if err != nil {
		g.log.Error("ensure session", "err", err)
		return
	}

	input := llm.Message{Role: llm.RoleUser}
	var texts []string
	for _, it := range items {
		t := it.Text
		if !it.IsDM && it.UserName != "" {
			t = it.UserName + ": " + t
		}
		if strings.TrimSpace(t) != "" {
			texts = append(texts, t)
		}
		input.Parts = append(input.Parts, g.ingest(ctx, it.Attachments)...)
	}
	if len(texts) > 0 {
		input.Parts = append(input.Parts, llm.Text(strings.Join(texts, "\n\n")))
	}

	caller := tools.Caller{
		SessionID: sess.ID, Channel: last.Channel, ChatID: last.ChatID, ThreadID: last.ThreadID,
		UserID: last.UserID, IsOwner: g.isOwner(last.Channel, last.UserID),
	}
	target := channel.TargetOf(last)
	var asker tools.Asker
	if caller.IsOwner && !strings.HasPrefix(last.Text, "[Scheduled task") {
		asker = g.askerFor(last) // scheduled work runs unattended: nobody to ask
	}
	g.runAndReply(ctx, sess, caller, input, target, false, asker)
	if !strings.HasPrefix(last.Text, "[Scheduled task") {
		g.titleAfterTurn(ctx, sess, input)
	}
}

// runAndReply executes a turn and delivers the reply. Returns the reply text.
func (g *Gateway) runAndReply(ctx context.Context, sess *store.Session, caller tools.Caller, input llm.Message, target channel.Target, ephemeral bool, asker tools.Asker) string {
	ch := g.channel(target.Channel)
	if ch == nil {
		g.log.Error("no channel for target", "channel", target.Channel)
		return ""
	}
	if ephemeral {
		// Proactive turns stay silent until the caller decides to deliver them.
		res, err := g.runner.Run(ctx, harness.Turn{Session: sess, Caller: caller, Input: input, Ephemeral: true})
		if err != nil {
			g.log.Warn("ephemeral turn failed", "session", sess.ID, "err", err)
			return ""
		}
		return res.Text
	}
	sink := newStreamSink(ctx, ch, target, g.cfg.StreamEdits, g.log)
	defer sink.close()

	res, err := g.runner.Run(ctx, harness.Turn{Session: sess, Caller: caller, Input: input, Sink: sink, Asker: asker})
	if err != nil {
		if ctx.Err() != nil {
			// Stopped or interrupted: keep what was written so far.
			sink.stop(context.WithoutCancel(ctx))
			return ""
		}
		if errors.Is(err, llm.ErrNoModel) {
			sink.finish(ctx, "I don't have a model to think with yet. On the computer running me, type **/login** to connect an AI provider, then **/model** to pick one.")
			return ""
		}
		g.log.Error("turn failed", "session", sess.ID, "err", err)
		sink.finish(ctx, "Sorry — I couldn't reach my model just now ("+shortErr(err)+"). Please try again in a moment.")
		return ""
	}
	ids := sink.finish(ctx, res.Text)
	g.rememberSent(target.Channel, ids, sess.ID, res.Text)
	g.log.Info("turn complete", "session", sess.ID, "model", res.Model, "steps", res.Steps,
		"in", res.Usage.InputTokens, "out", res.Usage.OutputTokens, "cache_read", res.Usage.CacheReadTokens)
	return res.Text
}

// reply sends a plain (non-agent) message, chunked to the channel limit.
func (g *Gateway) reply(ctx context.Context, to channel.Target, text string) {
	ch := g.channel(to.Channel)
	if ch == nil {
		return
	}
	for _, part := range channel.Chunk(text, ch.MaxMessageLen()) {
		if _, err := ch.Send(ctx, to, part); err != nil {
			g.log.Error("send", "channel", to.Channel, "err", err)
			return
		}
	}
}

// done tells adapters that need it (the terminal) that input was handled.
func (g *Gateway) done(in channel.Inbound) {
	if d, ok := g.channel(in.Channel).(interface{ Done() }); ok {
		d.Done()
	}
}

// OnReaction implements channel.Handler: 👍/👎 on the agent's messages become feedback.
func (g *Gateway) OnReaction(ctx context.Context, r channel.Reaction) {
	signal := reactionSignal(r.Emoji)
	if signal == 0 || !g.isOwner(r.Channel, r.UserID) {
		return
	}
	g.sentMu.Lock()
	info, ok := g.sent[r.Channel+":"+r.MessageID]
	g.sentMu.Unlock()
	if !ok {
		return
	}
	if err := g.store.AddFeedback(ctx, store.Feedback{SessionID: info.sessionID, Signal: signal, Excerpt: info.text}); err != nil {
		g.log.Warn("feedback", "err", err)
	}
}

func reactionSignal(emoji string) int {
	switch emoji {
	case "+1", "thumbsup", "👍", "heart", "❤️", "white_check_mark", "✅", "star", "⭐", "tada", "🎉":
		return 1
	case "-1", "thumbsdown", "👎", "x", "❌", "confused", "😕":
		return -1
	}
	return 0
}

func (g *Gateway) rememberSent(ch string, ids []string, sessionID, text string) {
	g.sentMu.Lock()
	defer g.sentMu.Unlock()
	now := time.Now()
	for _, id := range ids {
		if id != "" {
			g.sent[ch+":"+id] = sentInfo{sessionID: sessionID, text: text, at: now}
		}
	}
	if len(g.sent) > 2000 {
		for k, v := range g.sent {
			if now.Sub(v.at) > 72*time.Hour {
				delete(g.sent, k)
			}
		}
	}
}

func shortErr(err error) string {
	if e, ok := errors.AsType[*llm.Error](err); ok {
		return string(e.Kind)
	}
	s := err.Error()
	if len(s) > 120 {
		s = s[:120] + "…"
	}
	return s
}

// ingest downloads a message's attachments (the sender has passed the access
// check by now) and converts them into message parts.
func (g *Gateway) ingest(ctx context.Context, atts []channel.Attachment) []llm.Part {
	if len(atts) == 0 {
		return nil
	}
	saver := &attach.Saver{Root: filepath.Join(g.brain.Workspace().Root, "attachments")}
	var parts []llm.Part
	for _, a := range atts {
		if a.Size > channel.MaxAttachmentBytes {
			parts = append(parts, llm.Text(fmt.Sprintf("[attachment %s (%s) is too large; the limit is %s]",
				a.Name, attach.Size(a.Size), attach.Size(channel.MaxAttachmentBytes))))
			continue
		}
		fctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		data, err := a.Fetch(fctx)
		cancel()
		if err != nil {
			g.log.Warn("attachment download failed", "name", a.Name, "err", err)
			parts = append(parts, llm.Text(fmt.Sprintf("[attachment %s could not be downloaded: %v]", a.Name, err)))
			continue
		}
		parts = append(parts, saver.Ingest(attach.File{Name: a.Name, MediaType: a.MediaType, Data: data})...)
	}
	return parts
}
