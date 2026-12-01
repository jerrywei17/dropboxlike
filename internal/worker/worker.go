// Package worker runs the background jobs (design.md §10.3): version and
// trash cleanup, block GC and the storage reconcile.
//
// Every deletion re-checks its condition under a row lock in the same
// transaction that deletes, so jobs are safe to run concurrently with the
// API and with each other; the per-job advisory lock only avoids doing
// the same work twice.
package worker

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"dropboxlike/internal/blobstore"
	"dropboxlike/internal/metrics"
)

// Retention and grace periods (design.md §6.7, §10.3).
const (
	// Retention is how long trash and superseded versions are kept. It
	// equals metadata.TrashRetention.
	Retention = 30 * 24 * time.Hour
	// PendingGrace is how long an uploaded block may wait for its first
	// commit.
	PendingGrace = 24 * time.Hour
	// CandidateGrace is how long a block with no references is kept in
	// case a commit that already counted on it arrives.
	CandidateGrace = 7 * 24 * time.Hour
)

// Job names.
const (
	JobVersions  = "versions"
	JobGC        = "gc"
	JobReconcile = "reconcile"
)

// Intervals of the long-running loop.
var Intervals = map[string]time.Duration{
	JobVersions:  24 * time.Hour,
	JobGC:        24 * time.Hour,
	JobReconcile: 7 * 24 * time.Hour,
}

// Worker holds what the jobs need.
type Worker struct {
	DB    *pgxpool.Pool
	Blobs blobstore.BlobStore
	Log   *slog.Logger
	// Now is the clock; tests move it forward instead of waiting days.
	Now func() time.Time
}

func (w *Worker) now() time.Time {
	if w.Now != nil {
		return w.Now()
	}
	return time.Now()
}

// Stats is a job's result, for logs and the admin CLI.
type Stats map[string]int64

// ErrBusy is returned by Run when another instance holds the job's lock.
var ErrBusy = errors.New("worker: job is running elsewhere")

// Run runs a job once under its advisory lock and records its metrics.
func (w *Worker) Run(ctx context.Context, job string) (Stats, error) {
	var fn func(context.Context) (Stats, error)
	switch job {
	case JobVersions:
		fn = w.Versions
	case JobGC:
		fn = w.GC
	case JobReconcile:
		fn = w.Reconcile
	default:
		return nil, fmt.Errorf("worker: unknown job %q", job)
	}
	conn, err := w.DB.Acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer conn.Release()
	key := LockKey(job)
	var got bool
	if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, key).Scan(&got); err != nil {
		return nil, err
	}
	if !got {
		return nil, ErrBusy
	}
	defer func() {
		// Unlock on a context that outlives a cancelled run.
		uctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if _, err := conn.Exec(uctx, `SELECT pg_advisory_unlock($1)`, key); err != nil {
			conn.Conn().Close(uctx) // closing the session releases the lock
		}
	}()

	start := time.Now()
	stats, err := fn(ctx)
	metrics.WorkerDuration.WithLabelValues(job).Observe(time.Since(start).Seconds())
	if err != nil {
		metrics.WorkerRuns.WithLabelValues(job, "error").Inc()
		return stats, err
	}
	metrics.WorkerRuns.WithLabelValues(job, "ok").Inc()
	metrics.WorkerLastSuccess.WithLabelValues(job).SetToCurrentTime()
	return stats, nil
}

// LockKey is the advisory lock key of a job.
func LockKey(job string) int64 {
	h := fnv.New64a()
	h.Write([]byte("dbx-worker:" + job))
	return int64(h.Sum64())
}

// Loop runs a job every interval until ctx is done; the first run starts
// right away. Failures are logged and retried at the next interval.
func (w *Worker) Loop(ctx context.Context, job string, every time.Duration) error {
	for {
		start := time.Now()
		stats, err := w.Run(ctx, job)
		switch {
		case ctx.Err() != nil:
			return nil
		case errors.Is(err, ErrBusy):
			w.Log.Info("worker job is running elsewhere, skipped", "job", job)
		case err != nil:
			w.Log.Error("worker job failed", "job", job, "err", err, "duration_ms", time.Since(start).Milliseconds())
		default:
			w.Log.Info("worker job done", append([]any{"job", job, "duration_ms", time.Since(start).Milliseconds()}, stats.attrs()...)...)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(every):
		}
	}
}

func (s Stats) attrs() []any {
	out := make([]any, 0, 2*len(s))
	for k, v := range s {
		out = append(out, k, v)
	}
	return out
}

// retryTx runs fn in a transaction, retrying a few times on deadlocks and
// serialization failures: worker transactions touch blocks rows that
// commits in other namespaces may lock in another order.
func retryTx(ctx context.Context, db *pgxpool.Pool, fn func(pgx.Tx) error) error {
	var err error
	for attempt := 0; attempt < 5; attempt++ {
		err = pgx.BeginFunc(ctx, db, fn)
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || (pgErr.Code != "40P01" && pgErr.Code != "40001") {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(attempt+1) * 100 * time.Millisecond):
		}
	}
	return err
}
