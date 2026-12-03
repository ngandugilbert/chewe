package permissions

import (
	"context"
	"fmt"
	"strings"

	"github.com/chewe-ai/chewe/internal/tools"
)

// Help is the usage of /permissions.
const Help = `/permissions                         mode and rules
/permissions mode <readonly|ask|auto|trust>
/permissions allow|ask|deny <rule>   e.g. shell(git status), web_fetch(domain:github.com), github__*
/permissions remove <rule>`

// Command runs /permissions and returns the reply.
func (p *Policy) Command(_ context.Context, args string) string {
	sub, rest, _ := strings.Cut(strings.TrimSpace(args), " ")
	rest = strings.TrimSpace(rest)
	switch strings.ToLower(sub) {
	case "", "list", "show":
		return p.describe()
	case "mode":
		if rest == "" {
			return p.describe()
		}
		m, err := ParseMode(rest)
		if err != nil {
			return err.Error()
		}
		s := p.Settings()
		s.Mode = m
		if err := p.Update(s); err != nil {
			return "Can't: " + err.Error()
		}
		return fmt.Sprintf("Mode is now %s: I %s.", m, modeDesc(m))
	case "allow", "ask", "deny":
		if rest == "" {
			return "Usage: /permissions " + sub + " <rule>"
		}
		if err := p.AddRule(strings.ToLower(sub), rest); err != nil {
			return "Can't: " + err.Error()
		}
		return "Added " + rest + " to " + strings.ToLower(sub) + "."
	case "remove", "rm", "delete":
		ok, err := p.RemoveRule(rest)
		switch {
		case err != nil:
			return "Can't: " + err.Error()
		case !ok:
			return "No rule " + rest + ". /permissions lists them."
		}
		return "Removed " + rest + "."
	case "help":
		return Help
	}
	if _, err := ParseMode(sub); err == nil && rest == "" { // "/permissions auto"
		return p.Command(context.Background(), "mode "+sub)
	}
	return "Unknown option " + sub + ".\n" + Help
}

func modeDesc(m Mode) string {
	for _, x := range Modes {
		if x.Mode == m {
			return x.Desc
		}
	}
	return ""
}

func (p *Policy) describe() string {
	s := p.Settings()
	var b strings.Builder
	fmt.Fprintf(&b, "Mode: %s (I %s)\n\n", s.Mode, modeDesc(s.Mode))
	for _, m := range Modes {
		mark := " "
		if m.Mode == s.Mode {
			mark = "•"
		}
		fmt.Fprintf(&b, "  %s %-9s %s\n", mark, m.Mode, m.Desc)
	}
	for _, l := range []struct {
		name  string
		rules []string
	}{{"Deny", s.Deny}, {"Ask", s.Ask}, {"Allow", s.Allow}} {
		if len(l.rules) == 0 {
			continue
		}
		fmt.Fprintf(&b, "\n%s\n", l.name)
		for _, r := range l.rules {
			fmt.Fprintf(&b, "  %s\n", r)
		}
	}
	b.WriteString("\nDeny rules win over ask rules, which win over allow rules. /permissions help for the options.")
	return b.String()
}

// AskUser is the tool that lets the assistant pause and ask the owner a
// question, optionally with choices, and continue with the answer.
func AskUser() tools.Tool {
	return askUser{tools.New("ask_user",
		"Ask the owner a question and wait for the answer before continuing. Use it when you need a decision or a detail only they have, "+
			"or when a request is ambiguous and guessing could waste work or do the wrong thing. Offer 2-4 options when the choices are clear "+
			"(they can always type something else). Don't use it for things you can look up or decide yourself, and ask one thing at a time.",
		`{"type":"object","properties":{
			"question":{"type":"string","description":"the question, complete and specific"},
			"options":{"type":"array","maxItems":6,"items":{"type":"object","properties":{
				"label":{"type":"string","description":"a short answer, 1-5 words"},
				"description":{"type":"string","description":"what choosing it means"}},"required":["label"]}}
		},"required":["question"]}`,
		tools.RiskOwner,
		func(ctx context.Context, _ tools.Caller, a askArgs) (string, error) {
			asker := tools.AskerFrom(ctx)
			if asker == nil {
				return "", fmt.Errorf("the owner can't be asked right now (this isn't a live conversation); make a sensible choice, and mention the open question in your reply")
			}
			q := tools.Question{Text: a.Question}
			for _, o := range a.Options {
				q.Options = append(q.Options, tools.Option{Label: o.Label, Description: o.Description})
			}
			ans, err := asker.Ask(ctx, q)
			if err != nil {
				if ctx.Err() != nil {
					return "", ctx.Err()
				}
				return "", fmt.Errorf("the owner didn't answer; continue with your best judgement or stop and say what you need")
			}
			return "The owner answered: " + ans, nil
		})}
}

type askArgs struct {
	Question string `json:"question"`
	Options  []struct {
		Label       string `json:"label"`
		Description string `json:"description"`
	} `json:"options"`
}

// askUser waits on a person, so the tool timeout doesn't apply to it.
type askUser struct{ tools.Tool }

func (askUser) Untimed() {}
