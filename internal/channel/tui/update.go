package tui

import (
	"context"
	"time"

	tea "charm.land/bubbletea/v2"
)

// updateMsg carries the result of an update check.
type updateMsg struct {
	status UpdateStatus
	err    error
	forced bool // asked for with /update: report every outcome
}

// checkUpdate looks for a newer release in the background. The check at
// startup uses the daily cache and stays quiet unless there's an update.
func (m *model) checkUpdate(force bool) tea.Cmd {
	check := m.info.CheckUpdate
	if check == nil {
		return nil
	}
	ctx := m.ctx
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		st, err := check(ctx, force)
		return updateMsg{status: st, err: err, forced: force}
	}
}

func (m *model) onUpdate(msg updateMsg) {
	switch {
	case msg.status.Available:
		m.note(toneOK, "⬆ "+msg.status.Notice)
	case !msg.forced:
		// Startup: no news is good news, and a failed check isn't worth a word.
	case msg.err != nil:
		m.note(toneErr, "Couldn't check for updates: "+msg.err.Error())
	case msg.status.Latest == "":
		m.note(toneInfo, "You're running "+vPrefix(msg.status.Current)+". No release is published yet to compare with.")
	default:
		m.note(toneOK, "You're up to date: "+vPrefix(msg.status.Current)+" is the latest release.")
	}
}

func cmdUpdate(m *model, _ string) tea.Cmd {
	if m.info.CheckUpdate == nil {
		m.note(toneInfo, "Update checks are off (update_check: false in the config, or CHEWE_NO_UPDATE_CHECK is set), or this is a development build.")
		return nil
	}
	m.note(toneInfo, "Checking for a newer version…")
	return m.checkUpdate(true)
}

func vPrefix(v string) string {
	if v != "" && v[0] != 'v' && v[0] != '(' {
		return "v" + v
	}
	return v
}
