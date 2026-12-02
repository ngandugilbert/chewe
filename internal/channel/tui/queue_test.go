package tui

import (
	"context"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
)

type sentMsg struct {
	text      string
	interrupt bool
}

func queueModel(t *testing.T) (*model, *[]sentMsg) {
	t.Helper()
	var sent []sentMsg
	m := newModel(context.Background(), Info{Name: "Chewe"}, nil, func(s string, _ []string, i bool) { sent = append(sent, sentMsg{s, i}) })
	m.Update(tea.WindowSizeMsg{Width: 90, Height: 30})
	return m, &sent
}

func ctrl(m *model, r rune) {
	_, cmd := m.Update(tea.KeyPressMsg{Code: r, Mod: tea.ModCtrl})
	run(m, cmd)
}

func TestFollowUpsQueueWhileReplying(t *testing.T) {
	m, sent := queueModel(t)
	press(m, "plan my week")
	press(m, "enter")
	m.Update(deltaMsg("Sure, let me look at your calendar"))

	// Two follow-ups while it replies: queued, not sent, not yet in the transcript.
	press(m, "include the gym")
	press(m, "enter")
	press(m, "and keep friday free")
	press(m, "enter")
	if len(*sent) != 1 || len(m.queue) != 2 {
		t.Fatalf("sent=%v queue=%v", *sent, m.queue)
	}
	f := plainFrame(m)
	checkFits(t, "queue tray", frame(m), 90, 30)
	for _, want := range []string{"2 queued", "› include the gym", "› and keep friday free", "ctrl+s send now"} {
		if !strings.Contains(f, want) {
			t.Errorf("frame missing %q:\n%s", want, f)
		}
	}

	// The reply finishes: both follow-ups go out together, as one message.
	m.Update(replyMsg("Here's your week."))
	_, cmd := m.Update(doneMsg{})
	run(m, cmd)
	if len(*sent) != 2 || (*sent)[1].text != "include the gym\n\nand keep friday free" || (*sent)[1].interrupt {
		t.Fatalf("after done: %+v", *sent)
	}
	if len(m.queue) != 0 || m.pending != 1 {
		t.Fatalf("queue=%v pending=%d", m.queue, m.pending)
	}
}

func TestSendNowInterrupts(t *testing.T) {
	m, sent := queueModel(t)
	press(m, "write a long essay")
	press(m, "enter")
	m.Update(deltaMsg("Chapter one. It was a dark"))
	press(m, "actually make it a poem")
	press(m, "enter") // queued
	press(m, "about the sea")
	ctrl(m, 's') // send now: queued + typed, interrupting

	if len(*sent) != 2 || !(*sent)[1].interrupt || (*sent)[1].text != "actually make it a poem\n\nabout the sea" {
		t.Fatalf("sent: %+v", *sent)
	}
	if len(m.queue) != 0 || m.ta.Value() != "" {
		t.Fatal("queue and input should be empty after send now")
	}
	// The gateway stops the old reply, then finishes both messages.
	m.Update(stoppedMsg{})
	m.Update(doneMsg{})
	if m.pending != 1 {
		t.Fatalf("pending=%d, want 1 (the new message)", m.pending)
	}
	f := plainFrame(m)
	if !strings.Contains(f, "It was a dark") || !strings.Contains(f, "interrupted") {
		t.Fatalf("partial reply and marker should stay visible:\n%s", f)
	}
	if strings.Index(f, "It was a dark") > strings.Index(f, "make it a poem") {
		t.Error("the partial reply should sit above the new message")
	}

	// Ctrl+Enter works too, where the terminal reports it.
	press(m, "shorter")
	_, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter, Mod: tea.ModCtrl})
	run(m, cmd)
	if last := (*sent)[len(*sent)-1]; last.text != "shorter" || !last.interrupt {
		t.Fatalf("ctrl+enter: %+v", last)
	}
}

func TestEditQueuedAndEscRestores(t *testing.T) {
	m, sent := queueModel(t)
	press(m, "hello")
	press(m, "enter")
	press(m, "first")
	press(m, "enter")
	press(m, "second")
	press(m, "enter")

	press(m, "up") // empty input: take the last queued message back
	if m.ta.Value() != "second" || len(m.queue) != 1 {
		t.Fatalf("input=%q queue=%v", m.ta.Value(), m.queue)
	}
	press(m, " edited")
	press(m, "enter")
	if m.queue[1].text != "second edited" {
		t.Fatalf("queue=%v", m.queue)
	}

	// Esc stops; queued text returns to the input, nothing is sent.
	press(m, "esc")
	if len(m.queue) != 0 || m.ta.Value() != "first\n\nsecond edited" {
		t.Fatalf("input=%q queue=%v", m.ta.Value(), m.queue)
	}
	if last := (*sent)[len(*sent)-1]; last.text != "!stop" {
		t.Fatalf("esc should stop: %+v", *sent)
	}
	m.Update(stoppedMsg{})
	_, cmd := m.Update(doneMsg{}) // the message
	run(m, cmd)
	_, cmd = m.Update(doneMsg{}) // the stop command
	run(m, cmd)
	if m.pending != 0 || len(*sent) != 2 {
		t.Fatalf("pending=%d sent=%+v", m.pending, *sent)
	}
	if !strings.Contains(plainFrame(m), "stopped") {
		t.Error("stop marker missing")
	}
}

func TestEnterSendsImmediatelyWhenIdle(t *testing.T) {
	m, sent := queueModel(t)
	ctrl(m, 's') // nothing typed, nothing queued: no-op
	press(m, "hi")
	ctrl(m, 's') // idle: same as enter, no interrupt
	if len(*sent) != 1 || (*sent)[0].interrupt {
		t.Fatalf("%+v", *sent)
	}
}
