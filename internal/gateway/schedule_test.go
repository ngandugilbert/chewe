package gateway

import (
	"testing"
	"time"
)

func TestParseSchedule(t *testing.T) {
	loc := time.UTC
	now := time.Date(2026, 12, 4, 10, 0, 0, 0, loc) // a Friday

	norm, next, err := ParseSchedule("in 90m", now, loc)
	if err != nil || next != now.Add(90*time.Minute) || norm[:3] != "at " {
		t.Fatalf("in: %q %v %v", norm, next, err)
	}
	if n, _ := NextRun(norm, next, loc); !n.IsZero() {
		t.Fatal("one-shot jobs must not repeat")
	}

	_, next, err = ParseSchedule("daily 08:30", now, loc)
	if err != nil || next != time.Date(2026, 12, 5, 8, 30, 0, 0, loc) {
		t.Fatalf("daily: %v %v", next, err)
	}

	_, next, err = ParseSchedule("weekdays 08:30", now, loc)
	if err != nil || next != time.Date(2026, 12, 7, 8, 30, 0, 0, loc) { // skips the weekend
		t.Fatalf("weekdays: %v %v", next, err)
	}

	norm, next, err = ParseSchedule("every 45m", now, loc)
	if err != nil || norm != "every 45m0s" || next != now.Add(45*time.Minute) {
		t.Fatalf("every: %q %v %v", norm, next, err)
	}

	for _, bad := range []string{"every 10s", "at 2020-01-01 10:00", "sometime", "daily 25:00"} {
		if _, _, err := ParseSchedule(bad, now, loc); err == nil {
			t.Errorf("%q should fail", bad)
		}
	}
}

func TestParseCommand(t *testing.T) {
	if c, a, ok := parseCommand("!model  smart"); !ok || c != "model" || a != "smart" {
		t.Fatalf("got %q %q %v", c, a, ok)
	}
	if _, _, ok := parseCommand("/usr/bin is a path"); ok {
		t.Fatal("unknown commands should go to the agent")
	}
}
