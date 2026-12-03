package gateway

import (
	"cmp"
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/chewe-ai/chewe/internal/channel"
	"github.com/chewe-ai/chewe/internal/store"
)

// parseCommand recognises "!cmd args" and "/cmd args". The "!" form exists
// because Slack intercepts messages starting with "/".
func parseCommand(text string) (cmd, args string, ok bool) {
	text = strings.TrimSpace(text)
	if len(text) < 2 || (text[0] != '!' && text[0] != '/') {
		return "", "", false
	}
	cmd, args, _ = strings.Cut(text[1:], " ")
	cmd = strings.ToLower(cmd)
	if _, known := commandHelp[cmd]; !known {
		return "", "", false
	}
	return cmd, strings.TrimSpace(args), true
}

var commandHelp = map[string]string{
	"help":          "show commands",
	"new":           "start a fresh conversation (memory is kept; the old one can be resumed)",
	"reset":         "same as !new",
	"conversations": "list this chat's conversations",
	"resume":        "go back to a conversation: !resume 2 | !resume k3f9qa | !resume trip",
	"fork":          "copy this conversation into a new one and continue there",
	"rename":        "rename this conversation: !rename Trip to Lisbon",
	"delete":        "delete a conversation: !delete 2 (no argument = this one)",
	"stop":          "stop what I'm doing right now",
	"status":        "model, usage and memory stats",
	"model":         "show or set the model for this conversation: !model smart | !model anthropic/claude-opus-5-5 | !model default",
	"remember":      "save a memory: !remember I prefer metric units",
	"forget":        "forget a memory by id: !forget 12",
	"memories":      "list or search memories: !memories [query]",
	"jobs":          "list scheduled tasks",
	"processes":     "list background processes I started (dev servers, watchers)",
	"kill":          "stop a background process: !kill 2 | !kill all",
	"cancel":        "cancel a scheduled task: !cancel 3",
	"skills":        "list and manage skills: !skills | !skills show <name> | !skills install <owner/repo> | !skills disable <name>",
	"plugins":       "list and manage plugins: !plugins | !plugins install <source> | !plugins browse | !plugins help",
	"permissions":   "what I may do without asking: !permissions | !permissions mode auto | !permissions allow shell(git status)",
	"auth":          "finish a sign-in by pasting the link the browser ended on: !auth <link> (no link = sign-ins waiting)",
	"approve":       "approve a pairing code (owner): !approve ABCD1234",
	"pending":       "list pending pairing requests (owner)",
}

var commandOrder = []string{"help", "new", "conversations", "resume", "fork", "rename", "delete", "stop", "status", "model", "remember", "forget", "memories", "jobs", "cancel", "processes", "kill", "skills", "plugins", "permissions", "auth", "approve", "pending"}

// handleCommand runs a command. Returns false if the message should go to the agent instead.
func (g *Gateway) handleCommand(ctx context.Context, in channel.Inbound, owner bool, cmd, args string) bool {
	to := channel.TargetOf(in)
	key := sessionKey(in)
	slot := SlotOf(in)
	say := func(format string, a ...any) { g.reply(ctx, to, fmt.Sprintf(format, a...)) }

	ownerOnly := map[string]bool{"remember": true, "forget": true, "memories": true, "jobs": true, "cancel": true, "approve": true, "pending": true, "model": true, "processes": true, "kill": true, "skills": true, "plugins": true, "permissions": true, "auth": true}
	if ownerOnly[cmd] && !owner {
		say("That command is only available to my owner.")
		return true
	}

	switch cmd {
	case "help":
		var b strings.Builder
		b.WriteString("Commands (use ! or /):\n")
		for _, c := range commandOrder {
			if !owner && ownerOnly[c] {
				continue
			}
			fmt.Fprintf(&b, "• !%s — %s\n", c, commandHelp[c])
		}
		if owner && g.Extensions != nil {
			b.WriteString("Skills and plugin commands run as !<name> (!skills and !plugins list them).\n")
		}
		say("%s", b.String())

	case "new", "reset":
		if _, err := g.NewConversation(ctx, slot); err != nil {
			say("Error: %v", err)
			return true
		}
		say("Fresh start. I still remember what I've learned about you; !conversations lists earlier chats.")

	case "conversations", "chats":
		list, err := g.Conversations(ctx, slot)
		if err != nil {
			say("Error: %v", err)
			return true
		}
		if len(list) == 0 {
			say("No conversations here yet.")
			return true
		}
		var b strings.Builder
		for i, c := range list {
			if i == 20 {
				fmt.Fprintf(&b, "…and %d more\n", len(list)-20)
				break
			}
			mark := ""
			if c.Active {
				mark = " ← current"
			}
			fmt.Fprintf(&b, "%d. %s (%s · %d messages · %s)%s\n", i+1, cmp.Or(c.Title, "Untitled"), c.Short, c.Prompts, ago(c.Updated), mark)
		}
		b.WriteString("Use !resume <number> to go back to one.")
		say("%s", b.String())

	case "resume":
		if args == "" {
			say("Which one? !conversations lists them; then !resume <number>.")
			return true
		}
		sess, err := g.ResumeConversation(ctx, slot, args)
		if err != nil {
			say("Can't resume %q: %v", args, err)
			return true
		}
		say("Back to “%s”. Carry on where you left off.", cmp.Or(sess.Title, "Untitled"))

	case "fork":
		sess, _, err := g.ForkConversation(ctx, slot, args, 0)
		if err != nil {
			say("Can't fork: %v", err)
			return true
		}
		say("Forked into “%s”. The original is unchanged (!conversations).", sess.Title)

	case "rename":
		if err := g.RenameConversation(ctx, slot, "", args); err != nil {
			say("Can't rename: %v", err)
			return true
		}
		say("Renamed to “%s”.", cleanTitle(args))

	case "delete":
		if err := g.DeleteConversation(ctx, slot, args); err != nil {
			say("Can't delete: %v", err)
			return true
		}
		if args == "" {
			say("Deleted. This is a fresh conversation.")
		} else {
			say("Deleted.")
		}

	case "stop":
		running, dropped := g.lanes.Cancel(key)
		for _, d := range dropped {
			g.done(d) // queued messages are discarded with the reply
		}
		switch {
		case running && len(dropped) > 0:
			say("Stopped, and dropped %d queued message(s).", len(dropped))
		case running:
			say("Stopped.")
		default:
			say("I wasn't working on anything.")
		}

	case "status":
		sess, _ := g.session(ctx, slot)
		model := "(default)"
		if sess != nil && sess.Model != "" {
			model = sess.Model
		}
		day, _ := g.store.UsageSince(ctx, "", time.Now().Add(-24*time.Hour))
		facts, _ := g.store.ListMemories(ctx, "", 10000)
		say("Model: %s\nWorkspace: %s\nUptime: %s\nLast 24h tokens: %d in / %d out (%d cached)\nMemories: %d\nProviders: %s",
			model, g.brain.Workspace().Root, time.Since(g.started).Round(time.Second), day.InputTokens, day.OutputTokens, day.CacheReadTokens,
			len(facts), strings.Join(g.router.Providers(), ", "))

	case "model":
		sess, err := g.session(ctx, slot)
		if err != nil {
			say("Error: %v", err)
			return true
		}
		if args == "" {
			cur := "(default)"
			if sess != nil && sess.Model != "" {
				cur = sess.Model
			}
			say("Current model: %s", cur)
			return true
		}
		if args == "default" {
			_ = g.store.SetSessionModel(ctx, sess.ID, "")
			say("Using the default model.")
			return true
		}
		chain, err := g.router.Chain(args)
		if err != nil {
			say("Can't use that model: %v", err)
			return true
		}
		_ = g.store.SetSessionModel(ctx, sess.ID, args)
		say("Model set to %s (tries: %s).", args, strings.Join(chain, " → "))

	case "remember":
		if args == "" {
			say("Usage: !remember <something>")
			return true
		}
		id, err := g.store.AddMemory(ctx, store.Memory{Kind: store.KindFact, Content: args, Confidence: 0.95, Source: "owner:" + in.Channel})
		if err != nil {
			say("Error: %v", err)
			return true
		}
		say("Saved as memory #%d.", id)

	case "forget":
		id, err := strconv.ParseInt(strings.TrimPrefix(args, "#"), 10, 64)
		if err != nil {
			say("Usage: !forget <id>")
			return true
		}
		if err := g.store.ArchiveMemory(ctx, id); err != nil {
			say("Error: %v", err)
			return true
		}
		say("Forgot memory #%d.", id)

	case "memories":
		var ms []store.Memory
		var err error
		if args == "" {
			ms, err = g.store.ListMemories(ctx, "", 30)
		} else {
			ms, err = g.store.SearchMemories(ctx, args, 20)
		}
		if err != nil {
			say("Error: %v", err)
			return true
		}
		if len(ms) == 0 {
			say("No memories yet.")
			return true
		}
		var b strings.Builder
		for _, m := range ms {
			fmt.Fprintf(&b, "#%d [%s] %s\n", m.ID, m.Kind, m.Content)
		}
		say("%s", b.String())

	case "jobs":
		jobs, err := g.store.ListJobs(ctx)
		if err != nil {
			say("Error: %v", err)
			return true
		}
		if len(jobs) == 0 {
			say("No scheduled tasks.")
			return true
		}
		var b strings.Builder
		for _, j := range jobs {
			fmt.Fprintf(&b, "#%d %s — %s — next %s\n", j.ID, j.Name, j.Schedule, j.NextRun.Format("Mon 2 Jan 15:04"))
		}
		say("%s", b.String())

	case "cancel":
		id, err := strconv.ParseInt(strings.TrimPrefix(args, "#"), 10, 64)
		if err != nil {
			say("Usage: !cancel <job id>")
			return true
		}
		if err := g.store.DisableJob(ctx, id); err != nil {
			say("Error: %v", err)
			return true
		}
		say("Cancelled task #%d.", id)

	case "processes", "kill":
		if g.Processes == nil {
			say("The shell tool is off, so there are no background processes.")
			return true
		}
		if cmd == "processes" {
			say("%s", g.Processes.Summary())
			return true
		}
		if args == "" {
			say("Usage: !kill <id> | !kill all\n%s", g.Processes.Summary())
			return true
		}
		msg, err := g.Processes.StopArg(args)
		if err != nil {
			say("Error: %v", err)
			return true
		}
		say("%s", msg)

	case "skills", "plugins":
		if g.Extensions == nil {
			say("Skills and plugins aren't set up in this mode.")
			return true
		}
		if cmd == "skills" {
			say("%s", g.Extensions.SkillsCommand(ctx, args))
		} else {
			say("%s", g.Extensions.PluginsCommand(ctx, args))
		}

	case "permissions", "auth":
		c := g.Permissions
		if cmd == "auth" {
			c = g.Auth
		}
		if c == nil {
			say("That isn't set up in this mode.")
			return true
		}
		say("%s", c.Command(ctx, args))

	case "approve":
		id, err := g.store.ApprovePairing(ctx, args)
		if err != nil {
			say("Error: %v", err)
			return true
		}
		if id == nil {
			say("No pending request with that code.")
			return true
		}
		say("Approved %s user %s.", id.Channel, firstNonEmpty(id.Display, id.UserID))

	case "pending":
		ids, err := g.store.PendingIdentities(ctx)
		if err != nil {
			say("Error: %v", err)
			return true
		}
		if len(ids) == 0 {
			say("No pending requests.")
			return true
		}
		var b strings.Builder
		for _, id := range ids {
			fmt.Fprintf(&b, "%s — %s %s (%s)\n", id.Code, id.Channel, firstNonEmpty(id.Display, id.UserID), id.CreatedAt.Format("2 Jan 15:04"))
		}
		say("%s", b.String())

	default:
		return false
	}
	return true
}

// expandExtension turns "/skill args" or "/plugin:command args" into the
// message for the assistant; any other text is returned unchanged.
func (g *Gateway) expandExtension(text string) string {
	if g.Extensions == nil {
		return text
	}
	t := strings.TrimSpace(text)
	if len(t) < 2 || (t[0] != '/' && t[0] != '!') {
		return text
	}
	name, args, _ := strings.Cut(t[1:], " ")
	if name == "" || strings.ContainsAny(name, "/\\") { // a path, not a command
		return text
	}
	if out, ok := g.Extensions.Expand(name, args); ok {
		return out
	}
	return text
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// ago describes how long ago t was, briefly.
func ago(t time.Time) string {
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	case d < 7*24*time.Hour:
		return fmt.Sprintf("%dd ago", int(d.Hours()/24))
	}
	return t.Format("2 Jan 2006")
}
