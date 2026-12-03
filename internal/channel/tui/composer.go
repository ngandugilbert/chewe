package tui

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
)

// The composer grows with what is typed, up to a few rows, then scrolls.
// Large pastes are folded into a one-line placeholder such as
// "[Pasted text #1 +61 lines]" so the input stays readable; the full text is
// put back when the message is sent.

const (
	maxInputLines = 10 // tallest the input box grows before it scrolls

	// A paste is folded when it has at least this many lines or characters.
	foldPasteLines = 6
	foldPasteChars = 800
)

var pasteRef = regexp.MustCompile(`\[Pasted text #(\d+) \+\d+ (?:lines|chars)\]`)

// normalizeNewlines turns Windows and old-Mac line endings into "\n".
func normalizeNewlines(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	return strings.ReplaceAll(s, "\r", "\n")
}

// pasteText inserts pasted text into the input, folding a large paste into
// a placeholder.
func (m *model) pasteText(content string) tea.Cmd {
	content = normalizeNewlines(content)
	lines := strings.Count(strings.TrimRight(content, "\n"), "\n") + 1
	if lines < foldPasteLines && utf8.RuneCountInString(content) < foldPasteChars {
		var cmd tea.Cmd
		m.ta, cmd = m.ta.Update(tea.PasteMsg{Content: content})
		m.layout()
		return cmd
	}
	if m.pastes == nil {
		m.pastes = map[int]string{}
	}
	m.pasteN++
	m.pastes[m.pasteN] = content
	label := fmt.Sprintf("+%d lines", lines)
	if lines == 1 {
		label = fmt.Sprintf("+%d chars", utf8.RuneCountInString(content))
	}
	m.ta.InsertString(fmt.Sprintf("[Pasted text #%d %s]", m.pasteN, label))
	m.layout()
	return nil
}

// expandPastes replaces paste placeholders with the text they stand for.
func (m *model) expandPastes(s string) string {
	if len(m.pastes) == 0 {
		return s
	}
	return pasteRef.ReplaceAllStringFunc(s, func(ref string) string {
		n, _ := strconv.Atoi(pasteRef.FindStringSubmatch(ref)[1])
		if text, ok := m.pastes[n]; ok {
			return text
		}
		return ref
	})
}

// deletePasteRef removes a whole paste placeholder when backspace is pressed
// right after one, so it never has to be deleted a character at a time.
func (m *model) deletePasteRef() bool {
	lines := strings.Split(m.ta.Value(), "\n")
	row := m.ta.Line()
	if row >= len(lines) {
		return false
	}
	line := []rune(lines[row])
	col := min(m.ta.Column(), len(line))
	before := string(line[:col])
	for _, loc := range pasteRef.FindAllStringIndex(before, -1) {
		if loc[1] != len(before) {
			continue
		}
		n := utf8.RuneCountInString(before[loc[0]:loc[1]])
		for range n {
			m.ta, _ = m.ta.Update(tea.KeyPressMsg{Code: tea.KeyBackspace})
		}
		m.layout()
		return true
	}
	return false
}

// inputHeight is how tall the input box may grow in a terminal h rows high.
func inputHeight(h int) int {
	return max(1, min(maxInputLines, h/3))
}
