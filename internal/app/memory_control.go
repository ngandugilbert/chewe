package app

import (
	"cmp"
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/chewe-ai/chewe/internal/brain"
	"github.com/chewe-ai/chewe/internal/channel/tui"
	"github.com/chewe-ai/chewe/internal/config"
)

// Memory describes the memory setup and the terminal conversation's notes.
func (c *control) Memory(ctx context.Context) (tui.MemoryInfo, error) {
	chat, bg := c.a.Runner.Models()
	info := tui.MemoryInfo{Model: bg, ChatModel: chat, ProfileMax: brain.MaxProfileChars}
	if ref := cmp.Or(bg, chat); ref != "" {
		info.Resolved = displayModel(c.a.Router, ref)
	}
	info.ChatWindow = c.contextWindow(ctx, chat)
	info.ModelWindow = info.ChatWindow
	if bg != "" {
		info.ModelWindow = c.contextWindow(ctx, bg)
	}

	mc := c.a.Runner.Memory()
	info.Budget = tui.MemoryBudget{ObserveAt: mc.ObserveAtTokens, ReflectAt: mc.ReflectAtTokens,
		BufferEvery: mc.BufferEveryTokens, KeepRecent: mc.KeepRecentTokens}
	enabled, idle, skills := c.a.Learner.Settings()
	info.Learning = tui.LearningSettings{Enabled: enabled, IdleMinutes: int(idle / time.Minute), Skills: skills}

	info.ProfileSize = len(c.a.Brain.Workspace().ForPrompt(brain.UserFile))
	if ms, err := c.a.Store.ListMemories(ctx, "", 1_000_000); err == nil {
		info.Memories = len(ms)
	}

	sess, err := c.a.Gateway.ActiveConversation(ctx, terminal)
	if err != nil {
		return info, err
	}
	st, err := c.a.Runner.MemoryStatus(ctx, sess.ID)
	info.Conversation = tui.ConversationMemory{LiveTokens: st.LiveTokens, NoteTokens: st.NoteTokens, NoteBlocks: st.NoteBlocks,
		Reflections: st.Reflections, PendingBlocks: st.PendingBlocks, Task: st.Task}
	return info, err
}

// contextWindow looks up a model's context window from its provider's
// model list (0 when the provider doesn't say).
func (c *control) contextWindow(ctx context.Context, ref string) int {
	if ref == "" {
		return 0
	}
	resolved, err := c.a.Router.Resolve(ref)
	if err != nil {
		return 0
	}
	prov, id, ok := strings.Cut(resolved, "/")
	if !ok {
		return 0
	}
	list, err := c.listModels(ctx, prov)
	if err != nil {
		return 0
	}
	for _, m := range list {
		if m.ID == id {
			return m.ContextWindow
		}
	}
	return 0
}

// SetMemoryModel picks the model for memory and learning ("" = the chat model).
func (c *control) SetMemoryModel(ref string) error {
	ref = strings.TrimSpace(ref)
	if ref != "" {
		if _, err := c.a.Router.Chain(ref); err != nil {
			return err
		}
	}
	if err := c.editor.Set("agent.background_model", ref); err != nil {
		return err
	}
	chat, _ := c.a.Runner.Models()
	c.a.Runner.SetModels(chat, ref)
	c.a.Config.Agent.BackgroundModel = ref
	return nil
}

// SetMemoryBudget sets the token thresholds, live and in the config. The
// older agent.compact_at_tokens is removed: memory: replaces it.
func (c *control) SetMemoryBudget(b tui.MemoryBudget) error {
	mc := config.MemoryConfig{ObserveAtTokens: b.ObserveAt, ReflectAtTokens: b.ReflectAt,
		BufferEveryTokens: b.BufferEvery, KeepRecentTokens: b.KeepRecent}
	if err := mc.Validate(); err != nil {
		return err
	}
	for key, v := range map[string]int{
		"memory.observe_at_tokens":   b.ObserveAt,
		"memory.reflect_at_tokens":   b.ReflectAt,
		"memory.buffer_every_tokens": b.BufferEvery,
		"memory.keep_recent_tokens":  b.KeepRecent,
	} {
		if err := c.editor.Set(key, v); err != nil {
			return err
		}
	}
	if c.a.Config.Agent.CompactAtTokens != 0 {
		if err := c.editor.Delete("agent.compact_at_tokens"); err != nil {
			return err
		}
		c.a.Config.Agent.CompactAtTokens = 0
	}
	c.a.Config.Memory = mc
	c.a.Runner.SetMemory(memoryConfig(c.a.Config))
	return nil
}

// SetLearning turns learning on or off and tunes it, live and in the config.
func (c *control) SetLearning(l tui.LearningSettings) error {
	if l.IdleMinutes < 1 || l.IdleMinutes > 24*60 {
		return fmt.Errorf("review after must be between 1 and 1440 minutes")
	}
	for key, v := range map[string]any{
		"learning.enabled":      l.Enabled,
		"learning.idle_minutes": l.IdleMinutes,
		"learning.learn_skills": l.Skills,
	} {
		if err := c.editor.Set(key, v); err != nil {
			return err
		}
	}
	enabled, skills := l.Enabled, l.Skills
	c.a.Config.Learning.Enabled, c.a.Config.Learning.LearnSkills = &enabled, &skills
	c.a.Config.Learning.IdleMinutes = l.IdleMinutes
	c.a.Learner.Configure(l.Enabled, time.Duration(l.IdleMinutes)*time.Minute, l.Skills)
	return nil
}
