package tui

import (
	"context"
	"errors"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
)

// fakeMemory backs the memory methods of fakeControl.
type fakeMemory struct {
	info     MemoryInfo
	setModel []string
}

var memoryOf = map[*fakeControl]*fakeMemory{}

func (f *fakeControl) mem() *fakeMemory {
	if memoryOf[f] == nil {
		memoryOf[f] = &fakeMemory{info: MemoryInfo{
			ChatModel: "nvidia/meta/llama-3.3-70b-instruct", ChatWindow: 128_000, ModelWindow: 128_000,
			Budget:   presetBudget(30_000, 40_000),
			Learning: LearningSettings{Enabled: true, IdleMinutes: 10, Skills: true},
			Memories: 12, ProfileSize: 2400, ProfileMax: 8000,
			Conversation: ConversationMemory{LiveTokens: 12_300, NoteTokens: 4100, NoteBlocks: 3, PendingBlocks: 1,
				Task: "Migration paused at step 4"},
		}}
	}
	return memoryOf[f]
}

func (f *fakeControl) Memory(context.Context) (MemoryInfo, error) { return f.mem().info, nil }
func (f *fakeControl) SetMemoryModel(ref string) error {
	if ref == "bad/model" {
		return errors.New("unknown provider")
	}
	f.mem().setModel = append(f.mem().setModel, ref)
	f.mem().info.Model, f.mem().info.Resolved = ref, ref
	return nil
}
func (f *fakeControl) SetMemoryBudget(b MemoryBudget) error {
	if b.KeepRecent >= b.ObserveAt {
		return errors.New("keep recent must be below observe at")
	}
	f.mem().info.Budget = b
	return nil
}
func (f *fakeControl) SetLearning(l LearningSettings) error {
	f.mem().info.Learning = l
	return nil
}

func memModel(t *testing.T) (*model, *fakeControl) {
	t.Helper()
	ctl := &fakeControl{connected: map[string]bool{"nvidia": true}, model: "nvidia/x", channels: map[string]map[string]string{}}
	t.Cleanup(func() { delete(memoryOf, ctl) })
	m := newModel(context.Background(), Info{Name: "Chewe"}, ctl, func(string, []string, bool) {})
	m.Update(tea.WindowSizeMsg{Width: 100, Height: 32})
	return m, ctl
}

func typeCommand(m *model, line string) {
	m.ta.SetValue(line)
	_, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	run(m, cmd)
}

func lastNote(m *model) string {
	if len(m.entries) == 0 {
		return ""
	}
	return m.entries[len(m.entries)-1].text
}

func TestMemoryMenuAndStatus(t *testing.T) {
	m, _ := memModel(t)
	typeCommand(m, "/memory")
	pk, ok := m.dlg.(*picker)
	if !ok || len(pk.items) != 4 {
		t.Fatalf("expected the memory menu, got %T", m.dlg)
	}
	checkFits(t, "memory menu", frame(m), 100, 32)
	f := plainFrame(m)
	for _, want := range []string{"Memory model", "Context budget", "Learning", "same as the chat model (128k context)", "notes past 30k"} {
		if !strings.Contains(f, want) {
			t.Fatalf("menu lacks %q:\n%s", want, f)
		}
	}
	press(m, "enter") // Status
	if m.dlg != nil {
		t.Fatalf("status should close the menu, got %T", m.dlg)
	}
	got := lastNote(m)
	for _, want := range []string{"Memory model", "12.3k tokens", "3 blocks, 4.1k tokens", "1 more written ahead", "Migration paused at step 4", "2,400 / 8,000"} {
		if !strings.Contains(got, want) {
			t.Fatalf("status lacks %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "⚠") {
		t.Fatalf("a sound setup should have no warnings:\n%s", got)
	}
}

func TestMemoryStatusWarns(t *testing.T) {
	m, ctl := memModel(t)
	ctl.mem().info.ModelWindow = 32_000
	ctl.mem().info.Model = "ollama/llama3"
	ctl.mem().info.ChatWindow = 32_000
	ctl.mem().info.Learning.Enabled = false
	typeCommand(m, "/memory status")
	got := lastNote(m)
	for _, want := range []string{"memory model's context (32k) is small", "may not fit the chat model's 32k context", "Learning is off"} {
		if !strings.Contains(got, want) {
			t.Fatalf("status lacks warning %q:\n%s", want, got)
		}
	}
}

func TestMemoryModelPicker(t *testing.T) {
	m, ctl := memModel(t)
	typeCommand(m, "/memory model")
	pk, ok := m.dlg.(*picker)
	if !ok {
		t.Fatalf("expected the model picker, got %T", m.dlg)
	}
	if len(pk.items) != 4 || pk.items[0].value != chatModelChoice || pk.items[0].badge != "current" {
		t.Fatalf("items: %+v", pk.items)
	}
	press(m, "qwen")
	press(m, "enter")
	if got := ctl.mem().setModel; len(got) != 1 || got[0] != "nvidia/qwen/qwen3-235b" || m.dlg != nil {
		t.Fatalf("set %v, dlg %T", got, m.dlg)
	}
	if !strings.Contains(lastNote(m), "Memory model is now nvidia/qwen/qwen3-235b") {
		t.Fatalf("note: %s", lastNote(m))
	}

	// Back to the chat model, directly.
	typeCommand(m, "/memory model chat")
	if got := ctl.mem().setModel; got[len(got)-1] != "" {
		t.Fatalf("set %v", got)
	}
	typeCommand(m, "/memory model bad/model")
	if !strings.Contains(lastNote(m), "Can't use bad/model") {
		t.Fatalf("note: %s", lastNote(m))
	}
}

func TestMemoryBudgetPresetsFitAndCustom(t *testing.T) {
	m, ctl := memModel(t)
	typeCommand(m, "/memory budget")
	pk, ok := m.dlg.(*picker)
	if !ok {
		t.Fatalf("expected the budget picker, got %T", m.dlg)
	}
	if pk.items[0].value != "fit" || !strings.Contains(pk.items[0].detail, "128k context") {
		t.Fatalf("first item should fit the chat model: %+v", pk.items[0])
	}
	checkFits(t, "budget picker", frame(m), 100, 32)
	press(m, "small")
	press(m, "enter")
	if b := ctl.mem().info.Budget; b != presetBudget(6_000, 8_000) || m.dlg != nil {
		t.Fatalf("budget %+v dlg %T", b, m.dlg)
	}

	typeCommand(m, "/memory budget fit")
	if b := ctl.mem().info.Budget; b != budgetFor(128_000) {
		t.Fatalf("fit: %+v", b)
	}
	typeCommand(m, "/memory budget enormous")
	if !strings.Contains(lastNote(m), "unknown budget") {
		t.Fatalf("note: %s", lastNote(m))
	}

	// Custom: the form starts from the current values; errors keep it open.
	typeCommand(m, "/memory budget custom")
	fm, ok := m.dlg.(*form)
	if !ok || fm.inputs[0].Value() != itoa(budgetFor(128_000).ObserveAt) {
		t.Fatalf("expected the custom form with current values, got %T", m.dlg)
	}
	fm.inputs[0].SetValue("20k")
	fm.inputs[3].SetValue("25000")
	fm.setFocus(3)
	press(m, "enter")
	if m.dlg != fm || !strings.Contains(plainFrame(m), "keep recent must be below") {
		t.Fatalf("invalid budget should keep the form open:\n%s", plainFrame(m))
	}
	fm.inputs[3].SetValue("4k")
	press(m, "enter")
	if b := ctl.mem().info.Budget; b.ObserveAt != 20_000 || b.KeepRecent != 4000 || m.dlg != nil {
		t.Fatalf("custom budget %+v dlg %T", b, m.dlg)
	}
}

func TestMemoryLearning(t *testing.T) {
	m, ctl := memModel(t)
	typeCommand(m, "/memory learning off")
	if ctl.mem().info.Learning.Enabled || !strings.Contains(lastNote(m), "Learning: off") {
		t.Fatalf("learning %+v note %s", ctl.mem().info.Learning, lastNote(m))
	}
	typeCommand(m, "/memory learning")
	fm, ok := m.dlg.(*form)
	if !ok || fm.inputs[0].Value() != "off" || fm.inputs[1].Value() != "10" {
		t.Fatalf("expected the learning form with current values, got %T", m.dlg)
	}
	fm.inputs[0].SetValue("maybe")
	fm.setFocus(2)
	press(m, "enter")
	if m.dlg != fm || !strings.Contains(plainFrame(m), "say on or off") {
		t.Fatalf("bad value should keep the form open:\n%s", plainFrame(m))
	}
	fm.inputs[0].SetValue("on")
	fm.inputs[1].SetValue("30")
	fm.inputs[2].SetValue("off")
	press(m, "enter")
	if l := ctl.mem().info.Learning; !l.Enabled || l.IdleMinutes != 30 || l.Skills || m.dlg != nil {
		t.Fatalf("learning %+v dlg %T", l, m.dlg)
	}
}

func TestBudgetHelpers(t *testing.T) {
	if b := budgetFor(128_000); b.ObserveAt != 25_500 || b.ReflectAt != 32_000 || b.KeepRecent != b.ObserveAt/5 {
		t.Fatalf("128k: %+v", b)
	}
	if b := budgetFor(1_000_000); b.ObserveAt != 40_000 || b.ReflectAt != 50_000 {
		t.Fatalf("1M is capped: %+v", b)
	}
	if b := budgetFor(8_000); b.ObserveAt < 1000 {
		t.Fatalf("8k: %+v", b)
	}
	for in, want := range map[string]int{"30000": 30000, "30k": 30000, "12.5k": 12500, "30,000": 30000, "-1": -1} {
		if got, err := parseTokens(in); err != nil || got != want {
			t.Errorf("parseTokens(%q) = %d, %v", in, got, err)
		}
	}
	if _, err := parseTokens("lots"); err == nil {
		t.Error("parseTokens should reject words")
	}
	for n, want := range map[int]string{950: "950", 6000: "6k", 12_300: "12.3k", 128_000: "128k", 1_000_000: "1.0M"} {
		if got := kTokens(n); got != want {
			t.Errorf("kTokens(%d) = %q, want %q", n, got, want)
		}
	}
}
