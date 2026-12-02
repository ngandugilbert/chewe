package tui

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"
	"unicode"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/chewe-ai/chewe/internal/channel"
)

// fileMsg is a file the assistant sent.
type fileMsg struct {
	file    channel.OutFile
	caption string
}

// attachedMsg delivers files picked up asynchronously (clipboard).
type attachedMsg struct {
	paths []string
	err   error
}

// attachPaths validates and adds files to the next message.
func (m *model) attachPaths(paths []string) {
	for _, p := range paths {
		abs, err := filepath.Abs(p)
		if err == nil {
			p = abs
		}
		if _, err := channel.LocalFile(p); err != nil {
			m.note(toneErr, "Can't attach: "+err.Error())
			continue
		}
		dup := false
		for _, f := range m.files {
			dup = dup || f == p
		}
		if !dup {
			m.files = append(m.files, p)
			m.lastDir = filepath.Dir(p)
		}
	}
	m.layout()
	m.refresh()
}

// fileChips renders the attachments waiting to be sent.
func (m *model) fileChips() string {
	if len(m.files) == 0 {
		return ""
	}
	var chips []string
	for _, f := range m.files {
		chips = append(chips, chip(f))
	}
	line := " " + strings.Join(chips, " ") + styleFaint.Render("  backspace removes the last")
	return ansi.Truncate(line, m.width, "…")
}

func chip(path string) string {
	label := "📎 " + filepath.Base(path)
	if st, err := os.Stat(path); err == nil {
		label += " " + sizeLabel(st.Size())
	}
	return lipgloss.NewStyle().Foreground(colText).Background(lipgloss.Color("#374151")).Padding(0, 1).Render(label)
}

func sizeLabel(n int64) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%d KB", n>>10)
	}
	return fmt.Sprintf("%d B", n)
}

// pastedPaths reports whether pasted text is one or more existing file paths
// (what terminals insert when files are dragged onto the window).
func pastedPaths(text string) ([]string, bool) {
	text = strings.TrimSpace(text)
	if text == "" || len(text) > 8000 {
		return nil, false
	}
	var paths []string
	for _, tok := range splitPathList(text) {
		tok = strings.TrimPrefix(tok, "file://")
		if tok == "" {
			continue
		}
		if strings.HasPrefix(tok, "~") {
			if home, err := os.UserHomeDir(); err == nil {
				tok = filepath.Join(home, tok[1:])
			}
		}
		st, err := os.Stat(tok)
		if err != nil || st.IsDir() {
			return nil, false
		}
		paths = append(paths, tok)
	}
	return paths, len(paths) > 0
}

// splitPathList splits on newlines and on spaces outside quotes; a line that
// is itself an existing path (spaces and all) stays whole.
func splitPathList(text string) []string {
	var out []string
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if _, err := os.Stat(strings.Trim(line, `"'`)); err == nil {
			out = append(out, strings.Trim(line, `"'`))
			continue
		}
		var cur strings.Builder
		quote := rune(0)
		escaped := false
		for _, r := range line {
			switch {
			case escaped:
				cur.WriteRune(r)
				escaped = false
			case r == '\\' && runtime.GOOS != "windows" && quote != '\'':
				escaped = true // macOS/Linux terminals escape spaces: my\ file.png
			case quote != 0 && r == quote:
				quote = 0
			case quote == 0 && (r == '"' || r == '\''):
				quote = r
			case quote == 0 && unicode.IsSpace(r):
				if cur.Len() > 0 {
					out = append(out, cur.String())
					cur.Reset()
				}
			default:
				cur.WriteRune(r)
			}
		}
		if cur.Len() > 0 {
			out = append(out, cur.String())
		}
	}
	return out
}

// ---- file browser ----

func cmdAttach(m *model, args string) tea.Cmd {
	if args != "" {
		if paths, ok := pastedPaths(args); ok {
			m.attachPaths(paths)
			return nil
		}
		m.note(toneErr, "No such file: "+args)
		return nil
	}
	dir := m.lastDir
	if dir == "" {
		dir, _ = os.Getwd()
	}
	m.dlg = m.browser(dir)
	return nil
}

func (m *model) browser(dir string) *picker {
	entries, err := os.ReadDir(dir)
	var items []pickItem
	parent := filepath.Dir(dir)
	if parent != dir {
		items = append(items, pickItem{title: "..", detail: "parent folder", value: parent, badge: ""})
	}
	var dirs, files []pickItem
	for _, e := range entries {
		full := filepath.Join(dir, e.Name())
		info, ierr := e.Info()
		if ierr != nil {
			continue
		}
		if info.IsDir() {
			dirs = append(dirs, pickItem{title: e.Name() + string(filepath.Separator), value: full, detail: "folder"})
		} else {
			files = append(files, pickItem{title: e.Name(), value: full, detail: sizeLabel(info.Size()) + "  " + info.ModTime().Format("2 Jan 15:04")})
		}
	}
	hiddenLast := func(list []pickItem) {
		sort.SliceStable(list, func(i, j int) bool {
			hi, hj := strings.HasPrefix(list[i].title, "."), strings.HasPrefix(list[j].title, ".")
			if hi != hj {
				return hj
			}
			return strings.ToLower(list[i].title) < strings.ToLower(list[j].title)
		})
	}
	hiddenLast(dirs)
	hiddenLast(files)
	items = append(items, dirs...)
	items = append(items, files...)
	if len(items) > 3000 {
		items = items[:3000]
	}

	hint := "Enter opens a folder or attaches a file. Type to filter, or type/paste a full path."
	if err != nil {
		hint = "Can't read this folder: " + err.Error()
	}
	pk := newPicker("Attach a file — "+dir, hint, items, func(m *model, it pickItem) tea.Cmd {
		st, err := os.Stat(it.value)
		if err != nil {
			return func() tea.Msg { return opDoneMsg{err: err} }
		}
		if st.IsDir() {
			m.lastDir = it.value
			m.dlg = m.browser(it.value)
			return nil
		}
		m.dlg = nil
		m.attachPaths([]string{it.value})
		return nil
	})
	pk.emptyText = "this folder is empty"
	pk.custom = func(text string) (pickItem, bool) {
		text = strings.Trim(text, `"'`)
		if !filepath.IsAbs(text) {
			text = filepath.Join(dir, text)
		}
		if _, err := os.Stat(text); err != nil {
			return pickItem{}, false
		}
		return pickItem{title: text, value: text}, true
	}
	return pk
}

// ---- clipboard ----

var errNoClipboardImage = errors.New("the clipboard has no image or files")

// pasteClipboard saves a clipboard image (or copied files) for attaching.
func (m *model) pasteClipboard() tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(m.ctx, 15*time.Second)
		defer cancel()
		paths, err := readClipboard(ctx)
		return attachedMsg{paths: paths, err: err}
	}
}

func cmdPaste(m *model, _ string) tea.Cmd { return m.pasteClipboard() }

func readClipboard(ctx context.Context) ([]string, error) {
	dir := filepath.Join(os.TempDir(), "chewe-clipboard")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	out := filepath.Join(dir, "screenshot-"+time.Now().Format("20060102-150405")+".png")

	switch runtime.GOOS {
	case "windows":
		// Copied files come back as paths; otherwise an image is saved.
		script := `Add-Type -AssemblyName System.Windows.Forms,System.Drawing
$f = [System.Windows.Forms.Clipboard]::GetFileDropList()
if ($f.Count -gt 0) { $f | ForEach-Object { "FILE|" + $_ }; exit 0 }
$i = [System.Windows.Forms.Clipboard]::GetImage()
if ($i -eq $null) { exit 3 }
$i.Save($env:CHEWE_CLIP, [System.Drawing.Imaging.ImageFormat]::Png)
"IMG"`
		cmd := exec.CommandContext(ctx, "powershell", "-NoProfile", "-NonInteractive", "-STA", "-Command", script)
		cmd.Env = append(os.Environ(), "CHEWE_CLIP="+out)
		res, err := cmd.Output()
		if err != nil {
			var ee *exec.ExitError
			if errors.As(err, &ee) && ee.ExitCode() == 3 {
				return nil, errNoClipboardImage
			}
			return nil, fmt.Errorf("reading the clipboard: %w", err)
		}
		var files []string
		for _, line := range strings.Split(strings.TrimSpace(string(res)), "\n") {
			if p, ok := strings.CutPrefix(strings.TrimSpace(line), "FILE|"); ok {
				files = append(files, p)
			}
		}
		if len(files) > 0 {
			return files, nil
		}

	case "darwin":
		if _, err := exec.LookPath("pngpaste"); err == nil {
			if err := exec.CommandContext(ctx, "pngpaste", out).Run(); err != nil { // #nosec G204 -- fixed tool, our temp path
				return nil, errNoClipboardImage
			}
			break
		}
		script := []string{
			"-e", `set f to (open for access POSIX file (system attribute "CHEWE_CLIP") with write permission)`,
			"-e", `try`, "-e", `write (the clipboard as «class PNGf») to f`, "-e", `on error`, "-e", `close access f`, "-e", `error number 3`, "-e", `end try`,
			"-e", `close access f`,
		}
		cmd := exec.CommandContext(ctx, "osascript", script...)
		cmd.Env = append(os.Environ(), "CHEWE_CLIP="+out)
		if err := cmd.Run(); err != nil {
			_ = os.Remove(out)
			return nil, errNoClipboardImage
		}

	default:
		var data []byte
		var err error
		switch {
		case os.Getenv("WAYLAND_DISPLAY") != "":
			data, err = exec.CommandContext(ctx, "wl-paste", "--no-newline", "--type", "image/png").Output()
		default:
			data, err = exec.CommandContext(ctx, "xclip", "-selection", "clipboard", "-t", "image/png", "-o").Output()
		}
		if err != nil {
			if errors.Is(err, exec.ErrNotFound) {
				return nil, errors.New("install wl-clipboard (Wayland) or xclip (X11) to paste images")
			}
			return nil, errNoClipboardImage
		}
		if len(data) == 0 || !bytes.HasPrefix(data, []byte("\x89PNG")) {
			return nil, errNoClipboardImage
		}
		if err := os.WriteFile(out, data, 0o600); err != nil {
			return nil, err
		}
	}
	if st, err := os.Stat(out); err != nil || st.Size() == 0 {
		return nil, errNoClipboardImage
	}
	return []string{out}, nil
}
