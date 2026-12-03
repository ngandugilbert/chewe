package tui

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
)

// chatModelChoice is the memory-model picker's "same as the chat model" item.
const chatModelChoice = "=chat"

// budgetPreset sizes memory for a context window.
type budgetPreset struct {
	id, name, detail string
	budget           MemoryBudget
}

func presetBudget(observe, reflect int) MemoryBudget {
	return MemoryBudget{ObserveAt: observe, ReflectAt: reflect, BufferEvery: observe / 5, KeepRecent: observe / 5}
}

// budgetPresets fit common context windows. A conversation's peak is about
// 1.2 × (observe + reflect) tokens, which leaves room for the system prompt,
// tools and the reply.
var budgetPresets = []budgetPreset{
	{"large", "Large", "200k+ context (Claude, Gemini, GPT-4.1…)", presetBudget(40_000, 50_000)},
	{"standard", "Standard", "128k context · the default", presetBudget(30_000, 40_000)},
	{"medium", "Medium", "64k context", presetBudget(12_000, 16_000)},
	{"small", "Small", "32k context (many local models)", presetBudget(6_000, 8_000)},
	{"tiny", "Tiny", "8–16k context", presetBudget(3_000, 4_000)},
}

// budgetFor fits memory to a context window: about 20% of it for recent
// messages and 25% for notes, capped (more raw history mostly costs more).
func budgetFor(window int) MemoryBudget {
	round := func(n int) int { return max(1000, n/500*500) }
	return presetBudget(min(round(window/5), 40_000), min(round(window/4), 50_000))
}

func cmdMemory(m *model, args string) tea.Cmd {
	if m.noControl() {
		return nil
	}
	sub, rest, _ := strings.Cut(strings.TrimSpace(args), " ")
	rest = strings.TrimSpace(rest)
	switch strings.ToLower(sub) {
	case "":
		return m.memoryMenu()
	case "status", "show":
		return m.memoryStatus()
	case "model":
		if rest != "" {
			return m.setMemoryModel(rest)
		}
		return m.memoryModelPicker()
	case "budget", "limits":
		if rest != "" {
			return m.setBudgetByName(rest)
		}
		return m.budgetPicker()
	case "learning", "learn":
		switch strings.ToLower(rest) {
		case "":
			return m.learningForm()
		case "on", "off":
			return m.toggleLearning(strings.EqualFold(rest, "on"))
		}
		m.note(toneErr, "Use /memory learning on, /memory learning off, or /memory learning to change the details.")
		return nil
	}
	m.note(toneErr, "Unknown /memory option "+sub+". Try /memory status, model, budget or learning.")
	return nil
}

// loadMemory fetches the memory setup off the UI loop, then runs then (or
// reports the error).
func (m *model) loadMemory(then func(m *model, info MemoryInfo) tea.Cmd) tea.Cmd {
	return m.background(45*time.Second, func(ctx context.Context) tea.Msg {
		info, err := m.ctl.Memory(ctx)
		return callMsg{fn: func(m *model) tea.Cmd {
			m.dropReadingNote()
			if err != nil {
				m.note(toneErr, "Can't read the memory setup: "+err.Error())
				return nil
			}
			return then(m, info)
		}}
	})
}

func (m *model) memoryMenu() tea.Cmd {
	pk := newPicker("Memory", "How your assistant remembers: within long conversations, and about you across them.", nil,
		func(m *model, it pickItem) tea.Cmd {
			m.dlg = nil
			switch it.value {
			case "status":
				return m.memoryStatus()
			case "model":
				return m.memoryModelPicker()
			case "budget":
				return m.budgetPicker()
			case "learning":
				return m.learningForm()
			}
			return nil
		})
	pk.loading = "reading the memory setup…"
	m.dlg = pk
	return m.background(45*time.Second, func(ctx context.Context) tea.Msg {
		info, err := m.ctl.Memory(ctx)
		if err != nil {
			return itemsMsg{err: err}
		}
		return itemsMsg{items: []pickItem{
			{title: "Status", detail: conversationSummary(info.Conversation), value: "status"},
			{title: "Memory model", detail: memoryModelLabel(info), value: "model"},
			{title: "Context budget", detail: budgetSummary(info.Budget), value: "budget"},
			{title: "Learning", detail: learningSummary(info.Learning), value: "learning"},
		}}
	})
}

// ---- status ----

func (m *model) memoryStatus() tea.Cmd {
	m.note(toneInfo, "Reading the memory setup…")
	return m.loadMemory(func(m *model, info MemoryInfo) tea.Cmd {
		m.note(toneInfo, memoryReport(info))
		return nil
	})
}

// dropReadingNote removes the placeholder shown while the status loads.
func (m *model) dropReadingNote() {
	if n := len(m.entries); n > 0 && strings.HasPrefix(m.entries[n-1].text, "Reading the memory setup") {
		m.entries = m.entries[:n-1]
	}
}

func memoryReport(info MemoryInfo) string {
	var b strings.Builder
	row := func(label, value string) { fmt.Fprintf(&b, "  %-16s %s\n", label, value) }
	b.WriteString("Memory\n")
	row("Memory model", memoryModelLabel(info))
	row("Chat model", withWindow(info.ChatModel, info.ChatWindow))
	row("Budget", budgetSummary(info.Budget)+fmt.Sprintf(" · notes every %s · keep %s word for word",
		bufferLabel(info.Budget.BufferEvery), kTokens(info.Budget.KeepRecent)))
	row("Learning", learningSummary(info.Learning))
	row("Profile", fmt.Sprintf("%s / %s characters (USER.md, read with every message)", thousands(info.ProfileSize), thousands(info.ProfileMax)))
	row("Memories", fmt.Sprintf("%d saved (/memories lists them)", info.Memories))

	c := info.Conversation
	b.WriteString("\nThis conversation\n")
	row("Word for word", fmt.Sprintf("%s tokens (notes replace older messages past %s)", kTokens(c.LiveTokens), kTokens(info.Budget.ObserveAt)))
	notes := "none yet"
	if c.NoteBlocks > 0 {
		notes = fmt.Sprintf("%d %s, %s tokens (condensed past %s)", c.NoteBlocks, "block"+plural(c.NoteBlocks),
			kTokens(c.NoteTokens), kTokens(info.Budget.ReflectAt))
		if c.Reflections > 0 {
			notes += fmt.Sprintf(" · condensed %d×", c.Reflections)
		}
	}
	if c.PendingBlocks > 0 {
		notes += fmt.Sprintf(" · %d more written ahead", c.PendingBlocks)
	}
	row("Notes", notes)
	if c.Task != "" && !strings.EqualFold(c.Task, "none") {
		row("In progress", strings.Join(strings.Fields(c.Task), " "))
	}

	if w := memoryWarnings(info); len(w) > 0 {
		b.WriteString("\n")
		for _, line := range w {
			fmt.Fprintf(&b, "⚠ %s\n", line)
		}
	}
	b.WriteString("\n/memory model · /memory budget · /memory learning · /help memory")
	return b.String()
}

// memoryWarnings flags setups that won't work well.
func memoryWarnings(info MemoryInfo) []string {
	var out []string
	if info.ChatModel == "" {
		out = append(out, "No chat model is set yet: /model picks one.")
	}
	if w := info.ModelWindow; w > 0 && w < 64_000 {
		out = append(out, fmt.Sprintf("The memory model's context (%s) is small for writing and condensing notes; one with 128k or more works best (/memory model).", kTokens(w)))
	}
	b := info.Budget
	if w := info.ChatWindow; w > 0 && (b.ObserveAt+b.ReflectAt)*6/5 > w*3/4 {
		out = append(out, fmt.Sprintf("This budget may not fit the chat model's %s context: /memory budget fit sizes it to the model.", kTokens(w)))
	}
	if !info.Learning.Enabled {
		out = append(out, "Learning is off: nothing new is added to your profile or memories (/memory learning on).")
	}
	if info.ProfileMax > 0 && info.ProfileSize > info.ProfileMax*85/100 {
		out = append(out, "Your profile is nearly full; the learner condenses it and moves details to memory.")
	}
	return out
}

// ---- model ----

func memoryModelLabel(info MemoryInfo) string {
	if info.Model == "" {
		if info.ChatModel == "" {
			return "same as the chat model (none set yet)"
		}
		return "same as the chat model" + windowSuffix(info.ModelWindow)
	}
	return withWindow(info.Resolved, info.ModelWindow)
}

func (m *model) memoryModelPicker() tea.Cmd {
	m.note(toneInfo, "Reading the memory setup…")
	return m.loadMemory(func(m *model, info MemoryInfo) tea.Cmd {
		current := info.Model
		if current == "" {
			current = chatModelChoice
		} else if i := strings.Index(info.Resolved, " → "); i >= 0 {
			current = info.Resolved[i+len(" → "):]
		}
		same := pickItem{title: "Same as the chat model", value: chatModelChoice,
			detail: strings.TrimSpace(info.ChatModel + "  uses no extra model")}
		if info.Model == "" {
			same.badge = "current"
		}
		return m.modelPicker(modelPick{
			title: "Choose the memory model",
			hint: "It writes notes on long conversations, condenses them and learns about you, in the background. " +
				"A fast, inexpensive model with 128k+ context works best. Type to search.",
			current: current,
			extra:   []pickItem{same},
			choose: func(m *model, ref string) tea.Cmd {
				m.dlg = nil
				return m.setMemoryModel(ref)
			},
		})
	})
}

func (m *model) setMemoryModel(ref string) tea.Cmd {
	if strings.EqualFold(ref, "chat") || ref == chatModelChoice || strings.EqualFold(ref, "same") {
		ref = ""
	}
	if err := m.ctl.SetMemoryModel(ref); err != nil {
		m.note(toneErr, "Can't use "+ref+" for memory: "+err.Error())
		return nil
	}
	if ref == "" {
		m.note(toneOK, "Memory now uses the chat model.")
	} else {
		m.note(toneOK, "Memory model is now "+ref+". It writes notes, condenses them and learns in the background.")
	}
	return nil
}

// ---- budget ----

func budgetSummary(b MemoryBudget) string {
	return fmt.Sprintf("notes past %s · condensed past %s", kTokens(b.ObserveAt), kTokens(b.ReflectAt))
}

func bufferLabel(n int) string {
	if n < 0 {
		return "only when needed"
	}
	return kTokens(n)
}

func (m *model) budgetPicker() tea.Cmd {
	pk := newPicker("Context budget", "How much context a conversation uses before older messages become notes.", nil, func(m *model, it pickItem) tea.Cmd {
		if it.value == "custom" {
			m.dlg = nil
			return m.budgetForm()
		}
		return m.applyBudget(it.value)
	})
	pk.loading = "reading the memory setup…"
	m.dlg = pk
	return m.background(45*time.Second, func(ctx context.Context) tea.Msg {
		info, err := m.ctl.Memory(ctx)
		if err != nil {
			return itemsMsg{err: err}
		}
		var items []pickItem
		if info.ChatWindow > 0 {
			b := budgetFor(info.ChatWindow)
			items = append(items, pickItem{title: "Fit to " + modelName(info.ChatModel), value: "fit",
				detail: fmt.Sprintf("%s context → %s", kTokens(info.ChatWindow), budgetSummary(b))})
		}
		for _, p := range budgetPresets {
			it := pickItem{title: p.name, detail: p.detail + " · " + budgetSummary(p.budget), value: p.id}
			if p.budget == info.Budget {
				it.badge = "current"
			}
			items = append(items, it)
		}
		items = append(items, pickItem{title: "Custom…", detail: "set each number yourself", value: "custom"})
		return itemsMsg{items: items}
	})
}

// applyBudget applies a preset (or "fit") from the picker, closing it with
// a note when done.
func (m *model) applyBudget(name string) tea.Cmd {
	return m.background(45*time.Second, func(ctx context.Context) tea.Msg {
		b, label, err := m.resolveBudget(ctx, name)
		if err == nil {
			err = m.ctl.SetMemoryBudget(b)
		}
		if err != nil {
			return opDoneMsg{err: err}
		}
		return opDoneMsg{then: func(m *model) tea.Cmd {
			m.note(toneOK, "Context budget set to "+label+": "+budgetSummary(b)+".")
			return nil
		}}
	})
}

// setBudgetByName handles /memory budget <preset|fit>.
func (m *model) setBudgetByName(name string) tea.Cmd {
	if strings.EqualFold(name, "custom") {
		return m.budgetForm()
	}
	return m.background(45*time.Second, func(ctx context.Context) tea.Msg {
		b, label, err := m.resolveBudget(ctx, name)
		if err == nil {
			err = m.ctl.SetMemoryBudget(b)
		}
		return callMsg{fn: func(m *model) tea.Cmd {
			if err != nil {
				m.note(toneErr, err.Error())
				return nil
			}
			m.note(toneOK, "Context budget set to "+label+": "+budgetSummary(b)+".")
			return nil
		}}
	})
}

func (m *model) resolveBudget(ctx context.Context, name string) (MemoryBudget, string, error) {
	name = strings.ToLower(strings.TrimSpace(name))
	if name == "fit" || name == "auto" {
		info, err := m.ctl.Memory(ctx)
		if err != nil {
			return MemoryBudget{}, "", err
		}
		if info.ChatWindow == 0 {
			return MemoryBudget{}, "", fmt.Errorf("the provider doesn't say how large %s's context window is; pick a preset that matches it (/memory budget)", modelName(info.ChatModel))
		}
		return budgetFor(info.ChatWindow), "fit " + modelName(info.ChatModel) + " (" + kTokens(info.ChatWindow) + " context)", nil
	}
	if name == "default" {
		name = "standard"
	}
	var names []string
	for _, p := range budgetPresets {
		if p.id == name {
			return p.budget, strings.ToLower(p.name), nil
		}
		names = append(names, p.id)
	}
	return MemoryBudget{}, "", fmt.Errorf("unknown budget %q: use fit, %s or custom", name, strings.Join(names, ", "))
}

func (m *model) budgetForm() tea.Cmd {
	m.note(toneInfo, "Reading the memory setup…")
	return m.loadMemory(func(m *model, info MemoryInfo) tea.Cmd {
		b := info.Budget
		help := "Token counts are estimates (about 4 characters each). A conversation peaks near 1.2 × (observe + reflect)."
		if info.ChatWindow > 0 {
			help += fmt.Sprintf(" %s has a %s context window.", modelName(info.ChatModel), kTokens(info.ChatWindow))
		}
		f := newForm("Custom context budget", help, []Field{
			{Key: "observe", Label: "Notes past (tokens)", Hint: "recent messages above this are replaced by notes", Default: strconv.Itoa(b.ObserveAt)},
			{Key: "reflect", Label: "Condense notes past (tokens)", Hint: "notes above this are rewritten shorter", Default: strconv.Itoa(b.ReflectAt)},
			{Key: "buffer", Label: "Write notes every (tokens)", Hint: "in the background; -1 = only when needed", Default: strconv.Itoa(b.BufferEvery)},
			{Key: "keep", Label: "Keep word for word (tokens)", Hint: "newest messages never replaced by notes", Default: strconv.Itoa(b.KeepRecent)},
		}, func(v map[string]string) tea.Cmd {
			return func() tea.Msg {
				nb, err := parseBudget(v)
				if err == nil {
					err = m.ctl.SetMemoryBudget(nb)
				}
				if err != nil {
					return opDoneMsg{err: err}
				}
				return opDoneMsg{then: func(m *model) tea.Cmd {
					m.note(toneOK, "Context budget saved: "+budgetSummary(nb)+".")
					return nil
				}}
			}
		})
		f.submitText = "saving…"
		m.dlg = f
		return nil
	})
}

func parseBudget(v map[string]string) (MemoryBudget, error) {
	var b MemoryBudget
	for _, f := range []struct {
		key, label string
		dst        *int
	}{
		{"observe", "notes past", &b.ObserveAt},
		{"reflect", "condense notes past", &b.ReflectAt},
		{"buffer", "write notes every", &b.BufferEvery},
		{"keep", "keep word for word", &b.KeepRecent},
	} {
		n, err := parseTokens(v[f.key])
		if err != nil {
			return b, fmt.Errorf("%s: %v", f.label, err)
		}
		*f.dst = n
	}
	return b, nil
}

// parseTokens reads "30000", "30k" or "30,000".
func parseTokens(s string) (int, error) {
	s = strings.ToLower(strings.ReplaceAll(strings.TrimSpace(s), ",", ""))
	mult := 1
	if before, ok := strings.CutSuffix(s, "k"); ok {
		s, mult = before, 1000
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || s == "" {
		return 0, fmt.Errorf("%q is not a number of tokens", s)
	}
	return int(f * float64(mult)), nil
}

// ---- learning ----

func learningSummary(l LearningSettings) string {
	if !l.Enabled {
		return "off"
	}
	skills := "skills on"
	if !l.Skills {
		skills = "skills off"
	}
	return fmt.Sprintf("on · reviews a conversation after %d min quiet · %s", l.IdleMinutes, skills)
}

func (m *model) learningForm() tea.Cmd {
	m.note(toneInfo, "Reading the memory setup…")
	return m.loadMemory(func(m *model, info MemoryInfo) tea.Cmd {
		l := info.Learning
		f := newForm("Learning", "After a conversation goes quiet, your assistant reviews it: it updates your profile, "+
			"saves memories and lessons, and can save reusable procedures as skills.", []Field{
			{Key: "enabled", Label: "Learn from conversations", Hint: "on or off", Default: onOff(l.Enabled)},
			{Key: "idle", Label: "Review after quiet (minutes)", Hint: "how long a conversation must be quiet first", Default: strconv.Itoa(l.IdleMinutes)},
			{Key: "skills", Label: "Save skills", Hint: "on or off: let it write reusable procedures", Default: onOff(l.Skills)},
		}, func(v map[string]string) tea.Cmd {
			return func() tea.Msg {
				ls, err := parseLearning(v)
				if err == nil {
					err = m.ctl.SetLearning(ls)
				}
				if err != nil {
					return opDoneMsg{err: err}
				}
				return opDoneMsg{then: func(m *model) tea.Cmd {
					m.note(toneOK, "Learning: "+learningSummary(ls)+".")
					return nil
				}}
			}
		})
		f.submitText = "saving…"
		m.dlg = f
		return nil
	})
}

func (m *model) toggleLearning(on bool) tea.Cmd {
	return m.background(45*time.Second, func(ctx context.Context) tea.Msg {
		info, err := m.ctl.Memory(ctx)
		if err == nil {
			l := info.Learning
			l.Enabled = on
			if l.IdleMinutes <= 0 {
				l.IdleMinutes = 10
			}
			err = m.ctl.SetLearning(l)
			info.Learning = l
		}
		return callMsg{fn: func(m *model) tea.Cmd {
			if err != nil {
				m.note(toneErr, err.Error())
				return nil
			}
			m.note(toneOK, "Learning: "+learningSummary(info.Learning)+".")
			return nil
		}}
	})
}

func parseLearning(v map[string]string) (LearningSettings, error) {
	var l LearningSettings
	var err error
	if l.Enabled, err = parseOnOff(v["enabled"]); err != nil {
		return l, fmt.Errorf("learn from conversations: %v", err)
	}
	if l.Skills, err = parseOnOff(v["skills"]); err != nil {
		return l, fmt.Errorf("save skills: %v", err)
	}
	if l.IdleMinutes, err = strconv.Atoi(strings.TrimSpace(v["idle"])); err != nil {
		return l, fmt.Errorf("review after: %q is not a number of minutes", v["idle"])
	}
	return l, nil
}

func parseOnOff(s string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "on", "yes", "y", "true", "1":
		return true, nil
	case "off", "no", "n", "false", "0":
		return false, nil
	}
	return false, fmt.Errorf("say on or off, not %q", s)
}

func onOff(b bool) string {
	if b {
		return "on"
	}
	return "off"
}

// ---- formatting ----

func conversationSummary(c ConversationMemory) string {
	s := fmt.Sprintf("this conversation: %s tokens word for word", kTokens(c.LiveTokens))
	if c.NoteBlocks > 0 {
		s += fmt.Sprintf(" + %s of notes", kTokens(c.NoteTokens))
	}
	return s
}

func withWindow(ref string, window int) string {
	if ref == "" {
		return "none set (/model)"
	}
	return ref + windowSuffix(window)
}

func windowSuffix(window int) string {
	if window <= 0 {
		return ""
	}
	return " (" + kTokens(window) + " context)"
}

// modelName is the model part of a ref, for short labels.
func modelName(ref string) string {
	if i := strings.Index(ref, " → "); i >= 0 {
		ref = ref[i+len(" → "):]
	}
	if ref == "" {
		return "the chat model"
	}
	if i := strings.LastIndex(ref, "/"); i >= 0 && i < len(ref)-1 {
		return ref[i+1:]
	}
	return ref
}

// kTokens renders a token count compactly: 950, 6k, 12.5k, 1.0M.
func kTokens(n int) string {
	switch {
	case n < 0:
		return strconv.Itoa(n)
	case n < 1000:
		return strconv.Itoa(n)
	case n >= 1_000_000:
		return fmt.Sprintf("%.1fM", float64(n)/1e6)
	case n%1000 == 0:
		return strconv.Itoa(n/1000) + "k"
	}
	return strings.TrimSuffix(fmt.Sprintf("%.1f", float64(n)/1000), ".0") + "k"
}

func thousands(n int) string {
	s := strconv.Itoa(n)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}
