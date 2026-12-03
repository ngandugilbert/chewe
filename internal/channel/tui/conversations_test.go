package tui

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/chewe-ai/chewe/internal/harness"
	"github.com/chewe-ai/chewe/internal/llm"
)

func tm(id int64, m llm.Message) TranscriptMessage {
	return TranscriptMessage{ID: id, Message: m, At: time.Now()}
}

func sampleTranscript() []TranscriptMessage {
	return []TranscriptMessage{
		tm(1, llm.Message{Role: llm.RoleUser, Parts: []llm.Part{
			llm.Text("[attachment: plan.pdf — application/pdf, 20 KB — saved in the workspace as attachments/x/plan.pdf]"),
			{Kind: llm.PartDocument, Name: "plan.pdf"},
			llm.Text("plan a trip to Lisbon"),
		}}),
		tm(2, llm.Message{Role: llm.RoleAssistant, Parts: []llm.Part{
			llm.Text("Let me check the weather."),
			{Kind: llm.PartToolCall, ToolCallID: "c1", ToolName: "web_search"},
		}}),
		tm(3, llm.Message{Role: llm.RoleUser, Parts: []llm.Part{{Kind: llm.PartToolResult, ToolCallID: "c1", Text: "timeout", IsError: true}}}),
		tm(4, llm.Message{Role: llm.RoleAssistant, Parts: []llm.Part{llm.Text("Lisbon is lovely in May.")}}),
		tm(5, llm.Message{Role: llm.RoleUser, Parts: []llm.Part{llm.Text(harness.ContextTag + " Now: Thu 3 Dec </turn_context>"), llm.Text("make it a week")}}),
		tm(6, llm.Message{Role: llm.RoleAssistant, Parts: []llm.Part{llm.Text("Day one: Alfama…\n\n" + harness.InterruptedMark)}}),
	}
}

func TestInterruptedMarkMatchesHarness(t *testing.T) {
	if interruptedMark != harness.InterruptedMark {
		t.Fatalf("%q != %q", interruptedMark, harness.InterruptedMark)
	}
}

func TestTranscriptEntries(t *testing.T) {
	es := transcriptEntries(sampleTranscript())
	var got []string
	for _, e := range es {
		got = append(got, [...]string{"user", "agent", "system", "tool", "stopped", "file"}[e.kind]+":"+e.text)
	}
	want := []string{"user:plan a trip to Lisbon", "agent:Let me check the weather.", "tool:web_search",
		"agent:Lisbon is lovely in May.", "user:make it a week", "agent:Day one: Alfama…", "stopped:stopped"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("got  %v\nwant %v", got, want)
	}
	if len(es[0].files) != 1 || es[0].files[0] != "plan.pdf" {
		t.Fatalf("files: %v", es[0].files)
	}
	if es[2].state != toolFailed {
		t.Fatal("failed tool not marked")
	}
}

func convModel(t *testing.T, ctl *fakeControl) *model {
	t.Helper()
	m := newModel(context.Background(), Info{Name: "Chewe"}, ctl, func(string, []string, bool) {})
	m.Update(tea.WindowSizeMsg{Width: 100, Height: 32})
	run(m, m.Init())
	return m
}

func twoConversations() *fakeControl {
	trip := &fakeConv{id: "trip", title: "Lisbon trip", msgs: sampleTranscript()}
	old := &fakeConv{id: "taxes", title: "Tax questions", msgs: []TranscriptMessage{
		tm(10, llm.UserText("when are taxes due?")), tm(11, llm.Message{Role: llm.RoleAssistant, Parts: []llm.Part{llm.Text("April 30.")}})}}
	return &fakeControl{connected: map[string]bool{"nvidia": true}, model: "nvidia/x", channels: map[string]map[string]string{},
		convs: []*fakeConv{trip, old}, active: trip}
}

func TestLaunchContinuesTheConversation(t *testing.T) {
	m := convModel(t, twoConversations())
	f := plainFrame(m)
	for _, want := range []string{"make it a week", "Continuing “Lisbon trip”", "Lisbon trip ·"} {
		if !strings.Contains(f, want) {
			t.Fatalf("missing %q:\n%s", want, f)
		}
	}
	checkFits(t, "continued", frame(m), 100, 32)
}

func TestResumeSwitchesConversation(t *testing.T) {
	ctl := twoConversations()
	m := convModel(t, ctl)
	press(m, "/resume")
	press(m, "enter")
	pk, ok := m.dlg.(*picker)
	if !ok {
		t.Fatalf("no picker: %T", m.dlg)
	}
	checkFits(t, "resume picker", frame(m), 100, 32)
	if f := plainFrame(m); !strings.Contains(f, "Tax questions") || !strings.Contains(f, "current") {
		t.Fatalf("picker:\n%s", f)
	}
	_ = pk
	press(m, "tax")
	press(m, "enter")
	if ctl.active.id != "taxes" || m.dlg != nil {
		t.Fatalf("active=%s dlg=%T", ctl.active.id, m.dlg)
	}
	f := plainFrame(m)
	if !strings.Contains(f, "April 30.") || strings.Contains(f, "make it a week") || !strings.Contains(f, "Resumed “Tax questions”") {
		t.Fatalf("after resume:\n%s", f)
	}
}

func TestForkFromAnEarlierMessage(t *testing.T) {
	ctl := twoConversations()
	m := convModel(t, ctl)
	press(m, "/fork")
	press(m, "enter")
	if _, ok := m.dlg.(*picker); !ok {
		t.Fatalf("no picker: %T", m.dlg)
	}
	if f := plainFrame(m); !strings.Contains(f, "Everything so far") || !strings.Contains(f, "make it a week") {
		t.Fatalf("fork picker:\n%s", f)
	}
	press(m, "down") // newest prompt first: "make it a week"
	press(m, "enter")
	if ctl.active.id != "trip-fork" || len(ctl.convs[1].msgs) != 6 {
		t.Fatalf("fork: active=%s original=%d msgs", ctl.active.id, len(ctl.convs[1].msgs))
	}
	if m.ta.Value() != "make it a week" {
		t.Fatalf("input = %q", m.ta.Value())
	}
	f := plainFrame(m)
	if strings.Contains(f, "Day one") || !strings.Contains(f, "Lisbon is lovely") {
		t.Fatalf("fork transcript:\n%s", f)
	}
}

func TestNewAndDelete(t *testing.T) {
	ctl := twoConversations()
	m := convModel(t, ctl)
	press(m, "/new")
	press(m, "enter")
	if ctl.active.id != "new" || strings.Contains(plainFrame(m), "make it a week") {
		t.Fatalf("new: active=%s\n%s", ctl.active.id, plainFrame(m))
	}

	press(m, "/delete tax")
	press(m, "enter")
	press(m, "enter") // pick
	if _, ok := m.dlg.(*picker); !ok || !strings.Contains(plainFrame(m), "Keep it") {
		t.Fatalf("no confirmation:\n%s", plainFrame(m))
	}
	press(m, "enter") // "Keep it" is first: nothing happens
	if len(ctl.convs) != 3 {
		t.Fatal("deleted without confirmation")
	}
	press(m, "/delete tax")
	press(m, "enter")
	press(m, "enter")
	press(m, "down")
	press(m, "enter")
	if len(ctl.convs) != 2 || !strings.Contains(plainFrame(m), "Deleted “Tax questions”") {
		t.Fatalf("convs=%d\n%s", len(ctl.convs), plainFrame(m))
	}
}

func TestRename(t *testing.T) {
	ctl := twoConversations()
	m := convModel(t, ctl)
	press(m, "/rename Portugal in May")
	press(m, "enter")
	if ctl.active.title != "Portugal in May" || !strings.Contains(plainFrame(m), "Portugal in May ·") {
		t.Fatalf("title=%q\n%s", ctl.active.title, plainFrame(m))
	}
}

func TestProfileCommand(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "USER.md"), []byte("# About my owner\n\n<!-- guidance -->\n\n## Basics\n- Name: Gilbert\n"), 0o600)
	m := newModel(context.Background(), Info{Name: "Chewe", Workspace: dir}, nil, func(string, []string, bool) {})
	m.Update(tea.WindowSizeMsg{Width: 90, Height: 30})
	press(m, "/profile")
	press(m, "enter")
	f := plainFrame(m)
	if !strings.Contains(f, "Name: Gilbert") || strings.Contains(f, "guidance") || !strings.Contains(f, "USER.md") {
		t.Fatalf("frame:\n%s", f)
	}
}
