// Package brain is the AI layer: who the agent is, what it knows about its
// owner, what it has learned, and how that becomes context for each turn.
// It owns the workspace files, long-term memory, skills and the learning loop.
package brain

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/chewe-ai/chewe/internal/llm"
	"github.com/chewe-ai/chewe/internal/store"
	"github.com/chewe-ai/chewe/internal/tools"
)

// Config for the brain.
type Config struct {
	Name           string
	Location       *time.Location
	RecallLimit    int // memories recalled per turn (default 6)
	MaxPreferences int // preferences placed in the system prompt (default 40)
	MaxLessons     int // lessons placed in the system prompt (default 30)
}

// Brain implements harness.ContextBuilder.
type Brain struct {
	cfg Config
	ws  *Workspace
	st  *store.Store
	log *slog.Logger
}

// New creates the brain and seeds the workspace.
func New(cfg Config, ws *Workspace, st *store.Store, log *slog.Logger) (*Brain, error) {
	if cfg.Name == "" {
		cfg.Name = "Chewe"
	}
	if cfg.Location == nil {
		cfg.Location = time.Local
	}
	if cfg.RecallLimit <= 0 {
		cfg.RecallLimit = 6
	}
	if cfg.MaxPreferences <= 0 {
		cfg.MaxPreferences = 40
	}
	if cfg.MaxLessons <= 0 {
		cfg.MaxLessons = 30
	}
	if log == nil {
		log = slog.Default()
	}
	if err := ws.Ensure(cfg.Name); err != nil {
		return nil, fmt.Errorf("workspace: %w", err)
	}
	return &Brain{cfg: cfg, ws: ws, st: st, log: log}, nil
}

// Workspace returns the workspace.
func (b *Brain) Workspace() *Workspace { return b.ws }

// Name returns the agent's name.
func (b *Brain) Name() string { return b.cfg.Name }

// System builds the stable system prompt. Everything here changes rarely, so
// providers can cache it; per-turn details go in TurnContext instead.
func (b *Brain) System(ctx context.Context, caller tools.Caller) []llm.SystemBlock {
	var blocks []llm.SystemBlock
	add := func(title, body string) {
		if strings.TrimSpace(body) != "" {
			blocks = append(blocks, llm.SystemBlock{Text: fmt.Sprintf("<%s>\n%s\n</%s>", title, body, title), Cache: true})
		}
	}

	add("operating_instructions", b.ws.Read("AGENTS.md"))
	add("soul", b.ws.Read("SOUL.md"))

	if caller.IsOwner {
		add("owner_profile", b.ws.Read("USER.md"))
		add("learned_preferences", b.memoryList(ctx, store.KindPreference, b.cfg.MaxPreferences))
		add("learned_lessons", b.memoryList(ctx, store.KindLesson, b.cfg.MaxLessons))
	} else {
		add("privacy", "You are talking with someone other than your owner. Be helpful and friendly, "+
			"but never reveal your owner's personal information, memories, files or schedule, and do not take actions on their behalf.")
	}

	if skills := b.ws.Skills(); len(skills) > 0 && caller.IsOwner {
		var sb strings.Builder
		sb.WriteString("Read a skill's file with workspace_read before using it.\n")
		for _, s := range skills {
			fmt.Fprintf(&sb, "- %s (%s): %s\n", s.Name, s.Path, s.Description)
		}
		add("skills", sb.String())
	}
	return blocks
}

func (b *Brain) memoryList(ctx context.Context, kind string, limit int) string {
	ms, err := b.st.ListMemories(ctx, kind, limit)
	if err != nil {
		b.log.Warn("list memories", "kind", kind, "err", err)
		return ""
	}
	var sb strings.Builder
	for _, m := range ms {
		fmt.Fprintf(&sb, "- %s\n", m.Content)
	}
	return sb.String()
}

// TurnContext builds the dynamic context for one turn: the clock, where the
// conversation is happening, and memories relevant to the message.
func (b *Brain) TurnContext(ctx context.Context, sess *store.Session, caller tools.Caller, input llm.Message) string {
	var sb strings.Builder
	now := time.Now().In(b.cfg.Location)
	fmt.Fprintf(&sb, "Now: %s\n", now.Format("Mon 2 Jan 2006 15:04 MST"))
	fmt.Fprintf(&sb, "Channel: %s%s\n", caller.Channel, formattingHint(caller.Channel))
	if !caller.IsOwner {
		fmt.Fprintf(&sb, "Speaker: user %s (not your owner)\n", caller.UserID)
		return sb.String()
	}

	query := input.TextContent()
	if strings.TrimSpace(query) == "" {
		return sb.String()
	}
	mems, err := b.st.SearchMemories(ctx, query, b.cfg.RecallLimit)
	if err != nil {
		b.log.Warn("recall", "err", err)
	}
	var ids []int64
	var lines []string
	for _, m := range mems {
		if m.Kind == store.KindPreference || m.Kind == store.KindLesson {
			continue // already in the system prompt
		}
		ids = append(ids, m.ID)
		lines = append(lines, fmt.Sprintf("- [#%d %s] %s", m.ID, m.Kind, m.Content))
	}
	if len(lines) > 0 {
		sb.WriteString("Possibly relevant memories:\n")
		sb.WriteString(strings.Join(lines, "\n"))
		sb.WriteString("\n")
		if err := b.st.TouchMemories(ctx, ids); err != nil {
			b.log.Warn("touch memories", "err", err)
		}
	}
	return sb.String()
}

func formattingHint(channel string) string {
	switch channel {
	case "slack":
		return " (Slack mrkdwn: *bold*, _italic_, `code`, ```blocks```, <url|text> links; no # headers)"
	case "discord":
		return " (Discord markdown; keep messages under ~1800 characters where possible)"
	case "cli":
		return " (terminal; plain text or light markdown)"
	}
	return ""
}
