package app

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"time"

	"github.com/chewe-ai/chewe/internal/gateway"
)

// healthReport is what GET /healthz returns.
type healthReport struct {
	Status   string                  `json:"status"` // ok | degraded
	Version  string                  `json:"version"`
	Uptime   string                  `json:"uptime"`
	Channels []gateway.ChannelHealth `json:"channels"`
}

// HealthHandler serves GET /healthz: 200 when every channel is running,
// 503 while any is reconnecting, so a supervisor or uptime check can alert.
func HealthHandler(version string, health func() gateway.Health) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		h := health()
		rep := healthReport{Status: "ok", Version: version, Uptime: time.Since(h.Started).Round(time.Second).String(), Channels: h.Channels}
		code := http.StatusOK
		if !h.Healthy() {
			rep.Status, code = "degraded", http.StatusServiceUnavailable
		}
		if rep.Channels == nil {
			rep.Channels = []gateway.ChannelHealth{}
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(rep)
	})
	return mux
}

// serveHealth listens on addr until ctx ends. It reports a bad address at
// once; later failures are logged.
func serveHealth(ctx context.Context, addr string, h http.Handler, log *slog.Logger) error {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Error("health endpoint stopped", "err", err)
		}
	}()
	log.Info("health endpoint listening", "addr", ln.Addr().String())
	return nil
}
