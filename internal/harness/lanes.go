package harness

import (
	"context"
	"sync"
)

// Lanes serialise work per key (one lane per session) while running different
// keys concurrently, bounded by a global limit. Items that arrive while a
// lane is busy are collected and handed to the handler together, so a burst
// of messages becomes one turn instead of a queue of stale replies.
type Lanes[T any] struct {
	handle func(ctx context.Context, key string, items []T)
	sem    chan struct{}
	ctx    context.Context

	mu      sync.Mutex
	pending map[string][]T
	running map[string]context.CancelFunc
	wg      sync.WaitGroup
}

// NewLanes creates lanes with at most concurrency lanes running at once.
func NewLanes[T any](ctx context.Context, concurrency int, handle func(ctx context.Context, key string, items []T)) *Lanes[T] {
	if concurrency <= 0 {
		concurrency = 4
	}
	return &Lanes[T]{
		handle:  handle,
		sem:     make(chan struct{}, concurrency),
		ctx:     ctx,
		pending: map[string][]T{},
		running: map[string]context.CancelFunc{},
	}
}

// Enqueue adds an item to key's lane, starting a worker if the lane is idle.
func (l *Lanes[T]) Enqueue(key string, item T) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.pending[key] = append(l.pending[key], item)
	if _, busy := l.running[key]; busy {
		return
	}
	ctx, cancel := context.WithCancel(l.ctx)
	l.running[key] = cancel
	l.wg.Add(1)
	go l.work(ctx, key)
}

// Busy reports whether key's lane is processing.
func (l *Lanes[T]) Busy(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	_, ok := l.running[key]
	return ok
}

// Cancel aborts key's running work and drops anything queued behind it.
func (l *Lanes[T]) Cancel(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	cancel, ok := l.running[key]
	if ok {
		cancel()
		delete(l.pending, key)
	}
	return ok
}

// Wait blocks until all running lanes finish.
func (l *Lanes[T]) Wait() { l.wg.Wait() }

func (l *Lanes[T]) work(ctx context.Context, key string) {
	defer l.wg.Done()
	for {
		l.mu.Lock()
		items := l.pending[key]
		delete(l.pending, key)
		if len(items) == 0 || ctx.Err() != nil {
			l.running[key]() // release the context
			delete(l.running, key)
			// Items that arrived after a Cancel belong to a fresh lane.
			if len(items) > 0 && l.ctx.Err() == nil {
				l.pending[key] = items
				next, cancel := context.WithCancel(l.ctx)
				l.running[key] = cancel
				l.wg.Add(1)
				go l.work(next, key)
			}
			l.mu.Unlock()
			return
		}
		l.mu.Unlock()

		select {
		case l.sem <- struct{}{}:
		case <-ctx.Done():
			continue
		}
		l.handle(ctx, key, items)
		<-l.sem
	}
}
