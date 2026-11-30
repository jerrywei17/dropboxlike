//go:build !linux

package watcher

import "log/slog"

func checkWatchLimit(int, *slog.Logger) {}
