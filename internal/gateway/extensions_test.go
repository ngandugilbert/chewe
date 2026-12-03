package gateway

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/chewe-ai/chewe/internal/channel"
)

type fakeExtensions struct{ skillsArgs, pluginsArgs []string }

func (f *fakeExtensions) SkillsCommand(_ context.Context, args string) string {
	f.skillsArgs = append(f.skillsArgs, args)
	return "skills reply"
}

func (f *fakeExtensions) PluginsCommand(_ context.Context, args string) string {
	f.pluginsArgs = append(f.pluginsArgs, args)
	return "plugins reply"
}

func (f *fakeExtensions) Expand(name, args string) (string, bool) {
	if name == "weekly-review" || name == "git:commit" {
		return "EXPANDED " + name + " [" + args + "]", true
	}
	return "", false
}

func TestSkillAndPluginCommands(t *testing.T) {
	g, model, ch, _, ctx := newFileGateway(t)
	ext := &fakeExtensions{}
	g.Extensions = ext
	owner := channel.Inbound{Channel: "cli", ChatID: "c", UserID: "me", IsDM: true}

	send := func(text string) {
		in := owner
		in.Text = text
		g.OnMessage(ctx, in)
	}
	send("/skills show pdf")
	send("!plugins install o/r")
	if strings.Join(ext.skillsArgs, "|") != "show pdf" || strings.Join(ext.pluginsArgs, "|") != "install o/r" {
		t.Fatalf("args: %v %v", ext.skillsArgs, ext.pluginsArgs)
	}

	// A skill command reaches the model expanded; a path does not.
	send("/weekly-review plan it")
	g.WaitIdle()
	send("/git:commit")
	g.WaitIdle()
	send("/usr/bin is a path")
	g.WaitIdle()
	model.mu.Lock()
	var got []string
	for _, r := range model.reqs {
		got = append(got, userText(r[len(r)-1].TextContent()))
	}
	model.mu.Unlock()
	want := []string{"EXPANDED weekly-review [plan it]", "EXPANDED git:commit []", "/usr/bin is a path"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("model saw %q", got)
	}

	// Strangers can't run skills: their text goes through unchanged.
	g.SetPolicy("cli", ChannelPolicy{Owners: []string{"me"}, DMPolicy: PolicyOpen})
	stranger := channel.Inbound{Channel: "cli", ChatID: "s", UserID: "guest", IsDM: true, Text: "/weekly-review"}
	g.OnMessage(ctx, stranger)
	stranger.Text = "/skills"
	g.OnMessage(ctx, stranger)
	g.WaitIdle()
	time.Sleep(20 * time.Millisecond)
	model.mu.Lock()
	last := model.reqs[len(model.reqs)-1]
	model.mu.Unlock()
	if txt := userText(last[len(last)-1].TextContent()); txt != "/weekly-review" {
		t.Errorf("stranger's skill command was expanded: %q", txt)
	}
	if len(ext.skillsArgs) != 1 {
		t.Error("a stranger ran /skills")
	}
	ch.mu.Lock()
	defer ch.mu.Unlock()
	if !strings.Contains(strings.Join(ch.events, "\n"), "only available to my owner") {
		t.Errorf("no refusal sent: %v", ch.events)
	}
}

// userText drops the turn context the harness puts before the message.
func userText(s string) string {
	if _, after, ok := strings.Cut(s, "</turn_context>"); ok {
		return strings.TrimSpace(after)
	}
	return s
}

func TestParseCommandKnowsSkillsAndPlugins(t *testing.T) {
	for _, in := range []string{"/skills", "!plugins browse"} {
		if _, _, ok := parseCommand(in); !ok {
			t.Errorf("%q not recognised", in)
		}
	}
}
