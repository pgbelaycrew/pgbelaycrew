// SPDX-License-Identifier: AGPL-3.0-or-later
// Package observability sets up structured logging, tracing IDs, and Prometheus metrics.
package observability

import (
	"context"
	"log/slog"
	"os"
)

type ctxKey int

const (
	ctxTraceID ctxKey = iota
	ctxClusterID
	ctxActor
)

// NewLogger returns a slog.Logger configured for the given level. Output is
// JSON in production, human-readable text in development.
func NewLogger(level, env string) *slog.Logger {
	lvl := parseLevel(level)
	opts := &slog.HandlerOptions{
		Level:     lvl,
		AddSource: env != "production",
	}
	var handler slog.Handler
	if env == "production" {
		handler = slog.NewJSONHandler(os.Stdout, opts)
	} else {
		handler = slog.NewTextHandler(os.Stderr, opts)
	}
	return slog.New(handler)
}

func parseLevel(s string) slog.Level {
	switch s {
	case "debug":
		return slog.LevelDebug
	case "warn", "warning":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

// WithTraceID stores a trace ID in the context for downstream correlation.
func WithTraceID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, ctxTraceID, id)
}

// TraceID retrieves the trace ID from the context (empty if absent).
func TraceID(ctx context.Context) string {
	if v, ok := ctx.Value(ctxTraceID).(string); ok {
		return v
	}
	return ""
}

// WithClusterID stores a cluster ID in the context for log correlation.
func WithClusterID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, ctxClusterID, id)
}

// ClusterID retrieves the cluster ID from the context (empty if absent).
func ClusterID(ctx context.Context) string {
	if v, ok := ctx.Value(ctxClusterID).(string); ok {
		return v
	}
	return ""
}

// WithActor stores the actor email or agent fingerprint in the context.
func WithActor(ctx context.Context, actor string) context.Context {
	return context.WithValue(ctx, ctxActor, actor)
}

// Actor retrieves the actor identity from the context (empty if absent).
func Actor(ctx context.Context) string {
	if v, ok := ctx.Value(ctxActor).(string); ok {
		return v
	}
	return ""
}

// LoggerFromContext returns a logger enriched with any context fields.
func LoggerFromContext(ctx context.Context, base *slog.Logger) *slog.Logger {
	l := base
	if id := TraceID(ctx); id != "" {
		l = l.With("trace_id", id)
	}
	if id := ClusterID(ctx); id != "" {
		l = l.With("cluster_id", id)
	}
	if a := Actor(ctx); a != "" {
		l = l.With("actor", a)
	}
	return l
}
