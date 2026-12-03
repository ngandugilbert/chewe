package tui

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"

	tea "charm.land/bubbletea/v2"
)

var commentRe = regexp.MustCompile(`(?s)<!--.*?-->`)

var profileFiles = map[string]string{"user": "USER.md", "soul": "SOUL.md", "agents": "AGENTS.md", "heartbeat": "HEARTBEAT.md"}

// cmdProfile shows an identity file: what the assistant knows about you
// (USER.md) by default, or its persona, instructions or heartbeat list.
func cmdProfile(m *model, args string) tea.Cmd {
	which := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(args), ".md"))
	if which == "" {
		which = "user"
	}
	name, ok := profileFiles[which]
	if !ok {
		m.note(toneErr, "Choose one of: user, soul, agents, heartbeat.")
		return nil
	}
	if m.info.Workspace == "" {
		m.note(toneErr, "No workspace is configured.")
		return nil
	}
	path := filepath.Join(m.info.Workspace, name)
	raw, err := os.ReadFile(path) // #nosec G304 -- a fixed file in the user's own workspace
	if err != nil {
		m.note(toneErr, "Can't read "+path+": "+err.Error())
		return nil
	}
	body := strings.TrimSpace(commentRe.ReplaceAllString(string(raw), ""))
	if which == "user" && !hasContent(body) {
		body = "Nothing yet. Your assistant fills this in as it gets to know you; tell it about yourself any time."
	}
	m.entries = append(m.entries, entry{kind: kindAgent, text: body + "\n\n*" + path + " · edit it any time*"})
	m.vp.GotoBottom()
	m.refresh()
	return nil
}

// hasContent reports whether markdown has anything besides headings.
func hasContent(md string) bool {
	for _, l := range strings.Split(md, "\n") {
		if l = strings.TrimSpace(l); l != "" && !strings.HasPrefix(l, "#") {
			return true
		}
	}
	return false
}
