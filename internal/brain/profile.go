package brain

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// The workspace's identity files, and what belongs in each. Everything else
// the assistant learns goes to long-term memory, which is searched and
// recalled when relevant.
const (
	UserFile      = "USER.md"      // who the owner is: always in context
	SoulFile      = "SOUL.md"      // who the assistant is: persona and voice
	AgentsFile    = "AGENTS.md"    // the owner's standing instructions
	HeartbeatFile = "HEARTBEAT.md" // what to check on each heartbeat
)

// MaxProfileChars caps an identity file: it is sent with every message, so
// it has to stay a summary. Details belong in memory.
const MaxProfileChars = 8000

// ErrProfileTooLong is returned when an edit would take an identity file
// past MaxProfileChars.
var ErrProfileTooLong = errors.New("profile too long")

// profileFiles maps the names the agent uses to files.
var profileFiles = map[string]string{
	"user": UserFile, "soul": SoulFile, "agents": AgentsFile, "heartbeat": HeartbeatFile,
}

// ProfileFile resolves "user", "soul", "agents", "heartbeat" (or a file name).
func ProfileFile(name string) (string, bool) {
	n := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(name), ".md"))
	f, ok := profileFiles[n]
	return f, ok
}

// Section edit modes.
const (
	EditReplace = "replace" // the section's content becomes the given text
	EditAppend  = "append"  // add lines to the section (skipping ones already there)
	EditRemove  = "remove"  // delete lines containing the text; empty text deletes the section
)

// SectionEdit changes one "## " section of an identity file.
type SectionEdit struct {
	File    string // UserFile, SoulFile…
	Section string // heading text, without "## "
	Mode    string
	Content string
}

var fileMu sync.Mutex // serialises edits from conversations and the learner

// EditSection applies an edit, keeping a backup of the previous version.
// It returns the section as it is afterwards.
func (w *Workspace) EditSection(e SectionEdit) (string, error) {
	fileMu.Lock()
	defer fileMu.Unlock()

	section := strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(e.Section), "#"))
	if section == "" {
		return "", fmt.Errorf("section is required (a heading such as Basics, Work, People, Preferences)")
	}
	if strings.ContainsAny(section, "\n\r") || len(section) > 60 {
		return "", fmt.Errorf("section must be a short heading")
	}
	before := w.Read(e.File)
	doc := parseMarkdown(before)
	content := strings.TrimSpace(e.Content)

	i := doc.find(section)
	switch e.Mode {
	case EditReplace, "":
		if i < 0 {
			doc.sections = append(doc.sections, mdSection{heading: section})
			i = len(doc.sections) - 1
		}
		doc.sections[i].body = content
	case EditAppend:
		if content == "" {
			return "", fmt.Errorf("nothing to append")
		}
		if i < 0 {
			doc.sections = append(doc.sections, mdSection{heading: section})
			i = len(doc.sections) - 1
		}
		doc.sections[i].body = appendNew(doc.sections[i].body, content)
	case EditRemove:
		if i < 0 {
			return "", fmt.Errorf("there is no %q section", section)
		}
		if content == "" {
			doc.sections = append(doc.sections[:i], doc.sections[i+1:]...)
			i = -1
			break
		}
		kept, n := removeLines(doc.sections[i].body, content)
		if n == 0 {
			return "", fmt.Errorf("no line in %q contains %q", section, content)
		}
		doc.sections[i].body = kept
	default:
		return "", fmt.Errorf("mode must be replace, append or remove")
	}

	after := doc.String()
	if len(after) > MaxProfileChars {
		return "", fmt.Errorf("%w: %s would be %d characters; the limit is %d because it is read with every message. "+
			"Condense it (replace sections with shorter summaries) and keep details in memory instead", ErrProfileTooLong, e.File, len(after), MaxProfileChars)
	}
	if after == before {
		if i >= 0 {
			return doc.sections[i].body, nil
		}
		return "", nil
	}
	if err := w.writeWithBackup(e.File, after); err != nil {
		return "", err
	}
	if i < 0 {
		return "(section removed)", nil
	}
	return doc.sections[i].body, nil
}

// writeWithBackup writes an identity file, first copying the current
// version to .history/ (the last 20 versions of each file are kept).
func (w *Workspace) writeWithBackup(name, content string) error {
	switch name {
	case UserFile, SoulFile, AgentsFile, HeartbeatFile:
	default:
		return fmt.Errorf("%s is not an identity file", name)
	}
	path := filepath.Join(w.Root, name)
	if old, err := os.ReadFile(path); err == nil && len(old) > 0 { // #nosec G304 -- fixed identity file names
		dir := filepath.Join(w.Root, ".history")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
		// name is one of the four identity files (checked above).
		if err := saveVersion(dir, strings.TrimSuffix(name, ".md"), old); err != nil {
			return err
		}
		pruneHistory(dir, strings.TrimSuffix(name, ".md")+"-", 20)
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(content), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// saveVersion stores data as dir/<base>-<time>-<n>.md. Several edits can
// land in the same millisecond, so n counts up until the name is free:
// a backup never overwrites another, and names still sort by age.
func saveVersion(dir, base string, data []byte) error {
	stamp := time.Now().Format("20060102-150405.000")
	for n := 0; n < 1000; n++ {
		path := filepath.Join(dir, fmt.Sprintf("%s-%s-%03d.md", base, stamp, n))
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) // #nosec G304 -- fixed file name
		if errors.Is(err, fs.ErrExist) {
			continue
		}
		if err != nil {
			return err
		}
		if _, err := f.Write(data); err != nil {
			_ = f.Close()
			return err
		}
		return f.Close()
	}
	return fmt.Errorf("too many versions of %s saved at %s", base, stamp)
}

func pruneHistory(dir, prefix string, keep int) {
	matches, _ := filepath.Glob(filepath.Join(dir, prefix+"*.md"))
	sort.Strings(matches) // timestamps sort chronologically
	for len(matches) > keep {
		_ = os.Remove(matches[0])
		matches = matches[1:]
	}
}

// ForPrompt is an identity file as the model sees it: HTML comments (the
// guidance written for the owner) and empty sections removed.
func (w *Workspace) ForPrompt(name string) string {
	doc := parseMarkdown(stripComments(w.Read(name)))
	var kept []mdSection
	for _, s := range doc.sections {
		if strings.TrimSpace(s.body) != "" {
			kept = append(kept, s)
		}
	}
	doc.sections = kept
	return strings.TrimSpace(doc.String())
}

// IsBlank reports whether an identity file has no real content yet (only
// its title, guidance comments and empty headings).
func (w *Workspace) IsBlank(name string) bool {
	doc := parseMarkdown(stripComments(w.Read(name)))
	if strings.TrimSpace(doc.preambleBody()) != "" {
		return false
	}
	for _, s := range doc.sections {
		if strings.TrimSpace(s.body) != "" {
			return false
		}
	}
	return true
}

// Lines returns the content lines of an identity file (no headings or
// comments), for checking whether something is already recorded there.
func (w *Workspace) Lines(name string) []string {
	var out []string
	for l := range strings.SplitSeq(stripComments(w.Read(name)), "\n") {
		l = strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(l), "-*"))
		if l != "" && !strings.HasPrefix(l, "#") {
			out = append(out, l)
		}
	}
	return out
}

// ---- a minimal markdown model: a preamble, then "## " sections ----

type mdSection struct {
	heading string
	body    string
}

type mdDoc struct {
	preamble string // everything before the first "## " heading
	sections []mdSection
}

func parseMarkdown(s string) mdDoc {
	var d mdDoc
	var cur *mdSection
	var pre, body []string
	flush := func() {
		if cur != nil {
			cur.body = strings.TrimSpace(strings.Join(body, "\n"))
			d.sections = append(d.sections, *cur)
		}
		body = nil
	}
	inCode := false
	for line := range strings.SplitSeq(strings.ReplaceAll(s, "\r\n", "\n"), "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "```") {
			inCode = !inCode
		}
		if !inCode && strings.HasPrefix(line, "## ") {
			flush()
			cur = &mdSection{heading: strings.TrimSpace(line[3:])}
			continue
		}
		if cur == nil {
			pre = append(pre, line)
		} else {
			body = append(body, line)
		}
	}
	flush()
	d.preamble = strings.TrimSpace(strings.Join(pre, "\n"))
	return d
}

func (d mdDoc) find(heading string) int {
	for i, s := range d.sections {
		if strings.EqualFold(s.heading, heading) {
			return i
		}
	}
	return -1
}

// preambleBody is the preamble without its title line.
func (d mdDoc) preambleBody() string {
	lines := strings.Split(d.preamble, "\n")
	if len(lines) > 0 && strings.HasPrefix(strings.TrimSpace(lines[0]), "# ") {
		lines = lines[1:]
	}
	return strings.Join(lines, "\n")
}

func (d mdDoc) String() string {
	var b strings.Builder
	if d.preamble != "" {
		b.WriteString(d.preamble)
		b.WriteString("\n")
	}
	for _, s := range d.sections {
		if b.Len() > 0 {
			b.WriteString("\n")
		}
		fmt.Fprintf(&b, "## %s\n", s.heading)
		if s.body != "" {
			fmt.Fprintf(&b, "%s\n", s.body)
		}
	}
	return b.String()
}

var commentRe = regexp.MustCompile(`(?s)<!--.*?-->`)

func stripComments(s string) string { return commentRe.ReplaceAllString(s, "") }

// appendNew adds the lines of add that aren't already in body.
func appendNew(body, add string) string {
	have := map[string]bool{}
	for l := range strings.SplitSeq(body, "\n") {
		have[normLine(l)] = true
	}
	lines := []string{}
	if strings.TrimSpace(body) != "" {
		lines = append(lines, strings.TrimRight(body, "\n"))
	}
	for l := range strings.SplitSeq(add, "\n") {
		if strings.TrimSpace(l) == "" || have[normLine(l)] {
			continue
		}
		have[normLine(l)] = true
		lines = append(lines, l)
	}
	return strings.Join(lines, "\n")
}

func removeLines(body, match string) (string, int) {
	m := strings.ToLower(strings.TrimSpace(match))
	var kept []string
	n := 0
	for l := range strings.SplitSeq(body, "\n") {
		if strings.Contains(strings.ToLower(l), m) {
			n++
			continue
		}
		kept = append(kept, l)
	}
	return strings.TrimSpace(strings.Join(kept, "\n")), n
}

func normLine(l string) string {
	return strings.ToLower(strings.Join(strings.Fields(strings.TrimLeft(strings.TrimSpace(l), "-*")), " "))
}
