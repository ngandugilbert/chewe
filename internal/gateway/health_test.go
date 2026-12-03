package gateway

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chewe-ai/chewe/internal/channel"
)

// flaky fails its first connection, then stays connected until stopped.
type flaky struct {
	attempts atomic.Int32
	up       chan struct{}
}

func (f *flaky) Name() string       { return "flaky" }
func (f *flaky) MaxMessageLen() int { return 1000 }
func (f *flaky) Send(context.Context, channel.Target, string) (string, error) {
	return "", nil
}
func (f *flaky) Start(ctx context.Context, _ channel.Handler) error {
	if f.attempts.Add(1) == 1 {
		return errors.New("socket closed")
	}
	close(f.up)
	<-ctx.Done()
	return nil
}

func TestHealthTracksReconnects(t *testing.T) {
	g := New(Config{}, nil, nil, nil, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if !g.Health().Healthy() || len(g.Health().Channels) != 0 {
		t.Fatal("a gateway without channels is healthy")
	}
	down := New(Config{}, nil, nil, nil, nil, nil)
	down.health.set("slack", StateReconnecting, errors.New("socket closed"))
	if down.Health().Healthy() {
		t.Fatal("a reconnecting channel must make health degraded")
	}

	c := &flaky{up: make(chan struct{})}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go g.superviseChannel(ctx, c)
	select {
	case <-c.up:
	case <-time.After(10 * time.Second):
		t.Fatal("channel never reconnected")
	}
	h := g.Health()
	if !h.Healthy() || len(h.Channels) != 1 {
		t.Fatalf("health %+v", h)
	}
	ch := h.Channels[0]
	if ch.State != StateRunning || ch.Restarts != 1 || ch.LastError != "socket closed" {
		t.Fatalf("channel %+v", ch)
	}
	g.RemoveChannel("flaky")
	if len(g.Health().Channels) != 0 {
		t.Fatal("removed channel still reported")
	}
}
