package watcher

import (
	"log/slog"
	"os"
	"strconv"
	"strings"
)

// checkWatchLimit warns when the folders being watched approach the
// inotify limit (design.md §7.3); beyond it, changes in some folders are
// only found by the periodic rescan.
func checkWatchLimit(dirs int, log *slog.Logger) {
	b, err := os.ReadFile("/proc/sys/fs/inotify/max_user_watches")
	if err != nil {
		return
	}
	limit, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || limit <= 0 {
		return
	}
	if dirs*10 >= limit*9 {
		log.Warn("close to the inotify watch limit; raise fs.inotify.max_user_watches",
			"folders", dirs, "max_user_watches", limit)
	}
}
