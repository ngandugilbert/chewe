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
	cfg    Config
	ws     *Workspace
	st     *store.Store
	log    *slog.Logger
	skills SkillCatalog // nil: only the workspace's skills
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

	add("soul", b.ws.ForPrompt(SoulFile))
	add("standing_instructions", b.ws.ForPrompt(AgentsFile))

	if caller.IsOwner {
		add("how_you_keep_knowledge", coreKnowledge)
		if b.ws.IsBlank(UserFile) {
			add("owner_profile", "(empty: you don't know your owner yet.) Get to know them naturally as you help; don't interrogate. "+
				"Whenever they tell you about themselves (or share a bio or an about-me), record it here with profile_update.")
		} else {
			add("owner_profile", b.ws.ForPrompt(UserFile))
		}
		add("other_learned_preferences", b.memoryList(ctx, store.KindPreference, b.cfg.MaxPreferences))
		add("learned_lessons", b.memoryList(ctx, store.KindLesson, b.cfg.MaxLessons))
	} else {
		add("privacy", "You are talking with someone other than your owner. Be helpful and friendly, "+
			"but never reveal your owner's personal information, memories, files or schedule, and do not take actions on their behalf.")
	}

	if caller.IsOwner {
		add("skills", b.skillCatalog())
	}
	return blocks
}

// SkillCatalog supplies the skills the assistant can use: the workspace's,
// shared ones and those plugins bring (the plugins manager implements it).
type SkillCatalog interface {
	// Catalog renders the skills for the system prompt ("" when none).
	Catalog() string
	// SkillNames lists every installed skill's name.
	SkillNames() []string
}

// SetSkills makes the brain list skills from c instead of only the
// workspace's own skills folder.
func (b *Brain) SetSkills(c SkillCatalog) { b.skills = c }

// SkillNames lists installed skills (the learner avoids duplicating them).
func (b *Brain) SkillNames() []string {
	if b.skills != nil {
		return b.skills.SkillNames()
	}
	var out []string
	for _, s := range b.ws.Skills() {
		out = append(out, s.Name)
	}
	return out
}

func (b *Brain) skillCatalog() string {
	if b.skills != nil {
		return b.skills.Catalog()
	}
	list := b.ws.Skills()
	if len(list) == 0 {
		return ""
	}
	var sb strings.Builder
	sb.WriteString("Read a skill's file with workspace_read before using it.\n")
	for _, s := range list {
		fmt.Fprintf(&sb, "- %s (%s): %s\n", s.Name, s.Path, s.Description)
	}
	return sb.String()
}

func (b *Brain) memoryList(ctx context.Context, kind string, limit int) string {
	ms, err := b.st.ListMemories(ctx, kind, limit)
	if err != nil {
		b.log.Warn("list memories", "kind", kind, "err", err)
		return ""
	}
	var sb strings.Builder
	for _, m := range ms { // most confident first, so a cut drops the least certain
		line := fmt.Sprintf("- %s\n", m.Content)
		if sb.Len()+len(line) > maxListChars {
			break
		}
		sb.WriteString(line)
	}
	return sb.String()
}

// maxListChars bounds each memory list placed in the system prompt, which
// is sent with every message.
const maxListChars = 4000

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
	// Short follow-ups ("yes, do that") say little on their own; what the
	// conversation is in the middle of says what they are about.
	if task, _ := b.st.CurrentTask(ctx, sess.ID); task != "" && len(strings.Fields(query)) < 12 {
		query += " " + task
	}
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

// coreKnowledge is how the assistant organises what it knows. It is built in
// (not a workspace file) so every install follows the current rules.
const coreKnowledge = `You keep what you know about your owner in two places. Each thing goes in exactly one of them.

1. The owner profile (USER.md, shown as <owner_profile>). It is read with every message, so it holds the essentials, under these sections:
   - Basics: name and how to address them, where they live, timezone, languages.
   - Work: roles, employer or business, main projects and clients (one line each).
   - People: the people who matter to them and who they are.
   - Preferences: standing preferences (how they like answers, tools they use, working hours).
   Update it with profile_update as soon as you learn something that belongs there, and always when they tell you about themselves or share a bio or profile. Record only what you were told or clearly observed; don't fill gaps with guesses. Keep each line short. When something changes, replace or remove the old line instead of adding a contradiction.

2. Long-term memory (memory_save, memory_search, memory_update, memory_forget) for everything more specific: details of projects and clients, facts about people, events and dates, decisions, plans to follow up on, and lessons for yourself (kind "lesson", phrased "When X, do Y") from corrections and feedback. Relevant memories are recalled into each turn automatically; search when you need more.

Never store the same thing in both. Never store secrets (passwords, keys, card numbers) or what only matters right now.

Your persona is SOUL.md (<soul>): change it with profile_update (file "soul") only when the owner asks you to be different, such as a new tone, name or habit. AGENTS.md (<standing_instructions>) is the owner's own instructions to you: change it only when they ask you to always or never do something. When they want something checked on every heartbeat, add it to HEARTBEAT.md (file "heartbeat").

After changing a file, say so in a few words ("Added that to your profile."). Your knowledge also improves on its own: after conversations you review what you learned.

Skills (<skills>) are reusable procedures: the owner's own, ones shared with other agents, and ones that plugins bring. When a task matches a skill's description, load it with skill_load before starting and follow it; read the files it mentions with skill_load too. When you work out a multi-step procedure the owner is likely to want again, offer to save it as a skill in your workspace (skills/<name>/SKILL.md; the skill-authoring skill explains how).`
