package gateway

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chewe-ai/chewe/internal/brain"
	"github.com/chewe-ai/chewe/internal/channel"
	"github.com/chewe-ai/chewe/internal/harness"
	"github.com/chewe-ai/chewe/internal/llm"
	"github.com/chewe-ai/chewe/internal/store"
	"github.com/chewe-ai/chewe/internal/tools"
)

// echoModel records requests and answers "ok". Title requests are answered
// with "Title: " and the first words of the message, and kept apart.
type echoModel struct {
	mu     sync.Mutex
	reqs   [][]llm.Message
	titles int
}

func (*echoModel) Name() string { return "m" }
func (e *echoModel) Stream(_ context.Context, req *llm.Request, on llm.EventFunc) (*llm.Response, error) {
	if len(req.System) > 0 && strings.Contains(req.System[0].Text, "You name conversations") {
		e.mu.Lock()
		e.titles++
		e.mu.Unlock()
		words := strings.Fields(req.Messages[0].TextContent())
		title := "Title: " + strings.Join(words[:min(3, len(words))], " ")
		return &llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Parts: []llm.Part{llm.Text(title)}}, StopReason: llm.StopEnd}, nil
	}
	e.mu.Lock()
	e.reqs = append(e.reqs, append([]llm.Message(nil), req.Messages...))
	e.mu.Unlock()
	on(llm.Event{Type: llm.EventTextDelta, Text: "ok"})
	return &llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Parts: []llm.Part{llm.Text("ok")}}, StopReason: llm.StopEnd, Provider: "m", Model: "x"}, nil
}

// fileChannel is a terminal channel that also receives files.
type fileChannel struct {
	termChannel
	files []channel.OutFile
}

func (c *fileChannel) SendFile(_ context.Context, _ channel.Target, f channel.OutFile, _ string) error {
	c.mu.Lock()
	c.files = append(c.files, f)
	c.mu.Unlock()
	return nil
}

func newFileGateway(t *testing.T) (*Gateway, *echoModel, *fileChannel, string, context.Context) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	ws := filepath.Join(dir, "ws")
	br, err := brain.New(brain.Config{Name: "Chewe"}, &brain.Workspace{Root: ws}, st, log)
	if err != nil {
		t.Fatal(err)
	}
	model := &echoModel{}
	router := llm.NewRouter(llm.RouterConfig{}, log, model)
	runner := harness.New(harness.Config{Model: "m/x"}, router, st, tools.NewRegistry(tools.Policy{}), br, log)
	ch := &fileChannel{}
	g := New(Config{Channels: map[string]ChannelPolicy{"cli": {Owners: []string{"me"}, DMPolicy: PolicyOwner}}, Concurrency: 2},
		runner, router, st, br, log, ch)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go g.Run(ctx)
	time.Sleep(30 * time.Millisecond)
	return g, model, ch, ws, ctx
}

func TestAttachmentsReachTheModelAndAreSaved(t *testing.T) {
	g, model, _, ws, ctx := newFileGateway(t)
	var fetched atomic.Int32
	att := channel.Attachment{Name: "todo.txt", MediaType: "text/plain", Fetch: func(context.Context) ([]byte, error) {
		fetched.Add(1)
		return []byte("buy milk"), nil
	}}

	// A stranger's file is never downloaded.
	g.OnMessage(ctx, channel.Inbound{Channel: "cli", ChatID: "terminal", UserID: "stranger", IsDM: true, Mentioned: true, Attachments: []channel.Attachment{att}})
	// The owner can send a file with no text at all.
	g.OnMessage(ctx, channel.Inbound{Channel: "cli", ChatID: "terminal", UserID: "me", IsDM: true, Mentioned: true, Attachments: []channel.Attachment{att}})

	waitFor(t, func() bool { model.mu.Lock(); defer model.mu.Unlock(); return len(model.reqs) >= 1 })
	if fetched.Load() != 1 {
		t.Fatalf("fetched %d times, want 1 (owner only)", fetched.Load())
	}
	model.mu.Lock()
	last := model.reqs[len(model.reqs)-1]
	model.mu.Unlock()
	text := last[len(last)-1].TextContent()
	if !strings.Contains(text, "buy milk") || !strings.Contains(text, "todo.txt") {
		t.Fatalf("model saw: %q", text)
	}
	matches, _ := filepath.Glob(filepath.Join(ws, "attachments", "*", "todo.txt"))
	if len(matches) != 1 {
		t.Fatalf("saved copies: %v", matches)
	}
}

func TestSendFileTool(t *testing.T) {
	g, _, ch, ws, ctx := newFileGateway(t)
	if err := os.MkdirAll(filepath.Join(ws, "out"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "out", "report.md"), []byte("# Report"), 0o600); err != nil {
		t.Fatal(err)
	}
	tool := g.FileTools()[0]
	caller := tools.Caller{Channel: "cli", ChatID: "terminal", UserID: "me", IsOwner: true}
	run := func(path string) (string, error) {
		return tool.Run(ctx, tools.Call{Caller: caller, Args: []byte(`{"path":"` + path + `","caption":"here"}`)})
	}
	if out, err := run("out/report.md"); err != nil || !strings.Contains(out, "report.md") {
		t.Fatalf("send: %q %v", out, err)
	}
	if len(ch.files) != 1 || string(ch.files[0].Data) != "# Report" || ch.files[0].MediaType == "" {
		t.Fatalf("files: %+v", ch.files)
	}
	if _, err := run("../secret.txt"); err == nil {
		t.Fatal("escaped the workspace")
	}
	if _, err := run("missing.txt"); err == nil {
		t.Fatal("sent a missing file")
	}
}
