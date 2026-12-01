package syncengine

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"time"

	"dropboxlike/internal/clientapi"
	"dropboxlike/internal/localdb"
)

// Timing of the sync loop (design.md §7.8).
const (
	RescanInterval = 10 * time.Minute // fallback full round
	PollInterval   = 60 * time.Second // while notifications are offline
	busyRetry      = time.Second
	maxBackoff     = 5 * time.Minute
)

// Waker is a coalescing "run a round soon" signal.
type Waker chan struct{}

// NewWaker returns a Waker.
func NewWaker() Waker { return make(Waker, 1) }

// Wake asks for a round; it never blocks.
func (w Waker) Wake() {
	select {
	case w <- struct{}{}:
	default:
	}
}

// Run syncs until ctx is done or the root disappears: a round right away,
// then on every wake-up, every RescanInterval, and again quickly after a
// round that did work, saw busy files or failed (with backoff).
// report, if set, is called after every round.
func (e *Engine) Run(ctx context.Context, wake Waker, report func(Result, error)) error {
	return run(ctx, e.Cycle, e.Log, wake, report)
}

// Run is Engine.Run over every synced namespace.
func (s *Syncer) Run(ctx context.Context, wake Waker, report func(Result, error)) error {
	return run(ctx, s.Cycle, s.Log, wake, report)
}

func run(ctx context.Context, cycle func(context.Context) (Result, error), log *slog.Logger, wake Waker, report func(Result, error)) error {
	backoff := time.Second
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-wake:
		case <-timer.C:
		}
		res, err := cycle(ctx)
		if ctx.Err() != nil {
			return nil
		}
		if report != nil {
			report(res, err)
		}
		next := RescanInterval
		switch {
		case errors.Is(err, ErrRootGone):
			return err
		case err != nil:
			log.Warn("sync round failed", "err", errText(err), "retry_in", backoff)
			next, backoff = backoff, min(backoff*2, maxBackoff)
		case res.Done > 0:
			next, backoff = 0, time.Second // there may be follow-up work
		case res.Failed > 0:
			next, backoff = backoff, min(backoff*2, maxBackoff)
		case res.Busy:
			next = busyRetry
		default:
			backoff = time.Second
		}
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(next)
	}
}

// FollowNotifications wakes the engine when the server reports a newer seq
// than the local cursor of a namespace, and every PollInterval while the
// notification connection is down (design.md §6.1). cursors returns the
// namespaces being synced with their cursors; when that set changes, the
// connection is reopened to subscribe to the new set (§8.4). It returns
// when ctx is done.
func FollowNotifications(ctx context.Context, sess *clientapi.Session, cursors func() map[int64]int64, wake Waker, log *slog.Logger) {
	onlineCh := make(chan bool, 1)
	connect := func(ids []int64) context.CancelFunc {
		cctx, cancel := context.WithCancel(ctx)
		go sess.Notifications(cctx, ids, log, func(nsID, seq int64) {
			if cur, ok := cursors()[nsID]; ok && seq > cur {
				wake.Wake()
			}
		}, func(on bool) {
			select {
			case <-onlineCh:
			default:
			}
			onlineCh <- on
		})
		return cancel
	}
	ids := slices.Sorted(maps.Keys(cursors()))
	stop := connect(ids)
	defer func() { stop() }()
	online := false
	poll := time.NewTicker(PollInterval)
	defer poll.Stop()
	check := time.NewTicker(ControlPoll)
	defer check.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case on := <-onlineCh:
			if on && !online {
				log.Debug("notifications connected")
				wake.Wake() // catch up on anything missed while offline
			}
			online = on
		case <-poll.C:
			if !online {
				wake.Wake()
			}
		case <-check.C:
			if now := slices.Sorted(maps.Keys(cursors())); !slices.Equal(now, ids) {
				log.Debug("synced namespaces changed, resubscribing", "namespaces", len(now))
				stop()
				ids, stop = now, connect(now)
			}
		}
	}
}

// ControlPoll is how often the daemon looks for setting changes made by
// other commands (exclude, approve-deletes…) in the state database.
const ControlPoll = 2 * time.Second

// WatchControl wakes the engine whenever another command changes a
// setting it must act on (design.md §7.7). It returns when ctx is done.
func WatchControl(ctx context.Context, db *localdb.DB, wake Waker) {
	last, _ := db.Get(localdb.KeyControlSeq)
	t := time.NewTicker(ControlPoll)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if v, err := db.Get(localdb.KeyControlSeq); err == nil && v != last {
				last = v
				wake.Wake()
			}
		}
	}
}
