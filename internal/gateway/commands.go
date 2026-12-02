package gateway

import (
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
	"help":     "show commands",
	"new":      "start a fresh conversation (memory is kept)",
	"reset":    "same as !new",
	"stop":     "stop what I'm doing right now",
	"status":   "model, usage and memory stats",
	"model":    "show or set the model for this conversation: !model smart | !model anthropic/claude-opus-5-5 | !model default",
	"remember": "save a memory: !remember I prefer metric units",
	"forget":   "forget a memory by id: !forget 12",
	"memories": "list or search memories: !memories [query]",
	"jobs":     "list scheduled tasks",
	"cancel":   "cancel a scheduled task: !cancel 3",
	"approve":  "approve a pairing code (owner): !approve ABCD1234",
	"pending":  "list pending pairing requests (owner)",
}

var commandOrder = []string{"help", "new", "stop", "status", "model", "remember", "forget", "memories", "jobs", "cancel", "approve", "pending"}

// handleCommand runs a command. Returns false if the message should go to the agent instead.
func (g *Gateway) handleCommand(ctx context.Context, in channel.Inbound, owner bool, cmd, args string) bool {
	to := channel.TargetOf(in)
	key := sessionKey(in)
	say := func(format string, a ...any) { g.reply(ctx, to, fmt.Sprintf(format, a...)) }

	ownerOnly := map[string]bool{"remember": true, "forget": true, "memories": true, "jobs": true, "cancel": true, "approve": true, "pending": true, "model": true}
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
		say("%s", b.String())

	case "new", "reset":
		g.lanes.Cancel(key)
		if _, err := g.store.EnsureSession(ctx, store.Session{ID: key, Channel: in.Channel, ChatID: in.ChatID, ThreadID: in.ThreadID, UserID: in.UserID}); err == nil {
			_ = g.store.ResetSession(ctx, key)
		}
		say("Fresh start. I still remember what I've learned about you.")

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
		sess, _ := g.store.GetSession(ctx, key)
		model := "(default)"
		if sess != nil && sess.Model != "" {
			model = sess.Model
		}
		day, _ := g.store.UsageSince(ctx, "", time.Now().Add(-24*time.Hour))
		facts, _ := g.store.ListMemories(ctx, "", 10000)
		say("Model: %s\nUptime: %s\nLast 24h tokens: %d in / %d out (%d cached)\nMemories: %d\nProviders: %s",
			model, time.Since(g.started).Round(time.Second), day.InputTokens, day.OutputTokens, day.CacheReadTokens,
			len(facts), strings.Join(g.router.Providers(), ", "))

	case "model":
		if _, err := g.store.EnsureSession(ctx, store.Session{ID: key, Channel: in.Channel, ChatID: in.ChatID, ThreadID: in.ThreadID, UserID: in.UserID}); err != nil {
			say("Error: %v", err)
			return true
		}
		if args == "" {
			sess, _ := g.store.GetSession(ctx, key)
			cur := "(default)"
			if sess != nil && sess.Model != "" {
				cur = sess.Model
			}
			say("Current model: %s", cur)
			return true
		}
		if args == "default" {
			_ = g.store.SetSessionModel(ctx, key, "")
			say("Using the default model.")
			return true
		}
		chain, err := g.router.Chain(args)
		if err != nil {
			say("Can't use that model: %v", err)
			return true
		}
		_ = g.store.SetSessionModel(ctx, key, args)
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

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}
