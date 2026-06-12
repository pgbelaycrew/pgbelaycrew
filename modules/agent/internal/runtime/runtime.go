// SPDX-License-Identifier: AGPL-3.0-or-later
package runtime

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"time"

	"github.com/pgbelaycrew/agent/internal/config"
	"github.com/pgbelaycrew/agent/internal/metrics"
	"github.com/pgbelaycrew/agent/internal/store"
)

// Deps groups the long-lived dependencies that are constructed once at
// startup and shared across every subsystem.
type Deps struct {
	Config  *config.Manager
	Logger  *slog.Logger
	Metrics *metrics.Set
	Store   *store.Store
	Lock    *LockFile
	Signals *SignalHandler
	// Version is the agent build version (from -ldflags). Surfaced to
	// the control plane so the console can display it in the Enrolled-
	// agents UI without an extra round-trip.
	Version string
}

// Bootstrap loads the config, initialises logger/metrics/store, and
// acquires the PID lock. Caller is responsible for calling Deps.Close().
func Bootstrap(configPath, lockPath string, buildInfo map[string]string) (*Deps, error) {
	mgr, err := config.NewManager(configPath)
	if err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	cfg := mgr.Get()
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("config validate: %w", err)
	}
	logger := NewLogger(cfg.Logs.Level, cfg.Logs.Format)
	metricsSet := metrics.New(buildInfo)
	st, err := store.Open(cfg.State.Path)
	if err != nil {
		return nil, fmt.Errorf("store: %w", err)
	}
	lock, err := AcquireLock(lockPath)
	if err != nil {
		_ = st.Close()
		return nil, fmt.Errorf("lock: %w", err)
	}
	signals := NewSignalHandler()
	signals.OnReload(func() {
		if err := mgr.Reload(); err != nil {
			logger.Warn("config reload failed", "err", err)
			return
		}
		logger.Info("config reloaded")
	})
	return &Deps{
		Config: mgr, Logger: logger, Metrics: metricsSet,
		Store: st, Lock: lock, Signals: signals,
		Version: buildInfo["version"],
	}, nil
}

// Close releases every dependency.
func (d *Deps) Close() {
	if d == nil {
		return
	}
	if d.Lock != nil {
		d.Lock.Release()
	}
	if d.Store != nil {
		_ = d.Store.Close()
	}
}

// StartMetricsServer launches the local Prometheus exporter HTTP server.
//
// The listener is bound synchronously (net.Listen) before returning so a bind
// failure — port already in use, permission denied — surfaces to the caller as
// an error instead of being silently logged inside a goroutine while the agent
// reports "started" with no metrics (C11). Only the accept loop runs in the
// background. ctx is honoured: once it is cancelled the server is shut down so
// the listener is released even if the caller forgets to call Close.
func StartMetricsServer(ctx context.Context, addr string, set *metrics.Set, logger *slog.Logger) (*http.Server, error) {
	mux := http.NewServeMux()
	mux.Handle("/metrics", set.Handler())
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	srv := &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("metrics listen %s: %w", addr, err)
	}
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("metrics listener failed", "err", err)
		}
	}()
	go func() {
		<-ctx.Done()
		// WithoutCancel: ctx is already done here; the shutdown grace period
		// needs its own clock.
		shutCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
	}()
	return srv, nil
}
