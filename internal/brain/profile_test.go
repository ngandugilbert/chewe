package brain

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/chewe-ai/chewe/internal/llm"
	"github.com/chewe-ai/chewe/internal/store"
	"github.com/chewe-ai/chewe/internal/tools"
)

func TestEditSection(t *testing.T) {
	b, _ := newBrain(t)
	ws := b.ws
	if !ws.IsBlank(UserFile) {
		t.Fatal("a fresh profile should be blank")
	}
	edit := func(section, mode, content string) string {
		t.Helper()
		out, err := ws.EditSection(SectionEdit{File: UserFile, Section: section, Mode: mode, Content: content})
		if err != nil {
			t.Fatalf("%s %s: %v", mode, section, err)
		}
		return out
	}
	edit("Basics", EditAppend, "- Name: Gilbert\n- Lives in Lusaka, Zambia")
	edit("basics", EditAppend, "- Name: Gilbert\n- Timezone: CAT (UTC+2)") // duplicate line skipped, heading matched case-insensitively
	if got := edit("Basics", EditRemove, "lusaka"); strings.Contains(got, "Lusaka") || !strings.Contains(got, "Timezone") {
		t.Fatalf("remove: %q", got)
	}
	edit("Hobbies", EditAppend, "- Chess") // new section
	edit("Work", EditReplace, "- Software engineer")

	raw := ws.Read(UserFile)
	if strings.Count(raw, "Name: Gilbert") != 1 || !strings.Contains(raw, "## Hobbies\n- Chess") ||
		!strings.Contains(raw, "<!--") || !strings.Contains(raw, "## People") {
		t.Fatalf("file:\n%s", raw)
	}
	if ws.IsBlank(UserFile) {
		t.Fatal("profile with content reported blank")
	}
	prompt := ws.ForPrompt(UserFile)
	if strings.Contains(prompt, "<!--") || strings.Contains(prompt, "## People") || !strings.Contains(prompt, "## Work\n- Software engineer") {
		t.Fatalf("prompt view keeps comments or empty sections:\n%s", prompt)
	}
	if out := edit("Hobbies", EditRemove, ""); out != "(section removed)" || strings.Contains(ws.Read(UserFile), "Hobbies") {
		t.Fatal("section not removed")
	}

	// Every change keeps the previous version.
	hist, _ := filepath.Glob(filepath.Join(ws.Root, ".history", "USER-*.md"))
	if len(hist) < 4 {
		t.Fatalf("history: %v", hist)
	}

	// Errors: unknown mode, missing section, size limit.
	for _, e := range []SectionEdit{
		{File: UserFile, Section: "Basics", Mode: "shout", Content: "x"},
		{File: UserFile, Section: "", Mode: EditAppend, Content: "x"},
		{File: UserFile, Section: "Nope", Mode: EditRemove, Content: "x"},
		{File: UserFile, Section: "Notes", Mode: EditAppend, Content: manyLines(600)},
	} {
		if _, err := ws.EditSection(e); err == nil {
			t.Errorf("expected an error for %+v", e.Mode)
		}
	}
}

func TestLegacyDefaultsAreUpgradedButEditsKept(t *testing.T) {
	dir := t.TempDir()
	ws := &Workspace{Root: dir}
	_ = os.WriteFile(filepath.Join(dir, AgentsFile), []byte(legacyAgentsV1), 0o600)
	_ = os.WriteFile(filepath.Join(dir, UserFile), []byte(legacyUserV1+"\nI'm Gilbert.\n"), 0o600) // edited: keep
	if err := ws.Ensure("Test"); err != nil {
		t.Fatal(err)
	}
	if ws.Read(AgentsFile) != strings.TrimSpace(defaultAgents) {
		t.Fatal("untouched AGENTS.md was not upgraded")
	}
	if !strings.Contains(ws.Read(UserFile), "I'm Gilbert.") {
		t.Fatal("an edited USER.md was overwritten")
	}
	if hist, _ := filepath.Glob(filepath.Join(dir, ".history", "AGENTS-*.md")); len(hist) != 1 {
		t.Fatalf("no backup of the old AGENTS.md: %v", hist)
	}
}

func TestSystemPromptOrganisesKnowledge(t *testing.T) {
	b, _ := newBrain(t)
	ctx := context.Background()
	owner := joinBlocks(b.System(ctx, tools.Caller{IsOwner: true}))
	for _, want := range []string{"<how_you_keep_knowledge>", "profile_update", "(empty: you don't know your owner yet.)", "<soul>", "<standing_instructions>"} {
		if !strings.Contains(owner, want) {
			t.Errorf("owner prompt lacks %q", want)
		}
	}
	if strings.Contains(owner, "<!--") {
		t.Error("guidance comments for the owner reach the model")
	}

	if _, err := b.ws.EditSection(SectionEdit{File: UserFile, Section: "Basics", Mode: EditAppend, Content: "- Name: Gilbert"}); err != nil {
		t.Fatal(err)
	}
	owner = joinBlocks(b.System(ctx, tools.Caller{IsOwner: true}))
	stranger := joinBlocks(b.System(ctx, tools.Caller{IsOwner: false}))
	if !strings.Contains(owner, "- Name: Gilbert") || strings.Contains(owner, "(empty") {
		t.Fatal("profile content missing from the owner prompt")
	}
	if strings.Contains(stranger, "Gilbert") || strings.Contains(stranger, "how_you_keep_knowledge") {
		t.Fatal("the profile leaks to strangers")
	}
}

func runTool(t *testing.T, b *Brain, name string, args any) (string, error) {
	t.Helper()
	raw, _ := json.Marshal(args)
	for _, tl := range b.Tools() {
		if tl.Spec().Name == name {
			return tl.Run(context.Background(), tools.Call{Args: raw, Caller: tools.Caller{IsOwner: true, Channel: "cli"}})
		}
	}
	t.Fatalf("no tool %s", name)
	return "", nil
}

func TestProfileToolAndMemoryBoundary(t *testing.T) {
	b, st := newBrain(t)
	out, err := runTool(t, b, "profile_update", map[string]string{"file": "user", "section": "Work", "mode": "append",
		"content": "- Founder of Chewe AI, building a personal assistant in Go"})
	if err != nil || !strings.Contains(out, "Founder of Chewe AI") {
		t.Fatalf("profile_update: %q %v", out, err)
	}
	// The same fact as a memory is refused: it lives in the profile.
	out, _ = runTool(t, b, "memory_save", map[string]string{"kind": "fact", "content": "Founder of Chewe AI, building a personal assistant in Go"})
	if !strings.Contains(out, "not saved") {
		t.Fatalf("duplicate of the profile was saved: %q", out)
	}
	// A specific detail is fine.
	out, _ = runTool(t, b, "memory_save", map[string]string{"kind": "fact", "content": "The Chewe TUI supports twelve colour themes"})
	if !strings.Contains(out, "saved memory") {
		t.Fatalf("detail not saved: %q", out)
	}
	if ms, _ := st.ListMemories(context.Background(), "", 10); len(ms) != 1 {
		t.Fatalf("memories: %+v", ms)
	}
	if _, err := runTool(t, b, "profile_update", map[string]string{"file": "secrets", "section": "x", "mode": "append", "content": "y"}); err == nil {
		t.Fatal("unknown file accepted")
	}
	out, err = runTool(t, b, "profile_update", map[string]string{"file": "soul", "section": "Voice", "mode": "append", "content": "- Be brief and dry-humoured"})
	if err != nil || !strings.Contains(b.ws.Read(SoulFile), "## Voice") {
		t.Fatalf("soul: %q %v", out, err)
	}
}

func TestReflectionUpdatesProfile(t *testing.T) {
	b, st := newBrain(t)
	ctx := context.Background()
	sess, _ := st.EnsureSession(ctx, store.Session{ID: "s", Channel: "cli", ChatID: "t", UserID: "local"})
	st.AppendMessage(ctx, sess.ID, userMsg("I'm Gilbert, I live in Lusaka. Working on the payments API for Zamtel this week."))
	st.AppendMessage(ctx, sess.ID, assistantMsg("Nice to meet you, Gilbert."))
	model := &cannedModel{reply: `{"profile":[{"section":"Basics","mode":"append","content":"- Name: Gilbert\n- Lives in Lusaka"}],
	  "memories":[{"op":"add","kind":"fact","content":"Name: Gilbert"},{"op":"add","kind":"fact","content":"Gilbert is building a payments API for Zamtel"}]}`}
	l := &Learner{Brain: b, Store: st, Provider: model, Model: "m", Log: b.log}
	if err := l.ReflectSession(ctx, sess.ID); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(b.ws.Read(UserFile), "- Lives in Lusaka") {
		t.Fatalf("profile:\n%s", b.ws.Read(UserFile))
	}
	ms, _ := st.ListMemories(ctx, "", 10)
	if len(ms) != 1 || !strings.Contains(ms[0].Content, "Zamtel") {
		t.Fatalf("memories (the profile duplicate must be skipped): %+v", ms)
	}
}

func TestConsolidateMovesProfileFactsOutOfMemory(t *testing.T) {
	b, st := newBrain(t)
	ctx := context.Background()
	name, _ := st.AddMemory(ctx, store.Memory{Kind: store.KindFact, Content: "The owner's name is Gilbert Ngandu", Confidence: 0.9})
	city, _ := st.AddMemory(ctx, store.Memory{Kind: store.KindFact, Content: "Gilbert lives in Lusaka", Confidence: 0.9})
	detail, _ := st.AddMemory(ctx, store.Memory{Kind: store.KindFact, Content: "Zamtel API uses OAuth client credentials", Confidence: 0.9})
	dupe, _ := st.AddMemory(ctx, store.Memory{Kind: store.KindFact, Content: "Zamtel API auth is OAuth", Confidence: 0.7})

	model := &cannedModel{reply: `{"profile":[{"section":"Basics","mode":"replace","content":"- Name: Gilbert Ngandu\n- Lives in Lusaka, Zambia"}],
	  "memories":[{"op":"forget","id":` + itoa(name) + `},{"op":"forget","id":` + itoa(city) + `},
	              {"op":"update","id":` + itoa(detail) + `,"content":"The Zamtel API uses OAuth client-credentials auth"},
	              {"op":"forget","id":` + itoa(dupe) + `},{"op":"forget","id":99999}]}`}
	l := &Learner{Brain: b, Store: st, Provider: model, Model: "m", Log: b.log}
	l.MaybeConsolidate(ctx)

	if !strings.Contains(model.seen, "Gilbert lives in Lusaka") || !strings.Contains(model.seen, "<profile>") {
		t.Fatalf("prompt: %s", model.seen)
	}
	if !strings.Contains(b.ws.Read(UserFile), "- Name: Gilbert Ngandu") {
		t.Fatalf("profile:\n%s", b.ws.Read(UserFile))
	}
	ms, _ := st.ListMemories(ctx, "", 10)
	if len(ms) != 1 || ms[0].ID != detail || !strings.Contains(ms[0].Content, "client-credentials") {
		t.Fatalf("memories: %+v", ms)
	}
	// It ran: nothing again until something changes and a day passes.
	model.seen = ""
	l.MaybeConsolidate(ctx)
	if model.seen != "" {
		t.Fatal("consolidated twice in a row")
	}
	if last, _ := st.GetTime(ctx, consolidatedKey); time.Since(last) > time.Minute {
		t.Fatalf("last run not recorded: %v", last)
	}
}

func userMsg(s string) llm.Message { return llm.UserText(s) }
func assistantMsg(s string) llm.Message {
	return llm.Message{Role: llm.RoleAssistant, Parts: []llm.Part{llm.Text(s)}}
}

func manyLines(n int) string {
	var b strings.Builder
	for i := range n {
		fmt.Fprintf(&b, "- detail number %d\n", i)
	}
	return b.String()
}

func TestSaveVersionNeverOverwrites(t *testing.T) {
	dir := t.TempDir()
	for i := range 25 { // far faster than one per millisecond
		if err := saveVersion(dir, "USER", []byte{byte('a' + i)}); err != nil {
			t.Fatal(err)
		}
	}
	files, _ := filepath.Glob(filepath.Join(dir, "USER-*.md"))
	if len(files) != 25 {
		t.Fatalf("want 25 versions, got %d", len(files))
	}
	sort.Strings(files)
	for i, f := range files { // names sort in the order they were saved
		if b, _ := os.ReadFile(f); len(b) != 1 || b[0] != byte('a'+i) {
			t.Fatalf("%s holds %q, want %q", f, b, string(rune('a'+i)))
		}
	}
}
