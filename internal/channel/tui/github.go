package tui

import (
	"context"
	"fmt"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
)

// GitHubLoginRequest connects GitHub Copilot.
type GitHubLoginRequest struct {
	Provider string
	// Method is "device" (sign in on GitHub with a code), "gh" (the GitHub
	// CLI's login) or "token" (a pasted token).
	Method string
	// Domain is a GitHub Enterprise host; empty for github.com.
	Domain string
	Token  string
	// ClientID is a GitHub OAuth app to use for the device sign-in (and
	// remember), when none is set up yet.
	ClientID string
}

// GitHubLogin is a Copilot connection in progress.
type GitHubLogin struct {
	// Code and URL are set for the device sign-in: enter Code at URL.
	Code, URL string
	// Wait finishes connecting (for the device sign-in, once approved).
	Wait func(ctx context.Context) (LoginResult, error)
}

// githubLoginMenu offers the ways to connect GitHub Copilot.
func (m *model) githubLoginMenu(p ProviderInfo) tea.Cmd {
	items := []pickItem{
		{title: "Sign in with GitHub", detail: "enter a code on github.com", value: "device"},
		{title: "Sign in with GitHub Enterprise", detail: "your company's GitHub", value: "enterprise"},
		{title: "Use my GitHub CLI login", detail: "the account gh is signed in with", value: "gh"},
		{title: "Paste a token", detail: "a fine-grained token with the Copilot Requests permission", value: "token"},
	}
	m.dlg = newPicker("Connect "+p.Name, "Uses your Copilot subscription (Free, Pro, Pro+, Business or Enterprise).", items,
		func(m *model, it pickItem) tea.Cmd {
			m.dlg = nil
			if (it.value == "device" || it.value == "enterprise") && !p.DeviceReady {
				return m.githubAppForm(p, it.value == "enterprise")
			}
			switch it.value {
			case "device":
				return m.githubConnect(p, GitHubLoginRequest{Provider: p.ID, Method: "device"})
			case "gh":
				return m.githubConnect(p, GitHubLoginRequest{Provider: p.ID, Method: "gh"})
			case "enterprise":
				m.dlg = newForm("GitHub Enterprise", "The address of your company's GitHub.",
					[]Field{{Key: "domain", Label: "GitHub Enterprise address", Hint: "company.ghe.com"}},
					func(v map[string]string) tea.Cmd {
						return func() tea.Msg {
							return opDoneMsg{then: func(m *model) tea.Cmd {
								return m.githubConnect(p, GitHubLoginRequest{Provider: p.ID, Method: "device", Domain: v["domain"]})
							}}
						}
					})
			case "token":
				help := "Create a fine-grained personal access token with the \"Copilot Requests\" permission at " + p.KeyURL +
					" (or paste any GitHub token whose account has Copilot). It is stored in the .env file next to your config."
				f := newForm("Connect "+p.Name, help, []Field{
					{Key: "token", Label: "Token", Secret: true},
					{Key: "domain", Label: "GitHub Enterprise address", Hint: "leave empty for github.com", Optional: true},
				}, func(v map[string]string) tea.Cmd {
					return func() tea.Msg {
						return opDoneMsg{then: func(m *model) tea.Cmd {
							return m.githubConnect(p, GitHubLoginRequest{Provider: p.ID, Method: "token", Token: v["token"], Domain: v["domain"]})
						}}
					}
				})
				m.dlg = f
			}
			return nil
		})
	return nil
}

// githubAppForm asks for the GitHub OAuth app the device sign-in uses,
// the first time.
func (m *model) githubAppForm(p ProviderInfo, enterprise bool) tea.Cmd {
	help := strings.Join([]string{
		"The device sign-in needs a GitHub OAuth app (one-time setup, about a minute):",
		"1. Open https://github.com/settings/applications/new",
		"2. Any name (e.g. chewe), homepage http://localhost, callback http://localhost",
		`3. Register it, tick "Enable Device Flow" and save`,
		"4. Paste its Client ID below (it isn't secret; no client secret is needed)",
		"",
		`No time for that? Esc, then "Use my GitHub CLI login" or "Paste a token".`,
	}, "\n")
	fields := []Field{{Key: "client_id", Label: "Client ID", Hint: "Ov23li…"}}
	if enterprise {
		fields = append(fields, Field{Key: "domain", Label: "GitHub Enterprise address", Hint: "company.ghe.com"})
	}
	m.dlg = newForm("Set up GitHub sign-in", help, fields, func(v map[string]string) tea.Cmd {
		return func() tea.Msg {
			return opDoneMsg{then: func(m *model) tea.Cmd {
				return m.githubConnect(p, GitHubLoginRequest{Provider: p.ID, Method: "device", ClientID: v["client_id"], Domain: v["domain"]})
			}}
		}
	})
	return nil
}

// githubConnect starts a connection and, for the device sign-in, shows the
// code while waiting for approval.
func (m *model) githubConnect(p ProviderInfo, req GitHubLoginRequest) tea.Cmd {
	ctx, cancel := context.WithTimeout(m.ctx, 16*time.Minute)
	wait := &waitDialog{title: "Connecting " + p.Name, body: "Checking your GitHub account…", cancel: cancel}
	m.dlg = wait
	m.layout()
	finish := func(res LoginResult, err error) tea.Msg {
		cancel()
		return callMsg{fn: func(m *model) tea.Cmd {
			if m.dlg == wait {
				m.dlg = nil
				m.layout()
			}
			if err != nil {
				if wait.closed {
					return nil // the owner pressed esc
				}
				m.note(toneErr, "Couldn't connect "+p.Name+": "+err.Error())
				return nil
			}
			msg := "Connected " + p.Name + "."
			if res.Models > 0 {
				msg = fmt.Sprintf("Connected %s — %d models available.", p.Name, res.Models)
			}
			m.note(toneOK, msg)
			return m.openModelPicker(res.Provider, "Now choose a model from "+p.Name)
		}}
	}
	return func() tea.Msg {
		gl, err := m.ctl.StartGitHubLogin(ctx, req)
		if err != nil {
			return finish(LoginResult{}, err)
		}
		if gl.Code == "" {
			res, err := gl.Wait(ctx)
			return finish(res, err)
		}
		// Show the code, then wait for approval in a second command.
		return callMsg{fn: func(m *model) tea.Cmd {
			wait.code = gl.Code
			wait.body = "Open " + gl.URL + " (it may have opened already), enter the code below and approve. This finishes on its own."
			return func() tea.Msg {
				res, err := gl.Wait(ctx)
				return finish(res, err)
			}
		}}
	}
}

// waitDialog shows progress (and a device code) until the work finishes
// or the owner presses esc.
type waitDialog struct {
	title, body, code string
	cancel            context.CancelFunc
	closed            bool // the owner pressed esc
}

func (d *waitDialog) update(_ *model, msg tea.Msg) (tea.Cmd, bool) {
	if k, ok := msg.(tea.KeyPressMsg); ok && k.String() == "esc" {
		d.closed = true
		d.cancel()
		return nil, true
	}
	return nil, false
}

func (d *waitDialog) view(m *model, w, h int) string {
	lines := []string{styleStatus.Render(d.title), ""}
	for l := range strings.SplitSeq(lipgloss.NewStyle().Width(w).Render(d.body), "\n") {
		lines = append(lines, styleMuted.Render(l))
	}
	if d.code != "" {
		box := lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(colAccent).Padding(0, 2)
		lines = append(lines, "")
		lines = append(lines, strings.Split(box.Render(lipgloss.NewStyle().Bold(true).Foreground(colText).Render(d.code)), "\n")...)
	}
	lines = append(lines, "", m.sp.View()+" "+styleStatus.Render("waiting…"))
	if len(lines) > h {
		lines = lines[len(lines)-h:]
	}
	for len(lines) < h {
		lines = append(lines, "")
	}
	return strings.Join(lines, "\n")
}

func (d *waitDialog) hints() [][2]string { return [][2]string{{"esc", "cancel"}} }
