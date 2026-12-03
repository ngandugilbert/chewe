package app

import (
	"context"
	"log/slog"
	"time"

	"github.com/chewe-ai/chewe/internal/channel/tui"
	"github.com/chewe-ai/chewe/internal/config"
	"github.com/chewe-ai/chewe/internal/update"
)

// updateChecker returns the update check for this run, or nil when checks
// are off or this is a development build.
func updateChecker(cfg *config.Config, version string) func(context.Context, bool) (tui.UpdateStatus, error) {
	if !cfg.UpdateChecks() || update.Disabled() || !update.Checkable(version) {
		return nil
	}
	c := update.NewChecker(version)
	return func(ctx context.Context, force bool) (tui.UpdateStatus, error) {
		st := tui.UpdateStatus{Current: version}
		latest, err := c.Latest(ctx, force)
		if err != nil || latest == nil {
			return st, err
		}
		st.Latest = latest.Version
		if update.Newer(latest.Version, version) {
			st.Available = true
			st.Notice = update.Notice(version, *latest)
		}
		return st, nil
	}
}

// logUpdates tells a `chewe serve` log about a new release at start and then
// once a day, while there is one.
func logUpdates(ctx context.Context, check func(context.Context, bool) (tui.UpdateStatus, error), log *slog.Logger) {
	for {
		cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		st, err := check(cctx, false)
		cancel()
		switch {
		case err != nil:
			log.Debug("update check failed", "err", err)
		case st.Available:
			log.Info("a new version of chewe is available", "current", st.Current, "latest", st.Latest,
				"update", update.Command(update.Release{Version: st.Latest}))
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(update.CacheFor):
		}
	}
}
