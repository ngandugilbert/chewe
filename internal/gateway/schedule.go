package gateway

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/chewe-ai/chewe/internal/channel"
	"github.com/chewe-ai/chewe/internal/llm"
	"github.com/chewe-ai/chewe/internal/store"
	"github.com/chewe-ai/chewe/internal/tools"
)

// ParseSchedule normalises a human schedule into a stored form and returns the first run.
//
//	"in 20m" / "in 2h"         -> "at <rfc3339>" (one-shot)
//	"at 2026-12-03 09:00"      -> "at <rfc3339>" (one-shot, local time; RFC 3339 also accepted)
//	"every 30m"                -> repeats (minimum 1m)
//	"daily 08:30"              -> every day at that local time
//	"weekdays 08:30"           -> Monday–Friday at that local time
func ParseSchedule(spec string, now time.Time, loc *time.Location) (string, time.Time, error) {
	spec = strings.TrimSpace(strings.ToLower(spec))
	kind, rest, _ := strings.Cut(spec, " ")
	rest = strings.TrimSpace(rest)
	switch kind {
	case "in":
		d, err := time.ParseDuration(strings.ReplaceAll(rest, " ", ""))
		if err != nil || d <= 0 {
			return "", time.Time{}, fmt.Errorf("bad duration %q (use e.g. 20m, 2h, 1h30m)", rest)
		}
		at := now.Add(d)
		return "at " + at.Format(time.RFC3339), at, nil
	case "at":
		at, err := time.Parse(time.RFC3339, strings.ToUpper(rest))
		if err != nil {
			at, err = time.ParseInLocation("2006-01-02 15:04", rest, loc)
		}
		if err != nil {
			return "", time.Time{}, fmt.Errorf("bad time %q (use YYYY-MM-DD HH:MM)", rest)
		}
		if !at.After(now) {
			return "", time.Time{}, fmt.Errorf("time %s is in the past", at.Format(time.RFC1123))
		}
		return "at " + at.Format(time.RFC3339), at, nil
	case "every":
		d, err := time.ParseDuration(strings.ReplaceAll(rest, " ", ""))
		if err != nil || d < time.Minute {
			return "", time.Time{}, fmt.Errorf("bad interval %q (minimum 1m)", rest)
		}
		norm := "every " + d.String()
		return norm, now.Add(d), nil
	case "daily", "weekdays":
		if _, err := time.Parse("15:04", rest); err != nil {
			return "", time.Time{}, fmt.Errorf("bad time of day %q (use HH:MM)", rest)
		}
		norm := kind + " " + rest
		next, _ := NextRun(norm, now, loc)
		return norm, next, nil
	}
	return "", time.Time{}, fmt.Errorf("unknown schedule %q", spec)
}

// NextRun returns the next run strictly after `after`; zero time means no more runs.
func NextRun(schedule string, after time.Time, loc *time.Location) (time.Time, error) {
	kind, rest, _ := strings.Cut(schedule, " ")
	switch kind {
	case "at":
		return time.Time{}, nil
	case "every":
		d, err := time.ParseDuration(rest)
		if err != nil {
			return time.Time{}, err
		}
		return after.Add(d), nil
	case "daily", "weekdays":
		hm, err := time.Parse("15:04", rest)
		if err != nil {
			return time.Time{}, err
		}
		local := after.In(loc)
		next := time.Date(local.Year(), local.Month(), local.Day(), hm.Hour(), hm.Minute(), 0, 0, loc)
		for !next.After(after) || (kind == "weekdays" && (next.Weekday() == time.Saturday || next.Weekday() == time.Sunday)) {
			next = next.AddDate(0, 0, 1)
		}
		return next, nil
	}
	return time.Time{}, fmt.Errorf("unknown schedule %q", schedule)
}

// ScheduleTools lets the agent create, list and cancel its own scheduled tasks.
// A task runs as a prompt to the agent in the conversation where it was made.
func (g *Gateway) ScheduleTools(loc *time.Location) []tools.Tool {
	type addArgs struct {
		When   string `json:"when"`
		Prompt string `json:"prompt"`
		Name   string `json:"name"`
	}
	type cancelArgs struct {
		ID int64 `json:"id"`
	}
	type none struct{}
	return []tools.Tool{
		tools.New("schedule_task",
			"Schedule a task for yourself: a reminder or a recurring routine. At the scheduled time you receive `prompt` as an instruction in this same conversation and your reply is delivered to the owner. "+
				"`when` is one of: 'in 20m', 'in 2h', 'at YYYY-MM-DD HH:MM' (owner's local time), 'every 1h', 'daily 08:30', 'weekdays 08:30'. "+
				"Write the prompt as an instruction to your future self, e.g. 'Remind the owner to call the dentist.'",
			`{"type":"object","properties":{"when":{"type":"string"},"prompt":{"type":"string"},"name":{"type":"string","description":"short label"}},"required":["when","prompt"]}`,
			tools.RiskOwner,
			func(ctx context.Context, c tools.Caller, a addArgs) (string, error) {
				norm, next, err := ParseSchedule(a.When, time.Now(), loc)
				if err != nil {
					return "", err
				}
				if a.Name == "" {
					a.Name = clipRunes(a.Prompt, 40)
				}
				id, err := g.store.AddJob(ctx, store.Job{Name: a.Name, Schedule: norm, Prompt: a.Prompt, Channel: c.Channel, ChatID: c.ChatID, ThreadID: c.ThreadID, NextRun: next})
				if err != nil {
					return "", err
				}
				return fmt.Sprintf("scheduled task #%d (%s), first run %s", id, norm, next.In(loc).Format("Mon 2 Jan 15:04 MST")), nil
			}),
		tools.New("list_tasks", "List your scheduled tasks.", `{"type":"object","properties":{}}`, tools.RiskOwner,
			func(ctx context.Context, _ tools.Caller, _ none) (string, error) {
				jobs, err := g.store.ListJobs(ctx)
				if err != nil {
					return "", err
				}
				if len(jobs) == 0 {
					return "no scheduled tasks", nil
				}
				var b strings.Builder
				for _, j := range jobs {
					fmt.Fprintf(&b, "#%d %q %s next=%s prompt=%q\n", j.ID, j.Name, j.Schedule, j.NextRun.In(loc).Format("2006-01-02 15:04"), j.Prompt)
				}
				return b.String(), nil
			}),
		tools.New("cancel_task", "Cancel a scheduled task by id.", `{"type":"object","properties":{"id":{"type":"integer"}},"required":["id"]}`, tools.RiskOwner,
			func(ctx context.Context, _ tools.Caller, a cancelArgs) (string, error) {
				if err := g.store.DisableJob(ctx, a.ID); err != nil {
					return "", err
				}
				return fmt.Sprintf("cancelled task #%d", a.ID), nil
			}),
	}
}

// runScheduler fires due jobs and heartbeats.
func (g *Gateway) runScheduler(ctx context.Context) {
	tick := time.NewTicker(20 * time.Second)
	defer tick.Stop()
	var lastBeat time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-tick.C:
			g.runDueJobs(ctx, now)
			hb := g.cfg.Heartbeat
			if hb.Every > 0 && now.Sub(lastBeat) >= hb.Every && g.inActiveHours(now) {
				lastBeat = now
				go g.heartbeat(ctx)
			}
		}
	}
}

func (g *Gateway) runDueJobs(ctx context.Context, now time.Time) {
	jobs, err := g.store.DueJobs(ctx, now)
	if err != nil {
		g.log.Warn("due jobs", "err", err)
		return
	}
	loc := g.loc()
	for _, j := range jobs {
		next, err := NextRun(j.Schedule, now, loc)
		if err != nil {
			g.log.Warn("bad job schedule; disabling", "job", j.ID, "err", err)
		}
		// Mark first so a crash mid-run never fires the same job twice.
		if err := g.store.MarkJobRun(ctx, j.ID, now, next); err != nil {
			g.log.Warn("mark job", "err", err)
			continue
		}
		in := channel.Inbound{
			Channel: j.Channel, ChatID: j.ChatID, ThreadID: j.ThreadID,
			UserID: g.ownerFor(j.Channel), IsDM: true, Mentioned: true,
			Text: fmt.Sprintf("[Scheduled task #%d %q fired at %s]\n%s", j.ID, j.Name, now.In(loc).Format("Mon 2 Jan 15:04"), j.Prompt),
		}
		g.log.Info("running scheduled task", "job", j.ID, "name", j.Name)
		g.lanes.Enqueue(sessionKey(in), in)
	}
}

const heartbeatPrompt = `[Heartbeat] This is a scheduled, private check-in; the owner did not send this message.
Review your heartbeat checklist below, your memories and any open commitments from recent conversations.
If something genuinely needs the owner's attention now, write the message you want to send them (brief, actionable).
Otherwise reply with exactly: HEARTBEAT_OK

<heartbeat_checklist>
%s
</heartbeat_checklist>`

func (g *Gateway) heartbeat(ctx context.Context) {
	hb := g.cfg.Heartbeat
	if g.channel(hb.Channel) == nil || hb.ChatID == "" {
		return
	}
	checklist := g.brain.Workspace().Read("HEARTBEAT.md")
	in := channel.Inbound{Channel: hb.Channel, ChatID: hb.ChatID, ThreadID: hb.ThreadID, UserID: g.ownerFor(hb.Channel), IsDM: true}
	sess, err := g.store.EnsureSession(ctx, store.Session{ID: sessionKey(in), Channel: in.Channel, ChatID: in.ChatID, ThreadID: in.ThreadID, UserID: in.UserID})
	if err != nil {
		return
	}
	caller := tools.Caller{SessionID: sess.ID, Channel: in.Channel, ChatID: in.ChatID, ThreadID: in.ThreadID, UserID: in.UserID, IsOwner: true}
	text := g.runAndReply(ctx, sess, caller, llm.UserText(fmt.Sprintf(heartbeatPrompt, checklist)), channel.TargetOf(in), true)
	text = strings.TrimSpace(text)
	if text == "" || strings.Contains(text, "HEARTBEAT_OK") {
		return
	}
	// Deliver, and record the exchange so the owner can reply in context.
	g.reply(ctx, channel.Target{Channel: in.Channel, ChatID: in.ChatID, ThreadID: in.ThreadID}, text)
	_, _ = g.store.AppendMessage(ctx, sess.ID, llm.UserText("[Heartbeat check-in]"))
	_, _ = g.store.AppendMessage(ctx, sess.ID, llm.Message{Role: llm.RoleAssistant, Parts: []llm.Part{llm.Text(text)}})
}

func (g *Gateway) inActiveHours(now time.Time) bool {
	hb := g.cfg.Heartbeat
	if hb.StartHour == 0 && hb.EndHour == 0 {
		return true
	}
	h := now.In(g.loc()).Hour()
	if hb.StartHour <= hb.EndHour {
		return h >= hb.StartHour && h < hb.EndHour
	}
	return h >= hb.StartHour || h < hb.EndHour // window crosses midnight
}

func (g *Gateway) ownerFor(ch string) string {
	if o := g.policy(ch).Owners; len(o) > 0 {
		return o[0]
	}
	return ""
}

func (g *Gateway) loc() *time.Location {
	if g.Location != nil {
		return g.Location
	}
	return time.Local
}

func clipRunes(s string, n int) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) <= n {
		return string(r)
	}
	return string(r[:n]) + "…"
}
