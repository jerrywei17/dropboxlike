// Package watcher turns file-system events under a sync root into
// debounced "something changed" signals (design.md §7.3). Events carry no
// data the engine relies on: every signal just starts a sync round, which
// rescans, so lost or coalesced events cannot cause wrong results.
package watcher

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/fsnotify/fsnotify"

	"dropboxlike/internal/transfer"
)

const (
	// Debounce is the quiet time after the last event before signalling.
	Debounce = 500 * time.Millisecond
	// MaxDelay bounds the wait under a constant stream of events.
	MaxDelay = 3 * time.Second
)

// Watcher watches every folder under a root (inotify is not recursive).
type Watcher struct {
	root string
	fs   *fsnotify.Watcher
	log  *slog.Logger
	dirs int
}

// New starts watching root and all folders below it.
func New(root string, log *slog.Logger) (*Watcher, error) {
	fw, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, err
	}
	w := &Watcher{root: root, fs: fw, log: log}
	if err := w.addTree(root); err != nil {
		fw.Close()
		return nil, err
	}
	checkWatchLimit(w.dirs, log)
	return w, nil
}

// addTree watches dir and its sub-folders, skipping ignored ones.
func (w *Watcher) addTree(dir string) error {
	return filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if p == dir {
				return err
			}
			return nil // vanished meanwhile
		}
		if !d.IsDir() {
			return nil
		}
		if p != w.root && transfer.Ignored(d.Name()) {
			return filepath.SkipDir
		}
		if err := w.fs.Add(p); err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return filepath.SkipDir
			}
			return err
		}
		w.dirs++
		return nil
	})
}

// Close stops watching.
func (w *Watcher) Close() error { return w.fs.Close() }

// Run calls changed after events settle (Debounce, at most MaxDelay after
// the first), and right away when the kernel queue overflows (a full rescan
// is exactly what a round does). It returns when ctx is done.
func (w *Watcher) Run(ctx context.Context, changed func()) error {
	var timer <-chan time.Time
	var first time.Time
	fire := func() {
		timer, first = nil, time.Time{}
		changed()
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case ev, ok := <-w.fs.Events:
			if !ok {
				return nil
			}
			if w.ignored(ev.Name) {
				continue
			}
			if ev.Has(fsnotify.Create) {
				if info, err := os.Lstat(ev.Name); err == nil && info.IsDir() {
					if err := w.addTree(ev.Name); err != nil {
						w.log.Warn("watch new folder failed", "err", err.Error())
					}
				}
			}
			now := time.Now()
			if first.IsZero() {
				first = now
			}
			wait := min(Debounce, MaxDelay-now.Sub(first))
			timer = time.After(max(wait, 0))
		case err, ok := <-w.fs.Errors:
			if !ok {
				return nil
			}
			if errors.Is(err, fsnotify.ErrEventOverflow) {
				w.log.Warn("file event queue overflowed, rescanning")
				fire()
				continue
			}
			w.log.Warn("file watcher error", "err", err.Error())
		case <-timer:
			fire()
		}
	}
}

// ignored reports events inside .sync-tmp or for ignored names, which the
// engine produces itself or never syncs.
func (w *Watcher) ignored(name string) bool {
	rel, err := filepath.Rel(w.root, name)
	if err != nil {
		return false
	}
	for p := rel; p != "." && p != string(filepath.Separator) && p != ""; p = filepath.Dir(p) {
		if transfer.Ignored(filepath.Base(p)) {
			return true
		}
	}
	return false
}
