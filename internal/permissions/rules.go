package permissions

import (
	"encoding/json"
	"fmt"
	"net/url"
	"path"
	"regexp"
	"strings"
)

// Rule is "tool" or "tool(pattern)":
//
//	shell(git status)      exactly that command
//	shell(npm run *)       any command starting with "npm run "
//	shell(git log:*)       the same as shell(git log *)
//	workspace_write(notes/**)
//	web_fetch(domain:github.com)   the host or any subdomain
//	github__*              every tool of the github plugin
//
// Tool names may use * as a wildcard. A rule without a pattern matches
// every call of the tool.
type Rule struct {
	Tool    string
	Pattern string
	raw     string
}

func (r Rule) String() string { return r.raw }

// ParseRule reads a rule as written in the config or /permissions.
func ParseRule(s string) (Rule, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return Rule{}, fmt.Errorf("empty rule")
	}
	tool, pattern := s, ""
	if i := strings.IndexByte(s, '('); i >= 0 {
		if !strings.HasSuffix(s, ")") {
			return Rule{}, fmt.Errorf("rule %q: missing )", s)
		}
		tool, pattern = strings.TrimSpace(s[:i]), strings.TrimSpace(s[i+1:len(s)-1])
	}
	if tool == "" || strings.ContainsAny(tool, " ()") {
		return Rule{}, fmt.Errorf("rule %q: expected tool or tool(pattern)", s)
	}
	if strings.HasSuffix(pattern, ":*") { // Claude Code's prefix form
		pattern = strings.TrimSuffix(pattern, ":*") + " *"
	}
	return Rule{Tool: tool, Pattern: pattern, raw: s}, nil
}

// ParseRules reads a list, reporting the first bad rule.
func ParseRules(list []string) ([]Rule, error) {
	out := make([]Rule, 0, len(list))
	for _, s := range list {
		r, err := ParseRule(s)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, nil
}

// subjectFields names the argument a rule's pattern is matched against.
var subjectFields = map[string]string{
	"shell":           "command",
	"workspace_write": "path",
	"workspace_read":  "path",
	"workspace_list":  "dir",
	"send_file":       "path",
	"web_fetch":       "url",
}

// subject extracts what a rule pattern is matched against, or "".
func subject(tool string, args json.RawMessage) string {
	field, ok := subjectFields[tool]
	if !ok {
		return ""
	}
	var m map[string]any
	if json.Unmarshal(args, &m) != nil {
		return ""
	}
	s, _ := m[field].(string)
	return strings.TrimSpace(s)
}

// matchTool reports whether the rule's tool (maybe with *) names tool.
func (r Rule) matchTool(tool string) bool {
	return wildcard(r.Tool, tool, false)
}

// Matches reports whether the rule covers the call. For shell commands
// made of several parts (a && b, a | b, a; b) see matchShell.
func (r Rule) Matches(tool string, args json.RawMessage) bool {
	if !r.matchTool(tool) {
		return false
	}
	if r.Pattern == "" || r.Pattern == "*" {
		return true
	}
	subj := subject(tool, args)
	if subj == "" {
		return false
	}
	switch {
	case strings.HasPrefix(r.Pattern, "domain:"):
		u, err := url.Parse(subj)
		if err != nil || u.Hostname() == "" {
			return false
		}
		host, want := strings.ToLower(u.Hostname()), strings.ToLower(strings.TrimPrefix(r.Pattern, "domain:"))
		return host == want || strings.HasSuffix(host, "."+want)
	case tool == "workspace_write" || tool == "workspace_read" || tool == "workspace_list" || tool == "send_file":
		return wildcard(r.Pattern, path.Clean(strings.ReplaceAll(subj, `\`, "/")), true)
	}
	return wildcard(r.Pattern, subj, false)
}

// shellParts splits a command into the commands it runs, for allow rules.
// ok is false when no pattern can vouch for the command: it runs other
// commands inside it ($(…), backticks, <(…) in sh; (…), @(…), $(…) in
// PowerShell, where parentheses in an argument run what's inside), or it
// writes a file with > (so an allowed "git log" can't overwrite ~/.bashrc).
// Redirects to the null device or to another stream are fine.
func shellParts(cmd string) (parts []string, ok bool) {
	if strings.ContainsAny(cmd, "`()") {
		return nil, false
	}
	cmd = harmlessRedirect.ReplaceAllString(cmd, " ")
	if strings.Contains(cmd, ">") {
		return nil, false
	}
	return splitShell(cmd), true
}

// splitShell splits a command at ;, &, |, &&, || and line breaks.
func splitShell(cmd string) []string {
	var parts []string
	for _, p := range shellSep.Split(cmd, -1) {
		if p = strings.TrimSpace(p); p != "" {
			parts = append(parts, p)
		}
	}
	return parts
}

var (
	shellSep = regexp.MustCompile(`&&|\|\||[;|&\r\n]`)
	// harmlessRedirect matches 2>&1, &>/dev/null, >$null, 2>NUL and the like.
	harmlessRedirect = regexp.MustCompile(`(?i)(?:\d|&|\*)?>>?\s*(?:&\d|/dev/null\b|\$null\b|nul\b)`)
	// nested marks where a command can start inside another one.
	nested = strings.NewReplacer("$(", ";", "@(", ";", "<(", ";", ">(", ";", "(", ";", ")", ";", "`", ";", "{", ";", "}", ";")
)

// allowsShell reports whether rules allow every part of a shell command.
func allowsShell(rules []Rule, cmd string) bool {
	parts, ok := shellParts(cmd)
	if !ok || len(parts) == 0 {
		return false
	}
	for _, p := range parts {
		args, _ := json.Marshal(map[string]string{"command": p})
		if !anyMatch(rules, "shell", args) {
			return false
		}
	}
	return true
}

// touchesShell reports whether rules match the command or any part of it
// (for deny and ask rules, which must not be dodged by chaining).
func touchesShell(rules []Rule, cmd string) bool {
	args, _ := json.Marshal(map[string]string{"command": cmd})
	if anyMatch(rules, "shell", args) {
		return true
	}
	for _, p := range splitShell(nested.Replace(cmd)) {
		args, _ := json.Marshal(map[string]string{"command": p})
		if anyMatch(rules, "shell", args) {
			return true
		}
	}
	return false
}

func anyMatch(rules []Rule, tool string, args json.RawMessage) bool {
	for _, r := range rules {
		if r.Matches(tool, args) {
			return true
		}
	}
	return false
}

// wildcard matches s against a pattern where * is any run of characters.
// With paths, * stays inside one folder and ** crosses folders.
func wildcard(pattern, s string, paths bool) bool {
	var b strings.Builder
	b.WriteString("^")
	for i := 0; i < len(pattern); i++ {
		c := pattern[i]
		switch {
		case c == '*' && paths && i+1 < len(pattern) && pattern[i+1] == '*':
			b.WriteString(".*")
			i++
		case c == '*' && paths:
			b.WriteString("[^/]*")
		case c == '*':
			b.WriteString(".*")
		default:
			b.WriteString(regexp.QuoteMeta(string(c)))
		}
	}
	b.WriteString("$")
	re, err := regexp.Compile(b.String())
	return err == nil && re.MatchString(s)
}

// Suggest proposes an "always allow" rule for a call: the command's first
// word(s) for shell, the folder for file writes, the domain for fetches,
// and the tool itself otherwise.
func Suggest(tool string, args json.RawMessage) string {
	subj := subject(tool, args)
	switch tool {
	case "shell":
		parts, ok := shellParts(subj)
		if !ok || len(parts) != 1 {
			return ""
		}
		words := strings.Fields(parts[0])
		if len(words) == 0 {
			return ""
		}
		n := 1
		// "git commit", "npm run": keep the subcommand.
		if len(words) > 1 && !strings.HasPrefix(words[1], "-") && len(words[0]) <= 8 {
			n = 2
		}
		return "shell(" + strings.Join(words[:n], " ") + " *)"
	case "workspace_write":
		dir := path.Dir(strings.ReplaceAll(subj, `\`, "/"))
		if dir == "." || dir == "" {
			return "workspace_write"
		}
		return "workspace_write(" + dir + "/**)"
	case "web_fetch":
		if u, err := url.Parse(subj); err == nil && u.Hostname() != "" {
			return "web_fetch(domain:" + u.Hostname() + ")"
		}
	}
	return tool
}
