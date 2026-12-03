// Package permissions decides whether the assistant may run a tool call:
// on its own, after asking the owner, or not at all.
//
// Every tool has an effect: it reads, changes the assistant's own state
// (memory, profile, schedules), writes workspace files, runs programs, or
// acts in the world (plugin tools). The mode sets how much runs unasked:
//
//	ask       reads and the assistant's own state run; everything else asks
//	auto      also workspace writes; programs and plugin tools are checked by
//	          a background model against what the owner asked for, and the
//	          owner is asked only when it has doubts (the default)
//	trust     everything runs
//	readonly  only reads and the assistant's own state; the rest is refused
//
// Rules refine the mode: deny rules always win, then ask rules, then allow
// rules ("shell(git status)", "web_fetch(domain:github.com)", see Rule).
// When asked, the owner can allow once, always allow (which saves a rule),
// or deny, optionally saying what to do instead.
package permissions

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"

	"github.com/chewe-ai/chewe/internal/tools"
)

// Mode sets how much runs without asking.
type Mode string

// Modes.
const (
	ModeAsk      Mode = "ask"
	ModeAuto     Mode = "auto"
	ModeTrust    Mode = "trust"
	ModeReadOnly Mode = "readonly"
)

// Modes lists the modes with what they do, in order of increasing freedom.
var Modes = []struct {
	Mode Mode
	Desc string
}{
	{ModeReadOnly, "only looks things up and keeps its own notes; refuses the rest"},
	{ModeAsk, "asks before writing files, running commands or using plugin tools"},
	{ModeAuto, "runs what fits your request; asks when a check finds it risky or not asked for"},
	{ModeTrust, "runs everything without asking (deny rules still apply)"},
}

// ParseMode reads a mode name.
func ParseMode(s string) (Mode, error) {
	s = strings.ToLower(strings.TrimSpace(s))
	switch s {
	case "", "default":
		return ModeAuto, nil
	case "manual":
		return ModeAsk, nil
	case "bypass", "yolo":
		return ModeTrust, nil
	case "plan", "read-only", "read":
		return ModeReadOnly, nil
	}
	for _, m := range Modes {
		if string(m.Mode) == s {
			return m.Mode, nil
		}
	}
	return "", fmt.Errorf("unknown mode %q (readonly, ask, auto or trust)", s)
}

// Settings are what the config holds.
type Settings struct {
	Mode  Mode
	Allow []string
	Ask   []string
	Deny  []string
}

// Classifier judges a call in auto mode.
type Classifier interface {
	// Classify returns ok when the call clearly serves what the owner
	// asked for and carries no serious risk; otherwise the reason.
	Classify(ctx context.Context, a tools.Approval) (ok bool, reason string, err error)
}

// Policy is the permission gate. It is safe for concurrent use.
type Policy struct {
	mu               sync.RWMutex
	mode             Mode
	allow, ask, deny []Rule

	// Classifier checks calls in auto mode; without one, auto asks
	// instead.
	Classifier Classifier
	// Save persists changed settings (rules added from a prompt, a new
	// mode). Optional.
	Save func(Settings) error
	Log  *slog.Logger

	promptMu sync.Mutex // one prompt at a time: parallel calls queue up
}

var _ tools.Gate = (*Policy)(nil)

// New builds a policy from settings.
func New(s Settings) (*Policy, error) {
	p := &Policy{Log: slog.Default()}
	if err := p.apply(s); err != nil {
		return nil, err
	}
	return p, nil
}

func (p *Policy) apply(s Settings) error {
	mode, err := ParseMode(string(s.Mode))
	if err != nil {
		return err
	}
	allow, err := ParseRules(s.Allow)
	if err != nil {
		return err
	}
	ask, err := ParseRules(s.Ask)
	if err != nil {
		return err
	}
	deny, err := ParseRules(s.Deny)
	if err != nil {
		return err
	}
	p.mu.Lock()
	p.mode, p.allow, p.ask, p.deny = mode, allow, ask, deny
	p.mu.Unlock()
	return nil
}

// Settings returns the current settings.
func (p *Policy) Settings() Settings {
	p.mu.RLock()
	defer p.mu.RUnlock()
	str := func(rs []Rule) []string {
		out := make([]string, len(rs))
		for i, r := range rs {
			out[i] = r.String()
		}
		return out
	}
	return Settings{Mode: p.mode, Allow: str(p.allow), Ask: str(p.ask), Deny: str(p.deny)}
}

// Mode returns the current mode.
func (p *Policy) Mode() Mode {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.mode
}

// Update replaces the settings and saves them.
func (p *Policy) Update(s Settings) error {
	if err := p.apply(s); err != nil {
		return err
	}
	if p.Save != nil {
		return p.Save(p.Settings())
	}
	return nil
}

// builtinEffects classifies the built-in tools; anything else (plugin
// tools) acts in the world unless it says otherwise.
var builtinEffects = map[string]tools.Effect{
	"current_time": tools.EffectRead, "web_fetch": tools.EffectRead, "workspace_read": tools.EffectRead,
	"workspace_list": tools.EffectRead, "memory_search": tools.EffectRead, "skill_load": tools.EffectRead,
	"list_tasks": tools.EffectRead, "process_list": tools.EffectRead, "process_output": tools.EffectRead,

	"memory_save": tools.EffectSelf, "memory_update": tools.EffectSelf, "memory_forget": tools.EffectSelf,
	"profile_update": tools.EffectSelf, "schedule_task": tools.EffectSelf, "cancel_task": tools.EffectSelf,
	"send_file": tools.EffectSelf, "ask_user": tools.EffectSelf,

	"workspace_write": tools.EffectWrite,
	"shell":           tools.EffectExec, "process_stop": tools.EffectExec,
}

// EffectOf says what a tool can change.
func EffectOf(t tools.Tool) tools.Effect {
	if e, ok := t.(tools.Effecter); ok {
		return e.Effect()
	}
	if e, ok := builtinEffects[t.Spec().Name]; ok {
		return e
	}
	return tools.EffectExternal
}

// verdict is the outcome before asking.
type verdict int

const (
	allow verdict = iota
	prompt
	refuse
)

// Check implements tools.Gate.
func (p *Policy) Check(ctx context.Context, a tools.Approval) error {
	name := a.Tool.Spec().Name
	effect := EffectOf(a.Tool)
	if !a.Caller.IsOwner { // strangers only ever get lookups
		if effect == tools.EffectRead {
			return nil
		}
		return errors.New("only the owner can have me do that")
	}
	v, why := p.decide(ctx, name, effect, a)
	switch v {
	case allow:
		return nil
	case refuse:
		return errors.New(why)
	}
	return p.askOwner(ctx, a, why)
}

// decide applies rules and the mode; why explains a prompt or refusal.
func (p *Policy) decide(ctx context.Context, name string, effect tools.Effect, a tools.Approval) (verdict, string) {
	p.mu.RLock()
	mode, allowRules, askRules, denyRules := p.mode, p.allow, p.ask, p.deny
	p.mu.RUnlock()

	matches := func(rules []Rule, strict bool) (string, bool) {
		if name == "shell" {
			cmd := subject(name, a.Args)
			if strict {
				for _, r := range rules {
					if r.matchTool(name) && touchesShell([]Rule{r}, cmd) {
						return r.String(), true
					}
				}
				return "", false
			}
			return "", allowsShell(rules, cmd)
		}
		for _, r := range rules {
			if r.Matches(name, a.Args) {
				return r.String(), true
			}
		}
		return "", false
	}
	if rule, ok := matches(denyRules, true); ok {
		return refuse, "blocked by the owner's rule " + rule + "; don't try to get around it"
	}
	if rule, ok := matches(askRules, true); ok {
		return prompt, "your rule " + rule + " asks first"
	}
	if _, ok := matches(allowRules, false); ok {
		return allow, ""
	}

	switch mode {
	case ModeTrust:
		return allow, ""
	case ModeReadOnly:
		if effect <= tools.EffectSelf {
			return allow, ""
		}
		return refuse, "read-only mode is on, so I can't " + verb(effect) + "; tell the owner what you would do instead, or ask them to switch modes with /permissions"
	case ModeAsk:
		if effect <= tools.EffectSelf {
			return allow, ""
		}
		return prompt, ""
	}
	// auto
	if effect <= tools.EffectWrite {
		return allow, ""
	}
	if p.Classifier == nil {
		return prompt, ""
	}
	ok, reason, err := p.Classifier.Classify(ctx, a)
	switch {
	case err != nil:
		p.Log.Warn("permission check failed; asking instead", "tool", name, "err", err)
		return prompt, "the automatic check couldn't run"
	case ok:
		return allow, ""
	}
	return prompt, reason
}

func verb(e tools.Effect) string {
	switch e {
	case tools.EffectWrite:
		return "write files"
	case tools.EffectExec:
		return "run commands"
	case tools.EffectExternal:
		return "use tools that act outside"
	}
	return "do that"
}

// Answers offered in prompts.
const (
	answerAllow  = "Allow"
	answerAlways = "Always allow"
	answerDeny   = "Deny"
)

// askOwner prompts for one call; why is shown with it.
func (p *Policy) askOwner(ctx context.Context, a tools.Approval, why string) error {
	name := a.Tool.Spec().Name
	if a.Asker == nil {
		msg := "this needs the owner's approval and they can't be asked right now"
		if why != "" {
			msg += " (" + why + ")"
		}
		return errors.New(msg + "; tell them in your reply what you wanted to do")
	}
	p.promptMu.Lock()
	defer p.promptMu.Unlock()
	if ctx.Err() != nil {
		return ctx.Err()
	}

	q := tools.Question{Approval: true, Text: describe(name, a.Args), Detail: detail(a, why)}
	q.Options = []tools.Option{{Label: answerAllow, Description: "just this once"}}
	suggestion := Suggest(name, a.Args)
	if suggestion != "" {
		q.Options = append(q.Options, tools.Option{Label: answerAlways + " " + suggestion, Description: "and don't ask again for this"})
	}
	q.Options = append(q.Options, tools.Option{Label: answerDeny, Description: "or type what to do instead"})

	ans, err := a.Asker.Ask(ctx, q)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New("the owner didn't approve this (no answer); don't retry it without asking")
	}
	ans = strings.TrimSpace(ans)
	switch {
	case strings.EqualFold(ans, answerAllow), strings.EqualFold(ans, "yes"), strings.EqualFold(ans, "y"):
		return nil
	case suggestion != "" && strings.EqualFold(ans, answerAlways+" "+suggestion), strings.EqualFold(ans, "always"):
		if suggestion != "" {
			if err := p.AddRule("allow", suggestion); err != nil {
				p.Log.Warn("saving rule", "rule", suggestion, "err", err)
			}
		}
		return nil
	case strings.EqualFold(ans, answerDeny), strings.EqualFold(ans, "no"), strings.EqualFold(ans, "n"):
		return errors.New("the owner denied this; don't retry it, and ask if you're unsure what they want")
	}
	return fmt.Errorf("the owner didn't allow this and said: %q", ans)
}

// describe is the prompt's headline.
func describe(name string, args json.RawMessage) string {
	switch subj := subject(name, args); {
	case name == "shell" && subj != "":
		return "Run this command?"
	case name == "workspace_write" && subj != "":
		return "Write " + subj + "?"
	case name == "web_fetch" && subj != "":
		return "Fetch " + subj + "?"
	}
	return "Use " + name + "?"
}

func detail(a tools.Approval, why string) string {
	var b strings.Builder
	name := a.Tool.Spec().Name
	if subj := subject(name, a.Args); subj != "" && name == "shell" {
		b.WriteString(subj)
	} else if args := compactJSON(a.Args); args != "{}" && args != "" {
		if len(args) > 600 {
			args = args[:600] + "…"
		}
		b.WriteString(args)
	}
	if why != "" {
		if b.Len() > 0 {
			b.WriteString("\n")
		}
		b.WriteString("Why I'm asking: " + why)
	}
	return b.String()
}

func compactJSON(raw json.RawMessage) string {
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return string(raw)
	}
	b, _ := json.Marshal(v)
	return string(b)
}

// AddRule adds a rule to the allow, ask or deny list and saves.
func (p *Policy) AddRule(list, rule string) error {
	r, err := ParseRule(rule)
	if err != nil {
		return err
	}
	s := p.Settings()
	target := map[string]*[]string{"allow": &s.Allow, "ask": &s.Ask, "deny": &s.Deny}[list]
	if target == nil {
		return fmt.Errorf("unknown list %q (allow, ask or deny)", list)
	}
	if !slices.Contains(*target, r.String()) {
		*target = append(*target, r.String())
	}
	return p.Update(s)
}

// RemoveRule removes a rule from whichever lists hold it.
func (p *Policy) RemoveRule(rule string) (bool, error) {
	s := p.Settings()
	found := false
	for _, l := range []*[]string{&s.Allow, &s.Ask, &s.Deny} {
		before := len(*l)
		*l = slices.DeleteFunc(*l, func(x string) bool { return strings.EqualFold(strings.TrimSpace(x), strings.TrimSpace(rule)) })
		found = found || len(*l) != before
	}
	if !found {
		return false, nil
	}
	return true, p.Update(s)
}
