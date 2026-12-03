package tui

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func updateModel(check func(context.Context, bool) (UpdateStatus, error)) *model {
	return newModel(context.Background(), Info{Name: "Chewe", Version: "0.1.0", CheckUpdate: check}, nil, func(string, []string, bool) {})
}

func TestStartupUpdateNotice(t *testing.T) {
	var forced []bool
	m := updateModel(func(_ context.Context, force bool) (UpdateStatus, error) {
		forced = append(forced, force)
		return UpdateStatus{Current: "0.1.0", Latest: "v0.2.0", Available: true,
			Notice: "Chewe v0.2.0 is available (you have v0.1.0). To update, run this in a terminal:\n\n    curl … | sh"}, nil
	})
	msg := m.checkUpdate(false)()
	m.Update(msg)
	if len(forced) != 1 || forced[0] {
		t.Fatalf("startup check must use the cache: %v", forced)
	}
	if got := lastNote(m); !strings.Contains(got, "v0.2.0 is available") || !strings.Contains(got, "curl … | sh") {
		t.Fatalf("notice: %q", got)
	}
}

func TestStartupStaysQuiet(t *testing.T) {
	for _, res := range []struct {
		st  UpdateStatus
		err error
	}{
		{UpdateStatus{Current: "0.1.0", Latest: "v0.1.0"}, nil},
		{UpdateStatus{Current: "0.1.0"}, errors.New("offline")},
	} {
		m := updateModel(func(context.Context, bool) (UpdateStatus, error) { return res.st, res.err })
		before := len(m.entries)
		m.Update(m.checkUpdate(false)())
		if len(m.entries) != before {
			t.Fatalf("startup check spoke up: %q", lastNote(m))
		}
	}
}

func TestUpdateCommandReportsEveryOutcome(t *testing.T) {
	cases := []struct {
		st   UpdateStatus
		err  error
		want string
	}{
		{UpdateStatus{Current: "0.1.0", Latest: "v0.1.0"}, nil, "up to date: v0.1.0"},
		{UpdateStatus{Current: "0.1.0"}, nil, "No release is published yet"},
		{UpdateStatus{Current: "0.1.0"}, errors.New("GitHub answered 403"), "Couldn't check for updates: GitHub answered 403"},
		{UpdateStatus{Current: "0.1.0", Latest: "v0.2.0", Available: true, Notice: "Chewe v0.2.0 is available"}, nil, "v0.2.0 is available"},
	}
	for _, c := range cases {
		var forced bool
		m := updateModel(func(_ context.Context, force bool) (UpdateStatus, error) { forced = force; return c.st, c.err })
		cmd := cmdUpdate(m, "")
		if !strings.Contains(lastNote(m), "Checking") || cmd == nil {
			t.Fatal("no feedback while checking")
		}
		m.Update(cmd())
		if !forced || !strings.Contains(lastNote(m), c.want) {
			t.Errorf("forced=%v, note %q, want %q", forced, lastNote(m), c.want)
		}
	}
}

func TestUpdateCommandWhenChecksAreOff(t *testing.T) {
	m := updateModel(nil)
	if cmd := cmdUpdate(m, ""); cmd != nil || !strings.Contains(lastNote(m), "off") {
		t.Fatalf("got %q", lastNote(m))
	}
	if m.checkUpdate(false) != nil {
		t.Fatal("no startup check without a checker")
	}
}
