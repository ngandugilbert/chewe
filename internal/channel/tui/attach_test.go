package tui

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/chewe-ai/chewe/internal/channel"
)

type sentFiles struct {
	text  string
	files []string
}

func attachModel(t *testing.T) (*model, *[]sentFiles) {
	t.Helper()
	var sent []sentFiles
	m := newModel(context.Background(), Info{Name: "Chewe"}, nil, func(s string, f []string, _ bool) {
		sent = append(sent, sentFiles{s, f})
	})
	m.Update(tea.WindowSizeMsg{Width: 90, Height: 30})
	return m, &sent
}

func tempFiles(t *testing.T, names ...string) []string {
	t.Helper()
	dir := t.TempDir()
	var out []string
	for _, n := range names {
		p := filepath.Join(dir, n)
		if err := os.WriteFile(p, []byte("data "+n), 0o600); err != nil {
			t.Fatal(err)
		}
		out = append(out, p)
	}
	return out
}

func TestDraggedPathsAttachAndSendWithoutText(t *testing.T) {
	m, sent := attachModel(t)
	files := tempFiles(t, "my shot.png", "b.txt")
	// Terminals paste dragged files as (quoted) paths.
	m.Update(tea.PasteMsg{Content: `"` + files[0] + `" "` + files[1] + `"`})
	if len(m.files) != 2 || m.ta.Value() != "" {
		t.Fatalf("files=%v input=%q", m.files, m.ta.Value())
	}
	f := plainFrame(m)
	if !strings.Contains(f, "my shot.png") || !strings.Contains(f, "b.txt") {
		t.Fatalf("chips missing:\n%s", f)
	}
	checkFits(t, "chips", frame(m), 90, 30)

	press(m, "backspace") // empty input: removes the last chip
	if len(m.files) != 1 {
		t.Fatalf("backspace left %v", m.files)
	}
	press(m, "enter") // no text needed
	if len(*sent) != 1 || len((*sent)[0].files) != 1 || len(m.files) != 0 {
		t.Fatalf("sent=%+v pending files=%v", *sent, m.files)
	}
	if !strings.Contains(plainFrame(m), "my shot.png") {
		t.Fatal("the sent message doesn't show its attachment")
	}
}

func TestPastedTextIsNotMistakenForFiles(t *testing.T) {
	m, _ := attachModel(t)
	m.Update(tea.PasteMsg{Content: "hello world, not a path"})
	if len(m.files) != 0 {
		t.Fatalf("files=%v", m.files)
	}
}

func TestQueuedFollowUpKeepsItsFiles(t *testing.T) {
	m, sent := attachModel(t)
	files := tempFiles(t, "c.csv")
	press(m, "summarise my week")
	press(m, "enter")
	m.Update(tea.PasteMsg{Content: files[0]})
	press(m, "and this sheet")
	press(m, "enter") // busy: queued with its file
	if len(m.queue) != 1 || len(m.queue[0].files) != 1 || len(m.files) != 0 {
		t.Fatalf("queue=%+v files=%v", m.queue, m.files)
	}
	if !strings.Contains(plainFrame(m), "1 file") {
		t.Fatalf("tray doesn't mention the file:\n%s", plainFrame(m))
	}
	_, cmd := m.Update(doneMsg{})
	run(m, cmd)
	last := (*sent)[len(*sent)-1]
	if last.text != "and this sheet" || len(last.files) != 1 {
		t.Fatalf("flushed %+v", last)
	}
}

func TestAttachBrowserNavigates(t *testing.T) {
	m, _ := attachModel(t)
	files := tempFiles(t, "report.pdf")
	dir := filepath.Dir(files[0])
	if err := os.Mkdir(filepath.Join(dir, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	m.lastDir = dir
	press(m, "/attach")
	press(m, "enter")
	if _, ok := m.dlg.(*picker); !ok {
		t.Fatalf("expected the file browser, got %T", m.dlg)
	}
	checkFits(t, "browser", frame(m), 90, 30)
	press(m, "sub")
	press(m, "enter") // into the folder
	if pk, ok := m.dlg.(*picker); !ok || !strings.Contains(pk.title, "sub") {
		t.Fatalf("not in sub: %T", m.dlg)
	}
	press(m, "..")
	press(m, "enter") // back up
	press(m, "report")
	press(m, "enter")
	if m.dlg != nil || len(m.files) != 1 || filepath.Base(m.files[0]) != "report.pdf" {
		t.Fatalf("dlg=%T files=%v", m.dlg, m.files)
	}
}

func TestAssistantFileShowsPath(t *testing.T) {
	m, _ := attachModel(t)
	files := tempFiles(t, "chart.png")
	m.Update(fileMsg{file: fileOut(files[0]), caption: "Here is the chart"})
	f := plainFrame(m)
	if !strings.Contains(f, "Here is the chart") || !strings.Contains(f, "chart.png") {
		t.Fatalf("frame:\n%s", f)
	}
}

func fileOut(path string) channel.OutFile {
	return channel.OutFile{Name: filepath.Base(path), Path: path}
}
