package llm

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"sort"
	"strings"
	"sync"
	"time"
)

// RouterConfig controls retry, fallback and circuit-breaker behaviour.
type RouterConfig struct {
	// Aliases map friendly names ("smart", "fast") to model refs ("anthropic/claude-opus-5-5").
	Aliases map[string]string
	// Fallbacks map a model ref (or alias) to the refs tried, in order, when it fails.
	Fallbacks map[string][]string
	// MaxRetries per model before falling back. Default 2.
	MaxRetries int
	// BaseBackoff for exponential backoff with jitter. Default 1s.
	BaseBackoff time.Duration
	// MaxBackoff caps a single wait. Default 30s.
	MaxBackoff time.Duration
	// BreakerThreshold consecutive failures that open a provider's circuit. Default 3.
	BreakerThreshold int
	// BreakerCooldown is how long an open circuit skips the provider. Default 60s.
	BreakerCooldown time.Duration
}

// Router resolves model refs to providers and makes calls durable: it retries
// transient failures, falls back across models/providers, and temporarily
// skips providers that keep failing. It implements Provider itself, so the
// harness can treat it as just another model.
type Router struct {
	cfg       RouterConfig
	providers map[string]Provider
	log       *slog.Logger

	cfgMu  sync.RWMutex // guards providers and cfg.Aliases
	mu     sync.Mutex
	health map[string]*breaker
	sleep  func(context.Context, time.Duration) error // swappable for tests
}

type breaker struct {
	failures  int
	openUntil time.Time
}

// NewRouter builds a router over the given providers.
func NewRouter(cfg RouterConfig, log *slog.Logger, providers ...Provider) *Router {
	if cfg.MaxRetries <= 0 {
		cfg.MaxRetries = 2
	}
	if cfg.BaseBackoff <= 0 {
		cfg.BaseBackoff = time.Second
	}
	if cfg.MaxBackoff <= 0 {
		cfg.MaxBackoff = 30 * time.Second
	}
	if cfg.BreakerThreshold <= 0 {
		cfg.BreakerThreshold = 3
	}
	if cfg.BreakerCooldown <= 0 {
		cfg.BreakerCooldown = time.Minute
	}
	if log == nil {
		log = slog.Default()
	}
	r := &Router{cfg: cfg, providers: map[string]Provider{}, log: log, health: map[string]*breaker{}, sleep: sleepCtx}
	for _, p := range providers {
		r.providers[p.Name()] = p
	}
	return r
}

// Name implements Provider.
func (r *Router) Name() string { return "router" }

// Resolve turns an alias or ref into a canonical "provider/model" ref.
// It returns an error wrapping ErrNoModel when nothing usable is configured.
func (r *Router) Resolve(ref string) (string, error) {
	r.cfgMu.RLock()
	defer r.cfgMu.RUnlock()
	return r.resolveLocked(ref)
}

func (r *Router) resolveLocked(ref string) (string, error) {
	if strings.TrimSpace(ref) == "" {
		return "", ErrNoModel
	}
	seen := map[string]bool{}
	for {
		target, ok := r.cfg.Aliases[ref]
		if !ok {
			break
		}
		if seen[ref] {
			return "", fmt.Errorf("alias loop at %q", ref)
		}
		seen[ref] = true
		ref = target
	}
	prov, model, ok := strings.Cut(ref, "/")
	if !ok || prov == "" || model == "" {
		return "", fmt.Errorf("model ref %q must look like provider/model", ref)
	}
	if _, ok := r.providers[prov]; !ok {
		return "", fmt.Errorf("%w: provider %q (in %q) is not connected", ErrNoModel, prov, ref)
	}
	return ref, nil
}

// Chain returns the ordered, de-duplicated list of refs tried for ref.
func (r *Router) Chain(ref string) ([]string, error) {
	r.cfgMu.RLock()
	defer r.cfgMu.RUnlock()
	primary, err := r.resolveLocked(ref)
	if err != nil {
		return nil, err
	}
	chain := []string{primary}
	seen := map[string]bool{primary: true}
	fb := r.cfg.Fallbacks[ref]
	if len(fb) == 0 {
		fb = r.cfg.Fallbacks[primary]
	}
	for _, f := range fb {
		res, err := r.resolveLocked(f)
		if err != nil {
			continue // fallbacks on providers that are not connected are skipped
		}
		if !seen[res] {
			seen[res] = true
			chain = append(chain, res)
		}
	}
	return chain, nil
}

// Providers lists connected provider names, sorted.
func (r *Router) Providers() []string {
	r.cfgMu.RLock()
	defer r.cfgMu.RUnlock()
	out := make([]string, 0, len(r.providers))
	for n := range r.providers {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// Provider returns a connected provider by name.
func (r *Router) Provider(name string) (Provider, bool) {
	r.cfgMu.RLock()
	defer r.cfgMu.RUnlock()
	p, ok := r.providers[name]
	return p, ok
}

// SetProvider adds or replaces a provider while running.
func (r *Router) SetProvider(p Provider) {
	r.cfgMu.Lock()
	r.providers[p.Name()] = p
	r.cfgMu.Unlock()
	r.recordSuccess(p.Name()) // fresh credentials: reset the circuit
}

// RemoveProvider disconnects a provider while running.
func (r *Router) RemoveProvider(name string) {
	r.cfgMu.Lock()
	defer r.cfgMu.Unlock()
	delete(r.providers, name)
}

// SetAlias points an alias at a ref (empty ref deletes it).
func (r *Router) SetAlias(alias, ref string) {
	r.cfgMu.Lock()
	defer r.cfgMu.Unlock()
	if r.cfg.Aliases == nil {
		r.cfg.Aliases = map[string]string{}
	}
	if ref == "" {
		delete(r.cfg.Aliases, alias)
	} else {
		r.cfg.Aliases[alias] = ref
	}
}

// Stream implements Provider. req.Model is a ref or alias.
func (r *Router) Stream(ctx context.Context, req *Request, on EventFunc) (*Response, error) {
	chain, err := r.Chain(req.Model)
	if err != nil {
		return nil, err
	}
	if on == nil {
		on = func(Event) {}
	}

	var lastErr error
	for i, ref := range chain {
		provName, model, _ := strings.Cut(ref, "/")
		prov, ok := r.Provider(provName)
		if !ok {
			continue // disconnected while we were working
		}

		// Skip providers whose circuit is open, unless it is the last option.
		if r.isOpen(provName) && i < len(chain)-1 {
			r.log.Warn("provider circuit open, skipping", "provider", provName)
			continue
		}

		resp, err := r.tryModel(ctx, prov, model, req, on)
		if err == nil {
			r.recordSuccess(provName)
			if resp.StopReason == StopRefusal && i < len(chain)-1 {
				r.log.Warn("model refused, falling back", "ref", ref)
				on(Event{Type: EventReset})
				lastErr = &Error{Kind: ErrRefusal, Provider: provName, Model: model, Err: errors.New("refused")}
				continue
			}
			return resp, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		lastErr = err
		e := AsError(err, provName, model)
		if e.Kind != ErrInvalidRequest && e.Kind != ErrContextLength {
			r.recordFailure(provName)
		}
		if !e.Fallbackable() {
			return nil, e
		}
		if i < len(chain)-1 {
			r.log.Warn("model failed, falling back", "ref", ref, "kind", e.Kind, "next", chain[i+1])
		}
	}
	return nil, fmt.Errorf("all models failed for %q: %w", req.Model, lastErr)
}

func (r *Router) tryModel(ctx context.Context, prov Provider, model string, req *Request, on EventFunc) (*Response, error) {
	call := *req
	call.Model = model
	var lastErr error
	for attempt := 0; attempt <= r.cfg.MaxRetries; attempt++ {
		emitted := false
		resp, err := prov.Stream(ctx, &call, func(ev Event) {
			emitted = true
			on(ev)
		})
		if err == nil {
			resp.Provider, resp.Model = prov.Name(), model
			return resp, nil
		}
		if ctx.Err() != nil {
			// Stopped by the caller: the partial output stays (it is kept as
			// an interrupted reply), so no reset.
			return nil, ctx.Err()
		}
		if emitted {
			on(Event{Type: EventReset})
		}
		lastErr = err
		e := AsError(err, prov.Name(), model)
		if !e.Retryable() || attempt == r.cfg.MaxRetries {
			return nil, e
		}
		wait := r.backoff(attempt, e.RetryAfter)
		r.log.Info("retrying model call", "provider", prov.Name(), "model", model, "attempt", attempt+1, "wait", wait, "kind", e.Kind)
		if err := r.sleep(ctx, wait); err != nil {
			return nil, err
		}
	}
	return nil, lastErr
}

func (r *Router) backoff(attempt int, retryAfter time.Duration) time.Duration {
	if retryAfter > 0 {
		return min(retryAfter, r.cfg.MaxBackoff)
	}
	d := r.cfg.BaseBackoff << attempt
	d += time.Duration(rand.Int64N(int64(r.cfg.BaseBackoff))) // #nosec G404 -- retry jitter, not a secret
	return min(d, r.cfg.MaxBackoff)
}

func (r *Router) isOpen(provider string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	b := r.health[provider]
	return b != nil && time.Now().Before(b.openUntil)
}

func (r *Router) recordSuccess(provider string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.health, provider)
}

func (r *Router) recordFailure(provider string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	b := r.health[provider]
	if b == nil {
		b = &breaker{}
		r.health[provider] = b
	}
	b.failures++
	if b.failures >= r.cfg.BreakerThreshold {
		b.openUntil = time.Now().Add(r.cfg.BreakerCooldown)
		r.log.Warn("provider circuit opened", "provider", provider, "cooldown", r.cfg.BreakerCooldown)
	}
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
