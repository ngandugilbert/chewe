package llm

import (
	"context"
	"errors"
	"testing"
	"time"
)

type scripted struct {
	name  string
	calls int
	fail  []error // error per call; nil entries succeed
	stop  StopReason
}

func (s *scripted) Name() string { return s.name }

func (s *scripted) Stream(_ context.Context, req *Request, on EventFunc) (*Response, error) {
	i := s.calls
	s.calls++
	on(Event{Type: EventTextDelta, Text: "partial"})
	if i < len(s.fail) && s.fail[i] != nil {
		return nil, s.fail[i]
	}
	stop := s.stop
	if stop == "" {
		stop = StopEnd
	}
	return &Response{Message: Message{Role: RoleAssistant, Parts: []Part{Text(s.name + ":" + req.Model)}}, StopReason: stop}, nil
}

func newTestRouter(cfg RouterConfig, ps ...Provider) *Router {
	r := NewRouter(cfg, nil, ps...)
	r.sleep = func(context.Context, time.Duration) error { return nil }
	return r
}

func TestRouterRetriesTransientErrors(t *testing.T) {
	p := &scripted{name: "a", fail: []error{&Error{Kind: ErrOverloaded}, &Error{Kind: ErrRateLimit}}}
	r := newTestRouter(RouterConfig{MaxRetries: 2}, p)
	resets := 0
	resp, err := r.Stream(context.Background(), &Request{Model: "a/m1"}, func(e Event) {
		if e.Type == EventReset {
			resets++
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if p.calls != 3 || resp.Message.TextContent() != "a:m1" {
		t.Fatalf("calls=%d text=%q", p.calls, resp.Message.TextContent())
	}
	if resets != 2 {
		t.Fatalf("want 2 resets for discarded partial output, got %d", resets)
	}
	if resp.Provider != "a" || resp.Model != "m1" {
		t.Fatalf("provenance not set: %+v", resp)
	}
}

func TestRouterFallsBackAcrossProviders(t *testing.T) {
	a := &scripted{name: "a", fail: []error{&Error{Kind: ErrAuth}}}
	b := &scripted{name: "b"}
	r := newTestRouter(RouterConfig{
		Aliases:   map[string]string{"smart": "a/big"},
		Fallbacks: map[string][]string{"smart": {"b/other"}},
	}, a, b)
	resp, err := r.Stream(context.Background(), &Request{Model: "smart"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := resp.Message.TextContent(); got != "b:other" {
		t.Fatalf("got %q", got)
	}
	if a.calls != 1 {
		t.Fatalf("auth errors must not be retried; calls=%d", a.calls)
	}
}

func TestRouterDoesNotFallBackOnInvalidRequest(t *testing.T) {
	a := &scripted{name: "a", fail: []error{&Error{Kind: ErrInvalidRequest}}}
	b := &scripted{name: "b"}
	r := newTestRouter(RouterConfig{Fallbacks: map[string][]string{"a/m": {"b/m"}}}, a, b)
	if _, err := r.Stream(context.Background(), &Request{Model: "a/m"}, nil); err == nil {
		t.Fatal("expected error")
	}
	if b.calls != 0 {
		t.Fatal("fallback should not be tried for invalid requests")
	}
}

func TestRouterFallsBackOnRefusal(t *testing.T) {
	a := &scripted{name: "a", stop: StopRefusal}
	b := &scripted{name: "b"}
	r := newTestRouter(RouterConfig{Fallbacks: map[string][]string{"a/m": {"b/m"}}}, a, b)
	resp, err := r.Stream(context.Background(), &Request{Model: "a/m"}, nil)
	if err != nil || resp.Message.TextContent() != "b:m" {
		t.Fatalf("resp=%v err=%v", resp, err)
	}
}

func TestRouterCircuitBreakerSkipsFailingProvider(t *testing.T) {
	down := errors.New("connection refused")
	a := &scripted{name: "a", fail: []error{down, down, down, down, down, down, down, down, down}}
	b := &scripted{name: "b"}
	r := newTestRouter(RouterConfig{MaxRetries: 0, BreakerThreshold: 2, Fallbacks: map[string][]string{"a/m": {"b/m"}}}, a, b)
	for range 4 {
		if _, err := r.Stream(context.Background(), &Request{Model: "a/m"}, nil); err != nil {
			t.Fatal(err)
		}
	}
	if a.calls != 2 {
		t.Fatalf("breaker should open after 2 failures; a.calls=%d", a.calls)
	}
}

func TestResolveRejectsBadRefs(t *testing.T) {
	r := newTestRouter(RouterConfig{Aliases: map[string]string{"x": "y", "y": "x"}}, &scripted{name: "a"})
	for _, ref := range []string{"nomodel", "zz/m", "x"} {
		if _, err := r.Resolve(ref); err == nil {
			t.Errorf("Resolve(%q) should fail", ref)
		}
	}
}
