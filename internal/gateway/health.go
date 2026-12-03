package gateway

import (
	"context"
	"sort"
	"sync"
	"time"

	"github.com/chewe-ai/chewe/internal/channel"
)

// Channel states reported by Health.
const (
	StateRunning      = "running"      // the adapter is connected (or connecting)
	StateReconnecting = "reconnecting" // it failed and is waiting to retry
	StateClosed       = "closed"       // it ended for good
)

// ChannelHealth is the state of one channel adapter.
type ChannelHealth struct {
	Name      string    `json:"name"`
	State     string    `json:"state"`
	Since     time.Time `json:"since"`
	Restarts  int       `json:"restarts"`
	LastError string    `json:"last_error,omitempty"`
}

// Health reports on the gateway and its channels.
type Health struct {
	Started  time.Time       `json:"started"`
	Channels []ChannelHealth `json:"channels"`
}

// Healthy reports whether every channel is running.
func (h Health) Healthy() bool {
	for _, c := range h.Channels {
		if c.State == StateReconnecting {
			return false
		}
	}
	return true
}

type healthBook struct {
	mu       sync.Mutex
	channels map[string]*ChannelHealth
}

func (b *healthBook) set(name, state string, err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.channels == nil {
		b.channels = map[string]*ChannelHealth{}
	}
	c := b.channels[name]
	if c == nil {
		c = &ChannelHealth{Name: name}
		b.channels[name] = c
	}
	if state == StateRunning && c.State == StateReconnecting {
		c.Restarts++
	}
	if c.State != state {
		c.State, c.Since = state, time.Now()
	}
	if err != nil {
		c.LastError = err.Error()
	}
}

func (b *healthBook) remove(name string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.channels, name)
}

// Health returns a snapshot of the channels' state.
func (g *Gateway) Health() Health {
	g.health.mu.Lock()
	defer g.health.mu.Unlock()
	h := Health{Started: g.started}
	for _, c := range g.health.channels {
		h.Channels = append(h.Channels, *c)
	}
	sort.Slice(h.Channels, func(i, j int) bool { return h.Channels[i].Name < h.Channels[j].Name })
	return h
}

// startChannel runs one connection attempt, recording its state.
func (g *Gateway) startChannel(ctx context.Context, c channel.Channel) error {
	g.health.set(c.Name(), StateRunning, nil)
	return c.Start(ctx, g)
}
