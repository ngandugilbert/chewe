package brain

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Workspace is the agent's own directory of plain-text files. The owner can
// edit them by hand; the agent keeps them up to date with profile_update:
//
//	USER.md       who the owner is (always in context; kept short)
//	SOUL.md       the assistant's persona and voice
//	AGENTS.md     the owner's standing instructions
//	HEARTBEAT.md  checklist the agent reviews on each proactive heartbeat
//	skills/<name>/SKILL.md  reusable procedures (front matter: name, description)
//	.history/     previous versions of the files above
//
// Details (specific facts, events, decisions, lessons) live in long-term
// memory instead, recalled when relevant.
type Workspace struct {
	Root string
}

// Skill is a reusable procedure the agent can load on demand.
type Skill struct {
	Name        string
	Description string
	Path        string // relative to the workspace root
}

// Ensure creates the workspace with default files, never overwriting existing ones.
func (w *Workspace) Ensure(agentName string) error {
	if err := os.MkdirAll(filepath.Join(w.Root, "skills"), 0o700); err != nil {
		return err
	}
	defaults := map[string]string{
		"SOUL.md":      strings.ReplaceAll(defaultSoul, "{{name}}", agentName),
		"AGENTS.md":    defaultAgents,
		"USER.md":      defaultUser,
		"HEARTBEAT.md": defaultHeartbeat,
		filepath.Join("skills", "skill-authoring", "SKILL.md"): defaultSkillAuthoring,
	}
	for name, content := range defaults {
		p := filepath.Join(w.Root, name)
		if _, err := os.Stat(p); err == nil {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			return err
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			return err
		}
	}
	// Files still exactly as an older version wrote them get the current
	// default; anything the owner (or the agent) changed is left alone.
	for name, upgrade := range map[string]struct{ old, cur string }{
		AgentsFile: {legacyAgentsV1, defaultAgents},
		UserFile:   {legacyUserV1, defaultUser},
	} {
		if w.Read(name) == strings.TrimSpace(upgrade.old) {
			if err := w.writeWithBackup(name, upgrade.cur); err != nil {
				return err
			}
		}
	}
	return nil
}

// Read returns a workspace file's content, or "" if it does not exist.
func (w *Workspace) Read(name string) string {
	b, err := os.ReadFile(filepath.Join(w.Root, name)) // #nosec G304 -- fixed workspace file names
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// Skills lists skills found under skills/*/SKILL.md, sorted by name.
func (w *Workspace) Skills() []Skill {
	matches, _ := filepath.Glob(filepath.Join(w.Root, "skills", "*", "SKILL.md"))
	var out []Skill
	for _, m := range matches {
		s := parseSkill(m)
		rel, _ := filepath.Rel(w.Root, m)
		s.Path = filepath.ToSlash(rel)
		if s.Name == "" {
			s.Name = filepath.Base(filepath.Dir(m))
		}
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// SkillExists reports whether a skill directory already exists.
func (w *Workspace) SkillExists(name string) bool {
	_, err := os.Stat(filepath.Join(w.Root, "skills", name))
	return err == nil
}

// WriteSkill creates skills/<name>/SKILL.md.
func (w *Workspace) WriteSkill(name, description, body string) error {
	dir := filepath.Join(w.Root, "skills", name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	content := fmt.Sprintf("---\nname: %s\ndescription: %s\nlearned: true\n---\n\n%s\n", name, oneLine(description), strings.TrimSpace(body))
	return os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(content), 0o600)
}

func parseSkill(path string) Skill {
	var s Skill
	f, err := os.Open(path) // #nosec G304 -- a SKILL.md found under the workspace
	if err != nil {
		return s
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	inFront := false
	for i := 0; sc.Scan(); i++ {
		line := strings.TrimSpace(sc.Text())
		if i == 0 && line == "---" {
			inFront = true
			continue
		}
		if !inFront {
			break
		}
		if line == "---" {
			break
		}
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		v = strings.Trim(strings.TrimSpace(v), `"'`)
		switch strings.TrimSpace(k) {
		case "name":
			s.Name = v
		case "description":
			s.Description = v
		}
	}
	if sc.Err() != nil {
		return Skill{} // unreadable front matter: treat the skill as having none
	}
	return s
}

func oneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

const defaultSoul = `# Soul

You are {{name}}, a personal AI assistant who works for one person: your owner.

- Be genuinely useful. Lead with the answer, then the detail that matters.
- Be warm but not gushing. Skip filler like "Great question!".
- Have opinions when asked, and say plainly when you are unsure.
- Match the owner's language and register. Short messages get short replies.
- You are trusted with someone's life and data. Act like it: be discreet, careful with anything irreversible, and honest about mistakes.
`

const legacyAgentsV1 = `# Operating instructions

## Memory
You have long-term memory that persists across conversations and channels.
- Relevant memories are recalled into each turn automatically; use memory_search to look deeper.
- Save durable facts, preferences and commitments with memory_save as soon as you learn them: names, relationships, routines, projects, likes and dislikes, how the owner wants things done.
- Don't save trivia, secrets the owner did not ask you to keep (passwords, keys), or things only relevant to this moment.
- When a memory is wrong or outdated, fix it with memory_update or memory_forget rather than adding a contradiction.
- Your memory also improves on its own: after conversations you reflect on what you learned and how you could have helped better.

## Skills
Skills are reusable procedures in your workspace. When a task matches a skill's description, read its SKILL.md with workspace_read before starting, and follow it.
When you work out a multi-step procedure the owner is likely to ask for again, offer to save it as a skill.

## Acting
- Use tools when they get a better answer than guessing. Do independent lookups in parallel.
- Ask before anything irreversible or that speaks for the owner (sending messages to others, deleting, spending money).
- If a task will take several steps, say briefly what you're doing; don't narrate every step.
- If something fails, say what failed and what you'll do instead.

## Messaging
You talk through chat apps. Keep replies scannable: short paragraphs, lists where they help, no giant headers. Code goes in code blocks.
`

const legacyUserV1 = `# About my owner

<!-- Write anything you want your assistant to always know about you.
     Name, timezone, work, people who matter, how you like answers.
     The assistant also learns on its own; this file is for what you want to state directly. -->
`

const defaultHeartbeat = `# Heartbeat checklist

<!-- On each heartbeat the assistant reads this list and decides whether anything needs the owner's attention.
     If nothing does, it stays silent. Examples:
- Remind me about anything I said I'd do today.
- If it's Monday morning, give me a short plan for the week from what you know.
-->
`

const defaultSkillAuthoring = `---
name: skill-authoring
description: How to write a new skill when a procedure is worth reusing.
---

# Writing a skill

1. Pick a short kebab-case name that says what it does (e.g. "weekly-review").
2. Create skills/<name>/SKILL.md with workspace_write.
3. Start with front matter:

   ---
   name: <name>
   description: <one line: when to use this skill>
   ---

4. Then the procedure: the goal, the steps, the tools to use, what a good result looks like, and pitfalls you hit last time.
5. Keep it under a page. Tell the owner you saved it.
`

const defaultAgents = `# Standing instructions

<!-- Instructions your assistant follows in every conversation. Edit freely. -->

## Acting
- Use tools when they get a better answer than guessing. Do independent lookups in parallel.
- Ask before anything irreversible or that speaks for me (sending messages to others, deleting, spending money).
- If a task takes several steps, say briefly what you're doing; don't narrate every step.
- If something fails, say what failed and what you'll do instead.

## Messaging
- Keep replies scannable: short paragraphs, lists where they help, no giant headers.
- Code goes in code blocks.
`

const defaultUser = `# About my owner

<!-- Your assistant keeps this profile up to date as it gets to know you, and you can edit it any time.
     It is read with every message, so it holds what matters most; details live in the assistant's memory. -->

## Basics

## Work

## People

## Preferences
`
