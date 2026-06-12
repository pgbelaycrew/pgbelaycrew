// SPDX-License-Identifier: AGPL-3.0-or-later
// Package runtime provides cross-cutting helpers used by every subsystem:
// logger setup, signal handling, lock files.
package runtime

import (
	"log/slog"
	"os"
	"strings"
)

// NewLogger returns a slog.Logger configured according to the level/format
// strings from the agent config (`info`/`debug`/`warn`/`error`,
// `json`/`text`).
func NewLogger(level, format string) *slog.Logger {
	lvl := parseLevel(level)
	opts := &slog.HandlerOptions{Level: lvl}
	var h slog.Handler
	switch strings.ToLower(format) {
	case "text":
		h = slog.NewTextHandler(os.Stderr, opts)
	default:
		h = slog.NewJSONHandler(os.Stdout, opts)
	}
	return slog.New(h)
}

func parseLevel(s string) slog.Level {
	switch strings.ToLower(s) {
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
